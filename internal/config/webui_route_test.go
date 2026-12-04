package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yusing/godoxy/internal/common"
	configtypes "github.com/yusing/godoxy/internal/config/types"
	"github.com/yusing/godoxy/internal/routing"
)

func setupFakeWebUIDist(t *testing.T) {
	t.Helper()
	tmpDir := t.TempDir()
	distDir := filepath.Join(tmpDir, "webui", "dist", "client")
	require.NoError(t, os.MkdirAll(distDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(distDir, "_shell.html"), []byte("<!doctype html><html><body>godoxy</body></html>"), 0o644))
	t.Chdir(tmpDir)
}

func TestInitWebUIRouteMultipleAliases(t *testing.T) {
	setupFakeWebUIDist(t)

	previousHTTPAddr := common.ProxyHTTPAddr
	previousHTTPSAddr := common.ProxyHTTPSAddr
	common.ProxyHTTPAddr = "127.0.0.1:0"
	common.ProxyHTTPSAddr = ""
	t.Cleanup(func() {
		common.ProxyHTTPAddr = previousHTTPAddr
		common.ProxyHTTPSAddr = previousHTTPSAddr
	})

	state := NewState()
	t.Cleanup(func() { state.Stop(nil) })
	state.Config = configtypes.DefaultConfig()
	state.WebUI.Aliases = []string{"proxy-1", "proxy", "PROXY-1", " proxy-2 "}
	require.NoError(t, state.initEntrypoint())

	require.NoError(t, state.initWebUIRoute())

	webuiProvider, ok := state.providers.Load("webui")
	require.True(t, ok)
	require.Equal(t, 3, webuiProvider.NumRoutes())

	expectedAliases := []string{"proxy-1", "proxy", "proxy-2"}
	seenProviderRoutes := make(map[routing.Route]string, len(expectedAliases))
	for _, alias := range expectedAliases {
		r, ok := webuiProvider.GetRoute(alias)
		require.True(t, ok, "expected provider route for alias %q", alias)
		require.Equal(t, alias, r.Key())
		require.Equal(t, alias, r.Name())
		if prev, dup := seenProviderRoutes[r]; dup {
			t.Fatalf("aliases %q and %q share the same route instance", prev, alias)
		}
		seenProviderRoutes[r] = alias
	}

	report := state.ActivateProviders(state.Task())
	require.Equal(t, 3, report.ActiveRoutes)
	require.Zero(t, report.FailedProviders)

	for _, alias := range expectedAliases {
		r, ok := state.entrypoint.HTTPRoutes().Get(alias)
		require.True(t, ok, "expected entrypoint HTTP route for alias %q", alias)
		require.Equal(t, alias, r.Key())
	}
}

func TestInitWebUIRouteMultipleLegacyAliases(t *testing.T) {
	setupFakeWebUIDist(t)

	previousHTTPAddr := common.ProxyHTTPAddr
	previousHTTPSAddr := common.ProxyHTTPSAddr
	previousLegacyAliases := common.FrontendAliasesLegacy
	common.ProxyHTTPAddr = "127.0.0.1:0"
	common.ProxyHTTPSAddr = ""
	common.FrontendAliasesLegacy = []string{"ui-1", "ui-2"}
	t.Cleanup(func() {
		common.ProxyHTTPAddr = previousHTTPAddr
		common.ProxyHTTPSAddr = previousHTTPSAddr
		common.FrontendAliasesLegacy = previousLegacyAliases
	})

	state := NewState()
	t.Cleanup(func() { state.Stop(nil) })
	state.Config = configtypes.DefaultConfig()
	state.WebUI.Aliases = nil
	require.NoError(t, state.initEntrypoint())

	require.NoError(t, state.initWebUIRoute())

	report := state.ActivateProviders(state.Task())
	require.Equal(t, 2, report.ActiveRoutes)

	r1, ok := state.entrypoint.HTTPRoutes().Get("ui-1")
	require.True(t, ok)
	r2, ok := state.entrypoint.HTTPRoutes().Get("ui-2")
	require.True(t, ok)
	require.NotSame(t, r1, r2)
}
