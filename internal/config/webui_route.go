package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/yusing/godoxy/internal/common"
	"github.com/yusing/godoxy/internal/health"
	"github.com/yusing/godoxy/internal/homepage"
	"github.com/yusing/godoxy/internal/route"
	provider "github.com/yusing/godoxy/internal/route/provider"
	"github.com/yusing/godoxy/internal/route/rules"
	rulepresets "github.com/yusing/godoxy/internal/route/rules/presets"
	"github.com/yusing/godoxy/webui"
)

func (state *state) initWebUIRoute() error {
	aliases := state.WebUI.Aliases
	if len(aliases) == 0 {
		aliases = common.FrontendAliasesLegacy
	}
	if len(aliases) == 0 {
		return nil
	}

	normalizedAliases := make([]string, 0, len(aliases))
	seenAliases := make(map[string]struct{}, len(aliases))
	for _, alias := range aliases {
		alias = strings.ToLower(strings.TrimSpace(alias))
		if alias == "" {
			continue
		}
		if _, exists := seenAliases[alias]; exists {
			continue
		}
		seenAliases[alias] = struct{}{}
		normalizedAliases = append(normalizedAliases, alias)
	}
	if len(normalizedAliases) == 0 {
		return nil
	}

	devHost, devPort, useDevServer, err := webUIDevServerURL()
	if err != nil {
		return err
	}
	if useDevServer {
		state.tmpLog.Info().Msg("using WebUI Vite dev server")
	}

	routes := make(route.Routes, len(normalizedAliases))
	for _, alias := range normalizedAliases {
		for providerName, p := range state.providers.Range {
			if providerName == "webui" {
				continue
			}
			if existing, ok := p.GetRoute(alias); ok {
				state.tmpLog.Warn().
					Str("alias", alias).
					Str("existing_provider", existing.ProviderName()).
					Msg("webui route conflicts with existing route; built-in webui route will be used")
			}
		}
		r, err := state.newWebUIRoute(devHost, devPort, useDevServer)
		if err != nil {
			return err
		}
		routes[alias] = r
	}

	webuiProvider := provider.NewStaticProvider("webui", routes)
	if err := webuiProvider.LoadRoutes(state.Context()); err != nil {
		return err
	}
	if actual, loaded := state.providers.LoadAndStore(webuiProvider.String(), webuiProvider); loaded {
		state.tmpLog.Warn().
			Str("provider", webuiProvider.String()).
			Str("existing_type", string(actual.GetType())).
			Msg("webui provider key already exists; replacing it with built-in webui route")
	}
	return nil
}

var errWebUINotBuilt = errors.New("embedded WebUI assets not found; build the WebUI first (`shadowtree build-webui`)")

func (state *state) newWebUIRoute(devHost string, devPort int, useDevServer bool) (*route.Route, error) {
	if useDevServer {
		webuiRules, err := loadWebUIRules("webui_dev.yml", state.WebUI.Rules)
		if err != nil {
			return nil, err
		}
		return &route.Route{
			Scheme:      route.SchemeHTTP,
			Host:        devHost,
			Port:        route.Port{Proxy: devPort},
			Rules:       webuiRules,
			HealthCheck: health.HealthCheckConfig{Disable: true},
			Homepage: &homepage.ItemConfig{
				Show: false,
			},
			Provider:           "webui",
			ForceConflictWin:   true,
			InboundMTLSProfile: state.WebUI.InboundMTLSProfile,
			Middlewares:        state.WebUI.Middlewares,
			AccessLog:          state.WebUI.AccessLog,
		}, nil
	}

	rootFS := webui.Dist()
	if rootFS == nil {
		// Without the dev server the route serves the embedded build, so the
		// assets have to be there. Report that directly: Root is the
		// "embed://webui" sentinel, which the file server would otherwise
		// reject as a non-absolute path.
		return nil, errWebUINotBuilt
	}

	webuiRules, err := loadWebUIRules("webui.yml", state.WebUI.Rules)
	if err != nil {
		return nil, err
	}

	return &route.Route{
		Scheme:      route.SchemeFileServer,
		Root:        "embed://webui",
		SPA:         true,
		Index:       "index.html",
		Rules:       webuiRules,
		HealthCheck: health.HealthCheckConfig{Disable: true},
		Homepage: &homepage.ItemConfig{
			Show: false,
		},
		Provider:           "webui",
		RootFS:             rootFS,
		ForceConflictWin:   true,
		InboundMTLSProfile: state.WebUI.InboundMTLSProfile,
		Middlewares:        state.WebUI.Middlewares,
		AccessLog:          state.WebUI.AccessLog,
	}, nil
}

func loadWebUIRules(presetName string, extra rules.Rules) (rules.Rules, error) {
	webuiRules, ok := rulepresets.GetRulePreset(presetName)
	if !ok {
		return nil, fmt.Errorf("rule preset %q not found", presetName)
	}
	webuiRules = slices.Clone(webuiRules)
	return append(webuiRules, extra...), nil
}
