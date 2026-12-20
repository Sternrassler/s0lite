# Contributing to s0lite

Thank you for your interest in contributing to `s0lite`.

## Core Principles

- **Zero external dependencies:** `go.mod` must remain free of third-party `require` directives — only the Go standard library (`go1.26+`) is allowed.
- **Single binary:** All embedded prompts, pricing tables, and default configs live in `assets/` via `embed.FS`.
- **Small, focused changes:** Keep pull requests scoped to a single fix or feature with matching unit tests.
- **No secrets in git:** Never commit API keys, tokens, real `.env` files, or personal chat transcripts.

## Development Workflow

1. Fork the repository and create a branch from `main`.
2. Build and test locally:
   ```bash
   go build -o ./s0lite ./cmd/s0lite
   ./scripts/quality-gate.sh --fast
   ```
3. Before opening a pull request, run the full merge gate:
   ```bash
   ./scripts/quality-gate.sh
   ```
   This verifies `gofmt`, zero external dependencies in `go.mod`, `go vet ./...`, and `go test -race ./...` (plus `govulncheck` if installed).
4. If you modify `scripts/benchmark-agents.py`, also run:
   ```bash
   python3 -m unittest -v scripts/test_benchmark_agents.py
   ```
5. Update relevant documentation under `docs/` and `README.md` when behavior or configuration changes.

## Pull Requests

- Reference any related issue.
- Clearly describe **what** changed, **why** it changed, and **how** it was verified.
- Ensure CI (`CI Quality Gates`) passes on your branch.

For deeper architecture and plugin details, see [docs/development.md](docs/development.md).
