package loadbalancer

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestModeValidateUpdate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in   Mode
		want Mode
		ok   bool
	}{
		{"", ModeUnset, true},
		{"roundrobin", ModeRoundRobin, true},
		{"round_robin", ModeRoundRobin, true},
		{"leastconn", ModeLeastConn, true},
		{"least_conn", ModeLeastConn, true},
		{"iphash", ModeIPHash, true},
		{"ip_hash", ModeIPHash, true},
		{"failover", ModeFailover, true},
		{"FAILOVER", ModeFailover, true},
		{"lowestlatency", ModeLowestLatency, true},
		{"lowest_latency", ModeLowestLatency, true},
		{"LOWEST_LATENCY", ModeLowestLatency, true},
		{"bogus", ModeRoundRobin, false},
	}

	for _, tc := range tests {
		m := tc.in
		ok := m.ValidateUpdate()
		require.Equal(t, tc.ok, ok, "input=%q", tc.in)
		require.Equal(t, tc.want, m, "input=%q", tc.in)
	}
}

func TestRetryOnConnectEnabled(t *testing.T) {
	t.Parallel()

	var nilCfg *Config
	require.True(t, nilCfg.RetryOnConnectEnabled())
	require.True(t, (&Config{}).RetryOnConnectEnabled())

	tr := true
	fa := false
	require.True(t, (&Config{RetryOnConnect: &tr}).RetryOnConnectEnabled())
	require.False(t, (&Config{RetryOnConnect: &fa}).RetryOnConnectEnabled())
}
