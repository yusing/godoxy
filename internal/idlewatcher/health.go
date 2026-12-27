package idlewatcher

import (
	"context"
	"fmt"
	"time"

	"github.com/yusing/godoxy/internal/health"
	idlewatcher "github.com/yusing/godoxy/internal/idlewatcher/runtime"
	"github.com/yusing/goutils/task"
)

// Start implements health.HealthMonitor.
func (w *Watcher) Start(parent task.Parent) error {
	stop := context.AfterFunc(w.task.Context(), func() {
		if parent.Context().Err() == nil {
			parent.Finish(w.task.FinishCause())
		}
	})
	parent.OnCancel("detach_idlewatcher", func() { stop() })
	return nil
}

// Retain holds a watcher for a route or across a reload. The watcher itself
// owns its current dependencies, even if its routes started at different times.
func (w *Watcher) Retain() func() {
	watcherMapMu.Lock()
	w.refs++
	watcherMapMu.Unlock()
	return w.release
}

func (w *Watcher) release() {
	watcherMapMu.Lock()
	w.refs--
	if w.refs != 0 {
		watcherMapMu.Unlock()
		return
	}
	if watcherMap[w.Key()] == w {
		delete(watcherMap, w.Key())
	}
	deps := w.dependsOn
	watcherMapMu.Unlock()

	w.task.Finish(errCauseReload)
	for _, dep := range deps {
		dep.release()
	}
}

// Task implements health.HealthMonitor.
func (w *Watcher) Task() *task.Task {
	return w.task
}

// Finish implements health.HealthMonitor.
func (w *Watcher) Finish(reason any) {
	if w.stream != nil {
		w.stream.Close()
	}
}

// Name implements health.HealthMonitor.
func (w *Watcher) Name() string {
	return w.cfg.ContainerName()
}

// String implements health.HealthMonitor.
func (w *Watcher) String() string {
	return w.Name()
}

// Uptime implements health.HealthMonitor.
func (w *Watcher) Uptime() time.Duration {
	return 0
}

// Latency implements health.HealthMonitor.
func (w *Watcher) Latency() time.Duration {
	return 0
}

// SleepIn returns the remaining idle time before the watched container sleeps.
func (w *Watcher) SleepIn() time.Duration {
	if !w.ready() {
		return 0
	}
	lastReset := w.lastReset.Load()
	if lastReset.IsZero() {
		return 0
	}
	return max(time.Until(lastReset.Add(w.cfg.IdleTimeout)), 0)
}

// Status implements health.HealthMonitor.
func (w *Watcher) Status() health.HealthStatus {
	state := w.state.Load()
	if state.err != nil {
		return health.StatusError
	}
	if state.ready {
		return health.StatusHealthy
	}
	if state.status == idlewatcher.ContainerStatusRunning {
		return health.StatusStarting
	}
	return health.StatusNapping
}

// Detail implements health.HealthMonitor.
func (w *Watcher) Detail() string {
	state := w.state.Load()
	if state.err != nil {
		return state.err.Error()
	}
	if state.ready {
		return string(health.StatusHealthyStr)
	}
	if state.status == idlewatcher.ContainerStatusRunning {
		return string(health.StatusStartingStr)
	}
	return string(health.StatusNappingStr)
}

// MarshalJSON implements health.HealthMonitor.
func (w *Watcher) MarshalJSON() ([]byte, error) {
	url := w.hc.URL()
	if url.Port() == "0" {
		url = nil
	}
	var detail string
	if err := w.error(); err != nil {
		detail = err.Error()
	}
	return (&health.HealthJSONRepr{
		Name:   w.Name(),
		Status: w.Status(),
		Config: &health.HealthCheckConfig{
			Interval: idleWakerCheckInterval,
			Timeout:  idleWakerCheckTimeout,
		},
		URL:    url,
		Detail: detail,
	}).MarshalJSON()
}

func (w *Watcher) checkUpdateState() (ready bool, err error) {
	// the new container info not yet updated
	if w.hc.URL().Host == "" {
		return false, nil
	}

	state := w.state.Load()

	// Check if container has been starting for too long (timeout after WakeTimeout)
	if !state.startedAt.IsZero() {
		elapsed := time.Since(state.startedAt)
		if elapsed > w.cfg.WakeTimeout {
			err := fmt.Errorf("container failed to become ready within %v (started at %v, %d health check attempts)",
				w.cfg.WakeTimeout, state.startedAt, state.healthTries)
			w.l.Error().
				Dur("elapsed", elapsed).
				Time("started_at", state.startedAt).
				Int("health_tries", state.healthTries).
				Msg("container startup timeout")
			w.setError(err)
			return false, err
		}
	}

	res, err := w.hc.CheckHealth()
	if err != nil {
		w.l.Debug().Err(err).Msg("health check error")
		w.setError(err)
		return false, err
	}

	if res.Healthy {
		w.l.Debug().
			Dur("startup_time", time.Since(state.startedAt)).
			Int("health_tries", state.healthTries+1).
			Msg("container ready")
		w.setReady()
		return true, nil
	}

	// Health check failed, increment counter and log
	newHealthTries := state.healthTries + 1
	w.state.Store(&containerState{
		status:      state.status,
		ready:       false,
		err:         state.err,
		startedAt:   state.startedAt,
		healthTries: newHealthTries,
	})

	// log every 3 seconds
	const everyN = int(3 * time.Second / idleWakerCheckInterval)
	if newHealthTries%everyN == 0 {
		url := w.hc.URL()
		w.l.Debug().
			Int("health_tries", newHealthTries).
			Dur("elapsed", time.Since(state.startedAt)).
			Str("url", url.String()).
			Str("detail", res.Detail).
			Msg("health check failed, still starting")
	}

	return false, nil
}
