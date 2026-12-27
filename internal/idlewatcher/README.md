# internal/idlewatcher

Manages container lifecycle based on idle timeout, automatically stopping/pausing containers and waking them on request.

## Overview

The `internal/idlewatcher` package implements idle-based container lifecycle management for GoDoxy. When a container is idle for a configured duration, it can be automatically stopped, paused, or killed. When a request arrives, the container is woken up automatically.

### Primary Consumers

- **Route layer**: Routes with idlewatcher config integrate with this package to manage container lifecycle
- **HTTP handlers**: Serve loading pages and SSE events during wake-up
- **Stream handlers**: Handle stream connections with idle detection

### Non-goals

- Does not implement container runtime operations directly (delegates to providers)
- Does not provide health checking (delegates to `internal/health/monitor`)

### Stability

Internal package with stable public API. Changes to exported types require backward compatibility.

## Public API

### Exported Types

```go
// Watcher manages lifecycle of a single container
type Watcher struct {
    // Embedded route helper for proxy/stream/health
    routeHelper

    cfg *runtime.Config

    // Thread-safe state containers
    provider    synk.Value[idlewatcher.Provider]
    state       synk.Value[*containerState]
    lastReset   synk.Value[time.Time]

    // Timers and state-transition broadcast
    idleTicker     *time.Ticker
    healthTicker   *time.Ticker
    stateChangedMu sync.Mutex
    stateChangedCh chan struct{}

    // SSE event history and listeners (HTTP routes only)
    events   *events.History
    eventsMu sync.Mutex

    // Versioned flattened dependency graph, reused by wake timeout calculation
    dependenciesCache synk.Value[*dependencyCache]
}
```

```go
// WakeEvent is broadcast via SSE during wake-up
type WakeEvent struct {
    Message string `json:"message"`
    Error   string `json:"error,omitempty"`
}
```

### Exported Functions/Methods

Each active route holds its watcher and its dependencies. During a route
update, the provider keeps them alive until replacement routes start.
Removing the last reference stops polling and removes the watcher from
the registry without stopping the container.

```go
// NewWatcher creates or reuses a watcher for the given route and config
func NewWatcher(parent task.Parent, r routing.Route, cfg *runtime.Config) (*Watcher, error)

// Wake waits for the shared provider-start result unless ctx is canceled.
// Canceling ctx stops only this caller's wait; an independently owned shared wake may continue.
func (w *Watcher) Wake(ctx context.Context) error

// ServeHTTP promptly serves the loading page while wake-up continues on the watcher task;
// non-HTML and no_loading_page requests wait so the original request can be proxied.
// FindIcon scrapes skip wake and, when the container is not ready, return 503.
func (w *Watcher) ServeHTTP(rw http.ResponseWriter, r *http.Request)

// ListenAndServe handles stream connections with idle detection
func (w *Watcher) ListenAndServe(ctx context.Context, preDial, onRead nettypes.HookFunc)

// Key returns the unique key for this watcher
func (w *Watcher) Key() string
```

### Package-level Variables

```go
var (
    // watcherMap is a global registry keyed by config.Key()
    watcherMap map[string]*Watcher
    watcherMapMu sync.RWMutex

    // singleFlight prevents duplicate wake calls for the same provider-specific watcher key
    singleFlight singleflight.Group

    // dependencyGraphVersion invalidates flattened dependency caches after reloads
    dependencyGraphVersion atomic.Uint64
)
```

## Architecture

### Core Components

```mermaid
classDiagram
    class Watcher {
        +Wake(ctx) error
        +ServeHTTP(ResponseWriter, *Request)
        +ListenAndServe(ctx, preDial, onRead)
        +Key() string
    }

    class containerState {
        status ContainerStatus
        ready bool
        err error
        startedAt time.Time
        healthTries int
    }

    class idlewatcher.Provider {
        <<interface>>
        +ContainerPause(ctx) error
        +ContainerStart(ctx) error
        +ContainerStop(ctx, signal, timeout) error
        +ContainerStatus(ctx) (ContainerStatus, error)
        +Watch(ctx) (eventCh, errCh)
    }

    Watcher --> containerState : manages
    Watcher --> idlewatcher.Provider : uses
```

### Component Interactions

```mermaid
flowchart TD
    A[Dynamic HTTP Request] --> B{Container Ready?}
    B -->|Yes| D[Proxy Request]
    B -->|No| C[Join Provider-Specific Wake Flight]
    C -->|HTML| E[Return Loading Page]
    E --> F[Continue Coalesced Wake]
    F --> G[Wake Dependencies]
    G --> H[Start Container]
    H --> I[Health Check]
    I -->|Progress| J[SSE Event History]
    J --> K[Loading Page EventSource]
    I -->|Ready| L[Broadcast State Change]
    L --> M[Refresh Navigation or Release All Waiters]
    C -->|non-HTML or no_loading_page| N[Wait for Ready]
    N --> D
```

### State Machine

Dependencies wake transitively before their dependent containers. On sleep, a
container stops before its dependencies. A shared dependency stays running while
another running watcher directly depends on it. Sleeping dependents do not keep
it running; their next wake starts the dependency chain again.

Always-on routes (no idle timeout) never get a watcher, so their dependencies
are kept running by the route's container dependency labels instead, including
`proxy.depends_on` after route construction consumed it. A `napping` route does
not pin its dependencies; an `unhealthy` one still does.

For `kill`, signal delivery alone does not confirm sleep. GoDoxy waits up to
`stop_timeout` for the runtime to report a stopped or paused container before
releasing dependencies. A non-terminal signal can time out with the container
and its dependencies still running.

```mermaid
stateDiagram-v2
    [*] --> Napping: Container stopped/paused

    Napping --> Starting: Wake() called
    Starting --> Ready: Health check passes
    Starting --> Error: Health check fails / timeout

    Ready --> Napping: Idle timeout
    Ready --> Napping: Manual stop

    Error --> Starting: Retry wake
    Error --> Napping: Container stopped externally
```

## Configuration Surface

Configuration is defined in `internal/idlewatcher/runtime.Config`:

```go
type Config struct {
    IdlewatcherProviderConfig
    IdlewatcherConfigBase
    DependsOn     []string // Container dependencies
    StartEndpoint string   // Optional path restriction
    NoLoadingPage bool     // Skip loading page
}

type IdlewatcherProviderConfig struct {
    Docker  *runtime.DockerConfig  // Exactly one required
    Proxmox *runtime.ProxmoxConfig // Exactly one required
}

type IdlewatcherConfigBase struct {
    IdleTimeout  time.Duration          // Duration before container is stopped
    StopMethod   runtime.ContainerStopMethod  // pause, stop, or kill
    StopSignal   runtime.ContainerSignal      // Signal to send
    StopTimeout  time.Duration          // Maximum stop wait
    WakeTimeout  time.Duration          // Max time to wait for wake
    Notify       *runtime.IdlewatcherNotifyConfig // Sleep/wake notifications
}
```

### Docker Labels

```yaml
labels:
  proxy.idle_timeout: 5m
  proxy.stop_method: stop
  proxy.depends_on: database,redis
```

### Path Constants

```go
const (
    LoadingPagePath = "/$godoxy/loading"
    WakeEventsPath  = "/$godoxy/wake-events"
)
```

## Dependency and Integration Map

| Dependency                       | Purpose                     |
| -------------------------------- | --------------------------- |
| `internal/health/monitor`        | Health checking during wake |
| `internal/route/routes`          | Route registry lookup       |
| `internal/docker`                | Docker client connection    |
| `internal/proxmox`               | Proxmox LXC management      |
| `internal/watcher/events`        | Container event watching    |
| `pkg/gperr`                      | Error handling              |
| `xsync/v4`                       | Concurrent maps             |
| `golang.org/x/sync/singleflight` | Duplicate wake suppression  |

## Observability

### Logs

- **INFO**: Wake start, container started, ready notification
- **DEBUG**: State transitions, health check details
- **ERROR**: Wake failures, health check errors

Log context includes: `alias`, `key`, `provider`, `method`

### Live Activity

Every idlewatcher state change is published to the global event history used by `/api/v1/events`. Loading-page SSE wake progress still uses the per-watcher history, and the same wake steps are also mirrored to Live Activity.

| Category     | Action           | When                                         |
| ------------ | ---------------- | -------------------------------------------- |
| `idle_event` | `starting`       | Container enters the starting state          |
| `idle_event` | `waking_dep`     | A dependency wake begins                     |
| `idle_event` | `dep_ready`      | A dependency is awake                        |
| `idle_event` | `container_woke` | Container start/unpause succeeded            |
| `idle_event` | `waiting_ready`  | Waiting for health to pass                   |
| `idle_event` | `ready`          | Container is ready                           |
| `idle_event` | `napping`        | Container stopped or paused                  |
| `idle_event` | `error`          | Wake, health, or idle-stop failed            |

### Notifications

Sleep and wake transitions can additionally be sent through the providers
configured under `providers.notification`. This is opt-in, per route or globally
via `defaults.idlewatcher.notify`, and off by default. See `notify.go`.

An absent `notify` block inherits the global block, if configured; otherwise it
stays silent. `notify: {}` opts in and inherits global targets when `to` is
omitted. If both omit targets, dispatch uses all current providers at send time.
`notify: {to: []}` disables notifications and overrides global targets. A global
empty target list also disables them, unless a route names its own providers.

Three things are worth knowing before changing this:

- **The hooks live on `setNapping` and `setStarting` in `state.go`, not on
  `storeState`.** Teardown and the initial status store call `storeState`
  directly and must stay silent; hooking the setters gives that carve-out for
  free.
- **Dispatch uses the previous container state returned by `storeState`'s
  atomic exchange.** `setStarting` notifies only when the previous status was
  not running; `setNapping` notifies only when it was running. Repeated setters
  do not send duplicate notifications, and wake progress events do not affect
  this check. Direct state stores during reload also stay silent.
- **Dependency-only watchers are suppressed** (`IdleTimeout == neverTick`).
  Notifications have info severity and report only sleep/pause and wake, not
  readiness or errors. Paused containers use pause wording.

### Metrics

No metrics exposed directly; health check metrics available via `internal/health/monitor`.

## Security Considerations

- Loading page and SSE endpoints are mounted under `/$godoxy/` path
- No authentication on loading page; assumes internal network trust
- SSE event history may contain container names (visible to connected clients)

## Failure Modes and Recovery

| Failure                       | Behavior                                           | Recovery                       |
| ----------------------------- | -------------------------------------------------- | ------------------------------ |
| Wake timeout                  | Loading page reports the error through SSE; waiting requests return an error | Retry wake with longer timeout |
| Health check fails repeatedly | Container marked as error, retries on next request | External fix required          |
| Provider connection lost      | SSE disconnects, next request retries wake         | Reconnect on next request      |
| Dependencies fail to start    | Wake fails with dependency error                   | Fix dependency container       |

## Usage Examples

### Basic HTTP Route with Idlewatcher

```go
route := &route.Route{
    Alias: "myapp",
    Idlewatcher: &runtime.Config{
        IdlewatcherConfigBase: runtime.IdlewatcherConfigBase{
            IdleTimeout: 5 * time.Minute,
            StopMethod:  runtime.ContainerStopMethodStop,
            StopTimeout: 30 * time.Second,
        },
        IdlewatcherProviderConfig: runtime.IdlewatcherProviderConfig{
            Docker: &runtime.DockerConfig{
                ContainerID: "abc123",
                ContainerName: "myapp",
                DockerCfg: dockerCfg, // Resolved Docker provider configuration
            },
        },
    },
}

w, err := idlewatcher.NewWatcher(parent, route, route.Idlewatcher)
if err != nil {
    return err
}
// NewWatcher starts the watcher loop and attaches it to the route.
_ = w
```

### Watching Wake Events

```javascript
// Events are automatically served at /$godoxy/wake-events
// Client connects via EventSource:

const eventSource = new EventSource("/$godoxy/wake-events");
eventSource.onmessage = (e) => {
    const event = JSON.parse(e.data);
    console.log(`Wake event: ${event.action}`, event.data.message);
};
```

## Testing Notes

- Unit tests cover state machine transitions
- Integration tests with Docker daemon for provider operations
- Mock provider for testing wake flow without real containers
