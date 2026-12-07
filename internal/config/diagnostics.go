package config

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/yusing/godoxy/internal/entrypoint"
	"github.com/yusing/godoxy/internal/proxmox"
)

func proxyProtocolDeprecationWarning(cfg entrypoint.Config) string {
	if !cfg.SupportProxyProtocol {
		return ""
	}
	if cfg.ProxyProtocol == nil {
		return "entrypoint.support_proxy_protocol is deprecated and trusts PROXY headers from any peer; configure entrypoint.proxy_protocol with mode required or mixed and at least one trusted_proxies entry"
	}
	return "entrypoint.support_proxy_protocol is deprecated and ignored because entrypoint.proxy_protocol is configured; remove the deprecated setting"
}

func (state *state) LogProxmoxDiscoveries(discoveries []proxmox.Discovery) {
	if len(discoveries) == 0 {
		return
	}
	discoveries = slices.Clone(discoveries)

	slices.SortFunc(discoveries, func(a, b proxmox.Discovery) int {
		if a.Node != b.Node {
			return strings.Compare(a.Node, b.Node)
		}
		if a.Alias != b.Alias {
			return strings.Compare(a.Alias, b.Alias)
		}
		if a.Kind != b.Kind {
			return strings.Compare(string(a.Kind), string(b.Kind))
		}
		return cmp.Compare(a.VMID, b.VMID)
	})

	longestName := 0
	for _, discovery := range discoveries {
		longestName = max(longestName, len(proxmoxDiscoveryName(discovery)))
	}

	var result strings.Builder
	result.Grow(len(discoveries) * 64)
	result.WriteString("discovered proxmox routes\n")
	for start := 0; start < len(discoveries); {
		node := discoveries[start].Node
		end := start + 1
		for end < len(discoveries) && discoveries[end].Node == node {
			end++
		}

		count := end - start
		noun := "routes"
		if count == 1 {
			noun = "route"
		}
		fmt.Fprintf(&result, "> %s %d %s:\n", diagnosticText(node, "unknown node"), count, noun)
		for _, discovery := range discoveries[start:end] {
			fmt.Fprintf(
				&result,
				"  - %-"+strconv.Itoa(longestName)+"s  %s\n",
				proxmoxDiscoveryName(discovery),
				proxmoxDiscoveryTarget(discovery),
			)
		}
		start = end
	}

	state.tmpLog.Info().Msg(result.String())
}

type proxmoxDiscoveryRoute interface {
	ProxmoxDiscovery() (proxmox.Discovery, bool)
}

func (state *state) proxmoxDiscoveries() []proxmox.Discovery {
	var discoveries []proxmox.Discovery
	for _, provider := range state.providers.Range {
		for _, rt := range provider.IterRoutes {
			source, ok := rt.(proxmoxDiscoveryRoute)
			if !ok {
				continue
			}
			if discovery, ok := source.ProxmoxDiscovery(); ok {
				discoveries = append(discoveries, discovery)
			}
		}
	}
	return discoveries
}

func proxmoxDiscoveryName(discovery proxmox.Discovery) string {
	alias := diagnosticText(discovery.Alias, "unnamed route")
	if discovery.VMName == "" || discovery.VMName == discovery.Alias {
		return alias
	}
	return fmt.Sprintf("%s (%s)", diagnosticText(discovery.VMName, "unnamed resource"), alias)
}

func proxmoxDiscoveryTarget(discovery proxmox.Discovery) string {
	kind := diagnosticText(string(discovery.Kind), "unknown")
	var target string
	if discovery.Kind == proxmox.DiscoveryNode {
		target = kind
	} else {
		target = fmt.Sprintf("%s %d", kind, discovery.VMID)
	}
	if discovery.Target != "" {
		target += " -> " + diagnosticText(discovery.Target, "unknown target")
	}
	return target
}

func diagnosticText(value, placeholder string) string {
	value = strings.Join(strings.Fields(value), " ")
	if value == "" {
		return "<" + placeholder + ">"
	}
	return value
}

func (state *state) printRoutesByProvider(lenLongestName int) {
	var routeResults strings.Builder
	routeResults.Grow(4096) // more than enough
	routeResults.WriteString("routes by provider\n")

	lenLongestName += 2 // > + space
	for _, p := range state.providers.Range {
		providerName := p.String()
		routeCount := p.NumRoutes()

		// Print provider header
		fmt.Fprintf(&routeResults, "> %-"+strconv.Itoa(lenLongestName)+"s %d routes:\n", providerName, routeCount)

		if routeCount == 0 {
			continue
		}

		// calculate longest name
		for alias, r := range p.IterRoutes {
			if r.ShouldExclude() {
				continue
			}
			displayName := r.DisplayName()
			if displayName != alias {
				displayName = fmt.Sprintf("%s (%s)", displayName, alias)
			}
			if len(displayName)+3 > lenLongestName { // 3 spaces + "-"
				lenLongestName = len(displayName) + 3
			}
		}

		for alias, r := range p.IterRoutes {
			if r.ShouldExclude() {
				continue
			}
			displayName := r.DisplayName()
			if displayName != alias {
				displayName = fmt.Sprintf("%s (%s)", displayName, alias)
			}
			fmt.Fprintf(&routeResults, "  - %-"+strconv.Itoa(lenLongestName-2)+"s -> %s\n", displayName, r.TargetURL().String())
		}
	}

	// Always print the routes since we want to show even empty providers
	routeStr := routeResults.String()
	if routeStr != "" {
		state.tmpLog.Info().Msg(routeStr)
	}
}

func (state *state) logLoadedRouteProviders(message string) {
	numRoutes := 0
	for _, p := range state.providers.Range {
		numRoutes += p.NumRoutes()
	}

	state.tmpLog.Info().
		Int("route_providers", state.providers.Size()).
		Int("routes", numRoutes).
		Msg(message)
}

func (state *state) logStartupSummary() {
	enabledSubsystems := make([]string, 0, 8)
	if state.ACL.Valid() {
		enabledSubsystems = append(enabledSubsystems, "acl")
	}
	if state.autocertProvider != nil {
		enabledSubsystems = append(enabledSubsystems, "autocert")
	}
	if len(state.Config.Entrypoint.Middlewares) > 0 {
		enabledSubsystems = append(enabledSubsystems, "entrypoint_middlewares")
	}
	if state.Config.Entrypoint.AccessLog != nil {
		enabledSubsystems = append(enabledSubsystems, "access_log")
	}
	if len(state.Config.InboundMTLSProfiles) > 0 {
		enabledSubsystems = append(enabledSubsystems, "inbound_mtls")
	}
	if len(state.Config.Providers.Notification) > 0 {
		enabledSubsystems = append(enabledSubsystems, "notifications")
	}
	if state.Config.Providers.MaxMind != nil {
		enabledSubsystems = append(enabledSubsystems, "maxmind")
	}
	if len(state.Config.Providers.Proxmox) > 0 {
		enabledSubsystems = append(enabledSubsystems, "proxmox")
	}

	state.tmpLog.Info().
		Strs("enabled_subsystems", enabledSubsystems).
		Msg("startup configuration summary")
}
