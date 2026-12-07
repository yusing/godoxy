# internal/config

Owns configuration preparation, acceptance, runtime activation, reload
serialization, and lifecycle diagnostics.

## Lifecycle contract

A candidate configuration has separate preparation, commitment, and activation
outcomes. Once preparation finishes without a fatal rejection, the candidate is
authoritative. The previous runtime is stopped, the candidate is committed in
the `activating` phase, and every independent subsystem is activated before
finalizing to `active` (`healthy`, `degraded`, or `failed`). Provider or route
failures after commitment never restore the old configuration.

```mermaid
flowchart TD
    A[1. Prepare candidate] --> B{Fatal rejection?}
    B -->|yes| C[Discard candidate]
    C --> D[Keep current runtime]
    B -->|no| E[2. Commit: stop previous runtime, publish address sets, status = activating]
    E --> F[3. Activate providers]
    E --> G[3. Activate main and local APIs]
    E --> H[3. Activate process metrics]
    F --> I[Flush buffered diagnostics and finalize]
    G --> I
    H --> I
    I --> J[active: healthy, degraded, or failed]
```

`Load` and `Reload` share this transition through `RuntimeManager`. Expected
rejections and degraded or failed activations are returned as `ReloadResult`;
they are not transported through panics.

```go
type ReloadResult struct {
    Committed bool
    Status    RuntimeStatus
    Issues    []ActivationIssue
    ActivationReport
}

func Load(initializeRuntime func(context.Context) error) ReloadResult
func Reload() ReloadResult
```

The final report contains provider ready/degraded/failed counts, route
active/failed counts, separate main/local API results, metrics readiness, and
component issues (`ActivationIssue{Component, Subject, Fatal, Err}`).
`RuntimeSnapshot` exposes `{Status, Activation}` through `/api/v1/stats`,
refreshing provider names, route counts, errors, and derived status after
recovery. API, metrics, and preparation failures remain visible independently of
provider recovery. Lifecycle event reports retain the result of the original
activation attempt.

## Error ownership and classification

Preparation (`state.prepare`) returns `(warnings []ActivationIssue, reject *ActivationIssue)`.
A non-nil `reject` (with `Fatal: true`) prevents acceptance: unreadable root
configuration, invalid YAML or root semantics, undefined address-set
references (including included routes), inability to build ACL or required
entrypoint state, or candidate cancellation. Optional provider, notification,
MaxMind, Proxmox, certificate, and route-source failures are recorded as
non-fatal warnings or provider activation issues.

Issues retain their original `error` values. JSON, logging, and notification
formatting occurs only at the final presentation boundary, preserving nested
GoDoxy plain, Markdown, and JSON error formats and keeping `errors.Is`/`errors.As`
usable.

Exactly one final lifecycle result is written to the pretty log, runtime event
history, and the notifier chosen by commitment:

- rejected candidate: the current runtime notifier;
- committed candidate: the new runtime notifier.

## State ownership

Every state owns a root `task.Task`, an internal monotonic phase
(`phaseActivating` -> `phaseActive` -> `phaseStopping`), and its
runtime-specific dependencies:

- route providers and entrypoint;
- agent pool;
- Proxmox node pool;
- MaxMind instance and lookup cache;
- notification dispatcher;
- event history reference;
- autocert provider;
- buffered preparation diagnostics.

These dependencies are installed on the state task and inherited by provider,
route, server, and request contexts. Candidate preparation therefore cannot
mutate registries belonging to the active runtime. There is no global working
state. The committed-state synchronization cell belongs to the owning
`RuntimeManager`, rather than to the package.
Request handlers use `types.FromCtx`; process-lifetime services that must follow
runtime replacement use an explicit `RuntimeStateSource` installed on their
task by `RuntimeManager`.

```go
type State interface {
    Task() *task.Task
    Context() context.Context
    Value() *Config
    Entrypoint() routing.Entrypoint

    LoadOrStoreProvider(key string, value routing.Provider) (actual routing.Provider, loaded bool)
    DeleteProvider(key string)
    IterProviders() iter.Seq2[string, routing.Provider]
    NumProviders() int

    RuntimeSnapshot() RuntimeSnapshot
}
```

## Preparation

`state.prepare` validates the root YAML, creates context-owned dependencies,
builds the entrypoint, and loads all route providers with the candidate context.
Provider files and agents are attempted independently; one failed source does
not prevent other sources from being represented in the candidate.

`address_sets` are named lists of address sources (CIDR, IP, `host:<name>`)
referenced as `set:<name>` wherever a CIDR is accepted (cidr_whitelist allow,
real_ip from, rules and bypass `remote`, ACL allow/deny, access log cidr).
References hold only the name and read the published definitions on every
match. Validation checks references against the candidate's definitions, including
ACLs, entrypoint and WebUI rules, access logs, route files, rule files, and used
composed middleware. Undefined references reject the candidate even if the active
runtime defines that name. The validation API uses the edited root document's
definitions; standalone route edits use the request's runtime definitions.
Set names are validated. Entries must be valid, nonempty address sources; null or
malformed entries and nested sets are rejected with the set name and entry index.
The definitions are published (`nettypes.PublishAddressSets`) only in
`state.commit` when the candidate is accepted, so a rejected reload never changes
what the active runtime matches. Parsing references requires no global staging
registry.

Preparation diagnostics remain buffered until the lifecycle decision. Rejected
candidates discard the buffer. Accepted candidates flush it once before
finalizing; persistent flush failure degrades the runtime and enables direct
logging for subsequent diagnostics.

## Activation

`state.activateProviders` activates providers concurrently and aggregates their
structured reports. On initial load, provider routes become reachable before
the `initializeRuntime` callback performs authentication discovery and
registers API handlers. This supports OIDC issuers routed through GoDoxy
without exposing API listeners before authentication is ready.

`state.activateAPIServers` then reports the mandatory main API and optional
local API separately and cleans a failed server task before returning. The
runtime manager owns metrics as a process-lifetime service, so reload does not
start duplicate mutable pollers.

`state.finalize` flushes buffered diagnostics, derives the initial status and
full issue list via `evaluateActivation`, stores the static baseline (`API`,
`Metrics`, non-provider `issues`), and transitions the state to `phaseActive`.
`RuntimeSnapshot` re-evaluates `evaluateActivation` against live provider
snapshots so recovery updates `Status` and `Activation` uniformly.

## Hot reload and task ownership

The config watcher filters rename, delete, and managed-write suppression events,
then calls `Reload` directly. It never panics for an expected lifecycle result.
Each candidate owns its configuration task. An accepted candidate owns one
durable activation subtask containing its providers, routes, watchers, and API
servers. Reload stops the previous candidate task only after the replacement
passes preparation; process shutdown reaches candidates directly through the
root task.

## Observability

The final human log is a compact multiline summary:

```text
config committed: degraded
providers: 4 ready, 1 degraded, 1 failed
routes: 37 active, 3 failed
api: main ready, local failed
metrics: ready
```

The event and API boundaries retain the full machine-readable result. The stats
endpoint includes `runtime` (`status` and the latest `activation` report).

## Security

- Configuration files contain credentials and require restricted permissions.
- Startup diagnostics are allowlisted and never recursively serialize config.
- Runtime contexts prevent a candidate from inheriting or overwriting the old
  state's agents, MaxMind reader, notifier, Proxmox nodes, or event sink.
- Local unauthenticated API binds remain loopback-only unless explicitly
  allowed by `LOCAL_API_ALLOW_NON_LOOPBACK`.
