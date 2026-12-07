package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"github.com/yusing/godoxy/internal/agentpool"
	"github.com/yusing/godoxy/internal/docker"
	"github.com/yusing/godoxy/internal/health"
	"github.com/yusing/godoxy/internal/homepage"
	idlewatcher "github.com/yusing/godoxy/internal/idlewatcher/runtime"
	"github.com/yusing/godoxy/internal/loadbalancer"
	nettypes "github.com/yusing/godoxy/internal/net/types"
	"github.com/yusing/godoxy/internal/route/routes"
	"github.com/yusing/godoxy/internal/route/rules"
	"github.com/yusing/godoxy/internal/routing"
	"github.com/yusing/godoxy/internal/types"
	"github.com/yusing/goutils/task"
)

func TestWithConsumedRouteOverlaysPreservesExistingRequestContext(t *testing.T) {
	req := httptest.NewRequest("GET", "http://example.com", nil)
	req = routes.WithRouteContext(req, fakeMiddlewareHTTPRoute{name: "test-route"})

	req = WithConsumedRouteOverlays(req, map[string]struct{}{
		"redirecthttp": {},
	}, map[string]struct{}{
		"oidc": {},
	})

	require.Equal(t, "test-route", routes.TryGetUpstreamName(req))
	require.True(t, isRouteBypassPromoted(req, "redirectHTTP"))
	require.True(t, isRouteMiddlewareConsumed(req, "oidc"))
	require.False(t, isRouteBypassPromoted(req, "forwardauth"))
	require.False(t, isRouteMiddlewareConsumed(req, "forwardauth"))
}

func TestWithConsumedRouteOverlaysReturnsNewRequestWhenOverlayIsPresent(t *testing.T) {
	req := httptest.NewRequest("GET", "http://example.com", nil)
	updated := WithConsumedRouteOverlays(req, map[string]struct{}{"redirecthttp": {}}, nil)

	require.NotEqual(t, req, updated)
	require.True(t, isRouteBypassPromoted(updated, "redirectHTTP"))
	require.False(t, isRouteBypassPromoted(req, "redirectHTTP"))
}

type fakeMiddlewareHTTPRoute struct {
	name      string
	targetURL *nettypes.URL
}

func (r fakeMiddlewareHTTPRoute) Key() string                            { return r.name }
func (r fakeMiddlewareHTTPRoute) Name() string                           { return r.name }
func (r fakeMiddlewareHTTPRoute) Start(task.Parent) error                { return nil }
func (r fakeMiddlewareHTTPRoute) Task() *task.Task                       { return nil }
func (r fakeMiddlewareHTTPRoute) Finish(any)                             {}
func (r fakeMiddlewareHTTPRoute) MarshalZerologObject(*zerolog.Event)    {}
func (r fakeMiddlewareHTTPRoute) ProviderName() string                   { return "" }
func (r fakeMiddlewareHTTPRoute) GetProvider() routing.Provider          { return nil }
func (r fakeMiddlewareHTTPRoute) ListenURL() *nettypes.URL               { return nil }
func (r fakeMiddlewareHTTPRoute) TargetURL() *nettypes.URL               { return r.targetURL }
func (r fakeMiddlewareHTTPRoute) HealthMonitor() health.HealthMonitor    { return nil }
func (r fakeMiddlewareHTTPRoute) SetHealthMonitor(health.HealthMonitor)  {}
func (r fakeMiddlewareHTTPRoute) References() []string                   { return nil }
func (r fakeMiddlewareHTTPRoute) ShouldExclude() bool                    { return false }
func (r fakeMiddlewareHTTPRoute) Started() <-chan struct{}               { return nil }
func (r fakeMiddlewareHTTPRoute) IdlewatcherConfig() *idlewatcher.Config { return nil }
func (r fakeMiddlewareHTTPRoute) HealthCheckConfig() health.HealthCheckConfig {
	return health.HealthCheckConfig{}
}

func (r fakeMiddlewareHTTPRoute) LoadBalanceConfig() *loadbalancer.Config {
	return nil
}
func (r fakeMiddlewareHTTPRoute) HomepageItem() homepage.Item                  { return homepage.Item{} }
func (r fakeMiddlewareHTTPRoute) DisplayName() string                          { return r.name }
func (r fakeMiddlewareHTTPRoute) ContainerInfo() *docker.Container             { return nil }
func (r fakeMiddlewareHTTPRoute) InboundMTLSProfileRef() string                { return "" }
func (r fakeMiddlewareHTTPRoute) RouteMiddlewares() map[string]types.LabelMap  { return nil }
func (r fakeMiddlewareHTTPRoute) GetAgent() *agentpool.Agent                   { return nil }
func (r fakeMiddlewareHTTPRoute) IsDocker() bool                               { return false }
func (r fakeMiddlewareHTTPRoute) IsAgent() bool                                { return false }
func (r fakeMiddlewareHTTPRoute) UseLoadBalance() bool                         { return false }
func (r fakeMiddlewareHTTPRoute) UseIdleWatcher() bool                         { return false }
func (r fakeMiddlewareHTTPRoute) UseHealthCheck() bool                         { return false }
func (r fakeMiddlewareHTTPRoute) UseAccessLog() bool                           { return false }
func (r fakeMiddlewareHTTPRoute) ServeHTTP(http.ResponseWriter, *http.Request) {}

func TestWithoutConsumedRouteOverlays(t *testing.T) {
	t.Run("clears consumed markers", func(t *testing.T) {
		req := httptest.NewRequest("GET", "http://example.com", nil)
		req = req.WithContext(context.WithValue(req.Context(), routeOverlayClearTestKey{}, "kept"))
		req = routes.WithRouteContext(req, fakeMiddlewareHTTPRoute{name: "source-route"})
		req = WithConsumedRouteOverlays(req, map[string]struct{}{
			"redirecthttp": {},
		}, map[string]struct{}{
			"cidrwhitelist": {},
		})
		require.True(t, isRouteBypassPromoted(req, "redirectHTTP"))
		require.True(t, isRouteMiddlewareConsumed(req, "cidrwhitelist"))

		cleared := WithoutConsumedRouteOverlays(req)

		require.NotSame(t, req, cleared)
		require.False(t, isRouteBypassPromoted(cleared, "redirectHTTP"))
		require.False(t, isRouteMiddlewareConsumed(cleared, "cidrwhitelist"))
		// Clearing the markers keeps the rest of the request context, including the
		// route context the entrypoint attached before running its middlewares.
		require.Equal(t, "source-route", routes.TryGetUpstreamName(cleared))
		require.Equal(t, "kept", cleared.Context().Value(routeOverlayClearTestKey{}))
	})

	t.Run("is idempotent", func(t *testing.T) {
		req := httptest.NewRequest("GET", "http://example.com", nil)
		req = WithConsumedRouteOverlays(req, nil, map[string]struct{}{"cidrwhitelist": {}})

		cleared := WithoutConsumedRouteOverlays(req)

		require.NotSame(t, req, cleared)
		require.Same(t, cleared, WithoutConsumedRouteOverlays(cleared))
		require.False(t, isRouteMiddlewareConsumed(cleared, "cidrwhitelist"))
	})

	t.Run("returns the original request without consumption", func(t *testing.T) {
		req := httptest.NewRequest("GET", "http://example.com", nil)
		require.Same(t, req, WithoutConsumedRouteOverlays(req))
	})
}

// routeOverlayClearTestKey carries an unrelated context value across clearing.
type routeOverlayClearTestKey struct{}

// TestRouteRuleHandoffUsesRegisteredOverlayCleaner drives the real "route" rule
// action instead of injecting a fake cleaner. The rules package can not import this
// package (that would be an import cycle), so init in middlewares.go wires
// WithoutConsumedRouteOverlays into it; the assertions below fail without that wiring.
func TestRouteRuleHandoffUsesRegisteredOverlayCleaner(t *testing.T) {
	var served *http.Request
	source := &routeOverlayTestHTTPRoute{}
	target := &routeOverlayTestHTTPRoute{onServe: func(r *http.Request) {
		served = r
	}}
	ep := &routeOverlayTestEntrypoint{routes: map[string]routing.HTTPRoute{"target": target}}

	var configured rules.Rules
	require.NoError(t, configured.Parse("default { route target }"))
	handler := configured.BuildHandler(func(http.ResponseWriter, *http.Request) {
		t.Fatal("upstream must not run for a route handoff")
	})

	req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	req = routes.WithRouteContext(req, source)
	req = req.WithContext(context.WithValue(req.Context(), routing.EntrypointContextKey{}, ep))
	req = WithConsumedRouteOverlays(req, map[string]struct{}{
		"redirecthttp": {},
	}, map[string]struct{}{
		"cidrwhitelist": {},
	})
	require.True(t, isRouteBypassPromoted(req, "redirectHTTP"))
	require.True(t, isRouteMiddlewareConsumed(req, "cidrwhitelist"))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.NotNil(t, served, "the target route must be served")
	require.False(t, isRouteBypassPromoted(served, "redirecthttp"), "consumed bypass markers must not leak into the target route")
	require.False(t, isRouteMiddlewareConsumed(served, "cidrwhitelist"), "consumed middleware markers must not leak into the target route")
	require.Same(t, source, routes.TryGetRoute(served), "clearing the markers keeps the route context")
}

type routeOverlayTestEntrypoint struct {
	routing.Entrypoint
	routes map[string]routing.HTTPRoute
}

func (ep *routeOverlayTestEntrypoint) HTTPRoutes() routing.PoolLike[routing.HTTPRoute] {
	return routeOverlayTestHTTPPool(ep.routes)
}

type routeOverlayTestHTTPPool map[string]routing.HTTPRoute

func (p routeOverlayTestHTTPPool) Get(alias string) (routing.HTTPRoute, bool) {
	r, ok := p[alias]
	return r, ok
}

func (p routeOverlayTestHTTPPool) Iter(yield func(alias string, r routing.HTTPRoute) bool) {
	for alias, r := range p {
		if !yield(alias, r) {
			return
		}
	}
}

func (p routeOverlayTestHTTPPool) Size() int { return len(p) }

type routeOverlayTestHTTPRoute struct {
	routing.HTTPRoute
	onServe func(*http.Request)
}

func (r *routeOverlayTestHTTPRoute) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if r.onServe != nil {
		r.onServe(req)
	}
	w.WriteHeader(http.StatusOK)
}
