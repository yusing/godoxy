package rules_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	. "github.com/yusing/godoxy/internal/route/rules"
)

func TestRedirectVar_RelativeTarget(t *testing.T) {
	var rules Rules
	require.NoError(t, rules.Parse(`
path /old {
  redirect /v2$req_path
}`))

	handler := rules.BuildHandler(mockUpstream(http.StatusOK, "should not be called"))

	req := httptest.NewRequest(http.MethodGet, "/old", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	assert.Equal(t, http.StatusTemporaryRedirect, w.Code)
	assert.Equal(t, "/v2/old", w.Header().Get("Location"))
}

func TestRedirectVar_AbsoluteTarget(t *testing.T) {
	var rules Rules
	require.NoError(t, rules.Parse(`
path /old {
  redirect https://entry.example$req_path
}`))

	handler := rules.BuildHandler(mockUpstream(http.StatusOK, "should not be called"))

	req := httptest.NewRequest(http.MethodGet, "/old", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	assert.Equal(t, http.StatusTemporaryRedirect, w.Code)
	assert.Equal(t, "https://entry.example/old", w.Header().Get("Location"))
}

func TestRedirectVar_StaticTargetWithDollarDigit(t *testing.T) {
	// A '$' followed by a digit is literal text rather than a variable reference,
	// so these targets load as static URLs and are redirected verbatim.
	tests := []struct {
		name         string
		rule         string
		path         string
		wantLocation string
	}{
		{"version_suffix", "redirect /v1$2", "/short", "/v1$2"},
		{"price_suffix", "redirect /pricing$99", "/price", "/pricing$99"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var rules Rules
			require.NoError(t, rules.Parse("path "+tc.path+" {\n  "+tc.rule+"\n}"))

			handler := rules.BuildHandler(mockUpstream(http.StatusOK, "should not be called"))
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)

			assert.Equal(t, http.StatusTemporaryRedirect, w.Code)
			assert.Equal(t, tc.wantLocation, w.Header().Get("Location"))
		})
	}
}

func TestRedirectVar_AbsoluteTemplateKeepsLiteralHost(t *testing.T) {
	// An absolute template must keep a literal host: the expanded target may only
	// append to it, so userinfo, a different host or a different port are rejected.
	tests := []struct {
		name         string
		suffix       string
		wantStatus   int
		wantLocation string
	}{
		{"path_suffix", "/ok", http.StatusTemporaryRedirect, "https://entry.example/ok"},
		{"userinfo", "@evil.example/x", http.StatusInternalServerError, ""},
		{"host_suffix", ".evil.example/x", http.StatusInternalServerError, ""},
		{"port_suffix", ":8443/ok", http.StatusInternalServerError, ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var rules Rules
			require.NoError(t, rules.Parse(`
path /go {
  redirect https://entry.example$header(X-Suffix)
}`))

			handler := rules.BuildHandler(mockUpstream(http.StatusOK, "should not be called"))
			req := httptest.NewRequest(http.MethodGet, "/go", nil)
			req.Header.Set("X-Suffix", tc.suffix)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)

			assert.Equal(t, tc.wantStatus, w.Code)
			assert.Equal(t, tc.wantLocation, w.Header().Get("Location"))
		})
	}
}

func TestRedirectVar_RejectsDynamicHostTemplate(t *testing.T) {
	// A variable in the host position is rejected while loading, before any
	// request can supply the value.
	var rules Rules
	err := rules.Parse(`
path /go {
  redirect https://$req_host/x
}`)
	require.ErrorContains(t, err, "must not contain variables in the host")
}

func TestRedirectVar_RequiresCallParenthesisAfterVarName(t *testing.T) {
	// "/(a)" after the variable name is literal text, not a call argument, so the
	// target is not rewritten into a call result; the rule is rejected instead.
	var rules Rules
	err := rules.Parse(`
path /p {
  redirect /p$url_path/(a)
}`)
	require.ErrorContains(t, err, "must be followed by '('")
}

func TestRedirectVar_QueryVarShapeIsAVariable(t *testing.T) {
	// A '$' followed by a letter is still a variable reference inside a query
	// string, so an undefined name is a load-time error; only '$' + digit is
	// literal. This is why "https://x/?$filter=a" cannot load as a static target.
	var rules Rules
	err := rules.Parse(`
path /q {
  redirect https://x/?$filter=a
}`)
	require.ErrorContains(t, err, "unexpected variable")
}

func TestRedirectVar_StaticTargetUnchanged(t *testing.T) {
	var rules Rules
	require.NoError(t, rules.Parse(`
path /old-path {
  redirect /new-path
}`))

	handler := rules.BuildHandler(mockUpstream(http.StatusOK, "should not be called"))

	req := httptest.NewRequest(http.MethodGet, "/old-path", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	assert.Equal(t, http.StatusTemporaryRedirect, w.Code)
	assert.Equal(t, "/new-path", w.Header().Get("Location"))
}

func TestRedirectVar_RejectsResponseVariable(t *testing.T) {
	var rules Rules
	err := rules.Parse(`
path /old {
  redirect https://e.example$status_code
}`)
	require.ErrorIs(t, err, ErrInvalidArguments, "response variables are not available in a request-phase redirect")
}

func TestRedirectVar_RejectsUnsafeExpandedTarget(t *testing.T) {
	tests := []struct {
		name         string
		target       string
		wantStatus   int
		wantLocation string
	}{
		{"protocol_relative", "//evil.example/x", http.StatusInternalServerError, ""},
		{"non_http_scheme", "javascript:alert(1)", http.StatusInternalServerError, ""},
		{"relative_without_slash", "relative/path", http.StatusInternalServerError, ""},
		{"backslash", "/\\evil.example/x", http.StatusInternalServerError, ""},
		{"control_character_nul", "/ok\x00evil", http.StatusInternalServerError, ""},
		{"control_character_del", "/ok\x7fevil", http.StatusInternalServerError, ""},
		{"https_without_host", "https:", http.StatusInternalServerError, ""},
		{"http_without_host", "http:/path", http.StatusInternalServerError, ""},
		{"triple_slash", "///evil.example/x", http.StatusInternalServerError, ""},
		{"root_relative", "/ok", http.StatusTemporaryRedirect, "/ok"},
		// The template "$header(X-Target)" is not absolute, so an absolute
		// expansion could point at any host and must be rejected.
		{"absolute_https_from_relative_template", "https://entry.example/ok", http.StatusInternalServerError, ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var rules Rules
			require.NoError(t, rules.Parse(`
path /go {
  redirect $header(X-Target)
}`))

			handler := rules.BuildHandler(mockUpstream(http.StatusOK, "should not be called"))
			req := httptest.NewRequest(http.MethodGet, "/go", nil)
			req.Header.Set("X-Target", tc.target)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)

			assert.Equal(t, tc.wantStatus, w.Code)
			assert.Equal(t, tc.wantLocation, w.Header().Get("Location"))
		})
	}
}

func TestRedirectVar_BareStaticVarAsFuncArg(t *testing.T) {
	// A bare static request variable must be accepted as a function argument;
	// the escaped path is preserved through the expansion.
	var rules Rules
	require.NoError(t, rules.Parse(`
path glob(/docs/*) {
  set resp_header X-Path $url_path($req_uri)
}`))

	handler := rules.BuildHandler(mockUpstream(http.StatusOK, "ok"))
	req := httptest.NewRequest(http.MethodGet, "http://entry.example/docs/report%3Ffinal?x=1", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "/docs/report%3Ffinal", w.Header().Get("X-Path"))
}

func TestRedirectVar_EscapedRequestURI(t *testing.T) {
	// $req_uri keeps percent-encoding and the query string.
	var rules Rules
	require.NoError(t, rules.Parse(`
path glob(/docs/*) {
  redirect /v2$req_uri
}`))

	handler := rules.BuildHandler(mockUpstream(http.StatusOK, "should not be called"))
	req := httptest.NewRequest(http.MethodGet, "http://entry.example/docs/report%3Ffinal?x=1", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	assert.Equal(t, http.StatusTemporaryRedirect, w.Code)
	assert.Equal(t, "/v2/docs/report%3Ffinal?x=1", w.Header().Get("Location"))
}

func TestRuleRewriteLocationComposition(t *testing.T) {
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "http://origin.internal:8443/dir/?x=1")
		w.WriteHeader(http.StatusMovedPermanently)
	})

	var rules Rules
	require.NoError(t, rules.Parse(`
status 3xx {
  set resp_header Location https://entry.example$url_request_uri($resp_header(Location))
}`))

	handler := rules.BuildHandler(upstream)
	req := httptest.NewRequest(http.MethodGet, "http://entry.example/dir", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	assert.Equal(t, http.StatusMovedPermanently, w.Code)
	assert.Equal(t, "https://entry.example/dir/?x=1", w.Header().Get("Location"))
}

func TestRedirectRejectedTerminatesBeforeFallbackRule(t *testing.T) {
	var rules Rules
	require.NoError(t, rules.Parse(`
path /go {
  redirect $header(X-Target)
}
path glob(/*) {
  upstream
}`))

	upstreamCalled := false
	handler := rules.BuildHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalled = true
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "http://entry.example/go", nil)
	req.Header.Set("X-Target", "https://evil.example/ok")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	assert.False(t, upstreamCalled)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Empty(t, w.Header().Get("Location"))
}

func TestRedirectEscapedLiteralHostAllowed(t *testing.T) {
	var rules Rules
	require.NoError(t, rules.Parse(`
path glob(/old/*) {
  redirect http://[fe80::1%25eth0]/new$req_uri
}`))

	handler := rules.BuildHandler(mockUpstream(http.StatusOK, "should not be called"))
	req := httptest.NewRequest(http.MethodGet, "http://entry.example/old/page?a=1", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	assert.Equal(t, http.StatusTemporaryRedirect, w.Code)
	assert.Equal(t, "http://[fe80::1%25eth0]/new/old/page?a=1", w.Header().Get("Location"))
}
