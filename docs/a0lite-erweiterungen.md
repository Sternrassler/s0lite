# Erweiterungen von s0lite gegenüber a0lite

Dieses Dokument beschreibt alle strukturellen, funktionalen und sicherheitsrelevanten Erweiterungen von `s0lite` gegenüber der Vorlage [a0lite](https://github.com/agent0ai/a0lite) (Python/`uv`) — jeweils inklusive konkreter technischer Umsetzung und Begründung.

![s0lite Erweiterungen gegenüber a0lite](diagrams/a0lite-extensions.svg)

> Interaktives Archify-Diagramm: [docs/diagrams/a0lite-extensions.html](diagrams/a0lite-extensions.html)

---

## Überblick: Delta `a0lite` → `s0lite`

| Bereich | `a0lite` (Ausgangsbasis) | `s0lite` (Erweiterung) |
|---|---|---|
| Laufzeit & Packaging | Python + `uv` + externe Pakete (`pyproject.toml`, `uv.lock`) | Go `1.26+` Single-Binary ohne externe `go.mod`-Abhängigkeiten + `embed.FS` |
| Gebündelte Plugins | 11 (`acp`, `anthropic`, `codex`, `gemini`, `goal`, `heal`, `image`, `pipe`, `tips`, `transcript`, `update`) | 16 (**+5 neu:** `router`, `review`, `mcp`, `voice`, `kimi`) |
| Basis-Extensions | 28 Basis-Extensions | 30 Basis-Extensions (**+2 neu:** `usage`, `branch`) |
| Sicherheit & Isolation | Einfaches Trust-Flag | `/trust` + `os.Root`-Symlink-Schutz, `SanitizedChildEnv`, Secret-Redaction (`internal/redact`), `0600`-Tokens |
| Kontext- & Prozessschutz | Direkte Terminal-Ausgabe | Automatisches Spill-to-File (`/tmp/s0lite-out-*/out-*.txt`) + Chat-Retention (`cleanup`) |
| LLM-Nebenaufrufe | Nur Hauptverlauf | `llm.Client.CompleteIsolated` ohne Mutation des Chat-Verlaufs |
| Prompt & Verifikation | Standard-`system.md` | CLI-/Skript-Priorisierung + persistierter Multi-Agent-Benchmark (`scripts/benchmark-agents.py`) |

---

## 1. Architektur- & Laufzeitbasis

### Go `1.26+` Zero-Dependency Single-Binary + `embed.FS`
- **Pfad:** `go.mod`, `cmd/s0lite/`, `assets/`
- **Was ist neu:** Vollständige Portierung von Python/`uv` auf Go ausschließlich mit der Standardbibliothek. Alle 13 Prompts (`assets/prompts/*.md`), Preistabellen (`assets/prices.json`), Standardkonfigurationen und Tipps werden über `embed.FS` direkt in das Binary kompiliert.
- **Begründung:**
  - **Keine Laufzeit-Abhängigkeiten:** Ein einzelnes kopierbares Binary funktioniert ohne Python-Interpreter, Virtualenvs oder Paketmanager.
  - **Minimale Supply-Chain-Fläche:** Null externe Drittanbieter-Module reduzieren Angriffsfläche, Build-Drift und Wartungsaufwand.
  - **Schneller Kaltstart:** Relevanter Vorteil bei kurzen CLI-Kommandos, `pipe`-Aufrufen und isolierten Sub-Sessions.

---

## 2. Fünf neue Plugins (`internal/plugins/`)

### 2.1 Flüchtiges Auto-Model-Tiering (`s0lite/router`)
- **Pfad:** `internal/plugins/router/`
- **Was ist neu:** Konfigurierbare Modell-/Reasoning-Tiers (1–4) mit Modus `auto` oder `hint`, gesteuert über das Agent-Tool `switch_model_tier` und den Befehl `/router`. Tier-Wechsel gelten nur flüchtig im laufenden Turn/Kontext und überschreiben niemals die dauerhafte `config.json`.
- **Begründung:** Einfache Routine-Abfragen benötigen weder teure Frontier-Modelle noch hohes Reasoning-Budget, während Architektur-, Refactoring- oder Sicherheitsaufgaben von stärkeren Modellen profitieren. Das flüchtige Routing optimiert Kosten und Latenz pro Schritt ohne Konfigurations-Drift.

### 2.2 Integriertes Code-Review-Gate & Delivery-Guard (`s0lite/review`)
- **Pfad:** `internal/plugins/review/`
- **Was ist neu:** Drei native Review-Tools (`review_scope`, `review_run`, `review_verify`) für verbindliche Review-Stufen (0–3), isolierte Review-Kaskade über `CompleteIsolated`, atomare Veröffentlichung von `record.json`, `diff.patch` und `review-r<N>.md` sowie ein fail-closed Verify-Gate gegen `HEAD`. Im `enforce`-Modus blockiert ein `Before("tools.invoke")`-Delivery-Guard externe Delivery-Befehle (`git push`, `gh pr create|merge|ready`, `gh release ...`), solange kein gültiges `review_verify` vorliegt.
- **Begründung:** Selbstprüfung im selben Chat-Verlauf unterliegt Bestätigungsfehlern. Ein isolierter Reviewer-Lauf mit kryptografisch/Git-geprüftem Verify-Gate stellt reproduzierbare Qualität vor externer Auslieferung sicher.

### 2.3 MCP-Client, OAuth2-PKCE & Code-Mode-Bridge (`s0lite/mcp`)
- **Pfad:** `internal/plugins/mcp/`, `internal/mcp/`, `internal/auth/`
- **Was ist neu:**
  - **MCP-Transports (`internal/mcp/`):** `StdioTransport` (warme Subprozesse über `lifecycleCtx`) und `HTTPTransport` (Streamable HTTP JSON + SSE mit Request-ID-Matching).
  - **Zentraler OAuth2-Manager (`internal/auth/`):** PKCE (`S256`), `ExtraAuthParams` (z. B. `access_type=offline`), automatischer Token-Refresh unter Per-Provider-Mutex, sichere Ablage mit `0600`.
  - **Lokale Code-Mode-Bridge (`internal/plugins/mcp/`):** Injiziert `S0LITE_BRIDGE_URL` und `S0LITE_BRIDGE_TOKEN` in Terminal-Kindprozesse, sodass Skripte über `/mcp/servers` und `/mcp/servers/{name}/call` gezielt MCP-Tools aufrufen können, ohne alle Tool-Schemas in den LLM-Kontext zu laden. Inklusive Env-Presets (z. B. `S0LITE_STITCH_MCP_URL`).
- **Begründung:** Klassisches MCP bläht den System-Prompt durch dutzende Tool-Definitionen stark auf und erhöht damit die Basis-Input-Tokens je Turn. Der Code-Mode-Ansatz hält das Kontextfenster schlank und isoliert gleichzeitig OAuth-Access-/Refresh-Tokens sauber von Kindprozessen.

### 2.4 Lokales Voice-Diktat (`s0lite/voice`)
- **Pfad:** `internal/plugins/voice/`, `scripts/s0lite-voice-applet.py`, `docs/voice-server.md`
- **Was ist neu:** Direkte Spracheingabe im Terminal (`F5`-Hotkey), angebunden an einen lokalen `faster-whisper`-Transkriptionsserver (`systemd --user`), mit `400 ms`-Enter-Guard gegen versehentliches Absenden sowie optionalem Desktop-Tray-Applet.
- **Begründung:** Schnelles Diktieren längerer Prompts oder Reviews komplett lokal auf eigener Hardware — ohne Audio-Daten an externe Cloud-Dienste zu übertragen (Datenschutz & Latenz).

### 2.5 Kimi-/Moonshot-Provider (`s0lite/kimi`)
- **Pfad:** `internal/plugins/kimi/`
- **Was ist neu:** Eigener Provider-Adapter für Kimi/Moonshot mit Device-Code-Authentifizierung und Integration des Kimi-Usage-Endpunkts für Rate-Limit-/Kontingent-Anzeige.
- **Begründung:** Erweitert die Provider-Unabhängigkeit (insbesondere als kostengünstige Alternative und als zusätzlicher unabhängiger Review-Provider in der Cross-Vendor-Kaskade).

---

## 3. Neue Basis-Extensions & Core-Erweiterungen

### 3.1 Exakte Kosten-, Token- & Limit-Telemetrie (`usage` + `internal/usage/`)
- **Pfad:** `internal/extensions/usage.go`, `internal/usage/`, `assets/prices.json`
- **Was ist neu:** Eigene `Decimal`-Arithmetik (kein IEEE-754-Float-Drift) auf Basis der eingebetteten Preistabelle `assets/prices.json` (mit Konfigurations-Override). Stellt 5 Statusline-Items bereit (`input`, `output`, `token_cache`, `cost` getrennt als `<session>/<review>`, `limits`) und persistiert `usage` je Chat in `~/.s0lite/chats/<id>/meta.json`.
- **Begründung:** Macht Tokenverbrauch, Prompt-Cache-Trefferquote und reale USD-Kosten in Echtzeit und nachträglich pro Session auswertbar — zentrale Grundlage für Kostenkontrolle und Benchmarks.

### 3.2 Git-Branch-Statusline (`branch`)
- **Pfad:** `internal/extensions/branch.go`
- **Was ist neu:** Zeigt den aktuellen Git-Branch des Arbeitsverzeichnisses direkt in der Statuszeile an (abgesichert über `os.Root`/kanonische Pfade).
- **Begründung:** Verhindert Verwechslungen bei paralleler Arbeit an mehreren Branches, ohne zusätzliche Shell-Abfragen zu benötigen.

### 3.3 Projekt-Trust (`/trust`), `os.Root`-Symlink-Schutz & Env-Bereinigung
- **Pfad:** `internal/core/trust.go`, `internal/core/config.go`
- **Was ist neu:** Projektlokale `.s0lite/`-Ordner (Config, `.env`, Prompts, Skills, Extensions) werden erst nach expliziter Freigabe in `~/.s0lite/trust.json` per `/trust` geladen. Datei- und Branch-Zugriffe nutzen Go `os.Root` gegen Symlink-Escapes. `SanitizedChildEnv` blockiert riskante Variablen (`LD_PRELOAD`, `BASH_ENV`, `S0LITE_HOME`, `S0LITE_SESSION`) und hält `.env`-Secrets aus Terminal-Kindprozessen fern.
- **Begründung:** Verhindert beim Öffnen fremder Repositories die ungewollte Ausführung manipulierter Projekt-Configs, Symlink-Angriffe oder das Ausleiten von Zugangsdaten in Shell-Subprozesse.

### 3.4 Secret-Redaction & Chat-Retention
- **Pfad:** `internal/redact/`, `internal/chat/redact.go`, `internal/chat/retention.go`
- **Was ist neu:** Automatische Redaktion bekannter Secret-Muster vor der Persistenz von Chat-Nachrichten und Scrollback sowie der Befehl `cleanup` zur gezielten Bereinigung inaktiver Chats nach Aufbewahrungsdauer (Standard: 7 Tage).
- **Begründung:** Minimiert das Risiko, dass versehentlich ausgegebene Tokens dauerhaft im Klartext unter `~/.s0lite/chats/` liegen bleiben, und setzt Datensparsamkeit technisch durch.

### 3.5 Terminal Spill-to-File (`internal/terminal/`)
- **Pfad:** `internal/terminal/`
- **Was ist neu:** Überschreitet eine Terminal-Ausgabe das Zeilen-/Zeichenlimit, wird die vollständige Ausgabe automatisch in `/tmp/s0lite-out-<id>/out-<n>.txt` ausgelagert; der Agent erhält nur kompakte Head-/Tail-Ausschnitte und den Dateipfad.
- **Begründung:** Verhindert, dass einzelne große Build-, Log- oder `rg`-Ausgaben das Kontextfenster fluten, unnötige Input-Tokens verursachen oder vorzeitige Compaction auslösen.

### 3.6 Isolierte LLM-Aufrufe (`llm.Client.CompleteIsolated`)
- **Pfad:** `internal/llm/`
- **Was ist neu:** Ermöglicht Plugins eigenständige LLM-Anfragen (inkl. separatem Usage-Hook wie `review.usage`), ohne den aktiven Chat-Verlauf oder den Agent-State zu verändern.
- **Begründung:** Voraussetzung für saubere Hilfs- und Review-Calls, deren Prompts und Zwischenantworten den Hauptkontext nicht verschmutzen dürfen.

### 3.7 CLI-First-System-Prompt & Multi-Agent-Benchmark
- **Pfad:** `assets/prompts/system.md`, `scripts/benchmark-agents.py`, `docs/benchmarks/agent-token-benchmark.md`
- **Was ist neu:** Erweiterung von `system.md` um die explizite Bevorzugung deterministischer Skripte, CLI-Tools und automatisierter Checks gegenüber manueller LLM-Bearbeitung, flankiert durch ein reproduzierbares sequentielles Benchmark-Skript gegen `pi`, `agy`, `codex` und `claude`.
- **Begründung:** Reduziert Tool-Roundtrips und Output-Tokens bei mehrstufigen Codebase- und Datenaufgaben messbar und macht künftige Prompt- oder Kontext-Änderungen objektiv prüfbar.

> **Hinweis zur Erweiterbarkeit ohne Rebuild:** Wie Prompts (`.s0lite/prompts/`), Skills (`.s0lite/skills/`) und externe Tools via MCP-Code-Mode-Bridge (`.s0lite/mcp.json`) ohne Neukompilierung ergänzt werden, beschreibt [docs/development.md — Abschnitt 6](development.md#6-erweiterung-ohne-rebuild-zero-rebuild-pfad).
