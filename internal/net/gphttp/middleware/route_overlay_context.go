package middleware

import (
	"context"
	"net/http"

	strutils "github.com/yusing/goutils/strings"
)

type routeOverlayConsumptionContextKey struct{}

type routeOverlayConsumption struct {
	bypass      map[string]struct{}
	middlewares map[string]struct{}
}

var routeOverlayConsumptionKey routeOverlayConsumptionContextKey

func WithConsumedRouteOverlays(
	r *http.Request,
	bypass map[string]struct{},
	middlewares map[string]struct{},
) *http.Request {
	if len(bypass) == 0 && len(middlewares) == 0 {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), routeOverlayConsumptionKey, routeOverlayConsumption{
		bypass:      bypass,
		middlewares: middlewares,
	}))
}

// WithoutConsumedRouteOverlays returns a request whose route overlay consumption is
// empty, so a route that receives the request can evaluate its own middlewares again.
//
// A context key cannot be removed, so an empty consumption value is stored instead.
// It is idempotent: a request without any consumption marker (including one already
// cleared by this function) is returned unchanged.
func WithoutConsumedRouteOverlays(r *http.Request) *http.Request {
	if r == nil {
		return r
	}
	consumption, ok := r.Context().Value(routeOverlayConsumptionKey).(routeOverlayConsumption)
	if !ok || (len(consumption.bypass) == 0 && len(consumption.middlewares) == 0) {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), routeOverlayConsumptionKey, routeOverlayConsumption{}))
}

func isRouteBypassPromoted(r *http.Request, middlewareName string) bool {
	return routeOverlayConsumed(r, middlewareName, func(consumption routeOverlayConsumption) map[string]struct{} {
		return consumption.bypass
	})
}

func isRouteMiddlewareConsumed(r *http.Request, middlewareName string) bool {
	return routeOverlayConsumed(r, middlewareName, func(consumption routeOverlayConsumption) map[string]struct{} {
		return consumption.middlewares
	})
}

func routeOverlayConsumed(
	r *http.Request,
	middlewareName string,
	selectSet func(routeOverlayConsumption) map[string]struct{},
) bool {
	if r == nil {
		return false
	}
	consumption, ok := r.Context().Value(routeOverlayConsumptionKey).(routeOverlayConsumption)
	if !ok {
		return false
	}
	_, ok = selectSet(consumption)[strutils.ToLowerNoSnake(middlewareName)]
	return ok
}
