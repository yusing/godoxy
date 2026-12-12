package loadbalancer

import (
	"net"
	"net/http"
	"slices"
	"sync"

	"github.com/bytedance/gopkg/util/xxhash3"
	"github.com/yusing/godoxy/internal/net/gphttp/middleware"
	"github.com/yusing/godoxy/internal/types"
)

type ipHash struct {
	*LoadBalancer

	realIP *middleware.Middleware
	pool   types.LoadBalancerServers
	mu     sync.RWMutex
}

var (
	_ impl            = (*ipHash)(nil)
	_ customServeHTTP = (*ipHash)(nil)
)

func (lb *LoadBalancer) newIPHash() impl {
	impl := &ipHash{LoadBalancer: lb}
	if len(lb.Options) == 0 {
		return impl
	}
	var err error
	impl.realIP, err = middleware.RealIP.New(lb.Options)
	if err != nil {
		impl.l.Err(err).Msg("invalid real_ip options, ignoring")
	}
	return impl
}

func (impl *ipHash) OnAddServer(srv types.LoadBalancerServer) {
	impl.mu.Lock()
	defer impl.mu.Unlock()

	impl.pool = append(impl.pool, srv)
}

func (impl *ipHash) OnRemoveServer(srv types.LoadBalancerServer) {
	impl.mu.Lock()
	defer impl.mu.Unlock()

	for i, s := range impl.pool {
		if s == srv {
			impl.pool = slices.Delete(impl.pool, i, i+1)
			return
		}
	}
}

func (impl *ipHash) ServeHTTP(available types.LoadBalancerServers, rw http.ResponseWriter, r *http.Request) {
	if impl.realIP != nil {
		// resolve real client IP
		if proceed := impl.realIP.TryModifyRequest(rw, r); !proceed {
			return
		}
	}

	srv := impl.ChooseServer(available, r)
	if srv == nil {
		http.Error(rw, "Service unavailable", http.StatusServiceUnavailable)
		return
	}

	srv.ServeHTTP(rw, r)
}

func (impl *ipHash) ChooseServer(available types.LoadBalancerServers, r *http.Request) types.LoadBalancerServer {
	impl.mu.RLock()
	defer impl.mu.RUnlock()

	if len(impl.pool) == 0 || len(available) == 0 {
		return nil
	}

	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}
	// The available slice comes from a map. Walk the stable registration
	// order from the client's usual slot to preserve affinity on failover.
	start := int(xxhash3.HashString(ip) % uint64(len(impl.pool)))
	if preferred := impl.pool[start]; slices.Contains(available, preferred) {
		return preferred
	}
	eligible := make(map[types.LoadBalancerServer]struct{}, len(available))
	for _, srv := range available {
		eligible[srv] = struct{}{}
	}
	for offset := 1; offset < len(impl.pool); offset++ {
		srv := impl.pool[(start+offset)%len(impl.pool)]
		if _, ok := eligible[srv]; ok {
			return srv
		}
	}
	return nil
}
