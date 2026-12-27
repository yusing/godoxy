# internal/entrypoint

The entrypoint package provides the main HTTP entry point for GoDoxy, handling domain-based routing, middleware application, short link matching, access logging, and HTTP server lifecycle management.

## Overview

The entrypoint package implements the primary HTTP handler that receives all incoming requests, manages the lifecycle of HTTP servers, determines the target route based on hostname, applies middleware, and forwards requests to the appropriate route handler.

### Key Features

- Domain-based route lookup with subdomain support
- Leading-label wildcard aliases (`*.domain.com`) with exact-route fast path preserved
- Short link (`go/<alias>` domain) handling
- Middleware chain application
- Route-specific promotion of middleware overlays into matching entrypoint middleware
- Access logging for all requests
- Configurable not-found handling
- Per-domain route resolution
- HTTP server management (HTTP/HTTPS)
- Shared HTTPS listener support for TCP routes selected by TLS SNI
- Route pool abstractions via `internal/routing` `PoolLike` and `RWPoolLike` interfaces

### Primary Consumers

- **HTTP servers**: Per-listen-addr servers dispatch requests to routes
- **Route providers**: Register routes via [`StartAddRoute`](internal/entrypoint/routes.go:48)
- **Configuration layer**: Validates and applies middleware/access-logging config
- **Stream routes on HTTPS**: Register shared-listener TCP routes through the SNI router when `SNI_ROUTING_FOR_TCP_ROUTES` is enabled

### Non-goals

- Does not implement route discovery (delegates to providers)
- Does not handle TLS certificate management (delegates to autocert)
- Does not implement health checks (delegates to `internal/health/monitor`)
- Does not implement standalone TCP/UDP stream proxying (delegates stream transport to `internal/route/stream`; only shared-HTTPS TCP SNI demultiplexing lives here)

### Stability

Internal package with stable core interfaces. The `internal/routing.Entrypoint` interface is the public contract.

## Public API

### Entrypoint Interface

```go
type Entrypoint interface {
    // Server capabilities
    ProxyProtocolPolicy() (server.ProxyProtocolPolicy, error)
    DisablePoolsLog(v bool)

    // Route registry access
    GetRoute(alias string) (routing.Route, bool)
    StartAddRoute(r routing.Route) error
    IterRoutes(yield func(r routing.Route) bool)
    NumRoutes() int
    PublicURLs(r routing.Route) []string
    RoutesByProvider() map[string][]routing.Route

    // Route pool accessors
    HTTPRoutes() routing.PoolLike[routing.HTTPRoute]
    StreamRoutes() routing.PoolLike[routing.StreamRoute]
    ExcludedRoutes() routing.RWPoolLike[routing.Route]

    // Health info queries
    GetHealthInfo() map[string]types.HealthInfo
    GetHealthInfoWithoutDetail() map[string]types.HealthInfoWithoutDetail
    GetHealthInfoSimple() map[string]types.HealthStatus

    // Configuration
    SetFindRouteDomains(domains []string)
    SetMiddlewares(mws []map[string]any) error
    SetNotFoundRules(rules rules.Rules)
    SetAccessLogger(parent task.Parent, cfg *accesslog.RequestLoggerConfig) error

    // Context integration
    ShortLinkMatcher() *ShortLinkMatcher
}
```

### Pool Interfaces

```go
type PoolLike[Route types.Route] interface {
    Get(alias string) (Route, bool)
    Iter(yield func(alias string, r Route) bool)
    Size() int
}

type RWPoolLike[Route types.Route] interface {
    PoolLike[Route]
    Add(r Route)
    Del(r Route)
}
```

### Configuration

```go
type Config struct {
    SupportProxyProtocol bool                     `json:"support_proxy_protocol"` // deprecated
    ProxyProtocol        *server.ProxyProtocolConfig `json:"proxy_protocol,omitempty"`
    InboundMTLSProfile   string                   `json:"inbound_mtls_profile,omitempty"`
    StrictSNI            bool                     `json:"strict_sni,omitempty"`
    Rules                struct {
        NotFound rules.Rules                     `json:"not_found"`
    }                                               `json:"rules"`
    Middlewares          []map[string]any          `json:"middlewares"`
    AccessLog            *accesslog.RequestLoggerConfig `json:"access_log" validate:"omitempty"`
}
```

Opaque request targets receive HTTP 400 before route lookup or middleware
execution. Their forwarding target is not the path evaluated by rules.
Ordinary absolute URLs are still accepted.

### Entrypoint middleware bypass overlays

For HTTP routes, the entrypoint can compile a route-specific effective middleware chain when a route contributes a local middleware entry whose name matches an existing entrypoint middleware and whose options include `bypass`.

Behavior is intentionally narrow:

- only `bypass` is promoted in v1, and promotion is **append-only**: promoted
  rules are qualified as `route <alias> & <rule>` and appended after the
  entrypoint middleware's own bypass rules
- the entrypoint middleware must already exist
- a **bypass-only** route entry (its only options are `bypass` and an optional
  `priority`) is promoted as a whole, response-phase rules (`status`,
  `resp_header`) included, and its route-local instance is consumed so the same
  middleware is not evaluated twice. The entrypoint instance keeps its own
  configuration and evaluates the promoted rules in both phases
- an entry with additional options promotes its request-phase rules only and keeps
  running at route scope. When it also holds response-phase rules, no consumption
  marker is recorded, so its route-local instance evaluates the complete bypass
  itself; when every rule is request-phase, the promoted rules are marked as
  consumed and its route-local instance no longer evaluates that bypass
- an empty bypass promotes and consumes nothing
- when no entrypoint middleware matches the route entry name, route-local behavior
  stays unchanged

Example:

```yaml
entrypoint:
  middlewares:
    - use: oidc

routes:
  app:
    middlewares:
      oidc:
        bypass:
          - path glob("/public/*")
```

This behaves as if the entrypoint middleware for that route had:

```yaml
entrypoint:
  middlewares:
    - use: oidc
      bypass:
        - route app & path glob("/public/*")
```

Pre-existing entrypoint bypass rules remain active; route bypass rules are added on top.

The compiled overlay is cached per route key. A returned overlay always carries a
rebuilt entrypoint chain, so that route runs its own middleware instances and
stateful middleware (for example `rate_limit`) gets an independent instance instead
of sharing the entrypoint's. Routes without an overlay keep serving the entrypoint's
shared chain and its state.

### Shared HTTPS TCP SNI routing

TCP stream routes whose listen URL resolves to the configured shared HTTPS address are handled by `sniRouter` instead of creating their own TCP listener. This lets HTTP/HTTPS routes and selected TCP passthrough routes share one socket. The router is created with each `Entrypoint` and is cancelled with the entrypoint task.

Registration flow:

1. `StartAddRoute` detects stream routes with `asSNIRoute`.
2. `sniRouter.AddRoute` requires the stream to implement `nettypes.ConnProxy`, because the router hands it an already-accepted connection.
3. If the route requests `tls_termination`, registration requires an active autocert provider.
4. The route is stored in a per-listener atomic route table keyed by normalized route key.

HTTPS startup checks that a certificate is available before acquiring a listener.
Listener acquisition and route registration are serialized: if startup later fails,
only a newly created listener is closed. Existing TCP SNI passthrough listeners remain
registered and keep serving their routes.

Runtime behavior is optimized for the common no-stream-route case:

- Before any SNI TCP route is registered for a listener, `sniListener.Accept` delegates directly to the underlying `net.Listener.Accept`. Normal HTTPS routes therefore avoid ClientHello sniffing, queueing, goroutine handoff, and eventfd wakeups.
- On the first SNI TCP route, the listener flips to sniffing mode once and starts an accept loop. New raw TCP connections are inspected for TLS ClientHello SNI.
- A matching SNI route receives the original connection through `ConnProxy`; when `tls_termination` is enabled, GoDoxy completes the server-side TLS handshake first and passes plaintext upstream.
- Non-matching connections are replayed to the HTTPS server through an unbounded lock-free MPSC queue. The queue uses atomic linked nodes and an `eventfd` wake path for the blocking `Accept` side; it intentionally has no default capacity bound.

`InboundMTLSProfile` references a named root-level inbound mTLS profile and enables Go's built-in client-certificate verification (`tls.RequireAndVerifyClientCert`) for all HTTPS traffic on the entrypoint.

- When configured, route-level inbound mTLS overrides are not supported.
- Without a global profile, route-level inbound mTLS may still select profiles by TLS SNI.
- For a route that enforces client certificates, the route matched from the HTTP `Host` and the route matched from TLS SNI must be the same route (compared by route identity/key after `FindRoute`). That resolution is the entrypoint's route table, not DNS or any external name resolution.
- Cleartext HTTP requests (`req.TLS == nil`) are rejected with `421 Misdirected Request` whenever either a global `inbound_mtls_profile` or a route-level `inbound_mtls_profile` applies.

### Strict SNI

Without strict SNI or per-route inbound mTLS enforcement, HTTPS requests are routed by the `Host` header alone, whatever TLS SNI the client sent. A client that opens TLS to the bare IP (no SNI) or with another name's SNI can still reach those routes by setting `Host`. Routes enforcing per-route inbound mTLS already require matching Host and SNI route identities.

`strict_sni: true` makes the entrypoint reject such HTTPS requests with `421 Misdirected Request`:

- the request has no TLS SNI, or
- `Host` and SNI resolve to different routes (compared by route identity after `FindRoute`).

Both names use the same case-insensitive route lookup as ordinary requests, including exact-route precedence over wildcard routes. Different names that select the same route are accepted. A `Host` that matches no route passes when SNI matches no route either, so unknown hosts still get the normal not-found handling. Plain HTTP requests are not checked. The check runs before per-route mTLS resolution and also applies with a global `inbound_mtls_profile`.

```yaml
entrypoint:
  strict_sni: true
```

Compatibility notes:

- Browsers reuse HTTP/2 connections across names covered by one certificate (for example a wildcard). A request for a different route on such a connection gets 421, and browsers retry it on a new connection (RFC 9113 section 9.1.2).
- A reverse proxy or tunnel in front of GoDoxy must send SNI matching `Host`. For cloudflared pointing at `https://localhost`, set `originRequest.matchSNItoHost: true` (or `originServerName` per ingress rule); otherwise it sends `localhost` and every request gets 421.
- Health checks or scripts that connect by IP over HTTPS need SNI set to the route's hostname.

### Explain

`Entrypoint.Explain(ExplainRequest)` dry-runs a hypothetical request and
reports how it would be handled, without reaching the upstream. It backs
`GET /api/v1/route/explain`.

1. ACL: the peer IP is checked with `acl.Explainer.ExplainIP` (no logging,
   notification or caching).
2. Select a listener with the requested scheme and authority port (80 for
   HTTP or 443 for HTTPS when omitted), then use the same `resolveRequestRoute`
   as live traffic. An exact authority bind takes precedence over the default.
   For literal IP authorities, a listener bound to another IP is inapplicable.
   Hostname authorities or binds alone do not identify the connection destination:
   selection assumes the configured default or a wildcard bind at that scheme
   and port when no exact bind exists, and notes that assumption.
   No DNS lookup or route search is used to choose a listener.
3. Entrypoint middlewares, with the route's promoted bypass overlay, then the
   route's compiled middlewares (`CompiledMiddleware()` on reverse proxy and
   file server routes), via `middleware.Middleware.Explain`. Consumed-overlay
   context is attached after entrypoint request mutations.

The probe starts with an origin-form URL, like a normal server request:
`$req_url` contains the path and query, while authority remains in `Host`
and HTTPS is represented by TLS state.

`middleware.Middleware.Explain` evaluates request-only behavior without external
side effects: `real_ip`, `cloudflare_real_ip`, `cidr_whitelist`, `redirect_http`,
`set_x_forwarded`, `hide_x_forwarded`, and `modify_request`. Cloudflare IP
resolution uses cached or bundled ranges without starting a refresh.

Auth, CrowdSec, rate limiting and captcha are reported as `not_evaluated`,
after checking request bypass rules. Evaluation stops there with `conditional`:
their unknown effects could change later checks, so subsequent middleware
outcomes are not guessed. Response-only modifiers are listed as `not_evaluated`,
and their presence also makes an otherwise passing result `conditional`.
Their response-dependent bypass rules are not evaluated.

Load-balancer backend selection, backend middleware and TLS client-certificate
verification are not modeled and produce `conditional` results. HTTPS assumes
SNI matches the supplied Host. Route rules, short links and not-found rules are
not evaluated; notes identify the applicable limitation even on early middleware
denials. `allowed` means only that the evaluated phases passed, not that the
backend or route rules will accept the request.

All input is validated before ACL evaluation. Invalid input returns
`ErrInvalidExplainRequest`; internal route/profile/overlay failures propagate to
the API as errors. The probe uses a fresh context, emits no blocked events,
access logs or notifications, and consumes no limiter state.

### Inbound mTLS profiles

Root config provides reusable named inbound mTLS profiles via `config.Config.InboundMTLSProfiles`. Each profile is a [`types.InboundMTLSProfile`](internal/types/inbound_mtls.go): optional system trust roots plus zero or more PEM CA certificate files on disk (`ca_files`). `SetInboundMTLSProfiles` compiles those profiles into certificate pools, and the TLS server sets `ClientCAs` from the selected pool.

PEM content is not embedded in YAML: list file paths under `ca_files`; each file should contain one or more PEM-encoded CA certificates.

```yaml
inbound_mtls_profiles:
  corp-clients:
    use_system_cas: false
    ca_files:
      - /etc/godoxy/mtls/corp-root-ca.pem
      - /etc/godoxy/mtls/corp-issuing-ca.pem
  corp-plus-extra:
    use_system_cas: true
    ca_files:
      - /etc/godoxy/mtls/private-intermediate.pem
```

Apply one profile to **all** HTTPS listeners by naming it on the entrypoint:

```yaml
entrypoint:
  inbound_mtls_profile: corp-clients
```

#### Security considerations

- **Client certificates and chain verification** — The server requires a client certificate and verifies it with Go's TLS stack. The chain must build to one of the CAs in the selected pool (custom PEMs from `ca_files`, and optionally the OS trust store when `use_system_cas` is true). Leaf validity (time, EKU, and related checks) follows standard Go behavior for client-auth verification.
- **CA management and rotation** — CA material is read from the filesystem when profiles are compiled during config load / entrypoint setup. Updating trust for a running process requires a config reload or restart so the new PEM files are read.
- **CRL / OCSP revocation** — Go's standard inbound mTLS verification does not perform CRL or OCSP checks for client certificates, and GoDoxy does not add a custom revocation layer.
- **Misconfigured trust pools** — A pool that is too broad (for example `use_system_cas: true` with few constraints) can trust far more clients than intended. A pool that omits required intermediates can reject otherwise valid clients.

#### Failure modes

- **Invalid or unreadable CA material** — Missing files, non-PEM content, or PEM that does not parse as CA certificates cause profile compilation to fail. `SetInboundMTLSProfiles` returns collected per-profile errors.
- **Missing profile referenced by entrypoint** — If `entrypoint.inbound_mtls_profile` names a profile that is not present in `inbound_mtls_profiles`, initialization returns `entrypoint inbound mTLS profile "<name>" not found`.
- **Client certificate validation failures** — Clients that omit a cert, present a cert that does not chain to the configured pool, or fail other TLS checks see a failed TLS handshake before HTTP handling starts.

### Context Functions

```go
func SetCtx(ctx interface{ SetValue(any, any) }, ep Entrypoint)
func FromCtx(ctx context.Context) Entrypoint
```

## Architecture

### Core Components

```mermaid
classDiagram
    class Entrypoint {
        +task *task.new_task
        +cfg *Config
        +middleware *middleware.Middleware
        +notFoundHandler http.Handler
        +accessLogger AccessLogger
        +findRouteFunc findRouteFunc
        +shortLinkMatcher *ShortLinkMatcher
        +streamRoutes *pool.Pool\[types.StreamRoute\]
        +excludedRoutes *pool.Pool\[types.Route\]
        +servers *xsync.Map\[string, *httpServer\]
        +sni *sniRouter
        +ProxyProtocolPolicy() (server.ProxyProtocolPolicy, error)
        +StartAddRoute(r) error
        +IterRoutes(yield)
        +HTTPRoutes() PoolLike
    }

    class httpServer {
        +routes *pool.Pool\[types.HTTPRoute\]
        +ServeHTTP(w, r)
        +AddRoute(route)
        +DelRoute(route)
        +FindRoute(s) types.HTTPRoute
    }

    class PoolLike {
        <<interface>>
        +Get(alias) (Route, bool)
        +Iter(yield) bool
        +Size() int
    }

    class RWPoolLike {
        <<interface>>
        +PoolLike
        +Add(r Route)
        +Del(r Route)
    }

    class ShortLinkMatcher {
        +fqdnRoutes *xsync.Map\[string, string\]
        +subdomainRoutes *xsync.Map\[string, emptyStruct\]
        +ServeHTTP(w, r)
        +AddRoute(alias)
        +DelRoute(alias)
        +SetDefaultDomainSuffix(suffix)
    }

    class sniRouter {
        +listeners *xsync.Map\[string, *sniListener\]
        +Listen(addr) net.Listener
        +AddRoute(route) error
        +DelRoute(route)
    }

    class sniListener {
        +routes atomic.Pointer
        +sniffing atomic.Bool
        +queue sniConnQueue
        +Accept() net.Conn
    }

    Entrypoint --> httpServer : manages
    Entrypoint --> ShortLinkMatcher : owns
    Entrypoint --> sniRouter : owns
    sniRouter --> sniListener : per HTTPS addr
    Entrypoint --> PoolLike : HTTPRoutes()
    Entrypoint --> RWPoolLike : ExcludedRoutes()
    httpServer --> PoolLike : routes pool
```

### Request Processing Pipeline

```mermaid
flowchart TD
    A[HTTP Request] --> B[Find Route by Host]
    B --> C{Route Found?}
    C -->|Yes| D{Middleware?}
    C -->|No| E{Short Link?}
    E -->|Yes| F[Short Link Handler]
    E -->|No| G{Not Found Handler?}
    G -->|Yes| H[Not Found Handler]
    G -->|No| I[Serve 404]

    D -->|Yes| J[Apply Middleware Chain]
    D -->|No| K[Direct Route Handler]
    J --> K

    K --> L[Route ServeHTTP]
    L --> M[Response]

    F --> M
    H --> N[404 Response]
    I --> N
```

### Shared HTTPS SNI TCP Flow

```mermaid
sequenceDiagram
    participant Client
    participant Listener as sniListener
    participant Router as sniRouter
    participant HTTPS as HTTPS http.Server
    participant TCP as Stream ConnProxy

    alt No SNI TCP routes registered
        HTTPS->>Listener: Accept()
        Listener->>Listener: raw Listener.Accept()
        Listener-->>HTTPS: net.Conn
    else SNI TCP routes active
        Client->>Router: TCP connect + TLS ClientHello
        Router->>Router: read/replay ClientHello SNI
        alt SNI matches TCP route
            Router->>TCP: ProxyConn(replayConn or terminated plaintext conn)
        else No SNI match / not TLS
            Router->>Listener: enqueue replayConn
            HTTPS->>Listener: Accept()
            Listener-->>HTTPS: replayConn
        end
    end
```

### Server Lifecycle

```mermaid
stateDiagram-v2
    [*] --> Empty: NewEntrypoint()

    Empty --> Listening: StartAddRoute()
    Listening --> Listening: StartAddRoute()
    Listening --> Listening: delHTTPRoute()
    Listening --> [*]: Cancel()

    Listening --> AddingServer: addHTTPRoute()
    AddingServer --> Listening: Server starts

    note right of Listening
        servers map: addr -> httpServer
        For HTTPS, routes are added to ProxyHTTPSAddr
        Default routes added to both HTTP and HTTPS
        TCP routes on the shared HTTPS addr activate sniRouter sniffing
    end note
```

## Data Flow

```mermaid
sequenceDiagram
    participant Client
    participant httpServer
    participant Entrypoint
    participant Middleware
    participant Route

    Client->>httpServer: GET /path
    httpServer->>Entrypoint: FindRoute(host)

    alt Route Found
        Entrypoint-->>httpServer: HTTPRoute
        httpServer->>Middleware: ServeHTTP(routeHandler)
        alt Has Middleware
            Middleware->>Middleware: Process Chain
        end
        Middleware->>Route: Forward Request
        Route-->>Middleware: Response
        Middleware-->>httpServer: Response
    else Short Link (go.example.com/alias)
        httpServer->>ShortLinkMatcher: Match short code
        ShortLinkMatcher-->>httpServer: Redirect
    else Not Found
        httpServer->>NotFoundHandler: Serve 404
        NotFoundHandler-->>httpServer: 404 Page
    end

    httpServer-->>Client: Response
```

## Route Registry

Routes are managed per-entrypoint:

`PublicURLs` derives public HTTP links using the entrypoint's match domains and
the same listener addresses used to register HTTP routes. Route API responses
use this policy. See the
[API URL contract](../api/v1/README.md#public-route-urls).

```go
// Adding a route (main entry point for providers)
if err := ep.StartAddRoute(route); err != nil {
    return err
}

// Iterating all routes including excluded
ep.IterRoutes(func(r types.Route) bool {
    log.Info().Str("alias", r.Name()).Msg("route")
    return true // continue iteration
})

// Querying by alias
route, ok := ep.GetRoute("myapp")

// Grouping by provider
byProvider := ep.RoutesByProvider()
```

## Configuration Surface

### Config Source

Environment variables and YAML config file:

```yaml
entrypoint:
  proxy_protocol:
    mode: required
    trusted_proxies:
      - 172.18.0.10
      - 10.0.0.0/8
  middlewares:
    - rate_limit:
        requests_per_second: 100
  rules:
    not_found:
      # not-found rules configuration
  access_log:
    path: /var/log/godoxy/access.log
```

### Environment Variables

`proxy_protocol.mode` controls PROXY protocol handling on the web entrypoint
and TCP route listeners. `required` accepts only listed proxies and requires a
valid PROXY header. `mixed` also permits unlisted direct clients, which bypass
PROXY parsing. `disabled` disables parsing and ignores `trusted_proxies`.
Enabled modes require at least one trusted IP address or
CIDR range.

The legacy `support_proxy_protocol: true` setting remains compatible: PROXY
headers are optional and accepted from any peer. It is deprecated because an
untrusted client can supply a forged source address. Configure at least one
`proxy_protocol.trusted_proxies` entry with mode `required` or `mixed`, then
remove the legacy setting.

## Dependency and Integration Map

| Dependency                         | Purpose                     |
| ---------------------------------- | --------------------------- |
| `internal/route`                   | Route types and handlers    |
| `internal/route/rules`             | Not-found rules processing  |
| `internal/logging/accesslog`       | Request logging             |
| `internal/net/gphttp/middleware`   | Middleware chain            |
| `internal/types`                   | Route and health types      |
| `github.com/puzpuzpuz/xsync/v4`    | Concurrent server/listener maps |
| `github.com/yusing/goutils/pool`   | Route pool implementations  |
| `github.com/yusing/goutils/task`   | Lifecycle management        |
| `github.com/yusing/goutils/server` | HTTP/HTTPS server lifecycle |
| `golang.org/x/sys/unix`            | `eventfd`/poll wake path for SNI fallback queue |

## Observability

### Logs

| Level   | Context               | Description             |
| ------- | --------------------- | ----------------------- |
| `DEBUG` | `route`, `listen_url` | Route addition/removal  |
| `DEBUG` | `addr`, `proto`       | Server lifecycle        |
| `ERROR` | `route`, `listen_url` | Server startup failures |

### Metrics

Route metrics exposed via [`GetHealthInfo`](internal/entrypoint/query.go:10) methods:

```go
// Health info for all routes
healthMap := ep.GetHealthInfo()
// {
//   "myapp": {Status: "healthy", Uptime: 3600, Latency: 5ms},
//   "excluded-route": {Status: "unknown", Detail: "n/a"},
// }
```

## Security Considerations

- Route lookup is read-only from route pools
- Middleware chain is applied per-request
- Proxy protocol support must be explicitly enabled
- Access logger captures request metadata before processing
- Short link matching is limited to configured domains
- Shared HTTPS TCP routes are selected only from TLS ClientHello SNI and normalized through the same route-key matching rules as HTTP host lookup
- TLS termination for TCP SNI routes requires autocert and is rejected during route registration if no provider is available

## Failure Modes and Recovery

| Failure               | Behavior                        | Recovery                     |
| --------------------- | ------------------------------- | ---------------------------- |
| Server bind fails     | Error returned, route not added | Fix port/address conflict    |
| Route start fails     | Route excluded, error logged    | Fix route configuration      |
| Middleware load fails | SetMiddlewares returns error    | Fix middleware configuration |
| SNI route registration fails | Route not added to shared HTTPS listener | Ensure stream implements `ConnProxy`; configure autocert for TLS termination |
| SNI fallback consumer stalls | Unbounded queue may grow until HTTPS accepts or listener closes | Fix HTTPS server/backpressure source |
| Context cancelled     | All servers stopped gracefully  | Restart entrypoint           |

## Usage Examples

### Basic Setup

```go
ep := entrypoint.NewEntrypoint(parent, &entrypoint.Config{
    ProxyProtocol: &server.ProxyProtocolConfig{
        Mode:           server.ProxyProtocolModeRequired,
        TrustedProxies: []string{"172.18.0.10", "10.0.0.0/8"},
    },
})

// Configure domain matching
ep.SetFindRouteDomains([]string{".example.com", "example.com"})

// Configure middleware
err := ep.SetMiddlewares([]map[string]any{
    {"rate_limit": map[string]any{"requests_per_second": 100}},
})
if err != nil {
    return err
}

// Configure access logging
err = ep.SetAccessLogger(parent, &accesslog.RequestLoggerConfig{
    Path: "/var/log/godoxy/access.log",
})
if err != nil {
    return err
}
```

### Route Querying

```go
// Iterate all routes including excluded
ep.IterRoutes(func(r types.Route) bool {
    log.Info().
        Str("alias", r.Name()).
        Str("provider", r.ProviderName()).
        Bool("excluded", r.ShouldExclude()).
        Msg("route")
    return true // continue iteration
})

// Get health info for all routes
healthMap := ep.GetHealthInfoSimple()
for alias, status := range healthMap {
    log.Info().Str("alias", alias).Str("status", string(status)).Msg("health")
}
```

### Route Addition

Routes are typically added by providers via `StartAddRoute`:

```go
// StartAddRoute handles route registration and server creation
if err := ep.StartAddRoute(route); err != nil {
    return err
}
```

### Context Integration

Routes can access the entrypoint from request context:

```go
// Set entrypoint in context (typically during initialization)
entrypoint.SetCtx(task, ep)

// Get entrypoint from context
if ep := entrypoint.FromCtx(r.Context()); ep != nil {
    route, ok := ep.GetRoute("alias")
}
```

## Testing Notes

- Benchmark tests in [`entrypoint_benchmark_test.go`](internal/entrypoint/entrypoint_benchmark_test.go) and SNI router benchmark files (`sni_passthrough*_benchmark_test.go`)
- Integration tests in [`entrypoint_test.go`](internal/entrypoint/entrypoint_test.go)
- Mock route pools for unit testing
- Short link tests in [`shortlink_test.go`](internal/entrypoint/shortlink_test.go)
- SNI passthrough tests in `sni_passthrough_test.go` and fast-path coverage in `sni_passthrough_fastpath_test.go`
