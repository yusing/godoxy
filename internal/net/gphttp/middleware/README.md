# internal/net/gphttp/middleware

HTTP middleware framework providing request/response processing, middleware chaining, and composition from YAML files.

## Overview

This package implements a flexible HTTP middleware system for GoDoxy. Middleware can modify requests before they reach the backend and modify responses before they return to the client. The system supports:

- **Request Modifiers**: Process requests before forwarding
- **Response Modifiers**: Modify responses before returning to client
- **Middleware Chaining**: Compose multiple middleware in priority order
- **YAML Composition**: Define middleware chains in configuration files
- **Bypass Rules**: Skip middleware based on request properties
- **Entrypoint Overlay Promotion**: Promote route-local middleware entries with `bypass` into matching entrypoint middleware for HTTP routes, consuming bypass-only route entries when their whole bypass moves into that chain (entries with additional options stay route-local)
- **Template Composition**: Nested variable expressions in request and response header values
- **Dynamic Loading**: Load middleware definitions from files at runtime

Response body rewriting is only applied to unencoded content. Known-size text-like responses (for example `text/*`, JSON, YAML, XML) are eligible, and HTML/XHTML responses may also be rewritten when their size is unknown or chunked, provided they stay within the rewrite buffer limit. Response status and headers can always be modified.

Request-variable substitution reads request fields from the active outbound request. Upstream variables such as `$upstream_host` and `$upstream_url` resolve from the current route context, which is normally attached by the route / reverse-proxy layer before middleware executes.

Template substitution is a single pass over the value, and a function argument may itself be a variable expression, for example `$url_path($resp_header(Location))`. In addition to `$arg`, `$header` and `$resp_header`, the middleware engine provides `$url_path`, `$url_request_uri`, `$url_host` and `$url_scheme`. Constructs that cannot be resolved are kept verbatim.

`$resp_header` reads the upstream response, so it is a response-phase variable: a value that uses it can only be applied by response middleware such as `modify_response` (`set_headers`, `add_headers`). A request-phase value that contains `$resp_header` cannot resolve it and keeps the expression verbatim, so the composition above belongs in a response middleware entry:

```yaml
- use: response
  set_headers:
    Location: $url_path($resp_header(Location))
```

A literal `$` in a URL target that would otherwise start a variable is written `%24` (`/store/%24price`): substitution leaves it untouched, and the URL decodes it to `$`.

## Architecture

```mermaid
graph TD
    A[HTTP Request] --> B[Middleware Chain]

    subgraph Chain [Middleware Pipeline]
        direction LR
        B1[RedirectHTTP] --> B2[RealIP]
        B2 --> B3[RateLimit]
        B3 --> B4[OIDC]
        B4 --> B5[CustomErrorPage]
    end

    Chain --> C[Backend Handler]
    C --> D[Response Modifier]

    subgraph ResponseChain [Response Pipeline]
        direction LR
        D1[CustomErrorPage] --> D2[ModifyResponse]
        D2 --> D3[ModifyHTML]
    end

    ResponseChain --> E[HTTP Response]
```

## Middleware Flow

```mermaid
sequenceDiagram
    participant C as Client
    participant M as Middleware Chain
    participant B as Backend
    participant R as Response Chain
    participant C2 as Client

    C->>M: HTTP Request
    M->>M: before() - RequestModifier
    M->>M: Check Bypass Rules
    M->>M: Sort by Priority

    par Request Modifiers
        M->>M: Middleware 1 (before)
        M->>M: Middleware 2 (before)
    end

    M->>B: Forward Request

    B-->>M: HTTP Response

    par Response Modifiers
        M->>R: ResponseModifier 1
        M->>R: ResponseModifier 2
    end

    R-->>C2: Modified Response
```

## Core Components

### Middleware

```go
type Middleware struct {
    name      string
    construct ImplNewFunc
    impl      any
    commonOptions
}

type commonOptions struct {
    Priority int    `json:"priority"` // Default: 0, the highest
    Bypass   Bypass `json:"bypass"`
}
```

**Interfaces:**

```go
// RequestModifier - modify or filter requests
type RequestModifier interface {
    before(w http.ResponseWriter, r *http.Request) (proceed bool)
}

// ResponseModifier - modify responses
type ResponseModifier interface {
    modifyResponse(r *http.Response) error
}

// MiddlewareWithSetup - one-time setup after construction
type MiddlewareWithSetup interface {
    setup()
}

// MiddlewareFinalizer - finalize after options applied
type MiddlewareFinalizer interface {
    finalize()
}

// MiddlewareFinalizerWithError - finalize with error handling
type MiddlewareFinalizerWithError interface {
    finalize() error
}
```

### Middleware Chain

```go
type middlewareChain struct {
    beforess  []RequestModifier
    modResps []ResponseModifier
}

func NewMiddlewareChain(name string, chain []*Middleware) *Middleware
```

### Bypass Rules

```go
type Bypass []rules.BypassRule

// ShouldBypass checks if request should skip middleware
func (b Bypass) ShouldBypass(w http.ResponseWriter, r *http.Request) bool
```

For HTTP routes, any route-local middleware entry that sets `bypass` and matches an existing entrypoint middleware name contributes an overlay: its bypass rules are promoted into the effective entrypoint middleware for that route.

Semantics:

A `host` predicate can exempt requests only for lowercase hostnames without
an explicit port or trailing dot. This applies to negated checks too.
Other conditions can independently grant an exemption.

A path predicate can exempt a request only if its decoded path is already
canonical. Dot segments, repeated slashes, semicolons, backslashes and
percent-encoded dots or slashes prevent a match, even for negated checks.
Upstreams may interpret those paths differently. A single trailing slash
and encoded spaces are allowed. Other conditions can still independently
grant an exemption. Ordinary routing rules and forwarding are unchanged.

Only the bypass portion is promoted. Promotion is append-only: promoted rules are qualified as `route <alias> & <rule>` and appended after the entrypoint middleware's own bypass rules. A **bypass-only** entry is one whose only options are `bypass` and an optional `priority`. Each route entry ends in one of two branches:

- **Bypass-only entry**: the whole bypass is promoted, response-phase rules (`status`, `resp_header`) included, and the route-local instance is consumed so the middleware is not evaluated twice. The entrypoint instance keeps its own configuration (for example its `allow` list) and evaluates the promoted rules in both phases.
- **Entry with additional options**: only its request-phase rules are promoted, because its route-local instance keeps running at route scope. When the bypass also holds response-phase rules, no consumption marker is recorded: the route-local instance still evaluates the complete bypass itself, so those rules keep working. When every rule is request-phase, the promoted rules are marked as consumed and the route-local instance no longer evaluates that bypass.

An empty bypass promotes and consumes nothing. With no matching entrypoint middleware, route-local middleware behavior is unchanged.

An overlay is compiled once per route key and cached. A returned overlay always carries the rebuilt entrypoint chain, so the route runs its own middleware instances: stateful middleware such as `rate_limit` does not share its limiter or quota with the entrypoint chain or with other routes. Routes without an overlay keep serving the entrypoint's shared chain and its state.

`allow` (CIDRWhitelist) and `from` (RealIP) entries are address sources: a CIDR, a bare IP (a single host: /32 for IPv4, /128 for IPv6), or `host:<name>`, which matches the hostname's current A/AAAA addresses and follows DNS changes without a reload (see `internal/net/hostaddr`), or `set:<name>`, a named list from the root config's `address_sets` (see `internal/config`). Bypass rules accept the same forms in `remote`.

```yaml
- use: cidr_whitelist
  allow:
    - 10.0.0.0/8
    - host:home.dyndns.example
    - set:office
```

`CIDRWhitelist` accepts an omitted or empty `allow` list and denies every request that does not match a bypass rule. A bypass-only route entry can therefore promote its rules without duplicating the entrypoint's allowed CIDRs. When no matching entrypoint middleware exists, the route entry allows only requests matching its own bypass rules. A bypass-only route entry is promoted as a whole, response-phase rules included, so such an entry no longer needs a second option to keep them; only an entry with additional options leaves response-phase rules at route scope.

#### Enforced paths

A middleware may reserve paths that bypass rules cannot skip, because the middleware's own flow depends on serving them. `oidc` reserves exactly `/auth/callback` and `/auth/logout`, the two paths the login flow owns on every protected host. Every other path under `/auth/` follows normal bypass evaluation, so a route can expose its backend's own `/auth/*` endpoints.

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

Effective behavior for route `app` is equivalent to:

```yaml
entrypoint:
  middlewares:
    - use: oidc
      bypass:
        - route app & path glob("/public/*")
```

## Available Middleware

| Name                            | Type     | Description                                |
| ------------------------------- | -------- | ------------------------------------------ |
| `redirecthttp`                  | Request  | Redirect HTTP to HTTPS                     |
| `oidc`                          | Request  | OIDC authentication; optional standalone issuer, credentials, scopes, and allow lists |
| `forwardauth`                   | Request  | Forward authentication to external service |
| `modifyrequest` / `request`     | Request  | Modify request headers and path            |
| `modifyresponse` / `response`   | Response | Modify response headers                    |
| `setxforwarded`                 | Request  | Set X-Forwarded headers                    |
| `hidexforwarded`                | Request  | Remove X-Forwarded headers                 |
| `modifyhtml`                    | Response | Inject HTML into responses                 |
| `themed`                        | Response | Apply theming to HTML                      |
| `errorpage` / `customerrorpage` | Response | Serve custom error pages                   |
| `realip`                        | Request  | Extract real client IP from headers        |
| `cloudflarerealip`              | Request  | Cloudflare-specific real IP extraction     |
| `cidrwhitelist`                 | Request  | Allow only specific IP ranges              |
| `ratelimit`                     | Request  | Rate limiting by IP                        |
| `hcaptcha`                      | Request  | hCAPTCHA verification                      |

## Usage Examples

### Creating a Middleware

```go
import "github.com/yusing/godoxy/internal/net/gphttp/middleware"

type myMiddleware struct {
    SomeOption string `json:"some_option"`
}

func (m *myMiddleware) before(w http.ResponseWriter, r *http.Request) bool {
    // Process request
    r.Header.Set("X-Custom", m.SomeOption)
    return true // false would block the request
}

var MyMiddleware = middleware.NewMiddleware[myMiddleware]()
```

### Building Middleware from Map

```go
middlewaresMap := map[string]middleware.OptionsRaw{
    "realip": {
        "priority": 5,
        "header":   "X-Real-IP",
        "from":     []string{"10.0.0.0/8"},
    },
    "ratelimit": {
        "priority": 10,
        "average":  10,
        "burst":    20,
    },
}

mid, err := middleware.BuildMiddlewareFromMap("my-chain", middlewaresMap)
if err != nil {
    log.Fatal(err)
}
```

### YAML Composition

```yaml
# config/middlewares/my-chain.yml
- use: realip
  header: X-Real-IP
  from:
    - 10.0.0.0/8
    - 172.16.0.0/12
  bypass:
    - path glob("/public/*")

- use: ratelimit
  average: 100
  burst: 200

- use: oidc
  issuer_url: https://auth.example.com/application/o/app-b/
  allowed_users:
    - user@example.com
  scopes:
    - openid
    - profile
    - email
    - groups
```

```go
// Load from file
eb := &gperr.Builder{}
middlewares := middleware.BuildMiddlewaresFromComposeFile(
    "config/middlewares/my-chain.yml",
    eb,
)
```

### Applying Middleware to Reverse Proxy

```go
import "github.com/yusing/goutils/http/reverseproxy"

rp := &reverseproxy.ReverseProxy{
    Target: backendURL,
}

_, err := middleware.PatchReverseProxy(rp, middlewaresMap)
if err != nil {
    log.Fatal(err)
}
```

`PatchReverseProxy` still handles route-local middleware in the normal way. Entrypoint overlay promotion happens earlier, at entrypoint request dispatch time, where the server has both the resolved route and the raw entrypoint middleware definitions available.

### Bypass Rules

```go
bypassRules := middleware.Bypass{
    {
        Type:  rules.RuleOnTypePathPrefix,
        Value: "/public",
    },
    {
        Type:  rules.RuleOnTypePath,
        Value: "/health",
    },
}

mid, _ := middleware.RateLimiter.New(middleware.OptionsRaw{
    "bypass": bypassRules,
    "average": 10,
    "burst":  20,
})
```

## Priority

Middleware are executed in priority order (lower number = higher priority).
The default priority is 0. Entrypoint and compose-file chains (lists) keep
their declared order; priority only sorts route-level middleware maps.

Route-level middlewares come from a map, so equal priorities are broken
deterministically: `real_ip` and `cloudflare_real_ip` first, so that
`cidr_whitelist`, `rate_limit` and others see the resolved client IP, then
the remaining middlewares by name. A compose chain gets the same resolver
preference when its first client-IP operation resolves the address.

Entrypoint and compose-file chains log a warning when a client-IP reader
runs before a later resolver, including readers and resolvers inside nested
compose chains and `remote` bypass matchers. Warnings leave the declared
order unchanged. Put real-IP resolution before client-IP access checks.

```mermaid
graph LR
    A[Priority 0] --> B[Priority 5]
    B --> C[Priority 10]
    C --> D[Priority 20]

    style A fill:#14532d,stroke:#fff,color:#fff
    style B fill:#14532d,stroke:#fff,color:#fff
    style C fill:#44403c,stroke:#fff,color:#fff
    style D fill:#44403c,stroke:#fff,color:#fff
```

## Request Processing

```mermaid
flowchart TD
    A[Request] --> B{Has Bypass Rules?}
    B -->|Yes| C{Match Bypass?}
    B -->|No| D[Execute before#40;#41;]

    C -->|Match| E[Skip Middleware<br/>Proceed to Next]
    C -->|No Match| D

    D --> F{before#40;#41; Returns?}
    F -->|true| G[Continue to Next]
    F -->|false| H[Stop Pipeline]

    G --> I[Backend Handler]
    I --> J[Response]
    J --> K{Has Response Modifier?}
    K -->|Yes| L[Execute modifyResponse]
    K -->|No| M[Return Response]
    L --> M
```

## Integration Points

- **Error Pages**: Uses `errorpage` package for custom error responses
- **Authentication**: Integrates with `internal/auth` for OIDC
- **Rate Limiting**: Uses `golang.org/x/time/rate`
- **IP Processing**: Uses `internal/net/types` for CIDR handling

## Error Handling

Errors during middleware construction are collected and reported:

```go
var errs gperr.Builder
for name, opts := range middlewaresMap {
    m, err := middleware.Get(name)
    if err != nil {
        errs.Add(err)
        continue
    }
    mid, err := m.New(opts)
    if err != nil {
        errs.AddSubjectf(err, "middlewares.%s", name)
        continue
    }
}
if errs.HasError() {
    log.Error().Err(errs.Error()).Msg("middleware compilation failed")
}
```
