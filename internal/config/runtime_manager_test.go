package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	configtypes "github.com/yusing/godoxy/internal/config/types"
	"github.com/yusing/godoxy/internal/notif"
	"github.com/yusing/godoxy/internal/routing"
	gperr "github.com/yusing/goutils/errs"
	"github.com/yusing/goutils/events"
	strutils "github.com/yusing/goutils/strings"
	"github.com/yusing/goutils/task"
)

type lifecycleTestMetrics struct {
	activation configtypes.ComponentActivation
	calls      atomic.Int32
}

func (metrics *lifecycleTestMetrics) Activate() configtypes.ComponentActivation {
	metrics.calls.Add(1)
	return metrics.activation
}

type lifecycleTestNotifier struct {
	mu       sync.Mutex
	messages []*notif.LogMessage
}

func (notifier *lifecycleTestNotifier) Notify(message *notif.LogMessage) {
	notifier.mu.Lock()
	defer notifier.mu.Unlock()
	notifier.messages = append(notifier.messages, message)
}

func (notifier *lifecycleTestNotifier) Len() int {
	notifier.mu.Lock()
	defer notifier.mu.Unlock()
	return len(notifier.messages)
}

type lifecycleTestState struct {
	*state

	warnings  []configtypes.ActivationIssue
	reject    *configtypes.ActivationIssue
	prepareFn func(*lifecycleTestState) ([]configtypes.ActivationIssue, *configtypes.ActivationIssue)

	mockProviders       routing.ProviderActivationReport
	api                 configtypes.APIActivationReport
	activateProvidersFn func(task.Parent, *lifecycleTestState) routing.ProviderActivationReport
	activateAPIFn       func(task.Parent, *lifecycleTestState) configtypes.APIActivationReport

	providerCalls atomic.Int32
	apiCalls      atomic.Int32
	stopCalls     atomic.Int32

	mu                 sync.Mutex
	activatedProviders routing.ProviderActivationReport
	stopReason         any
}

func newLifecycleTestState(name string) *lifecycleTestState {
	base := NewState()
	base.task = task.RootTask(name, false)
	s := &lifecycleTestState{
		state: base,
		api: configtypes.APIActivationReport{
			Main: configtypes.ComponentActivation{Configured: true, Required: true, Ready: true},
		},
	}
	configtypes.SetCtx(s.task, s)
	return s
}

func (s *lifecycleTestState) prepare(string) ([]configtypes.ActivationIssue, *configtypes.ActivationIssue) {
	if s.prepareFn != nil {
		return s.prepareFn(s)
	}
	return s.warnings, s.reject
}

func (s *lifecycleTestState) NumProviders() int {
	return len(s.mockProviders.Providers)
}

func (s *lifecycleTestState) activateProviders(parent task.Parent) routing.ProviderActivationReport {
	s.providerCalls.Add(1)
	if s.activateProvidersFn != nil {
		return s.activateProvidersFn(parent, s)
	}
	return s.mockProviders
}

func (s *lifecycleTestState) activateAPIServers(parent task.Parent) configtypes.APIActivationReport {
	s.apiCalls.Add(1)
	if s.activateAPIFn != nil {
		return s.activateAPIFn(parent, s)
	}
	return s.api
}

func (s *lifecycleTestState) finalize(report configtypes.ActivationReport, warnings []configtypes.ActivationIssue) configtypes.ReloadResult {
	s.mu.Lock()
	s.activatedProviders = report.Providers
	s.mu.Unlock()
	return s.state.finalize(report, warnings)
}

func (s *lifecycleTestState) RuntimeSnapshot() configtypes.RuntimeSnapshot {
	switch s.phase.Load() {
	case phaseActivating:
		return configtypes.RuntimeSnapshot{Status: configtypes.RuntimeActivating}
	case phaseStopping:
		return configtypes.RuntimeSnapshot{Status: configtypes.RuntimeStopping}
	default:
		act := s.activation.Load()
		s.mu.Lock()
		providers := s.activatedProviders
		s.mu.Unlock()
		report := configtypes.ActivationReport{
			Providers: providers,
			API:       act.api,
			Metrics:   act.metrics,
		}
		status, finalReport, _ := evaluateActivation(report, act.issues, context.Cause(s.Context()))
		return configtypes.RuntimeSnapshot{
			Status:     status,
			Activation: finalReport,
		}
	}
}

func (s *lifecycleTestState) Stop(reason any) {
	s.stopCalls.Add(1)
	s.mu.Lock()
	s.stopReason = reason
	s.mu.Unlock()
	s.state.Stop(reason)
}

func setCommittedState(t *testing.T, manager *RuntimeManager, state managedState) {
	t.Helper()
	previous := manager.active.Load()
	manager.commitState(state)
	t.Cleanup(func() {
		current := manager.active.Load()
		if current != nil && current.state != nil && (previous == nil || current.state != previous.state) {
			current.state.Stop(nil)
		}
		manager.active.Store(previous)
	})
}

func lifecycleTestManager(candidate managedState, metrics *lifecycleTestMetrics) *RuntimeManager {
	return &RuntimeManager{
		configPath: "test.yml",
		newState:   func() managedState { return candidate },
		history:    events.NewHistory(),
		metrics:    metrics,
	}
}

func TestRuntimeManagerProvidesCurrentRuntimeToProcessMetrics(t *testing.T) {
	manager := NewRuntimeManager("unused.yml")
	setCommittedState(t, manager, nil)
	metrics, ok := manager.metrics.(*processMetrics)
	require.True(t, ok)

	first := newLifecycleTestState("metrics-runtime-first")
	t.Cleanup(func() { first.Stop(nil) })
	manager.commitState(first)
	require.Same(t, first, configtypes.RuntimeStateFromCtx(metrics.task.Context()))

	second := newLifecycleTestState("metrics-runtime-second")
	manager.commitState(second)
	require.Same(t, second, configtypes.RuntimeStateFromCtx(metrics.task.Context()))
}

func TestRuntimeManagerCommitsHealthyInitialLoad(t *testing.T) {
	candidate := newLifecycleTestState("candidate-initial")
	metrics := &lifecycleTestMetrics{activation: configtypes.ComponentActivation{Configured: true, Ready: true}}
	manager := lifecycleTestManager(candidate, metrics)
	setCommittedState(t, manager, nil)
	var initializerCalls atomic.Int32

	result := manager.Load(func(context.Context) error {
		initializerCalls.Add(1)
		require.EqualValues(t, 1, candidate.providerCalls.Load(), "routes must be active before runtime initialization")
		require.Zero(t, candidate.apiCalls.Load(), "API listeners must wait for runtime initialization")
		require.Zero(t, metrics.calls.Load())
		return nil
	})

	require.True(t, result.Committed)
	require.Equal(t, configtypes.RuntimeHealthy, result.Status)
	require.Same(t, candidate, manager.RuntimeState())
	require.EqualValues(t, 1, initializerCalls.Load())
	require.EqualValues(t, 1, candidate.providerCalls.Load())
	require.EqualValues(t, 1, candidate.apiCalls.Load())
	require.EqualValues(t, 1, metrics.calls.Load())
	require.Len(t, manager.history.Get(), 1)
}

func TestRuntimeManagerDoesNotStartAPIsWhenInitialRuntimeInitializationFails(t *testing.T) {
	candidate := newLifecycleTestState("candidate-initialization-failure")
	candidate.mockProviders.Add(routing.ProviderActivation{
		Provider:        "self-hosted-identity",
		ActiveRoutes:    1,
		DesiredRoutes:   1,
		AttemptedRoutes: 1,
		EventLoopReady:  true,
	})
	metrics := &lifecycleTestMetrics{activation: configtypes.ComponentActivation{Configured: true, Ready: true}}
	manager := lifecycleTestManager(candidate, metrics)
	setCommittedState(t, manager, nil)
	identityErr := errors.New("OIDC discovery unavailable")

	result := manager.Load(func(context.Context) error {
		require.EqualValues(t, 1, candidate.providerCalls.Load())
		require.Zero(t, candidate.apiCalls.Load())
		return identityErr
	})

	require.True(t, result.Committed)
	require.Equal(t, configtypes.RuntimeFailed, result.Status)
	require.Same(t, candidate, manager.RuntimeState())
	require.Equal(t, 1, result.Providers.ActiveRoutes)
	require.Zero(t, candidate.apiCalls.Load())
	require.EqualValues(t, 1, metrics.calls.Load())
	require.True(t, result.API.Main.Configured)
	require.True(t, result.API.Main.Required)
	require.False(t, result.API.Main.Ready)
	require.ErrorIs(t, result.API.Main.Err, identityErr)
	require.ErrorIs(t, result.IssueError(), identityErr)

	snapshot := candidate.RuntimeSnapshot()
	require.Equal(t, configtypes.RuntimeFailed, snapshot.Status)
	require.False(t, snapshot.Activation.API.Main.Ready)
	require.ErrorIs(t, snapshot.Activation.API.Main.Err, identityErr)
}

func TestRuntimeManagerCancelsInitialRuntimeInitializationWithCandidate(t *testing.T) {
	candidate := newLifecycleTestState("candidate-canceled-initialization")
	candidate.mockProviders.Add(routing.ProviderActivation{
		Provider:        "self-hosted-identity",
		ActiveRoutes:    1,
		DesiredRoutes:   1,
		AttemptedRoutes: 1,
		EventLoopReady:  true,
	})
	metrics := &lifecycleTestMetrics{activation: configtypes.ComponentActivation{Configured: true, Ready: true}}
	manager := lifecycleTestManager(candidate, metrics)
	setCommittedState(t, manager, nil)
	initializationStarted := make(chan struct{})

	resultCh := make(chan configtypes.ReloadResult, 1)
	go func() {
		resultCh <- manager.Load(func(ctx context.Context) error {
			close(initializationStarted)
			<-ctx.Done()
			return context.Cause(ctx)
		})
	}()
	<-initializationStarted
	candidate.task.Finish(context.Canceled)

	var result configtypes.ReloadResult
	select {
	case result = <-resultCh:
	case <-time.After(time.Second):
		t.Fatal("initial runtime initialization did not stop with its candidate task")
	}

	require.True(t, result.Committed)
	require.Equal(t, configtypes.RuntimeFailed, result.Status)
	require.Same(t, candidate, manager.RuntimeState())
	require.ErrorIs(t, result.IssueError(), context.Canceled)
	require.Zero(t, candidate.apiCalls.Load())
	require.EqualValues(t, 1, metrics.calls.Load())
	require.Zero(t, result.Providers.ActiveRoutes)
	require.False(t, result.API.Main.Ready)
}

func TestRuntimeManagerCommitsHealthyReload(t *testing.T) {
	oldState := newLifecycleTestState("old-runtime-healthy")
	candidate := newLifecycleTestState("candidate-runtime-healthy")
	metrics := &lifecycleTestMetrics{activation: configtypes.ComponentActivation{Configured: true, Ready: true}}
	manager := lifecycleTestManager(candidate, metrics)
	setCommittedState(t, manager, oldState)

	result := manager.Reload()

	require.True(t, result.Committed)
	require.Equal(t, configtypes.RuntimeHealthy, result.Status)
	require.Same(t, candidate, manager.RuntimeState())
	require.EqualValues(t, 1, oldState.stopCalls.Load())
	require.EqualValues(t, 1, candidate.providerCalls.Load())
	require.EqualValues(t, 1, candidate.apiCalls.Load())
	require.EqualValues(t, 1, metrics.calls.Load())
}

func TestRuntimeManagerCommitsPartialActivationAndAttemptsEverySubsystem(t *testing.T) {
	oldState := newLifecycleTestState("old-runtime")
	candidate := newLifecycleTestState("candidate-runtime")
	routeErr := errors.New("route listener occupied")
	candidate.mockProviders.Add(routing.ProviderActivation{
		Provider:        "docker.local",
		DesiredRoutes:   2,
		AttemptedRoutes: 2,
		ActiveRoutes:    1,
		FailedRoutes: []routing.RouteActivationIssue{{
			Route: "colliding-route",
			Err:   gperr.Wrap(routeErr),
		}},
		EventLoopReady: true,
	})
	metrics := &lifecycleTestMetrics{activation: configtypes.ComponentActivation{Configured: true, Ready: true}}
	manager := lifecycleTestManager(candidate, metrics)
	setCommittedState(t, manager, oldState)
	oldNotifier := new(lifecycleTestNotifier)
	candidateNotifier := new(lifecycleTestNotifier)
	notif.SetCtx(oldState.task, oldNotifier)
	notif.SetCtx(candidate.task, candidateNotifier)

	result := manager.Reload()

	require.True(t, result.Committed)
	require.Equal(t, configtypes.RuntimeDegraded, result.Status)
	require.Same(t, candidate, manager.RuntimeState())
	require.EqualValues(t, 1, oldState.stopCalls.Load())
	require.ErrorIs(t, oldState.stopReason.(error), configtypes.ErrConfigChanged)
	require.EqualValues(t, 1, candidate.providerCalls.Load())
	require.EqualValues(t, 1, candidate.apiCalls.Load())
	require.EqualValues(t, 1, metrics.calls.Load())
	require.Equal(t, 1, result.Providers.ActiveRoutes)
	require.Equal(t, 1, result.Providers.FailedRoutes)
	require.ErrorIs(t, result.Issues[0].Err, routeErr)
	require.Len(t, manager.history.Get(), 1)
	require.Zero(t, oldNotifier.Len())
	require.Equal(t, 1, candidateNotifier.Len())
}

func TestRuntimeManagerKeepsCommittedRuntimeWhenAllRoutesFail(t *testing.T) {
	oldState := newLifecycleTestState("old-runtime-all-fail")
	candidate := newLifecycleTestState("candidate-runtime-all-fail")
	candidate.mockProviders.Add(routing.ProviderActivation{
		Provider:        "file.routes",
		DesiredRoutes:   1,
		AttemptedRoutes: 1,
		FailedRoutes: []routing.RouteActivationIssue{{
			Route: "only-route",
			Err:   gperr.New("address already in use"),
		}},
		EventLoopReady: true,
	})
	metrics := &lifecycleTestMetrics{activation: configtypes.ComponentActivation{Configured: true, Ready: true}}
	manager := lifecycleTestManager(candidate, metrics)
	setCommittedState(t, manager, oldState)

	result := manager.Reload()

	require.True(t, result.Committed)
	require.Equal(t, configtypes.RuntimeFailed, result.Status)
	require.Same(t, candidate, manager.RuntimeState())
	require.True(t, result.API.Main.Ready)
	require.True(t, result.Metrics.Ready)
	require.EqualValues(t, 1, candidate.apiCalls.Load())
	require.EqualValues(t, 1, metrics.calls.Load())
}

func TestRuntimeManagerDegradesWhenOneProviderFailsAndAnotherServes(t *testing.T) {
	oldState := newLifecycleTestState("old-runtime-provider-partial")
	candidate := newLifecycleTestState("candidate-runtime-provider-partial")
	providerErr := errors.New("docker provider unavailable")
	candidate.mockProviders.Add(routing.ProviderActivation{
		Provider:            "docker.failed",
		InfrastructureError: gperr.Wrap(providerErr),
	})
	candidate.mockProviders.Add(routing.ProviderActivation{
		Provider:        "file.ready",
		DesiredRoutes:   1,
		AttemptedRoutes: 1,
		ActiveRoutes:    1,
		EventLoopReady:  true,
	})
	metrics := &lifecycleTestMetrics{activation: configtypes.ComponentActivation{Configured: true, Ready: true}}
	manager := lifecycleTestManager(candidate, metrics)
	setCommittedState(t, manager, oldState)

	result := manager.Reload()

	require.True(t, result.Committed)
	require.Equal(t, configtypes.RuntimeDegraded, result.Status)
	require.Same(t, candidate, manager.RuntimeState())
	require.Equal(t, 1, result.Providers.ReadyProviders)
	require.Equal(t, 1, result.Providers.FailedProviders)
	require.Equal(t, 1, result.Providers.ActiveRoutes)
	require.Equal(t, 0, result.Providers.FailedRoutes)
	require.Len(t, result.Issues, 1)
	require.False(t, result.Issues[0].Fatal)
	require.ErrorIs(t, result.Issues[0].Err, providerErr)
	require.EqualValues(t, 1, candidate.apiCalls.Load())
	require.EqualValues(t, 1, metrics.calls.Load())
}

func TestRuntimeManagerRejectsWrappedErrorWithoutFlattening(t *testing.T) {
	oldState := newLifecycleTestState("old-runtime-rejection")
	candidate := newLifecycleTestState("candidate-runtime-rejection")
	sentinel := errors.New("semantic validation failed")
	wrapped := errors.Join(errors.New("invalid config"), sentinel)
	candidate.reject = &configtypes.ActivationIssue{
		Component: "config",
		Fatal:     true,
		Err:       gperr.Wrap(wrapped),
	}
	metrics := &lifecycleTestMetrics{}
	manager := lifecycleTestManager(candidate, metrics)
	setCommittedState(t, manager, oldState)
	oldNotifier := new(lifecycleTestNotifier)
	candidateNotifier := new(lifecycleTestNotifier)
	notif.SetCtx(oldState.task, oldNotifier)
	notif.SetCtx(candidate.task, candidateNotifier)

	result := manager.Reload()

	require.False(t, result.Committed)
	require.Equal(t, configtypes.RuntimeFailed, result.Status)
	require.Same(t, oldState, manager.RuntimeState())
	require.ErrorIs(t, result.Issues[0].Err, sentinel)
	require.EqualValues(t, 0, oldState.stopCalls.Load())
	require.EqualValues(t, 1, candidate.stopCalls.Load())
	require.Zero(t, candidate.providerCalls.Load())
	require.Zero(t, candidate.apiCalls.Load())
	require.Zero(t, metrics.calls.Load())
	require.Equal(t, 1, oldNotifier.Len())
	require.Zero(t, candidateNotifier.Len())

	encoded, err := strutils.MarshalJSON(result)
	require.NoError(t, err)
	require.Contains(t, string(encoded), "semantic validation failed")
}

func TestRuntimeManagerPreservesIssueErrorIdentity(t *testing.T) {
	oldState := newLifecycleTestState("old-runtime-collision")
	candidate := newLifecycleTestState("candidate-runtime-collision")
	rejectingSentinel := errors.New("same message")
	unrelated := errors.New("same message")
	candidate.warnings = []configtypes.ActivationIssue{{
		Component: "provider",
		Err:       gperr.Wrap(unrelated),
	}}
	metrics := &lifecycleTestMetrics{activation: configtypes.ComponentActivation{Configured: true, Ready: true}}
	manager := lifecycleTestManager(candidate, metrics)
	setCommittedState(t, manager, oldState)

	result := manager.Reload()

	require.True(t, result.Committed)
	require.Equal(t, configtypes.RuntimeDegraded, result.Status)
	require.ErrorIs(t, result.Issues[0].Err, unrelated)
	require.NotErrorIs(t, result.Issues[0].Err, rejectingSentinel)
}

func TestRuntimeManagerCancellationBeforeAcceptanceRetainsPreviousRuntime(t *testing.T) {
	oldState := newLifecycleTestState("old-runtime-cancel-before")
	candidate := newLifecycleTestState("candidate-runtime-cancel-before")
	preparationStarted := make(chan struct{})
	candidate.prepareFn = func(s *lifecycleTestState) ([]configtypes.ActivationIssue, *configtypes.ActivationIssue) {
		close(preparationStarted)
		<-s.Context().Done()
		return nil, &configtypes.ActivationIssue{
			Component: "runtime",
			Fatal:     true,
			Err:       gperr.Wrap(context.Cause(s.Context())),
		}
	}
	metrics := &lifecycleTestMetrics{}
	manager := lifecycleTestManager(candidate, metrics)
	setCommittedState(t, manager, oldState)

	resultCh := make(chan configtypes.ReloadResult, 1)
	go func() {
		resultCh <- manager.Reload()
	}()
	<-preparationStarted
	candidate.task.Finish(context.Canceled)
	result := <-resultCh

	require.False(t, result.Committed)
	require.Same(t, oldState, manager.RuntimeState())
	require.Equal(t, configtypes.RuntimeFailed, result.Status)
	require.ErrorIs(t, result.Issues[len(result.Issues)-1].Err, context.Canceled)
	require.Zero(t, oldState.stopCalls.Load())
	require.EqualValues(t, 1, candidate.stopCalls.Load())
}

func TestRuntimeManagerClassifiesMainAndLocalAPIFailuresIndependently(t *testing.T) {
	mainErr := errors.New("primary API address already in use")
	localErr := errors.New("local API address already in use")
	tests := []struct {
		name   string
		api    configtypes.APIActivationReport
		status configtypes.RuntimeStatus
		err    error
	}{
		{
			name: "optional local API failure degrades",
			api: configtypes.APIActivationReport{
				Main:  configtypes.ComponentActivation{Configured: true, Required: true, Ready: true},
				Local: configtypes.ComponentActivation{Configured: true, Err: gperr.Wrap(localErr)},
			},
			status: configtypes.RuntimeDegraded,
			err:    localErr,
		},
		{
			name: "required main API failure fails",
			api: configtypes.APIActivationReport{
				Main:  configtypes.ComponentActivation{Configured: true, Required: true, Err: gperr.Wrap(mainErr)},
				Local: configtypes.ComponentActivation{Configured: true, Ready: true},
			},
			status: configtypes.RuntimeFailed,
			err:    mainErr,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			oldState := newLifecycleTestState("old-runtime-api")
			candidate := newLifecycleTestState("candidate-runtime-api")
			candidate.api = test.api
			metrics := &lifecycleTestMetrics{activation: configtypes.ComponentActivation{Configured: true, Ready: true}}
			manager := lifecycleTestManager(candidate, metrics)
			setCommittedState(t, manager, oldState)

			result := manager.Reload()

			require.True(t, result.Committed)
			require.Equal(t, test.status, result.Status)
			require.Same(t, candidate, manager.RuntimeState())
			require.ErrorIs(t, result.Issues[0].Err, test.err)
			require.Equal(t, test.api.Main, result.API.Main)
			require.Equal(t, test.api.Local, result.API.Local)
			require.EqualValues(t, 1, candidate.providerCalls.Load())
			require.EqualValues(t, 1, candidate.apiCalls.Load())
			require.EqualValues(t, 1, metrics.calls.Load())
		})
	}
}

func TestRuntimeManagerPublishesStoppedResourcesAsNotReadyAfterCandidateCancellation(t *testing.T) {
	oldState := newLifecycleTestState("old-runtime-cancel-during-activation")
	candidate := newLifecycleTestState("candidate-runtime-cancel-during-activation")
	candidate.mockProviders.Add(routing.ProviderActivation{
		Provider:        "ready-before-cancel",
		DesiredRoutes:   1,
		AttemptedRoutes: 1,
		ActiveRoutes:    1,
		EventLoopReady:  true,
	})
	activationStarted := make(chan struct{})
	candidate.activateAPIFn = func(parent task.Parent, _ *lifecycleTestState) configtypes.APIActivationReport {
		close(activationStarted)
		<-parent.Context().Done()
		// Model a sibling that captured readiness before cancellation and
		// returned it only after the common activation owner was stopped.
		return configtypes.APIActivationReport{
			Main: configtypes.ComponentActivation{
				Configured: true,
				Required:   true,
				Ready:      true,
			},
		}
	}
	metrics := &lifecycleTestMetrics{
		activation: configtypes.ComponentActivation{Configured: true, Ready: true},
	}
	manager := lifecycleTestManager(candidate, metrics)
	setCommittedState(t, manager, oldState)

	resultCh := make(chan configtypes.ReloadResult, 1)
	go func() {
		resultCh <- manager.Reload()
	}()
	<-activationStarted
	candidate.task.Finish(context.Canceled)

	var result configtypes.ReloadResult
	select {
	case result = <-resultCh:
	case <-time.After(time.Second):
		t.Fatal("reload did not finish after candidate cancellation")
	}

	require.True(t, result.Committed)
	require.Equal(t, configtypes.RuntimeFailed, result.Status)
	require.Same(t, candidate, manager.RuntimeState())
	require.ErrorIs(t, result.IssueError(), context.Canceled)
	require.Zero(t, result.Providers.ActiveRoutes)
	require.Zero(t, result.Providers.ReadyProviders)
	require.Equal(t, 1, result.Providers.FailedProviders)
	require.False(t, result.Providers.Providers[0].EventLoopReady)
	require.ErrorIs(t, result.Providers.Providers[0].InfrastructureError, context.Canceled)
	require.False(t, result.API.Main.Ready)
	require.ErrorIs(t, result.API.Main.Err, context.Canceled)
	require.True(t, result.Metrics.Ready)

	snapshot := candidate.RuntimeSnapshot()
	require.Equal(t, configtypes.RuntimeFailed, snapshot.Status)
	require.Zero(t, snapshot.Activation.Providers.ActiveRoutes)
	require.Zero(t, snapshot.Activation.Providers.ReadyProviders)
	require.False(t, snapshot.Activation.API.Main.Ready)
	require.True(t, snapshot.Activation.Metrics.Ready)
}

func TestRuntimeManagerMutationLeaseRejectsOverlapAndStaleRuntime(t *testing.T) {
	active := newLifecycleTestState("mutation-active")
	stale := newLifecycleTestState("mutation-stale")
	manager := lifecycleTestManager(active, &lifecycleTestMetrics{})
	setCommittedState(t, manager, active)

	release, err := manager.BeginRuntimeMutation(active)
	require.NoError(t, err)
	require.NotNil(t, release)

	_, err = manager.BeginRuntimeMutation(active)
	require.ErrorIs(t, err, configtypes.ErrRuntimeTransitioning)
	release()

	_, err = manager.BeginRuntimeMutation(stale)
	require.ErrorIs(t, err, configtypes.ErrConfigChanged)

	release, err = manager.BeginRuntimeMutation(active)
	require.NoError(t, err)
	release()
}

func TestRuntimeManagerRejectsMalformedConfigurationAndRetainsRuntime(t *testing.T) {
	oldState := newLifecycleTestState("old-runtime-malformed")

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")
	require.NoError(t, os.WriteFile(path, []byte("entrypoint: ["), 0o600))
	metrics := &lifecycleTestMetrics{}
	manager := NewRuntimeManager(path)
	manager.metrics = metrics
	setCommittedState(t, manager, oldState)

	result := manager.Reload()

	require.False(t, result.Committed)
	require.Equal(t, configtypes.RuntimeFailed, result.Status)
	require.Same(t, oldState, manager.RuntimeState())
	require.NotEmpty(t, result.Issues)
	require.Zero(t, metrics.calls.Load())
}

func TestStateReportsProviderConstructionFailureInActivationCounts(t *testing.T) {
	state := NewState()
	t.Cleanup(func() { state.Stop(nil) })
	state.Config = configtypes.DefaultConfig()
	state.WebUI.Aliases = []string{""}
	state.Providers.Files = []string{"missing-runtime-provider.yml"}

	err := state.loadRouteProviders()
	require.Error(t, err)

	report := state.activateProviders(state.Task())
	require.Len(t, report.Providers, 1)
	require.Equal(t, 1, report.FailedProviders)
	require.Equal(t, 0, report.ReadyProviders)
	require.Equal(t, "missing-runtime-provider.yml", report.Providers[0].Provider)
	require.Error(t, report.Providers[0].InfrastructureError)
}

func TestDeriveStatusAcceptsEmptyProviderAndFailsOnFatalIssue(t *testing.T) {
	empty := routing.ProviderActivationReport{}
	empty.Add(routing.ProviderActivation{Provider: "future-dynamic", EventLoopReady: true})
	require.False(t, empty.AllFailed())
	require.Equal(t, 1, empty.ReadyProviders)
	require.Equal(t, configtypes.RuntimeHealthy, deriveStatus(nil, configtypes.ActivationReport{Providers: empty}))

	issues := []configtypes.ActivationIssue{{
		Component: "future-component",
		Fatal:     true,
		Err:       gperr.New("fatal activation issue"),
	}}
	require.Equal(t, configtypes.RuntimeFailed, deriveStatus(issues, configtypes.ActivationReport{}))
}

var _ managedState = (*lifecycleTestState)(nil)
