# Configuration Reference (`~/.s0lite`, `.s0lite`, `.env`)

> **Scope note:** This document focuses on the `s0lite` core runtime. For individual bundled plugins and MCP integrations (Architecture, Usage, Setup & Configuration), see [`docs/plugins/README.md`](plugins/README.md).

This reference describes directory hierarchy, merge order, trust boundaries, and configuration keys for the core runtime (with links to individual plugin pages for plugin-specific keys).

---

## 1. Directories & Merge Order (`config.json`)

Base directory is `$S0LITE_HOME` (default: `~/.s0lite`).

`config.json` is merged in the following order (later layers override earlier ones):

1. Embedded default configuration (`assets/config.json`)
2. `config.json` from enabled disk plugins
3. Config roots along the directory tree from farthest to closest:
   - **Global:** `<S0LITE_HOME>/config/.s0lite/`
   - **Project-local:** `<project>/.s0lite/` (only active after approving `<project>` in `<S0LITE_HOME>/trust.json` via `/trust`)
   - **Per-directory personal:** `<S0LITE_HOME>/config/<path>/.s0lite/`
4. `LocalDir` when running with `--isolated` (`<S0LITE_HOME>/chats/<id>/`)

**Write target:** Config commands (`/model`, `/provider`, `/router`, `/review`, etc.) write atomically under `flock` to `Closest()/config.json` (`LocalDir` → closest personal directory → `<S0LITE_HOME>/config/.s0lite`). Project-local `.s0lite/` directories are never written automatically.

---

## 2. Environment Variables & `.env` Security

`.env` files are loaded along the same trusted root hierarchy and populate missing variables without overwriting variables already set at process start (`core.StartedEnvSnapshot()`).

- **Blocked variables:** Security-sensitive names (`HOME`, `S0LITE*`, `LD_*`, `DYLD_*`, and in project `.env` also `PATH`, `SHELL`, proxy, certificate, and Git/runtime variables) are ignored when loaded from `.env`.
- **PTY isolation:** Variables injected via `.env` or `SetEnv` are stripped before spawning shell child processes (`SpawnPTY`) via `core.SanitizedChildEnv` so provider secrets do not leak into shell tools.

---

## 3. Chat Persistence, Privacy & Context

- **`chat.redact_secrets`** (`bool`, default `true`): Redacts detected API keys, tokens, JWTs, PEM keys, and secret assignments to `[REDACTED]` before writing `messages.jsonl`, `scrollback.jsonl`, `inputs.json`, and `meta.json`.
- **`chat.retention_days`** (`int`, optional, `> 0`): Automatically cleans up older inactive chat folders on startup (`kernel.start`).
- **Context & Skills:** `AGENTS.md` (via `context`) and `skills/<name>/SKILL.md` (via `skills`) are discovered along the same trust-gated hierarchy. Mid-session edits are reloaded by `agent.Renew` without mutating the initial system prompt.
- **Opt-in discovery isolation (`S0LITE_ISOLATE` / `context.isolate`):** By default, personal and parent `AGENTS.md` files as well as global (`~/.agents/skills`) and parent skill roots are discovered. Set `S0LITE_ISOLATE=1` or `context.isolate: true` to skip them and check only `cwd/AGENTS.md`, `cwd/.s0lite/AGENTS.md`, `cwd/.agents`, and `cwd/.s0lite` (not necessarily repo root). A valid `S0LITE_ISOLATE` env value (`1`/`true`/`yes`/`on` or `0`/`false`/`no`/`off`) overrides `context.isolate`; configured plugin skills and `config.json` hierarchy remain loaded. Distinct from the `--isolated` CLI flag, which only isolates chat config/env.

---

## 4. Status Bar & Pricing Table (`status`, `pricing`)

- **Statusline items:** `cwd`, `branch` (`⌥ <branch>`, symlink-safe `os.Root` read without spawning `git`), `model` (`✻ <model>[-<effort>]`, omitting the suffix when unset or `default`), `context` (`⊞ 82K (41%)`), `wait` (`⏳ <m>m`), `terminals` (`❯ bg:<n>` when only background sessions run, `❯ <n> (bg:<bg>)` when foreground and background are mixed, `❯ <n>` when only foreground sessions run, hidden at 0), `title`, `goal` (`◎ <goal>`), `input` (`↓`), `output` (`↑`), `token_cache` (`⟲ read[+write] (XX%)`), `cost` (`¤ <session>` or `¤ <session>/<review>`), `limits` (`⏱ 5h:…% Wk:…%` from `anthropic`, `codex`, `kimi`), optional `cache` (`↺ <pct>%`).
- **`status.order` / `status.off`:** Control item ordering and visibility (or interactively via `/statusline`).
- **`pricing` (override on `assets/prices.json`):**
  1. **Compact form `pricing.<provider>.<model>`:** `{ input, output, cache_read?, cache_write?, cache_write_long?, long_context_threshold?, long_input?, long_output? }` in USD per 1M tokens.
  2. **Table form `pricing.models`:** List of full model entries matching `assets/prices.json` (`id`, `provider`, `aliases`, `source_url`, `retrieved_at`, `prices`).

---

## 5. Model Router (`s0lite/router`)

Router tiers, modes (`auto` / `hint`), static rule reachability warnings, golden test assertions (`router.tests`, `/router check`, `/router test <prompt>`), and `router.cache_guard` settings are documented in [`docs/plugins/router.md`](plugins/router.md).

## 6. Code Review Gate (`s0lite/review`)

Review gate configuration and modes are documented in [`docs/plugins/review.md`](plugins/review.md).

## 7. Self-Update & Voice Dictation

- **Self-Update (`s0lite/update`):** [`docs/plugins/update.md`](plugins/update.md)
- **Web Search (`s0lite/websearch`):** [`docs/plugins/websearch.md`](plugins/websearch.md)
- **Voice Dictation (`s0lite/voice`):** [`docs/plugins/voice.md`](plugins/voice.md)

## 8. Terminal & Spill-to-File

- **`terminal.spillChars` / `S0LITE_TERMINAL_SPILL_CHARS`:** Character threshold (default `4000`) above which large `terminal` outputs are automatically offloaded to a session temp file (`/tmp/s0lite-out-*/out-*.txt`). Only the file path, line/char/byte counts, and head/tail snippets (`1000` chars each) enter the LLM context; the model can inspect details on demand via `grep`/`sed`.
- Values `<= 0` disable spill-to-file (falling back to the `20000`-character cap).
- Offloaded temp directories (`spillDir`) and output counters (`spillSeq`) are atomically reset via `Manager.ResetSession()` across session boundaries (`chat.end` on `/clear`/`/new`/`/resume` and working-directory reloads via `/cwd`/`/cd`) without permanently closing the shell manager; permanent shutdown (`CloseAll()`) runs only on process exit.

---

## 9. MCP Servers & Code-Mode Bridge (`mcp.json`, OAuth2)

MCP server definitions (`~/.s0lite/mcp.json`, `.s0lite/mcp.json`) and OAuth2 configuration are documented in [`docs/plugins/mcp.md`](plugins/mcp.md).

## Context & Token Efficiency (`context`, `skills`)

The following defaults are active out of the box (explicit `false` or `0` values in `config.json` are respected and never overwritten):

| Key | Type | Default | Description |
|---|---|---|---|
| `context.anchor` | `bool` | `true` | Appends a deterministic `<anchor>` block (initial task from store metadata, recent user messages, bounded Git snapshot) to the summary after `/compact`. |
| `context.anchor_messages` | `int` | `4` | Number of recent user messages included in the anchor (`0` = initial task and Git only). |
| `context.isolate` | `bool` | `false` | Opt-in discovery filter skipping personal/parent `AGENTS.md` and global/parent skill roots (overridden by valid `S0LITE_ISOLATE`). |
| `context.tool_warn_threshold` | `int` | `10` | Threshold for a single non-blocking tip in `agent.more` after many tool calls in the same turn (`0` disables the brake). |
| `skills.mode` | `string` | `"compact"` | Format of the `<skills>` prompt listing: `"compact"`, `"full"`, or `"names"`. |
| `skills.max_description_chars` | `int` | `80` | Maximum description length (in runes) in `"compact"` mode (`0` renders like `"names"`). |
| `skills.include` | `[]string` | `[]` | Optional allowlist (exact name or glob; applies to global and local skills). |
| `skills.exclude` | `[]string` | `[]` | Optional denylist (`exclude` wins on overlap with `include`). |

Note for `skills.mode: "compact"`: trigger words at the end of long skill descriptions may be truncated; set `skills.mode: "full"` to opt out.

## Memory (`memory`)

Long-term memory adapter configuration is documented in [`docs/plugins/memory.md`](plugins/memory.md) and [`docs/memory-spec-v1.md`](memory-spec-v1.md).

## Agent Loop Safeguards (`agent`)

| Key | Type | Default | Description |
|---|---|---|---|
| `agent.maxSteps` | `int` | `200` | Maximum number of agent loop iterations per turn (`<= 0` = unlimited). Precedence: CLI `--max-steps=<n>` > env `S0LITE_MAX_STEPS` > `config.json` `agent.maxSteps` > default `200`. |
| `agent.maxRepeatedToolErrors` | `int` | `3` | Turn-local doom-loop breaker threshold for consecutive identical failing tool calls (canonical JSON signature). Short-circuits the `N`th identical failure before re-invoking the tool and aborts the turn with `ErrRepeatedToolCallLoop` if repeated again (`<= 0` disables). |

## LLM Timeouts & Retry Budget (`llm`)

The following defaults protect long-thinking reasoning models against premature idle disconnects while preventing multi-hour retry loops:

| Key | Type | Default | Description |
|---|---|---|---|
| `llm.sse_idle_timeout_seconds` | `number` | `300` | Maximum idle interval between SSE stream chunks before triggering a local timeout (`<= 0` disables). |
| `llm.response_header_timeout_seconds` | `number` | `300` | Maximum wait time for HTTP response headers before triggering a local timeout (`<= 0` disables). |
| `llm.max_retry_attempts` | `int` | `8` | Maximum total attempts in `Client.Patient()` (`<= 0` disables attempt limit). |
| `llm.max_retry_duration_seconds` | `number` | `900` | Maximum total retry duration in seconds (`15m`; `<= 0` disables duration budget). |
