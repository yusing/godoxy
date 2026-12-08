package iconfetch

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/yusing/godoxy/internal/health"
	"github.com/yusing/godoxy/internal/homepage/icons"
	"github.com/yusing/godoxy/internal/net/gphttp"
	"github.com/yusing/godoxy/internal/net/gphttp/middleware"
	nettypes "github.com/yusing/godoxy/internal/net/types"
	"github.com/yusing/godoxy/internal/route/routes"
	"github.com/yusing/goutils/http/reverseproxy"
	"github.com/yusing/goutils/task"
)

func TestFindIconDoesNotScrapeUnlessHealthy(t *testing.T) {
	t.Parallel()

	for _, status := range []health.HealthStatus{
		health.StatusNapping,
		health.StatusStarting,
		health.StatusUnhealthy,
		health.StatusError,
		health.StatusUnknown,
	} {
		t.Run(status.String(), func(t *testing.T) {
			t.Parallel()
			r := newStubIconRoute(t)
			r.mon.status = status

			result, err := FindIcon(t.Context(), r, "/", icons.VariantNone)

			require.Error(t, err)
			require.Equal(t, http.StatusServiceUnavailable, result.StatusCode)
			require.Zero(t, r.served)
		})
	}
}

func TestFindIconScrapesHealthyRoute(t *testing.T) {
	r := newStubIconRoute(t)
	r.mon.status = health.StatusHealthy
	r.handler = func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Type", "image/png")
		rw.WriteHeader(http.StatusOK)
		_, _ = rw.Write([]byte("png-bytes"))
	}

	result, err := FindIcon(t.Context(), r, "/", icons.VariantNone)

	require.NoError(t, err)
	require.Equal(t, []byte("png-bytes"), result.Icon)
	require.EqualValues(t, 1, r.served)
}

func TestFindIconFaviconHrefDoesNotRecurseIntoFindIcon(t *testing.T) {
	r := newStubIconRoute(t)
	r.mon.status = health.StatusHealthy
	r.handler = func(rw http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/favicon.ico" {
			require.True(t, gphttp.IsNonUserRequest(req.Context()), "favicon follow-up must stay on the non-user request context")
			rw.Header().Set("Content-Type", "image/png")
			rw.WriteHeader(http.StatusOK)
			_, _ = rw.Write([]byte("from-href"))
			return
		}
		rw.Header().Set("Content-Type", "text/html")
		rw.WriteHeader(http.StatusOK)
		_, _ = rw.Write([]byte(`<html><head><link rel="icon" href="/favicon.ico"></head></html>`))
	}

	result, err := FindIcon(t.Context(), r, "/", icons.VariantNone)

	require.NoError(t, err)
	require.Equal(t, []byte("from-href"), result.Icon)
	require.EqualValues(t, 2, r.served)
}

func TestFindIconInstallsScrapedRouteContext(t *testing.T) {
	scrapedRoute := newStubIconRoute(t)
	scrapedRoute.mon.status = health.StatusHealthy
	scrapedRoute.handler = func(rw http.ResponseWriter, req *http.Request) {
		require.Same(t, scrapedRoute, routes.TryGetRoute(req))
		require.Equal(t, scrapedRoute.Name(), routes.TryGetUpstreamName(req))
		require.Equal(t, scrapedRoute.TargetURL().Host, routes.TryGetUpstreamHostPort(req))
		rw.Header().Set("Content-Type", "image/png")
		rw.WriteHeader(http.StatusOK)
		_, _ = rw.Write([]byte("png-bytes"))
	}

	callerRoute := newStubIconRoute(t)
	callerRoute.key = "caller"
	callerRoute.target = nettypes.NewURL(&url.URL{Scheme: "http", Host: "caller.test"})
	callerRequest := httptest.NewRequest(http.MethodGet, "http://dashboard.test/api/v1/favicon", nil)
	callerRequest = routes.WithRouteContext(callerRequest, callerRoute)

	result, err := FindIcon(callerRequest.Context(), scrapedRoute, "/", icons.VariantNone)

	require.NoError(t, err)
	require.Equal(t, []byte("png-bytes"), result.Icon)
	require.EqualValues(t, 1, scrapedRoute.served)
}

func TestFindIconThroughProxyWithRemoteHostMiddleware(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if _, present := req.Header["X-Forwarded-For"]; present {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.UserAgent() == "" || req.Header.Get("X-Middleware-Ran") != "yes" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("icon"))
	}))
	defer upstream.Close()

	r := newStubIconRoute(t)
	r.mon.status = health.StatusHealthy
	target, err := url.Parse(upstream.URL)
	require.NoError(t, err)
	r.target = nettypes.NewURL(target)
	proxy := reverseproxy.NewReverseProxy(r.Name(), target, upstream.Client().Transport)
	_, err = middleware.PatchReverseProxy(proxy, map[string]middleware.OptionsRaw{
		"modify_request": {
			"set_headers": map[string]any{
				"X-Forwarded-For":  "$remote_host",
				"X-Middleware-Ran": "yes",
			},
		},
	})
	require.NoError(t, err)
	r.handler = proxy.ServeHTTP
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	result, err := FindIcon(ctx, r, "/", icons.VariantNone)
	require.NoError(t, err)
	require.Equal(t, []byte("icon"), result.Icon)
	require.Equal(t, 1, r.served)
}

func TestFindIconFailureReturnsAndCaches(t *testing.T) {
	r := newStubIconRoute(t)
	r.mon.status = health.StatusHealthy
	r.handler = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for range 2 {
		result, err := FindIcon(ctx, r, "/", icons.VariantNone)
		require.Error(t, err)
		require.NoError(t, ctx.Err(), "failed scraping must return without a retry loop")
		require.Equal(t, http.StatusBadRequest, result.StatusCode)
	}
	require.Equal(t, 1, r.served, "cached failures must not hammer the upstream")
}

func TestFindIconCancellationDoesNotCacheFailure(t *testing.T) {
	for _, before := range []bool{true, false} {
		name := "during scrape"
		if before {
			name = "before scrape"
		}
		t.Run(name, func(t *testing.T) {
			r := newStubIconRoute(t)
			r.mon.status = health.StatusHealthy
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if before {
				cancel()
			}
			r.handler = func(w http.ResponseWriter, _ *http.Request) {
				cancel()
				w.WriteHeader(http.StatusBadGateway)
			}
			_, err := FindIcon(ctx, r, "/", icons.VariantNone)
			require.ErrorIs(t, err, context.Canceled)

			r.handler = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "image/png")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("recovered"))
			}
			result, err := FindIcon(t.Context(), r, "/", icons.VariantNone)
			require.NoError(t, err)
			require.Equal(t, []byte("recovered"), result.Icon)
		})
	}
}

func TestFindIconRedactsUpstreamErrorBody(t *testing.T) {
	r := newStubIconRoute(t)
	r.mon.status = health.StatusHealthy
	r.handler = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("secret-upstream-token-123"))
	}

	result, err := FindIcon(t.Context(), r, "/", icons.VariantNone)
	require.Error(t, err)
	require.Equal(t, http.StatusForbidden, result.StatusCode)
	require.NotContains(t, err.Error(), "secret-upstream-token-123")
}

func TestFindIconRejectsNonImageResponses(t *testing.T) {
	t.Run("json body rejected", func(t *testing.T) {
		r := newStubIconRoute(t)
		r.mon.status = health.StatusHealthy
		r.handler = func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"api_key":"top-secret"}`))
		}

		result, err := FindIcon(t.Context(), r, "/", icons.VariantNone)
		require.Error(t, err)
		require.Equal(t, http.StatusNotFound, result.StatusCode)
		require.Empty(t, result.Icon)
	})

	t.Run("plain text body rejected", func(t *testing.T) {
		r := newStubIconRoute(t)
		r.mon.status = health.StatusHealthy
		r.handler = func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("SECRET_ENV=1"))
		}

		result, err := FindIcon(t.Context(), r, "/", icons.VariantNone)
		require.Error(t, err)
		require.Equal(t, http.StatusNotFound, result.StatusCode)
		require.Empty(t, result.Icon)
	})

	t.Run("svg xml icon accepted", func(t *testing.T) {
		r := newStubIconRoute(t)
		r.mon.status = health.StatusHealthy
		r.handler = func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`))
		}

		result, err := FindIcon(t.Context(), r, "/", icons.VariantNone)
		require.NoError(t, err)
		require.Equal(t, "image/svg+xml", result.ContentType())
	})

	t.Run("svg xml with leading comment accepted", func(t *testing.T) {
		r := newStubIconRoute(t)
		r.mon.status = health.StatusHealthy
		r.handler = func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<!-- icon --><svg xmlns="http://www.w3.org/2000/svg"></svg>`))
		}

		result, err := FindIcon(t.Context(), r, "/", icons.VariantNone)
		require.NoError(t, err)
		require.Equal(t, "image/svg+xml", result.ContentType())
	})

	t.Run("non-svg xml containing svg tag rejected", func(t *testing.T) {
		r := newStubIconRoute(t)
		r.mon.status = health.StatusHealthy
		r.handler = func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<?xml version="1.0"?><doc><secret>top-secret</secret><svg/></doc>`))
		}

		result, err := FindIcon(t.Context(), r, "/", icons.VariantNone)
		require.Error(t, err)
		require.Equal(t, http.StatusNotFound, result.StatusCode)
		require.Empty(t, result.Icon)
	})

	t.Run("detected png without content-type accepted", func(t *testing.T) {
		pngHeader := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13}
		r := newStubIconRoute(t)
		r.mon.status = health.StatusHealthy
		r.handler = func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(pngHeader)
		}

		result, err := FindIcon(t.Context(), r, "/", icons.VariantNone)
		require.NoError(t, err)
		require.Equal(t, "image/png", result.ContentType())
	})
}

// Upstreams often label icons with a non-image type; the bytes decide, and the
// icon is served under the detected image type, never the declared one.
func TestFindIconAcceptsMislabelledIcons(t *testing.T) {
	for _, tc := range []struct {
		name, declared, want string
		body                 []byte
	}{
		{"ico as application/x-icon", "application/x-icon", "image/x-icon", []byte{0, 0, 1, 0, 1, 0, 16, 16}},
		{"png as text/plain", "text/plain; charset=utf-8", "image/png", []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13}},
		{"svg as text/plain", "text/plain; charset=utf-8", "image/svg+xml", []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newStubIconRoute(t)
			r.mon.status = health.StatusHealthy
			r.handler = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.declared)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(tc.body)
			}

			result, err := FindIcon(t.Context(), r, "/", icons.VariantNone)
			require.NoError(t, err)
			require.Equal(t, tc.body, result.Icon)
			require.Equal(t, tc.want, result.ContentType())
		})
	}
}

type stubIconRoute struct {
	key     string
	target  *nettypes.URL
	mon     stubHealthMonitor
	handler http.HandlerFunc
	served  int
}

func newStubIconRoute(t *testing.T) *stubIconRoute {
	t.Helper()
	return &stubIconRoute{
		key:    t.Name(),
		target: nettypes.NewURL(&url.URL{Scheme: "http", Host: "icon.test"}),
	}
}

func (r *stubIconRoute) Key() string                         { return r.key }
func (r *stubIconRoute) Name() string                        { return r.key }
func (r *stubIconRoute) ProviderName() string                { return "test" }
func (r *stubIconRoute) References() []string                { return nil }
func (r *stubIconRoute) TargetURL() *nettypes.URL            { return r.target }
func (r *stubIconRoute) HealthMonitor() health.HealthMonitor { return r.mon }
func (r *stubIconRoute) ServeHTTP(rw http.ResponseWriter, req *http.Request) {
	r.served++
	if r.handler != nil {
		r.handler(rw, req)
	}
}

type stubHealthMonitor struct {
	status health.HealthStatus
}

func (m stubHealthMonitor) Start(task.Parent) error { return nil }
func (m stubHealthMonitor) Task() *task.Task        { return nil }
func (m stubHealthMonitor) Finish(any)              {}
func (m stubHealthMonitor) String() string          { return "stub" }
func (m stubHealthMonitor) Name() string            { return "stub" }
func (m stubHealthMonitor) Status() health.HealthStatus {
	return m.status
}
func (m stubHealthMonitor) Uptime() time.Duration  { return 0 }
func (m stubHealthMonitor) Latency() time.Duration { return 0 }
func (m stubHealthMonitor) Detail() string         { return "" }
func (m stubHealthMonitor) MarshalJSON() ([]byte, error) {
	return json.Marshal(m.status.String())
}

var _ http.Handler = (*stubIconRoute)(nil)
