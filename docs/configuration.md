# Configuration Reference (`~/.s0lite`, `.s0lite`, `.env`)

This reference describes directory hierarchy, merge order, trust boundaries, and configuration keys for every module.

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

`.env` files are loaded along the same trusted root hierarchy and populate missing variables without overwriting variables already set at process start (`StartedEnv`).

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

Automatic rule routing (`Before("agent.turn")`), the `switch_model_tier` LLM tool, and `/router set <tier>` act ephemerally in RAM via `llm.current` (Phase A before `params` for provider/model; Phase B after `params` for `reasoning.field` and tier `body`). `/model`, `/provider`, and `/reasoning` remain the unchanged user baseline in `config.json`.

- **`router.mode`:** `"auto"` (default when `router.tiers` are configured), `"hint"` (hints only via `input.notes` & status bar), or `"off"`.
- **`router.autoReset`:** `bool` (default `true`) — resets overrides after a clean turn (`call.Err == nil`) and on `chat.start`/`chat.end` back to `router.resetTier` (in `"auto"` mode if resolvable) or the user baseline.
- **`router.resetTier`:** Optional tier name used for auto-reset in `"auto"` mode.
- **`router.statusline`:** `bool` (default `true`) — shows the compact `router` item in `statusline.items` with optional `-<effort>` suffixes on each model (`⇄ <base>[-<effort>] -> <target>[-<effort>]` in `auto`, `⇄ <tier>:<target>[-<effort>]` when model and effort match, `⇄ <base>[-<effort>] ~> <target>[-<effort>]` in `hint`).
- **`router.tiers`:** `<provider>` (exact, normalized, or `"*"` fallback) → `<tier>` → `{ model, models, provider, reasoning, description, body }`.
- **`router.rules`:** List of `{ tier, match, minLen, maxLen, reason }` (Go regexp).
- **`router.guards`:** Optional list of `{ tools, pathGlobs, commandPatterns, matchArgs, minTier, order, message }` enforced via `Before("tools.invoke")`.
- **Env & commands:** `S0LITE_ROUTER_MODE` (`auto`/`hint`/`off`) overrides `router.mode`. `/router auto|hint|off` and `/router statusline on|off` persist; `/router set <tier>` is ephemeral in RAM.

---

## 6. Code Review Gate (`s0lite/review`)

- **`review.mode` / `S0LITE_REVIEW_MODE`:**
  - `assist` (default): `review_scope`, `review_run`, `review_verify`, and `review_plan` active; no delivery block.
  - `enforce`: Target-bound, fail-closed `Before("tools.invoke")` delivery guard for `terminal` commands such as `git push`, `git-push`, `gh pr create|merge|ready`, `gh release create|upload`, `input` to running processes, unknown `git` subcommands without alias, `git --exec-path`, and protected env vars (`HOME`, `XDG_CONFIG_HOME`, `GIT_*`).
  - `off`: Review tools, system prompt section, and delivery guard disabled.
- **`review.recordDir`:** `home` (default: `<S0LITE_HOME>/reviews/<repo-id>/<task-id>/runs/<runId>/`) or `repo` (`docs/reviews/<task-id>/runs/<runId>/`).
- **Tiered re-review reasoning:** `ApplyTieredReasoning` automatically downgrades `high`/`xhigh` candidates to `medium` on small re-reviews (`round >= 2`, `stage < 3`, no `criticalGlobs` hits).
- **`/review` subcommands:** `/review` / `status`, `mode assist|enforce|off`, `cascade <p1> ...`, `on|off|suspend|resume <provider>`, `run [<trigger>] [<base>..<head>]`, `approve <task-id> <runId>`, `verify [<task-id>]`.

> See also the workflow diagram in [docs/architecture.md](architecture.md#4-review-gate--delivery-guard) ([Interactive Review Gate Diagram](diagrams/review-gate.html)).

---

## 7. Self-Update & Voice Dictation

### Self-Update (`s0lite/update`)
- **`update`:** `"on"` (default for installed release binaries) or `"off"`.
- On the first interactive session start (`input.Asking() == true`), the plugin non-blockingly checks `releases/latest/download/release.json`. If a newer version exists, `▲ Update available: v<this> -> v<new>, run /update (F8 dismiss)` is shown.
- `/update` verifies the 64-char hex SHA-256 checksum in constant time, writes a temporary file (`0755`, `Sync` + `Close`), replaces atomically via `os.Rename`, and reloads.

### Web Search (`s0lite/websearch`)
- **API Key:** Set `GEMINI_API_KEY` or `GOOGLE_API_KEY` in the environment (or `gemini_api_key` / `google_api_key` in `config.json`). Sent via the `x-goog-api-key` header only; HTTP redirects are rejected (`http.ErrUseLastResponse`) so the key cannot leak to another host.
- **Default Model:** `gemini-3.5-flash-lite` (overridable via the optional `model` parameter of the `web_search` tool).
- **Commands & Tools:** `/search <query>` (zero system-prompt overhead) and `web_search` tool (compact answer with up to 8 deduplicated source URLs). Responses without verified grounding sources fail explicitly.

### Voice Dictation (`s0lite/voice`)
- **`voice` keys in `config.json`:** `voice.enabled` (`true`), `voice.url` (`http://127.0.0.1:8178/transcribe`), `voice.language` (`de`), `voice.ffmpeg` (`/usr/bin/ffmpeg`), `voice.inputFormat` (`pulse`), `voice.device` (`default`), `voice.maxSeconds` (`120`), `voice.pollMs` (`650`).
- **Environment variables (override `config.json`):** `S0LITE_VOICE_URL`, `S0LITE_VOICE_LANGUAGE`, `S0LITE_VOICE_DEVICE`, `S0LITE_VOICE_ENABLED` (`true`/`false`/`1`/`0`/`on`/`off`).

---

## 8. Terminal & Spill-to-File

- **`terminal.spillChars` / `S0LITE_TERMINAL_SPILL_CHARS`:** Character threshold (default `4000`) above which large `terminal` outputs are automatically offloaded to a session temp file (`/tmp/s0lite-out-*/out-*.txt`). Only the file path, line/char/byte counts, and head/tail snippets (`1000` chars each) enter the LLM context; the model can inspect details on demand via `grep`/`sed`.
- Values `<= 0` disable spill-to-file (falling back to the `20000`-character cap).
- Offloaded temp files are automatically removed at session end (`chat.end`).

---

## 9. MCP Servers & Code-Mode Bridge (`mcp.json`, OAuth2)

`s0lite` loads MCP server configurations in fixed order:
1. **Global (`~/.s0lite/mcp.json`):** Automatically `trusted`; applies to all projects.
2. **Project-local (`<cwd>/.s0lite/mcp.json`):** Active only after `/trust` approval (cannot override global servers otherwise).
3. **Stitch env preset:** `S0LITE_STITCH_MCP_URL` (optionally with `S0LITE_STITCH_OAUTH_CLIENT_ID` and `S0LITE_STITCH_OAUTH_CLIENT_SECRET`).

Each server entry accepts an optional `timeout_seconds` integer (default: `DefaultCallTimeout = 60s` when unset or `0`; negative values are rejected). On `context.DeadlineExceeded`, the local bridge returns HTTP `504 Gateway Timeout` (`"upstream mcp call timed out"`).

### Example `~/.s0lite/mcp.json` (`0600`)

```json
{
  "servers": [
    {
      "name": "google-workspace",
      "transport": "stdio",
      "command": "uvx",
      "args": ["workspace-mcp", "--single-user"],
      "timeout_seconds": 120,
      "env": {
        "USER_GOOGLE_EMAIL": "name@example.com",
        "GOOGLE_CLIENT_SECRET_PATH": "/home/user/.google_workspace_mcp/client_secret.json"
      }
    },
    {
      "name": "remote-service",
      "transport": "http",
      "url": "https://example.invalid/mcp",
      "oauth": {
        "ProviderID": "remote-service",
        "AuthURL": "https://accounts.google.com/o/oauth2/v2/auth",
        "TokenURL": "https://oauth2.googleapis.com/token",
        "ClientID": "<CLIENT_ID>",
        "ClientSecret": "<CLIENT_SECRET>",
        "Scopes": ["openid", "email"],
        "ExtraAuthParams": {"access_type": "offline", "prompt": "consent"}
      }
    }
  ]
}
```

- **Token store:** OAuth tokens are persisted with `0600` permissions under `~/.s0lite/tokens/<ProviderID>.json`.

## Context & Token Efficiency (`context`, `skills`, `router.cache_guard`)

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
| `router.cache_guard.enabled` | `bool` | `true` | Enables the prompt-cache guard in `s0lite/router`. |
| `router.cache_guard.downgrade_max_context_tokens` | `int` | `32000` | Blocks warm downgrades and same-rank model switches at or above this prompt token count (`0` blocks every warm downgrade; use `enabled: false` to disable). |
| `router.cache_guard.allow_on_cold_cache` | `bool` | `true` | Allows model switches when cache telemetry is cold or unknown. |

Note for `skills.mode: "compact"`: trigger words at the end of long skill descriptions may be truncated; set `skills.mode: "full"` to opt out.

## Memory (`memory`)

Optional, decoupled long-term memory subsystem backed by a user-provided MCP adapter (`internal/plugins/memory`). Disabled by default.

```json
{
  "memory": {
    "enabled": false,
    "server": "memory",
    "write_policy": "confirm",
    "timeout_seconds": 10,
    "consolidate_reminder_days": 0,
    "preload": {
      "enabled": false,
      "query": "",
      "limit": 10,
      "token_budget": 500
    }
  }
}
```

| Key | Type | Default | Description |
|---|---|---|---|
| `memory.enabled` | `bool` | `false` | Enables the memory plugin and starts the reserved MCP adapter. |
| `memory.server` | `string` | `"memory"` | Name of the reserved MCP server in `mcp.json`. Filtered from the generic MCP bridge even when `enabled` is `false`. |
| `memory.write_policy` | `string` | `"confirm"` | `"confirm"` (default) or `"auto"`. `"auto"` is only accepted from global `~/.s0lite/config/.s0lite/config.json`; repo configs may only tighten to `"confirm"`. |
| `memory.timeout_seconds` | `int` | `10` | Per-call timeout for MCP adapter requests. |
| `memory.consolidate_reminder_days` | `int` | `0` | Optional read-only dreaming reminder interval in days (`0` disables). Requires adapter `health` returning `last_consolidated_at`. |
| `memory.session_summary` | `bool` | `false` | Opt-in session-end hook that writes a compact redacted `kind: "episodic"` entry (`scope: "project"`, `source: "session-end"`) when `write_policy` is `"auto"` and at least one tool call occurred. |
| `memory.preload.enabled` | `bool` | `false` | Opt-in session-start preload using read-only `recall` (`scope: "all"` when not isolated, `scope: "project"` when isolated). |
| `memory.preload.query` | `string` | `""` | Query string for session-start preload recall. When empty, prefers `kind: "procedural"` entries and falls back to `DefaultPreloadQuery` (`"architecture decisions conventions"`) if none exist. |
| `memory.preload.limit` | `int` | `10` | Maximum number of items requested during preload. |
| `memory.preload.token_budget` | `int` | `500` | Approximate preload budget (enforced as `token_budget * 4` runes). |

When `memory.enabled` is `true`, `s0lite` always injects a compact `<memory>` workflow harness section into `agent.sections` (with any preloaded memory appended below it) so the agent proactively checks remembered rules before pushes, PRs, merges, releases, or project-specific workflows.

Note: `memory_consolidate` is strictly read-only (`dry_run: true`). Truth-Tier hierarchy: `Sourcecode > Repo-Doku > Memory`.
