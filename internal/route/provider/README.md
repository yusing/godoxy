# internal/route/provider

Discovers and loads routes from Docker containers, YAML files, and remote agents.

## Overview

The `internal/route/provider` package implements route discovery and loading for GoDoxy. It supports multiple provider types (Docker, File, Agent, and built-in Static) and manages route lifecycle including validation, start/stop, and event handling.

### Primary Consumers

- **Main entry point**: Creates providers during startup
- **Route layer**: Provides route instances to registry
- **Watcher system**: Receives container/config change events

### Non-goals

- Does not implement route execution (handled by route package)
- Does not manage global configuration
- Does not provide authentication

### Stability

Internal package with stable provider interface.

## Public API

### Exported Types

```go
type Provider struct {
    ProviderImpl
    // unexported runtime state
}

type ProviderImpl interface {
    fmt.Stringer
    ShortName() string
    IsExplicitOnly() bool
    loadRoutesImpl(context.Context) (route.Routes, error)
    NewWatcher() W.Watcher
    Logger() *zerolog.Logger
}
```

### Exported Functions

```go
// Create a file-based provider
func NewFileProvider(filename string) (p *Provider, err error)

// Create a Docker-based provider
func NewDockerProvider(name string, dockerCfg types.DockerProviderConfig) *Provider

// Create an agent-based provider
func NewAgentProvider(cfg *agent.AgentConfig) *Provider

// Create an in-memory static provider for built-in routes
func NewStaticProvider(name string, routes route.Routes) *Provider
```

#### Static Provider

`StaticProvider` is intentionally in-memory and has a no-op watcher. It is used for built-in routes such as the embedded WebUI assets, not for user-editable route files.

## Provider Methods

```go
func (p *Provider) GetType() provider.Type
func (p *Provider) Activate(parent task.Parent) routing.ProviderActivation
func (p *Provider) ActivationSnapshot() routing.ProviderActivation
func (p *Provider) LoadRoutes(ctx context.Context) error
func (p *Provider) IterRoutes(yield func(string, types.Route) bool)
func (p *Provider) GetRoute(alias string) (types.Route, bool)
func (p *Provider) FindService(project, service string) (types.Route, bool)
```

## Architecture

### Core Components

```mermaid
classDiagram
    class Provider {
        +ProviderImpl
        +t provider.Type
        +routes route.Routes
        +watcher W.Watcher
        +Activate(parent) ProviderActivation
        +LoadRoutes(ctx) error
        +IterRoutes(yield)
    }

    class ProviderImpl {
        <<interface>>
        +String() string
        +ShortName() string
        +IsExplicitOnly() bool
        +loadRoutesImpl(ctx) (route.Routes, error)
        +NewWatcher() W.Watcher
        +Logger() *zerolog.Logger
    }

    class DockerProviderImpl {
        +name string
        +dockerCfg types.DockerProviderConfig
        +ShortName() string
        +loadRoutesImpl(ctx) (route.Routes, error)
    }

    class FileProviderImpl {
        +filename string
        +ShortName() string
        +loadRoutesImpl(ctx) (route.Routes, error)
    }

    class AgentProviderImpl {
        +*agent.AgentConfig
        +docker DockerProviderImpl
        +ShortName() string
        +loadRoutesImpl(ctx) (route.Routes, error)
    }

    Provider --> ProviderImpl : wraps
    ProviderImpl <|-- DockerProviderImpl
    ProviderImpl <|-- FileProviderImpl
    ProviderImpl <|-- AgentProviderImpl
    ProviderImpl <|-- StaticProvider
```

### Provider Types

```mermaid
graph TD
    A[Provider] --> B{Docker}
    A --> C{File}
    A --> D{Agent}

    B --> E[DockerWatcher]
    C --> F[ConfigFileWatcher]
    D --> G[DockerWatcher]

    E --> H[Container Labels]
    F --> I[YAML Files]
    G --> J[Remote Agent]
```

### Route Loading Flow

```mermaid
sequenceDiagram
    participant Main as Application
    participant Provider as Provider
    participant Impl as ProviderImpl
    participant Watcher as Watcher
    participant Routes as Route Registry

    Main->>Provider: LoadRoutes(candidate context)
    Provider->>Impl: loadRoutesImpl(context)
    Impl-->>Provider: Routes
    Provider->>Routes: Validate & Add Routes
    Main->>Provider: Activate()
    Provider->>Routes: Start every desired route
    Provider-->>Main: Structured activation report

    loop Event Loop
        Watcher->>Provider: Container/Config Changed
        Provider->>Provider: Reload Routes
        Provider->>Impl: loadRoutesImpl()
        Provider->>Routes: Update Registry
    end
```

### Docker Provider Features

- Lists all containers and reads their labels
- Supports Docker Compose project/service discovery
- Handles host network mode with port detection
- Supports alias references (`#1`, `#2` for container aliases)
- Explicit-only mode for providers ending with `!`

### File Provider Features

- Reads YAML files from the config directory
- Validates routes on load
- Supports embedded presets

### Agent Provider Features

- Connects to a remote agent via Unix socket or TCP
- Delegates to a Docker provider internally
- Supports the same Docker label-based route discovery

## Configuration Surface

### Docker Provider Labels

```yaml
labels:
  proxy.aliases: app1,app2
  proxy.app1.listen: http://0.0.0.0:8080
  proxy.app1.target: http://app:3000
  proxy.app1.rules: |
    - name: default
      do: pass
```

Route-local middleware bypass overlays use the existing per-route middleware label shape. For example, to add a bypass exception to an entrypoint-level `oidc` middleware for route `app1`:

```yaml
labels:
  proxy.app1.middlewares.oidc.bypass: |
    - path glob("/public/*")
```

If the entrypoint already has `use: oidc`, the route-local bypass is promoted into the effective entrypoint middleware for `app1`. The label above defines a **bypass-only** entry (its only options are `bypass` and an optional `priority`), so the whole bypass is promoted, response-phase rules included, and the route entry is consumed so `oidc` is not evaluated twice. If the entrypoint does not have `oidc`, this remains a normal route-local middleware definition. An entry that also carries other options promotes its request-phase rules only and keeps running at route scope; when its bypass holds response-phase rules (`status`, `resp_header`), no consumption marker is recorded, so its local instance evaluates the complete bypass itself.

### File Provider Configuration

```yaml
# config/routes/myapp.yml
myapp:
  scheme: http
  host: localhost
  port: 8080
  rules: |
    default {
      upstream
    }
```

### Agent Provider Configuration

```yaml
agents:
  remote:
    socket: /run/godoxy-agent.sock
    name: remote-agent
```

## Dependency and Integration Map

| Dependency                       | Purpose                    |
| -------------------------------- | -------------------------- |
| `internal/route`                 | Route types and validation |
| `internal/route/routes`          | Route registry             |
| `internal/docker`                | Docker API integration     |
| `internal/serialization`         | YAML parsing               |
| `internal/watcher`               | Container/config watching  |
| `internal/watcher/events`        | Event queue handling       |
| `agent/pkg/agent`                | Agent configuration        |
| `github.com/yusing/goutils/errs` | Error handling             |

## Observability

### Logs

- **INFO**: Provider start/stop, route count
- **DEBUG**: Route loading details, label parsing
- **ERROR**: Container fetch errors, parse failures

Log context includes: `provider`, `alias`, `route_count`

### Metrics

- `routes_loaded_total` by provider
- `provider_events_total` by type

## Security Considerations

- Docker provider requires socket access
- Agent provider uses Unix socket or TCP with auth
- Route validation prevents SSRF via URL validation
- Container labels are validated before use

## Failure Modes and Recovery

| Failure                   | Behavior                     | Recovery                |
| ------------------------- | ---------------------------- | ----------------------- |
| Docker socket unavailable | Degraded, retries with backoff | Restore Docker access |
| Container not found       | Route excluded with error    | Verify container exists |
| YAML parse error          | Route excluded, error logged | Fix configuration file  |
| Agent connection lost     | Keep known routes, reconnect | Restore agent connectivity |
| Initial Docker/agent watcher error | Degraded, retries with backoff | Automatic on recovery |

## Usage Examples

### Creating a Docker Provider

```go
provider := provider.NewDockerProvider("default", types.DockerProviderConfig{
    URL: "unix:///var/run/docker.sock",
})

if err := provider.LoadRoutes(runtimeContext); err != nil {
    return err
}

activation := provider.Activate(parentTask)
```

## Activation and recovery semantics

`Activate` starts every desired route concurrently. A failed route is cleaned
at the outer route lifecycle boundary; successful siblings remain active. The
report retains original errors and exact desired, attempted, active, and failed
route counts.

The provider watcher starts even after a partial initial route failure or a
load-time infrastructure error so later file/container events can recover the
provider. A dynamic provider with zero routes and no infrastructure error is
ready. A provider with attempted routes and no active route is failed. Provider
task cancellation removes its event queue and all active routes.

A file event matches every route in the file, but routes whose raw definition
did not change keep running: the file provider stores a SHA-256 of each
route's definition (anchors resolved, keys sorted, as canonical JSON) on the
route (`SourceFingerprint`), and the event handler skips routes whose
fingerprint is unchanged. Restarting a route removes it from the entrypoint
until its replacement starts and resets its health state, so this avoids
brief 404s and health flaps on unrelated routes. Inventory keys use the alias
normalized by route validation, including case and surrounding whitespace.
Definitions whose aliases normalize to the same identity are all rejected;
partial file reloads retain the running route while applying valid siblings.
Default-only (`null`) definitions also receive fingerprints. Removed routes,
including excluded routes, leave the inventory so re-adding them starts a new
instance.

Routes with `rule_file`, `ssl_trusted_certificate`, `ssl_certificate`, or
`ssl_certificate_key` are rebuilt on every matching event: their definitions
contain paths rather than the referenced content. This also applies to embedded
rule presets. Saving an unchanged file keeps other routes running; a force
reload still restarts every route. These rules do not add watchers for referenced
files, so reload the route file after changing an external rule or TLS file.

On a partial file-provider reload, valid updates and additions apply, but old
aliases absent from the validated result remain active and errors are still
reported. This also delays genuine deletions until a clean load, which removes
missing aliases; a clean empty map clears all file routes. Docker and agent
partial loads that return valid routes still remove aliases absent from that
result despite sibling errors. Total-load-error retention and retries are
unchanged.

Docker and agent infrastructure failures retry without requiring Docker events or
another config reload. Startup retries back off from 3 seconds to a maximum of
30 seconds. A failed agent is initialized into the owning runtime's agent pool
before its Docker routes and watcher are retried. Its discovered name then appears
in provider logs, route metadata, and provider statistics without a config reload.
Initial container-list failures are retried even when the ping succeeds; later
failed lists retain known-good routes and retry through the same force-reload
handler. Invalid route definitions are not treated as endpoint outages.

An active recovery/event loop with infrastructure errors reports degraded rather
than permanently failed. `Activate` returns the initial attempt; subsequent
`ActivationSnapshot` calls reflect route reloads and watcher recovery. Runtime
statistics use these snapshots, including recovered agent names, without changing
provider registry keys. A failed watcher keeps the provider degraded even if its
routes have recovered.
Cancellation interrupts retries and prevents them from attaching to a new runtime.

All loading and validation receives the owning state context. Agent pools,
Proxmox nodes, MaxMind, notifications, events, entrypoint state, and candidate
defaults are therefore selected from the correct runtime rather than a global
working-state pointer.

### Creating a File Provider

```go
provider, err := provider.NewFileProvider("routes/myapp.yml")
if err != nil {
    return err
}

if err := provider.LoadRoutes(runtimeContext); err != nil {
    log.Warn().Err(err).Msg("file provider loaded with issues")
}
activation := provider.Activate(parentTask)
```

### Iterating Over Routes

```go
for alias, r := range provider.IterRoutes {
    log.Printf("Route: %s -> %s", alias, r.Name())
}
```

### Finding a Service

```go
route, ok := provider.FindService("myproject", "myservice")
if ok {
    log.Printf("Found service: %s", route.Name())
}
```

## Testing Notes

- Docker provider tests use test containers
- File provider tests use temp directories
- Agent provider tests use mock agents
- Integration tests cover event handling
