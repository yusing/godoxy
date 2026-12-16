package monitor

import (
	"errors"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/yusing/godoxy/internal/health"
	"github.com/yusing/goutils/task"
)

func TestNextErrorBackoff(t *testing.T) {
	t.Parallel()

	const capLimit = 30 * time.Second
	require.Equal(t, 5*time.Second, nextErrorBackoff(5*time.Second, 0, capLimit))
	require.Equal(t, 10*time.Second, nextErrorBackoff(5*time.Second, 1, capLimit))
	require.Equal(t, 20*time.Second, nextErrorBackoff(5*time.Second, 2, capLimit))
	require.Equal(t, 30*time.Second, nextErrorBackoff(5*time.Second, 3, capLimit))
	require.Equal(t, 30*time.Second, nextErrorBackoff(5*time.Second, 10, capLimit))
	require.Equal(t, 60*time.Second, nextErrorBackoff(60*time.Second, 2, capLimit))
}

func TestMonitorRecoversAfterMoreThanFiveErrors(t *testing.T) {
	origJitter := healthMonitorJitterDelay
	origCap := maxErrorBackoff
	healthMonitorJitterDelay = func() time.Duration { return 0 }
	maxErrorBackoff = 25 * time.Millisecond
	t.Cleanup(func() {
		healthMonitorJitterDelay = origJitter
		maxErrorBackoff = origCap
	})

	var calls atomic.Int32
	mon := &monitor{}
	mon.init(&url.URL{Scheme: "http", Host: "agent-target"}, health.HealthCheckConfig{
		Interval: 5 * time.Millisecond,
		Timeout:  50 * time.Millisecond,
	}, func(*url.URL) (health.HealthCheckResult, error) {
		n := calls.Add(1)
		if n <= 7 {
			return health.HealthCheckResult{}, errors.New("agent unreachable")
		}
		return health.HealthCheckResult{Healthy: true, Detail: "recovered", Latency: 5 * time.Millisecond}, nil
	})

	parent := task.GetTestTask(t)
	require.NoError(t, mon.Start(parent))

	require.Eventually(t, func() bool {
		return calls.Load() >= 8 && mon.Status() == health.StatusHealthy && mon.Detail() == "recovered"
	}, 2*time.Second, 5*time.Millisecond)

	require.NoError(t, mon.Task().Context().Err(), "monitor task should stay alive after >5 errors")
	require.Equal(t, health.StatusHealthy, mon.Status())
	require.Equal(t, "recovered", mon.Detail())
}
