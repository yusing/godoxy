# AGENTS.md

## Development

This repository uses `shadowtree`

## Repo Map

### Proxy / route debugging

Anchors before broad repo search:

- Route lifecycle/finalization: `internal/route/route.go`
- Reverse proxy route construction/start: `internal/route/reverse_proxy.go`
- Entrypoint route resolution/context: `internal/entrypoint/http_server.go`, `internal/route/routes/context.go`
- Rule commands/matchers: `internal/route/rules/do.go`, `internal/route/rules/on.go`, `internal/route/rules/validate.go`
- Docker labels -> routes: `internal/docker/label.go`, `internal/docker/container.go`, `internal/route/provider/docker.go`
- Shared reverse proxy implementation: `goutils/http/reverseproxy/reverse_proxy.go`
- Response buffering/trailers used by rules: `goutils/http/response_modifier.go`
- Agent proxy headers/handler: `agent/pkg/agentproxy/config.go`, `agent/pkg/handler/proxy_http.go`
- Generated Swagger: `internal/api/v1/docs/swagger.{json,yaml}`, ignore
- Implementation docs: package level `**/README.md` - NOT USER-FACING

Root, `agent/`, `goutils/` = separate Go modules; run scoped tests from owning module dir.

### Web frontend (`webui/`)

- SvelteKit 5 + Bun + Vite + Tailwind v4 + Storybook 11 (`webui/next` branch; wiki moved to root `wiki/`).
- Routes & shell: `webui/src/routes/`, `webui/src/lib/components/shell/`, `webui/src/lib/ui/`.
- Feature workspaces: `webui/src/lib/components/{home,routes,servers,config,playground,auth,common,form}/`.
- API & state: generated `webui/src/lib/api.ts`, `webui/src/lib/api-client.ts`, `webui/src/lib/ws-manager.svelte.ts`, `webui/src/lib/config-session.svelte.ts`.
- Config schemas & types: `webui/src/types/godoxy/` mirrors backend config/providers (`*.schema.json` generated, no manual edit).
- Localization: `webui/src/i18n/locales/{en,zh-CN,zh-TW}.json` (`bun run i18n:extract` / `i18n:guard`).
- CodeMirror rules/YAML & Shiki highlighting: `webui/src/lib/codemirror/`.

## Documentation

Significant change -> refresh package `README.md` and `webui` types/schemas, then `shadowtree update-wiki` to sync `wiki/` (submodule `yusing/godoxy-wiki`, served versioned at docs.godoxy.dev). Skip for ephemeral tasks (debug, repro).

## Go Patterns

1. `internal/task/task.go` lifetime:
   - `task.RootTask()` background ops
   - `parent.Subtask()` nesting
   - `OnFinished()`, `OnCancel()` cleanup
2. `gperr "goutils/errs"` nested errors:
   - `gperr.Multiline()` multi attempts
   - `gperr.NewBuilder()` collect
   - `gperr.NewGroup() + group.Go()` concurrent collect
   - `gperr.PrependSubject()` prepend subject (object name, id, etc.; not error title)
3. `github.com/puzpuzpuz/xsync/v4` lock-free concurrent maps
4. `goutils/synk` byte buffer get/put

