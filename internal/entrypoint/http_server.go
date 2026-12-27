package entrypoint

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/puzpuzpuz/xsync/v4"
	"github.com/rs/zerolog/log"
	acl "github.com/yusing/godoxy/internal/acl/types"
	autocert "github.com/yusing/godoxy/internal/autocert/types"
	"github.com/yusing/godoxy/internal/common"
	"github.com/yusing/godoxy/internal/logging/accesslog"
	netutils "github.com/yusing/godoxy/internal/net"
	"github.com/yusing/godoxy/internal/net/gphttp/middleware"
	"github.com/yusing/godoxy/internal/net/gphttp/middleware/errorpage"
	"github.com/yusing/godoxy/internal/route/routes"
	"github.com/yusing/godoxy/internal/routing"
	"github.com/yusing/goutils/events"
	"github.com/yusing/goutils/pool"
	"github.com/yusing/goutils/server"
)

// HTTPServer is a server that listens on a given address and serves HTTP routes.
type HTTPServer interface {
	Listen(addr string, proto HTTPProto) error
	AddRoute(route routing.HTTPRoute)
	DelRoute(route routing.HTTPRoute)
	FindRoute(s string) routing.HTTPRoute
	ServeHTTP(w http.ResponseWriter, r *http.Request)
}

type httpServer struct {
	ep *Entrypoint

	stopFunc func(reason any)

	addr   string
	proto  HTTPProto
	routes *pool.Pool[routing.HTTPRoute]

	routeEntrypointOverlays atomic.Pointer[xsync.Map[string, *routeEntrypointOverlay]]
	wildcardRoutes          atomic.Pointer[wildcardRouteIndex]
	routesMu                sync.Mutex
}

type routeEntrypointOverlay struct {
	// middleware is the entrypoint chain rebuilt with the promoted route bypass
	// rules. A returned overlay always carries it, so the route runs its own
	// middleware instances; a route without an overlay keeps the shared chain.
	middleware          *middleware.Middleware
	consumedBypass      map[string]struct{}
	consumedMiddlewares map[string]struct{}
}

var errNoRouteEntrypointOverlay = errors.New("no route entrypoint overlay")

func newRouteEntrypointOverlayMap() *xsync.Map[string, *routeEntrypointOverlay] {
	return xsync.NewMap[string, *routeEntrypointOverlay]()
}

type HTTPProto string

const (
	HTTPProtoHTTP  HTTPProto = "http"
	HTTPProtoHTTPS HTTPProto = "https"
)

func newHTTPServer(ep *Entrypoint) *httpServer {
	srv := &httpServer{ep: ep}
	srv.resetRouteEntrypointOverlays()
	srv.wildcardRoutes.Store(newWildcardRouteIndex())
	return srv
}

// Listen starts the server and stop when entrypoint is stopped.
func (srv *httpServer) Listen(addr string, proto HTTPProto) error {
	return srv.listen(addr, proto, nil)
}

func (srv *httpServer) listen(addr string, proto HTTPProto, listener net.Listener) error {
	if srv.addr != "" {
		return errors.New("server already started")
	}

	aclCfg := acl.FromCtx(srv.ep.task.Context())
	proxyProtocolPolicy, err := srv.ep.ProxyProtocolPolicy()
	if err != nil {
		return err
	}
	certProvider := autocert.FromCtx(srv.ep.task.Context())
	if proto == HTTPProtoHTTPS {
		if certProvider == nil {
			return errors.New("HTTPS requested without a certificate provider")
		}
		cert, err := certProvider.GetCert(nil)
		if err != nil {
			if netutils.IsSharedHTTPSListenAddr(addr) {
				return fmt.Errorf("failed to load HTTPS certificate: %w; configure a certificate, or set GODOXY_HTTPS_ADDR= (empty) to run HTTP-only", err)
			}
			return fmt.Errorf("failed to load HTTPS certificate: %w", err)
		}
		if cert == nil {
			return errors.New("HTTPS certificate provider returned no certificate")
		}
	}
	var sniListener net.Listener
	var createdSNIListener bool
	if proto == HTTPProtoHTTPS && listener == nil && common.SNIRoutingForTCPRoutes {
		// Keep registration serialized until startup commits or releases a new
		// listener. A failed HTTP server never owns a pre-existing SNI listener.
		srv.ep.sni.listenMu.Lock()
		defer srv.ep.sni.listenMu.Unlock()
		sniListener, createdSNIListener, err = srv.ep.sni.listen(srv.ep.task.Context(), addr)
		if err != nil {
			return err
		}
		listener = sniListener
		// sniRouter.Listen owns the raw TCP listener for shared-HTTPS SNI routing
		// and applies ACL / PROXY protocol wrappers before ClientHello sniffing.
		// Do not apply them again around the forwarded HTTPS listener.
		aclCfg = nil
		proxyProtocolPolicy = server.ProxyProtocolPolicy{}
	}

	opts := server.Options{
		Name:                addr,
		Handler:             srv,
		ACL:                 aclCfg,
		ProxyProtocolPolicy: proxyProtocolPolicy,
	}

	switch proto {
	case HTTPProtoHTTP:
		opts.HTTPAddr = addr
		opts.HTTPListener = listener
	case HTTPProtoHTTPS:
		opts.HTTPSAddr = addr
		opts.HTTPSListener = listener
		opts.CertProvider = certProvider
		opts.TLSConfigMutator = srv.mutateServerTLSConfig
	}

	// StartServer can serve requests before returning. Publish all handler state
	// before it launches the serving goroutine.
	srv.routes = pool.New[routing.HTTPRoute](fmt.Sprintf("[%s] %s", proto, addr), "http_routes")
	srv.routes.SetEventHistory(events.FromCtx(srv.ep.task.Context()))
	srv.routes.DisableLog(srv.ep.httpPoolDisableLog.Load())
	srv.proto = proto
	task := srv.ep.task.Subtask("http_server", false)
	_, err = server.StartServer(task, opts)
	if err != nil {
		task.Finish(err)
		if createdSNIListener {
			err = errors.Join(err, sniListener.Close())
		}
		return err
	}
	srv.stopFunc = task.FinishAndWait
	srv.addr = addr
	return nil
}

func (srv *httpServer) Close() {
	if srv.stopFunc == nil {
		return
	}
	srv.stopFunc(nil)
}

func (srv *httpServer) AddRoute(route routing.HTTPRoute) {
	srv.routesMu.Lock()
	defer srv.routesMu.Unlock()
	srv.routes.Add(route)
	srv.rebuildWildcardRoutes()
	srv.routeEntrypointOverlayMap().Delete(route.Key())
}

func (srv *httpServer) DelRoute(route routing.HTTPRoute) {
	srv.routesMu.Lock()
	defer srv.routesMu.Unlock()
	if current, ok := srv.routes.Get(route.Key()); !ok || current != route {
		return
	}
	srv.routes.Del(route)
	srv.rebuildWildcardRoutes()
	srv.routeEntrypointOverlayMap().Delete(route.Key())
}

func (srv *httpServer) FindRoute(s string) routing.HTTPRoute {
	if route := srv.ep.findRouteFunc(srv.routes, s); route != nil {
		return route
	}
	return srv.wildcardRouteIndex().Find(s)
}

func (srv *httpServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if srv.ep.accessLogger != nil {
		rec := accesslog.GetResponseRecorder(w)
		w = rec
		defer func() {
			// there is no body to close
			//nolint:bodyclose
			srv.ep.accessLogger.LogRequest(r, rec.Response())
			accesslog.PutResponseRecorder(rec)
		}()
	}

	// An opaque target takes precedence over the path checked by rules.
	if r.URL.Opaque != "" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	route, err := srv.resolveRequestRoute(r)
	if srv.ep.accessLogger != nil || (route != nil && route.UseAccessLog()) {
		// Before entrypoint middlewares, so the peer IP is recorded before
		// real IP middlewares rewrite RemoteAddr.
		r = accesslog.WithRequestInfo(r)
	}
	switch {
	case errors.Is(err, errSecureRouteRequiresTLS), errors.Is(err, errSecureRouteRequiresSNI), errors.Is(err, errSecureRouteMisdirected),
		errors.Is(err, errStrictSNIRequired), errors.Is(err, errStrictSNIMisdirected):
		http.Error(w, err.Error(), http.StatusMisdirectedRequest)
		return
	case err != nil:
		log.Err(err).Msg("failed to resolve HTTP route")
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	case route != nil:
		r = routes.WithRouteContext(r, route)
		entrypointMiddleware := srv.ep.middleware
		next := route.ServeHTTP
		if entrypointMiddleware != nil {
			overlay, err := srv.getRouteEntrypointOverlay(route)
			if err != nil && !errors.Is(err, errNoRouteEntrypointOverlay) {
				log.Err(err).Str("route", route.Name()).Msg("failed to compile route-specific entrypoint middleware")
				http.Error(w, "internal server error", http.StatusInternalServerError)
				return
			}
			if overlay != nil {
				// A returned overlay always carries the chain rebuilt for this route, so
				// its stateful middlewares (e.g. rate_limit) get instances of their own
				// instead of the entrypoint's shared ones. Routes without an overlay keep
				// serving the shared chain and its state.
				if overlay.middleware != nil {
					entrypointMiddleware = overlay.middleware
				}
				if len(overlay.consumedBypass) > 0 || len(overlay.consumedMiddlewares) > 0 {
					next = func(w http.ResponseWriter, req *http.Request) {
						route.ServeHTTP(w, middleware.WithConsumedRouteOverlays(
							req,
							overlay.consumedBypass,
							overlay.consumedMiddlewares,
						))
					}
				}
			}
		}
		if entrypointMiddleware != nil {
			entrypointMiddleware.ServeHTTP(next, w, r)
		} else {
			next(w, r)
		}
	case srv.tryHandleShortLink(w, r):
		return
	case srv.ep.notFoundHandler != nil:
		srv.ep.notFoundHandler.ServeHTTP(w, r)
	default:
		serveNotFound(w, r)
	}
}

func (srv *httpServer) getRouteEntrypointOverlay(route routing.HTTPRoute) (*routeEntrypointOverlay, error) {
	if srv.ep.middleware == nil || len(srv.ep.cfg.Middlewares) == 0 {
		return nil, errNoRouteEntrypointOverlay
	}
	overlays := srv.routeEntrypointOverlayMap()
	var buildErr error
	overlay, _ := overlays.LoadOrCompute(route.Key(), func() (*routeEntrypointOverlay, bool) {
		computed, err := srv.compileRouteEntrypointOverlay(route)
		if err != nil {
			buildErr = err
			return nil, true
		}
		return computed, false
	})
	if buildErr != nil {
		return nil, buildErr
	}
	// Without promotion there is nothing route-specific to apply: returning nil keeps
	// the caller on the entrypoint's shared chain. Any returned overlay carries the
	// rebuilt chain plus the consumed-route-entry markers.
	if overlay.middleware == nil && len(overlay.consumedBypass) == 0 && len(overlay.consumedMiddlewares) == 0 {
		return nil, errNoRouteEntrypointOverlay
	}
	return overlay, nil
}

func (srv *httpServer) routeEntrypointOverlayMap() *xsync.Map[string, *routeEntrypointOverlay] {
	overlays := srv.routeEntrypointOverlays.Load()
	if overlays != nil {
		return overlays
	}
	overlays = newRouteEntrypointOverlayMap()
	if srv.routeEntrypointOverlays.CompareAndSwap(nil, overlays) {
		return overlays
	}
	return srv.routeEntrypointOverlays.Load()
}

func (srv *httpServer) resetRouteEntrypointOverlays() {
	srv.routeEntrypointOverlays.Store(newRouteEntrypointOverlayMap())
}

func (srv *httpServer) wildcardRouteIndex() *wildcardRouteIndex {
	idx := srv.wildcardRoutes.Load()
	if idx != nil {
		return idx
	}
	idx = newWildcardRouteIndex()
	if srv.wildcardRoutes.CompareAndSwap(nil, idx) {
		return idx
	}
	return srv.wildcardRoutes.Load()
}

// Caller holds routesMu across the pool change and index rebuild.
func (srv *httpServer) rebuildWildcardRoutes() {
	idx := newWildcardRouteIndex()
	for _, route := range srv.routes.Iter {
		idx.Add(route)
	}
	srv.wildcardRoutes.Store(idx)
}

func (srv *httpServer) compileRouteEntrypointOverlay(route routing.HTTPRoute) (*routeEntrypointOverlay, error) {
	routeMiddlewareMap := route.RouteMiddlewares()
	if len(routeMiddlewareMap) == 0 {
		return &routeEntrypointOverlay{}, nil
	}

	compiled, err := middleware.BuildEntrypointRouteOverlay(
		"entrypoint",
		srv.ep.cfg.Middlewares,
		route.Name(),
		routeMiddlewareMap,
	)
	if err != nil {
		if errors.Is(err, middleware.ErrNoEntrypointRouteOverlay) {
			return &routeEntrypointOverlay{}, nil
		}
		return nil, err
	}

	return &routeEntrypointOverlay{
		middleware:          compiled.Middleware,
		consumedBypass:      compiled.ConsumedBypass,
		consumedMiddlewares: compiled.ConsumedMiddlewares,
	}, nil
}

func (srv *httpServer) resolveRequestRoute(req *http.Request) (routing.HTTPRoute, error) {
	if req.TLS != nil && srv.ep.cfg.StrictSNI && req.TLS.ServerName == "" {
		return nil, errStrictSNIRequired
	}
	hostRoute := srv.FindRoute(req.Host)
	// Validate and serve the same route selected by normal Host routing.
	// Both unmatched names pass so unknown hosts keep the not-found handling.
	if req.TLS != nil && srv.ep.cfg.StrictSNI && !sameHTTPRoute(hostRoute, srv.FindRoute(req.TLS.ServerName)) {
		return nil, errStrictSNIMisdirected
	}
	if req.TLS == nil {
		_, globalSecure, err := srv.resolveInboundMTLSProfileForGlobal()
		if err != nil {
			return nil, err
		}
		if globalSecure {
			return nil, errSecureRouteRequiresTLS
		}
		_, hostSecure, err := srv.resolveInboundMTLSProfileForRoute(hostRoute)
		if err != nil {
			return nil, err
		}
		if hostSecure {
			return nil, errSecureRouteRequiresTLS
		}
		return hostRoute, nil
	}
	// Skip per-route mTLS resolution if a global mTLS profile is configured
	if srv.ep.cfg.InboundMTLSProfile != "" {
		return hostRoute, nil
	}

	_, hostSecure, err := srv.resolveInboundMTLSProfileForRoute(hostRoute)
	if err != nil {
		return nil, err
	}

	serverName := req.TLS.ServerName
	if serverName == "" {
		if hostSecure {
			return nil, errSecureRouteRequiresSNI
		}
		return hostRoute, nil
	}

	sniRoute := srv.FindRoute(serverName)
	_, sniSecure, err := srv.resolveInboundMTLSProfileForRoute(sniRoute)
	if err != nil {
		return nil, err
	}
	if sniSecure {
		if !sameHTTPRoute(hostRoute, sniRoute) {
			return nil, errSecureRouteMisdirected
		}
		return sniRoute, nil
	}

	if hostSecure {
		return nil, errSecureRouteMisdirected
	}
	return hostRoute, nil
}

func sameHTTPRoute(left, right routing.HTTPRoute) bool {
	switch {
	case left == nil || right == nil:
		return left == right
	case left == right:
		return true
	default:
		return left.Key() == right.Key()
	}
}

func (srv *httpServer) tryHandleShortLink(w http.ResponseWriter, r *http.Request) (handled bool) {
	if strings.EqualFold(hostWithoutPort(r.Host), common.ShortLinkPrefix) {
		if srv.ep.middleware != nil {
			srv.ep.middleware.ServeHTTP(srv.ep.shortLinkMatcher.ServeHTTP, w, r)
		} else {
			srv.ep.shortLinkMatcher.ServeHTTP(w, r)
		}
		return true
	}
	return false
}

func serveNotFound(w http.ResponseWriter, r *http.Request) {
	// Why use StatusNotFound instead of StatusBadRequest or StatusBadGateway?
	// On nginx, when route for domain does not exist, it returns StatusBadGateway.
	// Then scraper / scanners will know the subdomain is invalid.
	// With StatusNotFound, they won't know whether it's the path, or the subdomain that is invalid.
	if served := middleware.ServeStaticErrorPageFile(w, r); !served {
		log.Warn().
			Str("method", r.Method).
			Str("url", r.URL.String()).
			Str("remote", r.RemoteAddr).
			Msgf("not found: %s", r.Host)
		errorPage, ok := errorpage.GetErrorPageByStatus(http.StatusNotFound)
		if ok {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			if _, err := w.Write(errorPage); err != nil {
				log.Err(err).Msg("failed to write error page")
			}
		} else {
			http.NotFound(w, r)
		}
	}
}
