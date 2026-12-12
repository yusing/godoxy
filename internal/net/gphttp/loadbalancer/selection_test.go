package loadbalancer

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yusing/godoxy/internal/health"
	lbconfig "github.com/yusing/godoxy/internal/loadbalancer"
	nettypes "github.com/yusing/godoxy/internal/net/types"
	"github.com/yusing/godoxy/internal/types"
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
