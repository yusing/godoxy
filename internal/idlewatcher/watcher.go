package idlewatcher

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/yusing/ds/ordered"
	config "github.com/yusing/godoxy/internal/config/types"
	"github.com/yusing/godoxy/internal/docker"
	entrypoint "github.com/yusing/godoxy/internal/entrypoint"
	"github.com/yusing/godoxy/internal/health"
	"github.com/yusing/godoxy/internal/health/monitor"
	"github.com/yusing/godoxy/internal/idlewatcher/provider"
	idlewatcher "github.com/yusing/godoxy/internal/idlewatcher/runtime"
	nettypes "github.com/yusing/godoxy/internal/net/types"
	"github.com/yusing/godoxy/internal/routing"
	watcherEvents "github.com/yusing/godoxy/internal/watcher/events"
	gperr "github.com/yusing/goutils/errs"
	gevents "github.com/yusing/goutils/events"
	"github.com/yusing/goutils/http/reverseproxy"
	strutils "github.com/yusing/goutils/strings"
	"github.com/yusing/goutils/synk"
	"github.com/yusing/goutils/task"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
)

type (
	Config = idlewatcher.Config

	routeHelper struct {
		route  routing.Route
		rp     *reverseproxy.ReverseProxy
		stream nettypes.Stream
		hc     health.HealthChecker
	}

	containerState struct {
		status      idlewatcher.ContainerStatus
		ready       bool
		err         error
		startedAt   time.Time // when container started (for timeout detection)
		healthTries int       // number of failed health check attempts
	}

	Watcher struct {
		routeHelper

		l zerolog.Logger

		cfg *Config

		provider synk.Value[idlewatcher.Provider]

		state         synk.Value[*containerState]
		lastReset     synk.Value[time.Time]
		lifecycleOnce sync.Once
		lifecycleGate chan struct{}
		waking        atomic.Bool

		idleTicker     *time.Ticker
		healthTicker   *time.Ticker
		stateChangedMu sync.Mutex
		stateChangedCh chan struct{}
		task           *task.Task
		refs           int // guarded by watcherMapMu

		// Per-watcher event history (for SSE and debug)
		events         *gevents.History
		eventsMu       sync.Mutex
		lastIdleAction synk.Value[string]

		dependenciesMu    sync.RWMutex
		dependsOn         []*dependency
		dependenciesCache synk.Value[*dependencyCache]
	}

	dependency struct {
		*Watcher

		waitHealthy bool
	}

	dependencyCache struct {
		version      uint64
		dependencies []*dependency
	}

	StopCallback func() error
)

const ContextKey = "idlewatcher.watcher"

var _ idlewatcher.Waker = (*Watcher)(nil)

var (
	watcherMap             = make(map[string]*Watcher)
	watcherMapMu           sync.RWMutex
	singleFlight           singleflight.Group
	dependencyGraphVersion atomic.Uint64

	newDockerProvider  = provider.NewDockerProvider
	newProxmoxProvider = provider.NewProxmoxProvider
)

const (
	idleWakerCheckInterval = 200 * time.Millisecond
	idleWakerCheckTimeout  = time.Second
)

var (
	errCauseReload           = errors.New("reloaded")
	errCauseContainerDestroy = errors.New("container destroyed")
	errWatcherStreamsClosed  = errors.New("watcher streams closed")
)

const reqTimeout = 3 * time.Second

// prevents dependencies from being stopped automatically.
const neverTick = time.Duration(1<<63 - 1)

// findDependencyRoute resolves a dependency entry to its route the way
// NewWatcher resolves it: by compose service inside the same compose project
// first, then by route alias. A ":service_started" or ":service_healthy"
// condition suffix is ignored.
func findDependencyRoute(ep routing.Entrypoint, r routing.Route, entry string) (routing.Route, bool) {
	name, _, _ := strings.Cut(entry, ":")
	if name == "" {
		return nil, false
	}
	if cont := r.ContainerInfo(); cont != nil {
		if depRoute, ok := r.GetProvider().FindService(docker.DockerComposeProject(cont), name); ok {
			return depRoute, true
		}
	}
	if ep == nil {
		return nil, false
	}
	return ep.GetRoute(name)
}

func NewWatcher(parent task.Parent, r routing.Route, cfg *Config) (*Watcher, error) {
	w, err := acquireWatcher(parent, r, cfg)
	if err != nil {
		return nil, err
	}
	r.Task().OnCancel("release_idlewatcher", w.release)
	return w, nil
}

// acquireWatcher returns one reference. Only the route implementations install
// a health monitor: a dependency must not replace its own route's monitor.
func acquireWatcher(parent task.Parent, r routing.Route, cfg *Config) (result *Watcher, err error) {
	key := cfg.Key()
	cfgDependsOn := slices.Clone(cfg.DependsOn)

	// Pin the entry at lookup, before a concurrent removal can retire it.
	watcherMapMu.Lock()
	w, exists := watcherMap[key]
	if exists {
		w.refs++
	}
	watcherMapMu.Unlock()

	if exists {
		defer func() {
			if result == nil {
				w.release()
			}
		}()

		// Dependency configs must not overwrite a route's own base config, but
		// dependency-only watchers still need updated wake and stop settings.
		if cfg.IdleTimeout > 0 && (cfg.IdleTimeout != neverTick || w.cfg.IdleTimeout == neverTick) {
			w.cfg.IdlewatcherConfigBase = cfg.IdlewatcherConfigBase
		}
		cfg = w.cfg
		w.resetIdleTimer()
		// Update health monitor URL with current route info on reload
		if targetURL := r.TargetURL(); targetURL != nil {
			w.hc.UpdateURL(&targetURL.URL)
		}
	} else {
		w = &Watcher{
			refs:           1,
			idleTicker:     time.NewTicker(cfg.IdleTimeout),
			healthTicker:   time.NewTicker(idleWakerCheckInterval),
			stateChangedCh: make(chan struct{}),
			events:         gevents.NewHistory(),
			cfg:            cfg,
			hc:             monitor.NewMonitor(r),
			dependsOn:      make([]*dependency, 0, len(cfg.DependsOn)),
		}
	}

	resolvedDepNames := slices.Clone(cfgDependsOn)
	resolvedDeps := make([]*dependency, 0, len(resolvedDepNames))
	type dependencySpec struct {
		route       routing.Route
		cfg         *Config
		waitHealthy bool
	}
	depSpecs := make([]dependencySpec, 0, len(resolvedDepNames))
	var depErrors gperr.Builder
	ep := entrypoint.FromCtx(parent.Context())
	for i, dep := range resolvedDepNames {
		depSegments := strings.Split(dep, ":")
		dep = depSegments[0]
		if dep == "" { // empty dependency (likely stopped container), skip; it will be removed by dedupDependencies()
			continue
		}
		resolvedDepNames[i] = dep
		waitHealthy := false
		if len(depSegments) > 1 { // likely from `com.docker.compose.depends_on` label
			switch depSegments[1] {
			case "service_started":
			case "service_healthy":
				waitHealthy = true
			// case "service_completed_successfully":
			default:
				depErrors.Addf("dependency %q has unsupported condition %q", dep, depSegments[1])
				continue
			}
		}

		depRoute, ok := findDependencyRoute(ep, r, dep)
		if !ok {
			depErrors.Addf("dependency %q not found", dep)
			continue
		}

		if depRoute == r {
			depErrors.Addf("dependency %q cannot have itself as a dependency (same route)", dep)
			continue
		}

		// wait for the dependency to be started
		<-depRoute.Started()

		if waitHealthy && !depRoute.UseHealthCheck() {
			depErrors.Addf("dependency %q has service_healthy condition but has healthcheck disabled", dep)
			continue
		}

		depCfg := depRoute.IdlewatcherConfig()
		if depCfg != nil {
			depCfgCopy := *depCfg
			depCfgCopy.DependsOn = slices.Clone(depCfg.DependsOn)
			depCfg = &depCfgCopy
		} else {
			depCfg = new(Config)
			depCfg.IdlewatcherConfigBase = cfg.IdlewatcherConfigBase
			depCfg.IdleTimeout = neverTick // disable auto sleep for dependencies
		}
		if depCfg.IdleTimeout > 0 && depCfg.IdleTimeout != neverTick {
			depErrors.Addf("dependency %q has positive idle timeout %s", dep, depCfg.IdleTimeout)
			continue
		}

		if depCfg.Docker == nil && depCfg.Proxmox == nil {
			depCont := depRoute.ContainerInfo()
			if depCont != nil {
				depCfg.Docker = &idlewatcher.DockerConfig{
					DockerCfg:     depCont.DockerCfg,
					ContainerID:   depCont.ContainerID,
					ContainerName: depCont.ContainerName,
				}
				depCfg.DependsOn = docker.Dependencies(depCont)
			} else {
				depErrors.Addf("dependency %q has no idlewatcher config but is not a docker container", dep)
				continue
			}
		}

		if depCfg.Key() == cfg.Key() {
			depErrors.Addf("dependency %q cannot have itself as a dependency (same container)", dep)
			continue
		}

		depCfg.IdleTimeout = neverTick // disable auto sleep for dependencies

		depSpecs = append(depSpecs, dependencySpec{
			route:       depRoute,
			cfg:         depCfg,
			waitHealthy: waitHealthy,
		})
	}

	if depErrors.HasError() {
		return nil, depErrors.Error()
	}

	var p idlewatcher.Provider
	var kind string
	switch {
	case cfg.Docker != nil:
		p, err = newDockerProvider(parent.Context(), cfg.Docker.DockerCfg, cfg.Docker.ContainerID)
		kind = "docker"
	default:
		p, err = newProxmoxProvider(parent.Context(), cfg.Proxmox.Node, cfg.Proxmox.VMID)
		kind = "proxmox"
	}
	targetURL := r.TargetURL()
	if targetURL == nil {
		return nil, errors.New("target URL is not set")
	}
	w.l = log.With().
		Str("kind", kind).
		Str("container", cfg.ContainerName()).
		Str("url", targetURL.String()).
		Logger()

	if cfg.IdleTimeout != neverTick {
		w.l = w.l.With().Str("idle_timeout", strutils.FormatDuration(cfg.IdleTimeout)).Logger()
	}

	if err != nil {
		return nil, err
	}

	switch r := r.(type) {
	case routing.ReverseProxyRoute:
		w.rp = r.ReverseProxy()
	case routing.StreamRoute:
		w.stream = r.Stream()
	default:
		p.Close()
		return nil, w.newWatcherError(fmt.Errorf("unexpected route type: %T", r))
	}
	w.route = r

	ctx, cancel := context.WithTimeout(parent.Context(), reqTimeout)
	defer cancel()
	status, err := p.ContainerStatus(ctx)
	if err != nil {
		p.Close()
		return nil, w.newWatcherError(err)
	}
	for _, dep := range depSpecs {
		depWatcher, err := acquireWatcher(parent, dep.route, dep.cfg)
		if err != nil {
			depErrors.Add(err)
			continue
		}
		defer depWatcher.release() // setDependencies takes ownership on success
		resolvedDeps = append(resolvedDeps, &dependency{
			Watcher:     depWatcher,
			waitHealthy: dep.waitHealthy,
		})
	}
	if depErrors.HasError() {
		p.Close()
		return nil, depErrors.Error()
	}
	pOld := w.provider.Load()
	w.provider.Store(p)
	if pOld != nil { // it's a reload, close the old provider after the new provider is ready.
		pOld.Close()
	}
	w.storeState(&containerState{status: status})
	w.cfg.DependsOn = resolvedDepNames
	w.setDependencies(resolvedDeps)

	// when more providers are added, we need to add a new case here.
	switch p := p.(type) { //nolint:gocritic
	case *provider.ProxmoxProvider:
		shutdownTimeout := max(time.Second, cfg.StopTimeout-idleWakerCheckTimeout)
		err = p.LXCSetShutdownTimeout(ctx, cfg.Proxmox.VMID, shutdownTimeout)
		if err != nil {
			w.l.Warn().Err(err).Msg("failed to set shutdown timeout")
		}
	}

	if !exists {
		watcherMapMu.Lock()
		w.task = parent.Subtask("idlewatcher."+r.Name(), true)
		watcherMap[key] = w
		watcherMapMu.Unlock()

		go func() {
			cause := w.watchUntilDestroy()

			watcherMapMu.Lock()
			if watcherMap[key] == w {
				delete(watcherMap, key)
			}
			watcherMapMu.Unlock()

			switch {
			case errors.Is(cause, errCauseReload):
				// no log
			case errors.Is(cause, errCauseContainerDestroy), errors.Is(cause, task.ErrProgramExiting), errors.Is(cause, config.ErrConfigChanged):
				w.l.Info().Msg("idlewatcher stopped")
			default:
				w.l.Err(cause).Msg("idlewatcher stopped unexpectedly")
			}

			w.idleTicker.Stop()
			w.healthTicker.Stop()
			// Unblock waiters without publishing a ready Live Activity event.
			w.storeState(&containerState{
				status: idlewatcher.ContainerStatusRunning,
				ready:  true,
			})
			w.task.Finish(cause)
		}()
	}

	hcCfg := w.hc.Config()
	hcCfg.BaseContext = func() context.Context {
		return w.task.Context()
	}
	hcCfg.Timeout = cfg.WakeTimeout

	w.dedupDependencies()
	if exists {
		w.clearEventHistory()
	}

	w.l = w.l.With().Strs("deps", cfg.DependsOn).Logger()
	if exists {
		w.l.Debug().Msg("idlewatcher reloaded")
	} else {
		w.l.Info().Msg("idlewatcher started")
	}
	return w, nil
}

func (w *Watcher) Key() string {
	return w.cfg.Key()
}

// Wake wakes the container.
//
// It returns when the caller's context is done or the shared wake completes.
// Caller cancellation does not cancel the shared operation; watcher cancellation does.
// The wake operation is limited to the sum of this watcher's WakeTimeout and
// the WakeTimeout of every recursive dependency. Each individual target is
// still limited to its own WakeTimeout.
//
// It uses singleflight to prevent multiple wake calls at the same time.
//
// It will wake the dependencies first, and then wake itself.
// If the container is already running, it will do nothing.
// If the container is not running, it will start it.
// If the container is paused, it will unpause it.
// If the container is stopped, it will start it.
func (w *Watcher) Wake(ctx context.Context) error {
	return w.waitWake(ctx, w.startWake())
}

func (w *Watcher) startWake() <-chan singleflight.Result {
	return singleFlight.DoChan(w.Key(), func() (any, error) {
		wakeCtx, cancel := context.WithTimeout(w.task.Context(), w.totalWakeTimeout())
		defer cancel()
		return nil, w.wake(wakeCtx)
	})
}

func (w *Watcher) totalWakeTimeout() time.Duration {
	total := w.cfg.WakeTimeout
	for _, dep := range w.dependencies() {
		total += dep.cfg.WakeTimeout
	}
	return total
}

func (w *Watcher) acquireLifecycle(ctx context.Context) (func(), error) {
	w.lifecycleOnce.Do(func() { w.lifecycleGate = make(chan struct{}, 1) })
	select {
	case w.lifecycleGate <- struct{}{}:
		if err := context.Cause(ctx); err != nil {
			<-w.lifecycleGate
			return nil, err
		}
		return func() { <-w.lifecycleGate }, nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

func (w *Watcher) wake(ctx context.Context) error {
	// Hold the lifecycle lock through dependencies so a wake cannot overtake
	// an unfinished stop cascade. Both operations acquire locks parent first.
	release, err := w.acquireLifecycle(ctx)
	if err != nil {
		w.sendEvent(WakeEventError, "Failed to wake "+w.cfg.ContainerName(), err)
		return err
	}
	defer release()

	if w.ready() {
		return nil
	}

	if w.wakeInProgress() {
		w.l.Debug().Msg("already starting, ignoring duplicate start event")
		return nil
	}

	w.waking.Store(true)
	defer w.waking.Store(false)

	// A completed attempt's events, including terminal errors, must not be
	// replayed as the status of this new attempt.
	w.clearEventHistory()

	// Wake dependencies inside the shared operation so their ordering, timeout,
	// and cancellation ownership match the container start itself.
	if err := w.wakeDependencies(ctx); err != nil {
		w.sendEvent(WakeEventError, "Failed to wake dependencies", err)
		return err
	}

	containerName := w.cfg.ContainerName()
	err = w.wakeIfStopped(ctx)
	if err != nil {
		w.sendEvent(WakeEventError, "Failed to start "+containerName, err)
	} else {
		w.sendEvent(WakeEventContainerWoke, containerName+" started successfully", nil)
		w.sendEvent(WakeEventWaitingReady, "Waiting for "+containerName+" to be ready...", nil)
	}
	return err
}

func (w *Watcher) waitWake(ctx context.Context, resultCh <-chan singleflight.Result) error {
	select {
	case <-ctx.Done():
		return w.newWatcherError(context.Cause(ctx))
	case result := <-resultCh:
		if result.Err != nil {
			return w.newWatcherError(result.Err)
		}
	}
	return nil
}

func (w *Watcher) wakeInProgress() bool {
	state := w.state.Load()
	if state == nil {
		return false
	}
	return !state.startedAt.IsZero()
}

func (w *Watcher) wakeDependencies(ctx context.Context) error {
	dependencies := w.directDependencies()
	if len(dependencies) == 0 {
		return nil
	}

	errs := errgroup.Group{}
	for _, dep := range dependencies {
		errs.Go(func() error {
			w.sendEvent(WakeEventWakingDep, "Waking dependency: "+dep.cfg.ContainerName(), nil)
			if err := dep.Wake(ctx); err != nil {
				return err
			}
			w.sendEvent(WakeEventDepReady, "Dependency woke: "+dep.cfg.ContainerName(), nil)
			if dep.waitHealthy {
				// initial health check before starting the ticker
				if h, err := dep.hc.CheckHealth(); err != nil {
					return err
				} else if h.Healthy {
					return nil
				}

				tick := time.NewTicker(idleWakerCheckInterval)
				defer tick.Stop()
				for {
					select {
					case <-ctx.Done():
						return w.newDepError("wait_healthy", dep, context.Cause(ctx))
					case <-tick.C:
						if h, err := dep.hc.CheckHealth(); err != nil {
							return err
						} else if h.Healthy {
							return nil
						}
					}
				}
			}
			return nil
		})
	}
	return errs.Wait()
}

func (w *Watcher) wakeIfStopped(ctx context.Context) error {
	state := w.state.Load()
	ctx, cancel := context.WithTimeout(ctx, w.cfg.WakeTimeout)
	defer cancel()
	p := w.provider.Load()
	if p == nil {
		return errors.New("provider not set")
	}

	status := state.status
	if state.err != nil || status == idlewatcher.ContainerStatusError {
		var err error
		status, err = p.ContainerStatus(ctx)
		if err != nil {
			return err
		}
	}

	switch status {
	case idlewatcher.ContainerStatusRunning:
		w.setStarting()
		return nil
	case idlewatcher.ContainerStatusStopped:
		w.sendEvent(WakeEventStarting, w.cfg.ContainerName()+" is starting...", nil)
		if err := p.ContainerStart(ctx); err != nil {
			return err
		}
	case idlewatcher.ContainerStatusPaused:
		w.sendEvent(WakeEventStarting, w.cfg.ContainerName()+" is unpausing...", nil)
		if err := p.ContainerUnpause(ctx); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unexpected container status: %s", status)
	}

	if !w.ready() && !w.wakeInProgress() {
		w.setStarting()
	}
	return nil
}

func (w *Watcher) stopDependencies() error {
	dependencies := w.directDependencies()
	if len(dependencies) == 0 {
		return nil
	}

	errs := errgroup.Group{}
	for _, dep := range dependencies {
		errs.Go(dep.stopByMethod)
	}
	return errs.Wait()
}

func (w *Watcher) hasRunningDependent() bool {
	return w.hasRunningWatcherDependent() || w.hasRunningRouteDependent()
}

func (w *Watcher) hasRunningWatcherDependent() bool {
	watcherMapMu.RLock()
	defer watcherMapMu.RUnlock()
	for _, other := range watcherMap {
		if !other.waking.Load() && !other.running() {
			continue
		}
		// Sleeping dependents do not retain dependencies: wake is transitive.
		for _, dep := range other.directDependencies() {
			if dep.Watcher == w {
				return true
			}
		}
	}
	return false
}

// hasRunningRouteDependent reports whether an up route still needs w.
//
// Always-on routes have no watcher in watcherMap, so their container
// dependency labels are the only record of the edge.
func (w *Watcher) hasRunningRouteDependent() bool {
	ep := entrypoint.FromCtx(w.task.Context())
	if ep == nil {
		return false
	}
	for r := range ep.IterRoutes {
		if w.isNeededBy(ep, r) {
			return true
		}
	}
	return false
}

// isNeededBy reports whether r's container declares w as a dependency and r is
// not down. Edges are resolved like NewWatcher resolves them, so compose
// service names and container names both match.
func (w *Watcher) isNeededBy(ep routing.Entrypoint, r routing.Route) bool {
	cont := r.ContainerInfo()
	if cont == nil || cont.ContainerID == w.cfg.Key() {
		return false // r has no container, or is w's own route
	}
	if mon := r.HealthMonitor(); mon != nil && mon.Status() == health.StatusNapping {
		// A sleeping route does not retain its dependencies: its next wake
		// rebuilds the dependency chain. An unhealthy route still does, since
		// the dependency may be what brings it back in the first place.
		return false
	}
	for _, entry := range docker.Dependencies(cont) {
		depRoute, ok := findDependencyRoute(ep, r, entry)
		if !ok {
			continue
		}
		if depCont := depRoute.ContainerInfo(); depCont != nil && depCont.ContainerID == w.cfg.Key() {
			return true
		}
	}
	return false
}

func (w *Watcher) stopByMethod() error {
	cfg := w.cfg
	ctx, cancel := context.WithTimeout(w.task.Context(), cfg.StopTimeout)
	defer cancel()
	release, err := w.acquireLifecycle(ctx)
	if err != nil {
		return w.newWatcherError(err)
	}
	defer release()
	if w.hasRunningDependent() {
		return nil
	}

	// if the container is not running, skip and stop dependencies.
	if !w.running() {
		if err := w.stopDependencies(); err != nil {
			return w.newWatcherError(err)
		}
		return nil
	}

	// stop itself first.
	p := w.provider.Load()
	if p == nil {
		return errors.New("provider not set")
	}
	status := idlewatcher.ContainerStatusStopped
	switch cfg.StopMethod {
	case idlewatcher.ContainerStopMethodPause:
		err = p.ContainerPause(ctx)
		status = idlewatcher.ContainerStatusPaused
	case idlewatcher.ContainerStopMethodStop:
		err = p.ContainerStop(ctx, cfg.StopSignal, int(math.Ceil(cfg.StopTimeout.Seconds())))
	case idlewatcher.ContainerStopMethodKill:
		err = p.ContainerKill(ctx, cfg.StopSignal)
	default:
		err = w.newWatcherError(fmt.Errorf("unexpected stop method: %q", cfg.StopMethod))
	}

	if err != nil {
		return w.newWatcherError(err)
	}

	if cfg.StopMethod == idlewatcher.ContainerStopMethodKill {
		// A successful kill request only confirms signal delivery. In
		// particular, signals such as SIGHUP need not terminate the container.
		tick := time.NewTicker(idleWakerCheckInterval)
		defer tick.Stop()
		for {
			status, err = p.ContainerStatus(ctx)
			if err != nil {
				return w.newWatcherError(err)
			}
			if status == idlewatcher.ContainerStatusStopped || status == idlewatcher.ContainerStatusPaused {
				break
			}
			select {
			case <-ctx.Done():
				return w.newWatcherError(context.Cause(ctx))
			case <-tick.C:
			}
		}
	}

	w.l.Info().Msg("container stopped")

	// Release dependencies before their checks, even if the provider's stop
	// event has not been processed yet (including concurrent dependent stops).
	w.setNapping(status)

	// then stop dependencies.
	if err := w.stopDependencies(); err != nil {
		return w.newWatcherError(err)
	}
	return nil
}

func (w *Watcher) resetIdleTimer() {
	w.idleTicker.Reset(w.cfg.IdleTimeout)
	w.lastReset.Store(time.Now())
}

func (w *Watcher) reconcileSleepEvent() error {
	ctx, cancel := context.WithTimeout(w.task.Context(), w.cfg.StopTimeout)
	defer cancel()
	release, err := w.acquireLifecycle(ctx)
	if err != nil {
		return err
	}
	defer release()
	// Events can arrive after a subsequent wake has completed. Use current
	// runtime state so a delayed stop cannot release a live route's dependencies.
	status, err := w.provider.Load().ContainerStatus(ctx)
	if err != nil {
		return err
	}
	if status == idlewatcher.ContainerStatusRunning {
		if !w.running() {
			w.setStarting()
		}
		return nil
	}
	w.setNapping(status)
	w.idleTicker.Stop()
	w.healthTicker.Stop()
	return nil
}

// watchUntilDestroy waits for the container to be created, started, or unpaused,
// and then reset the idle timer.
//
// When the container is stopped, paused,
// or killed, the idle timer is stopped and the ContainerRunning flag is set to false.
//
// When the idle timer fires, the container is stopped according to the
// stop method.
//
// it exits only if the context is canceled, the container is destroyed,
// errors occurred on docker client, or route provider died (mainly caused by config reload).
func (w *Watcher) watchUntilDestroy() (returnCause error) {
	p := w.provider.Load()
	if p == nil {
		return errors.New("provider not set")
	}
	// Reload closes the previous provider; release the current one on exit.
	defer func() { w.provider.Load().Close() }()
	eventCh, errCh := p.Watch(w.Task().Context())
	var lastWatchErr error

	for {
		if eventCh == nil && errCh == nil {
			if w.task.Context().Err() != nil {
				return w.task.FinishCause()
			}
			if lastWatchErr != nil {
				return lastWatchErr
			}
			return errWatcherStreamsClosed
		}

		select {
		case <-w.task.Context().Done():
			return w.task.FinishCause()
		case err, ok := <-errCh:
			if !ok {
				errCh = nil
				continue
			}
			if err != nil {
				lastWatchErr = err
				w.l.Err(err).Msg("watcher error")
			}
		case e, ok := <-eventCh:
			if !ok {
				eventCh = nil
				continue
			}
			lastWatchErr = nil
			w.l.Debug().Stringer("action", e.Action).Msg("state changed")
			switch e.Action {
			case watcherEvents.ActionContainerDestroy:
				return errCauseContainerDestroy
			case watcherEvents.ActionForceReload:
				continue
			}
			w.resetIdleTimer()
			switch {
			case e.Action.IsContainerStart(): // create / start / unpause
				w.setStarting()
				w.l.Info().Msg("awaken")
			case e.Action.IsContainerStop(), e.Action.IsContainerPause():
				if err := w.reconcileSleepEvent(); err != nil {
					w.setError(err)
				}
			default:
				w.l.Debug().Stringer("action", e.Action).Msg("unexpected container action")
			}
		case <-w.healthTicker.C:
			// Only check health if container is starting (not ready yet)
			if w.running() && !w.ready() {
				ready, err := w.checkUpdateState()
				if err != nil {
					// Health check failed with error, stop health checking
					w.healthTicker.Stop()
					continue
				}
				if ready {
					// Container is now ready, notify waiting handlers
					w.healthTicker.Stop()
					w.resetIdleTimer()
				}
				// If not ready yet, keep checking on next tick
			}
		case <-w.idleTicker.C:
			w.idleTicker.Stop()
			if w.running() {
				err := w.stopByMethod()
				switch {
				case errors.Is(err, context.Canceled):
					continue
				case err != nil:
					if errors.Is(err, context.DeadlineExceeded) {
						err = errors.New("timeout waiting for container to stop, please set a higher value for `stop_timeout`")
					}
					w.l.Err(err).Msgf("container stop with method %q failed", w.cfg.StopMethod)
					w.emitIdleActivity(gevents.LevelError, IdleEventActionError, w.cfg.ContainerName()+" failed to sleep", err)
				default:
					w.l.Info().Msg("idle timeout")
				}
			}
		}
	}
}

func (w *Watcher) dedupDependencies() {
	// remove from dependencies if the dependency is also a dependency of another dependency, or have duplicates.
	directDependencies := w.directDependencies()
	deps := ordered.NewMap[string, *dependency]()
	for _, dep := range w.dependencies() {
		deps.Set(dep.Key(), dep)
	}
	for _, dep := range directDependencies {
		depdeps := dep.dependencies()
		for _, depdep := range depdeps {
			deps.Del(depdep.Key())
		}
	}
	newDepOn := make([]string, 0, deps.Len())
	newDeps := make([]*dependency, 0, deps.Len())
	for _, dep := range deps.Iter {
		newDepOn = append(newDepOn, dep.cfg.ContainerName())
		newDeps = append(newDeps, dep)
	}
	w.cfg.DependsOn = newDepOn
	w.setDependencies(newDeps)
}

func (w *Watcher) setDependencies(dependencies []*dependency) {
	// Acquire new references before dropping the old ones: the same watcher
	// may be present in both graphs, including through a transitive path.
	watcherMapMu.Lock()
	var old []*dependency
	if w.refs > 0 {
		old = w.dependsOn
		for _, dep := range dependencies {
			dep.refs++
		}
	}
	w.dependenciesMu.Lock()
	w.dependsOn = dependencies
	dependencyGraphVersion.Add(1)
	w.dependenciesMu.Unlock()
	watcherMapMu.Unlock()
	for _, dep := range old {
		dep.release()
	}
}

func (w *Watcher) directDependencies() []*dependency {
	w.dependenciesMu.RLock()
	dependencies := w.dependsOn
	w.dependenciesMu.RUnlock()
	return dependencies
}

func (w *Watcher) dependencies() []*dependency {
	for {
		version := dependencyGraphVersion.Load()
		if cached := w.dependenciesCache.Load(); cached != nil && cached.version == version {
			return cached.dependencies
		}

		deps := ordered.NewMap[string, *dependency]()
		for _, dep := range w.directDependencies() {
			deps.Set(dep.Key(), dep)
			for _, depdep := range dep.dependencies() {
				deps.Set(depdep.Key(), depdep)
			}
		}
		if dependencyGraphVersion.Load() != version {
			continue
		}

		dependencies := make([]*dependency, 0, deps.Len())
		for _, dep := range deps.Iter {
			dependencies = append(dependencies, dep)
		}
		w.dependenciesCache.Store(&dependencyCache{
			version:      version,
			dependencies: dependencies,
		})
		return dependencies
	}
}
