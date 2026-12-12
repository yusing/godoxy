package entrypoint

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yusing/godoxy/internal/common"
	"github.com/yusing/godoxy/internal/docker"
	"github.com/yusing/godoxy/internal/route"
)

func TestHTTPRouteCancellationKeepsPreferredOwner(t *testing.T) {
	oldHTTP, oldHTTPS := common.ProxyHTTPAddr, common.ProxyHTTPSAddr
	common.ProxyHTTPAddr, common.ProxyHTTPSAddr = "127.0.0.1:0", ""
	t.Cleanup(func() { common.ProxyHTTPAddr, common.ProxyHTTPSAddr = oldHTTP, oldHTTPS })
	ep := NewTestEntrypoint(t, nil)
	defer ep.Task().FinishAndWait(nil)
	ep.ShortLinkMatcher().SetDefaultDomainSuffix("example.test")
	for _, dockerFirst := range []bool{true, false} {
		alias := "app"
		local := &testHTTPRoute{Route: &route.Route{Alias: alias}}
		discovered := &testHTTPRoute{Route: &route.Route{Alias: alias}}
		discovered.Container = &docker.Container{IsExplicit: true}
		for _, r := range []*testHTTPRoute{local, discovered} {
			r.Init(ep.Task(), "route", false)
			r.LisURL = mustParseURL(t, "https://:0")
		}
		if dockerFirst {
			require.NoError(t, ep.StartAddRoute(discovered))
		}
		require.NoError(t, ep.StartAddRoute(local))
		if !dockerFirst {
			require.NoError(t, ep.StartAddRoute(discovered))
		}
		discovered.Task().FinishAndWait(nil)
		server, ok := ep.GetServer(common.ProxyHTTPAddr)
		require.True(t, ok)
		require.True(t, local == server.FindRoute(alias), "the preferred route disappeared")
		_, ok = ep.ShortLinkMatcher().subdomainRoutes.Load(alias)
		require.True(t, ok)
		local.Task().FinishAndWait(nil)
		require.Nil(t, server.FindRoute(alias))
	}
}

func TestSNIRouteCancellationKeepsNewOwner(t *testing.T) {
	listener := new(sniListener)
	listener.routes.Store(&sniRouteTable{byKey: map[string]*sniRouteEntry{}})
	first := newFakeSNIStreamRoute(t, "app", "127.0.0.1:443", nil)
	second := newFakeSNIStreamRoute(t, "app", "127.0.0.1:443", nil)
	listener.addRoute(first, nil, false)
	listener.addRoute(second, nil, false)
	listener.delRoute(first)
	entry, ok := listener.match("app", findRouteKeyAnyDomain)
	require.True(t, ok)
	require.Same(t, second, entry.route)
}

func TestStreamRouteCancellationKeepsNewOwner(t *testing.T) {
	ep := NewTestEntrypoint(t, nil)
	defer ep.Task().FinishAndWait(nil)
	first := newFakeSNIStreamRoute(t, "app", "127.0.0.1:18080", new(testConnProxyStream))
	second := newFakeSNIStreamRoute(t, "app", "127.0.0.1:18081", new(testConnProxyStream))
	for _, r := range []*fakeSNIStreamRoute{first, second} {
		r.task = ep.Task().Subtask("stream", false)
		require.NoError(t, ep.StartAddRoute(r))
	}
	first.task.FinishAndWait(nil)
	current, ok := ep.StreamRoutes().Get("app")
	require.True(t, ok)
	require.Same(t, second, current)
}

type shadowedSNIStreamRoute struct{ *fakeSNIStreamRoute }

func (*shadowedSNIStreamRoute) PreferOver(any) bool { return false }

func TestSNIRouteRegistrationKeepsPreferredOwner(t *testing.T) {
	previousAddr, previousSNI := common.ProxyHTTPSAddr, common.SNIRoutingForTCPRoutes
	common.ProxyHTTPSAddr, common.SNIRoutingForTCPRoutes = "127.0.0.1:0", true
	t.Cleanup(func() {
		common.ProxyHTTPSAddr, common.SNIRoutingForTCPRoutes = previousAddr, previousSNI
	})
	ep := NewTestEntrypoint(t, nil)
	defer ep.Task().FinishAndWait(nil)
	newRoute := func() *fakeSNIStreamRoute {
		r := newFakeSNIStreamRoute(t, "app", common.ProxyHTTPSAddr, new(testConnProxyStream))
		r.task = ep.Task().Subtask("stream", false)
		return r
	}
	first := newRoute()
	shadowed := &shadowedSNIStreamRoute{newRoute()}
	require.NoError(t, ep.StartAddRoute(first))
	require.NoError(t, ep.StartAddRoute(shadowed))
	listener, ok := ep.sni.listeners.Load(common.ProxyHTTPSAddr)
	require.True(t, ok)
	assertOwner := func() {
		t.Helper()
		active, ok := ep.StreamRoutes().Get("app")
		require.True(t, ok)
		require.Same(t, first, active)
		entry, ok := listener.match("app", findRouteKeyAnyDomain)
		require.True(t, ok)
		require.Same(t, active, entry.route)
	}
	assertOwner()
	shadowed.task.FinishAndWait(nil)
	assertOwner()
}
