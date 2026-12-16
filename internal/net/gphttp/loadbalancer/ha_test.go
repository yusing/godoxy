package loadbalancer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/yusing/godoxy/internal/health"
	idlewatcher "github.com/yusing/godoxy/internal/idlewatcher/runtime"
	lbconfig "github.com/yusing/godoxy/internal/loadbalancer"
	nettypes "github.com/yusing/godoxy/internal/net/types"
	"github.com/yusing/godoxy/internal/notif"
	"github.com/yusing/godoxy/internal/types"
	"github.com/yusing/goutils/events"
	"github.com/yusing/goutils/http/reverseproxy"
	"github.com/yusing/goutils/task"
)

type mutableHealth struct {
	health.HealthMonitor
	mu           sync.RWMutex
	status       health.HealthStatus
	latency      time.Duration
	healthySince time.Time
	probeSeq     uint64
}

func newMutableHealth(status health.HealthStatus, latency time.Duration) *mutableHealth {
	return &mutableHealth{status: status, latency: latency}
}

func (m *mutableHealth) Status() health.HealthStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.status
}

func (m *mutableHealth) Latency() time.Duration {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.latency
}

func (m *mutableHealth) SetStatus(s health.HealthStatus) {
	m.mu.Lock()
	m.status = s
	m.mu.Unlock()
}

func (m *mutableHealth) SetLatency(d time.Duration) {
	m.mu.Lock()
	m.latency = d
	m.mu.Unlock()
}

func (m *mutableHealth) SetHealthySince(ts time.Time) {
	m.mu.Lock()
	m.healthySince = ts
	m.mu.Unlock()
}

func (m *mutableHealth) HealthySince() time.Time {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.healthySince
}

func (m *mutableHealth) SetLatencySample(d time.Duration, seq uint64) {
	m.mu.Lock()
	m.latency = d
	m.probeSeq = seq
	m.mu.Unlock()
}

func (m *mutableHealth) LatencySample() (time.Duration, uint64) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.latency, m.probeSeq
}

type wakeHandler struct {
	idlewatcher.Waker
	http.Handler
	woken atomic.Int32
}

func (w *wakeHandler) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	w.Handler.ServeHTTP(rw, r)
}

func (w *wakeHandler) Wake(context.Context) error {
	w.woken.Add(1)
	return nil
}

func newEchoServer(name, agentAddr string, priority int, mon health.HealthMonitor) types.LoadBalancerServer {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(name))
	})
	return NewServer(name, agentAddr, &nettypes.URL{Host: name}, 0, priority, h, mon)
}

func TestFailoverPriorityTiersAndPreferLocal(t *testing.T) {
	t.Parallel()

	lb := New(&lbconfig.Config{
		Link:        "ha-app",
		Mode:        lbconfig.ModeFailover,
		PreferLocal: true,
	})

	p0LocalA := newMutableHealth(health.StatusHealthy, 2*time.Millisecond)
	p0LocalB := newMutableHealth(health.StatusHealthy, 3*time.Millisecond)
	p0Remote := newMutableHealth(health.StatusHealthy, 20*time.Millisecond)
	p1Local := newMutableHealth(health.StatusHealthy, 5*time.Millisecond)

	lb.AddServer(newEchoServer("p0-local-b", "", 0, p0LocalB))
	lb.AddServer(newEchoServer("p0-local-a", "", 0, p0LocalA))
	lb.AddServer(newEchoServer("p0-remote", "agent-1:8890", 0, p0Remote))
	lb.AddServer(newEchoServer("p1-local", "", 1, p1Local))

	// Within tier 0, PreferLocal selects only local servers in deterministic RR sorted by Key().
	var got []string
	for range 4 {
		rec := httptest.NewRecorder()
		lb.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		require.Equal(t, http.StatusOK, rec.Code)
		got = append(got, rec.Body.String())
	}
	require.Equal(t, []string{"p0-local-a", "p0-local-b", "p0-local-a", "p0-local-b"}, got)

	// When local tier-0 servers fail, falls back to remote tier-0 before tier-1.
	p0LocalA.SetStatus(health.StatusUnhealthy)
	p0LocalB.SetStatus(health.StatusUnhealthy)
	rec := httptest.NewRecorder()
	lb.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	require.Equal(t, "p0-remote", rec.Body.String())

	// When all tier-0 servers fail, fails over immediately to tier-1.
	p0Remote.SetStatus(health.StatusUnhealthy)
	rec = httptest.NewRecorder()
	lb.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	require.Equal(t, "p1-local", rec.Body.String())

	// When all tiers fail, returns 503.
	p1Local.SetStatus(health.StatusUnhealthy)
	rec = httptest.NewRecorder()
	lb.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestFailoverHysteresisFailbackAndNotifications(t *testing.T) {
	t.Parallel()

	parent := task.GetTestTask(t)
	history := events.NewHistory()
	events.SetCtx(parent, history)
	var notifCount atomic.Int32
	webhookServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		notifCount.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(webhookServer.Close)
	dispatcher := notif.NewDispatcher(parent)
	dispatcher.RegisterProvider(&notif.NotificationConfig{
		ProviderName: notif.ProviderWebhook,
		Provider: &notif.Webhook{
			Name:     "test",
			URL:      webhookServer.URL,
			Format:   notif.LogFormatPlain,
			Payload:  "$title: $message",
			Method:   http.MethodPost,
			MIMEType: notif.MimeTypeText,
		},
	})
	notif.SetCtx(parent, dispatcher)

	lb := New(&lbconfig.Config{
		Link:          "ha-hysteresis",
		Mode:          lbconfig.ModeFailover,
		FailbackDelay: 30 * time.Second,
	})
	require.NoError(t, lb.Start(parent))

	curTime := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	f := lb.impl.(*failover)
	f.now = func() time.Time { return curTime }

	p0 := newMutableHealth(health.StatusHealthy, 2*time.Millisecond)
	p1 := newMutableHealth(health.StatusHealthy, 25*time.Millisecond)
	lb.AddServer(newEchoServer("primary", "", 0, p0))
	lb.AddServer(newEchoServer("secondary", "agent-1:8890", 1, p1))

	serve := func() string {
		rec := httptest.NewRecorder()
		lb.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		require.Equal(t, http.StatusOK, rec.Code)
		return rec.Body.String()
	}

	lbEvents := func() []events.Event {
		var out []events.Event
		for _, ev := range history.Get() {
			if ev.Category == "loadbalancer" {
				out = append(out, ev)
			}
		}
		return out
	}

	// Initial request establishes tier 0 without emitting a transition event.
	require.Equal(t, "primary", serve())
	require.Empty(t, lbEvents())

	// Primary goes down -> immediate failover to secondary + event + notification.
	p0.SetStatus(health.StatusUnhealthy)
	require.Equal(t, "secondary", serve())
	evts := lbEvents()
	require.Len(t, evts, 1)
	require.Equal(t, "failover", evts[0].Action)

	// Primary recovers -> stays on secondary during FailbackDelay.
	p0.SetStatus(health.StatusHealthy)
	require.Equal(t, "secondary", serve())
	curTime = curTime.Add(15 * time.Second)
	require.Equal(t, "secondary", serve())

	// Primary flaps unhealthy -> timer resets.
	p0.SetStatus(health.StatusUnhealthy)
	require.Equal(t, "secondary", serve())
	p0.SetStatus(health.StatusHealthy)
	curTime = curTime.Add(20 * time.Second)
	require.Equal(t, "secondary", serve()) // only 0s since new healthySince
	curTime = curTime.Add(29 * time.Second)
	require.Equal(t, "secondary", serve())

	// After full 30s continuous health -> fails back to primary.
	curTime = curTime.Add(2 * time.Second)
	require.Equal(t, "primary", serve())
	evts = lbEvents()
	require.Len(t, evts, 2)
	require.Equal(t, "failback", evts[1].Action)

	// Immediate bypass: primary goes down -> secondary active -> primary recovers -> secondary dies before delay.
	p0.SetStatus(health.StatusUnhealthy)
	require.Equal(t, "secondary", serve())
	p0.SetStatus(health.StatusHealthy)
	require.Equal(t, "secondary", serve())
	p1.SetStatus(health.StatusUnhealthy)
	require.Equal(t, "primary", serve())

	require.Eventually(t, func() bool {
		return notifCount.Load() >= 4
	}, time.Second, 10*time.Millisecond)
}

func TestFailoverStickyCookieFailback(t *testing.T) {
	t.Parallel()

	lb := New(&lbconfig.Config{
		Link:   "ha-sticky",
		Mode:   lbconfig.ModeFailover,
		Sticky: true,
	})
	require.Equal(t, lbconfig.StickyMaxAgeDefault, lb.StickyMaxAge)

	p0 := newMutableHealth(health.StatusUnhealthy, 2*time.Millisecond)
	p1 := newMutableHealth(health.StatusHealthy, 20*time.Millisecond)
	lb.AddServer(newEchoServer("primary", "", 0, p0))
	lb.AddServer(newEchoServer("secondary", "agent-1:8890", 1, p1))

	// Client lands on secondary and receives sticky cookie for secondary.
	rec := httptest.NewRecorder()
	lb.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	require.Equal(t, "secondary", rec.Body.String())
	cookies := rec.Result().Cookies()
	require.Len(t, cookies, 1)
	secondaryCookie := cookies[0]

	// Primary recovers (FailbackDelay == 0 -> immediate failback).
	p0.SetStatus(health.StatusHealthy)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(secondaryCookie)
	rec = httptest.NewRecorder()
	lb.ServeHTTP(rec, req)
	require.Equal(t, "primary", rec.Body.String())

	newCookies := rec.Result().Cookies()
	require.Len(t, newCookies, 1)
	require.NotEqual(t, secondaryCookie.Value, newCookies[0].Value)
}

func TestFailoverWakeEventsPathIsolation(t *testing.T) {
	t.Parallel()

	lb := New(&lbconfig.Config{
		Link: "ha-wake",
		Mode: lbconfig.ModeFailover,
	})

	primaryWake := &wakeHandler{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("primary"))
	})}
	secondaryWake := &wakeHandler{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("secondary"))
	})}

	p0Mon := newMutableHealth(health.StatusNapping, 0)
	p1Mon := newMutableHealth(health.StatusNapping, 0)
	lb.AddServer(NewServer("primary", "", &nettypes.URL{Host: "primary"}, 0, 0, primaryWake, p0Mon))
	lb.AddServer(NewServer("secondary", "agent-1:8890", &nettypes.URL{Host: "secondary"}, 0, 1, secondaryWake, p1Mon))

	rec := httptest.NewRecorder()
	lb.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, idlewatcher.WakeEventsPath, nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, int32(1), primaryWake.woken.Load())
	require.Equal(t, int32(0), secondaryWake.woken.Load())
}

func TestLowestLatencyEWMADeadbandAndIdling(t *testing.T) {
	t.Parallel()

	t.Run("ewma_and_deadband", func(t *testing.T) {
		lb := New(&lbconfig.Config{
			Link: "ll-test",
			Mode: lbconfig.ModeLowestLatency,
		})
		fastMon := newMutableHealth(health.StatusHealthy, 20*time.Millisecond)
		slowMon := newMutableHealth(health.StatusHealthy, 50*time.Millisecond)
		lb.AddServer(newEchoServer("fast", "", 0, fastMon))
		lb.AddServer(newEchoServer("slow", "agent-1:8890", 0, slowMon))

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		rec := httptest.NewRecorder()
		lb.ServeHTTP(rec, req)
		require.Equal(t, "fast", rec.Body.String())

		// Small jitter within deadband (<10ms and <20%): stays on fast.
		fastMon.SetLatency(25 * time.Millisecond)
		slowMon.SetLatency(18 * time.Millisecond)
		rec = httptest.NewRecorder()
		lb.ServeHTTP(rec, req)
		require.Equal(t, "fast", rec.Body.String())

		// Sustained big degradation on fast -> EWMA crosses deadband -> switches to slow.
		fastMon.SetLatency(150 * time.Millisecond)
		slowMon.SetLatency(10 * time.Millisecond)
		var switched bool
		for range 10 {
			rec = httptest.NewRecorder()
			lb.ServeHTTP(rec, req)
			if rec.Body.String() == "slow" {
				switched = true
				break
			}
		}
		require.True(t, switched, "expected lowestlatency to switch after sustained latency jump")
	})

	t.Run("idling_and_unmeasured_sorted_after_measured", func(t *testing.T) {
		lb := New(&lbconfig.Config{
			Link: "ll-idle",
			Mode: lbconfig.ModeLowestLatency,
		})
		napping := newMutableHealth(health.StatusNapping, 1*time.Millisecond)
		zeroLat := newMutableHealth(health.StatusHealthy, 0)
		measured := newMutableHealth(health.StatusHealthy, 40*time.Millisecond)

		lb.AddServer(newEchoServer("a-napping", "", 0, napping))
		lb.AddServer(newEchoServer("b-zero", "", 0, zeroLat))
		lb.AddServer(newEchoServer("c-measured", "agent-1:8890", 0, measured))

		rec := httptest.NewRecorder()
		lb.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		require.Equal(t, "c-measured", rec.Body.String())

		// When all are unmeasured, prefers local over remote with deterministic RR.
		measured.SetLatency(0)
		var picks []string
		for range 4 {
			rec = httptest.NewRecorder()
			lb.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
			picks = append(picks, rec.Body.String())
		}
		require.Equal(t, []string{"a-napping", "b-zero", "a-napping", "b-zero"}, picks)
	})

	t.Run("prefer_local", func(t *testing.T) {
		lb := New(&lbconfig.Config{
			Link:        "ll-local",
			Mode:        lbconfig.ModeLowestLatency,
			PreferLocal: true,
		})
		localMon := newMutableHealth(health.StatusHealthy, 30*time.Millisecond)
		remoteMon := newMutableHealth(health.StatusHealthy, 5*time.Millisecond)
		lb.AddServer(newEchoServer("local", "", 0, localMon))
		lb.AddServer(newEchoServer("remote", "agent-1:8890", 0, remoteMon))

		rec := httptest.NewRecorder()
		lb.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		require.Equal(t, "local", rec.Body.String())
	})
}

type funcTransport func(*http.Request) (*http.Response, error)

func (f funcTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newProxyServer(t *testing.T, name string, priority int, tr http.RoundTripper) types.LoadBalancerServer {
	t.Helper()
	u, err := url.Parse("http://" + name)
	require.NoError(t, err)
	rp := reverseproxy.NewReverseProxy(name, u, tr)
	return NewServer(name, "", &nettypes.URL{Scheme: "http", Host: name}, 0, priority, rp, newMutableHealth(health.StatusHealthy, 5*time.Millisecond))
}

func okResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestServeHTTPRetryOnConnect(t *testing.T) {
	t.Parallel()

	dialErr := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}

	t.Run("retries_dial_error_with_unread_post_body_and_cleans_sticky_cookie", func(t *testing.T) {
		lb := New(&lbconfig.Config{
			Link:   "retry-dial",
			Mode:   lbconfig.ModeFailover,
			Sticky: true,
		})
		var gotBody string
		var attempts []string
		lb.AddServer(newProxyServer(t, "p0-dead", 0, funcTransport(func(r *http.Request) (*http.Response, error) {
			attempts = append(attempts, "p0-dead")
			return nil, dialErr
		})))
		lb.AddServer(newProxyServer(t, "p1-alive", 1, funcTransport(func(r *http.Request) (*http.Response, error) {
			attempts = append(attempts, "p1-alive")
			b, _ := io.ReadAll(r.Body)
			gotBody = string(b)
			return okResponse("from-p1"), nil
		})))

		req := httptest.NewRequest(http.MethodPost, "http://example.com/submit", io.NopCloser(strings.NewReader("payload=123")))
		req.ContentLength = int64(len("payload=123"))
		req.GetBody = nil // explicitly non-replayable, relies on body being unread!
		rec := httptest.NewRecorder()
		lb.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, "from-p1", rec.Body.String())
		require.Equal(t, "payload=123", gotBody)
		require.Equal(t, []string{"p0-dead", "p1-alive"}, attempts)

		// Only one sticky cookie should be present (for p1-alive, not p0-dead).
		cookies := rec.Result().Cookies()
		require.Len(t, cookies, 1)
		require.Equal(t, hashServerKey("p1-alive"), cookies[0].Value)
	})

	t.Run("does_not_retry_when_body_already_read", func(t *testing.T) {
		lb := New(&lbconfig.Config{
			Link: "retry-read-body",
			Mode: lbconfig.ModeFailover,
		})
		var attempts []string
		lb.AddServer(newProxyServer(t, "p0-reads-then-fails", 0, funcTransport(func(r *http.Request) (*http.Response, error) {
			attempts = append(attempts, "p0")
			_, _ = io.ReadAll(r.Body)
			return nil, dialErr
		})))
		lb.AddServer(newProxyServer(t, "p1-backup", 1, funcTransport(func(r *http.Request) (*http.Response, error) {
			attempts = append(attempts, "p1")
			return okResponse("from-p1"), nil
		})))

		req := httptest.NewRequest(http.MethodPost, "http://example.com/submit", io.NopCloser(bytes.NewBufferString("important")))
		req.ContentLength = int64(len("important"))
		req.GetBody = nil
		rec := httptest.NewRecorder()
		lb.ServeHTTP(rec, req)

		require.Equal(t, http.StatusBadGateway, rec.Code)
		require.Equal(t, []string{"p0"}, attempts)
	})

	t.Run("retries_idempotent_empty_body_on_stale_conn_eof_and_econnreset", func(t *testing.T) {
		connResetErr := &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
		for _, errCase := range []error{io.EOF, connResetErr} {
			lb := New(&lbconfig.Config{
				Link: "retry-stale",
				Mode: lbconfig.ModeFailover,
			})
			lb.AddServer(newProxyServer(t, "p0-stale", 0, funcTransport(func(r *http.Request) (*http.Response, error) {
				return nil, errCase
			})))
			lb.AddServer(newProxyServer(t, "p1-ok", 1, funcTransport(func(r *http.Request) (*http.Response, error) {
				return okResponse("ok"), nil
			})))

			// GET retries
			rec := httptest.NewRecorder()
			lb.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://example.com/", nil))
			require.Equal(t, http.StatusOK, rec.Code)

			// POST does NOT retry on stale-conn EOF/ECONNRESET
			rec = httptest.NewRecorder()
			lb.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "http://example.com/", nil))
			require.Equal(t, http.StatusBadGateway, rec.Code)
		}
	})

	t.Run("respects_retry_on_connect_false", func(t *testing.T) {
		disabled := false
		lb := New(&lbconfig.Config{
			Link:           "retry-disabled",
			Mode:           lbconfig.ModeFailover,
			RetryOnConnect: &disabled,
		})
		var attempts int
		lb.AddServer(newProxyServer(t, "p0-dead", 0, funcTransport(func(r *http.Request) (*http.Response, error) {
			attempts++
			return nil, dialErr
		})))
		lb.AddServer(newProxyServer(t, "p1-ok", 1, funcTransport(func(r *http.Request) (*http.Response, error) {
			attempts++
			return okResponse("ok"), nil
		})))

		rec := httptest.NewRecorder()
		lb.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://example.com/", nil))
		require.Equal(t, http.StatusBadGateway, rec.Code)
		require.Equal(t, 1, attempts)
	})

	t.Run("omits_hook_on_final_attempt_and_caps_at_3", func(t *testing.T) {
		lb := New(&lbconfig.Config{
			Link: "retry-cap",
			Mode: lbconfig.ModeFailover,
		})
		var attempts int
		for i := range 4 {
			name := "srv-" + string(rune('a'+i))
			lb.AddServer(newProxyServer(t, name, i, funcTransport(func(r *http.Request) (*http.Response, error) {
				attempts++
				return nil, dialErr
			})))
		}

		rec := httptest.NewRecorder()
		lb.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://example.com/", nil))
		require.Equal(t, http.StatusBadGateway, rec.Code)
		require.Equal(t, 3, attempts)
	})
}

func TestUpdateConfigIfNeededMergesFields(t *testing.T) {
	t.Parallel()

	lb := New(&lbconfig.Config{Link: "merge"})
	disabled := false
	lb.UpdateConfigIfNeeded(&lbconfig.Config{
		Link:           "merge",
		Mode:           lbconfig.ModeFailover,
		Sticky:         true,
		PreferLocal:    true,
		RetryOnConnect: &disabled,
		FailbackDelay:  45 * time.Second,
	})

	require.Equal(t, lbconfig.ModeFailover, lb.Mode)
	require.True(t, lb.Sticky)
	require.Equal(t, lbconfig.StickyMaxAgeDefault, lb.StickyMaxAge)
	require.True(t, lb.PreferLocal)
	require.False(t, lb.RetryOnConnectEnabled())
	require.Equal(t, 45*time.Second, lb.FailbackDelay)
}

func TestNilHealthMonitorAndMeanLatency(t *testing.T) {
	t.Parallel()

	lb := New(&lbconfig.Config{Link: "lat", Mode: lbconfig.ModeRoundRobin})
	lb.AddServer(NewServer("nil-mon", "", &nettypes.URL{Host: "nil-mon"}, 0, 0, http.NotFoundHandler(), nil))
	lb.AddServer(NewServer("s1", "", &nettypes.URL{Host: "s1"}, 0, 0, http.NotFoundHandler(), newMutableHealth(health.StatusHealthy, 10*time.Millisecond)))
	lb.AddServer(NewServer("s2", "", &nettypes.URL{Host: "s2"}, 0, 0, http.NotFoundHandler(), newMutableHealth(health.StatusHealthy, 30*time.Millisecond)))

	require.Len(t, lb.availServers(), 3)
	require.Equal(t, 20*time.Millisecond, lb.Latency())
}

func TestFailoverAndLowestLatencyConcurrentRace(t *testing.T) {
	t.Parallel()

	for _, mode := range []lbconfig.Mode{lbconfig.ModeFailover, lbconfig.ModeLowestLatency} {
		t.Run(string(mode), func(t *testing.T) {
			lb := New(&lbconfig.Config{
				Link:          "race-" + string(mode),
				Mode:          mode,
				PreferLocal:   true,
				FailbackDelay: 5 * time.Millisecond,
			})
			h1 := newMutableHealth(health.StatusHealthy, 10*time.Millisecond)
			h2 := newMutableHealth(health.StatusHealthy, 25*time.Millisecond)
			s1 := newEchoServer("s1", "", 0, h1)
			s2 := newEchoServer("s2", "agent-1:8890", 1, h2)
			lb.AddServer(s1)
			lb.AddServer(s2)

			var wg sync.WaitGroup
			for range 8 {
				wg.Go(func() {
					for range 50 {
						rec := httptest.NewRecorder()
						lb.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
					}
				})
			}
			wg.Go(func() {
				for i := range 20 {
					if i%2 == 0 {
						h1.SetStatus(health.StatusUnhealthy)
						h2.SetLatency(5 * time.Millisecond)
					} else {
						h1.SetStatus(health.StatusHealthy)
						h2.SetLatency(50 * time.Millisecond)
					}
					time.Sleep(time.Millisecond)
				}
			})
			wg.Wait()
		})
	}
}

type errRoundTripper struct{ err error }

func (e errRoundTripper) RoundTrip(*http.Request) (*http.Response, error) { return nil, e.err }

func TestRetrySuppressesBufferedRuleFlushAndIsolatesRequestMutations(t *testing.T) {
	t.Parallel()

	refusedErr := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	var backupSawPath string
	var backupSawHeader string

	// Primary simulates a route with request-rewriting middleware and a deferred
	// response-phase rule flush that would otherwise commit HTTP 200 on return.
	primaryHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.URL.Path = "/api" + r.URL.Path
		r.Header.Set("X-Rewritten", "primary")
		w.Header().Set("X-Primary-Pre", "leaked")
		defer func() {
			if types.IsRetrySuppressed(r.Context()) {
				return
			}
			w.Header().Set("X-Primary-Rule", "leaked")
			w.WriteHeader(http.StatusOK)
		}()
		rp := reverseproxy.NewReverseProxy("primary", &url.URL{Scheme: "http", Host: "127.0.0.1:1"}, errRoundTripper{err: refusedErr})
		rp.ServeHTTP(w, r)
	})
	backupHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.URL.Path = "/api" + r.URL.Path
		backupSawPath = r.URL.Path
		backupSawHeader = r.Header.Get("X-Rewritten")
		w.Header().Set("Location", "/redirected")
		w.WriteHeader(http.StatusFound)
	})

	retryTrue := true
	lb := New(&lbconfig.Config{
		Link:           "retry-isolation",
		Mode:           lbconfig.ModeFailover,
		RetryOnConnect: &retryTrue,
	})
	u1 := nettypes.NewURL(&url.URL{Scheme: "http", Host: "10.0.0.1:8080"})
	u2 := nettypes.NewURL(&url.URL{Scheme: "http", Host: "10.0.0.2:8080"})
	lb.AddServer(NewServer("primary", "", u1, 1, 0, primaryHandler, newMutableHealth(health.StatusHealthy, 10*time.Millisecond)))
	lb.AddServer(NewServer("backup", "", u2, 1, 1, backupHandler, newMutableHealth(health.StatusHealthy, 10*time.Millisecond)))

	req := httptest.NewRequest(http.MethodGet, "/items", nil)
	rec := httptest.NewRecorder()
	lb.ServeHTTP(rec, req)

	require.Equal(t, http.StatusFound, rec.Code)
	require.Equal(t, "/redirected", rec.Header().Get("Location"))
	require.Empty(t, rec.Header().Get("X-Primary-Pre"))
	require.Empty(t, rec.Header().Get("X-Primary-Rule"))
	require.Equal(t, "/api/items", backupSawPath)
	require.Empty(t, backupSawHeader)
}

func TestFailoverRespectsHealthySinceTransitionsBetweenRequests(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	lb := New(&lbconfig.Config{
		Link:          "failover-transition",
		Mode:          lbconfig.ModeFailover,
		FailbackDelay: 30 * time.Second,
	})
	f := lb.impl.(*failover)
	f.now = func() time.Time { return now }

	hPrimary := newMutableHealth(health.StatusUnhealthy, 10*time.Millisecond)
	hBackup := newMutableHealth(health.StatusHealthy, 20*time.Millisecond)
	hBackup.SetHealthySince(now.Add(-time.Minute))

	lb.AddServer(newEchoServer("primary", "", 0, hPrimary))
	lb.AddServer(newEchoServer("backup", "", 1, hBackup))

	// Initial request activates backup while primary is down.
	rec := httptest.NewRecorder()
	lb.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	require.Equal(t, "backup", rec.Body.String())

	// Primary recovers at 12:00:00, then fails at 12:00:10 and recovers again at 12:00:35
	// with no intervening request after the first observation.
	hPrimary.SetStatus(health.StatusHealthy)
	hPrimary.SetHealthySince(now)
	rec = httptest.NewRecorder()
	lb.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	require.Equal(t, "backup", rec.Body.String())

	// Health monitor updates HealthySince to 12:00:35 after an outage between requests.
	hPrimary.SetHealthySince(now.Add(35 * time.Second))
	now = now.Add(36 * time.Second)
	rec = httptest.NewRecorder()
	lb.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	require.Equal(t, "backup", rec.Body.String(), "should not fail back only 1s after latest recovery")

	// Once 30s have elapsed since 12:00:35 (at 12:01:05), fail back to primary.
	now = now.Add(29 * time.Second)
	rec = httptest.NewRecorder()
	lb.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	require.Equal(t, "primary", rec.Body.String())
}

func TestMemberConfigReloadRecomputesGroupSettings(t *testing.T) {
	t.Parallel()

	retryTrue := true
	retryFalse := false

	cfgPrimary := &lbconfig.Config{
		Link:           "reload-group",
		Mode:           lbconfig.ModeFailover,
		RetryOnConnect: &retryTrue,
		FailbackDelay:  30 * time.Second,
	}
	cfgStandby := &lbconfig.Config{
		Link: "reload-group",
		Mode: lbconfig.ModeFailover,
	}

	lb := New(cfgPrimary)
	sPrimary1 := newEchoServer("primary", "", 0, newMutableHealth(health.StatusHealthy, 10*time.Millisecond))
	sStandby := newEchoServer("standby", "", 1, newMutableHealth(health.StatusHealthy, 10*time.Millisecond))
	lb.AddServerWithConfig(sPrimary1, cfgPrimary)
	lb.AddServerWithConfig(sStandby, cfgStandby)

	require.True(t, lb.RetryOnConnectEnabled())
	require.Equal(t, 30*time.Second, lb.FailbackDelay)

	// Reload primary route with retry_on_connect: false and failback_delay: 5s while standby remains.
	cfgPrimaryUpdated := &lbconfig.Config{
		Link:           "reload-group",
		Mode:           lbconfig.ModeFailover,
		RetryOnConnect: &retryFalse,
		FailbackDelay:  5 * time.Second,
	}
	lb.RemoveServer(sPrimary1)
	sPrimary2 := newEchoServer("primary", "", 0, newMutableHealth(health.StatusHealthy, 10*time.Millisecond))
	lb.AddServerWithConfig(sPrimary2, cfgPrimaryUpdated)

	require.False(t, lb.RetryOnConnectEnabled())
	require.Equal(t, 5*time.Second, lb.FailbackDelay)
}

func TestLowestLatencyDeduplicatesProbeSequenceAcrossRequestBurst(t *testing.T) {
	t.Parallel()

	lb := New(&lbconfig.Config{
		Link: "ll-burst",
		Mode: lbconfig.ModeLowestLatency,
	})
	h1 := newMutableHealth(health.StatusHealthy, 20*time.Millisecond)
	h2 := newMutableHealth(health.StatusHealthy, 40*time.Millisecond)
	h1.SetLatencySample(20*time.Millisecond, 1)
	h2.SetLatencySample(40*time.Millisecond, 1)

	s1 := newEchoServer("s1", "", 0, h1)
	s2 := newEchoServer("s2", "", 0, h2)
	lb.AddServer(s1)
	lb.AddServer(s2)

	// Initial selection picks s1 (20ms vs 40ms).
	rec := httptest.NewRecorder()
	lb.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	require.Equal(t, "s1", rec.Body.String())

	// One bad probe on s1 (60ms, seq=2) moves EWMA to 0.3*60 + 0.7*20 = 32ms (< 40ms).
	// A burst of 10 requests before the next probe must not re-apply the same sample.
	h1.SetLatencySample(60*time.Millisecond, 2)
	for range 10 {
		rec = httptest.NewRecorder()
		lb.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		require.Equal(t, "s1", rec.Body.String())
	}
}
