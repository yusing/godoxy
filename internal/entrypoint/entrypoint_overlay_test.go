package entrypoint

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yusing/godoxy/internal/types"
)

func TestSetMiddlewaresInvalidatesRouteOverlayCache(t *testing.T) {
	ep := NewTestEntrypoint(t, nil)
	srv := newTestHTTPServer(t, ep)
	route := newFakeHTTPRoute(t, "test-route", "")
	route.routeMiddlewares = map[string]types.LabelMap{
		"redirectHTTP": {
			"bypass": "- path /health\n",
		},
	}
	route.handler = func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}
	srv.AddRoute(route)

	require.NoError(t, ep.SetMiddlewares([]map[string]any{{
		"use": "redirectHTTP",
	}}))

	first := httptest.NewRecorder()
	srv.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "http://test-route/private", nil))
	require.Equal(t, http.StatusPermanentRedirect, first.Code)

	require.NoError(t, ep.SetMiddlewares([]map[string]any{{
		"use": "response",
		"set_headers": map[string]string{
			"X-Overlay-Reloaded": "true",
		},
	}}))

	second := httptest.NewRecorder()
	srv.ServeHTTP(second, httptest.NewRequest(http.MethodGet, "http://test-route/private", nil))
	require.Equal(t, http.StatusNoContent, second.Code)
	require.Equal(t, "true", second.Header().Get("X-Overlay-Reloaded"))
}

func TestServeHTTPHidesEntrypointOverlayCompilationErrors(t *testing.T) {
	ep := NewTestEntrypoint(t, nil)
	srv := newTestHTTPServer(t, ep)
	route := newFakeHTTPRoute(t, "test-route", "")
	route.routeMiddlewares = map[string]types.LabelMap{
		"redirectHTTP": {
			"bypass": "not-a-valid-bypass",
		},
	}
	route.handler = func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}
	srv.AddRoute(route)

	require.NoError(t, ep.SetMiddlewares([]map[string]any{{
		"use": "redirectHTTP",
	}}))

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://test-route/", nil))

	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Equal(t, "internal server error\n", rec.Body.String())
}

// TestServeHTTPPromotedBypassRebuildsEntrypointChain pins how the overlay splits
// routes: a route that promotes a bypass gets its own rebuilt entrypoint chain, while
// a route without a route bypass keeps serving the entrypoint's shared chain, where
// stateful middlewares (e.g. rate_limit) keep their instance and shared quota.
func TestServeHTTPPromotedBypassRebuildsEntrypointChain(t *testing.T) {
	ep := NewTestEntrypoint(t, &Config{})
	srv := newTestHTTPServer(t, ep)

	noContent := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}
	for _, alias := range []string{"plain-a", "plain-b"} {
		route := newFakeHTTPRoute(t, alias, "")
		route.handler = noContent
		srv.AddRoute(route)
	}

	promoting := newFakeHTTPRoute(t, "promoting", "")
	// A bypass-only entry is promoted as a whole, response-phase rules included, so
	// its route-local instance is consumed. It must name a middleware the entrypoint
	// chain also defines; a bypass-only rate_limit cannot be compiled at route scope
	// (its min=1 validation fails).
	promoting.routeMiddlewares = map[string]types.LabelMap{
		"cidr_whitelist": {
			"bypass": "- status 3xx\n",
		},
	}
	promoting.handler = noContent
	srv.AddRoute(promoting)

	require.NoError(t, ep.SetMiddlewares([]map[string]any{
		{
			"use":     "rate_limit",
			"average": 1,
			"burst":   1,
			"period":  "1m",
		},
		{
			// Empty allow lists deny everyone, so the test client must be allowed.
			"use":   "cidr_whitelist",
			"allow": []string{"192.0.2.0/24"},
		},
	}))
	require.NotNil(t, ep.middleware, "sanity: the entrypoint must have a shared chain")

	overlay, err := srv.getRouteEntrypointOverlay(promoting)
	require.NoError(t, err)
	require.NotNil(t, overlay)
	// Promotion changes the chain, so it is rebuilt from the effective definitions.
	require.NotNil(t, overlay.middleware, "a promoted bypass must be part of the chain")
	require.Contains(t, overlay.consumedBypass, "cidrwhitelist")
	require.Contains(t, overlay.consumedMiddlewares, "cidrwhitelist")

	// Two plain routes share the entrypoint chain: the first request consumes the
	// rate limit token, the second one is rejected. A per-route chain would answer
	// 204 here.
	first := httptest.NewRecorder()
	srv.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "http://plain-a/", nil))
	require.Equal(t, http.StatusNoContent, first.Code)

	second := httptest.NewRecorder()
	srv.ServeHTTP(second, httptest.NewRequest(http.MethodGet, "http://plain-b/", nil))
	require.Equal(t, http.StatusTooManyRequests, second.Code)

	// The promoting route runs its own rebuilt chain, so the shared quota does not
	// apply to it.
	third := httptest.NewRecorder()
	srv.ServeHTTP(third, httptest.NewRequest(http.MethodGet, "http://promoting/", nil))
	require.Equal(t, http.StatusNoContent, third.Code)
}
