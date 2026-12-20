# Changelog

All notable changes to `s0lite` are documented in this file.
Format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and [Semantic Versioning](https://semver.org/).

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
