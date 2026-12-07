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
		{"absolute_https", "https://entry.example/ok", http.StatusTemporaryRedirect, "https://entry.example/ok"},
		{"root_relative", "/ok", http.StatusTemporaryRedirect, "/ok"},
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
