# s0lite

Schlanker, erweiterbarer Terminal-Agent für LLM-gestützte Softwareentwicklung — als Single-Binary in Go (`go1.26+`, ohne externe Modulabhängigkeiten). `s0lite` ist eine Go-Adaption von [a0lite](https://github.com/agent0ai/a0lite) (alle Details zu den Erweiterungen und Begründungen: [docs/a0lite-erweiterungen.md](docs/a0lite-erweiterungen.md)):

- **Anders:** Portierung von Python/`uv` auf ein Zero-Dependency-Single-Binary in Go (`go1.26+`, nur Standardbibliothek); Erweiterung ohne Rebuild über `.s0lite/prompts/`, `.s0lite/skills/` und `.s0lite/mcp.json` (Code-Mode-Bridge) statt Laufzeit-`.py`-Dateien.
- **Ergänzt:** Flüchtiges Auto-Model-Tiering (`s0lite/router`), integriertes Code-Review-Gate (`s0lite/review`), Projekt-Trust (`/trust`) mit `os.Root`-Symlink-Schutz, Secret-Redaction, Provider-Usage/Limits-Anzeige (`<session>/<review>`), Spill-to-File-Auslagerung großer Terminal-Ausgaben sowie Voice-Diktat (`s0lite/voice`).
- **Entfernt / nicht übernommen:** Python-/`uv`-Laufzeit, dynamische `.py`-Drop-in-Extensions zur Laufzeit, der minimale 552-Token-Prompt-Sockel von `a0lite` (größerer System-/Skill-Kontext durch eingebaute Tools und Guards) sowie ein iOS-/Pocket-Distro-Ziel.

---

## Überblick

- **Zero-Dependency Single-Binary:** Ausschließlich Go-Standardbibliothek, alle Prompts, Preise und Standard-Configs via `embed.FS` eingebettet.
- **Multi-Provider & Routing:** Eingebaute Adapter für `anthropic`, `codex`, `gemini` und `kimi` inkl. OAuth/Device-Code-Login sowie flüchtigem Auto-Model-Tiering (`s0lite/router`).
- **Modularer Kernel:** 30 Basis-Extensions und 16 gebündelte `s0lite/*`-Plugins über `HookRegistry` und `PluginRegistry`.
- **Qualität & Sicherheit:** Projektlokaler Trust (`/trust`), Secret-Redaction in Chat-Logs, `os.Root`-Symlink-Schutz und integriertes Code-Review-Gate (`s0lite/review`).

![s0lite Systemarchitektur](docs/diagrams/architecture.svg)

> Interaktives Archify-Diagramm: [docs/diagrams/architecture.html](docs/diagrams/architecture.html)

---

## Quickstart

```bash
# Option 1: Vorgebautes Release-Binary installieren (Linux amd64/arm64, prüft SHA-256)
# 1) In frische temporäre Datei herunterladen und prüfen (Commit-ID ggf. auf aktuelles Release anpassen):
tmp_inst="$(mktemp)" && curl -fsSL -o "$tmp_inst" https://raw.githubusercontent.com/Sternrassler/s0lite/16b9fa7edde8ae006601d2690a34baee5999bec0/scripts/install.sh && less "$tmp_inst"
```

```bash
# 2) Erst nach eigener Prüfung ausdrücklich ausführen und aufräumen:
sh "$tmp_inst" && rm -f "$tmp_inst"
```

```bash
# Option 2: Direkt per Go installieren (Voraussetzung: Go 1.26+)
go install github.com/Sternrassler/s0lite/cmd/s0lite@latest
```

```bash
# Option 3: Aus lokalem Checkout bauen
mkdir -p ~/.s0lite/bin
go build -o ~/.s0lite/bin/s0lite ./cmd/s0lite
```

```bash
# Interaktive Session starten:
~/.s0lite/bin/s0lite   # bei Option 2: "$(go env GOPATH)/bin/s0lite"
```

1. Provider-Key per Env/`.env` setzen oder im Chat via `/provider` anmelden (OAuth/Device-Code für `codex` / `kimi`).
2. Wichtige Alltagsbefehle: `/model`, `/reasoning`, `/compact`, `/new`, `/review`, `/router`, `/help`.
3. Statuszeile unten zeigt Kontext-Füllgrad (`⊞ 82K (41%)`), Cache-Anteil (`⟲ 64M (93%)`), Kosten (`¤ <session>/<review>`) und Provider-Limits.
4. **Laufzeit-Tipp:** `s0lite` läuft ohne Python, aber ein vorhandenes `python3` auf dem Zielsystem spart bei Datenverarbeitung und komplexen Datei-Edits Tokens und Roundtrips (siehe [Benutzerhandbuch](docs/user-guide.md#1-installation--start)).

---

## Dokumentation

| Dokument | Inhalt |
|---|---|
| [Benutzerhandbuch](docs/user-guide.md) | Installation, Startoptionen, Provider-Setup, wichtigste Slash-Commands, Statuszeile, Voice-Diktat, Troubleshooting |
| [Konfigurationsreferenz](docs/configuration.md) | `~/.s0lite` & `.s0lite`, Trust-Hierarchie, `.env`-Sicherheit, `router`, `review`, `pricing`, `update`, `voice` |
| [Systemarchitektur](docs/architecture.md) | Paketgrenzen, Hook-Bus, Turn-Lifecycle, `CompleteIsolated`, Review-Gate & Sicherheitsgrenzen |
| [Erweiterungen gegenüber a0lite](docs/a0lite-erweiterungen.md) | Detaillierter Vergleich aller neuen Plugins, Extensions, Sicherheits-Guards und Begründungen inkl. Archify-Diagramm |
| [Entwicklerhandbuch](docs/development.md) | Build, `./scripts/quality-gate.sh`, Extension-/Plugin-Entwicklung, Pflege von `assets/` |
| [Voice-Server](docs/voice-server.md) | Lokalen Transkriptions-Server (`faster-whisper`) als `systemd --user`-Dienst & optionales Tray-Applet einrichten |
| [NFR-Profil](docs/nfr/profil-und-szenarien.md) | Verbindliche Qualitätsziele, Risikoszenarien und Nachweisanforderungen |
| [Agent-Token-Benchmark](docs/benchmarks/agent-token-benchmark.md) | Sequentieller Token-, Laufzeit- und Kostenvergleich (`s0lite` vorher/nachher, `pi`, `agy`, `codex`, `claude`) |

### Benchmark-Fazit

> **Highlight (Performance & Tokenverbrauch):** `s0lite` besteht als einziger Multi-Provider-Agent alle Aufgaben auf allen getesteten Modellen (`3/3` auf `gemini-4-hydrogen`, `gemini-4-neon` und `codex/gpt-6.2-sol`) — ist auf `gemini-4-neon` mehr als doppelt so schnell wie `pi` und `agy` (`86,1 s` vs. `192,3 s` / `229,4 s`) und benötigt auf `gpt-6.2-sol` weniger als ein Fünftel des Input-Volumens von `codex` (`86.990` vs. `523.547` Tokens).

Im sequentiellen 3-Aufgaben-Vergleich (`log_pipeline`, `go_bugfix_feature`, `repo_audit_refactor`, je 2 Läufe) liegt `s0lite` bei komplexeren Aufgaben durch minimale Tool-Roundtrips (3–5 statt bis zu 59 bei `pi`) und niedrigen Output-Verbrauch (`17.298` Tokens) vorn (`0,3756 $` Gesamtkosten auf `gemini-4-hydrogen`); der größte verbleibende Kostenhebel ist der Basis-Input-Sockel (`261.700` Input-Tokens vs. `97.329` bei `pi`). Details: [Agent-Token-Benchmark](docs/benchmarks/agent-token-benchmark.md) · [Multi-Model-Benchmark](docs/benchmarks/multi-model-benchmark.md) (12 Agent-Modell-Kombinationen über `s0lite`, `pi`, `agy`, `codex`, `claude`).

### Interaktive Diagramme (`docs/diagrams/`)

- **Systemarchitektur:** [architecture.html](docs/diagrams/architecture.html) ([SVG](docs/diagrams/architecture.svg))
- **Turn-, Hook- & Tool-Lifecycle:** [turn-and-hooks.html](docs/diagrams/turn-and-hooks.html) ([SVG](docs/diagrams/turn-and-hooks.svg))
- **Review-Gate & Delivery-Guard:** [review-gate.html](docs/diagrams/review-gate.html) ([SVG](docs/diagrams/review-gate.svg))
- **Prompt-Lifecycle & Override-Kette:** [prompt-lifecycle.html](docs/diagrams/prompt-lifecycle.html) ([SVG](docs/diagrams/prompt-lifecycle.svg))
- **MCP-Client, OAuth2 & Code-Mode-Bridge:** [mcp-code-mode.html](docs/diagrams/mcp-code-mode.html) ([SVG](docs/diagrams/mcp-code-mode.svg))
- **Erweiterungen gegenüber a0lite:** [a0lite-extensions.html](docs/diagrams/a0lite-extensions.html) ([SVG](docs/diagrams/a0lite-extensions.svg))

---

## Entwickler-Verifikation

```bash
./scripts/quality-gate.sh --fast   # gofmt, Zero-Dependency-Check, go vet, go test ./...
./scripts/quality-gate.sh          # vollständiges Gate inkl. Race-Detector
```
