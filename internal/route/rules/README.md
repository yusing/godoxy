# internal/route/rules

Implements a rule engine for HTTP request/response processing, enabling conditional routing, header manipulation, authentication, and more.

## Overview

The `internal/route/rules` package provides a powerful rule engine for GoDoxy. Rules allow conditional processing of HTTP requests and responses based on various matchers (headers, path, method, IP, etc.). Matching rules can modify requests, route to different backends, or terminate processing.

### Primary Consumers

- **Route layer**: Applies rules during request processing
- **Configuration system**: Parses rule YAML
- **Middleware integration**: Extends rule capabilities

### Non-goals

- Does not implement proxy transport (delegates to reverse proxy)
- Does not handle TLS/SSL (handled at entrypoint)
- Does not perform health checking

### Stability

Internal package with stable YAML schema. Backward-compatible additions to rule types are allowed.

## Public API

### Exported Types

```go
type Rules []Rule

type Rule struct {
    Name string  // Rule identifier for debugging
    On   RuleOn // Condition matcher
    Do   Command // Action to execute
}

type RuleOn struct {
    raw         string
    checker     Checker
    phase PhaseFlag
}

type Command struct {
    raw  string
    pre  Commands
    post Commands
}
```

### Exported Functions

```go
// BuildHandler converts rules to an HTTP handler
func (rules Rules) BuildHandler(up http.HandlerFunc) http.HandlerFunc

// Parse reads block syntax or a YAML rule list
func (rules *Rules) Parse(config string) error

// Validate validates rule semantics (e.g., prevents multiple default rules)
func (rules Rules) Validate() gperr.Error
```

## Architecture

### Core Components

```mermaid
classDiagram
    class Rules {
        +BuildHandler(up) http.HandlerFunc
    }

    class Rule {
        +Name string
        +On RuleOn
        +Do Command
    }

    class RuleOn {
        +raw string
        +checker Checker
        +phase PhaseFlag
        +Phase() PhaseFlag
    }

    class Command {
        +raw string
        +pre Commands
        +post Commands
    }

    class Checker {
        <<interface>>
        +Check(w ResponseModifier, r Request) bool
    }

    class CommandHandler {
        <<interface>>
        +ServeHTTP(w ResponseModifier, r Request, upstream HandlerFunc) error
        +Phase() PhaseFlag
    }

    Rules --> Rule
    Rule --> RuleOn
    Rule --> Command
    RuleOn --> Checker
    Command --> CommandHandler
```

### Request Processing Flow

```mermaid
sequenceDiagram
    participant Req as Request
    participant Pre as Pre Rules
    participant Proxy as Upstream
    participant Post as Post Rules

    Req->>Pre: Check pre-rules
    alt Rule matches
        Pre->>Pre: Execute handler
        alt Terminating action
            Pre-->>Req: Response
            Note right of Pre: Stop remaining pre commands
        end
    end
    opt No pre termination
      Req->>Proxy: Forward request
      Proxy-->>Req: Response
    end
    Req->>Post: Run scheduled post commands
    Req->>Post: Evaluate response matchers
    Post->>Post: Execute matched post handlers
    Post-->>Req: Final response
```

### Execution Model (Authoritative)

Rules run in two phases:

1. **Pre phase**
   - Evaluate only request-based matchers (`path`, `method`, `header`, `remote`, etc.) in declaration order.
   - Execute matched rule `do` pre-commands in order.
   - If a default rule exists (`name: default` or `on: default`), it is a fallback and runs only when no non-default pre rule matches.
   - If a terminating action runs, stop:
     - remaining commands in that rule
     - all later pre-phase commands.
   - Exception: rules that only contain post commands (no pre commands) are still scheduled for post phase.

2. **Upstream phase**
   - Upstream is called only if pre phase did not terminate.
   - Rule sets that only perform pre-phase work use a passthrough response writer so long-lived streams (gRPC, WebSocket-adjacent HTTP streams, server streaming) can flush immediately instead of waiting for the upstream response to complete.

3. **Post phase**
   - Run post-commands for rules whose pre phase executed, except rules that terminated in pre.
   - Then evaluate response-based matchers (`status`, `resp_header`) and execute their `do` commands.
   - Response-based rules run even when the response was produced in pre phase.

**Important:** termination is explicit by command semantics, not inferred from status-code mutation.

### Phase Flags

Rule and command parsing tracks phase requirements via `PhaseFlag`:

- `PhasePre`
- `PhasePost`
- `PhasePre | PhasePost` (combined)

Combined flags are expected for nested/compound commands and variable templates that may need both request and response context.

### Condition Matchers

| Matcher       | Type     | Description                  |
| ------------- | -------- | ---------------------------- |
| `header`      | Request  | Match request header value   |
| `query`       | Request  | Match query parameter        |
| `cookie`      | Request  | Match cookie value           |
| `form`        | Request  | Match form field             |
| `method`      | Request  | Match HTTP method            |
| `host`        | Request  | Match virtual host           |
| `path`        | Request  | Match request path           |
| `proto`       | Request  | Match protocol (http/https)  |
| `remote`      | Request  | Match remote IP/CIDR/`host:<name>`/`set:<name>` |
| `basic_auth`  | Request  | Match basic auth credentials |
| `route`       | Request  | Match route name             |
| `resp_header` | Response | Match response header        |
| `status`      | Response | Match status code range      |

### Matcher Types

```sh
# String: exact match (default)
# Glob: gobwas/glob compiled with no separators (`*` and `?` match `/`)
# Regex: regular expressions

path /api/users                // exact match
path glob("/api/*")            // glob pattern
path regex("/api/v[0-9]+/.*")  // regex pattern
```

Glob syntax is [github.com/gobwas/glob](https://github.com/gobwas/glob) v1.
`GlobMatcher` calls `glob.Compile(expr)` with no separators, so `*` matches
nested paths (`/api/*` matches `/api/users/123`). A `[...]` class is either
one range (`[a-z]`) or a set (`[abc]`, `[-abcdef0123456789]`), not mixed
(`[a-f0-9]` does not compile). The operator-facing table is in the Conditions
wiki page.

### Actions

**Terminating Actions** (stop processing):

| Command                        | Description                               |
| ------------------------------ | ----------------------------------------- |
| `upstream` / `bypass` / `pass` | Call upstream and terminate pre-phase     |
| `error <code> <message>`       | Return HTTP error                         |
| `redirect <url>`               | Redirect to a URL; the target may use request-phase template variables |
| `serve <dir_path>`             | Serve local files                         |
| `serve_file <file_path>`       | Serve one local file                      |
| `handle <name>`                | Dispatch to registered in-process handler |
| `route <name>`                 | Route to another route                    |
| `proxy <url>`                  | Proxy to upstream                         |
| `require_basic_auth <realm>`   | Return 401 challenge                      |

**Request and Mutation Actions**:

| Command                        | Description                                         |
| ------------------------------ | --------------------------------------------------- |
| `rewrite <from> <to>`          | Rewrite request path                                |
| `require_auth`                 | Require authentication                              |
| `middleware <name>`            | Run request middleware; terminate if it handles it |
| `set <target> <field> <value>` | Set header/variable                                 |
| `add <target> <field> <value>` | Add header/variable                                 |
| `remove <target> <field>`      | Remove header/variable                              |

`middleware <name>` runs built-in or composed middleware with default options.
A `middleware <name> { ... }` block accepts the middleware's normal properties,
including nested values. The name is the action target; the block contains only
that target's options. Only middleware with a request phase is supported;
response-only middleware is rejected while parsing the rules. A
middleware that permits the request continues to the next action, while one
that handles the request terminates the rule chain.
`require_auth`, `require_basic_auth`, and request middleware are rejected in response-phase rules and
action blocks. Authentication must run before the upstream is contacted.


**Logging and Notification Actions**:

| Command                                    | Description       |
| ------------------------------------------ | ----------------- |
| `log <level> <path> <template>`            | Log a templated message |
| `notify <level> <provider> <title> <body>` | Send notification |

`log` and `notify` run in pre phase unless their templates require response
variables. Response mutations run in post phase. `error 204` and `error 304`
terminate without writing a body, regardless of the message template.

#### Redirect targets

`redirect <url>` accepts a static URL or a request-phase template.

- A static target is checked while parsing: it must parse as a URL, and a target
  without a scheme must be a path rooted at `/`.
- A template target may use request-phase variables in its path and query, but
  never in the host.
- An absolute template must keep a literal host, written as `http(s)://host/...`
  in the rule: do not splice a variable into the host. An absolute target whose
  host starts with a variable is rejected while parsing, because request data would
  choose the destination host.
- The expanded target is checked again at request time against the same shape: an
  absolute http(s) URL whose host equals the literal host prefix of the template,
  or a root-relative path. Targets starting with `//`, targets with a non-HTTP
  scheme, targets with no host, userinfo, backslashes, and control characters are
  rejected.
- A rejected target fails the rule: the request is answered with `500` and no
  `Location` header. The error names the violated shape only, never the expanded
  target, because it may carry request data such as header values.
- A literal `$` in a target that would otherwise start a variable is written
  `%24` (`/store/%24price`): substitution leaves it untouched, and the redirect
  URL decodes it back to `$`.

## Configuration Surface

### Rule Configuration (Block Syntax)

```bash
default {
  action1
  action2
}

condition1 &
condition2 {
  action1
  action2
}
```

This is the primary syntax for rules and avoids YAML wrappers.
It keeps the **inner** `on` and `do` DSLs exactly the same (same matchers, same commands, same optional quotes), but wraps each rule in a `{ ... }` block.

#### Key ideas

- A rule is:
  - `default { <do...> }`,
  - `{ <do...> }`, or
  - `<on-expr> { <do...> }`
- Comments are supported:
  - line comment: `// ...` (to end of line)
  - line comment: `# ...` (to end of line, for YAML familiarity)
  - block comment: `/* ... */` (may span multiple lines)
  - Comments are ignored **only when outside quotes** (`"`, `'` or backticks).
  - Environment variable syntax: `${NAME}` is supported by the inner DSL parser in [`parser.go`](parser.go).
    Block-syntax rule:
    - In `on` (rule header): quote `${...}` to keep the matcher argument explicit.
    - In `do` (rule body): `${...}` may be unquoted; the outer parser must treat `${...}` as an opaque token so braces inside it are not structural.

#### Grammar sketch (EBNF-ish)

```text
file        := { ws | comment | rule }
rule        := default_rule | unconditional_rule | conditional_rule

default_rule     := 'default' ws* block
unconditional_rule := ws* block
conditional_rule := on_expr ws* block

block       := '{' do_body '}'

// on_expr and do_body are raw text regions.
// The outer parser only needs to:
// - find the top-level '{' to start a rule block
// - find the matching top-level '}' to end it
// while respecting quotes and comments.
```

#### Elif/Else Chain Grammar

```text
// Elif/Else chains can appear in do_body
do_stmt       := command_line | command_block | nested_block | elif_else_chain
command_block := command { ws+ command_arg } ws* '{' option_lines '}'
elif_else_chain  := nested_block { elif_clause } [else_clause]
elif_clause    := 'elif' ws* on_expr ws* '{' do_body '}'
else_clause    := 'else' ws* '{' do_body '}'
```

#### Command option blocks

A `do` command block contains the command name, any header arguments owned by
that command, and a YAML-like property block. Commands whose block properties
map to positional arguments can omit header arguments. For example, middleware
uses its name as a header argument and accepts its normal properties, including
nested lists and mappings.

```bash
path glob("/admin/*") {
  rewrite {
    from: /admin
    to: /auth/admin
  }
  notify {
    level: error
    provider: ntfy
    title: error occurred
    body: "[HTTP $status_code] request failed"
  }
}
```

Each command owns its header arguments and accepted property shapes. For scalar
option blocks, missing keys, unknown keys, and duplicate keys are rejected
before command validation. Property values must be scalars unless the command
accepts structured data; middleware configuration, for example, may contain
nested lists and mappings.

#### Nested blocks (inline conditionals inside `do`)

Inside a rule body (`do_body`), you can write **nested blocks**:

```text
do_stmt      := command_line | nested_block | elif_else_chain

nested_block := on_expr ws* '{' do_body '}'
```

Notes:

- A nested block is recognized when a logical header ends with an unquoted `{`.
- Logical headers can continue to the next line when the current line ends with `|` or `&`.
- `on_expr` uses the same syntax as rule `on` (supports `|`, `&`, quoting/backticks, matcher functions, etc.).
- The nested block executes **in sequence**, at the point where it appears in the parent `do` list.
- A nested block or entire `elif`/`else` chain runs in post phase if any of its
  matchers or commands needs response data. Otherwise it runs in pre phase.
  Keep request mutations separate from response-only actions so they run before
  the upstream. `require_auth`, `require_basic_auth`, and request middleware are invalid in post phase.
- Nested blocks can be chained with `elif`/`else` for conditional execution (see Elif/Else Chains section).

Example:

```go
default {
  remove resp_header X-Secret
  add resp_header X-Custom-Header custom-value
}

header X-Test-Header {
  set header X-Remote-Type public
  remote 127.0.0.1 | remote 192.168.0.0/16 {
    set header X-Remote-Type private
  }
}
```

#### Elif/Else Chains

You can chain multiple conditions using `elif` and provide a fallback with `else`.
The `elif`/`else` keywords must appear on the same line as the preceding closing brace (`}`).

```go
header X-Test-Header {
  method GET {
    set header X-Mode get
  } elif method POST {
    set header X-Mode post
  } else {
    set header X-Mode other
  }
}
```

Notes:

- `elif` and `else` must be on the same line as the preceding `}`.
- Multiple `elif` branches are allowed; only one `else` is allowed.
- The entire chain is evaluated in sequence; the first matching branch executes.
- Elif/else chains can only be used within nested blocks.
- Each `elif` clause must have its own condition expression and block.
- The `else` clause is optional and provides a default action when no conditions match.

#### Examples

Basic default rule:

```go
default {
  bypass
}
```

WebSocket upgrade routing:

```bash
# WebSocket requests
header Connection Upgrade &
header Upgrade websocket {
  log info /dev/stdout "Websocket request $req_path from $remote_host to $upstream_name"
  route ws-api
}
```

Block comments:

```go
/* protect admin area */
path glob("/admin/*") {
  require_auth
}
```

Always log the request

```bash
{
  log info /dev/stdout "Request $req_method $req_path"
}
```

#### Notes and constraints

- The block syntax uses `{` and `}` as structure delimiters at **top-level** (outside quotes/comments).
  - Braces inside quoted strings (including backticks) are not structural.
  - `${...}` handling:
    - `on`: prefer quoting/backticks
    - `do`: may be unquoted
      Preferred style: always write env vars as `${NAME}` rather than a bare `$NAME`.
    - If you need literal `{` or `}` outside quotes/backticks (for example unquoted templates like `{{ ... }}`), wrap that argument in quotes/backticks so the outer parser does not treat it as structure.
- Rule naming remains minimal: if no explicit name is provided by the syntax, it will behave like the current YAML behavior (empty name becomes `rule[index]` in `Rules.Validate()`).
- YAML remains supported as a fallback for backward compatibility.

### Condition Syntax

```bash
# Simple condition
path /api/users

# Multiple conditions (AND)
header Authorization Bearer & path glob("/api/admin/*")

# Negation
!path glob("/public/*")

# Negation on matcher
path !glob("/public/*")

# OR within a line
method GET | method POST

# OR across multiple lines (line continuation)
method GET |
method POST |
method PUT

# AND across multiple lines
header Connection Upgrade &
header Upgrade websocket
```

### Variable Substitution

```bash
# Static variables
$req_method      # Request method
$req_host        # Request host
$req_path        # Request path, percent-decoded
$req_uri         # Request path plus query, keeps escaping
$status_code     # Response status
$remote_host     # Client IP

# Dynamic variables
$header(Name)           # Request header
$header(Name, index)    # Header at index
$resp_header(Name)      # Response header
$arg(Name)              # Query argument
$form(Name)             # Form field
$postform(Name)         # POST form field
$cookie(Name)           # Cookie value
$url_path(url)          # Escaped path of a URL
$url_request_uri(url)   # Path and query of a URL
$url_host(url)          # Host of a URL, including the port
$url_scheme(url)        # Scheme of a URL

# Function composition: pass result of one function to another
$redacted($header(Authorization))   # Redact the Authorization header value
$redacted($arg(token))              # Redact a query parameter value
$redacted($cookie(session))         # Redact a cookie value

# $redacted: masks a value, showing only first 2 and last 2 characters
$redacted(value)                    # Redact a plain string

# URL components compose with response variables
$url_path($resp_header(Location))        # Path from a response header
$url_request_uri($resp_header(Location)) # Path and query from a response header

# Environment variables
${ENV_VAR}
```

URL component variables accept a URL or path. An argument starting with `$` is expanded first, so they compose with response variables; empty or unparsable input resolves to an empty string. `$url_path` keeps percent-encoding and yields `/` for a URL that has an authority or an opaque part but no path; `$url_request_uri` returns the escaped path and query for hierarchical URLs (`/` when such a URL has no path), the opaque part otherwise (`mailto:a@example.com` yields `a@example.com`), and drops the fragment; `$url_host` includes the port.

`$req_path` is the percent-decoded path (`URL.Path`), so an encoded separator no longer stands apart from a literal one. `$req_uri` is the escaped path plus the query string without the fragment (`URL.RequestURI`), keeping its original escaping unless an earlier `rewrite` cleared `RawPath`.

`redirect` targets use the same request-phase variables and reject response variables while the rule is parsed; see [Redirect targets](#redirect-targets) for the target rules.

## Dependency and Integration Map

| Dependency                   | Purpose                  |
| ---------------------------- | ------------------------ |
| `internal/route`             | Route type definitions   |
| `internal/auth`              | Authentication handlers  |
| `internal/acl`               | IP-based access control  |
| `internal/notif`             | Notification integration |
| `internal/logging/accesslog` | Response logging         |
| `github.com/yusing/goutils/errs` | Error handling          |
| `golang.org/x/net/http2`     | HTTP/2 support           |

## Observability

### Logs

Execution and response-flush failures are logged at error level with the HTTP
method and request URL. Use explicit `log` actions for request or response
diagnostics; their templates determine whether they run before or after upstream.

## Security Considerations

- `require_auth` enforces authentication
- `remote` matcher supports IP/CIDR, `host:<name>` (current A/AAAA addresses, re-resolved every minute) and `set:<name>` (root `address_sets`) for access control
- Template values are text, not automatically escaped for HTML, JSON, or shell use.
- Do not place secrets in response templates or unredacted logs.
- Path matchers canonicalize request paths before matching.
  Routes with authentication or middleware actions in their rules reject
  decoded paths containing semicolons with HTTP 400 before evaluating rules.
  Query strings are unaffected.

## Failure Modes and Recovery

| Failure                | Behavior                  | Recovery                           |
| ---------------------- | ------------------------- | ---------------------------------- |
| Invalid rule syntax    | Route validation fails    | Fix block rule syntax              |
| Multiple default rules | Route validation fails    | Remove duplicate default rules     |
| Missing environment variable | Rule loading fails | Set the variable or escape a literal `${...}` |
| Unknown template variable | Rule loading fails | Use a supported variable name |
| Auth failure           | Returns 401/403           | Fix credentials                    |

## Usage Examples

### Basic Pass-Through

```bash
default {
  pass
}
```

### Path-Based Routing

```bash
path glob("/api/*") {
  proxy http://api-backend:8080
}

path glob("/static/*") {
  serve /var/www/static
}

path /favicon.ico {
  serve_file /var/www/static/favicon.ico
}
```

### Authentication

```bash
path glob("/admin/*") {
  require_auth
}

path glob("/api/*") & !basic_auth api_user "${API_PASSWORD_HASH}" {
  require_basic_auth "API Access"
}
```

Set `API_PASSWORD_HASH` to the bcrypt hash for `api_user`. Valid credentials
continue to the configured upstream; missing or invalid credentials receive a
401 challenge. `require_basic_auth` always challenges, so use a condition to
exclude authenticated requests.

### Path Rewriting

```bash
path glob("/v1/*") {
  rewrite /v1 /api/v1
  proxy http://backend:8080
}
```

### IP-Based Access Control

```bash
remote 10.0.0.0/8 {
  pass
}

!remote 10.0.0.0/8 &
!remote 192.168.0.0/16 {
  error 403 "Access Denied"
}
```

### WebSocket Support

```bash
header Connection Upgrade &
header Upgrade websocket {
  bypass
}
```

### Default Rule (Fallback)

```bash
# Default runs only if no non-default pre rule matches
default {
  remove resp_header X-Internal
  add resp_header X-Powered-By godoxy
}

# Matching rules suppress default
path glob("/api/*") {
  set resp_header X-API true
}

path glob("/api/*") {
  proxy http://api:8080
}
```

Only one default rule is allowed per route. `name: default` and `on: default` are equivalent selectors and both behave as fallback-only.

## Testing Notes

- Unit tests for all matchers and actions
- Integration tests with real HTTP requests
- Parser tests for block syntax
- Variable substitution tests
- Performance benchmarks for hot paths
