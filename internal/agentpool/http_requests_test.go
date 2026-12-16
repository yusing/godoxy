package agentpool

import (
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/yusing/godoxy/agent/pkg/agent"
)

func TestAgentDoHealthCheckPreservesOuterRTT(t *testing.T) {
	t.Parallel()

	ca, serverPEM, clientPEM, err := agent.NewAgent()
	require.NoError(t, err)
	cert, err := serverPEM.ToTLSCert()
	require.NoError(t, err)

	const simulatedRTT = 40 * time.Millisecond
	agentServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case agent.APIEndpointBase + agent.EndpointHealth:
			time.Sleep(simulatedRTT)
			w.Header().Set("Content-Type", "application/json")
			// Agent reports a 1ms local probe duration; outer RTT must win.
			_, _ = io.WriteString(w, `{"healthy":true,"detail":"ok","latency":1000000}`)
		case agent.APIEndpointBase + agent.EndpointName:
			_, _ = io.WriteString(w, "rtt-agent")
		case agent.APIEndpointBase + agent.EndpointVersion:
			_, _ = io.WriteString(w, "v0.0.1")
		default:
			http.NotFound(w, r)
		}
	}))
	agentServer.TLS = &tls.Config{Certificates: []tls.Certificate{*cert}}
	agentServer.StartTLS()
	t.Cleanup(agentServer.Close)

	cfg := &agent.AgentConfig{Addr: agentServer.Listener.Addr().String()}
	require.NoError(t, cfg.InitWithCerts(t.Context(), ca.Cert, clientPEM.Cert, clientPEM.Key))

	pool := NewPool()
	require.True(t, pool.Add(cfg))
	remoteAgent, ok := pool.Get(cfg.Addr)
	require.True(t, ok)

	res, err := remoteAgent.DoHealthCheck(time.Second, "scheme=http&host=127.0.0.1&port=80")
	require.NoError(t, err)
	require.True(t, res.Healthy)
	require.GreaterOrEqual(t, res.Latency, simulatedRTT)
}
