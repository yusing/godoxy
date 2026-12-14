package api

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yusing/godoxy/internal/entrypoint"
	"github.com/yusing/godoxy/internal/homepage"
	"github.com/yusing/godoxy/internal/homepage/icons"
	iconfetch "github.com/yusing/godoxy/internal/homepage/icons/fetch"
	"github.com/yusing/godoxy/internal/route"
	"github.com/yusing/godoxy/internal/routeimpl"
	"github.com/yusing/godoxy/internal/routing"
	"github.com/yusing/goutils/pool"
	"github.com/yusing/goutils/task"
)

type stubFavIconHTTPRoute struct {
	*route.Route
	override *icons.URL
}

func (r *stubFavIconHTTPRoute) HomepageItem() homepage.Item {
	item := r.Route.HomepageItem()
	if r.override != nil {
		item.Icon = r.override
	}
	return item
}

func (r *stubFavIconHTTPRoute) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNotFound)
}

type stubFavIconEntrypoint struct {
	routing.Entrypoint
	httpRoutes   *pool.Pool[routing.HTTPRoute]
	streamRoutes *pool.Pool[routing.StreamRoute]
}

func (e *stubFavIconEntrypoint) StreamRoutes() routing.PoolLike[routing.StreamRoute] {
	return e.streamRoutes
}

func (e *stubFavIconEntrypoint) HTTPRoutes() routing.PoolLike[routing.HTTPRoute] {
	return e.httpRoutes
}

func TestFavIconSecurityHeaders(t *testing.T) {
	svgPayload := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(document.cookie)</script></svg>`)
	pngPayload := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13}

	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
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
		Entrypoint:   entrypoint.NewEntrypoint(parent, nil),
		httpRoutes:   httpRoutes,
		streamRoutes: pool.New[routing.StreamRoute]("test_stream_routes", "test"),
	}
	entrypoint.SetCtx(parent, ep)

	icon := func(path string) *icons.URL {
		return &icons.URL{Source: icons.SourceAbsolute, FullURL: new(upstream.URL + path)}
	}
	httpRoutes.Add(&stubFavIconHTTPRoute{Route: &route.Route{
		Alias: "svg-app", Homepage: &homepage.ItemConfig{Icon: icon("/evil.svg")},
	}})
	httpRoutes.Add(&stubFavIconHTTPRoute{
		Route:    &route.Route{Alias: "png-app", Homepage: &homepage.ItemConfig{Icon: icon("/logo.png")}},
		override: icon("/logo.png?size=32"),
	})
	ep.streamRoutes.Add(&routeimpl.StreamRoute{Route: &route.Route{
		Alias: "stream-app", Homepage: &homepage.ItemConfig{Icon: icon("/logo.png?size=64")},
	}})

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
			name:            "base icon with dashboard override",
			query:           "url=" + url.QueryEscape(upstream.URL+"/logo.png"),
			wantStatus:      http.StatusOK,
			wantContentType: "image/png",
			wantBody:        pngPayload,
		},
		{
			name:            "dashboard override",
			query:           "url=" + url.QueryEscape(upstream.URL+"/logo.png?size=32"),
			wantStatus:      http.StatusOK,
			wantContentType: "image/png",
			wantBody:        pngPayload,
		},
		{
			name:            "configured stream route icon",
			query:           "url=" + url.QueryEscape(upstream.URL+"/logo.png?size=64"),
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
			name:       "unconfigured path",
			query:      "url=" + url.QueryEscape(upstream.URL+"/other.png"),
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "unconfigured query even with valid alias and variant",
			query:      "alias=png-app&variant=dark&url=" + url.QueryEscape(upstream.URL+"/logo.png?size=16"),
			wantStatus: http.StatusNotFound,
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

			before := requests.Load()
			handler.ServeHTTP(rec, req)
			if tc.wantStatus != http.StatusOK {
				require.Equal(t, before, requests.Load(), "rejected requests must not fetch")
			}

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

	// Authorization must precede the URL cache, even after a route disappears.
	httpRoutes.DelKey("png-app")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/favicon?url="+url.QueryEscape(upstream.URL+"/logo.png"), nil).WithContext(parent.Context())
	req.AddCookie(session)
	rec := httptest.NewRecorder()
	before := requests.Load()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.Equal(t, before, requests.Load())
}
