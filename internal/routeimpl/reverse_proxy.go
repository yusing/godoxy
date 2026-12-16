package routeimpl

import (
	"errors"
	"fmt"
	"net/http"
	"sync"

	"github.com/rs/zerolog/log"
	"github.com/yusing/godoxy/agent/pkg/agent"
	"github.com/yusing/godoxy/agent/pkg/agentproxy"
	entrypoint "github.com/yusing/godoxy/internal/entrypoint"
	"github.com/yusing/godoxy/internal/health"
	"github.com/yusing/godoxy/internal/health/monitor"
	"github.com/yusing/godoxy/internal/idlewatcher"
	"github.com/yusing/godoxy/internal/logging/accesslog"
	gphttp "github.com/yusing/godoxy/internal/net/gphttp"
	"github.com/yusing/godoxy/internal/net/gphttp/loadbalancer"
	"github.com/yusing/godoxy/internal/net/gphttp/middleware"
	nettypes "github.com/yusing/godoxy/internal/net/types"
	"github.com/yusing/godoxy/internal/route"
	"github.com/yusing/godoxy/internal/routing"
	"github.com/yusing/goutils/http/reverseproxy"
	"github.com/yusing/goutils/task"
	"github.com/yusing/goutils/version"
)

type ReverseProxyRoute struct {
	*route.Route

	loadBalancer *loadbalancer.LoadBalancer
	handler      http.Handler
	rp           *reverseproxy.ReverseProxy
	middleware   *middleware.Middleware
}

var _ routing.ReverseProxyRoute = (*ReverseProxyRoute)(nil)

type closeIdleConnectionsRoundTripper interface {
	CloseIdleConnections()
}

// var globalMux    = http.NewServeMux() // TODO: support regex subdomain matching.

func NewReverseProxyRoute(base *route.Route) (*ReverseProxyRoute, error) {
	httpConfig := base.HTTPConfig
	proxyURL := base.ProxyURL

	var trans *http.Transport
	a := base.GetAgent()
	if a != nil {
		trans = a.Transport()
		proxyURL = nettypes.NewURL(agent.HTTPProxyURL)
	} else {
		tlsConfig, err := httpConfig.BuildTLSConfig(&base.ProxyURL.URL)
		if err != nil {
			return nil, err
		}

		trans = gphttp.NewTransportWithTLSConfig(tlsConfig)
		if httpConfig.ResponseHeaderTimeout > 0 {
			trans.ResponseHeaderTimeout = httpConfig.ResponseHeaderTimeout
		}
		if httpConfig.MaxConnsPerHost > 0 {
			trans.MaxConnsPerHost = httpConfig.MaxConnsPerHost
		}
		if httpConfig.DisableCompression {
			trans.DisableCompression = true
		}
	}

	service := base.Name()
	rp := reverseproxy.NewReverseProxy(service, &proxyURL.URL, trans)

	scheme := base.Scheme
	if scheme == route.SchemeHTTP || scheme == route.SchemeHTTPS {
		rp.OnSchemeMisMatch = func(currentScheme string) (string, bool) {
			switch currentScheme {
			case route.SchemeHTTP.String():
				rp.Info().Msg("scheme mismatch detected, retrying with https")
				return route.SchemeHTTPS.String(), true
			case route.SchemeHTTPS.String():
				rp.Info().Msg("scheme mismatch detected, retrying with http")
				return route.SchemeHTTP.String(), true
			default:
				return "", false
			}
		}
	}

	var routeMiddleware *middleware.Middleware
	if len(base.Middlewares) > 0 {
		var err error
		routeMiddleware, err = middleware.PatchReverseProxy(rp, base.Middlewares)
		if err != nil {
			return nil, err
		}
	}

	if a != nil {
		cfg := agentproxy.Config{
			Scheme:     base.ProxyURL.Scheme,
			Host:       base.ProxyURL.Host,
			HTTPConfig: httpConfig,
		}
		setHeaderFunc := cfg.SetAgentProxyConfigHeadersLegacy
		if !a.Version.IsOlderThan(version.New(0, 18, 6)) {
			setHeaderFunc = cfg.SetAgentProxyConfigHeaders
		}

		ori := rp.HandlerFunc
		rp.HandlerFunc = func(w http.ResponseWriter, r *http.Request) {
			setHeaderFunc(r.Header)
			ori(w, r)
		}
	}

	r := &ReverseProxyRoute{
		Route:      base,
		rp:         rp,
		middleware: routeMiddleware,
	}
	return r, nil
}

// CompiledMiddleware returns the route's compiled middleware chain, nil if it
// has none.
func (r *ReverseProxyRoute) CompiledMiddleware() *middleware.Middleware {
	return r.middleware
}

// ReverseProxy implements routes.ReverseProxyRoute.
func (r *ReverseProxyRoute) ReverseProxy() *reverseproxy.ReverseProxy {
	return r.rp
}

func (r *ReverseProxyRoute) LoadBalancer() *loadbalancer.LoadBalancer {
	return r.loadBalancer
}

func (r *ReverseProxyRoute) isSyntheticLoadBalancerRoute() bool {
	return r.loadBalancer != nil && r.rp == nil
}

func (r *ReverseProxyRoute) Key() string {
	if r.isSyntheticLoadBalancerRoute() {
		return r.Alias
	}
	return r.Route.Key()
}

func (r *ReverseProxyRoute) ShouldExclude() bool {
	if r.isSyntheticLoadBalancerRoute() {
		return false
	}
	return r.Route.ShouldExclude()
}

// Start implements task.TaskStarter.
func (r *ReverseProxyRoute) Start(parent task.Parent) error {
	r.Init(parent, "http."+r.Name(), false)
	r.Task().SetValue(health.DisplayNameKey{}, r.DisplayName())

	switch {
	case r.UseIdleWatcher():
		waker, err := idlewatcher.NewWatcher(parent, r, r.IdlewatcherConfig())
		if err != nil {
			r.Task().Finish(err)
			return err
		}
		r.handler = waker
		r.HealthMon = waker
	case r.UseHealthCheck():
		r.HealthMon = monitor.NewMonitor(r)
	}

	if r.handler == nil {
		r.handler = r.rp
	}

	if r.rp != nil {
		if transport, ok := r.rp.Transport.(closeIdleConnectionsRoundTripper); ok {
			r.Task().OnCancel("close_idle_connections", transport.CloseIdleConnections)
		}
	}

	if r.UseAccessLog() {
		var err error
		r.rp.AccessLogger, err = accesslog.NewAccessLogger(r.Task(), r.AccessLog)
		if err != nil {
			r.Task().Finish(err)
			return err
		}
	}

	if len(r.Rules) > 0 {
		r.handler = r.Rules.BuildHandler(r.handler.ServeHTTP)
	}

	if r.HealthMon != nil {
		if err := r.HealthMon.Start(r.Task()); err != nil {
			// TODO: add to event history
			log.Warn().Err(err).Msg("health monitor error")
			r.HealthMon = nil
		}
	}

	ep := entrypoint.FromCtx(parent.Context())
	if ep == nil {
		err := errors.New("entrypoint not initialized")
		r.Task().Finish(err)
		return err
	}

	if r.UseLoadBalance() {
		if err := r.addToLoadBalancer(parent, ep); err != nil {
			r.Task().Finish(err)
			return err
		}
	} else {
		if err := ep.StartAddRoute(r); err != nil {
			r.Task().Finish(err)
			return err
		}
	}
	return nil
}

func (r *ReverseProxyRoute) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	// req.Header.Set("Accept-Encoding", "identity")
	r.handler.ServeHTTP(w, req)
}

var lbLock sync.Mutex

func (r *ReverseProxyRoute) addToLoadBalancer(parent task.Parent, ep routing.Entrypoint) error {
	var lb *loadbalancer.LoadBalancer
	cfg := r.LoadBalance
	lbLock.Lock()
	defer lbLock.Unlock()

	l, ok := ep.HTTPRoutes().Get(cfg.Link)
	var linked *ReverseProxyRoute
	if ok {
		linked, ok = l.(*ReverseProxyRoute)
		if !ok || !linked.isSyntheticLoadBalancerRoute() {
			return fmt.Errorf("load balancer link %q is already used by another route", cfg.Link)
		}
		lb = linked.loadBalancer
		lb.UpdateConfigIfNeeded(cfg)
		if linked.Homepage == nil || linked.Homepage.Name == "" {
			linked.Homepage = r.Homepage
		}
	} else {
		lb = loadbalancer.New(cfg)
		_ = lb.Start(parent) // always return nil
		linked = &ReverseProxyRoute{
			Route: &route.Route{
				Alias:    cfg.Link,
				Homepage: r.Homepage,
				Bind:     r.Bind,
				LisURL:   r.ListenURL(),
			},
			loadBalancer: lb,
			handler:      lb,
		}
		linked.SetTask(lb.Task())
		linked.SetHealthMonitor(lb)
		if err := ep.StartAddRoute(linked); err != nil {
			lb.Finish(err)
			return err
		}
	}
	r.loadBalancer = lb

	var agentAddr string
	if a := r.GetAgent(); a != nil {
		agentAddr = a.Addr
	}
	server := loadbalancer.NewServer(r.Task().Name(), agentAddr, r.ProxyURL, cfg.Weight, cfg.Priority, r.handler, r.HealthMon)
	lb.AddServerWithConfig(server, cfg)
	r.Task().OnCancel("lb_remove_server", func() {
		lb.RemoveServer(server)
	})
	return nil
}
