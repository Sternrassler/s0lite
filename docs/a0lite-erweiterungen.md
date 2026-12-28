# s0lite Extensions Compared to a0lite

This document details all structural, functional, and security extensions in `s0lite` compared to upstream [a0lite](https://github.com/agent0ai/a0lite) (Python/`uv`) — including concrete technical implementations and rationale.

![s0lite Extensions vs. a0lite](diagrams/a0lite-extensions.svg)

> Interactive Archify diagram: [docs/diagrams/a0lite-extensions.html](diagrams/a0lite-extensions.html)

---

## Overview: Delta `a0lite` → `s0lite`

| Area | `a0lite` (Baseline) | `s0lite` (Extension) |
|---|---|---|
| Runtime & Packaging | Python + `uv` + external packages (`pyproject.toml`, `uv.lock`) | Go `1.26+` single binary (`CGO_ENABLED=0`, Linux & macOS `amd64`/`arm64`) with zero external `go.mod` dependencies + `embed.FS` |
| Bundled Plugins | 11 (`acp`, `anthropic`, `codex`, `gemini`, `goal`, `heal`, `image`, `pipe`, `tips`, `transcript`, `update`) | 19 (**+8 new:** `router`, `review`, `mcp`, `memory`, `websearch`, `stats`, `voice`, `kimi`; zero cross-plugin/extension coupling) |
| Core Runtime Plugins | 28 core extensions | 30 core runtime plugins (27 core extensions across `internal/extensions/{,tui,session,compact}` + 3 core subsystems: `terminal`, `chat`, `agent`) |
| Security & Isolation | Basic trust flag | `/trust` + `os.Root` symlink containment, `SanitizedChildEnv`, secret redaction (`internal/redact`), `0600` tokens |
| Context & Process Protection | Direct terminal output | Automatic spill-to-file (`/tmp/s0lite-out-*/out-*.txt`) + chat retention (`cleanup`) |
| Isolated LLM Calls | Main transcript only | `llm.Client.CompleteIsolated` without mutating chat history |
| Prompt & Verification | Default `system.md` | CLI/script prioritization + persisted multi-agent/multi-model benchmark (`scripts/benchmark-agents.py`) |

---

## 1. Architecture & Runtime Foundation

### Go `1.26+` Zero-Dependency Single Binary + `embed.FS`
- **Path:** `go.mod`, `cmd/s0lite/`, `assets/`
- **What's new:** Full port from Python/`uv` to Go using exclusively the Go standard library. All 13 prompts (`assets/prompts/*.md`), pricing tables (`assets/prices.json`), default configs, and tips are compiled directly into the binary via `embed.FS`.
- **Rationale:**
  - **Zero runtime dependencies:** A single copyable binary runs without a Python interpreter, virtualenvs, or package managers.
  - **Minimal supply-chain surface:** Zero third-party modules reduce attack surface, build drift, and maintenance overhead.
  - **Fast cold start:** Noticeable benefit for short CLI invocations, `pipe` calls, and isolated sub-sessions.

---

## 2. Five New Plugins (`internal/plugins/`)

### 2.1 Ephemeral Auto-Model Tiering (`s0lite/router`)
- **Path:** `internal/plugins/router/`
- **What's new:** Configurable model/reasoning tiers (1–4) with `auto` or `hint` mode, controlled via the `switch_model_tier` agent tool and `/router` command. Tier switches apply ephemerally to the current turn/context and never overwrite persistent `config.json`.
- **Rationale:** Routine lookups need neither expensive frontier models nor high reasoning budgets, while architecture, refactoring, or security work benefits from stronger models. Ephemeral routing optimizes cost and latency per step without configuration drift.

### 2.2 Integrated Code Review Gate & Delivery Guard (`s0lite/review`)
- **Path:** `internal/plugins/review/`
- **What's new:** Four native review tools (`review_scope`, `review_run`, `review_verify`, `review_plan` — parallel, extensible Goldfish plan-review lenses via `CompleteIsolated`) for mandatory review stages (0–3), isolated review cascade via `CompleteIsolated`, atomic publishing of `record.json`, `diff.patch`, and `review-r<N>.md`, plus a fail-closed verify gate against `HEAD`. In `enforce` mode, a `Before("tools.invoke")` delivery guard blocks external delivery commands (`git push`, `gh pr create|merge|ready`, `gh release ...`) until a valid `review_verify` passes.
- **Rationale:** Self-review inside the same conversation is prone to confirmation bias. An isolated reviewer run with a Git/cryptographically verified gate ensures reproducible quality before external delivery.

### 2.3 MCP Client, OAuth2-PKCE & Code-Mode Bridge (`s0lite/mcp`)
- **Path:** `internal/plugins/mcp/`, `internal/mcp/`, `internal/auth/`
- **What's new:**
  - **MCP Transports (`internal/mcp/`):** `StdioTransport` (warm subprocesses via `lifecycleCtx`) and `HTTPTransport` (Streamable HTTP JSON + SSE with request-ID matching).
  - **Central OAuth2 Manager (`internal/auth/`):** PKCE (`S256`), `ExtraAuthParams` (e.g., `access_type=offline`), automatic token refresh under per-provider mutex, atomic `0600` storage.
  - **Local Code-Mode Bridge (`internal/plugins/mcp/`):** Injects `S0LITE_BRIDGE_URL` and `S0LITE_BRIDGE_TOKEN` into terminal child processes so scripts can call MCP tools via `/mcp/servers` and `/mcp/servers/{name}/call` without loading all tool schemas into the LLM context. Includes environment presets (e.g., `S0LITE_STITCH_MCP_URL`).
- **Rationale:** Traditional MCP bloats the system prompt with dozens of tool schemas and inflates base input costs per turn. Code-Mode keeps the prompt lean and ensures real OAuth tokens never leave the `s0lite` process.

### 2.4 Local Voice Dictation (`s0lite/voice`)
- **Path:** `internal/plugins/voice/`, `scripts/s0lite-voice-applet.py`, `docs/voice-server.md`
- **What's new:** Direct terminal voice input (`F5` hotkey) backed by a local `faster-whisper` transcription server (`systemd --user`), with a `400 ms` Enter guard against accidental submission and an optional desktop tray applet.
- **Rationale:** Fast dictation of longer prompts or reviews entirely on local hardware — without sending audio data to external cloud services (privacy & latency).

### 2.5 Kimi / Moonshot Provider (`s0lite/kimi`)
- **Path:** `internal/plugins/kimi/`
- **What's new:** Dedicated provider adapter for Kimi/Moonshot with device-code authentication and integration of the Kimi usage endpoint for rate-limit/quota reporting.
- **Rationale:** Expands provider independence (especially as a cost-effective option and additional independent reviewer in the cross-vendor review cascade).

---

## 3. New Core Extensions & Kernel Enhancements

### 3.1 Exact Cost, Token & Rate-Limit Telemetry (`usage` + `internal/usage/`)
- **Path:** `internal/extensions/compact/usage.go`, `internal/usage/`, `assets/prices.json`
- **What's new:** Custom `Decimal` arithmetic (no IEEE-754 float drift) backed by the embedded `assets/prices.json` pricing table (with config override). Provides 5 statusline items (`input`, `output`, `token_cache`, `cost` split as `<session>/<review>`, `limits`) and persists `usage` per chat in `~/.s0lite/chats/<id>/meta.json`.
- **Rationale:** Makes token consumption, prompt-cache hit rate, and real USD costs inspectable in real time and after each session — a core foundation for cost control and benchmarks.

### 3.2 Git Branch Statusline (`branch`)
- **Path:** `internal/extensions/session/branch.go`
- **What's new:** Displays the active Git branch of the working directory directly in the status bar (hardened via `os.Root` / canonical paths).
- **Rationale:** Prevents branch mix-ups when working across multiple branches without extra shell checks.

### 3.3 Project Trust (`/trust`), `os.Root` Symlink Containment & Env Sanitization
- **Path:** `internal/core/trust.go`, `internal/core/config.go`
- **What's new:** Project-local `.s0lite/` directories (config, `.env`, prompts, skills, extensions) are only loaded after explicit approval in `~/.s0lite/trust.json` via `/trust`. File and branch reads use Go `os.Root` to prevent symlink escapes. `SanitizedChildEnv` strips risky variables (`LD_PRELOAD`, `BASH_ENV`, `S0LITE_HOME`, `S0LITE_SESSION`) and keeps `.env` secrets out of terminal child processes.
- **Rationale:** Prevents untrusted repositories from executing malicious project configs, exploiting symlinks, or leaking credentials into shell subprocesses.

### 3.4 Secret Redaction & Chat Retention (`internal/redact/`, `cleanup`)
- **Path:** `internal/redact/`, `internal/chat/redact.go`, `internal/chat/retention.go`
- **What's new:** Automatic redaction of known secret patterns before persisting chat messages and scrollback, plus the `cleanup` command for removing inactive chats after a retention period (default: 7 days).
- **Rationale:** Minimizes the risk of accidentally printed tokens remaining in plaintext under `~/.s0lite/chats/` and enforces data minimization technically.

### 3.5 Terminal Spill-to-File (`internal/terminal/`)
- **Path:** `internal/terminal/`
- **What's new:** When terminal output exceeds line/character limits, full output is automatically written to `/tmp/s0lite-out-<id>/out-<n>.txt`; the agent receives only compact head/tail snippets and the file path.
- **Rationale:** Prevents large build, log, or `rg` outputs from flooding the context window, inflating input tokens, or triggering premature compaction.

### 3.6 Isolated LLM Calls (`llm.Client.CompleteIsolated`)
- **Path:** `internal/llm/`
- **What's new:** Lets plugins perform standalone LLM requests (including a separate usage hook like `review.usage`) without mutating the active chat transcript or agent state.
- **Rationale:** Prerequisite for clean auxiliary and review calls whose prompts and intermediate responses must not pollute the main conversation context.

### 3.7 CLI-First System Prompt & Multi-Agent Benchmark
- **Path:** `assets/prompts/system.md`, `scripts/benchmark-agents.py`, `docs/benchmarks/agent-token-benchmark.md`, `docs/benchmarks/multi-model-benchmark.md`
- **What's new:** Updated `system.md` to explicitly favor deterministic scripts, CLI tools, and automated checks over manual LLM editing, accompanied by a reproducible sequential benchmark suite comparing `s0lite` against `pi`, `agy`, `codex`, and `claude` across multiple models.
- **Rationale:** Measurably reduces tool round trips and output tokens on multi-step codebase/data tasks and makes future prompt or context changes objectively verifiable.

> **Note on Zero-Rebuild Extensibility:** How to add custom prompts (`.s0lite/prompts/`), skills (`.s0lite/skills/`), and external tools via the MCP Code-Mode bridge (`.s0lite/mcp.json`) without recompiling is documented in [docs/development.md — Section 6](development.md#6-extending-without-rebuilding-zero-rebuild-path).
