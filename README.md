# s0lite

> Lightweight, single-binary, zero-dependency CLI coding agent written in Go (`go1.26+`).

`s0lite` builds on the minimalist design philosophy of [`a0lite`](https://github.com/agents/a0lite) — thank you to the `a0lite` authors for the inspiring foundation — and extends it into a standalone Go binary with strict trust boundaries, modular plugins, and optional MCP integrations. See [Extensions vs. a0lite](docs/a0lite-erweiterungen.md) for the detailed delta.

## Highlights

- **Single binary, zero external Go dependencies** (`CGO_ENABLED=0`, Linux & macOS `amd64`/`arm64`, `embed.FS` for prompts, prices, and defaults)
- **Lean core + 19 decoupled plugins** (`internal/plugins/*`), enforced by stdlib AST architecture fitness tests
- **Multi-provider & ephemeral model tiering** (Anthropic, Codex, Gemini, Kimi, plus optional `s0lite/router`)
- **Built-in quality & trust controls** (`os.Root` containment, `/trust` gating, secret redaction, optional `s0lite/review` gate)
- **Opt-in MCP Code-Mode bridge & long-term memory** without bloating the default system prompt
- **Strong token efficiency & speed** across models (see [benchmarks](docs/benchmarks/agent-token-benchmark.md))

## Quickstart

Prebuilt release binaries with SHA-256 verification are published for **Linux (`amd64`, `arm64`)** and **macOS (`darwin/amd64`, `darwin/arm64`)**:

```bash
# Option 1: Install prebuilt release binary (Linux & macOS amd64/arm64, SHA-256 verified)
curl -fsSL https://raw.githubusercontent.com/Sternrassler/s0lite/main/scripts/install.sh | sh

# Option 2: Install from source via Go (requires Go 1.26+)
go install github.com/Sternrassler/s0lite/cmd/s0lite@latest

# Option 3: Build from a local checkout (sets version ldflags and updates binary atomically)
./scripts/build-local.sh

# Start an interactive session
s0lite
```

For GitHub Release downloads (`SHA256SUMS` / `release.json`), self-update (`/update`), and CLI flags, see the [User Guide](docs/user-guide.md).

## Documentation

| Document | Contents |
|---|---|
| [User Guide](docs/user-guide.md) | Core installation, CLI flags, slash commands, status bar, troubleshooting |
| [Configuration Reference](docs/configuration.md) | Core config (`<S0LITE_HOME>/config/.s0lite/config.json`), `.env` security, retention, context/skills |
| [System Architecture](docs/architecture.md) | Core package layout, hook bus, turn/tool lifecycle, security model |
| [Architecture Decision Records](docs/adr/0001-platform-support.md) | ADRs 0001–0006 (platform contract, zero deps, explicit DI, hook contract, modularization, fitness ratchets) |
| [Plugins & Extensions](docs/plugins/README.md) | Dedicated per-plugin docs (`Architecture`, `Usage`, `Setup & Configuration`) for all 19 plugins |
| [Extensions vs. a0lite](docs/a0lite-erweiterungen.md) | Detailed comparison against upstream `a0lite` |
| [Developer Guide](docs/development.md) | Build, `./scripts/quality-gate.sh`, developing extensions/plugins, `assets/` |
| [Benchmarks](docs/benchmarks/agent-token-benchmark.md) | Agent token & [multi-model](docs/benchmarks/multi-model-benchmark.md) benchmarks |
| [NFR Profile](docs/nfr/profil-und-szenarien.md) | Non-functional quality goals and risk scenarios |

## Contributing & Security

See [CONTRIBUTING.md](CONTRIBUTING.md) and [SECURITY.md](SECURITY.md).
