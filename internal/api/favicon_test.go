package api

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yusing/godoxy/internal/entrypoint"
	"github.com/yusing/godoxy/internal/homepage"
	"github.com/yusing/godoxy/internal/homepage/icons"
	iconfetch "github.com/yusing/godoxy/internal/homepage/icons/fetch"
	"github.com/yusing/godoxy/internal/route"
	"github.com/yusing/godoxy/internal/routing"
	"github.com/yusing/goutils/pool"
	"github.com/yusing/goutils/task"
)

type stubFavIconHTTPRoute struct {
	*route.Route
}

func (r *stubFavIconHTTPRoute) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNotFound)
}

type stubFavIconEntrypoint struct {
	routing.Entrypoint
	httpRoutes *pool.Pool[routing.HTTPRoute]
}

func (e *stubFavIconEntrypoint) HTTPRoutes() routing.PoolLike[routing.HTTPRoute] {
	return e.httpRoutes
}

func TestFavIconSecurityHeaders(t *testing.T) {
	svgPayload := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(document.cookie)</script></svg>`)
	pngPayload := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/evil.svg":
			w.Header().Set("Content-Type", "image/svg+xml")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(svgPayload)
		case "/logo.png":
			w.Header().Set("Content-Type", "image/png")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(pngPayload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(upstream.Close)

	handler := newAuthenticatedHandler(t)
	session := &http.Cookie{Name: "godoxy_token", Value: issueSessionToken(t)}

	parent := task.GetTestTask(t)
	httpRoutes := pool.New[routing.HTTPRoute]("test_http_routes", "test")
	ep := &stubFavIconEntrypoint{
		Entrypoint: entrypoint.NewEntrypoint(parent, nil),
		httpRoutes: httpRoutes,
	}
	entrypoint.SetCtx(parent, ep)

	svgURL := upstream.URL + "/evil.svg"
	r := &route.Route{
		Alias: "svg-app",
		Homepage: &homepage.ItemConfig{
			Icon: &icons.URL{
				Source:  icons.SourceAbsolute,
				FullURL: &svgURL,
			},
		},
	}
	httpRoutes.Add(&stubFavIconHTTPRoute{Route: r})

	for _, tc := range []struct {
		name            string
		query           string
		wantStatus      int
		wantContentType string
		wantBody        []byte
	}{
		{
			name:            "url svg",
			query:           "url=" + url.QueryEscape(upstream.URL+"/evil.svg"),
			wantStatus:      http.StatusOK,
			wantContentType: "image/svg+xml",
			wantBody:        svgPayload,
		},
		{
			name:            "url png",
			query:           "url=" + url.QueryEscape(upstream.URL+"/logo.png"),
			wantStatus:      http.StatusOK,
			wantContentType: "image/png",
			wantBody:        pngPayload,
		},
		{
			name:            "alias svg",
			query:           "alias=svg-app",
			wantStatus:      http.StatusOK,
			wantContentType: "image/svg+xml",
			wantBody:        svgPayload,
		},
		{
			name:       "invalid url error",
			query:      "url=javascript:alert(1)",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "missing params error",
			query:      "",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "unknown alias error",
			query:      "alias=does-not-exist",
			wantStatus: http.StatusNotFound,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/favicon?"+tc.query, nil).WithContext(parent.Context())
			req.AddCookie(session)
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req)

			require.Equal(t, tc.wantStatus, rec.Code)
			require.Equal(t, iconfetch.FaviconCSP, rec.Header().Get("Content-Security-Policy"))
			require.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
			if tc.wantContentType != "" {
				require.Equal(t, tc.wantContentType, rec.Header().Get("Content-Type"))
			}
			if tc.wantBody != nil {
				require.Equal(t, tc.wantBody, rec.Body.Bytes())
			}
		})
	}
}
