# s0lite Architecture

> **Scope note:** This document focuses on the `s0lite` core runtime. For individual bundled plugins and MCP integrations (Architecture, Usage, Setup & Configuration), see [`docs/plugins/README.md`](plugins/README.md).

`s0lite` is structured as a single-binary Go application (`go1.26+`, standard library only, `CGO_ENABLED=0` across Linux and macOS `amd64`/`arm64`; see [ADR 0001](adr/0001-platform-support.md)). Its core is a lean kernel consisting of `HookRegistry` (with generic typed hook adapters), `PluginRegistry`, `Config`, and explicit UI/TUI/session/model ports in `internal/core`, through which all 27 core extensions (plus 3 core subsystem plugins: `terminal`, `chat`, `agent` = 30 core runtime plugins) and 19 `s0lite/*` plugins communicate via canonical hook constants (`internal/core/hook_names.go`) without global registries, cross-plugin imports, or plugin-to-extension imports.

---

## 1. System & Package Architecture

![s0lite System Architecture](diagrams/architecture.svg)

> Interactive Archify diagram: [docs/diagrams/architecture.html](diagrams/architecture.html)

### Package Boundaries

| Path | Responsibility |
|---|---|
| `cmd/s0lite/` | CLI entrypoint, bootstrap, kernel initialization, wiring of all extensions and plugins |
| `internal/termtext/` | Ring-0 stdlib-only leaf package for ANSI/CSI/OSC/APC escape scanning, terminal control sanitizing, rune display width, and span-preserving line wrapping (`WrapSpans`, `WrapText`) |
| `internal/core/` | Ring-1 kernel (`imports` only stdlib + `internal/termtext`): `HookRegistry`, canonical hook registry (`hook_names.go`, 93 `Hook*` constants), typed hook helpers (`CallArg[T]`/`FindCallArg[T]`/`CallResult[T]` in `hooks_typed.go`), typed config decoding (`DecodeSection[T]` in `config_typed.go`), `PluginRegistry`/`PluginRegistrar`, `Config`, `Trust`, UI/dialog/info/TUI/session/model ports, portable `DupFD` (`fd_linux.go`, `fd_darwin.go`) |
| `internal/agent/` | Conversation loop (`loop.go`, `loop_turn.go`), turn-local doom-loop breaker (`loop_breaker.go`), compaction control, `agent.Renew` |
| `internal/llm/` | Provider-agnostic LLM client, streaming, shared provider hook/streaming/rate-limit helpers (`provider_hooks.go`), `llm.current`/`llm.complete`, `CompleteIsolated` |
| `internal/chat/` | JSONL-based chat persistence, transcript store, secret redaction |
| `internal/tools/` | Built-in tools (`read`, `edit`, `write`, `terminal`, `list`, `search`, …) and deterministic pre-hook JSON-Schema validator `ValidateArgs` (`schema.go`) |
| `internal/terminal/` | Linux & macOS PTY session management (`pty_linux.go`, `pty_darwin.go`), spill-to-file offloading with `ResetSession()` lifecycle, `SanitizedChildEnv` |
| `internal/usage/` | Decimal arithmetic, cost calculation against `assets/prices.json` |
| `internal/redact/` | Pattern-based secret detection and redaction |
| `internal/extensions/` | Core workspace, config & chrome extensions (15 extensions: `commands`, `context`, `cwd`, `github`, `header`, `info`, `model`, `params`, `paste`, `plugins`, `reasoning`, `skills`, `statusline`, `today`, `trust`; imports only `extensions/tui`) |
| `internal/extensions/tui/` | Leaf TUI/rendering subpackage (3 extensions: `input`, `markdown`, `progress`; line editor, termios, dialogs, ANSI-aware markdown & streaming spinner; zero deps on sibling extension packages) |
| `internal/extensions/session/` | Session & turn-control subpackage (6 extensions: `background`, `branch`, `session`, `steer`, `title`, `wait`; imports only `extensions/tui`) |
| `internal/extensions/compact/` | Compaction, cache & usage telemetry subpackage (3 extensions: `cache`, `compact`, `usage`; imports `extensions` + `extensions/tui`) |
| `internal/auth/` | Central OAuth2-PKCE (`S256`) & token-refresh manager, `FileTokenStore` (`0600`, `core.Locked`) |
| `internal/mcp/` | Zero-dependency MCP client (`StdioTransport`, `HTTPTransport` JSON/SSE), `Manager` with lazy connect, `ReplaceAll`, and `ServerReserver` port |
| `internal/plugins/` | 19 `s0lite/*` plugins (provider adapters, `mcp`, `memory`, `router`, `review` with acyclic `gitscope`/`cascade`/`shellguard` subpackages, `stats`, `goal`, `update`, `voice`, `websearch`, `acp`, `pipe`, …) |
| `internal/testutil/` | Shared test harness (temp Git repo builders, deterministic `WaitFor` polling, OpenAI-compatible JSON/SSE `MockLLMServer`) |
| `internal/integration/` | End-to-end tests, stdlib AST & `go/types` architecture fitness functions (`architecture_test.go`, `architecture_exports_test.go`), and 4-target Linux/macOS cross-compile gate (`platform_build_test.go`) |
| `assets/` | Embedded defaults (`config.json`, `prices.json`, `tips.txt`, `prompts/*.md`) via `embed.FS` |

### Enforced Architectural Invariants & Lint Ratchets (`internal/integration/architecture_test.go`, `.golangci.yml`)

- **Kernel purity (`TestArchitectureKernelPurity`):** Ring 0 (`internal/termtext`) imports zero internal packages; Ring 1 (`internal/core`) imports only the Go stdlib and `internal/termtext`; core packages (`internal/{termtext,core,llm,tools,agent,chat,terminal,usage,redact,auth,mcp}`) never import `cmd/*`, `internal/extensions/...`, or `internal/plugins/*`.
- **Zero cross-plugin coupling (`TestArchitectureCrossPluginRatchet`, `0` allowed edges):** No `internal/plugins/<A>` package may import another `internal/plugins/<B>` package (e.g., `s0lite/memory` reserves its MCP server through `mcp.ServerReserver` in `internal/mcp`).
- **Zero plugin-to-extension coupling (`TestArchitecturePluginExtensionsRatchet`, `0` allowed edges):** `internal/plugins/*` never import `internal/extensions` or any `internal/extensions/*` subpackage; interactive dialogs, info tables, statusline items, session IPC, and model/reasoning resolution go exclusively through `internal/core` ports (`ui_dialog.go`, `ui.go`, `ports_tui.go`, `ports_session.go`, `model_config.go`).
- **Acyclic subpackage layering (`TestArchitectureExtensionsLayering`):** Enforces directed layering inside `internal/extensions/...` (`tui` leaf; `session` and root -> `tui`; `compact` -> root + `tui`) and `internal/plugins/review/...` (`gitscope` leaf; `cascade` -> `gitscope`; `shellguard` -> `gitscope`; `review` -> `gitscope` + `cascade` + `shellguard`).
- **Explicit DI, zero global registries & no goroutine-ID hack (`TestArchitectureNoGlobalRegistriesOrGoroutineIDHack`):** Process-wide singletons (`core.Hooks`, `core.Commands`, `core.Plugins`, `tools.DefaultRegistry`, `llm.DefaultClient`), `currentGoroutineID()`/`activePluginScopes`, legacy `Plugin.Init`, production `init()` side effects, new package-global `sync.Mutex`/`sync.RWMutex` locks (`frozenGlobalSyncLocks`), and exported global `map` registries (`frozenExportedGlobalMaps = 0`) are eliminated and banned.
- **Canonical hook contract (`TestArchitectureHookContract`):** All 93 canonical hook names are centralized in `internal/core/hook_names.go`; raw string literals in `Before`/`After`/`Wrap`/`Invoke`/`InvokeContext` calls are forbidden in production code.
- **Package/file/function size, export surface, typed config, test hygiene & lint ratchets:** Packages are capped at `<= 20` production files and `<= 10,000` production lines (`TestArchitecturePackageSizeBudgets`), non-test `.go` files at `1000` lines (`TestArchitectureProductionFileLineBudget`), production functions > `120` lines behind a shrinking AST ratchet (`TestArchitectureProductionFuncLineRatchet`), production `map[string]any` AST nodes at `<= 526` (`TestArchitectureMapStringAnyRatchet`), unreferenced `internal/` top-level exported funcs/types at `0` (`TestArchitectureInternalExportSurface`), and `*_test.go` files at `1500` lines without chronological `Test*RoundN*` names (`TestArchitectureTestHygiene`). `.golangci.yml` enforces `gocognit` (`min-complexity: 58`), `nestif` (`min-complexity: 9`), `dupl` (`threshold: 50`), `noctx`, and — across both production and `_test.go` files — `errcheck`, `unparam`, `staticcheck`, `bodyclose`, `errorlint`, `govet`, `ineffassign`, `unused`, `unconvert`, and `modernize`, while `scripts/quality-gate.sh` (`--merge` / `--release`) and CI enforce `deadcode ./cmd/s0lite` (`0` unreachable production functions) and standalone `staticcheck ./...`.

---

## 2. Hook Bus & Plugin System

All extensions and plugins communicate via `core.HookRegistry` (`Before`, `After`, `Wrap`, `Invoke`, `InvokeContext`) using canonical `core.Hook*` constants (`internal/core/hook_names.go`) and `core.CommandRegistry`:

- **Priorities (`order`):** Smaller numbers run earlier; for example, `router` hooks `llm.current` before and after `params` to resolve model and reasoning settings.
- **Two registration paths:** Extensions support both `RegisterHooks` (directly in tests/bootstrap) and `Plugin().InitWith(*core.PluginRegistrar)` (unified plugin lifecycle).
- **Bundled vs. disk plugins:** Bundled plugins register via `RegisterBundled` and can be overridden by trusted disk plugins.

---

## 3. Turn, Router & Tool Lifecycle

![s0lite Turn, Hook, and Tool Lifecycle](diagrams/turn-and-hooks.svg)

> Interactive Archify diagram: [docs/diagrams/turn-and-hooks.html](diagrams/turn-and-hooks.html)

1. **Turn start (`Before("agent.turn")`):** `s0lite/router` evaluates rules (`EvaluateRules`, recording content-free `matched`/`unmatched`/`multi_match` session counters) and applies an ephemeral in-memory tier override on match (without mutating `config.json`).
2. **LLM resolution (`llm.current`):** Phase A (before `params`) picks provider/model; Phase B (after `params`) sets `reasoning.field` and tier `body`.
3. **Usage & cost (`After("llm.complete")`):** `UsageExtension` records input, output, cache read/write tokens as well as `ReportedCostUSD` and refreshes the statusline (`statusline.items`).
4. **Pre-hook tool schema validation & invocation (`tools.Registry.Run`):**
   - First, `tools.ValidateArgs` (`internal/tools/schema.go`) deterministically validates tool arguments against the tool's JSON-Schema subset (required fields, types without silent coercion, enums, numeric/string/array bounds, nested objects).
   - Only valid calls reach `Before("tools.invoke")` (where router minimum-tier guards and the `s0lite/review` delivery guard in `enforce` mode run) and the tool handler.
   - Consecutive identical tool failures within the same turn are tracked by the turn-local doom-loop breaker (`internal/agent/loop_breaker.go`, default limit `3` via `agent.maxRepeatedToolErrors`): the 3rd identical failure short-circuits before re-invoking the tool, and a further identical attempt aborts the turn with `ErrRepeatedToolCallLoop`.
5. **Turn end (`After("agent.turn")`):** On a clean turn (`call.Err == nil`), `router` (when `autoReset: true`) resets back to `resetTier` or the user baseline.

### Isolated LLM Calls (`CompleteIsolated`)

For internal tasks like the review cascade, `s0lite` uses `llm.Client.CompleteIsolated`:
- Deliberately bypasses `llm.complete` so review calls never pollute the chat transcript or regular session token counters.
- Instead, both `review_run` (before `PublishRun`) and `review_plan` (`RunPlanReview`, deterministically in lens-slice order after `wg.Wait()`) emit the `review.usage` hook with `(provider, model, usage)` for every non-empty usage record, allowing `UsageExtension` to report review costs separately as `<sessionCost>/<reviewCost>`.

---

## 4. Review Gate & Delivery Guard

The isolated multi-stage code review gate and fail-closed verification flow are provided by the `s0lite/review` plugin, internally split into acyclic subpackages `internal/plugins/review/gitscope` (Git diff/snapshot/glob scope), `internal/plugins/review/cascade` (stage/vendor/tracker/config & cascade selection domain), and `internal/plugins/review/shellguard` (fail-closed shell delivery analyzer), with `review.Extension` composing `deliveryGuardState`, `pluginLifecycleState`, and `reviewSessionState` (`extension_state.go`). See [`docs/plugins/review.md`](plugins/review.md) and the diagram `docs/diagrams/review-gate.svg`.

## 5. Trust Boundaries & Security

- **Project Trust:** Project-local `.s0lite/` folders (config, `.env`, extensions, skills) are only loaded once the path has been explicitly approved in `~/.s0lite/trust.json` via `/trust`.
- **Symlink Containment:** Plan/review file reads and Git branch accesses use `os.Root`/`os.OpenRoot`. Context and skill discovery perform canonical path checks (`isPathWithinDir`) against symlink escapes (not an OS sandbox).
- **Opt-in Discovery Isolation (`S0LITE_ISOLATE` / `context.isolate`):** Skips personal/parent `AGENTS.md` and global/parent skill roots (`~/.agents/skills`), checking only `cwd/AGENTS.md`, `cwd/.s0lite/AGENTS.md`, `cwd/.agents`, and `cwd/.s0lite` (not necessarily repo root). A valid `S0LITE_ISOLATE` env value (including `0`) overrides `context.isolate`; configured plugin skills and `config.json` hierarchy remain loaded.
- **Secret Protection:** `.env` values are scrubbed in `SpawnPTY` via `core.SanitizedChildEnv`; chat logs are redacted via `internal/redact` before persistence.

---

## 6. Prompt Lifecycle (`assets/prompts/`)

![s0lite Prompt Lifecycle & Override Chain](diagrams/prompt-lifecycle.svg)

> Interactive Archify diagram: [docs/diagrams/prompt-lifecycle.html](diagrams/prompt-lifecycle.html)

All 13 prompt templates live under `assets/prompts/` (via `embed.FS`) and can be overridden through `core.Prompt` in order `LocalDir → Config-Roots → Plugin-Dirs → embed.FS`:

| Phase | Templates | Trigger / Source |
|---|---|---|
| **1. System Prompt Assembly** (session & turn start) | `system.md`, `cwd.md`, `context.md`, `image.md`, `skills.md`, `date.md`, `terminal.md`, `tools.md`, `goal.md` | `internal/agent/prompt.go` and the respective extensions/plugins (`goal.md` only when `/goal` is active, `tools.md` in tool-text mode). Changes to `AGENTS.md`/skills are reloaded via `agent.Renew`. |
| **2. Active Turn** (steering) | `steer.md` | `internal/extensions/session/steer.go` whenever the user steers an active turn. |
| **3. Compaction** (context limit / `/compact`) | `compaction.md`, `compaction-summary.md`, `compaction-continue.md` | `internal/extensions/compact/compact.go`: summary instruction (`compaction.md`), summary wrapper (`compaction-summary.md`), and continuation prompt (`compaction-continue.md`). |

---

## 7. MCP Client, OAuth2 & Code-Mode Bridge

MCP server integration, OAuth2-PKCE, and the local loopback Code-Mode HTTP bridge are provided by the `s0lite/mcp` plugin. See [`docs/plugins/mcp.md`](plugins/mcp.md) and [`docs/mcp-code-mode-design.md`](mcp-code-mode-design.md).

## Context & Cache-Guard Hook Edges

- **`s0lite/router` (`internal/plugins/router/`):** Wraps `llm.complete` via `onLLMCompleteWrap` to bind `(telemetryGen, provider, model)` at dispatch and record `resp.Usage` after completion. `agent.restart`, `chat.new`, `compaction.finish`, and model-changing switches invalidate cache telemetry immediately via `CacheTelemetry.Invalidate()`.
- **`compact` (`internal/extensions/compact/`):** Tracks per-turn tool call counts via `Before("agent.turn")` (reset) and `After("tools.group")` (increment), emitting a single tip in `After("agent.more")` at `context.tool_warn_threshold`. On compaction, `compact_anchor.go` persists the redacted/escaped `anchor_initial_task` in store metadata only after `agent.Restart` succeeds.

---

## Architecture Decision Records (`docs/adr/`)

- [ADR-0001](adr/0001-platform-support.md): Official platform contract (`linux` and `darwin`, `amd64`/`arm64`, `CGO_ENABLED=0`)
- [ADR-0002](adr/0002-zero-external-dependencies.md): Zero external Go dependencies (stdlib-only single binary)
- [ADR-0003](adr/0003-explicit-di-no-global-registries.md): Explicit dependency injection without global registries or goroutine-ID scoping
- [ADR-0004](adr/0004-hook-bus-and-canonical-contract.md): Central hook bus with canonical constant registry (`internal/core/hook_names.go`) and AST contract test
- [ADR-0005](adr/0005-review-delivery-guard-modularization.md): Domain modularization of `s0lite/review` (`gitscope`, `cascade`, `shellguard`) and `internal/extensions` (`tui`, `session`, `compact`)
- [ADR-0006](adr/0006-architecture-fitness-functions-and-lint-ratchets.md): Automated architecture fitness functions (`architecture_test.go`) and lint ratchets (`.golangci.yml`)
