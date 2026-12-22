package middleware

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/yusing/godoxy/internal/routing"
	httputils "github.com/yusing/goutils/http"
	"github.com/yusing/goutils/http/httpheaders"
)

type (
	forwardAuthMiddleware struct {
		ForwardAuthMiddlewareOpts
	}

	ForwardAuthMiddlewareOpts struct {
		Route               string   `json:"route" validate:"required"`             // route name (alias), default: "tinyauth"
		AuthEndpoint        string   `json:"auth_endpoint" validate:"required,uri"` // default: "/api/auth/nginx"
		AuthResponseHeaders []string `json:"headers"`                               // additional headers to forward from auth server to upstream, e.g. ["Remote-User", "Remote-Name"]

		httpClient *http.Client
	}
)

var (
	ForwardAuth                       = NewMiddleware[forwardAuthMiddleware]()
	forwardAuthDefaultIdentityHeaders = []string{"Remote-User", "Remote-Name", "Remote-Email", "Remote-Groups"}
)

func (m *forwardAuthMiddleware) setup() {
	m.ForwardAuthMiddlewareOpts = ForwardAuthMiddlewareOpts{
		Route:               "tinyauth",
		AuthEndpoint:        "/api/auth/traefik",
		AuthResponseHeaders: forwardAuthDefaultIdentityHeaders,
		httpClient: &http.Client{
			Timeout: 5 * time.Second,
			// do not follow redirects, we handle them in the middleware
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// foldHeaderName compares policy keys as CGI environment keys: ASCII letters
// are case-insensitive, and every non-alphanumeric byte becomes a separator.
// Only policy comparisons use this representation; ordinary headers keep their names.
func foldHeaderName(key string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'A' && r <= 'Z':
			return r + ('a' - 'A')
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return r
		default:
			return '-'
		}
	}, key)
}

// Only the auth response can supply identity, even when authentication is bypassed.
func (m *forwardAuthMiddleware) stripClientIdentity(h http.Header) {
	for key := range h {
		name := foldHeaderName(key)
		if strings.HasPrefix(name, "remote-") {
			delete(h, key)
			continue
		}
		for _, identity := range m.AuthResponseHeaders {
			if name == foldHeaderName(identity) {
				delete(h, key)
				break
			}
		}
	}
}

// before implements RequestModifier.
func (m *forwardAuthMiddleware) before(w http.ResponseWriter, r *http.Request) (proceed bool) {
	route, ok := routing.EntrypointFromCtx(r.Context()).HTTPRoutes().Get(m.Route)
	if !ok {
		ForwardAuth.LogWarn(r).Str("route", m.Route).Msg("forwardauth route not found")
		w.WriteHeader(http.StatusInternalServerError)
		return false
	}

	forwardAuthURL := *route.TargetURL()
	forwardAuthURL.Path = m.AuthEndpoint

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, forwardAuthURL.String(), nil)
	if err != nil {
		ForwardAuth.LogError(r).Err(err).Msg("failed to create request")
		w.WriteHeader(http.StatusInternalServerError)
		return false
	}

	xff, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		xff = r.RemoteAddr
	}

	proto := "http"
	if r.TLS != nil {
		proto = "https"
	}

	m.stripClientIdentity(r.Header)
	req.Header = r.Header.Clone()
	httpheaders.RemoveHopByHopHeaders(req.Header)
	// Forward credentials, but derive proxy metadata from the request itself.
	for key := range req.Header {
		name := foldHeaderName(key)
		if name == "forwarded" || name == "x-auth-request-redirect" || name == "x-real-ip" ||
			strings.HasPrefix(name, "x-original-") || strings.HasPrefix(name, "x-forwarded-") {
			delete(req.Header, key)
		}
	}
	req.Header.Set(httpheaders.HeaderXForwardedFor, xff)
	req.Header.Set(httpheaders.HeaderXRealIP, xff)
	req.Header.Set(httpheaders.HeaderXForwardedProto, proto)
	req.Header.Set(httpheaders.HeaderXForwardedHost, r.Host)
	req.Header.Set(httpheaders.HeaderXForwardedURI, r.URL.RequestURI())
	req.Header.Set(httpheaders.HeaderXForwardedMethod, r.Method)

	resp, err := m.httpClient.Do(req)
	if err != nil {
		ForwardAuth.LogError(r).Err(err).Msg("failed to connect to forwardauth server")
		w.WriteHeader(http.StatusInternalServerError)
		return false
	}

	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		defer blocked(r, "ForwardAuth", fmt.Sprintf("HTTP %d", resp.StatusCode))

		body, release, err := httputils.ReadAllBody(resp)
		defer release(body)

		if err != nil {
			ForwardAuth.LogError(r).Err(err).Msg("failed to read response body")
			w.WriteHeader(http.StatusInternalServerError)
			return false
		}
		httpheaders.CopyHeader(w.Header(), resp.Header)
		httpheaders.RemoveHopByHopHeaders(w.Header())

		isGet := r.Method == http.MethodGet
		isWS := httpheaders.IsWebsocket(r.Header)
		if !isGet || isWS {
			reqType := r.Method
			if isWS {
				reqType = "WebSocket"
			}
			ForwardAuth.LogWarn(r).Msgf(
				"[ForwardAuth] %s request rejected by auth upstream (HTTP %d).\nConsider adding bypass rule for this path if needed",
				reqType,
				resp.StatusCode,
			)
		}

		loc, err := resp.Location()
		if err != nil {
			if !errors.Is(err, http.ErrNoLocation) {
				ForwardAuth.LogError(r).Err(err).Msg("failed to get location")
				w.WriteHeader(http.StatusInternalServerError)
				return false
			}
		} else if loc := loc.String(); loc != "" {
			r.Header.Set("Location", loc)
		}
		w.WriteHeader(resp.StatusCode)

		_, err = w.Write(body)
		if err != nil {
			ForwardAuth.LogError(r).Err(err).Msg("failed to write response body")
		}
		return false
	}

	for _, h := range m.AuthResponseHeaders {
		if v := resp.Header.Get(h); v != "" {
			r.Header.Set(h, v)
		}
	}
	return true
}
