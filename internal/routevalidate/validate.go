package routevalidate

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/yusing/godoxy/internal/agentpool"
	"github.com/yusing/godoxy/internal/common"
	config "github.com/yusing/godoxy/internal/config/types"
	"github.com/yusing/godoxy/internal/entrypoint"
	netutils "github.com/yusing/godoxy/internal/net"
	nettypes "github.com/yusing/godoxy/internal/net/types"
	"github.com/yusing/godoxy/internal/route"
	"github.com/yusing/godoxy/internal/routeimpl"
	"github.com/yusing/godoxy/internal/routing"
	gperr "github.com/yusing/goutils/errs"
)

func Validate(ctx context.Context, r *route.Route) (impl routing.Route, agent *agentpool.Agent, err error) {
	if strings.TrimSpace(r.Alias) == "" {
		return nil, nil, errors.New("empty alias")
	}
	if err := ValidateAddressSources(ctx, r); err != nil {
		return nil, nil, err
	}
	if r.Agent != "" {
		if r.Container != nil {
			return nil, nil, errors.New("specifying agent is not allowed for docker container routes")
		}
		pool := agentpool.FromCtx(ctx)
		if pool == nil {
			return nil, nil, errors.New("agent pool not initialized")
		}
		var ok bool
		// by agent address
		agent, ok = pool.Get(r.Agent)
		if !ok {
			// fallback to get agent by name
			agent, ok = pool.GetAgent(r.Agent)
			if !ok {
				return nil, nil, fmt.Errorf("agent %s not found", r.Agent)
			}
		}
		r.SetResolvedAgent(agent)
	}

	if state := config.FromCtx(ctx); state != nil {
		cfg := state.Value()
		if err := entrypoint.ValidateInboundMTLSProfileRef(r.InboundMTLSProfile, cfg.Entrypoint.InboundMTLSProfile, cfg.InboundMTLSProfiles); err != nil {
			return nil, nil, err
		}
	}

	if r.Container != nil && r.Container.IdlewatcherConfig != nil {
		r.Idlewatcher = r.Container.IdlewatcherConfig
	}

	finalize(ctx, r)

	if r.InboundMTLSProfile != "" {
		switch r.Scheme {
		case route.SchemeHTTP, route.SchemeHTTPS, route.SchemeH2C, route.SchemeFileServer:
		default:
			return nil, nil, errors.New("inbound_mtls_profile is only supported for HTTP-based routes")
		}
	}

	discovery := ResolveProxmox(ctx, r)

	if r.Proxmox != nil && !validateProxmox(ctx, r) {
		discovery = ""
	}

	var errs gperr.Builder
	if r.Idlewatcher != nil {
		errs.AddSubject(r.Idlewatcher.ValidateResolved(), "idlewatcher")
	}

	// return error if route is localhost:<godoxy_port> but route is not agent
	if !r.IsAgent() && !r.ShouldExclude() {
		switch r.Host {
		case "localhost", "127.0.0.1":
			switch r.Port.Proxy {
			case common.ProxyHTTPPort, common.ProxyHTTPSPort, common.APIHTTPPort:
				if r.Scheme.IsReverseProxy() || r.Scheme == route.SchemeTCP {
					return nil, nil, fmt.Errorf("localhost:%d is reserved for godoxy", r.Port.Proxy)
				}
			}
		}
	}

	if r.ShouldExclude() {
		r.ProxyURL = gperr.Collect(&errs, nettypes.ParseURL, fmt.Sprintf("%s://%s", r.Scheme, net.JoinHostPort(r.Host, strconv.Itoa(r.Port.Proxy))))
	} else {
		switch r.Scheme {
		case route.SchemeFileServer:
			r.Host = ""
			r.Port.Proxy = 0
			r.LisURL = gperr.Collect(&errs, nettypes.ParseURL, "https://"+net.JoinHostPort(r.Bind, strconv.Itoa(r.Port.Listening)))
			r.ProxyURL = gperr.Collect(&errs, nettypes.ParseURL, "file://"+r.Root)
		case route.SchemeHTTP, route.SchemeHTTPS, route.SchemeH2C:
			r.LisURL = gperr.Collect(&errs, nettypes.ParseURL, "https://"+net.JoinHostPort(r.Bind, strconv.Itoa(r.Port.Listening)))
			r.ProxyURL = gperr.Collect(&errs, nettypes.ParseURL, fmt.Sprintf("%s://%s", r.Scheme, net.JoinHostPort(r.Host, strconv.Itoa(r.Port.Proxy))))
		case route.SchemeTCP, route.SchemeUDP:
			bindIP := net.ParseIP(r.Bind)
			remoteIP := net.ParseIP(r.Host)
			toNetwork := func(ip net.IP, scheme route.Scheme) string {
				if ip == nil { // hostname, indeterminate
					return scheme.String()
				}
				if ip.To4() == nil {
					if scheme == route.SchemeTCP {
						return "tcp6"
					}
					return "udp6"
				}
				if scheme == route.SchemeTCP {
					return "tcp4"
				}
				return "udp4"
			}
			lScheme := toNetwork(bindIP, r.Scheme)
			rScheme := toNetwork(remoteIP, r.Scheme)

			r.LisURL = gperr.Collect(&errs, nettypes.ParseURL, fmt.Sprintf("%s://%s", lScheme, net.JoinHostPort(r.Bind, strconv.Itoa(r.Port.Listening))))
			r.ProxyURL = gperr.Collect(&errs, nettypes.ParseURL, fmt.Sprintf("%s://%s", rScheme, net.JoinHostPort(r.Host, strconv.Itoa(r.Port.Proxy))))
		}
	}

	if !r.UseHealthCheck() && (r.UseLoadBalance() || r.UseIdleWatcher()) {
		errs.Adds("cannot disable healthcheck when loadbalancer or idle watcher is enabled")
	}
	if r.RelayProxyProtocolHeader && r.Scheme != route.SchemeTCP {
		errs.Adds("relay_proxy_protocol_header is only supported for tcp routes")
	}
	if r.TLSTermination && r.Scheme != route.SchemeTCP {
		errs.Adds("tls_termination is only supported for tcp routes")
	}
	if r.TLSTermination && r.Scheme == route.SchemeTCP && r.LisURL != nil && !netutils.IsSharedHTTPSListenAddr(r.LisURL.Host) {
		errs.Adds("tls_termination is only supported on the shared HTTPS listener")
	}

	if errs.HasError() {
		return nil, nil, errs.Error()
	}

	switch r.Scheme {
	case route.SchemeFileServer:
		impl, err = routeimpl.NewFileServer(r)
	case route.SchemeHTTP, route.SchemeHTTPS, route.SchemeH2C:
		impl, err = routeimpl.NewReverseProxyRoute(r)
	case route.SchemeTCP, route.SchemeUDP:
		impl, err = routeimpl.NewStreamRoute(r)
	default:
		panic(fmt.Errorf("unexpected scheme %s for alias %s", r.Scheme, r.Alias))
	}

	if err != nil {
		return nil, nil, err
	}

	r.Excluded = r.ShouldExclude()
	if r.Excluded {
		r.ExcludedReason = r.FindExcludedReason()
	}
	if discovery != "" {
		r.MarkProxmoxDiscovered(discovery)
	}
	return
}
