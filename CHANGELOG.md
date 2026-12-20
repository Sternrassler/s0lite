# Changelog

Alle wesentlichen Änderungen an `s0lite` werden in dieser Datei dokumentiert.

Das Format orientiert sich an [Keep a Changelog](https://keepachangelog.com/de/1.1.0/), die Versionierung folgt [Semantic Versioning](https://semver.org/lang/de/).

## [0.1.0] - 2026-12-20

### Hinzugefügt
- **Zero-Dependency-Single-Binary (Go `1.26+`):** Terminal-Agent auf Basis der Go-Standardbibliothek ohne externe Modulabhängigkeiten (`go.mod`).
- **Provider & Auth:** Unterstützung für `anthropic`, `codex`, `gemini` und `kimi` sowie zentraler OAuth2-PKCE-Manager (`internal/auth/`).
- **MCP & Code-Mode-Bridge (`s0lite/mcp`):** `StdioTransport` und `HTTPTransport` (Streamable HTTP JSON + SSE), lokale Loopback-Bridge (`S0LITE_BRIDGE_URL`, `S0LITE_BRIDGE_TOKEN`), OAuth-Token-Isolation vor Kindprozessen und `/trust`-Prüfung für `.s0lite/mcp.json`.
- **Qualität & Sicherheit:** Integriertes Review-Gate (`s0lite/review`), flüchtiges Auto-Model-Tiering (`s0lite/router`), Projekt-Trust (`/trust`) mit `os.Root`-Symlink-Schutz, Secret-Redaction (`internal/redact/`) und Spill-to-File für große Terminal-Ausgaben.
- **Automatisierung & Voice:** JSONL-`pipe`-Modus (`s0lite/pipe`), ACP-Anbindung (`s0lite/acp`), lokales Voice-Diktat (`s0lite/voice` + Tray-Applet) und Self-Update (`s0lite/update` über `release.json`).
- **Release & Benchmarking:** Multi-Plattform-Release-Workflow (`.github/workflows/release.yml` für `linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`, `windows/amd64` inkl. `SHA256SUMS` und `release.json`), Installer (`scripts/install.sh`) und sequentieller Multi-Agent-/Multi-Model-Benchmark (`scripts/benchmark-agents.py`).

### Geändert
- **Prompt-Budget:** Skill-Beschreibungen im `<skills>`-Prompt-Abschnitt auf 160 Runen begrenzt (`internal/extensions/skills.go`) und `assets/prompts/system.md` um CLI-First-Regel ergänzt.
- **Build & CI:** `internal/core.Version` als `var` für `-ldflags -X`-Injection bereitgestellt; CI- und Release-Workflows auf `go-version: '1.26.x'` (`go1.26.12`) umgestellt.

### Dokumentation
- Vollständige Dokumentation unter `README.md` und `docs/` (Benutzerhandbuch, Konfigurationsreferenz, Systemarchitektur, Entwicklerhandbuch inkl. Zero-Rebuild-Pfad, `a0lite`-Vergleich, Benchmark-Bericht und Archify-Diagramme).
