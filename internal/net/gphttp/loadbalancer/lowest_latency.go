package loadbalancer

import (
	"cmp"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yusing/godoxy/internal/types"
)

const (
	latencyEWMAAlpha        = 0.3
	latencyDeadbandAbs      = float64(10 * time.Millisecond)
	latencyDeadbandFraction = 0.20
)

type lowestLatency struct {
	*LoadBalancer

	mu         sync.Mutex
	ewma       map[string]float64
	lastSeq    map[string]uint64
	currentKey string
	rrIndex    atomic.Uint64
}

var _ impl = (*lowestLatency)(nil)

func (lb *LoadBalancer) newLowestLatency() impl {
	return &lowestLatency{
		LoadBalancer: lb,
		ewma:         make(map[string]float64),
		lastSeq:      make(map[string]uint64),
	}
}

func (ll *lowestLatency) OnAddServer(types.LoadBalancerServer) {}

func (ll *lowestLatency) OnRemoveServer(srv types.LoadBalancerServer) {
	key := srv.Key()
	ll.mu.Lock()
	delete(ll.ewma, key)
	delete(ll.lastSeq, key)
	if ll.currentKey == key {
		ll.currentKey = ""
	}
	ll.mu.Unlock()
}

func (ll *lowestLatency) ChooseServer(srvs types.LoadBalancerServers, _ *http.Request) types.LoadBalancerServer {
	if len(srvs) == 0 {
		return nil
	}

	candidates := srvs
	if ll.PreferLocal {
		if local := filterLocalServers(srvs); len(local) > 0 {
			candidates = local
		}
	}

	measured := make(types.LoadBalancerServers, 0, len(candidates))
	unmeasured := make(types.LoadBalancerServers, 0, len(candidates))
	for _, srv := range candidates {
		if !srv.Status().Idling() && srv.Latency() > 0 {
			measured = append(measured, srv)
		} else {
			unmeasured = append(unmeasured, srv)
		}
	}

	if len(measured) > 0 {
		slices.SortFunc(measured, func(a, b types.LoadBalancerServer) int {
			return cmp.Compare(a.Key(), b.Key())
		})

		ll.mu.Lock()
		defer ll.mu.Unlock()

		var (
			best    types.LoadBalancerServer
			bestLat float64
			current types.LoadBalancerServer
			curLat  float64
		)
		for _, srv := range measured {
			key := srv.Key()
			sample := float64(srv.Latency())
			var seq uint64
			if ls, ok := srv.(latencySampler); ok {
				lat, s := ls.LatencySample()
				if lat > 0 {
					sample = float64(lat)
				}
				seq = s
			}
			prev, ok := ll.ewma[key]
			val := prev
			if !ok {
				val = sample
				ll.ewma[key] = val
				if seq > 0 {
					ll.lastSeq[key] = seq
				}
			} else if seq == 0 || ll.lastSeq[key] != seq {
				val = latencyEWMAAlpha*sample + (1-latencyEWMAAlpha)*prev
				ll.ewma[key] = val
				if seq > 0 {
					ll.lastSeq[key] = seq
				}
			}

			if best == nil || val < bestLat {
				best = srv
				bestLat = val
			}
			if ll.currentKey != "" && key == ll.currentKey {
				current = srv
				curLat = val
			}
		}

		if current != nil && current.Key() != best.Key() {
			threshold := max(latencyDeadbandAbs, curLat*latencyDeadbandFraction)
			if curLat-bestLat < threshold {
				return current
			}
		}

		ll.currentKey = best.Key()
		return best
	}

	// Fallback when no servers have a measured latency (e.g., all idling or 0ms).
	fallback := unmeasured
	if local := filterLocalServers(unmeasured); len(local) > 0 {
		fallback = local
	}
	slices.SortFunc(fallback, func(a, b types.LoadBalancerServer) int {
		return cmp.Compare(a.Key(), b.Key())
	})
	idx := (ll.rrIndex.Add(1) - 1) % uint64(len(fallback))
	return fallback[idx]
}
