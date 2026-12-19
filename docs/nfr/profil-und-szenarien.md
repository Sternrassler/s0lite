# NFR-Risikoprofil, Qualitätsszenarien & Escape-Register — `s0lite`

Dieses Dokument konkretisiert die in [`AGENTS.md`](../../AGENTS.md#nichtfunktionale-anforderungen)
verankerten nichtfunktionalen Anforderungen für `s0lite` (Wahrheitsklasse T2, Bezug: Brain `docs/specs/nfr/`).

## 1. Projekt-Risikoprofil & Geltungsbereich

- **Basis-CLI / Kern / UI / Extensions:** **Mittel** (lokales Entwickler-Werkzeug, Single-User, lokale Persistenz).
- **Sicherheitskritische Komponenten (`core/config`, `terminal/pty`, `extensions/session`, `extensions/github`, `plugins/update`, `plugins/review`, OAuth-Plugins):** **Hoch** (Secret-Verarbeitung, Shell-Ausführung, IPC-Socket, Binary-Self-Update, Review-Gate).
- **Zielplattform (verbindlich):** Linux (`go1.26+`, Single-Binary, Go-Standardbibliothek only).
- **Verantwortung:** Projekt-Maintainer (Architektur, NFR-Abnahme, Escape-Freigabe); schreibender Agent liefert Nachweis bei jeder Änderung.

## 2. Verbindliche Qualitätsszenarien (6-Felder-Format)

### QS-1 (NFR-B4 — Secret-Isolation gegenüber PTY-Shells)
- **Auslöser:** Ein Agent oder Nutzer startet eine PTY-Shell über `terminal`, während API-Keys oder OAuth-Tokens in `~/.s0lite/.env` konfiguriert sind.
- **Quelle:** Lokaler Agent / Tool-Aufruf (inkl. indirekter Prompt-Injection).
- **Umgebung:** Regulärer Betrieb (`s0lite` interaktiv oder `pipe`/`acp`).
- **Artefakt:** `internal/core/config.go`, `internal/terminal/pty_linux.go`.
- **Reaktion:** Von `core.Config` verwaltete `.env`-Secrets und Provider-Auth-Tokens werden nicht ungefiltert an Kind-PTY-Prozesse vererbt.
- **Messgröße:** `env` in einer gespawnten PTY-Shell enthält keine durch `Config.ApplyEnv` gesetzten Secret-Variablen (automatisierter Integrationstest).

### QS-2 (NFR-B3 — Begrenzte LLM-Retries & HTTP-Timeouts)
- **Auslöser:** Ein LLM-Provider antwortet dauerhaft mit `503`/`429` oder akzeptiert TCP/TLS und sendet keine HTTP-Response-Header.
- **Quelle:** Externer LLM-Endpunkt / Netzwerkstörung.
- **Umgebung:** Laufender Agent-Turn oder isolierter Review-Lauf.
- **Artefakt:** `internal/llm/client.go`, `internal/plugins/voice/voice.go`.
- **Reaktion:** `defaultHTTPClient` bricht nach `ResponseHeaderTimeout` ab; `Patient()` bricht nach Erreichen von `MaxRetryAttempts` oder `MaxRetryDuration` deterministisch mit Fehler ab.
- **Messgröße:** `ResponseHeaderTimeout <= 90s`, endliche Defaults `MaxRetryAttempts <= 32` und `MaxRetryDuration <= 6h`; abgedeckt durch Unit-Tests.

### QS-3 (NFR-B3 — Begrenzter Agent-Loop & Tool-Parallelität)
- **Auslöser:** Ein fehlgeleitetes Modell erzeugt unaufhörlich Tool-Calls oder eine hohe Zahl paralleler Tool-Calls in einem Turn.
- **Quelle:** LLM-Antwort.
- **Umgebung:** Regulärer Agent-Turn (`internal/agent/loop.go`).
- **Artefakt:** `internal/agent/loop.go`.
- **Reaktion:** Der Loop terminiert spätestens bei `MaxSteps` mit `ErrMaxStepsExceeded`; gleichzeitige Tool-Goroutinen sind auf `MaxParallelTools` begrenzt.
- **Messgröße:** Defaults `MaxSteps = 200`, `MaxParallelTools = 16`; nachgewiesen per Unit-Test.

### QS-4 (NFR-B4 — Sicheres Self-Update)
- **Auslöser:** `/update` lädt ein Release-Binary herunter.
- **Quelle:** Externer Release-Server / potenzieller MITM.
- **Umgebung:** Installiertes Binary (`Kind() == "binary"`).
- **Artefakt:** `internal/plugins/update/update.go`.
- **Reaktion:** Nicht-Loopback-`http://`-Asset-URLs und HTTPS-Downgrade-Redirects werden abgelehnt; SHA-256 wird in konstanter Zeit geprüft; Ziel-Binary wird erst nach `fsync` atomar per `os.Rename` ersetzt.
- **Messgröße:** 100 % Ablehnung unsicherer Non-Loopback-HTTP-URLs und fehlerhafter Checksummen in `update_test.go`.

### QS-5 (NFR-B4 — Sicheres Socket-IPC & Tarball-Entpacken)
- **Auslöser:** Lokaler Client verbindet sich per `--session=<id>` oder `/plugins install` lädt ein GitHub-Archiv.
- **Quelle:** Lokaler Prozess / externes GitHub-Tarball.
- **Umgebung:** Laufende Session mit Unix-Socket / Plugin-Installation.
- **Artefakt:** `internal/extensions/session.go`, `internal/extensions/github.go`.
- **Reaktion:** Socket wird mit `0o600`, Symlink-Check, Read-Deadline und `MaxIPCMessageBytes` betrieben; Tarballs blockieren Symlinks, Hardlinks, Path-Traversal und Größen-/Dateilimits.
- **Messgröße:** Alle negativen Sicherheitstests in `session_test.go` und `github_test.go` bestehen mit `-race`.

### QS-6 (NFR-B5 — Secret-Redaktion & Datensparsamkeit)
- **Auslöser:** Diffs, Review-Prompts oder Chat-Nachrichten enthalten API-Keys, PEM-Schlüssel, JWTs oder Auth-Header.
- **Quelle:** Arbeitsbaum / Tool-Ausgabe / Nutzereingabe.
- **Umgebung:** Review-Lauf oder Chat-Persistenz.
- **Artefakt:** `internal/redact/redact.go`, `internal/plugins/review/sanitize.go`, `internal/chat/store.go`.
- **Reaktion:** Erkannte Secret-Muster werden vor externem Review-Versand und vor Chat-Persistenz (`messages.jsonl`, `scrollback.jsonl`, `inputs.json`, `meta.json`; konfigurierbar über `chat.redact_secrets`, Default `true`) durch `[REDACTED]` ersetzt; Dateien liegen unter `0o600`/`0o700`. Optional automatische Löschung alter Chats per `chat.retention_days`.
- **Messgröße:** 0 Klartext-Treffer gegen synthetische Secret-Fixtures in `internal/redact/redact_test.go`, `internal/plugins/review/sanitize_test.go` und `internal/chat/store_test.go`.

### QS-7 (NFR-B1 / NFR-B2 — Statische Codequalität & Test-Isolation)
- **Auslöser:** Jede Code-Änderung vor Merge/Commit.
- **Quelle:** Entwickler / Agent.
- **Umgebung:** Lokale `s0lite`-Session oder CI-Runner.
- **Artefakt:** Gesamtes Repository (`scripts/quality-gate.sh`, `.github/workflows/ci.yml`).
- **Reaktion:** `gofmt -l .` ist leer, `go vet ./...` fehlerfrei, Tests laufen auch aus einer laufenden `s0lite`-Session ohne manuelle Env-Workarounds.
- **Messgröße:** 0 `gofmt`-Verstöße, 0 `go vet`-Meldungen, reproduzierbares Gate-Skript mit Exit-Code 0.

### QS-8 (NFR-M5 — Zero-Dependency-Lieferkette)
- **Auslöser:** Hinzufügen oder Ändern von Paketen.
- **Quelle:** Entwickler / Agent.
- **Umgebung:** Build & Release.
- **Artefakt:** `go.mod`.
- **Reaktion:** Keine externen Go-Module ohne explizite Architektur-Entscheidung; Go-Stdlib wird im Release-Gate per `govulncheck` geprüft.
- **Messgröße:** `go.mod` enthält keine `require`-Blöcke externer Module.

## 3. Escape-Register (bekannte, dokumentierte Abweichungen)

| ID | Bereich | Abweichung / Risiko | Begründung & Gegenmaßnahme | Ziel / Wiedervorlage |
|---|---|---|---|---|
| ESC-01 | `NFR-M4` | Linux-only PTY (`internal/terminal/pty_linux.go`), während `input_termios_darwin.go` existiert | Primäre Zielplattform ist Linux; Cross-Platform-Support noch nicht priorisiert. | Entscheidung: `pty_darwin.go` nachrüsten oder `darwin`-Fragment entfernen. |
| ESC-02 | `NFR-B2` | **Behoben (2026-12-18):** 10s-Timeout in `internal/plugins/kimi/TestKimiDeviceCodeLoginKeepNewEscSanitizeAndAPIKey` | Ursache war Vorrang von `targetAuthBaseURL` vor `Adapter.AuthBaseURL` in `handleDeviceLogin` (führte Live-Anfragen an `auth.kimi.com` aus). | Geschlossen (`internal/plugins/kimi/oauth.go` priorisiert `a.AuthBaseURL`). |
| ESC-03 | `NFR-B4` | Self-Update prüft SHA-256 ohne asymmetrische Signatur (z. B. Ed25519) | Verlässt sich auf HTTPS-Release-Kanal; dokumentiert in `update.go`. | Signaturprüfung bei Release-Pipeline-Ausbau ergänzen. |
| ESC-04 | `NFR-B1` | Bestands-God-Files (`delivery_guard.go` 9.054 LOC, `extensions/input.go` 4.173 LOC) | Altbestand vor NFR-Angleichung; schrittweiser Abbau gemäß Review-Priorität 3 ohne Big-Bang-Rewrite. | Schrittweise Zerlegung in Teilpakete. |
