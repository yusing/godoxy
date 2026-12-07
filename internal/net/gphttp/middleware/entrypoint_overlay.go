package middleware

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/rs/zerolog/log"
	"github.com/yusing/godoxy/internal/route/rules"
	"github.com/yusing/godoxy/internal/serialization"
	strutils "github.com/yusing/goutils/strings"
)

type EntrypointRouteOverlay struct {
	// Middleware is nil when the overlay only records consumption (nothing was
	// promoted); callers must then keep serving their shared entrypoint chain.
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
// name is the logical chain name passed to [BuildMiddlewareFromChainRaw].
//
// It returns [ErrNoEntrypointRouteOverlay] when entrypointDefs or routeMiddlewares is empty, or when no
// route bypass was merged into any entrypoint definition and no bypass-only route entry was consumed
// instead. On success, ConsumedBypass lists normalized middleware names whose bypass was applied;
// ConsumedMiddlewares lists names whose route options contained only "bypass", so downstream handling can
// treat those overlay-only route entries as fully satisfied.
//
// A bypass-only route entry whose bypass needs the response phase cannot be promoted; it is consumed
// instead: the normalized name is recorded in ConsumedMiddlewares so the route-local instance is skipped
// and the entrypoint middleware keeps its original configuration (e.g. its allow list). The bypass itself
// stays unapplied. Route middleware entries with additional options still run at route scope.
//
// Middleware is nil when nothing was promoted, i.e. the overlay carries consumption metadata only. In that
// case the effective chain equals the entrypoint chain, and rebuilding it would hand stateful middlewares
// (e.g. rate_limit) fresh instances per route, splitting their shared state and quota. Callers must keep
// serving the entrypoint's shared chain for such an overlay and apply only the consumption metadata.
// Middleware is non-nil exactly when at least one route bypass was merged into the chain.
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
		promotedBypass, ok, needsResponsePhase, err := buildPromotedRouteBypass(routeName, routeMiddlewareName, routeOpts)
		if err != nil {
			return nil, err
		}
		if !ok {
			// A bypass-only entry has no route-local configuration of its own: its
			// route instance would run with defaults (e.g. an empty allow list) and
			// reject clients the entrypoint already allows. When the entrypoint
			// defines the same middleware, consume the route entry so the entrypoint
			// instance keeps serving with its original configuration. Only entries
			// whose bypass actually needs the response phase are consumed; empty
			// bypass entries stay unconsumed and do not suppress other route
			// middleware entries with the same compiled name.
			if needsResponsePhase && isBypassOnlyOptions(routeOpts) && hasEffectiveDefWithUse(effectiveDefs, routeMiddlewareName) {
				consumedMiddlewares = recordConsumedRouteMiddleware(consumedMiddlewares, routeMiddlewareName)
				log.Warn().
					Str("route", routeName).
					Str("middleware", routeMiddlewareName).
					Msg("bypass-only route entry consumed; response-phase bypass cannot be applied and is ignored")
			} else if needsResponsePhase {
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
		consumedBypass, consumedMiddlewares = recordPromotedRouteOverlayConsumption(
			consumedBypass,
			consumedMiddlewares,
			routeMiddlewareName,
			routeOpts,
		)
	}

	if !promotedAny && len(consumedMiddlewares) == 0 {
		return nil, ErrNoEntrypointRouteOverlay
	}

	if !promotedAny {
		// Consumption-only overlay: effectiveDefs is an unmodified copy of
		// entrypointDefs, so nothing must be rebuilt here. Building the chain would
		// create new middleware instances (e.g. a fresh rate limiter) per route and
		// split the stateful middlewares' shared state and quota. Carry only the
		// consumption metadata and let the caller keep serving its shared chain.
		return &EntrypointRouteOverlay{
			ConsumedBypass:      consumedBypass,
			ConsumedMiddlewares: consumedMiddlewares,
		}, nil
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

// buildPromotedRouteBypass reports whether the bypass can be promoted. A nil
// routeBypass with promoted == false and needsResponsePhase == false means the
// entry has no bypass at all. needsResponsePhase reports that promotion was
// refused because at least one rule needs the response phase; the caller decides
// whether to consume a bypass-only entry or keep the bypass at route scope.
func buildPromotedRouteBypass(routeName, routeMiddlewareName string, routeOpts OptionsRaw) (promotedBypass Bypass, promoted bool, needsResponsePhase bool, err error) {
	routeBypass, ok, parseErr := parseBypassValue(routeOpts["bypass"])
	if parseErr != nil {
		return nil, false, false, fmt.Errorf("route middleware %q bypass: %w", routeMiddlewareName, parseErr)
	}
	if !ok || len(routeBypass) == 0 {
		return nil, false, false, nil
	}

	// Response-phase matchers cannot guard an entrypoint middleware that runs
	// before the response exists: promoting such a rule would disable the
	// entrypoint's response handling and force the route-local instance to
	// run instead, silently dropping shared response work (e.g. security
	// headers). Keep the whole bypass list at route scope so the local
	// instance applies it as written.
	for _, rule := range routeBypass {
		if rule.Phase().IsPostRule() {
			return nil, false, true, nil
		}
	}

	promotedBypass, err = qualifyBypassWithRoute(routeName, routeBypass)
	if err != nil {
		return nil, false, false, fmt.Errorf("route middleware %q bypass promotion: %w", routeMiddlewareName, err)
	}
	return promotedBypass, true, false, nil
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

// hasEffectiveDefWithUse reports whether defs contains a middleware definition whose normalized "use"
// name matches the normalized useName. The comparison mirrors the one used by
// [mergePromotedBypassIntoEffectiveDefs].
func hasEffectiveDefWithUse(defs []map[string]any, useName string) bool {
	target := strutils.ToLowerNoSnake(useName)
	for _, def := range defs {
		use, _ := def["use"].(string)
		if strutils.ToLowerNoSnake(use) == target {
			return true
		}
	}
	return false
}

// recordConsumedRouteMiddleware marks the normalized route middleware name as consumed by the overlay.
func recordConsumedRouteMiddleware(consumedMiddlewares map[string]struct{}, routeMiddlewareName string) map[string]struct{} {
	if consumedMiddlewares == nil {
		consumedMiddlewares = make(map[string]struct{})
	}
	consumedMiddlewares[strutils.ToLowerNoSnake(routeMiddlewareName)] = struct{}{}
	return consumedMiddlewares
}

func recordPromotedRouteOverlayConsumption(
	consumedBypass map[string]struct{},
	consumedMiddlewares map[string]struct{},
	routeMiddlewareName string,
	routeOpts OptionsRaw,
) (map[string]struct{}, map[string]struct{}) {
	normalizedName := strutils.ToLowerNoSnake(routeMiddlewareName)
	if consumedBypass == nil {
		consumedBypass = make(map[string]struct{})
	}
	consumedBypass[normalizedName] = struct{}{}

	if !isBypassOnlyOptions(routeOpts) {
		return consumedBypass, consumedMiddlewares
	}
	return consumedBypass, recordConsumedRouteMiddleware(consumedMiddlewares, routeMiddlewareName)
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

func isBypassOnlyOptions(opts OptionsRaw) bool {
	if len(opts) == 0 {
		return false
	}
	for key := range opts {
		if strutils.ToLowerNoSnake(key) != "bypass" {
			return false
		}
	}
	return true
}
