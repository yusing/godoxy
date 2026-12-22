package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/yusing/godoxy/internal/routing"
)

// CGI environment mappings retain digits and map each punctuation byte to
// one separator, including consecutive punctuation; they do not collapse it.
func TestCGIPolicyHeaderNames(t *testing.T) {
	for _, sep := range "!#$%&'*+-.^_`|~" {
		assert.Equal(t, "sample-2-name", foldHeaderName("Sample"+string(sep)+"2-Name"))
	}
	assert.Equal(t, "sample--2", foldHeaderName("SAMPLE_.2"))

	m := forwardAuthMiddleware{ForwardAuthMiddlewareOpts: ForwardAuthMiddlewareOpts{
		AuthResponseHeaders: []string{"Sample-Label"},
	}}
	h := http.Header{"Sample.Label": {"blue"}, "Sample.Notes": {"green"}}
	m.stripClientIdentity(h)
	assert.Equal(t, http.Header{"Sample.Notes": {"green"}}, h)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header = http.Header{"X.Forwarded.Label": {"blue"}, "Sample.Notes": {"green"}}
	assert.True(t, (hideXForwarded{}).before(httptest.NewRecorder(), req))
	assert.Equal(t, http.Header{"Sample.Notes": {"green"}}, req.Header)
}

type forwardAuthTestEntrypoint struct {
	routing.Entrypoint
	route routing.HTTPRoute
}

func (ep forwardAuthTestEntrypoint) HTTPRoutes() routing.PoolLike[routing.HTTPRoute] {
	return forwardAuthTestRoutes{route: ep.route}
}

type forwardAuthTestRoutes struct {
	route routing.HTTPRoute
}

func (routes forwardAuthTestRoutes) Get(alias string) (routing.HTTPRoute, bool) {
	if alias != routes.route.Name() {
		return nil, false
	}
	return routes.route, true
}

func (routes forwardAuthTestRoutes) Iter(yield func(alias string, route routing.HTTPRoute) bool) {
	yield(routes.route.Name(), routes.route)
}

func (forwardAuthTestRoutes) Size() int {
	return 1
}

func TestForwardAuthDoesNotForwardClientIdentityHeaders(t *testing.T) {
	authServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Remote-User", "authenticated-user")
		w.Header().Set("X-Auth-Role", "member")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer authServer.Close()

	forwardAuth, err := ForwardAuth.New(map[string]any{
		"route":         "auth",
		"auth_endpoint": "/",
	})
	require.NoError(t, err)

	ep := forwardAuthTestEntrypoint{route: fakeMiddlewareHTTPRoute{
		name:      "auth",
		targetURL: mustParseURL(authServer.URL),
	}}
	req := httptest.NewRequest(http.MethodGet, "http://upstream.example/protected", nil)
	req.Header.Set("Remote-User", "spoofed-user")
	req.Header.Set("Remote-Groups", "admins")
	req.Header.Set("Remote_User", "spoofed-underscore-user")
	req.Header.Set("Remote_Groups", "admins-underscore")
	req.Header["remote_email"] = []string{"spoofed@example.com"}
	req = req.WithContext(context.WithValue(req.Context(), routing.EntrypointContextKey{}, ep))

	upstreamCalled := false
	forwardAuth.ModifyRequest(func(_ http.ResponseWriter, upstreamReq *http.Request) {
		upstreamCalled = true
		assert.Equal(t, "authenticated-user", upstreamReq.Header.Get("Remote-User"))
		assert.Empty(t, upstreamReq.Header.Get("Remote-Groups"))
		assert.Empty(t, upstreamReq.Header.Values("Remote_User"))
		assert.Empty(t, upstreamReq.Header.Values("Remote_Groups"))
		assert.NotContains(t, upstreamReq.Header, "remote_email")
	}, httptest.NewRecorder(), req)

	assert.True(t, upstreamCalled)

	customForwardAuth, err := ForwardAuth.New(map[string]any{
		"route":         "auth",
		"auth_endpoint": "/",
		"headers":       []string{"X-Auth-Role", "X-Auth-Permissions"},
	})
	require.NoError(t, err)

	req = httptest.NewRequest(http.MethodGet, "http://upstream.example/protected", nil)
	req.Header.Set("Remote-Groups", "admins")
	req.Header.Set("Remote_User", "spoofed-user")
	req.Header.Set("X-Auth-Role", "admin")
	req.Header.Set("X_Auth_Role", "superadmin")
	req.Header.Set("X-Auth-Permissions", "root")
	req.Header.Set("X-Auth_Permissions", "root-mixed")
	req = req.WithContext(context.WithValue(req.Context(), routing.EntrypointContextKey{}, ep))
	customUpstreamCalled := false
	customForwardAuth.ModifyRequest(func(_ http.ResponseWriter, upstreamReq *http.Request) {
		customUpstreamCalled = true
		assert.Empty(t, upstreamReq.Header.Get("Remote-Groups"))
		assert.Empty(t, upstreamReq.Header.Values("Remote_User"))
		assert.Equal(t, "member", upstreamReq.Header.Get("X-Auth-Role"))
		assert.Empty(t, upstreamReq.Header.Values("X_Auth_Role"))
		assert.Empty(t, upstreamReq.Header.Get("X-Auth-Permissions"))
		assert.Empty(t, upstreamReq.Header.Values("X-Auth_Permissions"))
	}, httptest.NewRecorder(), req)
	assert.True(t, customUpstreamCalled)
}

func TestForwardAuthSubrequestHeaders(t *testing.T) {
	stripped := []string{
		"Remote-User", "Remote-Id", "X-Role", "Forwarded", "X-Forwarded-Port",
		"X-Original-URL", "X-Original-URI", "X-Original-Method", "X-Auth-Request-Redirect",
		"Remote_User", "Remote_Groups", "X_Role",
		"X_Forwarded_For", "X_Forwarded_Proto", "X_Forwarded_Host", "X_Forwarded_Uri",
		"X_Forwarded_Method", "X_Forwarded_Port", "X_Forwarded-Proto",
		"X_Original_URL", "X_Original_URI", "X_Original_Method", "X-Original_URI",
		"X_Auth_Request_Redirect", "X_Real_IP",
	}
	authServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, http.MethodPost, r.Header.Get("X-Forwarded-Method"))
		assert.Equal(t, "/resource?q=1", r.Header.Get("X-Forwarded-Uri"))
		assert.Equal(t, "upstream.example", r.Header.Get("X-Forwarded-Host"))
		assert.Equal(t, "http", r.Header.Get("X-Forwarded-Proto"))
		assert.Equal(t, "192.0.2.1", r.Header.Get("X-Forwarded-For"))
		assert.Equal(t, "192.0.2.1", r.Header.Get("X-Real-IP"))
		assert.Equal(t, "session=test", r.Header.Get("Cookie"))
		assert.Equal(t, "Bearer test", r.Header.Get("Authorization"))
		for _, name := range stripped {
			assert.Empty(t, r.Header.Values(name), name)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer authServer.Close()

	auth, err := ForwardAuth.New(map[string]any{"route": "auth", "headers": []string{"X-Role"}})
	require.NoError(t, err)
	ep := forwardAuthTestEntrypoint{route: fakeMiddlewareHTTPRoute{
		name: "auth", targetURL: mustParseURL(authServer.URL),
	}}
	req := httptest.NewRequest(http.MethodPost, "http://upstream.example/resource?q=1", nil)
	req.RemoteAddr = "192.0.2.1:8080"
	req.Header.Set("Cookie", "session=test")
	req.Header.Set("Authorization", "Bearer test")
	for _, name := range stripped {
		req.Header.Set(name, "client")
	}
	req.Header.Set("X-Real-IP", "client")
	req.Header.Set("X-Forwarded-Method", "client")
	req.Header.Set("X-Forwarded-Proto", "https")
	req = req.WithContext(context.WithValue(req.Context(), routing.EntrypointContextKey{}, ep))
	require.True(t, auth.TryModifyRequest(httptest.NewRecorder(), req))
	assert.Equal(t, "client", req.Header.Get("X-Original-URI"), "proxy metadata cleanup is local to the auth request")
	assert.Empty(t, req.Header.Values("Remote_User"))
	assert.Empty(t, req.Header.Values("X_Role"))
}

func TestForwardAuthBypassClearsIdentity(t *testing.T) {
	auth, err := ForwardAuth.New(map[string]any{
		"bypass":  []string{"path /health"},
		"headers": []string{"X-Role"},
	})
	require.NoError(t, err)

	for _, path := range []string{"/health", "/favicon.ico"} {
		t.Run(path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Remote-User", "client")
			req.Header.Set("Remote-Groups", "client")
			req.Header.Set("Remote_User", "client")
			req.Header.Set("Remote_Groups", "client")
			req.Header["remote_email"] = []string{"client"}
			req.Header.Set("X-Role", "client")
			req.Header["x-role"] = []string{"client"}
			req.Header.Set("X_Role", "client")
			req.Header["x_role"] = []string{"client"}
			req.Header.Set("Accept", "text/plain")
			require.True(t, auth.TryModifyRequest(httptest.NewRecorder(), req))
			assert.Equal(t, http.Header{"Accept": {"text/plain"}}, req.Header)
		})
	}
}
