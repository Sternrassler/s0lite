# Changelog

All notable changes to `s0lite` are documented in this file.
Format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and [Semantic Versioning](https://semver.org/).

## [0.3.8] - 2026-12-29

### Added
- **Ring-0 Terminal Text Leaf Package (`internal/termtext/`):**
  - Extracted stdlib-only ANSI/CSI/OSC/APC escape scanning, terminal control sanitizing, rune display width, and span-preserving line wrapping (`WrapSpans`, `WrapText`) into `internal/termtext` with zero internal imports, removing `internal/core/ui_info.go` and eliminating the duplicate `core.WrapText` / `tui.wrapWithSpans` engines without forwarding wrappers.
- **Typed Configuration Decoding (`internal/core/config_typed.go`):**
  - Added generic `core.DecodeSection[T](cfg, dst, path...)` and consolidated `plugins.<name>` enable checks (`internal/core/plugins.go`), migrating manual `map[string]any` configuration and wire parsers across `memory`, `router`, `extensions` (`skills`, `compact`), `stats`, `websearch`, `acp`, and `llm` while preserving the `ADR-0004` hook bus contract.
- **Review Cascade Subpackage & `shellguard` Fuzzing (`internal/plugins/review/cascade/`, `internal/plugins/review/shellguard/`):**
  - Split `Extension`-free review domain logic (`config*`, `stages`, `vendor`, `tracker`, `cascade*`) into `internal/plugins/review/cascade` (`gitscope` <- `cascade` <- `review`), deleted `internal/plugins/review/git_aliases.go`, and added direct `shellguard` unit tests plus `FuzzAnalyzeTerminalCommand`.
- **Shared Test Harness & New Architecture Fitness Functions (`internal/testutil/`, `internal/integration/`):**
  - Added `testutil.MockLLMServer` (OpenAI-compatible JSON/SSE test server) and `testutil.WaitFor` polling helper.
  - Added `TestArchitectureInternalExportSurface` (`0` unreferenced `internal/` top-level exported funcs/types via transitive `go/types` analysis across `linux`/`darwin` `amd64`/`arm64`), `TestArchitecturePackageSizeBudgets` (`<= 20` production files and `<= 10,000` production lines per package), and `TestArchitectureMapStringAnyRatchet` (`<= 526`).

### Changed
- **Global Map Encapsulation & Internal Export Surface (`internal/core/`, `internal/...`):**
  - Encapsulated `core.Colors` behind `core.ColorSGR` and `core.StartedEnv` behind `core.StartedEnvSnapshot` (`frozenExportedGlobalMaps = 0`), deduplicated `extensions` (`commands`/`trust`), `auth`, `core`, and `llm` helpers, and unexported 150 purely package-internal top-level functions and types under `internal/`.
- **Test Monolith Decomposition & Tightened Lint Ratchets (`.golangci.yml`, `*_test.go`):**
  - Split all six test files exceeding 1,500 lines (`cmd/s0lite/main_test.go`, `internal/llm/client_test.go`, `internal/integration/review_test.go`, `internal/plugins/voice/voice_test.go`, `internal/plugins/kimi/kimi_test.go`, `internal/extensions/tui/input_test.go`) and lowered `defaultMaxTestFileLines` from `3000` to `1500`.
  - Lowered `dupl.threshold` (`60` -> `50` with zero package exclusions) and enabled `errcheck` and `unparam` across all `*_test.go` files.

### Documentation
- Updated `docs/adr/0005-review-delivery-guard-modularization.md`, `docs/adr/0006-architecture-fitness-functions-and-lint-ratchets.md`, `docs/architecture.md`, `docs/development.md`, `docs/configuration.md`, `docs/plugins/acp.md`, `docs/plugins/review.md`, and `docs/plans/anti-slop-architektur-v0.3.8-plan.md`.

## [0.3.7] - 2026-12-28

### Added
- **Typed Tool Schema & Hook Result Helpers (`internal/tools/args_schema.go`, `internal/core/hooks_typed.go`):**
  - Declarative JSON-Schema builders (`ObjectSchema`, `StringProp`, `BoolProp`, `IntProp`, `IntMinProp`, `IntRangeProp`, `EnumProp`, `StringArrayProp`, `ObjectProp`) and canonical tool argument extractors (`StringArg`, `BoolArg`, `IntArg`, `ClampedIntArg`, `StringSliceArg`).
  - Generic hook result extractor `core.CallResult[T](call)` complementing `core.CallArg[T]` and `core.FindCallArg[T]`.
- **Anti-Slop Architecture Fitness Functions (`internal/integration/architecture_test.go`):**
  - `TestArchitectureProductionFuncLineRatchet`: Shrinking AST ratchet capping production functions at `<= 120` lines (blocking new oversized functions and stale allowlist entries).
  - `TestArchitectureTestHygiene`: Enforces a `<= 3000`-line budget per `*_test.go` file and bans chronological `Test*Round<digit>*` test names.

### Changed
- **Cross-Package Deduplication & Dead-State Cleanup (`internal/core/`, `internal/auth/`, `internal/llm/`, `internal/extensions/`, `internal/plugins/*`):**
  - Replaced duplicate body merge/clean helpers in `internal/llm/review_builder.go` with `core.DeepMerge` and `core.CleanParams`; consolidated OAuth provider URL validation into `auth.ValidateOAuthProviderURL`; removed redundant `toolsRegistry()` fallback wrappers, dead `discoveredPlugins` state in `s0lite/review`, and unreachable duplicate branches.
  - Migrated tool schemas and argument parsing across `s0lite/memory`, `s0lite/review`, `s0lite/router`, and `s0lite/websearch` to `internal/tools` and `internal/core/hooks_typed.go`.
  - Split the 4,302-line `internal/plugins/review/delivery_guard_test.go` monolith into four domain-focused test suites (`delivery_guard_test.go`, `delivery_guard_git_gh_test.go`, `delivery_guard_shell_test.go`, `delivery_guard_transport_path_test.go`) with domain specification test names.
- **Tightened Linter Ratchets (`.golangci.yml`, `docs/`):**
  - Lowered `dupl.threshold` (`75` -> `60`), `gocognit.min-complexity` (`60` -> `58`), and `nestif.min-complexity` (`10` -> `9`), and enabled `bodyclose` and `errorlint` across all `_test.go` files after flattening complexity hotspots.

## [0.3.6] - 2026-12-28

### Changed
- **Zero unreachable production code & global registry cleanup (`internal/llm/`, `internal/core/`, `internal/extensions/`, `internal/plugins/*`, `internal/terminal/`, `internal/usage/`):**
  - Removed 29 unreachable production symbols and zombie tests (including legacy global mutable registries `llm.PresetRegistry`, `llm.APIs`, `acp.METHODS`, and `tui.KEYS`), relocating test-only inspectors into `*_test.go` (`deadcode ./cmd/s0lite ./examples/...` = `0`).
  - Added AST global-state ratchets (`frozenGlobalSyncLocks` and `frozenExportedGlobalMaps = 0`) in `internal/integration/architecture_test.go`.
- **Complexity decomposition, clone deduplication & tightened quality gates (`.golangci.yml`, `scripts/quality-gate.sh`, `.github/workflows/ci.yml`, `docs/adr/0006-architecture-fitness-functions-and-lint-ratchets.md`):**
  - Decomposed 11 cognitive-complexity and 17 deep-nesting hotspots and deduplicated structural AST clones across `internal/agent`, `internal/tools`, `internal/auth`, `internal/chat`, `internal/core`, `internal/llm`, `internal/terminal`, `internal/extensions/{tui,session}`, and `internal/plugins/{codex,gemini,router,review}`.
  - Tightened `.golangci.yml` ratchets to `gocognit: 60` (from `75`), `nestif: 10` (from `13`), and `dupl: 75` (from `150`), removed the `_test.go` `staticcheck` exclusion, and enforced `deadcode ./cmd/s0lite` and `staticcheck ./...` in `scripts/quality-gate.sh` (`--merge` / `--release`) and CI (`merge-gate` & `macos-gate`).
- **Hexagonal cross-adapter consolidation (`internal/core/`, `internal/tools/`, `internal/auth/`, `internal/llm/`, `internal/extensions/`, `internal/plugins/*`):**
  - Consolidated single-line/control-rune terminal sanitizers (`core.SanitizeSingleLineTrimmed`, `tools.WriteVisibleControlRune`), 43 `config()`/`ui()` resolvers (`core.ResolveConfig`, `core.ResolveUI`), `ResolveExtensionCwd`, OAuth hook/refresh helpers (`llm.HandleAuthHook`, `auth.ExchangeRefreshTokenForm`), and canonical `llm.Role*` / `llm.ContentType*` constants.

### Fixed
- **Nil-pointer guards & test staticcheck hygiene (`internal/plugins/goal/`, `internal/plugins/kimi/`, `internal/core/`, `internal/extensions/tui/`, `internal/llm/`):**
  - Fixed `SA5011` nil-dereference paths in `goal_commands.go` and `kimi/{oauth_flow,usages}.go` and resolved all `staticcheck` findings across `_test.go` suites.

## [0.3.5] - 2026-12-28

### Changed
- **Explicit DI & removal of global mutable state (`cmd/s0lite/`, `internal/core/`, `internal/extensions/`, `internal/plugins/*`, `internal/tools/`):**
  - Eliminated global extension/tool registries, goroutine-ID context fallback hacks, legacy `Plugin.Init` entry points, and unnecessary `init()` hooks in favor of explicit dependency injection in `cmd/s0lite/runtime.go`.
  - Enforced via `TestArchitectureNoGlobalRegistriesOrGoroutineIDHack`.
- **Canonical hook contract (`internal/core/hook_names.go`):**
  - Centralized all 93 canonical hook names as typed `core.Hook*` constants and migrated all 78 production call sites; enforced via `TestArchitectureHookContract`.
- **Layered `internal/extensions` modularization (`internal/extensions/{,tui,session,compact}`):**
  - Split `internal/extensions` into four acyclic domain packages (`tui` leaf, `session -> tui`, root `extensions -> tui`, `compact -> root + tui`) with encapsulated `Box` and `SkillsExtension` methods.
  - Enforced via `TestArchitectureExtensionsLayering`.
- **Review plugin modularization (`internal/plugins/review/{,gitscope,shellguard}`):**
  - Extracted acyclic `gitscope` and `shellguard` subpackages and slimmed `review.Extension` via `extension_state.go`.
- **Provider hooks & shared helper consolidation (`internal/llm/provider_hooks.go`, `internal/core/helpers.go`, `internal/llm/retry.go`):**
  - Consolidated duplicated provider lifecycle hooks and retry/helper logic across LLM providers.
- **Complexity & error-handling ratchets (`.golangci.yml`):**
  - Refactored all `gocognit >= 75` and `nestif >= 13` hotspots, resolved swallowed non-test errors, and enabled `errcheck`, `gocognit`, and `nestif` ratchets in `.golangci.yml`.

### Documentation
- Added five Architecture Decision Records (`docs/adr/0002` through `0006`) with measurable revisit triggers covering zero external dependencies, explicit DI, canonical hook contracts, review-plugin modularization, and architecture fitness functions / lint ratchets.
- Updated `docs/architecture.md`, `docs/development.md`, `docs/plugins/review.md`, `docs/nfr/profil-und-szenarien.md`, `docs/a0lite-erweiterungen.md`, and `README.md` to reflect the refactored package structure and plugin counts.
- Regenerated and browser-verified Archify diagrams (`docs/diagrams/architecture`, `docs/diagrams/a0lite-extensions`, `docs/diagrams/review-gate`).

## [0.3.4] - 2026-12-28

### Changed
- **Cross-package helper consolidation & boilerplate reduction (`cmd/s0lite/`, `internal/auth/`, `internal/core/`, `internal/extensions/`, `internal/llm/`, `internal/plugins/*`):**
  - Unified model snapshot-date normalization into `llm.NormalizeModelID` (removing duplicates in `internal/extensions/usage.go` and `internal/plugins/codex/codex_ratelimits.go`).
  - Consolidated provider OAuth adapter helpers (`EffectiveConfig`, `core.Now`, `auth.DefaultHTTPClient`, `auth.IsHTTPSHost`) across `anthropic`, `codex`, `gemini`, and `kimi`, and removed 1-line forwarding wrappers.
  - Consolidated plugin extension boilerplate via `core.ResolveUI`, `core.ResolveConfig`, `core.ResolveHooks`, `core.IsPluginActive`, `(*core.PluginRegistry).IsLoaded`, `core.AbsClean`, and `core.CommandArgs`.
  - Deduplicated local helpers in `internal/plugins/review/delivery_shell_prefix.go`, `internal/plugins/voice/voice.go`, `internal/plugins/pipe/pipe.go`, and `internal/extensions/{commands,trust}.go`.
  - Removed dead production symbols and single-caller wrappers: moved `InitPlugin` to `internal/testutil/plugin.go`, replaced `llm.PresetRegistry.Delete` with a cleanup `func()` returned by `Register`, and removed global `core.Cut`.

### Fixed
- **Provider host validation & wasted assignments (`internal/auth/`, `internal/plugins/gemini/`, `internal/plugins/review/`):**
  - Hardened Gemini OAuth host validation via `auth.IsHTTPSHost` (closing the missing empty/leading-dot host guard).
  - Fixed `wastedassign` findings in `delivery_shell_env.go` and `delivery_shell_lexer_heredoc.go`.

## [0.3.3] - 2026-12-27

### Added
- **Configurable agent step limit (`internal/agent/`, `cmd/s0lite/`, `internal/extensions/`, `docs/`, #191):** Made the per-turn agent loop step limit (`DefaultMaxSteps = 200`) configurable with explicit precedence: CLI launch flag `--max-steps=<n>` (`-max-steps=<n>`) > environment variable `S0LITE_MAX_STEPS` > `config.json` `agent.maxSteps` > default `200`, with values `<= 0` disabling the limit (unlimited). Integrated launch-option validation, `--help` documentation, and configuration/user-guide references.

### Changed
- **Code-slop cleanup, Go 1.26 modernization & complexity reduction (`cmd/s0lite/`, `internal/*`, #189, #190, #191):**
  - Removed dead code, legacy `Register` / 1-line forwarding wrappers, and duplicate provider OAuth/token helpers (`internal/auth/provider_flow.go`, `internal/extensions/helpers.go`, `cmd/s0lite/runtime.go`).
  - Consolidated Unix PTY implementation (`pty_unix.go`), modernized loops/string formatting to Go 1.26 (`intrange`, `perfsprint`, `gocritic`), and split high-complexity functions across `cmd/s0lite`, `internal/extensions`, and `internal/plugins/*`.
- **Mandatory `golangci-lint` in quality gates (`.golangci.yml`, `.dswf/checks.sh`, `scripts/quality-gate.sh`, `.github/workflows/ci.yml`, #191):** Enabled and enforced `golangci-lint` across local checks, CI merge/macOS gates, and `--release` gates.

## [0.3.2] - 2026-12-25

### Fixed
- **Review rate-limit cooldown, `review_plan` partial failover & provider preflight (`internal/llm/`, `internal/plugins/review/`, `internal/plugins/codex/`, `internal/plugins/anthropic/`):**
  - Honors HTTP `Retry-After` headers and multi-hour quota-window markers (including Kimi `exceeded_current_quota_error` / 5-hour usage limits) in `review` candidate cooldowns (15-minute cooldown instead of 60 s fallback) and immediate `Patient` retry abort.
  - Fails over to the next cascade candidate in `review_plan` when parallel lenses hit partial HTTP 429 or `context.DeadlineExceeded` errors (retaining the best partial report if no fallback succeeds) and reports `limitSelfReview` eligibility in total-cascade failure diagnostics.
  - Caches Codex and Anthropic rate-limit headers on both 2xx and 4xx/429 responses and serves them via the `llm.rate_limits` hook for cascade preflight checks.
- **Terminal spill drain & native macOS CI gate (`internal/plugins/terminal/`, `.github/workflows/ci.yml`, #187):** Drains in-flight terminal spill writes before cleanup and runs the native `macos-latest` CI gate (`gofmt`, `go vet`, race tests, `govulncheck`).

## [0.3.1] - 2026-12-24

### Added
- **macOS/Darwin release binaries in CD & installer (`.github/workflows/release.yml`, `scripts/install.sh`, `README.md`, `docs/user-guide.md`):** Publishes `s0lite_darwin_amd64` and `s0lite_darwin_arm64` alongside Linux `amd64`/`arm64` binaries in GitHub Releases (`release.json` + `SHA256SUMS`, including ELF/Mach-O header verification) and updates `scripts/install.sh` with macOS/Darwin support, pure POSIX `awk` manifest parsing, and atomic staging.

## [0.3.0] - 2026-12-24

### Added
- **AST architecture fitness & 4-target platform gates (`internal/integration/`, #165, #183):** Added stdlib `go/parser` fitness tests enforcing core kernel purity, `0` cross-plugin imports, `0` plugin-to-extension imports, and a `1000`-line production Go file budget, plus `CGO_ENABLED=0` cross-compile checks for `linux/{amd64,arm64}` and `darwin/{amd64,arm64}`.
- **Deterministic pre-hook JSON-Schema tool validation (`internal/tools/`, #166, #167):** Added `tools.ValidateArgs` and wired it into `tools.Registry.Run` ahead of `Before("tools.invoke")` hooks and tool handlers without silent type coercion.
- **Turn-local repeated-tool-error doom-loop breaker (`internal/agent/`, #168):** Added `toolLoopBreaker` (`DefaultMaxRepeatedToolErrors = 3`, configurable via `agent.maxRepeatedToolErrors`) to short-circuit repeated identical tool failures and abort persistent loops with `ErrRepeatedToolCallLoop`.
- **Router reachability checks, privacy-preserving telemetry & golden tests (`internal/plugins/router/`, #169, #170, #171):** Added `ValidateRuleReachability` shadowing warnings, content-free session counters (`matched`, `unmatched`, `multi_match`), `router.tests` golden assertions, and `/router check` + `/router test <prompt>`.
- **Typed hook helpers & macOS/Darwin PTY support (`internal/core/`, `internal/terminal/`, `docs/adr/0001-platform-support.md`, #178, #182, #183):** Added generic typed hook adapters (`hooks_typed.go`), portable `core.DupFD`, and pure-stdlib macOS/Darwin PTY allocation (`pty_darwin.go`).

### Changed
- **Documentation & Archify diagram refresh (`docs/`, `README.md`, #184):** Updated architecture, configuration, developer, user, and plugin docs (including `plugins.<id>: false` disabling syntax) and regenerated English Archify `architecture` and `turn-and-hooks` diagrams.
- **Zero-coupling plugin architecture & explicit DI (`internal/core/`, `internal/mcp/`, `internal/plugins/*`, `internal/agent/`, `internal/tools/`, #173–#181):** Extracted UI, dialog, info, TUI, session, model-config, and `mcp.ServerReserver` ports so all 19 plugins have zero imports of `internal/extensions` or sibling plugins, and removed silent global `nil` fallbacks in `internal/agent` and `internal/tools`.

### Fixed
- **Spill-to-file reset on `/cwd` (`/cd`) & `spillSeq` counter reset (`cmd/s0lite/`, `internal/terminal/`, #164):** Switched `/cwd` reload from permanent `CloseAll()` to `ResetSession()` and reset `spillSeq = 0` across session resets.
- **Deterministic `review.usage` emission in `review_plan` (`internal/plugins/review/`, #172):** Emits `review.usage` in deterministic lens-slice order after parallel Goldfish plan-review lenses complete.

## [0.2.8] - 2026-12-24

### Added
- **Single-file `--source` support in `memory-mcp-markdown` (`examples/memory-mcp-markdown/`, #139):** Allows passing individual Markdown files in addition to directories as read-only `--source` inputs.
- **DSWF-2 sandbox profile & architecture review (`docs/reviews/`, `docs/plans/`, #138, #140):** Added Go sandbox/builder profile, architecture & determinism assessment, and DSWF-2 implementation plan.
- **Configurable LLM response-header timeout (`llm.response_header_timeout_seconds`, #141):** Configurable response-header timeout alongside `llm.sse_idle_timeout_seconds`, `llm.max_retry_attempts`, and `llm.max_retry_duration_seconds`, using cached pooled `*http.Client` instances across all streaming adapters.

### Changed
- **Reasoning timeout & retry budget defaults (`internal/llm/`, `internal/plugins/gemini/`, #141):** Raised default `DefaultSSEIdleTimeout` and `DefaultResponseHeaderTimeout` from `120s` to `300s`, set default `Patient()` retry budget to `15m` / `8` attempts, and automatically enable `"includeThoughts": true` on Gemini requests with an active `thinkingConfig` unless explicitly configured.

### Fixed
- **Timeout classification & 429 fail-fast (`internal/llm/`, `internal/plugins/{gemini,codex,anthropic}/`, #141):** Introduced `ErrLocalTimeout` so pre-first-token timeouts (including after metadata-only SSE events such as Anthropic `message_start`) remain `ErrUnavailable+ErrLocalTimeout` with bounded fast retries (`0s`, `5s`) instead of `ErrStreamLost` or multi-hour backoff. Added overflow-safe `Retry-After` (seconds & HTTP-Date) and permanent quota fail-fast while waiting through windowed quota resets (`daily`/`weekly limit`, `exceeded your current quota`) with jitter floor protection.
- **TUI visibility & interruptibility during `llm.waiting` (`internal/extensions/progress*`, `steer*`, #141):** Surfaces a live retry countdown in progress output and `input.notes`, and lets `Enter` interrupt the retry sleep immediately.
- **Terminal spill-to-file after session reset (`internal/terminal/`, #141):** Added `ShellManager.ResetSession()` for `chat.end` (`/new`, `/resume`) to atomically detach and clean up `spillDir` without permanently closing the manager (`CloseAll()` keeps permanent shutdown semantics).

## [0.2.7] - 2026-12-23

### Added
- **Usage statistics plugin (`s0lite/stats`, #136):** New bundled plugin under `internal/plugins/stats` collecting content-free plugin, tool, and MCP usage counters under `<S0LITE_HOME>/stats/counters.json` (`0600`, atomic `CreateTemp + Sync + Rename`, cross-process `syscall.Flock`). Supports monthly accumulation, automatic yearly rollup, default current-month view, and `/stats` / `s0lite stats` queries by month, year, or range (`--kind`, `--json`, `reset`).
- **Hook emitters (`internal/plugins/mcp`, `voice`, `goal`, `update`, `image`, #136):** Emits `stats.record` for MCP bridge calls (sanitizing tool names and skipping `ErrUnknownServer`) and key non-tool plugin invocations; regular tool calls are captured automatically via `tools.finish`.
- **Per-plugin documentation (`docs/plugins/`, #134):** Added 18 standalone English plugin docs (`Architecture`, `Usage`, `Setup & Configuration`) plus a central catalog at `docs/plugins/README.md`, and deduplicated redundant plugin sections from `docs/architecture.md`, `docs/user-guide.md`, and `docs/configuration.md`.

### Changed
- **Slim root `README.md` (#135):** Trimmed to highlights, `a0lite` credit/delimitation, compact quickstart, and documentation index.

### Fixed
- **Plugin disable documentation (`docs/plugins/README.md`, #136):** Corrected the documented disable syntax to `"plugins": { "<id>": false }` and updated `docs/plugins/acp.md` with `s0lite acp [worker]` details.

## [0.2.6] - 2026-12-23

### Added
- **Local build script (`scripts/build-local.sh`):** Adds a helper script to build `s0lite` with version ldflags and atomically install to `/home/ix/.s0lite/bin/s0lite`.

### Removed
- **Automatic episodic session summary hooks (`cmd/s0lite/main.go`):** Removed the `/exit` (`defer`) and `/clear` (`chat.end`) hooks and `sessionToolCalls` counter that called `RecordSessionSummary` automatically.

## [0.2.5] - 2026-12-23

### Changed
- **Episodic session summary on `chat.end` (`cmd/s0lite/main.go`):** Extracted `recordSessionSummary()` using `sessionToolCalls.Swap(0)` and hooked it into `kernel.Hooks.Before("chat.end", 0, ...)` so an episodic memory entry is written on `/clear`, `/new`, and chat switches while resetting the counter and avoiding duplicate writes on process exit (#130).

## [0.2.4] - 2026-12-23

### Added
- **Session-end episodic summary hook (`internal/plugins/memory/config.go`, `internal/plugins/memory/plugin.go`, `internal/plugins/memory/tools.go`, `cmd/s0lite/main.go`):** Opt-in `memory.session_summary` (default `false`) writes a compact, redacted `kind: "episodic"` entry (`scope: "project"`, `source: "session-end"`, `tags: ["session-end", "episodic"]`) on exit when `memory.enabled: true`, `write_policy: "auto"`, and at least one tool call occurred (#128).
- **Tests:** Added `TestRecordSessionSummary` and `TestMemoryE2ESmokeSessionEndSummary` verifying opt-in gating, redaction, project-scope persistence, and exclusion from procedural preload (#128).
- **Docs:** Documented `memory.session_summary` in `docs/configuration.md` (#128).

## [0.2.3] - 2026-12-23

### Added
- **Memory workflow harness (`internal/plugins/memory/tools.go`):** Always injects a compact `<memory>` section into `agent.sections` when `memory.enabled` is `true`, instructing the agent to consult relevant rules before pushes, PRs, merges, releases, and project-specific workflows (#126).
- **Frontmatter & `kind` filtering (`examples/memory-mcp-markdown/main.go`):** `remember` persists optional `kind`, `source`, and `tags` frontmatter (parsed cleanly on read without breaking plain Markdown files), and `list`/`recall` support optional `kind` filtering (#126).
- **Tests:** Added `TestStoreFrontmatterKindFilterAndORScoring`, `TestRegisterHooksEmitsHarnessAndPreloadsProcedural`, `TestRegisterHooksEmitsHarnessEvenWhenPreloadDisabled`, and `TestMemoryE2ESmokeHarnessPreloadAndORRecall` (#126).

### Changed
- **Procedural preload & budget fix (`internal/plugins/memory/tools.go`, `internal/plugins/memory/config.go`):** `StartupHints` now passes `token_budget * 4` runes to `FormatPreload`, queries `scope: "all"` when not isolated, clears `DefaultConfig().Preload.Query` to `""`, and prefers `kind: "procedural"` entries (falling back to `DefaultPreloadQuery` if empty) (#126).
- **OR token-overlap recall (`examples/memory-mcp-markdown/main.go`):** Switched `Store.Recall` from strict AND matching to OR token-overlap scoring sorted by match count DESC, `created_at` DESC, `id` ASC (#126).
- **Docs:** Updated `docs/configuration.md` and `examples/memory-mcp-markdown/README.md` for `<memory>` harness injection, procedural preload, frontmatter, `kind` filtering, and OR recall scoring.

## [0.2.2] - 2026-12-23

### Added
- **Memory E2E tests (`cmd/s0lite/memory_e2e_test.go`):** End-to-end tests for memory plugin integration and slash command behavior.
- **MCP reservation ownership (`internal/plugins/mcp/plugin.go`):** Added `ReserveServerFor(name, owner)` and `reservedEntries()` to track reservation ownership.
- **Memory status section & helpers (`internal/plugins/memory/tools.go`, `internal/plugins/memory/plugin.go`):** Added `activeToolNames()`, `infoSection()`, and `memoryDirLines()` for richer `/memory` and status output.

### Changed
- **Terminal UI bottom-bar reset (`internal/core/ui_io.go`, `internal/core/ui_test.go`):** Extracted `resetBottomBarLocked` and updated UI tests.
- **CLI & docs (`cmd/s0lite/main.go`, `examples/memory-mcp-markdown/`, `README.md`, `docs/configuration.md`, `docs/user-guide.md`):** Updated memory wiring, markdown reference adapter docs, and configuration/user-guide documentation.

## [0.2.1] - 2026-12-23

### Added
- **Slash command `/memory` (`internal/plugins/memory/tools.go`, `cmd/s0lite/main.go`):** Displays `memory` plugin status (`enabled`, `server`, `write_policy`, `isolate`), active `memory_*` tools, and adapter `health` output.

## [0.2.0] - 2026-12-23

### Added
- **Decoupled long-term memory plugin (`internal/plugins/memory/`):** Opt-in (`memory.enabled: false`) MCP-backed memory subsystem with `recall`, `remember`, `forget`, `list`, `get`, and optional `update`, `consolidate` (`dry_run: true`), and `health` tools (#120).
- **MCP server reservation (`internal/plugins/mcp/`):** `ReserveServer`, `IsReserved`, and `ResolveReservedServer` isolate the configured `memory.server` from the generic MCP bridge (HTTP `403`), even when `memory.enabled` is `false` (#120).
- **Markdown reference MCP adapter (`examples/memory-mcp-markdown/`):** Standalone, dependency-free Stdio JSON-RPC 2.0 adapter with a single writable central brain (`--root`) and repeatable read-only legacy sources (`--source`) (#120).
- **Tests:** `internal/plugins/mcp/reserve_test.go`, `internal/plugins/memory/{memory_test,client_test,tools_test,t27_test}.go`, and `examples/memory-mcp-markdown/main_test.go` (#120).
- **Repo config:** Tracked repo-local `.s0lite/config.json` (`context.isolate: true`) (#122).

### Changed
- **Lifecycle wiring (`cmd/s0lite/main.go`):** Wired `memory` plugin reservation, startup, tool registration, and optional read-only `agent.sections` hints (`Preload` + `ShouldShowDreamReminder`) (#120).
- **Docs:** Added `docs/memory-design.md`, `docs/memory-spec-v1.md`, `docs/plans/memory-v1-plan.md`, and documented `memory` and discovery isolation (`S0LITE_ISOLATE=1` / `context.isolate: true`) in `README.md`, `docs/configuration.md`, and `docs/user-guide.md` (#120, #121).

## [0.1.17] - 2026-12-22

### Added
- **Compaction anchor (`internal/extensions/compact_anchor.go`):** Deterministic initial-task anchor (`DefaultAnchorEnabled=true`, `DefaultAnchorMessages=4`, `anchor_initial_task` persisted after `c.Agent.Restart` succeeds) with `redact.Text`, `<anchor>` escaping, rune truncation, and non-blocking `limitedPrefixWriter`.
- **Soft tool-call brake (`internal/extensions/compact.go`, `internal/extensions/compact_commands.go`):** Per-instance tool call counter with `DefaultToolWarnThreshold=10` and single tip injection in `After("agent.more")`.
- **Router prompt-cache guard (`internal/plugins/router/cache_guard.go`):** `DefaultCacheGuardEnabled=true`, `DefaultCacheGuardMaxTokens=32000`, `DefaultCacheGuardAllowCold=true`, and generation-guarded `CacheTelemetry` wired into `router.go`, `router_hooks.go`, and `ui_commands.go`.
- **Tests:** `internal/extensions/compact_anchor_test.go`, `internal/extensions/skills_listing_test.go`, and `internal/plugins/router/cache_guard_test.go`.
- **Benchmarks & plan:** Added `docs/benchmarks/kontext-effizienz-20261222.{json,md}`, `docs/benchmarks/ab-kontext-effizienz-20261222.{json,md}`, and `docs/plans/kontext-token-effizienz-plan.md`.

### Changed
- **Skills listing & `/context` (`internal/extensions/skills.go`, `internal/extensions/compact_commands.go`):** Default `skills.mode="compact"` with `max_description_chars=80`, `include`/`exclude` filtering (`exclude` wins), and `/context` header metadata (`skills <mode> (<count>) · tool-warn <threshold>` plus >150-line `AGENTS.md` warning).
- **Docs & diagrams:** Updated `docs/configuration.md`, `docs/user-guide.md`, and `docs/architecture.md`; regenerated `docs/diagrams/turn-and-hooks.{html,svg}` and `docs/diagrams/prompt-lifecycle.{html,svg}`.

## [0.1.16] - 2026-12-22

### Fixed
- **Review (`Verify` Stage 3):** Restricted `distinctReviewerCount` to known normalized vendors without falling back to `Provider` or `ReviewerID` (`internal/plugins/review/gate.go`, `internal/plugins/review/gate_test.go`) (#116).
- **Review (`review_plan`):** Redacted aggregated total-failure error reasons with `SanitizeAndScan` before returning tool errors while keeping typed errors for HTTP 429 cooldown handling (`internal/plugins/review/plan_review.go`) (#116).
- **Review (`review_run`):** Appended Stage-3 second-reviewer `CandidatesTried` entries to the published record (`internal/plugins/review/plugin_run.go`) (#116).
- **Docs:** Clarified in `AGENTS.md` that personal and parent `AGENTS.md` files are skipped under `S0LITE_ISOLATE=1` / `context.isolate: true` (#116).

## [0.1.15] - 2026-12-22

### Fixed
- **Review (Stage 3 second reviewer):** Executed a second vendor-distinct reviewer in `review_run` when Stage 3 post-review signals require it (`!ContradictionResolved || !effIndep || !CoreAssumptionsVerified`), marking `coverageDeficit` and downgrading to `offen` when unavailable (`internal/plugins/review/plugin_run.go`); updated `distinctReviewerCount` in `Verify` to deduplicate by normalized vendor (`internal/plugins/review/gate.go`) (#114).
- **Review (`review_plan`):** Read plan and context inputs once via `preparePlanReviewSnapshot` before cascade execution, exposed `sameVendorFallback` on `PlanReviewReport`, and redacted lens `Output`/`Error` via `SanitizeAndScan` (`internal/plugins/review/plan_review.go`) (#114).
- **Review (`delivery_guard`):** Treated unexpected non-nil `terminal.running` hook return types as fail-closed blocks in `enforce` mode (`internal/plugins/review/delivery_guard.go`) (#114).
- **Isolation:** Extended symlink-escape checks (`isPathWithinDir`) to individual skill directories/`SKILL.md` files and `AGENTS.md`/`.s0lite/AGENTS.md` under active isolation, and clarified `AGENTS.md` scope as a `cwd` discovery filter (`internal/extensions/skills.go`, `internal/extensions/context.go`, `AGENTS.md`) (#114).

### Tests
- Added `TestDistinctReviewerCountUsesVendors`, `TestRunPlanReviewRedactsLensOutputAndError`, `TestDeliveryGuardRejectsUnexpectedTerminalRunningType`, and `TestIsolationRejectsSymlinkedSkillAndAgentsFileEscape` (#114).

## [0.1.14] - 2026-12-22

### Fixed
- **CLI (`--isolated` with standalone info flags):** Skipped `store.SetIsolated(true)` for single info invocations (`--version`, `-v`, `version`, `--help`, `-h`, `help`) so `s0lite --isolated --version` no longer creates a chat directory or prints a `Resume:` hint (`cmd/s0lite/helpers.go`, `cmd/s0lite/main.go`, `cmd/s0lite/main_test.go`) (#112).

## [0.1.13] - 2026-12-22

### Fixed
- **Isolation (`S0LITE_ISOLATE` / `context.isolate`):** Scoped opt-in isolation to skip global (`~/.agents/skills`) and parent skill roots alongside parent/personal `AGENTS.md` traversal, while preserving `config.json` inheritance and configured plugin skills (`internal/extensions/context.go`, `internal/extensions/skills.go`) (#108). Added `lastIsolated` cache invalidation in `onKernelConfigure` and `isPathWithinDir` symlink-escape protection for `.s0lite/skills` (`internal/extensions/skills.go`) (#109).
- **Review (`review_plan`):** Hardened repo-scoped file reads with `os.OpenRoot` plus `Lstat`/`Mode().IsRegular()` (FIFO and symlink-escape protection), forwarded `Reasoning`/`Body` via `llm.NewReviewRequestBuilder`, wired `CascadeSelector.SelectAndRun` for cross-vendor independence, added `SanitizeAndScan` redaction (`RedactedInputs`), line numbers, `512 KiB` total formatted prompt budget, finding deduplication, strict last-line exact-token verdicts (`pass`/`blocker`/`open`), fail-closed `resolveTaskID` handling, and HTTP 429 cooldown forwarding on both total and partial failures (`internal/plugins/review/plan_review.go`) (#108, #109, #110).
- **Review (`review_run`):** Published `revRes.PreparedPatch` directly without falling back to `rawPatch` (`internal/plugins/review/plugin_run.go`) (#108).

### Tests
- Added isolation and symlink-escape tests (`TestContextAndSkillsIsolation`, `TestSkillsIsolationCacheInvalidationAndSymlinkEscape`) in `internal/extensions/context_test.go` (#108, #109).
- Added unit and E2E tests for `review_plan` (`TestRunPlanReviewVerdictReasoningRedactionAndDedup`, `TestRunPlanReviewEmptyOutputAndBlockerVerdict`, `TestParsePlanLensVerdict`, `TestReadRepoScopedFileRejectsSymlinkEscape`, `TestRunPlanReviewTotalPromptBudget`, `TestFirstAllFailedLensErrorPreservesHTTPError`, `TestRunReviewPlanToolCrossVendorAnd429Fallback`) in `internal/plugins/review/plan_review_test.go` and `internal/plugins/review/plan_review_e2e_test.go` (#108, #109, #110).

### Changed
- **Docs:** Clarified `S0LITE_ISOLATE=1` / `context.isolate: true` scope in `AGENTS.md`, updated plugin count (`16` -> `17`), `review.usage` scope, `review_verify` `HEAD` default, and Delivery Guard boundaries in `docs/architecture.md`, and marked `docs/reviews/s0lite-architektur-nfr-review-20261218.md` as a historical snapshot (#108, #110).

## [0.1.12] - 2026-12-22

### Changed
- **Modularization (`< 800` LOC):** Losslessly split all remaining production Go files `> 800` LOC across `cmd/` and `internal/` into focused files strictly `< 800` LOC (#78–#106). No production `.go` file in `cmd/` or `internal/` exceeds 800 LOC.
  - `internal/plugins/review`: `git.go` (#78), `plugin.go` (#80), `tools.go` (#85), `cascade.go` (#90), `transport.go` (#102), `config.go` (#105)
  - `internal/extensions`: `progress.go` (#83), `plugins.go` (#87), `session.go` (#93), `steer.go` (#95), `compact.go` (#97), `markdown.go` (#98)
  - `internal/plugins/*`: `router.go` (#82), `voice.go` (#84), `update.go` (#89), `codex.go` (#91), `kimi/oauth.go` (#92), `anthropic.go` (#94), `anthropic/oauth.go` (#96), `goal.go` (#103), `gemini/oauth.go` (#104)
  - `internal/*` & `cmd`: `chat/store.go` (#79), `llm/client.go` (#81), `terminal/shell.go` (#86), `core/ui.go` (#88), `core/config.go` (#99), `llm/types.go` (#100), `agent/loop.go` (#101), `cmd/s0lite/main.go` (#106)
- **Docs:** Removed completed `docs/plans/` and `docs/reviews/s0lite-review-plugin-plan-20261217/` artifacts while retaining the NFR audit record (#77).

## [0.1.11] - 2026-12-21

### Added
- **Review (`review_plan`):** Added parallel, extensible Goldfish plan-review tool with `DefaultPlanLenses()` (`comprehension`, `facts_risk`, `readiness`), isolated `CompleteIsolated` calls, bounded repo-scoped file reads, and per-lens error isolation (`internal/plugins/review/plan_review.go`, `internal/plugins/review/llm_tools.go`, `internal/plugins/review/plugin.go`) (#73).
- **Review (`ApplyTieredReasoning`):** Downgraded `high`/`xhigh` reasoning to `medium` for small re-reviews (`round >= 2`, `stage < 3`, no `criticalGlobs` hits) (`internal/plugins/review/cascade.go`, `internal/plugins/review/plugin.go`) (#72).

### Changed
- **Review (`delivery_shell_parse.go`):** Split the 7,640-LOC shell parser losslessly into 13 focused `delivery_shell_*.go` files strictly `< 800` LOC (#71).
- **Extensions (`input.go`):** Split the 3,474-LOC input implementation losslessly into 7 focused `input*.go` files strictly `< 800` LOC (`input_text.go`, `input_keys.go`, `input_box.go`, `input_screen.go`, `input.go`, `input_render.go`, `input_process.go`) (#75).
- **Docs & Archify:** Removed external `~/vscode/brain` references from `AGENTS.md` (#72); updated plan statuses in `docs/plans/review-plugin.md` and `docs/plans/review-cost-optimization.md` (#71, #72); regenerated `docs/diagrams/review-gate.{html,svg}` and `docs/diagrams/a0lite-extensions.{html,svg}` and consolidated `timeout_seconds` and `ApplyTieredReasoning` docs (#74).

## [0.1.10] - 2026-12-21

### Added
- **MCP (`ServerConfig.TimeoutSeconds`):** Added optional per-server `timeout_seconds` configuration (defaulting to `DefaultCallTimeout = 60s` when unset or `<= 0`) with validation against negative values so long-running MCP servers like `vidscribe` can use higher call timeouts without affecting other servers (`internal/mcp/types.go`, `internal/mcp/client.go`, `internal/mcp/manager.go`).

### Fixed
- **MCP Bridge (`writeMCPError`):** Returned HTTP `504 Gateway Timeout` with `"upstream mcp call timed out"` on `context.DeadlineExceeded` instead of masking timeouts as generic `502` `"upstream mcp call failed"` (`internal/plugins/mcp/bridge.go`).

## [0.1.9] - 2026-12-21

### Fixed
- **Markdown (`Store.Redraw`):** Emitted `core.WriteOptions{Mark: "md"}` for replayed `"out"` scrollback entries so markdown formatting is preserved across `/resume`, `/redraw`, and window resizes when `ui.SetMarked(true)` is active, without emitting raw APC marks in unmarked/non-TTY mode (`internal/chat/store.go`, `internal/chat/store_test.go`).

## [0.1.8] - 2026-12-20

### Added
- **Statusline (`model`, `router`):** Appended the configured reasoning/effort level separated by `-` behind each model name when set and not `default` (e.g. `✻ gpt-5-high`, `⇄ mock-base -> mock-worker-medium`). When the router switches effort on the same model, the transition is shown explicitly (`⇄ mock-same-low -> mock-same-high`) (`internal/extensions/model.go`, `internal/plugins/router/ui_commands.go`).

### Fixed
- **Review (`review_scope`):** Used `buildDiffArgs(headSHA)` instead of `append(CanonicalDiffArgs(), headSHA)` so the working-tree diff size check includes the `diff` subcommand and no longer fails with `unknown option: -O/dev/null` (`internal/plugins/review/plugin.go`).

### Changed
- **Docs (`docs/configuration.md`):** Documented the optional `-<effort>` suffix for `model` and updated the `router.statusline` description to reflect `statusline.items` formatting.

## [0.1.7] - 2026-12-20

### Changed
- **Statusline (`terminals`):** `BackgroundExtension.StatusItem()` reads `RunningSessions()` once and clearly distinguishes background sessions (`❯ bg:<n>` when only background sessions run, `❯ <n> (bg:<bg>)` when mixed, `❯ <n>` for foreground-only, hidden at 0) (`internal/extensions/background.go`, `internal/extensions/background_test.go`).
- **Docs (`docs/configuration.md`):** Documented all statusline items with their icons and clarified the `terminals` states.

## [0.1.6] - 2026-12-20

### Added
- **MCP (`s0lite/mcp`):** Added an `agent.sections` Code-Mode hint that informs models how to access configured MCP servers via `$S0LITE_BRIDGE_URL` and `$S0LITE_BRIDGE_TOKEN` in the `terminal` tool, lists only trusted server names (stripping ASCII/Unicode control characters and line separators), and reports untrusted project-local servers only as a count (`internal/plugins/mcp/plugin.go`, `internal/plugins/mcp/plugin_test.go`).

## [0.1.5] - 2026-12-20

### Fixed
- **Web Search (`s0lite/websearch`):** Rejected HTTP redirects so `x-goog-api-key` cannot be forwarded to another host, and rejected ungrounded responses without verified search sources (`internal/plugins/websearch/websearch.go`).

## [0.1.4] - 2026-12-20

### Changed
- **Web Search (`s0lite/websearch`):** Switched default model from deprecated `gemini-2.5-flash` to `gemini-3.5-flash-lite` (`internal/plugins/websearch/websearch.go`).
- **Pricing (`assets/prices.json`):** Added `gemini-helium` pricing entry.

## [0.1.3] - 2026-12-20

### Added
- **Web Search (`s0lite/websearch`):** Added `/search <query>` command and `web_search` tool powered by Gemini Google Search grounding (`GEMINI_API_KEY` / `GOOGLE_API_KEY`) with compact, source-deduplicated output (`internal/plugins/websearch/websearch.go`).

## [0.1.2] - 2026-12-20

### Fixed
- **`/update` Release Manifest (`internal/plugins/update/update.go`):** Added `platforms` fallback in `pickAsset` so `release.json` manifests generated by `.github/workflows/release.yml` resolve platform binaries (`linux/amd64`, `linux/arm64`) correctly. Covered by `TestPickAssetSupportsPlatformsManifest`.

## [0.1.1] - 2026-12-20

### Fixed
- **`/goal` Auto-Start & Resume (`internal/plugins/goal/goal.go`):** `/goal <text>` and `/goal resume` now immediately launch the first/next autonomous turn via `launchGoalRound` instead of waiting for another manual user message. Covered by `TestGoalCommandStartsAndResumesLoop`.

### Documentation
- **`docs/user-guide.md`:** Documented the exact `/goal` lifecycle, subcommands (`edit`, `limit`), automatic pause conditions (stall detection, round limit, turn errors), and scope boundaries.

## [0.1.0] - 2026-12-20

### Added
- **Zero-Dependency Go Single Binary (`go1.26+`):** Full Go port of `a0lite` with embedded assets (`assets/`), 30 core extensions, and 16 bundled `s0lite/*` plugins.
- **Multi-Provider & Routing:** Native adapters for `anthropic`, `codex`, `gemini`, and `kimi` (including OAuth/Device-Code login) plus ephemeral auto-model tiering (`s0lite/router`).
- **Security & Quality Gates:** Project trust (`/trust`) with `os.Root` symlink containment, secret redaction in chat logs, integrated code review gate (`s0lite/review`), and `./scripts/quality-gate.sh` (plus GitHub CI workflow).
- **MCP Code-Mode Bridge & Zero-Rebuild Extensibility:** Custom prompts (`.s0lite/prompts/`), skills (`.s0lite/skills/`), and external MCP tools (`.s0lite/mcp.json`) without recompiling.
- **Terminal & UX:** Spill-to-file offloading for large terminal outputs, status bar with context/cache/cost (`<session>/<review>`) and provider rate limits, local voice dictation (`s0lite/voice` + tray applet), and self-update (`s0lite/update` via `release.json`).
- **Release & Benchmarking:** Automated Linux release workflow (`.github/workflows/release.yml` for `linux/amd64`, `linux/arm64` including `SHA256SUMS` and `release.json`), installer (`scripts/install.sh`), and sequential multi-agent/multi-model benchmark (`scripts/benchmark-agents.py`).

### Changed
- **Prompt Budget:** Capped skill descriptions in the `<skills>` prompt section at 160 runes (`internal/extensions/skills.go`) and added a CLI-first rule to `assets/prompts/system.md`.
- **Build & CI:** Exposed `internal/core.Version` as `var` for `-ldflags -X` injection; switched CI and release workflows to `go-version: '1.26.x'` (`go1.26.12`).

### Documentation
- Complete documentation in `README.md` and `docs/` (User Guide, Configuration Reference, System Architecture, Developer Guide including Zero-Rebuild path, `a0lite` comparison, benchmark reports, and interactive Archify diagrams).
