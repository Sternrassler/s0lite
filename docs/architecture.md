# s0lite Architecture

`s0lite` is structured as a single-binary Go application (`go1.26+`, standard library only). Its core is a lean kernel consisting of `HookRegistry`, `PluginRegistry`, `Config`, and `UI`, to which all 30 core extensions and 17 `s0lite/*` plugins are loosely coupled.

---

## 1. System & Package Architecture

![s0lite System Architecture](diagrams/architecture.svg)

> Interactive Archify diagram: [docs/diagrams/architecture.html](diagrams/architecture.html)

### Package Boundaries

| Path | Responsibility |
|---|---|
| `cmd/s0lite/` | CLI entrypoint, bootstrap, kernel initialization, wiring of all extensions and plugins |
| `internal/core/` | `HookRegistry`, `PluginRegistry`/`PluginRegistrar`, `Config`, `Trust`, `UI`, IPC |
| `internal/agent/` | Conversation loop (`loop.go`), tool-call execution, compaction control, `agent.Renew` |
| `internal/llm/` | Provider-agnostic LLM client, streaming, `llm.current`/`llm.complete`, `CompleteIsolated` |
| `internal/chat/` | JSONL-based chat persistence, transcript store, secret redaction |
| `internal/tools/` | Built-in tools (`read`, `edit`, `write`, `terminal`, `list`, `search`, …) |
| `internal/terminal/` | PTY session management, spill-to-file offloading for large outputs, `SanitizedChildEnv` |
| `internal/usage/` | Decimal arithmetic, cost calculation against `assets/prices.json` |
| `internal/redact/` | Pattern-based secret detection and redaction |
| `internal/extensions/` | 30 core extensions (Chat, Input, Usage, Statusline, Compact, Trust, Steer, …) |
| `internal/auth/` | Central OAuth2-PKCE (`S256`) & token-refresh manager, `FileTokenStore` (`0600`, `core.Locked`) |
| `internal/mcp/` | Zero-dependency MCP client (`StdioTransport`, `HTTPTransport` JSON/SSE), `Manager` with lazy connect & `ReplaceAll` |
| `internal/plugins/` | 17 `s0lite/*` plugins (provider adapters, `mcp`, `router`, `review`, `goal`, `update`, `voice`, `websearch`, `acp`, `pipe`, …) |
| `assets/` | Embedded defaults (`config.json`, `prices.json`, `tips.txt`, `prompts/*.md`) via `embed.FS` |

---

## 2. Hook Bus & Plugin System

All extensions communicate via `core.HookRegistry` (`Before`, `After`, `Wrap`) and `core.CommandRegistry`:

- **Priorities (`order`):** Smaller numbers run earlier; for example, `router` hooks `llm.current` before and after `params` to resolve model and reasoning settings.
- **Two registration paths:** Extensions support both `RegisterHooks` (directly in tests/bootstrap) and `Plugin().InitWith(*core.PluginRegistrar)` (unified plugin lifecycle).
- **Bundled vs. disk plugins:** Bundled plugins register via `RegisterBundled` and can be overridden by trusted disk plugins.

---

## 3. Turn, Router & Tool Lifecycle

![s0lite Turn, Hook, and Tool Lifecycle](diagrams/turn-and-hooks.svg)

> Interactive Archify diagram: [docs/diagrams/turn-and-hooks.html](diagrams/turn-and-hooks.html)

1. **Turn start (`Before("agent.turn")`):** `s0lite/router` evaluates rules against the user input and applies an ephemeral in-memory tier override on match (without mutating `config.json`).
2. **LLM resolution (`llm.current`):** Phase A (before `params`) picks provider/model; Phase B (after `params`) sets `reasoning.field` and tier `body`.
3. **Usage & cost (`After("llm.complete")`):** `UsageExtension` records input, output, cache read/write tokens as well as `ReportedCostUSD` and refreshes the statusline (`statusline.items`).
4. **Tool invocation (`Before("tools.invoke")`):** Before each tool call, router guards (minimum tier checks) and the review delivery guard (`s0lite/review` in `enforce` mode) run.
5. **Turn end (`After("agent.turn")`):** On a clean turn (`call.Err == nil`), `router` (when `autoReset: true`) resets back to `resetTier` or the user baseline.

### Isolated LLM Calls (`CompleteIsolated`)

For internal tasks like the review cascade, `s0lite` uses `llm.Client.CompleteIsolated`:
- Deliberately bypasses `llm.complete` so review calls never pollute the chat transcript or regular session token counters.
- Instead, `review_run` emits the `review.usage` hook with `(provider, model, usage)` before `PublishRun`, allowing `UsageExtension` to report review costs separately as `<sessionCost>/<reviewCost>` (`review_plan` does not emit `review.usage`).

---

## 4. Review Gate & Delivery Guard

![s0lite Review Gate & Delivery Guard](diagrams/review-gate.svg)

> Interactive Archify diagram: [docs/diagrams/review-gate.html](diagrams/review-gate.html)

- **`review_scope`:** Determines the mandatory stage (0–3), required signals (`selfCheck`, `commitSnapshot`, …), and missing evidence.
- **`review_run`:** Runs deterministic checks or the independent review cascade via `CompleteIsolated` (with `ApplyTieredReasoning` downgrading `high`/`xhigh` to `medium` on re-reviews with `round >= 2`, `stage < 3`, no `criticalGlobs` hits). On `stage3`, when post-review signals require a second reviewer, it runs a second vendor-distinct cascade pass (`AllowSameVendorDifferentModel: false`, excluding writer and first-reviewer vendors), appends its `CandidatesTried` entries, and marks `coverageDeficit` (`offen`) if unavailable. Emits `review.usage` when reviewer usage is reported and atomically writes `record.json`, `diff.patch`, and `review-r<N>.md`.
- **`review_plan`:** Advisory pre-implementation check. Reads and redacts plan, context, and objective once into a snapshot (`preparePlanReviewSnapshot`, `os.OpenRoot` + `Lstat`/`IsRegular`, `512 KiB` total budget), then runs extensible read-only Goldfish lenses (`comprehension`, `facts_risk`, `readiness` by default; additional lenses via `PlanReviewRequest.Lenses`) in parallel through `CompleteIsolated` with no chat history, `tools: nil`, isolated per-lens error handling, `sameVendorFallback` flag reporting, and `SanitizeAndScan` redaction of lens `Output`/`Error` and total-failure reasons.
- **`review_verify`:** Commit-mode only. Fails closed unless the overall verdict is `"erfuellt"`, there is no coverage deficit, Stage-3 second-reviewer requirements count distinct **known** normalized vendors (`distinctReviewerCount`), artifact digests match, and the resolved target ref (default: `HEAD`) matches `reviewedHead` — or, under `recordDir=repo`, a strictly verified artifact-only follow-up commit.
- **Delivery Guard (`enforce`):** Intercepts recognized external delivery commands (`git push`, `gh pr create|merge|ready`, `gh release ...`) in the `terminal` tool via `Before("tools.invoke")` by running `Verify` against the resolved target ref (fail-closed; opaque scripts or already-mutated PTY state are outside its guarantee).

---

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
| **2. Active Turn** (steering) | `steer.md` | `internal/extensions/steer.go` whenever the user steers an active turn. |
| **3. Compaction** (context limit / `/compact`) | `compaction.md`, `compaction-summary.md`, `compaction-continue.md` | `internal/extensions/compact.go`: summary instruction (`compaction.md`), summary wrapper (`compaction-summary.md`), and continuation prompt (`compaction-continue.md`). |

---

## 7. MCP Client, OAuth2 & Code-Mode Bridge

![s0lite MCP Client, OAuth2 & Code-Mode Bridge](diagrams/mcp-code-mode.svg)

> Interactive Archify diagram: [docs/diagrams/mcp-code-mode.html](diagrams/mcp-code-mode.html)

- **Design Principle (Code-Mode):** MCP tool schemas are not injected up front into the system prompt. Instead, `s0lite/mcp` exposes a local loopback HTTP proxy (`127.0.0.1`, ephemeral `S0LITE_BRIDGE_TOKEN` verified with `subtle.ConstantTimeCompare`), called by scripts in the `terminal` tool via `S0LITE_BRIDGE_URL`.
- **Token Isolation:** OAuth2 access and refresh tokens reside under `~/.s0lite/tokens/<ProviderID>.json` (`0600`) and never leave the `s0lite` process; terminal subprocesses only see `S0LITE_BRIDGE_URL` and `S0LITE_BRIDGE_TOKEN`.
- **Trust Gate & Fail-Closed Reload:** Global servers from `~/.s0lite/mcp.json` are trusted by default. Project-local `.s0lite/mcp.json` files require `/trust`; `EnsureFresh()` synchronizes trust updates on every bridge/`/mcp` call and fails closed with `HTTP 503` on reload errors.

## Context & Cache-Guard Hook Edges

- **`s0lite/router` (`internal/plugins/router/`):** Wraps `llm.complete` via `onLLMCompleteWrap` to bind `(telemetryGen, provider, model)` at dispatch and record `resp.Usage` after completion. `agent.restart`, `chat.new`, `compaction.finish`, and model-changing switches invalidate cache telemetry immediately via `CacheTelemetry.Invalidate()`.
- **`compact` (`internal/extensions/`):** Tracks per-turn tool call counts via `Before("agent.turn")` (reset) and `After("tools.group")` (increment), emitting a single tip in `After("agent.more")` at `context.tool_warn_threshold`. On compaction, `compact_anchor.go` persists the redacted/escaped `anchor_initial_task` in store metadata only after `agent.Restart` succeeds.
