package loadbalancer

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yusing/godoxy/internal/health"
	lbconfig "github.com/yusing/godoxy/internal/loadbalancer"
	nettypes "github.com/yusing/godoxy/internal/net/types"
	"github.com/yusing/godoxy/internal/types"
	"github.com/yusing/goutils/task"
)

type backendHealth struct {
	health.HealthMonitor
	status health.HealthStatus
}

func (m *backendHealth) Status() health.HealthStatus { return m.status }

func TestLoadBalancerConfiguredMode(t *testing.T) {
	t.Run("ip_hash", func(t *testing.T) {
		cfg := &lbconfig.Config{Mode: "ip_hash"}
		lb := New(cfg)
		servers := types.LoadBalancerServers{
			&server{url: &nettypes.URL{Host: "first"}},
			&server{url: &nettypes.URL{Host: "second"}},
		}
		for _, srv := range servers {
			lb.AddServer(srv)
		}
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = "127.0.0.1:4101"
		first := lb.ChooseServer(servers, req)
		require.NotNil(t, first)
		req.RemoteAddr = "127.0.0.1:4102"
		require.Same(t, first, lb.ChooseServer(servers, req))
		require.Equal(t, lbconfig.Mode("ip_hash"), cfg.Mode)
	})

	t.Run("least_conn", func(t *testing.T) {
		lb := New(&lbconfig.Config{Mode: "least_conn"})
		monitor := &backendHealth{status: health.StatusHealthy}
		idle := &server{url: &nettypes.URL{Host: "idle"}, HealthMonitor: monitor}
		busy := &server{url: &nettypes.URL{Host: "busy"}, HealthMonitor: monitor}
		busy.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNoContent)
			lb.AddServer(idle)
			for range 2 {
				require.Same(t, idle, lb.ChooseServer(types.LoadBalancerServers{busy, idle}, r))
			}
		})
		lb.AddServer(busy)
		rec := httptest.NewRecorder()
		lb.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
		require.Equal(t, http.StatusNoContent, rec.Code)
	})
}

func TestIPHashUsesHealthyPeer(t *testing.T) {
	for _, sticky := range []bool{false, true} {
		t.Run(fmt.Sprintf("sticky=%t", sticky), func(t *testing.T) {
			lb := New(&lbconfig.Config{Mode: lbconfig.ModeIPHash, Sticky: sticky})
			first := &backendHealth{status: health.StatusUnhealthy}
			second := &backendHealth{status: health.StatusHealthy}
			for name, monitor := range map[string]*backendHealth{"down": first, "up": second} {
				h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = w.Write([]byte(name))
				})
				lb.AddServer(NewServer(name, "", &nettypes.URL{Host: name}, 0, 0, h, monitor))
			}

			for i := 1; i <= 16; i++ {
				req := httptest.NewRequest("GET", "/", nil)
				req.RemoteAddr = fmt.Sprintf("127.0.0.%d:1234", i)
				rec := httptest.NewRecorder()
				lb.ServeHTTP(rec, req)
				require.Equal(t, http.StatusOK, rec.Code)
				require.Equal(t, "up", rec.Body.String())
				if sticky {
					cookies := rec.Result().Cookies()
					require.Len(t, cookies, 1)
					req.AddCookie(cookies[0])
					selected := getStickyServer(req, lb.availServers())
					require.NotNil(t, selected)
					require.Equal(t, "up", selected.Name())
				}
			}
			second.status = health.StatusUnhealthy
			rec := httptest.NewRecorder()
			lb.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		})
	}
}

func TestIPHashBackendRemoval(t *testing.T) {
	lb := New(&lbconfig.Config{Mode: "ip_hash", Link: "shared"})
	require.NoError(t, lb.Start(task.GetTestTask(t)))
	monitor := &backendHealth{status: health.StatusHealthy}
	var backends types.LoadBalancerServers
	for _, host := range []string{"first", "second", "third"} {
		srv := &server{url: &nettypes.URL{Host: host}, HealthMonitor: monitor}
		lb.AddServer(srv)
		backends = append(backends, srv)
	}
	lb.RemoveServer(backends[2])
	lb.RemoveServer(backends[1])
	req := httptest.NewRequest("GET", "/", nil)
	require.Same(t, backends[0], lb.ChooseServer(lb.availServers(), req))
	lb.RemoveServer(backends[0])
	require.Error(t, lb.Task().Context().Err())
}
