# Developer Guide

> **Scope note:** This document focuses on the `s0lite` core runtime. For individual bundled plugins and MCP integrations (Architecture, Usage, Setup & Configuration), see [`docs/plugins/README.md`](plugins/README.md).

This guide covers building, verification, plugin/extension conventions, maintaining embedded assets and pricing tables, and extending `s0lite` without recompiling.

---

## 1. Prerequisites & Build

- **Go:** `go1.26+` (`CGO_ENABLED=0`)
- **Supported Targets:** `linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64` (verified in CI via `internal/integration/platform_build_test.go`; see [ADR 0001](adr/0001-platform-support.md) and [ADR 0002](adr/0002-zero-external-dependencies.md)).
- **Dependencies:** Strict zero-dependency policy — `go.mod` must use only the Go standard library with no external Go modules.

```bash
# Build once with version ldflags and atomically update ~/.s0lite/bin/s0lite and ./s0lite
# (pass custom target paths as arguments to override defaults):
./scripts/build-local.sh
go install ./cmd/s0lite
```

---

## 2. Quality Gates & Tests

Before every commit or review:

```bash
# Fast gate (gofmt, zero-dependency check, go vet, go test ./...):
./scripts/quality-gate.sh --fast

# Merge gate (race detector, golangci-lint, deadcode, staticcheck & govulncheck):
./scripts/quality-gate.sh --merge
```

- **Targeted package tests:** `go test -v ./internal/extensions/...` or `go test -v ./internal/plugins/review/...`
- **Benchmark script unit tests:** `python3 -m unittest -v scripts/test_benchmark_agents.py`
- **NFR profile:** Mandatory quality goals and evidence rules are defined in [AGENTS.md](../AGENTS.md) and [docs/nfr/profil-und-szenarien.md](nfr/profil-und-szenarien.md).

---

## 3. Developing Extensions & Plugins

Overall architecture and hook lifecycle are documented in [docs/architecture.md](architecture.md).

### Core Extension (`internal/extensions/...`)
1. Place the extension in the appropriate acyclic domain package (`TestArchitectureExtensionsLayering`):
   - `internal/extensions/tui/` — leaf TUI/rendering extensions (`input`, `markdown`, `progress`; no imports on sibling extension packages)
   - `internal/extensions/session/` — session & turn-control extensions (`background`, `branch`, `session`, `steer`, `title`, `wait`; imports only `tui`)
   - `internal/extensions/` — workspace, configuration & chrome extensions (`commands`, `context`, `cwd`, `github`, `header`, `info`, `model`, `params`, `paste`, `plugins`, `reasoning`, `skills`, `statusline`, `today`, `trust`; imports only `tui`)
   - `internal/extensions/compact/` — compaction, cache & usage telemetry (`cache`, `compact`, `usage`; imports root + `tui`)
2. Implement an extension struct with explicit constructor DI (no process-wide globals; see [ADR 0003](adr/0003-explicit-di-no-global-registries.md)), `RegisterHooks(reg *core.HookRegistry)` and `Plugin() core.Plugin` (`InitWith: func(reg *core.PluginRegistrar)`).
3. Use canonical `core.Hook*` constants from `internal/core/hook_names.go` for all hook calls (raw string literals fail `TestArchitectureHookContract`; see [ADR 0004](adr/0004-hook-bus-and-canonical-contract.md)).
4. **Important:** Register new hooks in **both** paths (`RegisterHooks` **and** `Plugin().InitWith`), because bootstrap uses `Plugin().InitWith` while unit tests often call `RegisterHooks`.
5. Wire and register the extension in `cmd/s0lite/runtime.go`.
6. Add unit tests next to the extension package.

### `s0lite/*` Plugin (`internal/plugins/<name>/`)
1. Create a package under `internal/plugins/<name>/` exporting `Plugin() core.Plugin`.
2. **Strict package boundaries (AST-enforced in `internal/integration/architecture_test.go`):**
   - Never import `internal/extensions/...` or another `internal/plugins/*` package (`0` allowed edges).
   - Always use canonical `core.Hook*` constants (`internal/core/hook_names.go`) and explicit DI without global registries or production `init()` side effects.
   - Keep packages `<= 20` production files and `<= 10,000` production lines (`TestArchitecturePackageSizeBudgets`), production files `<= 1000` lines, production functions `<= 120` lines (`TestArchitectureProductionFuncLineRatchet`), package-internal symbols unexported (`TestArchitectureInternalExportSurface`), test files `<= 1500` lines without `Test*RoundN*` names (`TestArchitectureTestHygiene`), free of unreachable code (`deadcode ./cmd/s0lite`), and within `.golangci.yml` ratchets (`gocognit: 58`, `nestif: 9`, `dupl: 50`, and `errcheck`/`unparam`/`staticcheck`/`bodyclose`/`errorlint` including `_test.go`; see [ADR 0006](adr/0006-architecture-fitness-functions-and-lint-ratchets.md)).
   - Use `internal/core` contracts for dialogs (`ui_dialog.go`), info tables (`ui.go`), typed config sections (`DecodeSection[T]` in `config_typed.go`), statusline/input/reload ports (`ports_tui.go`), session IPC (`ports_session.go`), model/reasoning resolution (`model_config.go`), typed hook helpers (`CallArg[T]`/`FindCallArg[T]`/`CallResult[T]` in `hooks_typed.go`), declarative tool schemas/arg extractors (`internal/tools/args_schema.go`), or domain ports such as `mcp.ServerReserver`.
   - Inject dependencies (`HookRegistry`, `CommandRegistry`, `tools.Registry`, `llm.Client`) explicitly; do not rely on global `nil` fallbacks. Keep production `.go` files within the `1000`-line file budget.
3. Wire tools (with JSON-Schema `Parameters` validated automatically via `tools.ValidateArgs` prior to hooks/handlers) or slash commands via `PluginRegistrar` (`RegisterCommand`, `Before`/`After`/`Wrap` with `core.CallArg[T]`).
4. For external LLM/HTTP calls inside plugins that must not mutate chat history, use `llm.Client.CompleteIsolated` (and emit dedicated hooks such as `review.usage` deterministically).
5. Register as a bundled plugin in `cmd/s0lite/main.go` and run `go test ./internal/integration/...` to verify architecture and cross-platform build gates.

---

## 4. Maintaining Assets (`assets/`)

All files under `assets/` are compiled directly into the binary via `embed.FS`:

- **Pricing table (`assets/prices.json`):**
  - Each model entry contains `id`, `provider`, `aliases`, `source_url`, `retrieved_at`, and per-1M-token rates (`input`, `output`, optional `cache_read`, `cache_write`, `cache_write_long`, `long_context_threshold`).
  - New model versions with identical pricing can be added to the base model's `aliases` array (e.g., `"gpt-6.2-sol"` under `"gpt-6-sol"`).
  - Run `go test ./internal/usage/...` after edits.
- **Prompts (`assets/prompts/*.md`):**
  - System, tool, compaction, and goal prompts. Edits take effect after rebuilding the binary (or via zero-rebuild overrides below).
- **Default configuration (`assets/config.json`):**
  - Forms the lowest layer of the config hierarchy (details in [docs/configuration.md](configuration.md)).

---

## 5. Connecting MCP Servers & OAuth2 Providers

Design details are in [docs/mcp-code-mode-design.md](mcp-code-mode-design.md).

- **Central OAuth2 Manager (`internal/auth/`):** `auth.OAuthConfig` supports PKCE (`S256`), `ExtraAuthParams` (e.g., `access_type=offline`, `prompt=consent`), and automatic token refresh under a per-provider mutex.
- **MCP Transports (`internal/mcp/`):** `StdioTransport` (warm subprocesses via `lifecycleCtx`) and `HTTPTransport` (Streamable HTTP JSON + SSE with request-ID matching and `TokenProvider` bearer injection).
- **Bridge & Presets (`internal/plugins/mcp/`):**
  - `terminal.spawn` Before-hook injects `S0LITE_BRIDGE_URL` and `S0LITE_BRIDGE_TOKEN` into child environments.
  - Endpoints: `GET /health`, `GET /mcp/servers`, `GET /mcp/servers/{name}/tools`, `POST /mcp/servers/{name}/call`.
  - New environment presets (like `S0LITE_STITCH_MCP_URL`) are added in `Extension.LoadConfigs()`.
- **Tests:** `go test -race ./internal/auth/... ./internal/mcp/... ./internal/plugins/mcp/...`

---

## 6. Extending Without Rebuilding (Zero-Rebuild Path)

Because Go binaries do not dynamically load runtime `.py` drop-in plugins like `a0lite`, runtime customization works through three declarative paths (globally under `~/.s0lite/` or project-locally under `.s0lite/` after `/trust`):

### 6.1 Prompt Overrides (`prompts/<name>.md`)
Files under `~/.s0lite/prompts/<name>.md` or `.s0lite/prompts/<name>.md` override embedded prompts from `assets/prompts/` (e.g., `system.md`, `context.md`, `skills.md`) on the next startup without rebuilding:

```markdown
<!-- .s0lite/prompts/context.md -->
Always follow the project architecture rules in docs/architecture.md.
```

### 6.2 Custom Skills (`skills/<name>/SKILL.md`)
Markdown files with YAML frontmatter under `.s0lite/skills/<name>/SKILL.md` (or `~/.agents/skills/`) are automatically discovered and listed in the `<skills>` section of the system prompt with name, path, and description (capped at 160 runes):

```markdown
---
name: release-check
description: Verifies changelog, version, and quality gates before creating a release tag.
---

# Release Check
1. Run `./scripts/quality-gate.sh --fast`.
2. Check `git status --short` for uncommitted changes.
```

### 6.3 External Tools via MCP & Code-Mode Bridge (`.s0lite/mcp.json`)
Instead of writing Go tool code, any CLI or HTTP tool can be registered as an MCP server in `.s0lite/mcp.json` (after `/trust`) or `~/.s0lite/mcp.json`. The agent calls them through the local Code-Mode bridge (`S0LITE_BRIDGE_URL` + `S0LITE_BRIDGE_TOKEN`) via `curl` in `terminal`, without bloating the system prompt with JSON schemas:

```json
{
  "servers": [
    {
      "name": "local-tools",
      "transport": "stdio",
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-filesystem", "."]
    }
  ]
}
```
