package monitor

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/yusing/godoxy/internal/health"
	"github.com/yusing/godoxy/internal/notif"
	"github.com/yusing/goutils/events"
	strutils "github.com/yusing/goutils/strings"
	"github.com/yusing/goutils/synk"
	"github.com/yusing/goutils/task"
)

type (
	HealthCheckFunc func(url *url.URL) (result health.HealthCheckResult, err error)
	monitor         struct {
		service string
		config  health.HealthCheckConfig
		url     synk.Value[*url.URL]

		onUpdateURL func(url *url.URL)

		status     synk.Value[health.HealthStatus]
		lastResult synk.Value[health.HealthCheckResult]

		checkHealth HealthCheckFunc
		startTime   time.Time
		now         func() time.Time

		notifyFunc           notif.NotifyFunc
		numConsecFailures    atomic.Int64
		downNotificationSent atomic.Bool
		healthySince         atomic.Int64
		probeSeq             atomic.Uint64

		task *task.Task
	}
)

var ErrNegativeInterval = errors.New("negative interval")

var maxErrorBackoff = 30 * time.Second

var healthMonitorJitterDelay = func() time.Duration {
	return time.Duration(rand.Intn(10)) * time.Second
}

func nextErrorBackoff(base time.Duration, failures int, capLimit time.Duration) time.Duration {
	if failures <= 0 {
		return base
	}
	capDelay := max(base, capLimit)
	delay := base
	for range failures {
		if delay >= capDelay/2 {
			return capDelay
		}
		delay *= 2
	}
	return min(delay, capDelay)
}

func (mon *monitor) init(u *url.URL, cfg health.HealthCheckConfig, healthCheckFunc HealthCheckFunc) {
	cfg.ApplyDefaults(health.HealthCheckConfig{})
	mon.config = cfg
	mon.checkHealth = healthCheckFunc
	mon.now = time.Now
	mon.startTime = mon.now()
	mon.status.Store(health.StatusHealthy)
	mon.lastResult.Store(health.HealthCheckResult{Healthy: true, Detail: "started"})

	if u == nil {
		mon.url.Store(&url.URL{})
	} else {
		mon.url.Store(u)
	}
}

func (mon *monitor) Context() context.Context {
	if mon.config.BaseContext != nil {
		return mon.config.BaseContext()
	}
	if mon.task != nil {
		return mon.task.Context()
	}
	return task.RootContext()
}

func (mon *monitor) CheckHealth() (health.HealthCheckResult, error) {
	return mon.checkHealth(mon.url.Load())
}

// Start implements task.TaskStarter.
func (mon *monitor) Start(parent task.Parent) error {
	if mon.config.Interval <= 0 {
		return ErrNegativeInterval
	}

	mon.task = parent.Subtask("health_monitor", true)
	if mon.notifyFunc == nil {
		mon.notifyFunc = notif.FromCtx(parent.Context()).Notify
	}

	mon.service = parent.Name()
	if displayName, ok := parent.GetValue(health.DisplayNameKey{}).(string); ok {
		mon.service = displayName
	}

	jitterDelay := healthMonitorJitterDelay()
	backoffCap := maxErrorBackoff

	go func() {
		logger := log.With().Str("name", mon.service).Logger()

		defer func() {
			if mon.status.Load() != health.StatusError {
				mon.status.Store(health.StatusUnhealthy)
			}
			mon.task.Finish(nil)
		}()

		failures := 0

		if err := mon.checkUpdateHealth(); err != nil {
			logger.Err(err).Msg("healthchecker error")
			failures++
		}

		// add a random delay between 0 and 10 seconds to avoid thundering herd,
		// but remain cancellation-aware so force-reloaded routes do not leave
		// obsolete monitors sleeping for seconds after teardown.
		if jitterDelay > 0 {
			select {
			case <-mon.task.Context().Done():
				return
			case <-time.After(jitterDelay):
			}
		}

		nextDelay := mon.config.Interval
		if failures > 0 {
			nextDelay = nextErrorBackoff(mon.config.Interval, failures, backoffCap)
		}
		timer := time.NewTimer(nextDelay)
		defer timer.Stop()

		for {
			select {
			case <-mon.task.Context().Done():
				return
			case <-timer.C:
				err := mon.checkUpdateHealth()
				if err != nil {
					failures++
					retryIn := nextErrorBackoff(mon.config.Interval, failures, backoffCap)
					logger.Err(err).Int("failures", failures).Dur("retry_in", retryIn).Msg("healthchecker error")
					timer.Reset(retryIn)
				} else {
					if failures > 0 {
						logger.Info().Int("after_failures", failures).Msg("healthchecker recovered")
						failures = 0
					}
					timer.Reset(mon.config.Interval)
				}
			}
		}
	}()
	return nil
}

// Task implements task.TaskStarter.
func (mon *monitor) Task() *task.Task {
	return mon.task
}

// Finish implements task.TaskFinisher.
func (mon *monitor) Finish(reason any) {
	if mon.task != nil {
		mon.task.Finish(reason)
	}
}

// UpdateURL implements HealthChecker.
func (mon *monitor) UpdateURL(url *url.URL) {
	if url == nil {
		log.Warn().Msg("attempting to update health monitor URL with nil")
		return
	}
	mon.url.Store(url)
	if mon.onUpdateURL != nil {
		mon.onUpdateURL(url)
	}
}

// URL implements HealthChecker.
func (mon *monitor) URL() *url.URL {
	return mon.url.Load()
}

// Config implements HealthChecker.
func (mon *monitor) Config() *health.HealthCheckConfig {
	return &mon.config
}

// Status implements HealthMonitor.
func (mon *monitor) Status() health.HealthStatus {
	return mon.status.Load()
}

// Uptime implements HealthMonitor.
func (mon *monitor) Uptime() time.Duration {
	return time.Since(mon.startTime)
}

// Latency implements HealthMonitor.
func (mon *monitor) Latency() time.Duration {
	res := mon.lastResult.Load()
	return res.Latency
}

// HealthySince returns the timestamp when the monitor last transitioned to
// healthy, or the zero time when it is not currently healthy.
func (mon *monitor) HealthySince() time.Time {
	ns := mon.healthySince.Load()
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

// LatencySample returns the most recent probe latency along with a monotonic
// probe sequence number so callers can deduplicate repeated reads between probes.
func (mon *monitor) LatencySample() (time.Duration, uint64) {
	seq := mon.probeSeq.Load()
	res := mon.lastResult.Load()
	return res.Latency, seq
}

// Detail implements HealthMonitor.
func (mon *monitor) Detail() string {
	res := mon.lastResult.Load()
	return res.Detail
}

// Name implements HealthMonitor.
func (mon *monitor) Name() string {
	parts := strings.Split(mon.service, "/")
	return parts[len(parts)-1]
}

// String implements fmt.Stringer of HealthMonitor.
func (mon *monitor) String() string {
	return mon.Name()
}

// MarshalJSON implements health.HealthMonitor.
func (mon *monitor) MarshalJSON() ([]byte, error) {
	res := mon.lastResult.Load()
	return (&health.HealthJSONRepr{
		Name:     mon.service,
		Config:   &mon.config,
		Status:   mon.status.Load(),
		Started:  mon.startTime,
		Uptime:   mon.Uptime(),
		Latency:  res.Latency,
		LastSeen: GetLastSeen(mon.service),
		Detail:   res.Detail,
		URL:      mon.url.Load(),
	}).MarshalJSON()
}

func (mon *monitor) checkUpdateHealth() error {
	logger := log.With().Str("name", mon.Name()).Logger()
	result, err := mon.checkHealth(mon.url.Load())

	var lastStatus health.HealthStatus
	switch {
	case err != nil:
		result = health.HealthCheckResult{Healthy: false, Detail: err.Error()}
		lastStatus = mon.status.Swap(health.StatusError)
		mon.healthySince.Store(0)
	case result.Healthy:
		lastStatus = mon.status.Swap(health.StatusHealthy)
		if lastStatus != health.StatusHealthy {
			mon.healthySince.Store(mon.now().UnixNano())
		}
		UpdateLastSeen(mon.service)
	default:
		lastStatus = mon.status.Swap(health.StatusUnhealthy)
		mon.healthySince.Store(0)
	}
	mon.lastResult.Store(result)
	mon.probeSeq.Add(1)

	if result.Healthy {
		if lastStatus != health.StatusHealthy {
			mon.numConsecFailures.Store(0)
			if mon.downNotificationSent.Load() { // Only notify if the service down has been notified
				mon.notifyServiceUp(&logger, &result)
				mon.downNotificationSent.Store(false) // Reset notification state when service comes back up
			}
		}
		return err
	}

	// notify once after threshold consecutive failures (retries < 0: immediately).
	// Inside a silence window the notification is deferred, not dropped:
	// downNotificationSent stays false so the next check after the window alerts.
	failureCount := mon.numConsecFailures.Add(1)
	if failureCount >= max(mon.config.Retries, 1) && !mon.downNotificationSent.Load() && !mon.config.IsSilenced(mon.now()) {
		mon.notifyServiceDown(&logger, &result)
		mon.downNotificationSent.Store(true)
	}

	return err
}

func (mon *monitor) notifyServiceUp(logger *zerolog.Logger, result *health.HealthCheckResult) {
	logger.Info().Msg("service is up")
	extras := mon.buildNotificationExtras(result)
	extras.Add("Ping", fmt.Sprintf("%d ms", result.Latency.Milliseconds()))
	mon.notifyFunc(&notif.LogMessage{
		Level: zerolog.InfoLevel,
		Title: "✅ Service is up ✅",
		Body:  extras,
		Color: notif.ColorSuccess,
	})
	if mon.task != nil {
		if history := events.FromCtx(mon.task.Context()); history != nil {
			history.Add(events.NewEvent(events.LevelInfo, "health", "service_up", mon))
		}
	}
}

func (mon *monitor) notifyServiceDown(logger *zerolog.Logger, result *health.HealthCheckResult) {
	logger.Warn().Str("detail", result.Detail).Msg("service went down")
	extras := mon.buildNotificationExtras(result)
	extras.Add("Last Seen", strutils.FormatLastSeen(GetLastSeen(mon.service)))
	mon.notifyFunc(&notif.LogMessage{
		Level: zerolog.WarnLevel,
		Title: "❌ Service went down ❌",
		Body:  extras,
		Color: notif.ColorError,
	})
	if mon.task != nil {
		if history := events.FromCtx(mon.task.Context()); history != nil {
			history.Add(events.NewEvent(events.LevelWarn, "health", "service_down", mon))
		}
	}
}

func (mon *monitor) buildNotificationExtras(result *health.HealthCheckResult) notif.FieldsBody {
	extras := notif.FieldsBody{
		{Name: "Service Name", Value: mon.service},
		{Name: "Time", Value: strutils.FormatTime(time.Now())},
	}
	if mon.url.Load() != nil {
		extras.Add("Service URL", mon.url.Load().String())
	}
	if result.Detail != "" {
		extras.Add("Detail", result.Detail)
	}
	return extras
}
