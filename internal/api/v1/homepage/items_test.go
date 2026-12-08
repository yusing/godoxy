package homepageapi_test

import (
	json "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	homepageapi "github.com/yusing/godoxy/internal/api/v1/homepage"
	"github.com/yusing/godoxy/internal/entrypoint"
	"github.com/yusing/godoxy/internal/homepage"
	"github.com/yusing/godoxy/internal/route"
	"github.com/yusing/godoxy/internal/routing"
	"github.com/yusing/goutils/pool"
	"github.com/yusing/goutils/task"
)

type stubHTTPRoute struct {
	*route.Route
}

func (r *stubHTTPRoute) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
}

type stubEntrypoint struct {
	routing.Entrypoint
	httpRoutes   *pool.Pool[routing.HTTPRoute]
	matchDomains []string
	publicURLs   []string
}

func (e *stubEntrypoint) HTTPRoutes() routing.PoolLike[routing.HTTPRoute] {
	return e.httpRoutes
}

func (e *stubEntrypoint) MatchDomains() []string {
	return e.matchDomains
}

func (e *stubEntrypoint) PublicURLs(routing.Route) []string {
	return e.publicURLs
}

func TestItemsURLs(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, tc := range []struct {
		name           string
		alias          string
		overrideURL    string
		matchDomains   []string
		publicURLs     []string
		host           string
		forwardedHost  string
		forwardedProto string
		wantURL        string
	}{
		{
			name:           "short alias behind reverse proxy uses request scheme and domain",
			alias:          "forgejo",
			matchDomains:   []string{".us.6uo.me"},
			publicURLs:     []string{"http://forgejo.us.6uo.me:8090"},
			host:           "127.0.0.1:8090",
			forwardedHost:  "godoxy-next.us.6uo.me",
			forwardedProto: "https",
			wantURL:        "https://forgejo.us.6uo.me",
		},
		{
			name:           "multi-domain access keeps accessed domain and port",
			alias:          "forgejo",
			matchDomains:   []string{".us.6uo.me", ".second.net"},
			publicURLs:     []string{"https://forgejo.us.6uo.me", "https://forgejo.second.net"},
			host:           "godoxy.second.net:8443",
			forwardedProto: "https",
			wantURL:        "https://forgejo.second.net:8443",
		},
		{
			name:           "dotted short alias appends matched domain (#276)",
			alias:          "app.dev",
			matchDomains:   []string{".us.6uo.me"},
			host:           "godoxy.us.6uo.me",
			forwardedProto: "https",
			wantURL:        "https://app.dev.us.6uo.me",
		},
		{
			name:           "fqdn alias inside match_domains is kept as-is",
			alias:          "forgejo.us.6uo.me",
			matchDomains:   []string{".us.6uo.me"},
			host:           "godoxy.us.6uo.me",
			forwardedProto: "https",
			wantURL:        "https://forgejo.us.6uo.me",
		},
		{
			name:           "apex alias matching match_domains is kept as-is",
			alias:          "us.6uo.me",
			matchDomains:   []string{".us.6uo.me"},
			host:           "godoxy.us.6uo.me",
			forwardedProto: "https",
			wantURL:        "https://us.6uo.me",
		},
		{
			name:           "label boundary mismatch still appends base domain",
			alias:          "notexample.com",
			matchDomains:   []string{".example.com"},
			host:           "godoxy.example.com",
			forwardedProto: "https",
			wantURL:        "https://notexample.com.example.com",
		},
		{
			name:           "no match_domains treats dotted alias as fqdn",
			alias:          "app.other.test",
			host:           "dashboard.example.com:8443",
			forwardedProto: "https",
			wantURL:        "https://app.other.test",
		},
		{
			name:           "no match_domains preserves single-dot host for short alias",
			alias:          "app",
			host:           "example.com",
			forwardedProto: "http",
			wantURL:        "http://app.example.com",
		},
		{
			name:           "ip request falls back to entrypoint public url",
			alias:          "forgejo",
			matchDomains:   []string{".us.6uo.me"},
			publicURLs:     []string{"https://forgejo.us.6uo.me"},
			host:           "127.0.0.1:8888",
			forwardedProto: "http",
			wantURL:        "https://forgejo.us.6uo.me",
		},
		{
			name:           "localhost request falls back to entrypoint public url",
			alias:          "forgejo",
			matchDomains:   []string{".us.6uo.me"},
			publicURLs:     []string{"https://forgejo.us.6uo.me"},
			host:           "localhost:8888",
			forwardedProto: "http",
			wantURL:        "https://forgejo.us.6uo.me",
		},
		{
			name:           "explicit homepage url with scheme takes precedence",
			alias:          "app",
			overrideURL:    "https://custom.test/path",
			matchDomains:   []string{".us.6uo.me"},
			host:           "godoxy.us.6uo.me",
			forwardedProto: "http",
			wantURL:        "https://custom.test/path",
		},
		{
			name:           "explicit homepage url without scheme gets request proto",
			alias:          "app",
			overrideURL:    "custom.test/path",
			host:           "godoxy.us.6uo.me",
			forwardedProto: "https",
			wantURL:        "https://custom.test/path",
		},
		{
			name:           "invalid homepage url falls back to request-based url",
			alias:          "app",
			overrideURL:    "://bad url",
			host:           "dashboard.example.com:9000",
			forwardedProto: "http",
			wantURL:        "http://app.example.com:9000",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			httpRoutes := pool.New[routing.HTTPRoute]("http_routes", "http_routes")
			httpRoutes.Add(&stubHTTPRoute{
				Route: &route.Route{
					Alias: tc.alias,
					Homepage: &homepage.ItemConfig{
						Name: tc.alias,
						Show: true,
						URL:  tc.overrideURL,
					},
				},
			})

			testTask := task.GetTestTask(t)
			entrypoint.SetCtx(testTask, &stubEntrypoint{
				httpRoutes:   httpRoutes,
				matchDomains: tc.matchDomains,
				publicURLs:   tc.publicURLs,
			})

			router := gin.New()
			router.GET("/homepage/items", homepageapi.Items)

			req := httptest.NewRequest(http.MethodGet, "/homepage/items", nil).WithContext(testTask.Context())
			req.Host = tc.host
			if tc.forwardedHost != "" {
				req.Header.Set("X-Forwarded-Host", tc.forwardedHost)
			}
			if tc.forwardedProto != "" {
				req.Header.Set("X-Forwarded-Proto", tc.forwardedProto)
			}

			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())

			var categories homepage.Homepage
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &categories))

			got := make(map[string]string)
			for _, cat := range categories {
				for _, item := range cat.Items {
					got[item.Alias] = item.URL
				}
			}
			require.Equal(t, map[string]string{tc.alias: tc.wantURL}, got)
		})
	}
}
