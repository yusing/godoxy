package loadbalancer

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"github.com/yusing/godoxy/internal/notif"
	"github.com/yusing/godoxy/internal/types"
	"github.com/yusing/goutils/events"
	strutils "github.com/yusing/goutils/strings"
)

type tierFilter interface {
	EligibleServers(srvs types.LoadBalancerServers) types.LoadBalancerServers
}

type failover struct {
	*LoadBalancer

	mu             sync.Mutex
	activePriority int
	hasActive      bool
	healthySince   map[int]time.Time
	rrIndex        atomic.Uint64
	now            func() time.Time
}

var (
	_ impl       = (*failover)(nil)
	_ tierFilter = (*failover)(nil)
)

func (lb *LoadBalancer) newFailover() impl {
	return &failover{
		LoadBalancer: lb,
		healthySince: make(map[int]time.Time),
		now:          time.Now,
	}
}

func (f *failover) OnAddServer(types.LoadBalancerServer)    {}
func (f *failover) OnRemoveServer(types.LoadBalancerServer) {}

func (f *failover) EligibleServers(srvs types.LoadBalancerServers) types.LoadBalancerServers {
	if len(srvs) == 0 {
		f.mu.Lock()
		clear(f.healthySince)
		f.mu.Unlock()
		return nil
	}

	tierSet := make(map[int]struct{}, len(srvs))
	tierHealthySince := make(map[int]time.Time, len(srvs))
	for _, srv := range srvs {
		p := srv.Priority()
		tierSet[p] = struct{}{}
		if hsp, ok := srv.(healthySinceProvider); ok {
			if hs := hsp.HealthySince(); !hs.IsZero() {
				if prev, exists := tierHealthySince[p]; !exists || hs.Before(prev) {
					tierHealthySince[p] = hs
				}
			}
		}
	}
	presentTiers := make([]int, 0, len(tierSet))
	for p := range tierSet {
		presentTiers = append(presentTiers, p)
	}
	slices.Sort(presentTiers)

	now := f.now()
	var (
		transitioned bool
		fromPriority int
		toPriority   int
		targetTier   int
	)

	f.mu.Lock()
	for p := range f.healthySince {
		if _, ok := tierSet[p]; !ok {
			delete(f.healthySince, p)
		}
	}
	for _, p := range presentTiers {
		if hs, ok := tierHealthySince[p]; ok {
			f.healthySince[p] = hs
		} else if _, ok := f.healthySince[p]; !ok {
			f.healthySince[p] = now
		}
	}

	bestPriority := presentTiers[0]
	switch {
	case !f.hasActive:
		f.activePriority = bestPriority
		f.hasActive = true
	case bestPriority == f.activePriority:
		// Stay on the current active tier.
	case bestPriority > f.activePriority:
		// Current active tier has no healthy servers; fail over immediately.
		fromPriority = f.activePriority
		f.activePriority = bestPriority
		toPriority = bestPriority
		transitioned = true
	default:
		// A higher-priority tier (lower number) is healthy.
		_, activeStillHealthy := tierSet[f.activePriority]
		if !activeStillHealthy || f.FailbackDelay <= 0 {
			fromPriority = f.activePriority
			f.activePriority = bestPriority
			toPriority = bestPriority
			transitioned = true
		} else {
			for _, p := range presentTiers {
				if p >= f.activePriority {
					break
				}
				if since, ok := f.healthySince[p]; ok && now.Sub(since) >= f.FailbackDelay {
					fromPriority = f.activePriority
					f.activePriority = p
					toPriority = p
					transitioned = true
					break
				}
			}
		}
	}
	targetTier = f.activePriority
	f.mu.Unlock()

	if transitioned {
		f.emitTransition(fromPriority, toPriority, now)
	}

	eligible := make(types.LoadBalancerServers, 0, len(srvs))
	for _, srv := range srvs {
		if srv.Priority() == targetTier {
			eligible = append(eligible, srv)
		}
	}
	return f.filterAndSortTier(eligible)
}

func (f *failover) ChooseServer(srvs types.LoadBalancerServers, _ *http.Request) types.LoadBalancerServer {
	if len(srvs) == 0 {
		return nil
	}

	f.mu.Lock()
	hasActive := f.hasActive
	activePriority := f.activePriority
	f.mu.Unlock()

	needsTierSelection := !hasActive
	if !needsTierSelection {
		for _, srv := range srvs {
			if srv.Priority() != activePriority {
				needsTierSelection = true
				break
			}
		}
	}

	var eligible types.LoadBalancerServers
	if needsTierSelection {
		eligible = f.EligibleServers(srvs)
	} else {
		eligible = f.filterAndSortTier(srvs)
	}
	if len(eligible) == 0 {
		return nil
	}

	idx := (f.rrIndex.Add(1) - 1) % uint64(len(eligible))
	return eligible[idx]
}

func (f *failover) activeTierServers(srvs types.LoadBalancerServers) types.LoadBalancerServers {
	if len(srvs) == 0 {
		return nil
	}
	f.mu.Lock()
	hasActive := f.hasActive
	activePriority := f.activePriority
	f.mu.Unlock()

	if !hasActive {
		minP := srvs[0].Priority()
		for _, srv := range srvs[1:] {
			if srv.Priority() < minP {
				minP = srv.Priority()
			}
		}
		activePriority = minP
	}

	out := make(types.LoadBalancerServers, 0, len(srvs))
	for _, srv := range srvs {
		if srv.Priority() == activePriority {
			out = append(out, srv)
		}
	}
	if len(out) == 0 {
		return srvs
	}
	return out
}

func (f *failover) filterAndSortTier(srvs types.LoadBalancerServers) types.LoadBalancerServers {
	if len(srvs) == 0 {
		return nil
	}
	result := srvs
	if f.PreferLocal {
		if local := filterLocalServers(srvs); len(local) > 0 {
			result = local
		}
	}
	sorted := make(types.LoadBalancerServers, len(result))
	copy(sorted, result)
	slices.SortFunc(sorted, func(a, b types.LoadBalancerServer) int {
		return cmp.Compare(a.Key(), b.Key())
	})
	return sorted
}

func (f *failover) emitTransition(fromPriority, toPriority int, now time.Time) {
	action := "failover"
	eventLevel := events.LevelWarn
	logLevel := zerolog.WarnLevel
	color := notif.ColorError
	title := fmt.Sprintf("Load balancer %s failed over", f.Link)

	if toPriority < fromPriority {
		action = "failback"
		eventLevel = events.LevelInfo
		logLevel = zerolog.InfoLevel
		color = notif.ColorSuccess
		title = fmt.Sprintf("Load balancer %s failed back", f.Link)
		f.l.Info().
			Int("from_priority", fromPriority).
			Int("to_priority", toPriority).
			Msg("load balancer failed back to higher priority tier")
	} else {
		f.l.Warn().
			Int("from_priority", fromPriority).
			Int("to_priority", toPriority).
			Msg("load balancer failed over to lower priority tier")
	}

	if f.task == nil {
		return
	}
	ctx := f.task.Context()
	if history := events.FromCtx(ctx); history != nil {
		history.Add(events.NewEvent(eventLevel, "loadbalancer", action, map[string]any{
			"link":          f.Link,
			"from_priority": fromPriority,
			"to_priority":   toPriority,
		}))
	}

	fields := notif.FieldsBody{
		{Name: "Link", Value: f.Link},
		{Name: "From Priority", Value: strconv.Itoa(fromPriority)},
		{Name: "To Priority", Value: strconv.Itoa(toPriority)},
		{Name: "Time", Value: strutils.FormatTime(now)},
	}
	notif.FromCtx(ctx).Notify(&notif.LogMessage{
		Level: logLevel,
		Title: title,
		Body:  fields,
		Color: color,
	})
}

func filterLocalServers(srvs types.LoadBalancerServers) types.LoadBalancerServers {
	var local types.LoadBalancerServers
	for _, srv := range srvs {
		if srv.IsLocal() {
			local = append(local, srv)
		}
	}
	return local
}
