package entrypoint

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestServeHTTPRejectsOpaqueTargetBeforeRouting(t *testing.T) {
	ep := NewTestEntrypoint(t, nil)
	srv := newTestHTTPServer(t, ep)
	route := newFakeHTTPRoute(t, "test-route", "")
	calls := 0
	route.handler = func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusNoContent)
	}
	srv.AddRoute(route)

	req := httptest.NewRequest(http.MethodGet, "urn:example", nil)
	req.Host = "test-route"
	require.NotEmpty(t, req.URL.Opaque)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Zero(t, calls)

	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://test-route/", nil))
	require.Equal(t, http.StatusNoContent, rec.Code)
	require.Equal(t, 1, calls)
}
