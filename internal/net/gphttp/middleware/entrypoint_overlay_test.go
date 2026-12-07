package middleware

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/require"
	"github.com/yusing/godoxy/internal/route/routes"
	"github.com/yusing/godoxy/internal/route/rules"
	"github.com/yusing/goutils/http/reverseproxy"
)

func TestBuildEntrypointRouteOverlayReturnsSentinelWhenNoPromotionOccurs(t *testing.T) {
	t.Run("no_matching_entrypoint_middleware", func(t *testing.T) {
		overlay, err := BuildEntrypointRouteOverlay(
			"entrypoint",
			[]map[string]any{{
				"use": "response",
			}},
			"test-route",
			map[string]OptionsRaw{
				"redirectHTTP": {
					"bypass": []string{"path /health"},
				},
			},
		)

		require.Nil(t, overlay)
		require.ErrorIs(t, err, ErrNoEntrypointRouteOverlay)
	})

	t.Run("empty_route_middlewares", func(t *testing.T) {
		overlay, err := BuildEntrypointRouteOverlay(
			"entrypoint",
			[]map[string]any{{
				"use": "response",
			}},
			"test-route",
			nil,
		)

		require.Nil(t, overlay)
		require.ErrorIs(t, err, ErrNoEntrypointRouteOverlay)
	})

	t.Run("bypass_only_without_matching_entrypoint_middleware", func(t *testing.T) {
		// The entrypoint does not define cidr_whitelist, so the bypass-only entry
		// must not be consumed: it still has to run at route scope.
		overlay, err := BuildEntrypointRouteOverlay(
			"entrypoint",
			[]map[string]any{{
				"use": "ModifyResponse",
			}},
			"test-route",
			map[string]OptionsRaw{
				"cidr_whitelist": {
					"bypass": []string{"path /health & status 3xx"},
				},
			},
		)

		require.Nil(t, overlay)
		require.ErrorIs(t, err, ErrNoEntrypointRouteOverlay)
	})
}

func TestBuildEntrypointRouteOverlayPromotesRouteBypass(t *testing.T) {
	overlay, err := BuildEntrypointRouteOverlay(
		"entrypoint",
		[]map[string]any{{
			"use": "redirectHTTP",
		}},
		"test-route",
		map[string]OptionsRaw{
			"redirectHTTP": {
				"bypass": []string{"path /health"},
			},
		},
	)

	require.NoError(t, err)
	require.NotNil(t, overlay)
	require.NotNil(t, overlay.Middleware)
	require.Contains(t, overlay.ConsumedBypass, "redirecthttp")
	require.Contains(t, overlay.ConsumedMiddlewares, "redirecthttp")
}

func TestBuildEntrypointRouteOverlayKeepsNonBypassRouteMiddlewareActive(t *testing.T) {
	overlay, err := BuildEntrypointRouteOverlay(
		"entrypoint",
		[]map[string]any{{
			"use": "redirectHTTP",
		}},
		"test-route",
		map[string]OptionsRaw{
			"redirectHTTP": {
				"bypass":       []string{"path /health"},
				"redirectHTTP": "https://example.com",
			},
		},
	)

	require.NoError(t, err)
	require.NotNil(t, overlay)
	require.NotNil(t, overlay.Middleware)
	require.Contains(t, overlay.ConsumedBypass, "redirecthttp")
	require.Empty(t, overlay.ConsumedMiddlewares)
}

func TestQualifyBypassWithRoutePreservesCompositeRuleSemantics(t *testing.T) {
	var composite rules.RuleOn
	require.NoError(t, composite.Parse("path /health | path /status"))

	qualified, err := qualifyBypassWithRoute("test-route", Bypass{composite})
	require.NoError(t, err)
	require.Len(t, qualified, 1)

	matches := func(path, routeName string) bool {
		req := httptest.NewRequest("GET", "http://example.com"+path, nil)
		if routeName != "" {
			req = routes.WithRouteContext(req, fakeMiddlewareHTTPRoute{name: routeName})
		}
		return qualified[0].Check(httptest.NewRecorder(), req)
	}

	require.True(t, matches("/health", "test-route"))
	require.True(t, matches("/status", "test-route"))
	require.False(t, matches("/health", "other-route"))
	require.False(t, matches("/metrics", "test-route"))
}
func TestBuildEntrypointRouteOverlaySkipsPostPhaseBypass(t *testing.T) {
	t.Run("post_phase_only", func(t *testing.T) {
		overlay, err := BuildEntrypointRouteOverlay(
			"entrypoint",
			[]map[string]any{{
				"use": "ModifyResponse",
			}},
			"test-route",
			map[string]OptionsRaw{
				"modify_response": {
					"bypass":      []string{"!status 3xx"},
					"set_headers": map[string]any{"Location": "https://entrypoint.example.com"},
				},
			},
		)

		require.Nil(t, overlay)
		require.ErrorIs(t, err, ErrNoEntrypointRouteOverlay)
	})

	t.Run("mixed_request_and_post_phase", func(t *testing.T) {
		overlay, err := BuildEntrypointRouteOverlay(
			"entrypoint",
			[]map[string]any{{
				"use": "ModifyResponse",
			}},
			"test-route",
			map[string]OptionsRaw{
				"modify_response": {
					"bypass": []string{"path /health", "status 3xx"},
				},
			},
		)

		// The bypass needs the response phase, so nothing is promoted. Because the
		// entry is bypass-only and the entrypoint defines ModifyResponse, the route
		// entry is consumed instead: the route-local instance is skipped and the
		// entrypoint instance keeps its configuration. The bypass stays unapplied.
		// Nothing changed in the chain, so no chain is built and the caller keeps
		// its shared entrypoint chain.
		require.NoError(t, err)
		require.NotNil(t, overlay)
		require.Nil(t, overlay.Middleware)
		require.Contains(t, overlay.ConsumedMiddlewares, "modifyresponse")
		require.Empty(t, overlay.ConsumedBypass)
	})

	t.Run("request_phase_still_promoted", func(t *testing.T) {
		overlay, err := BuildEntrypointRouteOverlay(
			"entrypoint",
			[]map[string]any{{
				"use": "ModifyResponse",
			}},
			"test-route",
			map[string]OptionsRaw{
				"modify_response": {
					"bypass":      []string{"path /health"},
					"set_headers": map[string]any{"Location": "https://entrypoint.example.com"},
				},
			},
		)

		require.NoError(t, err)
		require.NotNil(t, overlay)
		require.NotNil(t, overlay.Middleware)
		require.Contains(t, overlay.ConsumedBypass, "modifyresponse")
		require.Empty(t, overlay.ConsumedMiddlewares)
	})
}

func TestRuleOnPhaseReportsRequiredPhase(t *testing.T) {
	var post rules.RuleOn
	require.NoError(t, post.Parse("status 3xx"))
	require.Equal(t, rules.PhasePost, post.Phase())
	require.True(t, post.Phase().IsPostRule())

	var requestOnly rules.RuleOn
	require.NoError(t, requestOnly.Parse("path /health"))
	require.Equal(t, rules.PhaseNone, requestOnly.Phase())
	require.False(t, requestOnly.Phase().IsPostRule())

	var mixed rules.RuleOn
	require.NoError(t, mixed.Parse("path /health & resp_header X-Test yes"))
	require.True(t, mixed.Phase().IsPostRule())
}

func TestBuildEntrypointRouteOverlayLogsSkippedPromotion(t *testing.T) {
	var buf bytes.Buffer
	original := log.Logger
	log.Logger = zerolog.New(&buf)
	t.Cleanup(func() { log.Logger = original })

	// set_headers keeps the entry out of the bypass-only path, so it still reaches
	// the "skip promotion and warn" branch instead of being consumed.
	overlay, err := BuildEntrypointRouteOverlay(
		"entrypoint",
		[]map[string]any{{"use": "ModifyResponse"}},
		"test-route",
		map[string]OptionsRaw{
			"modify_response": {
				"bypass":      []string{"!status 3xx"},
				"set_headers": map[string]any{"Location": "https://entrypoint.example.com"},
			},
		},
	)

	require.Nil(t, overlay)
	require.ErrorIs(t, err, ErrNoEntrypointRouteOverlay)

	out := buf.String()
	require.Contains(t, out, "response phase")
	require.Contains(t, out, "test-route")
	require.Contains(t, out, "modify_response")
	// RuleOn.String() returns the raw rule text, which may embed literal secrets
	// (e.g. "header X-Api-Key <secret>"), so the rule must not be logged.
	require.NotContains(t, out, "!status 3xx")
}

func TestBuildEntrypointRouteOverlayConsumesBypassOnlyResponsePhase(t *testing.T) {
	overlay, err := BuildEntrypointRouteOverlay(
		"entrypoint",
		[]map[string]any{{
			"use":   "cidr_whitelist",
			"allow": []string{"192.168.2.0/24"},
		}},
		"test-route",
		map[string]OptionsRaw{
			"cidr_whitelist": {
				"bypass": []string{"path /health & status 3xx"},
			},
		},
	)

	require.NoError(t, err)
	require.NotNil(t, overlay)
	// Consumption-only overlay: the entrypoint chain is unchanged, so no chain is
	// rebuilt (a rebuild would hand stateful middlewares fresh instances).
	require.Nil(t, overlay.Middleware)
	require.Contains(t, overlay.ConsumedMiddlewares, "cidrwhitelist")
	require.Empty(t, overlay.ConsumedBypass)
}

func TestEntrypointConsumesBypassOnlyResponsePhaseOverlay(t *testing.T) {
	target, err := url.Parse("http://example.com")
	require.NoError(t, err)
	rp := reverseproxy.NewReverseProxy("test-route", target, http.DefaultTransport)
	rp.HandlerFunc = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}

	routeOpts := map[string]OptionsRaw{
		"cidr_whitelist": {
			"bypass": []string{"path /health & status 3xx"},
		},
	}
	_, err = PatchReverseProxy(rp, routeOpts)
	require.NoError(t, err)

	entrypointDefs := []map[string]any{{
		"use":   "cidr_whitelist",
		"allow": []string{"192.168.2.0/24"},
	}}
	overlay, err := BuildEntrypointRouteOverlay(
		"entrypoint",
		entrypointDefs,
		"test-route",
		routeOpts,
	)
	require.NoError(t, err)
	require.NotNil(t, overlay)
	require.Nil(t, overlay.Middleware, "consumption-only overlay must not rebuild the entrypoint chain")
	require.Contains(t, overlay.ConsumedMiddlewares, "cidrwhitelist")
	require.Empty(t, overlay.ConsumedBypass)

	// The overlay carries no chain, so serve through the entrypoint's shared
	// chain and pass the consumption metadata on to the route.
	chain, err := BuildMiddlewareFromChainRaw("entrypoint", entrypointDefs)
	require.NoError(t, err)

	for _, tc := range []struct {
		name, path, ip string
		status         int
	}{
		{"allowed_client_non_bypass_path", "/private", "192.168.2.100", http.StatusOK},
		{"disallowed_client_non_bypass_path", "/private", "203.0.113.1", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://test-route.example.com"+tc.path, nil)
			req.RemoteAddr = net.JoinHostPort(tc.ip, "1234")
			req = routes.WithRouteContext(req, fakeMiddlewareHTTPRoute{name: "test-route"})
			rec := httptest.NewRecorder()
			chain.ServeHTTP(func(w http.ResponseWriter, r *http.Request) {
				r = WithConsumedRouteOverlays(r, overlay.ConsumedBypass, overlay.ConsumedMiddlewares)
				rp.ServeHTTP(w, r)
			}, rec, req)
			require.Equal(t, tc.status, rec.Code)
		})
	}
}

func TestBuildEntrypointRouteOverlayDoesNotConsumeEmptyBypass(t *testing.T) {
	entrypointDefs := []map[string]any{{"use": "modify_request"}}
	cases := map[string]map[string]OptionsRaw{
		"empty_slice": {"modify_request": {"bypass": []string{}}},
		"nil":         {"modify_request": {"bypass": nil}},
	}
	for name, routeMiddlewares := range cases {
		t.Run(name, func(t *testing.T) {
			overlay, err := BuildEntrypointRouteOverlay("entrypoint", entrypointDefs, "test-route", routeMiddlewares)
			require.Nil(t, overlay)
			require.ErrorIs(t, err, ErrNoEntrypointRouteOverlay)
		})
	}
}
