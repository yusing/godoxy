package routeimpl_test

import (
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yusing/godoxy/agent/pkg/agent"
	"github.com/yusing/godoxy/agent/pkg/agentproxy"
	"github.com/yusing/godoxy/internal/agentpool"
	"github.com/yusing/godoxy/internal/entrypoint"
	"github.com/yusing/godoxy/internal/health"
	"github.com/yusing/godoxy/internal/loadbalancer"
	"github.com/yusing/godoxy/internal/route"
	"github.com/yusing/godoxy/internal/routing"
	"github.com/yusing/goutils/task"
	"github.com/yusing/goutils/version"
)

func TestExplicitAgentProxy(t *testing.T) {
	direct := httptest.NewServer(http.NotFoundHandler())
	defer direct.Close()
	remote := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		cfg, err := agentproxy.ConfigFromHeaders(req.Header)
		if err != nil || cfg.Host != direct.Listener.Addr().String() || cfg.Scheme != "http" {
			http.Error(w, "bad upstream", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer remote.Close()
	cfg := testAgentConfig(remote, "remote")

	parent := task.GetTestTask(t)
	agents := agentpool.NewPool()
	agents.Add(cfg)
	agentpool.SetCtx(parent, agents)
	entrypoint.SetCtx(parent, newTestEntrypoint())
	for _, ref := range []string{cfg.Name, cfg.Addr} {
		r := &route.Route{Alias: "app", Agent: ref, Scheme: route.SchemeHTTP, Host: "127.0.0.1",
			HealthCheck: health.HealthCheckConfig{Disable: true}}
		r.Port.Proxy = direct.Listener.Addr().(*net.TCPAddr).Port
		require.NoError(t, r.ValidateContext(parent.Context()))
		require.NoError(t, r.Start(parent))
		rec := httptest.NewRecorder()
		r.Impl().(routing.HTTPRoute).ServeHTTP(rec, httptest.NewRequest("GET", "http://app/", nil))
		r.FinishAndWait(nil)
		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	}
}

func testAgentConfig(remote *httptest.Server, name string) *agent.AgentConfig {
	cfg := &agent.AgentConfig{Addr: remote.Listener.Addr().String()}
	cfg.Name = name
	cfg.Version = version.New(0, 28, 1)
	cfg.TLSConfig().RootCAs = x509.NewCertPool()
	cfg.TLSConfig().RootCAs.AddCert(remote.Certificate())
	cfg.TLSConfig().ServerName = remote.Certificate().DNSNames[0]
	return cfg
}

func TestLoadBalancerKeepsSameHostOnDifferentAgents(t *testing.T) {
	parent := task.GetTestTask(t)
	ep := newTestEntrypoint()
	entrypoint.SetCtx(parent, ep)
	agents := agentpool.NewPool()
	agentpool.SetCtx(parent, agents)
	for _, name := range []string{"east", "west"} {
		remote := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == agent.APIEndpointBase+agent.EndpointHealth {
				_, _ = w.Write([]byte(`{"healthy":true}`))
				return
			}
			_, _ = w.Write([]byte(name))
		}))
		t.Cleanup(remote.Close)
		require.True(t, agents.Add(testAgentConfig(remote, name)))
	}

	start := func(alias, agentName string) *route.Route {
		t.Helper()
		r := &route.Route{Alias: alias, Agent: agentName, Scheme: route.SchemeHTTP,
			Host: "127.0.0.1", Port: route.Port{Proxy: 8080},
			LoadBalance: &loadbalancer.Config{Link: "shared"}}
		require.NoError(t, r.ValidateContext(parent.Context()))
		require.NoError(t, r.Start(parent))
		return r
	}
	east := start("first", "east")
	west := start("second", "west")
	link, ok := ep.httpRoutes.Get("shared")
	require.True(t, ok)
	require.Equal(t, "2/2 servers are healthy", link.HealthMonitor().Detail())

	replacement := start("third", "east")
	east.FinishAndWait(nil)
	require.Equal(t, "2/2 servers are healthy", link.HealthMonitor().Detail())
	replacement.FinishAndWait(nil)
	require.Equal(t, "1/1 servers are healthy", link.HealthMonitor().Detail())
	rec := httptest.NewRecorder()
	link.ServeHTTP(rec, httptest.NewRequest("GET", "http://shared/", nil))
	require.Equal(t, "west", rec.Body.String())
	west.FinishAndWait(nil)
	require.Error(t, link.Task().Context().Err())
	require.Equal(t, health.StatusUnknown, link.HealthMonitor().Status())
}
