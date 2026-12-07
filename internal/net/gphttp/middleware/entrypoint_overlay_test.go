package middleware

import (
	"bytes"
	"net/http/httptest"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/require"
	"github.com/yusing/godoxy/internal/route/routes"
	"github.com/yusing/godoxy/internal/route/rules"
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

		require.Nil(t, overlay)
		require.ErrorIs(t, err, ErrNoEntrypointRouteOverlay)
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

	overlay, err := BuildEntrypointRouteOverlay(
		"entrypoint",
		[]map[string]any{{"use": "ModifyResponse"}},
		"test-route",
		map[string]OptionsRaw{
			"modify_response": {
				"bypass": []string{"!status 3xx"},
			},
		},
	)

	require.Nil(t, overlay)
	require.ErrorIs(t, err, ErrNoEntrypointRouteOverlay)

	out := buf.String()
	require.Contains(t, out, "response phase")
	require.Contains(t, out, "test-route")
	require.Contains(t, out, "modify_response")
	require.Contains(t, out, "!status 3xx")
}
