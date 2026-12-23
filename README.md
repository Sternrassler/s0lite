# s0lite

[![CI Quality Gates](https://github.com/Sternrassler/s0lite/actions/workflows/ci.yml/badge.svg)](https://github.com/Sternrassler/s0lite/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/Sternrassler/s0lite)](https://github.com/Sternrassler/s0lite/releases)
[![Go 1.26+](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: MIT](https://img.shields.io/badge/License-MIT-green.svg)](LICENSE)

Lean, extensible terminal coding agent for LLM-assisted software development — delivered as a **zero-dependency single binary in Go (`go1.26+`)**. `s0lite` is a Go adaptation of [a0lite](https://github.com/agent0ai/a0lite) (full comparison and rationale: [docs/a0lite-erweiterungen.md](docs/a0lite-erweiterungen.md)):

- **Different:** Ported from Python/`uv` to a zero-dependency single binary in Go (`go1.26+`, standard library only); zero-rebuild customization via `.s0lite/prompts/`, `.s0lite/skills/`, and `.s0lite/mcp.json` (Code-Mode bridge) instead of runtime `.py` scripts.
- **Added:** Ephemeral auto-model tiering (`s0lite/router`), built-in code review gate (`s0lite/review`), project trust (`/trust`) with `os.Root` symlink containment, secret redaction, provider usage/rate-limit display (`<session>/<review>`), spill-to-file offloading for large terminal outputs, local voice dictation (`s0lite/voice`), and Gemini Google Search grounding (`s0lite/websearch`: `/search` & `web_search`).
- **Removed / not ported:** Python/`uv` runtime, dynamic runtime `.py` extension execution (compile-time Go plugins only; zero-rebuild customization via prompts, skills, and MCP), and direct upstream self-update (`a0lite` upstream URL replaced with configurable `release.json` feed).

## Overview

- **Zero-Dependency Single Binary:** Pure Go standard library; all prompts, pricing tables, and default configs are embedded via `embed.FS`.
- **Multi-Provider & Routing:** Built-in adapters for `anthropic`, `codex`, `gemini`, and `kimi` including OAuth/Device-Code login plus ephemeral auto-model tiering (`s0lite/router`).
- **Modular Kernel:** 30 core extensions and 16 bundled `s0lite/*` plugins wired through `HookRegistry` and `PluginRegistry`.
- **Quality & Security:** Project-local trust (`/trust`), secret redaction in chat logs, `os.Root` symlink containment, and an integrated code review gate (`s0lite/review`).

![s0lite System Architecture](docs/diagrams/architecture.svg)

> Interactive Archify diagram: [docs/diagrams/architecture.html](docs/diagrams/architecture.html)

---

## Quickstart

```bash
# Option 1: Install prebuilt release binary (Linux amd64/arm64, verifies SHA-256)
# 1) Download to a fresh temp file and inspect first (pin commit SHA to the desired release):
tmp_inst="$(mktemp)" && curl -fsSL -o "$tmp_inst" https://raw.githubusercontent.com/Sternrassler/s0lite/16b9fa7edde8ae006601d2690a34baee5999bec0/scripts/install.sh && less "$tmp_inst"
```

```bash
# 2) Execute only after inspecting, then clean up:
sh "$tmp_inst" && rm -f "$tmp_inst"
```

```bash
# Option 2: Install directly via Go (requires Go 1.26+)
go install github.com/Sternrassler/s0lite/cmd/s0lite@latest
```

```bash
# Option 3: Build from a local checkout (sets version ldflags and updates ~/.s0lite/bin/s0lite + ./s0lite atomically)
./scripts/build-local.sh
```

```bash
# Start an interactive session:
~/.s0lite/bin/s0lite   # with Option 2: "$(go env GOPATH)/bin/s0lite"
```

1. Set a provider key via environment/`.env`, or sign in inside the chat with `/provider` (OAuth/Device-Code for `codex` / `kimi`).
2. Essential everyday commands: `/model`, `/reasoning`, `/compact`, `/new`, `/review`, `/router`, `/help`.
3. The bottom status bar displays context usage (`⊞ 82K (41%)`), cache hit rate (`⟲ 64M (93%)`), costs (`¤ <session>/<review>`), and provider rate limits.
4. **Runtime tip:** `s0lite` runs without Python, but having `python3` available on the target machine saves tokens and round trips on data processing and complex file edits (see [User Guide](docs/user-guide.md#1-installation--startup)).
5. **Discovery isolation (opt-in):** Personal/parent `AGENTS.md` and global skills (`~/.agents/skills`) are loaded by default; set `S0LITE_ISOLATE=1` or `context.isolate: true` to restrict discovery to `cwd` (see [Configuration](docs/configuration.md#3-chat-persistence-privacy--context)).
6. **Long-term memory (opt-in):** Decoupled MCP-backed memory plugin (`internal/plugins/memory`, disabled by default). Configure `memory.*` in `~/.s0lite/config/.s0lite/config.json` and pair with any compliant MCP adapter such as `examples/memory-mcp-markdown` (see [Configuration](docs/configuration.md#memory-memory)).

---

## Documentation

| Document | Contents |
|---|---|
| [User Guide](docs/user-guide.md) | Installation, CLI flags, provider setup, slash commands, status bar, voice dictation, troubleshooting |
| [Configuration Reference](docs/configuration.md) | `~/.s0lite` & `.s0lite`, trust hierarchy, `.env` security, `router`, `review`, `pricing`, `update`, `voice`, `websearch` |
| [System Architecture](docs/architecture.md) | Core package layout, agent/hook lifecycle, tool execution, security model |
| [Plugins & Extensions](docs/plugins/README.md) | Dedicated per-plugin documentation (Architecture, Usage, Setup & Configuration) for all 18 bundled plugins & MCP integrations |
| [Extensions vs. a0lite](docs/a0lite-erweiterungen.md) | Detailed breakdown of what changed, what was added, and why compared to upstream `a0lite` |
| [Developer Guide](docs/development.md) | Build, `./scripts/quality-gate.sh`, extension/plugin development, zero-rebuild path, maintaining `assets/` |
| [Voice Server](docs/voice-server.md) | Setting up the local transcription server (`faster-whisper`) as a `systemd --user` service & optional tray applet |
| [NFR Profile](docs/nfr/profil-und-szenarien.md) | Non-functional quality goals, risk scenarios, and verification requirements |
| [Agent Token Benchmark](docs/benchmarks/agent-token-benchmark.md) | Sequential token, runtime, and cost comparison (`s0lite` before/after, `pi`, `agy`, `codex`, `claude`) |
| [Multi-Model Benchmark](docs/benchmarks/multi-model-benchmark.md) | Cross-agent & cross-model comparison across 12 agent/model combinations |

### Benchmark Summary

> **Highlight (Performance & Token Efficiency):** `s0lite` is the only multi-provider agent to pass all tasks across every tested model (`3/3` on `gemini-4-hydrogen`, `gemini-4-neon`, and `codex/gpt-6.2-sol`) — running more than twice as fast as `pi` and `agy` on `gemini-4-neon` (`86.1 s` vs. `192.3 s` / `229.4 s`) while using less than one fifth of `codex`'s input token volume on `gpt-6.2-sol` (`86,990` vs. `523,547` tokens).

In the sequential 3-task benchmark (`log_pipeline`, `go_bugfix_feature`, `repo_audit_refactor`, 2 repetitions each), `s0lite` leads on complex tasks via minimal tool round trips (`3–5` vs. up to `59` for `pi`) and low output token consumption (`17,298` tokens; `$0.3756` total cost on `gemini-4-hydrogen`); the main remaining optimization lever is the base input footprint (`261,700` input tokens vs. `97,329` for `pi`). Details: [Agent Token Benchmark](docs/benchmarks/agent-token-benchmark.md) · [Multi-Model Benchmark](docs/benchmarks/multi-model-benchmark.md) (12 agent-model combinations across `s0lite`, `pi`, `agy`, `codex`, `claude`).

### Interactive Diagrams (`docs/diagrams/`)

- **System Architecture:** [architecture.html](docs/diagrams/architecture.html) ([SVG](docs/diagrams/architecture.svg))
- **Turn, Hook & Tool Lifecycle:** [turn-and-hooks.html](docs/diagrams/turn-and-hooks.html) ([SVG](docs/diagrams/turn-and-hooks.svg))
- **Review Gate & Delivery Guard:** [review-gate.html](docs/diagrams/review-gate.html) ([SVG](docs/diagrams/review-gate.svg))
- **Prompt Lifecycle & Override Chain:** [prompt-lifecycle.html](docs/diagrams/prompt-lifecycle.html) ([SVG](docs/diagrams/prompt-lifecycle.svg))
- **MCP Client, OAuth2 & Code-Mode Bridge:** [mcp-code-mode.html](docs/diagrams/mcp-code-mode.html) ([SVG](docs/diagrams/mcp-code-mode.svg))
- **Extensions vs. a0lite:** [a0lite-extensions.html](docs/diagrams/a0lite-extensions.html) ([SVG](docs/diagrams/a0lite-extensions.svg))

---

## Developer Verification

```bash
./scripts/quality-gate.sh --fast   # gofmt, zero-dependency check, go vet, go test ./...
./scripts/quality-gate.sh          # full gate including race detector & govulncheck
```

## Contributing & Security

- Contributions are welcome — see [CONTRIBUTING.md](CONTRIBUTING.md).
- To report a security issue, see [SECURITY.md](SECURITY.md).
- Licensed under the [MIT License](LICENSE).
