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
	cfg := &agent.AgentConfig{Addr: remote.Listener.Addr().String()}
	cfg.Name = "remote"
	cfg.Version = version.New(0, 28, 1)
	cfg.TLSConfig().RootCAs = x509.NewCertPool()
	cfg.TLSConfig().RootCAs.AddCert(remote.Certificate())
	cfg.TLSConfig().ServerName = remote.Certificate().DNSNames[0]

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
