package rules

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yusing/godoxy/internal/logging/accesslog"
	"github.com/yusing/godoxy/internal/routing"
	"github.com/yusing/goutils/task"
	expect "github.com/yusing/goutils/testing"
)

func TestErrorNoContent(t *testing.T) {
	for _, message := range []string{`""`, `"No Content"`} {
		t.Run(message, func(t *testing.T) {
			var rules Rules
			require.NoError(t, rules.Parse("default { error 204 "+message+" }"))
			handler := rules.BuildHandler(func(http.ResponseWriter, *http.Request) {
				t.Fatal("upstream called for a terminating response")
			})
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest(http.MethodOptions, "/", nil))
			require.Equal(t, http.StatusNoContent, w.Code)
			require.Empty(t, w.Body.String())
		})
	}
}

func TestErrorNotModified(t *testing.T) {
	var rules Rules
	require.NoError(t, rules.Parse(`default { error 304 "Not Modified" }`))
	w := httptest.NewRecorder()
	rules.BuildHandler(func(http.ResponseWriter, *http.Request) {
		t.Fatal("upstream called for a terminating response")
	})(w, httptest.NewRequest(http.MethodGet, "/", nil))
	require.Equal(t, http.StatusNotModified, w.Code)
	require.Empty(t, w.Body.String())
}

func TestRequestPolicyPaths(t *testing.T) {
	previous := GetAuthHandler()
	t.Cleanup(func() { InitAuthHandler(previous) })
	InitAuthHandler(func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusUnauthorized)
		return false
	})
	var rules Rules
	require.NoError(t, rules.Parse("path /private { require_auth }"))
	require.NoError(t, rules.Validate())
	handler := rules.BuildHandler(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	for target, status := range map[string]int{
		"/private":       http.StatusUnauthorized,
		"/public?x=a;b":  http.StatusNoContent,
		"/private;v=1":   http.StatusBadRequest,
		"/private%3Bv=1": http.StatusBadRequest,
	} {
		w := httptest.NewRecorder()
		handler(w, httptest.NewRequest(http.MethodGet, target, nil))
		require.Equal(t, status, w.Code, target)
	}
}

func TestRulesValidateRejectsResponsePhaseAuth(t *testing.T) {
	for _, action := range []string{"require_auth", `require_basic_auth "Restricted"`} {
		for _, template := range []string{
			`status 200 { %s }`,
			`default {
  method GET {
    %s
    set resp_header X-Authenticated true
  }
}`,
		} {
			var rules Rules
			require.NoError(t, rules.Parse(fmt.Sprintf(template, action)))
			require.ErrorIs(t, rules.Validate(), ErrInvalidArguments)
		}
	}
}

func TestMiddlewareCommandBlockEnvironmentName(t *testing.T) {
	t.Setenv("GODOXY_RULE_MIDDLEWARE", "test")
	previous := requestMiddlewareResolver
	t.Cleanup(func() { InitRequestMiddlewareResolver(previous) })
	InitRequestMiddlewareResolver(func(name string, options map[string]any) (ResolvedRequestMiddleware, error) {
		require.Equal(t, "test", name)
		return ResolvedRequestMiddleware{Run: func(http.ResponseWriter, *http.Request) bool { return true }}, nil
	})
	var rules Rules
	require.NoError(t, rules.Parse(`default {
  middleware ${GODOXY_RULE_MIDDLEWARE} {
  }
}`))
	require.NoError(t, rules.Validate())
}

func TestParseCommands(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr error
	}{
		// bypass tests
		{
			name:    "bypass_valid",
			input:   "bypass",
			wantErr: nil,
		},
		{
			name:    "bypass_invalid_with_args",
			input:   "bypass /",
			wantErr: ErrInvalidArguments,
		},
		// rewrite tests
		{
			name:    "rewrite_valid",
			input:   "rewrite / /foo/bar",
			wantErr: nil,
		},
		{
			name:    "rewrite_missing_target",
			input:   "rewrite /",
			wantErr: ErrInvalidArguments,
		},
		{
			name:    "rewrite_too_many_args",
			input:   "rewrite / / /",
			wantErr: ErrInvalidArguments,
		},
		// serve tests
		{
			name:    "serve_valid",
			input:   "serve /",
			wantErr: nil,
		},
		{
			name:    "serve_missing_path",
			input:   "serve ",
			wantErr: ErrInvalidArguments,
		},
		{
			name:    "serve_file_missing_path",
			input:   "serve_file ",
			wantErr: ErrInvalidArguments,
		},
		{
			name:    "serve_non_exist_path",
			input:   "serve /non-exist-path",
			wantErr: ErrInvalidArguments,
		},
		{
			name:    "serve_file_non_exist_path",
			input:   "serve_file /non-exist-path",
			wantErr: ErrInvalidArguments,
		},
		{
			name:    "serve_too_many_args",
			input:   "serve / / /",
			wantErr: ErrInvalidArguments,
		},
		{
			name:    "serve_file_too_many_args",
			input:   "serve_file / / /",
			wantErr: ErrInvalidArguments,
		},
		// handle tests
		{
			name:    "handle_valid",
			input:   "handle api",
			wantErr: nil,
		},
		{
			name:    "handle_missing_name",
			input:   "handle",
			wantErr: ErrInvalidArguments,
		},
		{
			name:    "handle_too_many_args",
			input:   "handle api extra",
			wantErr: ErrInvalidArguments,
		},
		// redirect tests
		{
			name:    "redirect_valid",
			input:   "redirect /",
			wantErr: nil,
		},
		{
			name:    "redirect_too_many_args",
			input:   "redirect / /",
			wantErr: ErrInvalidArguments,
		},
		// error directive tests
		{
			name:    "error_valid",
			input:   "error 404 Not\\ Found",
			wantErr: nil,
		},
		{
			name:    "error_missing_status_code",
			input:   "error Not\\ Found",
			wantErr: ErrInvalidArguments,
		},
		{
			name:    "error_too_many_args",
			input:   "error 404 Not\\ Found extra",
			wantErr: ErrInvalidArguments,
		},
		{
			name:    "error_no_escaped_space",
			input:   "error 404 Not Found",
			wantErr: ErrInvalidArguments,
		},
		{
			name:    "error_invalid_status_code",
			input:   "error 123 abc",
			wantErr: ErrInvalidArguments,
		},
		// proxy directive tests
		{
			name:    "proxy_valid_abs",
			input:   "proxy http://localhost:8080",
			wantErr: nil,
		},
		{
			name:    "proxy_valid_rel",
			input:   "proxy /foo/bar",
			wantErr: nil,
		},
		{
			name:    "proxy_missing_target",
			input:   "proxy",
			wantErr: ErrInvalidArguments,
		},
		{
			name:    "proxy_too_many_args",
			input:   "proxy http://localhost:8080 extra",
			wantErr: ErrInvalidArguments,
		},
		{
			name:    "proxy_invalid_url",
			input:   "proxy invalid_url",
			wantErr: ErrInvalidArguments,
		},
		// unknown directive test
		{
			name:    "unknown_directive",
			input:   "unknown /",
			wantErr: ErrUnknownDirective,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := Command{}
			err := cmd.Parse(tt.input)
			if tt.wantErr != nil {
				expect.ErrorIs(t, tt.wantErr, err)
			} else {
				expect.NoError(t, err)
			}
		})
	}
}

func TestParseCommandServeFileValid(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "serve-file-*.html")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()

	cmd := Command{}
	err = cmd.Parse("serve_file " + f.Name())
	expect.NoError(t, err)
}

func TestParseCommandServeFileRejectsDirectory(t *testing.T) {
	cmd := Command{}
	err := cmd.Parse("serve_file " + t.TempDir())
	expect.ErrorIs(t, ErrInvalidArguments, err)
}
func TestMiddlewareCommandExecutesInDeclarationOrder(t *testing.T) {
	previousResolver := requestMiddlewareResolver
	t.Cleanup(func() {
		InitRequestMiddlewareResolver(previousResolver)
	})

	var order []string
	InitRequestMiddlewareResolver(func(name string, _ map[string]any) (ResolvedRequestMiddleware, error) {
		return ResolvedRequestMiddleware{Run: func(_ http.ResponseWriter, r *http.Request) bool {
			order = append(order, name)
			r.Header.Add("X-Middleware", name)
			return true
		}}, nil
	})

	var configured Rules
	require.NoError(t, configured.Parse(`
default {
	middleware first
	middleware second
}
`))

	fallbackCalled := false
	handler := configured.BuildHandler(func(w http.ResponseWriter, _ *http.Request) {
		fallbackCalled = true
		order = append(order, "fallback")
		w.WriteHeader(http.StatusNoContent)
	})
	request := httptest.NewRequest(http.MethodGet, "http://unknown.example/", nil)
	response := httptest.NewRecorder()

	handler.ServeHTTP(response, request)

	require.Equal(t, http.StatusNoContent, response.Code)
	require.True(t, fallbackCalled)
	require.Equal(t, []string{"first", "second", "fallback"}, order)
	require.Equal(t, []string{"first", "second"}, request.Header.Values("X-Middleware"))
}

func TestMiddlewareCommandTerminatesWhenMiddlewareHandlesRequest(t *testing.T) {
	previousResolver := requestMiddlewareResolver
	t.Cleanup(func() {
		InitRequestMiddlewareResolver(previousResolver)
	})

	InitRequestMiddlewareResolver(func(string, map[string]any) (ResolvedRequestMiddleware, error) {
		return ResolvedRequestMiddleware{Run: func(w http.ResponseWriter, _ *http.Request) bool {
			http.Error(w, "blocked", http.StatusForbidden)
			return false
		}}, nil
	})

	var configured Rules
	require.NoError(t, configured.Parse(`
default {
	middleware blocker
}
`))

	fallbackCalled := false
	handler := configured.BuildHandler(func(http.ResponseWriter, *http.Request) {
		fallbackCalled = true
	})
	response := httptest.NewRecorder()

	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://unknown.example/", nil))

	require.Equal(t, http.StatusForbidden, response.Code)
	require.False(t, fallbackCalled)
}
func TestMiddlewareCommandTerminationDoesNotFallThroughWithoutResponse(t *testing.T) {
	previousResolver := requestMiddlewareResolver
	t.Cleanup(func() {
		InitRequestMiddlewareResolver(previousResolver)
	})
	InitRequestMiddlewareResolver(func(string, map[string]any) (ResolvedRequestMiddleware, error) {
		return ResolvedRequestMiddleware{Run: func(http.ResponseWriter, *http.Request) bool {
			return false
		}}, nil
	})

	var configured Rules
	require.NoError(t, configured.Parse(`
default {
	middleware blocker
}
`))

	fallbackCalled := false
	handler := configured.BuildHandler(func(http.ResponseWriter, *http.Request) {
		fallbackCalled = true
	})

	handler.ServeHTTP(
		httptest.NewRecorder(),
		httptest.NewRequest(http.MethodGet, "http://unknown.example/", nil),
	)

	require.False(t, fallbackCalled)
}

func TestMatchedMiddlewareTerminationDoesNotFallThroughWithoutResponse(t *testing.T) {
	previousResolver := requestMiddlewareResolver
	t.Cleanup(func() {
		InitRequestMiddlewareResolver(previousResolver)
	})
	InitRequestMiddlewareResolver(func(string, map[string]any) (ResolvedRequestMiddleware, error) {
		return ResolvedRequestMiddleware{Run: func(http.ResponseWriter, *http.Request) bool {
			return false
		}}, nil
	})

	var configured Rules
	require.NoError(t, configured.Parse(`
path / {
	middleware blocker
}
`))

	fallbackCalled := false
	handler := configured.BuildHandler(func(http.ResponseWriter, *http.Request) {
		fallbackCalled = true
	})

	handler.ServeHTTP(
		httptest.NewRecorder(),
		httptest.NewRequest(http.MethodGet, "http://unknown.example/", nil),
	)

	require.False(t, fallbackCalled)
}

func TestMiddlewareCommandValidation(t *testing.T) {
	previousResolver := requestMiddlewareResolver
	t.Cleanup(func() {
		InitRequestMiddlewareResolver(previousResolver)
	})

	resolveErr := errors.New("middleware unavailable")
	InitRequestMiddlewareResolver(func(string, map[string]any) (ResolvedRequestMiddleware, error) {
		return ResolvedRequestMiddleware{}, resolveErr
	})

	tests := []struct {
		name    string
		command string
		wantErr error
	}{
		{name: "missing name", command: "middleware", wantErr: ErrInvalidArguments},
		{name: "too many names", command: "middleware first second", wantErr: ErrInvalidArguments},
		{name: "resolver error", command: "middleware unknown", wantErr: resolveErr},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var command Command
			require.ErrorIs(t, command.Parse(test.command), test.wantErr)
		})
	}
}

func TestRulesValidateRejectsMiddlewareAfterResponseMatcher(t *testing.T) {
	previousResolver := requestMiddlewareResolver
	t.Cleanup(func() {
		InitRequestMiddlewareResolver(previousResolver)
	})
	InitRequestMiddlewareResolver(func(string, map[string]any) (ResolvedRequestMiddleware, error) {
		return ResolvedRequestMiddleware{Run: func(http.ResponseWriter, *http.Request) bool { return true }}, nil
	})

	tests := map[string]string{
		"direct": `status 404 {
			middleware test
		}`,
		"block action": `status 404 {
			middleware test {
			}
		}`,
		"nested action block": `status 404 {
			method GET {
				middleware test
			}
		}`,
		"nested response matcher": `default {
			status 404 {
				middleware test
			}
		}`,
		"mixed-phase action block": `default {
			method GET {
				middleware test
				set resp_header X-Test yes
			}
		}`,
	}
	for name, config := range tests {
		t.Run(name, func(t *testing.T) {
			var configured Rules
			require.NoError(t, configured.Parse(config))
			require.ErrorContains(t, configured.Validate(), "request-only actions (authentication or middleware) cannot be used in a response-phase rule or action block")
		})
	}
}

func TestMiddlewareCommandBlockProperties(t *testing.T) {
	previousResolver := requestMiddlewareResolver
	t.Cleanup(func() {
		InitRequestMiddlewareResolver(previousResolver)
	})

	var resolvedName string
	var resolvedOptions map[string]any
	InitRequestMiddlewareResolver(func(name string, options map[string]any) (ResolvedRequestMiddleware, error) {
		resolvedName = name
		resolvedOptions = options
		return ResolvedRequestMiddleware{Run: func(http.ResponseWriter, *http.Request) bool { return true }}, nil
	})

	var configured Rules
	require.NoError(t, configured.Parse(`
default {
	middleware RealIP {
		header: X-Forwarded-For
		from:
			- 127.0.0.1/32
		recursive: true
	}
}
`))

	require.Equal(t, "RealIP", resolvedName)
	require.Equal(t, "X-Forwarded-For", resolvedOptions["header"])
	require.Equal(t, []any{"127.0.0.1/32"}, resolvedOptions["from"])
	require.Equal(t, true, resolvedOptions["recursive"])
}

func TestMiddlewareCommandBlockDoesNotRewriteQuotedTabs(t *testing.T) {
	previousResolver := requestMiddlewareResolver
	t.Cleanup(func() {
		InitRequestMiddlewareResolver(previousResolver)
	})

	var resolvedHeader any
	InitRequestMiddlewareResolver(func(_ string, options map[string]any) (ResolvedRequestMiddleware, error) {
		resolvedHeader = options["header"]
		return ResolvedRequestMiddleware{Run: func(http.ResponseWriter, *http.Request) bool { return true }}, nil
	})

	var configured Rules
	err := configured.Parse(`
default {
	middleware RealIP {
		header: "X-Forwarded	For"
	}
}
`)
	require.NoError(t, err)
	require.Equal(t, "X-Forwarded	For", resolvedHeader)
}

func TestMiddlewareCommandBlockRequiresName(t *testing.T) {
	var configured Rules
	err := configured.Parse(`
default {
	middleware {
		header: X-Forwarded-For
	}
}
`)
	require.ErrorIs(t, err, ErrInvalidArguments)
}

func TestDenyingCommandsRecordAccessLogReason(t *testing.T) {
	tests := []struct {
		rules      string
		wantCode   int
		wantReason string
	}{
		{rules: `remote 10.0.0.0/8 { error 403 "forbidden" }`, wantCode: http.StatusForbidden, wantReason: "error 403"},
		{rules: `default { require_basic_auth "Restricted" }`, wantCode: http.StatusUnauthorized, wantReason: "require_basic_auth"},
		{rules: `default { error 503 "maintenance" }`, wantCode: http.StatusServiceUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.rules, func(t *testing.T) {
			var rules Rules
			require.NoError(t, rules.Parse(tt.rules))
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = "10.1.2.3:1234"
			req = accesslog.WithRequestInfo(req)
			w := httptest.NewRecorder()
			rules.BuildHandler(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			})(w, req)
			require.Equal(t, tt.wantCode, w.Code)

			cfg := accesslog.DefaultRequestLoggerConfig()
			cfg.Format = accesslog.FormatJSON
			cfg.Path = filepath.Join(t.TempDir(), "access.log")
			logger, err := accesslog.NewAccessLogger(task.GetTestTask(t), cfg)
			require.NoError(t, err)
			logger.LogRequest(req, w.Result())
			logger.Flush()
			data, err := os.ReadFile(cfg.Path)
			require.NoError(t, err)
			var fields map[string]any
			require.NoError(t, json.Unmarshal(data, &fields))
			if tt.wantReason == "" {
				require.Empty(t, fields["denied_by"], "5xx is not a denial")
				return
			}
			require.Equal(t, "rules", fields["denied_by"])
			require.Equal(t, tt.wantReason, fields["deny_reason"])
		})
	}
}

// routeOverlayHandoffMarker keys the context value the fake cleaner adds, so the
// target route can prove it was served the request the cleaner returned.
type routeOverlayHandoffMarker struct{}

const routeOverlayHandoffHeader = "X-Route-Overlay-Cleaned"

func TestRouteCommandClearsConsumedRouteOverlaysBeforeHandoff(t *testing.T) {
	previous := routeOverlayCleaner
	t.Cleanup(func() {
		InitRouteOverlayCleaner(previous)
	})

	var (
		order []string
		input *http.Request
		seen  *http.Request
	)
	InitRouteOverlayCleaner(func(r *http.Request) *http.Request {
		order = append(order, "clean")
		input = r
		// Return a different request carrying an identifiable marker. A cleaner that
		// hands back the original (or marks it in place) leaves the target route
		// without a marker, so the handoff itself is what the assertions below check.
		cleaned := r.Clone(r.Context())
		cleaned = cleaned.WithContext(context.WithValue(cleaned.Context(), routeOverlayHandoffMarker{}, "cleaned"))
		cleaned.Header.Set(routeOverlayHandoffHeader, "1")
		return cleaned
	})

	target := &routeTestHTTPRoute{onServe: func(r *http.Request) {
		order = append(order, "serve")
		seen = r
	}}
	ep := &routeTestEntrypoint{pool: routeTestHTTPPool{"target": target}}

	var configured Rules
	require.NoError(t, configured.Parse("default { route target }"))
	handler := configured.BuildHandler(func(http.ResponseWriter, *http.Request) {
		t.Fatal("upstream must not run for a route handoff")
	})

	req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	req = req.WithContext(context.WithValue(req.Context(), routing.EntrypointContextKey{}, ep))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	require.Equal(t, []string{"clean", "serve"}, order)
	require.Equal(t, http.StatusOK, rec.Code)

	require.NotNil(t, seen, "the target route must be served")
	require.NotSame(t, input, seen, "the handoff must serve the request returned by the cleaner")
	require.Equal(t, "cleaned", seen.Context().Value(routeOverlayHandoffMarker{}))
	require.Equal(t, "1", seen.Header.Get(routeOverlayHandoffHeader))
	require.Nil(t, input.Context().Value(routeOverlayHandoffMarker{}), "the cleaner must not mark the original request")
	require.Empty(t, input.Header.Get(routeOverlayHandoffHeader), "the cleaner must not mark the original request in place")
}

type routeTestEntrypoint struct {
	routing.Entrypoint
	pool routing.PoolLike[routing.HTTPRoute]
}

func (ep *routeTestEntrypoint) HTTPRoutes() routing.PoolLike[routing.HTTPRoute] {
	return ep.pool
}

type routeTestHTTPPool map[string]routing.HTTPRoute

func (p routeTestHTTPPool) Get(alias string) (routing.HTTPRoute, bool) {
	r, ok := p[alias]
	return r, ok
}

func (p routeTestHTTPPool) Iter(yield func(alias string, r routing.HTTPRoute) bool) {
	for alias, r := range p {
		if !yield(alias, r) {
			return
		}
	}
}

func (p routeTestHTTPPool) Size() int {
	return len(p)
}

type routeTestHTTPRoute struct {
	routing.HTTPRoute
	onServe func(*http.Request)
}

func (r *routeTestHTTPRoute) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if r.onServe != nil {
		r.onServe(req)
	}
	w.WriteHeader(http.StatusOK)
}
