# s0lite User Guide

> **Scope note:** This document focuses on the `s0lite` core runtime. For individual bundled plugins and MCP integrations (Architecture, Usage, Setup & Configuration), see [`docs/plugins/README.md`](plugins/README.md).

`s0lite` is a lean, extensible terminal agent for LLM-assisted software development. This guide covers installation, initial setup, everyday commands, the status bar, voice dictation, MCP Code-Mode, and common troubleshooting steps.

---

## 1. Installation & Startup

Supported platforms are **Linux (`amd64`/`arm64`)** and **macOS (`darwin/amd64`, `darwin/arm64`)** (`CGO_ENABLED=0`; see [ADR 0001](adr/0001-platform-support.md)). Prebuilt SHA-256-verified binaries for all four targets (`s0lite_linux_amd64`, `s0lite_linux_arm64`, `s0lite_darwin_amd64`, `s0lite_darwin_arm64`) are published via GitHub Releases (`release.json` + `SHA256SUMS`), installable via `scripts/install.sh`, and supported by `/update` (`s0lite/update`). Building from source requires **Go 1.26+** (zero external module dependencies); at runtime, the compiled binary only requires a POSIX shell (`bash`/`zsh`).

> **Tip for reducing tokens and cost (`python3`):** `s0lite` works on systems without Python (the model falls back automatically to standard shell tools like `awk`, `sed`, `grep`, or `jq`). However, when `python3` is available on the target machine, the agent can perform data filtering, JSON processing, and complex multi-line file edits in a single script block rather than multiple error-prone shell attempts — cutting round trips, lowering token consumption, and avoiding raw data dumps in context. `s0lite` also automatically offloads large `terminal` outputs above `4000` characters to a session temp file (spill-to-file), keeping only a compact preview and file path in context; temp files are automatically removed at session end (configurable via `terminal.spillChars` / `S0LITE_TERMINAL_SPILL_CHARS`).

```bash
# Install the latest prebuilt release binary (Linux & macOS amd64/arm64, SHA-256 verified):
curl -fsSL https://raw.githubusercontent.com/Sternrassler/s0lite/main/scripts/install.sh | sh

# Or build from a local checkout into ~/.s0lite/bin (and ./s0lite) with version ldflags:
./scripts/build-local.sh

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
| `s0lite --max-steps=<n>` | Sets the maximum number of agent loop steps per turn (`<= 0` = unlimited, default `200`; overrides `S0LITE_MAX_STEPS` and `agent.maxSteps`) |
| `s0lite resume <id> [cmd]` | Resumes a saved chat |
| `s0lite -v` / `--version` | Prints the version |
| `s0lite -h` / `--help` | Prints CLI flags and all registered commands |

Single commands also work non-interactively, e.g., `s0lite info`, `s0lite update check`, `s0lite pipe --check`, `s0lite acp`, or `s0lite message "Hello"`.

> **Discovery isolation (opt-in):** To skip personal/parent `AGENTS.md` files and global/parent skill roots (`~/.agents/skills`), start with `S0LITE_ISOLATE=1` or set `context.isolate: true` in `config.json`. See [Configuration Reference](configuration.md#3-chat-persistence-privacy--context).

---

## 2. Setting Up Providers

`s0lite` supports multiple providers side by side (`anthropic`, `codex`, `gemini`, `kimi`, and OpenAI-compatible endpoints):

- **API keys:** Set via environment variables or `.env` in `~/.s0lite/config/.s0lite/.env`.
- **OAuth / Device-Code:** Interactive login flows are available via `/provider` (or on first use for `codex`) for `anthropic` (Claude Pro/Max subscription), `codex` (OpenAI Codex subscription), `gemini` (`API-Key`, `Standard-Google-OAuth` PKCE stored in `.env`, and `Google AI Ultra Subscription` PKCE + DPoP + ID-Token stored in `<S0LITE_HOME>/auth/google-ai-ultra.json` using the Google Interactions API; direct presets `gemini-oauth` and `google-ai-ultra` are also available), and `kimi` (Kimi subscription).
- **Google OAuth / Google AI Ultra Client Configuration:** Google PKCE flows (`gemini` OAuth / Ultra, `gemini-oauth`, `google-ai-ultra`) require `GOOGLE_OAUTH_CLIENT_ID` and `GOOGLE_OAUTH_CLIENT_SECRET` in `.env` or the environment. Optionally, Google AI Ultra can override these via `GOOGLE_AI_ULTRA_CLIENT_ID` and `GOOGLE_AI_ULTRA_CLIENT_SECRET`.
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
| `/router [<subcmd>]` | Control ephemeral auto-model tiering (`status`, `auto`, `hint`, `off`, `set <tier>`, `reset`, `statusline on\|off`, `check`, `test <prompt>`) |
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
- **Display, Telemetry & Automation:** `/verbosity`, `/statusline`, `/stats`, `/tips`, `/sessions`, `/acp`, `/pipe`, `/init [shared]`, `/reload`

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

Local push-to-talk voice dictation is documented in [`docs/plugins/voice.md`](plugins/voice.md) (server setup: [`docs/voice-server.md`](voice-server.md)).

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

Configuring and calling external MCP servers via the Code-Mode bridge is documented in [`docs/plugins/mcp.md`](plugins/mcp.md).

## Context & Token Efficiency

- **`/compact` anchor:** Compaction preserves the initial user prompt (`anchor_initial_task` in store metadata, redacted before truncation), recent user messages, and a bounded Git snapshot inside an `<anchor>` block.
- **`/context` header:** Displays active `skills <mode> (<count>)`, `tool-warn <threshold>`, and warns inline when a loaded `AGENTS.md` file exceeds 150 lines.
- **Configuration:** See [Configuration Reference](configuration.md#context--token-efficiency-context-skills) for `context.*` and `skills.*`, and [`docs/plugins/router.md`](plugins/router.md) for `router.cache_guard.*`.

## Long-Term Memory (Opt-In)

Long-term memory commands, tools, and opt-in setup are documented in [`docs/plugins/memory.md`](plugins/memory.md).

