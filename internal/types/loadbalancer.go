package types

import (
	"context"
	"net/http"
	"sync/atomic"

	"github.com/yusing/godoxy/internal/health"
	nettypes "github.com/yusing/godoxy/internal/net/types"
)

type (
	LoadBalancerServer interface {
		http.Handler
		health.HealthMonitor
		Name() string
		Key() string
		URL() *nettypes.URL
		Weight() int
		SetWeight(weight int)
		Priority() int
		IsLocal() bool
		AgentAddr() string
		TryWake() error
	}
	LoadBalancerServers []LoadBalancerServer
)

type retrySuppressedKey struct{}

// WithRetrySuppressed attaches a retry-suppression flag to ctx so route
// wrappers (such as buffered rules) skip post-processing and flushing when a
// transport error is intercepted for a load-balancer retry.
func WithRetrySuppressed(ctx context.Context, flag *atomic.Bool) context.Context {
	if flag == nil {
		return ctx
	}
	return context.WithValue(ctx, retrySuppressedKey{}, flag)
}

// IsRetrySuppressed reports whether the current attempt's transport error was
// intercepted for retry by the load balancer.
func IsRetrySuppressed(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	flag, _ := ctx.Value(retrySuppressedKey{}).(*atomic.Bool)
	return flag != nil && flag.Load()
}
