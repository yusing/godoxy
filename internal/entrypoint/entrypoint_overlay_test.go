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

// TestServeHTTPConsumptionOnlyOverlayKeepsSharedChain pins the difference between
// consuming a bypass-only route entry and promoting a route bypass: consumption only
// carries metadata, so the entrypoint's shared chain must keep serving. A rebuilt
// chain would hand stateful middlewares (e.g. rate_limit) fresh instances per route
// and split their shared quota.
func TestServeHTTPConsumptionOnlyOverlayKeepsSharedChain(t *testing.T) {
	ep := NewTestEntrypoint(t, &Config{})
	srv := newTestHTTPServer(t, ep)

	overlayRoutes := make([]*fakeHTTPRoute, 0, 2)
	for _, alias := range []string{"overlay-a", "overlay-b"} {
		route := newFakeHTTPRoute(t, alias, "")
		// A response-phase bypass cannot be promoted into the entrypoint chain, so
		// the bypass-only route entry is consumed by the overlay instead.
		route.routeMiddlewares = map[string]types.LabelMap{
			"rate_limit": {
				"bypass": "- status 3xx\n",
			},
		}
		route.handler = func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}
		srv.AddRoute(route)
		overlayRoutes = append(overlayRoutes, route)
	}

	require.NoError(t, ep.SetMiddlewares([]map[string]any{{
		"use":     "rate_limit",
		"average": 1,
		"burst":   1,
		"period":  "1m",
	}}))
	require.NotNil(t, ep.middleware, "sanity: the entrypoint must have a shared chain")

	for _, route := range overlayRoutes {
		overlay, err := srv.getRouteEntrypointOverlay(route)
		require.NoError(t, err)
		require.NotNil(t, overlay)
		// The overlay must not carry a chain: ServeHTTP can only fall back to the
		// shared entrypoint chain, which is the pointer the shared quota lives in.
		require.Nil(t, overlay.middleware, "consumption-only overlay must not rebuild the chain")
		require.Contains(t, overlay.consumedMiddlewares, "ratelimit")
		require.Empty(t, overlay.consumedBypass)
	}

	first := httptest.NewRecorder()
	srv.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "http://overlay-a/", nil))
	require.Equal(t, http.StatusNoContent, first.Code)

	// The second request hits another route but the same shared rate limiter, so
	// the quota is exhausted. A per-route chain would answer 204 here.
	second := httptest.NewRecorder()
	srv.ServeHTTP(second, httptest.NewRequest(http.MethodGet, "http://overlay-b/", nil))
	require.Equal(t, http.StatusTooManyRequests, second.Code)
}
