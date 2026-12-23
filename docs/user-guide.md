# s0lite User Guide

`s0lite` is a lean, extensible terminal agent for LLM-assisted software development. This guide covers installation, initial setup, everyday commands, the status bar, voice dictation, MCP Code-Mode, and common troubleshooting steps.

---

## 1. Installation & Startup

The currently supported target platform is **Linux (`amd64`/`arm64`)** (prebuilt release binaries via GitHub Releases or `scripts/install.sh`). Building from source requires **Go 1.26+** (zero external module dependencies); at runtime, the compiled binary only requires a shell (`bash`).

> **Tip for reducing tokens and cost (`python3`):** `s0lite` works on systems without Python (the model falls back automatically to standard shell tools like `awk`, `sed`, `grep`, or `jq`). However, when `python3` is available on the target machine, the agent can perform data filtering, JSON processing, and complex multi-line file edits in a single script block rather than multiple error-prone shell attempts — cutting round trips, lowering token consumption, and avoiding raw data dumps in context. `s0lite` also automatically offloads large `terminal` outputs above `4000` characters to a session temp file (spill-to-file), keeping only a compact preview and file path in context; temp files are automatically removed at session end (configurable via `terminal.spillChars` / `S0LITE_TERMINAL_SPILL_CHARS`).

```bash
# Build into ~/.s0lite/bin for self-update detection (Kind() == "binary"):
mkdir -p ~/.s0lite/bin
go build -o ~/.s0lite/bin/s0lite ./cmd/s0lite

# Or install directly into $GOBIN:
go install ./cmd/s0lite
```

- When the binary resides under `~/.s0lite/bin` (or `$S0LITE_HOME/bin`) or outside a Git/Go checkout, automatic update checking (`s0lite/update`) is enabled.
- Inside a local dev checkout (`.git` or `go.mod` in an ancestor directory), self-update stays disabled automatically.

### Common CLI Flags

```text
s0lite [flags] [command [args...]]
```

| Flag / Invocation | Effect |
|---|---|
| `s0lite` | Starts an interactive session in the current working directory |
| `s0lite --isolated` | Starts an isolated chat with its own local `config.json` and `.env` (does **not** isolate `AGENTS.md` or global skill discovery) |
| `s0lite --session=<id>` | Sends commands to a running session via Unix domain socket IPC |
| `s0lite resume <id> [cmd]` | Resumes a saved chat |
| `s0lite -v` / `--version` | Prints the version |
| `s0lite -h` / `--help` | Prints CLI flags and all registered commands |

Single commands also work non-interactively, e.g., `s0lite info`, `s0lite update check`, `s0lite pipe --check`, `s0lite acp`, or `s0lite message "Hello"`.

> **Discovery isolation (opt-in):** To skip personal/parent `AGENTS.md` files and global/parent skill roots (`~/.agents/skills`), start with `S0LITE_ISOLATE=1` or set `context.isolate: true` in `config.json`. See [Configuration Reference](configuration.md#3-chat-persistence-privacy--context).

---

## 2. Setting Up Providers

`s0lite` supports multiple providers side by side (`anthropic`, `codex`, `gemini`, `kimi`, and OpenAI-compatible endpoints):

- **API keys:** Set via environment variables or `.env` in `~/.s0lite/config/.s0lite/.env`.
- **OAuth / Device-Code:** Interactive login flows are available for `codex` (OpenAI Codex subscription) and `kimi` (Kimi subscription) via `/provider` or on first use.
- **Switching at runtime:**
  - `/provider [<name>]` — show or switch provider
  - `/model [<id>]` — show or switch model
  - `/reasoning [<level>]` — set reasoning effort (`default`, `none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`)

---

## 3. Essential Everyday Slash Commands

`s0lite` ships with over 30 slash commands. In daily work, these groups cover most needs:

### Daily Core

| Command | Aliases | Purpose |
|---|---|---|
| `/clear` | `/new` | Start a fresh empty chat (also resets session & review costs) |
| `/resume [<id>]` | — | List or resume saved chats |
| `/compact [<keep>]` | — | Compact history when the context window fills up |
| `/model [<id>]` | — | Switch active model |
| `/reasoning [<lvl>]` | `/thinking`, `/effort` | Adjust reasoning effort |
| `/pause` / `/stop` | — | Pause or immediately abort the running turn |
| `/continue [<reason>]` | — | Continue the conversation without a new user message |
| `/cwd [<path>]` | — | Change working directory including config/terminal reload |
| `/info` | — | Show system, model, config, plugin, and skill diagnostics |
| `/help [<cmd>]` | `/h`, `/?` | Command overview or detailed help |
| `/exit` | `/quit` | Exit session cleanly |

### Workflow Commands

| Command | Purpose |
|---|---|
| `/router [<subcmd>]` | Control ephemeral auto-model tiering (`status`, `auto`, `hint`, `off`, `set <tier>`, `reset`, `statusline on\|off`) |
| `/review [<subcmd>]` | Control code review gate (`status`, `mode assist\|enforce\|off`, `cascade`, `run`, `verify`, `approve`) |
| `/goal [<args>]` | Set and run autonomous goal loops (`<text>`, `pause`, `resume`, `finish`, `fail`, `clear`, `edit`, `limit <n>`) |
| `/trust [off]` | Trust or revoke trust for project-local `.s0lite/` folders from CWD upward |
| `/plugins [<subcmd>]` | Manage plugins (`list`, `on`, `off`, `check`, `install`, `update`, `remove`) |
| `/update [check\|-y\|on\|off]` | Check/install updates with SHA-256 verification |

#### How `/goal` Works

`/goal` turns a conversation objective into an autonomous multi-turn loop:

1. **Set & Auto-Start (`/goal <text>`):** Saves the goal in `chat.meta["goal"]` with state `active`, displays it in the status bar (`◎ <text>`), renders `goal.md` as the turn input prompt, and immediately starts **Goal round 1** asynchronously once the agent is idle.
2. **Automatic Follow-Up Rounds:** After each completed `agent.turn`, `s0lite/goal` automatically schedules the next round as long as the goal remains `active`.
3. **Subcommands:**
   - `/goal` — show current goal state and text
   - `/goal pause` / `finish` / `fail` — update the goal state (an already running round may finish reporting; queued rounds are canceled)
   - `/goal resume` — reactivate a paused goal and immediately schedule the next round
   - `/goal clear` — remove the goal from the chat
   - `/goal edit` — prefill `/goal <text>` into the input box
   - `/goal limit [<n>]` — show or persist the round limit in `config.json` (`goal.limit`, default `50`)
4. **Automatic Pause Conditions:**
   - Turn error, cancellation (`Ctrl+C`), or pause
   - **Stall detection:** `2` consecutive rounds without any tool call
   - **Round limit:** reaching the configured `goal.limit` (default `50`)
   - Pending user input or an active `/wait` skips scheduling the next round rather than interrupting you (it does not auto-resume when `/wait` ends; send a message or run `/goal resume` to continue).
5. **Scope Note:** `/goal` only drives the autonomous `agent.turn` loop. It does **not** automatically run a full delivery/harness workflow (code review gate, `./scripts/quality-gate.sh`, or Git commits) unless your goal prompt explicitly instructs the agent to perform those steps.

### Additional / Niche Commands

- **Context & History:** `/context`, `/title`, `/redraw`, `/transcript`, `/cleanup [<days>]`
- **Control & Tools:** `/message [--queue] <t>`, `/params [<k>=<v>]`, `/wait <min>`, `/terminals [kill ...]`, `/image <path>`, `/search <query>`
- **Display & Automation:** `/verbosity`, `/statusline`, `/tips`, `/sessions`, `/acp`, `/pipe`, `/init [shared]`, `/reload`

---

## 4. Reading the Status Bar

At the bottom of an interactive session, the status bar continuously reports context, usage, and limits:

| Item | Meaning | Example |
|---|---|---|
| `cwd` / `branch` | Working directory & active Git branch | `s0lite (main)` |
| `context` | Used context tokens & fill percentage | `⊞ 82K (41%)` |
| `input` / `output` | Sent & received session tokens | `↓ 120K ↑ 8.4K` |
| `token_cache` | Cache reads (and cache share of input+cache) | `⟲ 64M (93%)` |
| `cost` | Session cost; once reviews run, split as `<session>/<review>` | `¤ 20.29 $/< 0.01 $` |
| `limits` | Consumed provider quota | `⏱ 5h:23% Wk:49%` |

Order and visibility can be customized via `/statusline` or `status.order` / `status.off` in `config.json` (see [Configuration Reference](configuration.md)).

---

## 5. Voice Dictation (`s0lite/voice`)

Requires a local transcription server (background setup: [docs/voice-server.md](voice-server.md); optional desktop status and control helper: [System Tray Applet](voice-server.md#6-system-tray-applet-status-start-stop-restart) at `scripts/s0lite-voice-applet.py`).

Inside the interactive prompt (outside `KeysOnly` dialogs and active turns):

- **`F5` (idle):** Saves current draft, starts PCM recording (`16000 Hz`, mono), and streams transcription live into the input box.
- **`F5` or `Enter` (recording active):** Cleanly ends recording, finalizes with `beam=3`, and places the text into the input box without immediately submitting (`400 ms` Enter guard).
- **`Esc` or `Ctrl+C`:** Cancels recording/transcription and restores the previous draft.

---

## 6. Customizing Prompts

All built-in prompts (`system.md`, `compaction.md`, `steer.md`, `goal.md`, etc.) can be overridden without rebuilding:

- **Global:** `~/.s0lite/config/.s0lite/prompts/<name>.md`
- **Project-local (after `/trust`):** `<project>/.s0lite/prompts/<name>.md`
- **Isolated session (`--isolated`):** `~/.s0lite/chats/<id>/prompts/<name>.md`

Which prompt loads in which phase is described in the [Architecture Prompt Lifecycle](architecture.md#6-prompt-lifecycle-assetsprompts).

---

## 7. Common Issues & Solutions

- **Cost indicator shows `unknown` (e.g., `20.19 $/unknown`):** The active model is missing from the pricing table. Fix: add an alias or pricing entry under `pricing` in `config.json` (see [Configuration Reference](configuration.md)) or add it to `assets/prices.json`.
- **Project-local `.s0lite/` config or `AGENTS.md` is ignored:** The project directory is not yet trusted. Run `/trust` inside the project directory.
- **`git push` / `gh pr` is blocked in `terminal`:** `s0lite/review` is running in `enforce` mode and expects a passing `review_verify` against current `HEAD`. Check with `/review status` or switch via `/review mode assist`.
- **Self-update stays silent in a dev checkout:** Intended — whenever `.git` or `go.mod` exists above the binary, `s0lite/update` disables updates automatically.

---

## 8. Using MCP Servers & Code-Mode

1. **Configure:** Add servers globally in `~/.s0lite/mcp.json` (`0600`) or project-locally in `.s0lite/mcp.json` (requires `/trust`). For long-running tools, set an optional per-server `timeout_seconds` (default `60s`; timeouts return HTTP `504`). Run `/reload` after edits in an active session.
2. **Inspect status & tools:**
   - `/mcp status` — displays status and URL of the local bridge (`127.0.0.1`).
   - `/mcp servers` — lists configured servers with trust status (`trusted` / `untrusted`).
   - `/mcp tools <server>` — fetches the available tools for that server.
3. **OAuth2 login (for HTTP servers with an `oauth` block):**
   - `/mcp login <server>` opens the browser for PKCE login; `/mcp logout <server>` deletes the local token.
4. **Code-Mode in `terminal`:** `S0LITE_BRIDGE_URL` and `S0LITE_BRIDGE_TOKEN` are available inside the `terminal` tool, e.g.:
   ```bash
   curl -sS -H "Authorization: Bearer $S0LITE_BRIDGE_TOKEN" \
     "$S0LITE_BRIDGE_URL/mcp/servers/<server>/tools"
   ```

## Context & Token Efficiency

- **`/compact` anchor:** Compaction preserves the initial user prompt (`anchor_initial_task` in store metadata, redacted before truncation), recent user messages, and a bounded Git snapshot inside an `<anchor>` block.
- **`/context` header:** Displays active `skills <mode> (<count>)`, `tool-warn <threshold>`, and warns inline when a loaded `AGENTS.md` file exceeds 150 lines.
- **Configuration:** See [Configuration Reference](configuration.md#context--token-efficiency-context-skills-routercache_guard) to tune or opt out of `context.*`, `skills.*`, or `router.cache_guard.*`.

## Long-Term Memory (Opt-In)

`s0lite` includes a decoupled, opt-in long-term memory subsystem (`internal/plugins/memory`) backed by any interchangeable MCP adapter. It is disabled by default (`memory.enabled: false`).

- **MCP server reservation:** The configured `memory.server` (default `"memory"`) is reserved for the memory plugin and filtered out of the generic MCP bridge (HTTP `403`), even when `memory.enabled` is `false`.
- **Tools:** Required adapter tools are registered as `memory_recall`, `memory_remember`, `memory_forget`, `memory_list`, and `memory_get`. Optional tools (`memory_update`, `memory_consolidate`, `memory_health`) are registered only when advertised by the adapter.
- **Write gate & safety:** `write_policy` defaults to `"confirm"`; `"auto"` is accepted only from global `~/.s0lite/config/.s0lite/config.json` (repo configs may only tighten to `"confirm"`). `memory_consolidate` is strictly read-only (`dry_run: true`). Truth-Tier hierarchy: `Sourcecode > Repo-Doku > Memory`.
- **Reference adapter:** A standalone, dependency-free Markdown MCP adapter supporting a writable central brain (`--root`) plus repeatable read-only legacy sources (`--source`) lives under `examples/memory-mcp-markdown/`.
- **Details:** See [Configuration Reference](configuration.md#memory-memory), [Design](memory-design.md), [v1 Spec](memory-spec-v1.md), and [Implementation Plan](plans/memory-v1-plan.md).
