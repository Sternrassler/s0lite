# Architektur- und NFR-Review: `s0lite`

> **Hinweis (Historischer Snapshot):** Dieses Review dokumentiert den Stand vom 18.12.2026 (`60d2b33`) und dient ausschließlich als historische Referenz – nicht als bindendes Gate. Der damals bemängelte fehlende NFR-Block (`<!-- nfr-template:v1 -->`) ist inzwischen vollständig in `AGENTS.md` enthalten.


- **Datum:** 2026-12-18
- **Repository:** `/home/ix/vscode/Agents/s0lite` (`HEAD`: `60d2b334a3f3267061026da8478944ab98652848`)
- **Referenz-Spezifikationen (`~/vscode/brain`):**
  - `/home/ix/vscode/brain/docs/templates/agents-nichtfunktionale-anforderungen.md` (`<!-- nfr-template:v1 -->`)
  - `/home/ix/vscode/brain/docs/specs/nfr/01-spezifikation.md` (Version 1.1)
  - `/home/ix/vscode/brain/docs/specs/nfr/02-quality-gates.md`
  - `/home/ix/vscode/brain/kontext/backend-architektur.md`

---

## Gesamtbewertung

**Architektur- und NFR-Reifegrad:** Technisch solide Kern-Engineering-Qualität (Zero-Dependency-Go-Binary, azyklischer Paketgraph, starkes Hardening bei Symlinks/Tarballs/Terminal-Sanitization/Socket-IPC/SHA-256-Update), aber **erhebliche strukturelle Schulden** in Wartbarkeit (`NFR-B1`/`NFR-B2`), fehlende verbindliche NFR-Governance & Quality Gates (`01-spezifikation.md`, `02-quality-gates.md`) sowie gezielte Lücken bei Ausfallsicherheit (`NFR-B3`), Secret-Isolation gegenüber Child-Shells (`NFR-B4`) und Datenminimierung/Redaktion (`NFR-B5`).

**Basis-Kennzahlen (`HEAD` `60d2b33`, Go `1.26.8`, 0 externe Module):**
- **Umfang:** 168 Go-Dateien — 92 Produktionsdateien (78.247 LOC), 76 Testdateien (52.979 LOC, Test-/Prod-Verhältnis 0,68).
- **Statik-Check:** `go vet ./...` ohne Befund; `gofmt -l .` meldet 3 unformatierte Dateien:
  - `internal/extensions/input.go`
  - `internal/plugins/kimi/oauth.go`
  - `internal/plugins/review/plugin_test.go`
- **Verifikationslücke (transparent):** Kompletter `go test ./...` wurde in diesem Read-only-Review nicht erneut ausgeführt (bekannte Einschränkungen aus `AGENTS.md`: `S0LITE_SESSION`-Vererbung für `./cmd/s0lite/...` sowie vorbestehender 10s-Timeout in `internal/plugins/kimi/TestKimiDeviceCodeLoginKeepNewEscSanitizeAndAPIKey`).

---

## 1. NFR-Governance & Spezifikations-Konformität (Brain `01-spezifikation.md` / `02-quality-gates.md`)

| Anforderung (Brain-Spezifikation) | Ist-Zustand in `s0lite` | Bewertung |
|---|---|---|
| Kanonischer `<!-- nfr-template:v1 -->`-Block in `AGENTS.md` | `AGENTS.md` nutzt eine gekürzte Eigenfassung: es fehlen **NFR-B1 (Clean Code Stufe Weiß)**, **NFR-B3 (Ausfallsicherheit)**, die 5 Basis-Module im Kanon und der verbindliche Abschnitt **`Nachweis bei Änderungen`** (vs. `/home/ix/vscode/brain/docs/templates/agents-nichtfunktionale-anforderungen.md`). | **Nicht konform** |
| Projekt-Risikoprofil (Niedrig/Mittel/Hoch/Kritisch) & Rollen | Nicht vorhanden. `docs/` enthält nur `docs/plans/review-plugin.md` und `docs/reviews/s0lite-review-plugin-plan-20261217/`. | **Fehlt** |
| Qualitäts-Szenarien (6-Felder-Format) & ADRs | Nicht vorhanden. | **Fehlt** |
| 3-Stufen-Quality-Gates (Fast / Merge / Release) | Kein `.github/workflows/`, kein Makefile/Justfile, kein automatisiertes `gofmt`/`govulncheck`/`gosec`/`-race`/Coverage-Gate. Beleg: 3 `gofmt`-Verstöße liegen bereits auf `main`. | **Fehlt** |
| Definition of Done (DoD) & Escape-Register | Kein PR-/DoD-Template, kein dokumentiertes Escape-Register (z. B. für die bekannte Kimi-Testflakiness oder den fehlenden Mac/Windows-PTY-Support). | **Fehlt** |

---

## 2. Bewertung der Basis-Module (`NFR-B1` bis `NFR-B5`)

### NFR-B1 — Clean Code (Stufe Weiß) & Modularität: **Kritisch / Schwach**
- **Massive God-Files und Konzentrationsrisiko:** Zwei Pakete enthalten **54,8 %** des gesamten Produktionscodes:
  - `internal/plugins/review`: 22.232 LOC (28,4 %), davon allein `delivery_guard.go` mit **9.054 LOC** (11,6 % der gesamten Codebasis) — ein eigener POSIX/Bash/Git-Shell-Parser inkl. Alias-Auflösung, Brace-Expansion und Interpreter-Analyse.
  - `internal/extensions`: 20.660 LOC (26,4 %) in einem flachen Paket mit 29 Produktionsdateien (`input.go`: 4.173 LOC, `progress.go`: 1.754 LOC, `plugins.go`: 1.520 LOC).
- **Überlange Funktionen:** 35 Produktionsfunktionen >= 150 LOC, u. a.:
  - `internal/plugins/review/delivery_guard.go:2209` `unwrapCommandPrefix` (**616 LOC**)
  - `internal/plugins/review/delivery_guard.go:1432` `analyzeShellScript` (**591 LOC**)
  - `cmd/s0lite/main.go:260` `executeWithSignalStop` (**467 LOC**)
  - `internal/plugins/codex/codex.go:535` `Complete` (**411 LOC**)
  - `internal/plugins/anthropic/anthropic.go:686` `readSSE` (**396 LOC**)
  - `internal/plugins/review/git.go:1639` (**372 LOC**), `plugin.go:1149` (**358 LOC**), `transport.go:136` (**330 LOC**), `gate.go:46` (**321 LOC**)
- **Formatierungs-Drift:** 3 Dateien verstoßen gegen `gofmt`.
- **Positiv:** Kein einziger `TODO`/`FIXME`/`HACK`-Kommentar im Produktivcode; nur 1 kontrolliertes `panic` (Re-Panic nach Init-Lock-Cleanup in `internal/core/plugins.go:617`) und 1 `os.Exit` (`cmd/s0lite/main.go:747`).

### NFR-B2 — Wartbarkeit: **Gemischt (guter Graph, hohe Kopplung über untypisierte Hooks & Globals)**
- **Stärke — Sauberer azyklischer Plugin-Graph:** Alle 15 `internal/plugins/*`-Pakete haben `fan-in=1` (nur `cmd/s0lite`), keine Querimporte zwischen Plugins; `internal/core` (`fan-in=22`) hängt nur von `assets` ab.
- **Schwäche 1 — `internal/extensions` als sekundärer Core (`fan-in=14`):** Fast jedes Plugin importiert `internal/extensions` direkt (u. a. für `Box`, `InputExtension`, `SessionExtension`, Dialoge), statt über schmale Interfaces im Kern. Das verhindert Austauschbarkeit der TUI (wie der gescheiterte Bubble-Tea-Versuch direkt belegt hat).
- **Schwäche 2 — Untypisierte Hook-Bus-Verträge:** `internal/core/hooks.go:11-18` transportiert Argumente und Rückgabewerte als `Args []any` und `Result any` über String-Hook-Namen (`"agent.stream"`, `"llm.pace"`, `"kernel.configure"`). Typfehler oder Vertragsbrüche fallen erst zur Laufzeit statt zur Compile-Zeit auf.
- **Schwäche 3 — Manuelle Verdrahtungs- und Reload-Kaskade:** `cmd/s0lite/main.go:366-409` konstruiert ~35 Extensions mit bis zu 10 Parametern (`NewInfoExtension`, `NewReviewExtension`), und `main.go:457-501` mutiert danach in einem `After("kernel.configure", -50)`-Hook manuell `.Config = kernel.Config` auf 35 Einzelinstanzen — fehleranfällig bei neuen Plugins und potenziell data-race-anfällig bei nebenläufigem Zugriff auf ungeschützte `.Config`-Felder.
- **Schwäche 4 — Testabdeckungs-Gefälle:** `internal/usage` hat nur 0,16 Test/Prod-LOC (219 vs. 1.400 LOC), `internal/chat` 0,41 (782 vs. 1.908 LOC), `internal/plugins/codex` 0,45.

### NFR-B3 — Ausfallsicherheit (Resilienz): **Mittel (gute Limits/Atomicity, aber fehlende Obergrenzen & Timeouts)**
- **Befund 1 — Unbegrenzte Retry-Schleife ohne Jitter/Circuit-Breaker:** `internal/llm/client.go:57-62` und `982-1044` (`Patient`) wiederholen bei `ErrUnavailable` in einer Endlosschleife (`for attempt := 0; ; attempt++`, letzte Stufe `Until: math.MaxInt64, Wait: 900s`) ohne Max-Attempts, ohne Gesamt-Budget, ohne Jitter und ohne Circuit-Breaker. Nur manueller Abbruch oder `llm.pace`-Hook beendet die Schleife.
- **Befund 2 — Fehlende HTTP-Response-Header- und Stream-Idle-Timeouts:** `internal/llm/client.go:325-327` (`defaultHTTPClient`) setzt keinen `Timeout` (nachvollziehbar für SSE) und keinen eigenen `http.Transport` (erbt `http.DefaultTransport` mit `ResponseHeaderTimeout: 0`). Ein hängender Upstream-Server nach TCP/TLS-Handshake oder ein mitten im SSE-Stream verstummender Socket blockiert unbegrenzt. Ebenso erstellt `internal/plugins/voice/voice.go:216` `&http.Client{}` ohne Client-Timeout/Redirect-Policy (verlässt sich ausschließlich auf Aufrufer-Context).
- **Befund 3 — Unbegrenzte Agent-Loop-Iterationen & ungedrosselte Tool-Parallelität:** `internal/agent/loop.go:689-845` hat keine `maxSteps`-Obergrenze gegen Endlosschleifen fehlerhafter Modelle und startet pro Tool-Call eine Goroutine (`loop.go:768-774`) ohne Concurrency-Limit (nur indirekt durch `maxToolCallIndex = 1024` begrenzt).
- **Befund 4 — `context.Background()`-Nutzung (159 Stellen):** Häufung in `internal/extensions` (40), `internal/plugins/review` (23), `internal/agent` (17), `internal/core` (16). Teils bewusst (z. B. Speichern einer Teilantwort nach Abbruch in `agent/loop.go:732`), teils jedoch ohne abgeleiteten Timeout (hängende I/O-Operationen beim Shutdown möglich).
- **Stärken:** Atomares Schreiben (`tmp` + `Sync` + `Rename`) in `config.go`, `chat/store.go`, `update.go`, `review/record.go`; saubere Speicher-Limits in `llm/client.go:43-46` (`maxSSELineBytes`, `maxSSEStreamBytes`, `maxResponseBufferBytes`) und `github.go:435-461`; explizite Cleanup-Kette beim Shutdown in `main.go:680-690`.

### NFR-B4 — Informationssicherheit: **Gut im Hardening, aber 2 konkrete Architektur-Schwachstellen**
- **Befund 1 (Hoch) — Secret-Exposition an PTY-Kindprozesse:** `internal/core/config.go:769` (`ApplyEnv`) injiziert alle `.env`-Werte (API-Keys sowie von `codex`/`gemini`/`kimi`/`anthropic` per `cfg.SetEnv` gespeicherte OAuth Access-/Refresh-Tokens, vgl. `internal/plugins/codex/auth.go:307-313`) direkt in `os.Environ()`. `internal/terminal/pty_linux.go:175` übergibt `os.Environ()` ungefiltert an jede gestartete Agent-Bash-PTY. Jedes Tool, Build-Skript oder prompt-injizierte Shell-Kommando im Terminal kann damit alle LLM-API-Keys und OAuth-Refresh-Tokens auslesen.
- **Befund 2 (Mittel) — Self-Update ohne kryptografische Signatur & mit `http://`-Fallback:** `internal/plugins/update/update.go:1054` lässt neben `https` auch `http` für `AssetURL` zu (vermutlich testbedingt). Zudem prüft das Update zwar `subtle.ConstantTimeCompare` auf SHA-256 (`update.go:1112`), aber ohne Signaturprüfung (z. B. Ed25519/Sigstore) gegen einen kompromittierten Release-Kanal.
- **Befund 3 (Niedrig/Mittel) — Delivery-Guard-Angriffsfläche & Komplexitätsrisiko:** `delivery_guard.go` dokumentiert seine eigenen Grenzen transparent (`delivery_guard.go:21-33`: opake Skripte/Binaries und bereits mutierte PTY-Shell-Umgebung nicht prüfbar), erkauft die statische Shell-Analyse aber mit 9.054 LOC Parser-Komplexität — typische Fehlerquelle für Bypass- oder False-Positive-Bugs.
- **Befund 4 (Niedrig) — Dateirechte bei Repo-Review-Records:** `internal/plugins/review/record.go:558-559` schreibt Review-Artefakte im Repo-Modus mit `0o755`/`0o644` (nur im `RecordDirHome`-Modus mit `0o700`/`0o600`).
- **Stärken (hervorzuheben):**
  - Konsequente `core.SanitizeTerminalText`-Nutzung gegen Terminal-Escape-Injection.
  - Strikte `isBlockedEnvKey`-Blockliste in `core/config.go:695-725` gegen `LD_*`, `PATH`, `BASH_ENV`, `HTTP_PROXY`, `GIT_*` aus Projekt-`.env`.
  - Cross-Host-Redirect- & HTTPS-Downgrade-Schutz in `llm/client.go:304-323` (`checkSafeRedirect`) und `update.go:370-378`.
  - Tar-Slip-, Symlink-, Hardlink- und Zip-Bomb-Schutz in `internal/extensions/github.go:385-469`.
  - Unix-Socket-Hardening (`0o600`, `verifySafeSocketFile`, `core.Locked`, `MaxIPCMessageBytes`, Read-Deadline) in `internal/extensions/session.go:432-466, 660-676`.
  - 0 `InsecureSkipVerify`, 0 `http.DefaultClient`, 42× `0o600`/`0o700`-Permissions.

### NFR-B5 — Datenschutz & Datensparsamkeit: **Mittel**
- **Befund 1 — Secret-Redaktion nur im Review-Plugin, nicht bei Chat-Persistenz:** `internal/plugins/review/sanitize.go` implementiert eine starke Secret-Redaktion (PEM, OpenAI/Anthropic/GitHub/AWS/JWT/Auth-Header/KV-Secrets) vor dem Senden an Review-Modelle. `internal/chat/store.go:1558-1609` persistiert hingegen den kompletten Chat-Verlauf (`messages.jsonl`, `scrollback.jsonl`) inkl. aller Tool-Outputs (z. B. versehentlich geloggter Tokens/PII) unredigiert im Klartext unter `~/.s0lite/chats/<id>/` (zwar `0o600`, aber ohne Redaktionsoption oder Verschlüsselung).
- **Befund 2 — Manuelle statt automatischer Retention:** `/cleanup [<days>]` (Default 7 Tage) löscht alte Chats nur auf manuellen Aufruf; es gibt keine konfigurierbare automatische Retention-Policy beim Start/Ende.
- **Stärke:** Minimale Telemetrie (keine versteckten Analytics/Tracking-Endpunkte); OAuth/Config/Chat-Dateien standardmäßig unter `0o600`/`0o700`; `SanitizedHTTPErrorCode` in `llm/client.go:98-120` verhindert Roh-Body-Leaks bei strukturierten Fehlercodes.

---

## 3. Risikobasierte Module (`NFR-M1` bis `NFR-M5`)

| Modul | Einschätzung & konkrete Befunde |
|---|---|
| **NFR-M1 Performance / Ressourcen** | **Gut mit Einzelrisiken:** Zero-Dependency-Binary, schnelle Startzeit, Streaming-Verarbeitung, Speicher-Caps im LLM-Client. Risiken: `internal/core/paths.go:18` (`dirLocks`) wächst ohne Eviction; ungedrosselte Tool-Goroutinen (`agent/loop.go:768`); unkomprimierte JSONL-Chats wachsen bei langen Sessions linear und werden beim `/resume`/`/redraw` komplett geladen. |
| **NFR-M2 Skalierbarkeit** | **Single-User-CLI-Scope passend:** Prozesslokal, `flock`-serialisiert (`core/paths.go:46`). Multi-Session-IPC (`session.go`) skaliert für parallele lokale Sessions, hat aber kein explizites Max-Connections-Limit im Accept-Loop (`session.go:473-489`). |
| **NFR-M3 Usability & TUI** | **Hochfunktional, aber fragil erweiterbar:** Scrollback-only Terminal-UI + Raw-ANSI-Parser (`extensions/input.go` 4.173 LOC + `core/ui.go` 1.510 LOC + `reflect`-Nutzung) ist eng verzahnt mit `voice` (`F5`), `steer` (`F2`-`F7`) und Dialogen. Die fehlende Entkopplung macht UI-Änderungen hochriskant. |
| **NFR-M4 Kompatibilität & Interoperabilität** | **Linux-gebunden trotz Cross-Platform-Fragmenten:** `internal/terminal/pty_linux.go:1` hat `//go:build linux` ohne `darwin`-/`windows`-Pendant — das Binary baut damit nicht außerhalb von Linux, obwohl `internal/extensions/input_termios_darwin.go` existiert und `update.go` `GOOS`/`GOARCH` auflöst. **Stärken:** Sauberes ACP v1 (JSON-RPC 2.0), JSON-Lines (`pipe`), 4 Provider-Adapter (`anthropic`, `gemini`, `codex`, `kimi`). |
| **NFR-M5 Compliance & Lieferkette** | **Sehr stark bei Dependencies, Lücke bei Release-Nachweisen:** 0 externe Go-Module minimieren Lizenz- und CVE-Risiko drastisch (nur Go-Stdlib + System-Tools `bash`/`git`/`ffmpeg`). Fehlend: automatisierter `govulncheck` auf die Go-Toolchain/Stdlib, SBOM/Release-Signaturen, dokumentierte Plattform-Support-Matrix. |

---

## 4. Check gegen Brain-Backend-Architektur (`~/vscode/brain/kontext/backend-architektur.md`)

1. **Externe Abhängigkeiten hinter eigenen Adaptern?** **Weitgehend erfüllt.** LLM-Provider sitzen hinter `llm.APIFunc` / eigenen Plugin-Paketen, GitHub-Downloads hinter `githubExt`. Ausnahme: `internal/terminal` koppelt direkt an Linux-PTY-Syscalls ohne OS-Adapter-Schnittstelle; `review/git.go` und `delivery_guard.go` rufen `exec.CommandContext(..., "git", ...)` direkt auf.
2. **Persistenz hinter Repository-Grenze?** **Teilweise erfüllt.** `internal/chat.Store` kapselt Chat-Persistenz sauber, aber `internal/core.Config`, `internal/plugins/review/record.go` und OAuth-Plugins schreiben direkt auf Dateisystem/Env ohne einheitliche Secret-Store-Abstraktion.
3. **Querschnittsthemen in konsistenter Pipeline?** **Zweigeteilt.** Der Hook-Bus (`Before`/`After`/`Wrap`) bildet eine konsequente Pipeline, ist aber string-basiert und untypisiert (`[]any`), was Refactorings erschwert und Fehler erst zur Laufzeit sichtbar macht.
4. **Expliziter Lebenszyklus statt versteckter Globals?** **Nicht erfüllt (wesentlicher Architektur-Befund).** 140 Paket-globale `var`-Deklarationen, darunter zentrale mutable Singletons: `core.Hooks`, `core.Commands`, `core.Plugins`, `core.DefaultUI`, `core.StartedEnv`/`managedEnv`/`defaultConfig`, `llm.APIs`/`DefaultClient`/`Presets`, `tools.DefaultRegistry`, `extensions.KEYS`. Zwar unterstützt `executeWithSignalStop` injizierte Registries für Tests, viele Methoden fallen bei `nil` jedoch still auf globale Singletons zurück (`core/config.go:29`, `llm/client.go:300,375`, `chat/store.go:83-91`).
5. **Schutz vor Überlastung & Fehlern an äußeren Grenzen?** **Teilweise erfüllt.** Sehr gut bei Größenlimits (SSE, Tarballs, IPC-Frames, Update-Binary) und Redirect-Schutz; Lücken bei HTTP-Response-Header-/Stream-Idle-Timeouts, unbegrenzter Retry-Schleife (`Patient`), fehlender `maxSteps`-Grenze im Agent-Loop und fehlendem Connection-Limit im IPC-Listener.
6. **Kein Over-Engineering / angemessene Einfachheit?** **Teilweise verletzt.** Der Kern (`core`, `agent`, `tools`, `llm`) ist schlank und zweckmäßig. **`delivery_guard.go` (9.054 LOC)** ist jedoch ein extremes Überkomplexitäts-Zentrum innerhalb eines eigentlich schlanken Terminal-Agents — ein vollständiger Shell-Parser in Go zur Absicherung eines prinzipiell nicht vollständig statisch entscheidbaren Problems (wie im eigenen Dateikopf dokumentiert).

---

## 5. Priorisierte Handlungsempfehlungen

### Priorität 1 — Quick Wins (sofort, geringes Risiko)
1. **NFR-Governance angleichen:** `AGENTS.md` auf das kanonische Brain-Template (`<!-- nfr-template:v1 -->`) inkl. `NFR-B1..B5` und `Nachweis bei Änderungen` aktualisieren; schlankes Risikoprofil (Empfehlung: **Mittel** für Basis-CLI, **Hoch** für Security/Auth/PTY/Review-Guard) + 5–8 testbare Qualitätsszenarien unter `docs/nfr/` anlegen.
2. **Formatierung & Basis-Quality-Gate einführen:** `gofmt -w` auf die 3 betroffenen Dateien; lokales Gate-Skript + CI-Workflow (`.github/workflows/ci.yml`) für Fast-/Merge-Gate (`gofmt -l`, `go vet ./...`, `env -u S0LITE_SESSION go test -race ./...`, `govulncheck ./...`).
3. **Resilienz-Schutzplanken ergänzen:**
   - Custom `http.Transport` in `llm/client.go` mit `ResponseHeaderTimeout` + konfigurierbarem SSE-Idle-Timeout; clientseitigen Timeout in `voice.go:216`.
   - Konfigurierbare Obergrenzen für `llm.Patient` (Max-Duration/Max-Attempts + Jitter) und `agent.runLoop` (`maxSteps`, Tool-Semaphore).
   - `update.go:1054`: `http://` nur über explizites Test-Flag zulassen, im Produktivpfad strikt `https://` erzwingen.

### Priorität 2 — Sicherheits- & Datenschutz-Härtung (kurzfristig)
4. **Secret-Isolation gegenüber PTY-Shells (`NFR-B4`):** `.env`-Secrets und OAuth-Tokens (`core.Config`) **nicht** blind via `os.Setenv` in die Prozessumgebung spiegeln (oder in `terminal/pty_linux.go:175` alle durch `core.Config` geladenen Secret-Keys bzw. konfigurierte Provider-Auth-Env-Vars aus der Child-Shell-Umgebung strippen).
5. **Zentrale Secret-Redaktion (`NFR-B5`):** `review/sanitize.go` in ein gemeinsames Paket (z. B. `internal/redact`) extrahieren und optional/standardmäßig auch vor Persistenz in `chat/store.go` sowie in Fehlerlogs anwenden; automatische Chat-Retention konfigurierbar machen.
6. **Release-Verifikation (`NFR-B4`/`NFR-M5`):** Signaturprüfung (z. B. eingebetteter Ed25519-Public-Key) für Self-Update-Checksummen ergänzen.

### Priorität 3 — Strukturelle Entschuldung (mittelfristig)
7. **`internal/plugins/review/delivery_guard.go` (9.054 LOC) zerlegen & vereinfachen:** In klar getrennte Submodule (`shellparse`, `gitpolicy`, `guard`) aufteilen und prüfen, welche Prüfungen verlässlicher auf Git-Hook-/Transport-Ebene statt durch statisches Shell-Parsing gelöst werden können.
8. **`internal/extensions` (20.660 LOC, `fan-in=14`) entkoppeln:** Schmale UI-/Dialog-Interfaces (`PromptUI`, `DialogHost`, `StatusContributor`) in `internal/core` ziehen, damit `internal/plugins/*` nicht mehr direkt von `internal/extensions` abhängen.
9. **Globals & Config-Wiring abbauen:** Eine zentrale `App`/`Runtime`-Kompositionsschicht statt 35 manueller `.Config`-Zuweisungen in `cmd/s0lite/main.go:457-501`; Fallbacks auf globale Singletons (`core.Hooks`, `llm.DefaultClient`, `core.DefaultConfig`) schrittweise entfernen; `Config`-Zugriffe atomar über einen gemeinsamen Getter/Provider statt ungeschützter Strukturfeld-Mutation lösen.
10. **Plattform-Vertrag klären (`NFR-M4`):** Entweder `s0lite` explizit als Linux-only dokumentieren (und ungenutzten `darwin`-Code bereinigen) oder `pty_darwin.go` nachrüsten.
