package middleware

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"
	"github.com/yusing/godoxy/internal/route/rules"
	"github.com/yusing/godoxy/internal/serialization"
	strutils "github.com/yusing/goutils/strings"
)

type EntrypointRouteOverlay struct {
	// Middleware is the entrypoint chain rebuilt with the promoted route bypass
	// rules. A returned overlay always carries it: consumption only happens together
	// with promotion.
	Middleware          *Middleware
	ConsumedBypass      map[string]struct{}
	ConsumedMiddlewares map[string]struct{}
}

type bypassOnlyField struct {
	Bypass Bypass `json:"bypass"`
}

var ErrNoEntrypointRouteOverlay = errors.New("no entrypoint route overlay")

// BuildEntrypointRouteOverlay promotes route-level bypass rules into a copy of the entrypoint middleware
// chain. For each route middleware entry in routeMiddlewares that sets "bypass", it finds the entrypoint
// definition with the same "use" name (case-insensitive, snake-agnostic) and appends those rules after
// qualifying them with the route (each rule becomes "route <routeName> & <original>").
//
// A bypass-only route entry (only "bypass" and an optional "priority") is promoted as a whole, response-phase
// rules included: the entrypoint instance keeps its own configuration and evaluates the promoted rules in
// both phases, so the route entry is consumed and its local instance (which would otherwise run with
// defaults, e.g. an empty allow list) is skipped.
//
// A route entry with options of its own keeps running at route scope. Only its request-phase rules are
// promoted, since its local instance must evaluate the rest itself. When the bypass also has response-phase
// rules, no promotion marker is recorded for it at all: the marker would short-circuit the local bypass and
// silently drop those response-phase rules. The request-phase rules are then evaluated by the entrypoint and
// by the local instance, which is harmless because they are idempotent checks.
//
// name is the logical chain name passed to [BuildMiddlewareFromChainRaw].
//
// It returns [ErrNoEntrypointRouteOverlay] when entrypointDefs or routeMiddlewares is empty, or when no
// route bypass was merged into any entrypoint definition. On success, ConsumedBypass lists canonical
// middleware keys (see [canonicalMiddlewareKey]) whose bypass is applied by the entrypoint chain, and
// ConsumedMiddlewares lists keys of bypass-only entries whose route-local instance must be skipped. An empty
// bypass (no rules, or only empty rule strings) neither promotes nor consumes anything.
//
// Errors wrap parse/merge failures for bypass values or route qualification.
func BuildEntrypointRouteOverlay(
	name string,
	entrypointDefs []map[string]any,
	routeName string,
	routeMiddlewares map[string]OptionsRaw,
) (*EntrypointRouteOverlay, error) {
	if len(entrypointDefs) == 0 || len(routeMiddlewares) == 0 {
		return nil, ErrNoEntrypointRouteOverlay
	}

	effectiveDefs := cloneMiddlewareDefs(entrypointDefs)
	var consumedBypass map[string]struct{}
	var consumedMiddlewares map[string]struct{}
	promotedAny := false

	for routeMiddlewareName, routeOpts := range routeMiddlewares {
		bypassOnly := isBypassOnlyOptions(routeOpts)
		promotedBypass, needsResponsePhase, err := buildPromotedRouteBypass(routeName, routeMiddlewareName, routeOpts, bypassOnly)
		if err != nil {
			return nil, err
		}
		if len(promotedBypass) == 0 {
			// Nothing can be promoted. An entry with options of its own keeps its whole
			// bypass at route scope, which is only worth a warning when it holds
			// response-phase rules, since an empty bypass is not a routing decision.
			if needsResponsePhase {
				log.Warn().
					Str("route", routeName).
					Str("middleware", routeMiddlewareName).
					Msg("bypass rule needs the response phase; keeping the bypass at route scope")
			}
			continue
		}

		matched, err := mergePromotedBypassIntoEffectiveDefs(effectiveDefs, routeMiddlewareName, promotedBypass)
		if err != nil {
			return nil, err
		}
		if !matched {
			continue
		}

		promotedAny = true
		if bypassOnly {
			// The whole bypass now lives in the entrypoint chain, response-phase rules
			// included, and the entrypoint instance keeps its own configuration. Consume
			// the route entry: its local instance would otherwise run with defaults (e.g.
			// an empty allow list) and contradict the entrypoint.
			consumedBypass = recordConsumedRouteBypass(consumedBypass, routeMiddlewareName)
			consumedMiddlewares = recordConsumedRouteMiddleware(consumedMiddlewares, routeMiddlewareName)
			continue
		}
		if needsResponsePhase {
			// The entry keeps its route-local options and some of its rules were not
			// promoted: those rules must stay effective at route scope, so no marker is
			// recorded (a marker would short-circuit the local bypass).
			continue
		}
		consumedBypass = recordConsumedRouteBypass(consumedBypass, routeMiddlewareName)
	}

	if !promotedAny {
		return nil, ErrNoEntrypointRouteOverlay
	}

	for _, warning := range promotedClientIPOrderWarnings(name, entrypointDefs, effectiveDefs) {
		log.Warn().Str("route", routeName).Msg(warning)
	}

	mid, err := BuildMiddlewareFromChainRaw(name, effectiveDefs)
	if err != nil {
		return nil, err
	}
	return &EntrypointRouteOverlay{
		Middleware:          mid,
		ConsumedBypass:      consumedBypass,
		ConsumedMiddlewares: consumedMiddlewares,
	}, nil
}

// buildPromotedRouteBypass returns the route bypass rules that can be promoted into
// the entrypoint chain, qualified with the route. A bypass-only entry is promoted as
// a whole, response-phase rules included: the entrypoint instance evaluates them in
// its own response phase, and the route-local instance is consumed. An entry with
// route-local options promotes its request-phase subset only, because its local
// instance has to keep running; needsResponsePhase then reports that response-phase
// rules were left behind. An absent, empty, or all-empty bypass promotes nothing and
// reports needsResponsePhase == false, so the entry is neither promoted nor consumed.
func buildPromotedRouteBypass(routeName, routeMiddlewareName string, routeOpts OptionsRaw, bypassOnly bool) (promotedBypass Bypass, needsResponsePhase bool, err error) {
	routeBypass, ok, parseErr := parseBypassValue(routeOpts["bypass"])
	if parseErr != nil {
		return nil, false, fmt.Errorf("route middleware %q bypass: %w", routeMiddlewareName, parseErr)
	}
	if !ok || len(routeBypass) == 0 {
		return nil, false, nil
	}

	promotable := make(Bypass, 0, len(routeBypass))
	for _, rule := range routeBypass {
		if strings.TrimSpace(rule.String()) == "" {
			// An empty rule is a no-op placeholder (an empty string parses to a zero
			// rule). Treat it as an absent bypass instead of promoting a meaningless
			// route-qualified guard.
			continue
		}
		if rule.Phase().IsPostRule() && !bypassOnly {
			needsResponsePhase = true
			continue
		}
		promotable = append(promotable, rule)
	}
	if len(promotable) == 0 {
		return nil, needsResponsePhase, nil
	}

	promotedBypass, err = qualifyBypassWithRoute(routeName, promotable)
	if err != nil {
		return nil, needsResponsePhase, fmt.Errorf("route middleware %q bypass promotion: %w", routeMiddlewareName, err)
	}
	return promotedBypass, needsResponsePhase, nil
}

func mergePromotedBypassIntoEffectiveDefs(effectiveDefs []map[string]any, routeMiddlewareName string, promotedBypass Bypass) (bool, error) {
	normalizedRouteMiddlewareName := strutils.ToLowerNoSnake(routeMiddlewareName)
	matched := false
	for i, def := range effectiveDefs {
		use, _ := def["use"].(string)
		if strutils.ToLowerNoSnake(use) != normalizedRouteMiddlewareName {
			continue
		}

		mergedBypass, err := appendBypassValue(def["bypass"], promotedBypass)
		if err != nil {
			return false, fmt.Errorf("entrypoint middleware %q bypass merge: %w", use, err)
		}

		clonedDef := maps.Clone(def)
		clonedDef["bypass"] = mergedBypass
		effectiveDefs[i] = clonedDef
		matched = true
	}
	return matched, nil
}

// canonicalMiddlewareKey normalizes a route middleware key to the name its compiled
// instance reports through [Middleware.Name]. Configuration keys and registry aliases
// (e.g. "error_page", "response") and the registration names they resolve to
// ("customErrorPage", "modifyResponse") differ, so a consumption key written from the
// configuration key would never match the guard lookup, which uses the instance name
// captured by checkBypass at construction time. Unknown names (compose middlewares)
// fall back to the plain normalization.
func canonicalMiddlewareKey(name string) string {
	if mid, err := Get(name); err == nil {
		return strutils.ToLowerNoSnake(mid.Name())
	}
	return strutils.ToLowerNoSnake(name)
}

// CanonicalMiddlewareKey exposes [canonicalMiddlewareKey] to callers that look up
// route overlay consumption by configuration key, e.g. the entrypoint explain path.
func CanonicalMiddlewareKey(name string) string {
	return canonicalMiddlewareKey(name)
}

// recordConsumedRouteMiddleware marks the canonical route middleware key as consumed by the overlay.
func recordConsumedRouteMiddleware(consumedMiddlewares map[string]struct{}, routeMiddlewareName string) map[string]struct{} {
	if consumedMiddlewares == nil {
		consumedMiddlewares = make(map[string]struct{})
	}
	consumedMiddlewares[canonicalMiddlewareKey(routeMiddlewareName)] = struct{}{}
	return consumedMiddlewares
}

// recordConsumedRouteBypass marks the canonical route middleware key whose promoted
// bypass the entrypoint chain now applies.
func recordConsumedRouteBypass(consumedBypass map[string]struct{}, routeMiddlewareName string) map[string]struct{} {
	if consumedBypass == nil {
		consumedBypass = make(map[string]struct{})
	}
	consumedBypass[canonicalMiddlewareKey(routeMiddlewareName)] = struct{}{}
	return consumedBypass
}

// promotedClientIPOrderWarnings returns client IP order warnings that only the
// effective chain has, i.e. caused by route bypass rules promoted into an
// entrypoint middleware that runs before real IP resolution. Warnings of the
// base chain are logged once by the entrypoint already.
func promotedClientIPOrderWarnings(name string, base, effective []map[string]any) []string {
	baseWarnings := ClientIPOrderWarnings(name, base)
	var out []string
	for _, w := range ClientIPOrderWarnings(name, effective) {
		if !slices.Contains(baseWarnings, w) {
			out = append(out, w)
		}
	}
	return out
}

func cloneMiddlewareDefs(defs []map[string]any) []map[string]any {
	cloned := make([]map[string]any, len(defs))
	for i, def := range defs {
		// Shallow clone is intentional: overlay promotion only replaces the top-level
		// bypass field and leaves nested option values untouched.
		cloned[i] = maps.Clone(def)
	}
	return cloned
}

func appendBypassValue(existing any, promoted Bypass) (Bypass, error) {
	current, ok, err := parseBypassValue(existing)
	if err != nil {
		return nil, err
	}
	if !ok {
		return slices.Clone(promoted), nil
	}
	return append(slices.Clone(current), promoted...), nil
}

func parseBypassValue(raw any) (Bypass, bool, error) {
	if raw == nil {
		return nil, false, nil
	}
	var dst bypassOnlyField
	if err := serialization.MapUnmarshalValidate(map[string]any{"bypass": raw}, &dst); err != nil {
		return nil, true, err
	}
	return dst.Bypass, true, nil
}

func qualifyBypassWithRoute(routeName string, bypass Bypass) (Bypass, error) {
	qualified := make(Bypass, len(bypass))
	for i, rule := range bypass {
		var routeQualified rules.RuleOn
		if err := routeQualified.Parse(fmt.Sprintf("route %s & %s", routeName, rule.String())); err != nil {
			return nil, err
		}
		qualified[i] = routeQualified
	}
	return qualified, nil
}

// isBypassOnlyOptions reports whether opts carries no route-local configuration of
// its own. "priority" only orders the route chain and does not change what the
// middleware does, so a bypass plus a priority is still bypass-only.
func isBypassOnlyOptions(opts OptionsRaw) bool {
	if len(opts) == 0 {
		return false
	}
	for key := range opts {
		switch strutils.ToLowerNoSnake(key) {
		case "bypass", "priority":
		default:
			return false
		}
	}
	return true
}
