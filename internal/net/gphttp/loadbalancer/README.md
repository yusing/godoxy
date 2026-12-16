# internal/net/gphttp/loadbalancer

Load balancing package providing multiple distribution algorithms, sticky sessions, and server health management.

## Overview

This package implements a flexible load balancer for distributing HTTP requests across multiple backend servers. It supports multiple balancing algorithms and integrates with GoDoxy's task management and health monitoring systems.

## Architecture

```mermaid
graph TD
    A[HTTP Request] --> B[LoadBalancer]
    B --> C{Algorithm}
    C -->|Round Robin| D[RoundRobin]
    C -->|Least Connections| E[LeastConn]
    C -->|IP Hash| F[IPHash]
    C -->|Failover| FA[Failover]
    C -->|Lowest Latency| LL[LowestLatency]

    D --> G[Available Servers]
    E --> G
    F --> G
    FA --> G
    LL --> G

    G --> H[Server Selection]
    H --> I{Sticky Session?}
    I -->|Yes| J[Set Cookie]
    I -->|No| K[Continue]

    J --> L[ServeHTTP]
    K --> L
```

## Algorithms

### Round Robin

Distributes requests evenly across all available servers in sequence.

```mermaid
sequenceDiagram
    participant C as Client
    participant LB as LoadBalancer
    participant S1 as Server 1
    participant S2 as Server 2
    participant S3 as Server 3

    C->>LB: Request 1
    LB->>S1: Route to Server 1
    C->>LB: Request 2
    LB->>S2: Route to Server 2
    C->>LB: Request 3
    LB->>S3: Route to Server 3
    C->>LB: Request 4
    LB->>S1: Route to Server 1
```

### Least Connections

Routes requests to the server with the fewest active connections.

```mermaid
flowchart LR
    subgraph LB["Load Balancer"]
        direction TB
        A["Server A<br/>3 connections"]
        B["Server B<br/>1 connection"]
        C["Server C<br/>5 connections"]
    end

    New["New Request"] --> B
```

### IP Hash

Requests from one IP go to the same server while it remains healthy.
If that server goes down, the balancer selects the next available
server in registration order. With sticky sessions enabled, a new cookie
records that choice.

```mermaid
graph LR
    Client1["Client IP: 192.168.1.10"] -->|Hash| ServerA
    Client2["Client IP: 192.168.1.20"] -->|Hash| ServerB
    Client3["Client IP: 192.168.1.30"] -->|Hash| ServerA
```

### Failover

Routes traffic to the lowest-numbered healthy `Priority` tier (default `0`), with optional `PreferLocal` filtering within the active tier and deterministic round-robin tie-breaking sorted by server key. When a higher-priority tier recovers, `FailbackDelay` delays failback until the tier stays continuously healthy for the configured duration, with immediate bypass if the active lower tier loses all healthy servers. Tier transitions emit load-balancer events and notifications.

### Lowest Latency

Routes traffic to the healthy measured backend with the lowest smoothed latency using an EWMA (`0.3 * sample + 0.7 * prev`) and a deadband (`10ms` and `20%`) to prevent flapping. Optional `PreferLocal` restricts candidates to direct backends when available. Idling or unmeasured (`Latency() <= 0`) servers are sorted after measured servers, falling back to local servers then deterministic round-robin.

## Core Components

### LoadBalancer

```go
type LoadBalancer struct {
    *lbconfig.Config
    task *task.Task
    pool pool.Pool[types.LoadBalancerServer]
    poolMu sync.Mutex
    sumWeight int
    startTime time.Time
}
```

**Key Methods:**

```go
// Mode accepts both compact and underscored names such as iphash
// and ip_hash. The first backend with a mode sets it for the link.
func New(cfg *lbconfig.Config) *LoadBalancer

// Start the load balancer as a background task
func (lb *LoadBalancer) Start(parent task.Parent) error

// Update configuration dynamically
func (lb *LoadBalancer) UpdateConfigIfNeeded(cfg *lbconfig.Config)

// Add a backend server
func (lb *LoadBalancer) AddServer(srv types.LoadBalancerServer)

// Remove a backend server
func (lb *LoadBalancer) RemoveServer(srv types.LoadBalancerServer)

// ServeHTTP implements http.Handler
func (lb *LoadBalancer) ServeHTTP(rw http.ResponseWriter, r *http.Request)
```

### Server

```go
type server struct {
    name      string
    agentAddr string
    url       *nettypes.URL
    weight    int
    priority  int
    http.Handler
    health.HealthMonitor
}

// Create a new backend server
func NewServer(
    name, agentAddr string, url *nettypes.URL, weight, priority int,
    handler http.Handler, healthMon health.HealthMonitor,
) types.LoadBalancerServer
```

Pass an empty agent address for a direct backend. The pool and sticky
cookies identify direct backends by host and port. For proxied backends,
the key also includes the agent address, so two agents can serve the same
private address independently.

**Server Interface:**

```go
type LoadBalancerServer interface {
    Name() string
    URL() *nettypes.URL
    Key() string
    Weight() int
    SetWeight(weight int)
    Priority() int
    IsLocal() bool
    AgentAddr() string
    Status() health.HealthStatus
    Latency() time.Duration
    ServeHTTP(rw http.ResponseWriter, r *http.Request)
    TryWake() error
}
```

### Sticky Sessions

The load balancer supports sticky sessions via cookies:

```mermaid
flowchart TD
    A[Client Request] --> B{Cookie exists?}
    B -->|No| C[Select Server]
    B -->|Yes| D[Extract Server Hash]
    D --> E[Find Matching Server]
    C --> F[Set Cookie<br/>godoxy_lb_sticky]
    E --> G[Route to Server]
    F --> G
```

```go
// Cookie settings
Name: "godoxy_lb_sticky"
MaxAge: Configurable (default: 24 hours)
HttpOnly: true
SameSite: Lax
Secure: Based on TLS/Forwarded-Proto
```

## Balancing Modes

```go
const (
    ModeUnset         = ""
    ModeRoundRobin    = "roundrobin"
    ModeLeastConn     = "leastconn"
    ModeIPHash        = "iphash"
    ModeFailover      = "failover"
    ModeLowestLatency = "lowestlatency"
)
```

## Configuration

```go
type Config struct {
    Link           string         // Link name
    Mode           Mode           // Balancing algorithm
    Weight         int            // Server weight
    Priority       int            // Failover tier priority (lower = higher priority)
    PreferLocal    bool           // Prefer direct backends over agent-proxied backends
    RetryOnConnect *bool          // Retry pre-header dial / safe stale-conn errors (default: true)
    FailbackDelay  time.Duration  // Hysteresis before failing back to a higher-priority tier
    Sticky         bool           // Enable sticky sessions
    StickyMaxAge   time.Duration  // Cookie max age (default: 1h)
    Options        map[string]any // Algorithm-specific options
}
```

## Usage Examples

### Basic Round Robin Load Balancer

```go
config := &lbconfig.Config{
    Link: "my-service",
    Mode: lbconfig.ModeRoundRobin,
}

lb := loadbalancer.New(config)
lb.Start(parentTask)

// Add backend servers
lb.AddServer(loadbalancer.NewServer(
    "backend-1", "", url1, 10, 0, handler1, health1,
))
lb.AddServer(loadbalancer.NewServer(
    "backend-2", "", url2, 10, 0, handler2, health2,
))

// Use as HTTP handler
http.Handle("/", lb)
```

### Least Connections with Sticky Sessions

```go
config := &lbconfig.Config{
    Link:         "api-service",
    Mode:         lbconfig.ModeLeastConn,
    Sticky:       true,
    StickyMaxAge: 1 * time.Hour,
}

lb := loadbalancer.New(config)
lb.Start(parentTask)

for _, srv := range backends {
    lb.AddServer(srv)
}
```

### IP Hash Load Balancer with Real IP

```go
config := &lbconfig.Config{
    Link: "user-service",
    Mode: lbconfig.ModeIPHash,
    Options: map[string]any{
        "header":     "X-Real-IP",
        "from":       []string{"10.0.0.0/8", "172.16.0.0/12"},
        "recursive":  true,
    },
}

lb := loadbalancer.New(config)
```

### Server Weight Management

```go
// Servers are balanced based on weight (max total: 100)
lb.AddServer(NewServer("server1", "", url1, 30, 0, handler, health))
lb.AddServer(NewServer("server2", "", url2, 50, 0, handler, health))
lb.AddServer(NewServer("server3", "", url3, 20, 0, handler, health))

// Weights are auto-rebalanced if total != 100
```

## Idlewatcher Integration

The load balancer integrates with the idlewatcher system:

- Wake events path (`/api/wake`): Wakes only eligible servers (in failover mode, only the active tier so waking a primary does not wake a napping secondary)
- Favicon and loading page paths: Bypassed for sticky session handling
- Server wake support via `TryWake()` interface

## Health Monitoring

The load balancer implements `health.HealthMonitor`:

```go
func (lb *LoadBalancer) Status() health.HealthStatus
func (lb *LoadBalancer) Detail() string
func (lb *LoadBalancer) Uptime() time.Duration
func (lb *LoadBalancer) Latency() time.Duration
```

Health JSON representation:

```json
{
  "name": "my-service",
  "status": "healthy",
  "detail": "3/3 servers are healthy",
  "started": "2024-01-01T00:00:00Z",
  "uptime": "1h2m3s",
  "latency": "10ms",
  "extra": {
    "config": {...},
    "pool": {...}
  }
}
```

## Thread Safety

- Server pool operations are protected by `poolMu` mutex
- Algorithm-specific state uses atomic operations or dedicated synchronization
- Least connections uses `xsync.Map` for thread-safe connection counting
