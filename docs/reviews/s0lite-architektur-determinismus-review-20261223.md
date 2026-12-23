# Architektur-Einschätzung & Determinismus-Potenzialanalyse: `s0lite`

> **Charakter & Gültigkeit:** Session-überdauernde Architektur- und Potenzialanalyse auf Basis des Stands `v0.2.7` (`10f6603`). Dient als Referenz- und Arbeitsgrundlage für nachgelagerte Umsetzungspläne unter `docs/plans/` — kein automatisches Gate.

- **Datum:** 2026-12-23
- **Repository-Stand:** `v0.2.7` (`HEAD`: `10f660389ab661b2b8dbd8077c555807cd99f4ac`)
- **Referenz-Wissenssammlung:** *Wissenssammlung: Architekturmuster, SWE-Prinzipien & KI-gestützte Softwareentwicklung* (`wissenssammlung-architektur-swe-ki.md`, Stand `2026-12-23`, Memory-ID `ro-62819be92c6aa638`)
- **Vorläufer-Snapshot:** [`docs/reviews/s0lite-architektur-nfr-review-20261218.md`](s0lite-architektur-nfr-review-20261218.md) (`HEAD`: `60d2b33`)

---

## Gesamturteil & Basis-Kennzahlen

`s0lite` ist gemessen an der Architektur-Wissenssammlung auf beiden Achsen (**klassische Softwarearchitektur** nach §1.A und **KI-/Agenten-Architektur** nach §1.B & §8) im Grundzuschnitt sehr passend entworfen:

- **Klassische Achse (§1.A):** Single-Binary **Modularer Monolith + Microkernel** (*MonolithFirst*, Fowler) mit klarer Ports-&-Adapters-Trennung an den externen Integrationsgrenzen (LLM-Provider, MCP, OAuth2).
- **KI-Achse (§1.B, §8):** **Single-Agent mit starkem Agent Harness** (§1.B.12), ergänzt um **Zero-Token-Vorfilter/Routing** (§1.B.11) und **Code-gesteuerte isolierte Review-Worker** (`llm.Client.CompleteIsolated`) statt eines fehleranfälligen Multi-Agent-Supervisors (§1.B.13).

### Basis-Kennzahlen (`v0.2.7`, Go `1.26.8`, 0 externe Go-Module)

- **Umfang:** `275` Go-Dateien — `179` Produktionsdateien (`87.984` LOC), `96` Testdateien (`60.255` LOC, Test-/Prod-Verhältnis `0,68`).
- **Statik-Checks:** `gofmt -l .` ohne Befund (`0` Abweichungen); `go vet ./...` ohne Befund (`exit 0`); `go.mod` ohne externe `require`-Abhängigkeiten.
- **Größte Produktionspakete (LOC Prod / Test):**
  1. `internal/plugins/review`: `23.091` / `12.344` (davon `delivery_*.go`: `9.160` Prod-LOC in 15 Dateien)
  2. `internal/extensions`: `21.498` / `11.513`
  3. `internal/core`: `5.441` / `5.278`
  4. `internal/llm`: `4.320` / `3.098`
  5. `internal/plugins/router`: `2.822` / `1.457`
  6. `internal/chat`: `2.481` / `1.072`
  7. `internal/terminal`: `2.439` / `1.422`

### Geschlossene Lücken seit dem Review vom `2026-12-18`

Gegenüber [`s0lite-architektur-nfr-review-20261218.md`](s0lite-architektur-nfr-review-20261218.md) wurden wesentliche NFR- und Strukturmängel bereits behoben:
- **NFR-Governance & Quality Gates:** Kanonischer `<!-- nfr-template:v1 -->`-Block in `AGENTS.md`, NFR-Profil unter `docs/nfr/profil-und-szenarien.md`, 3-stufiges Gate-Skript `scripts/quality-gate.sh` (`--fast`, `--merge`, `--release`) sowie `.github/workflows/ci.yml` und `.github/workflows/release.yml`.
- **PTY-Secret-Isolation (`NFR-B4`):** `.env`-Secrets werden über `core.SanitizedChildEnv` vor Übergabe an PTY-Kindprozesse gefiltert.
- **Loop- & Parallelitäts-Grenzen (`NFR-B3`):** `DefaultMaxSteps = 200` und `DefaultMaxParallelTools = 16` in `internal/agent/loop.go:22-24` begrenzen unkontrollierte Ressourcen- und Endlosschleifen.
- **Chat-Datenschutz (`NFR-B5`):** Zentrale Redaktion (`internal/redact`) sowie `internal/chat/redact.go` und `internal/chat/retention.go` sind im Chat-Store verankert.
- **God-File-Zerlegung (`NFR-B1`):** Ehemalige >4.000–9.000-LOC-Dateien wurden in fokussierte Einzeldateien aufgeteilt (größte Nicht-Test-Datei aktuell: `internal/plugins/router/router_hooks.go` mit `863` LOC).

---

## 1. Architektonische Einschätzung entlang der Wissenssammlung

### 1.1 Klassische Architekturmuster (§1.A — orthogonale Entscheidungsebenen)

| Ebene (Wissenssammlung) | Umsetzung in `s0lite` | Bewertung |
|---|---|---|
| **§1.A.1 Topologie & Tiers** | Single-Binary-Deployment ohne separaten Backend-Server. Mehrere Driving-Adapter auf denselben Kern: interaktive TUI, CLI-One-Shot, `s0lite/pipe` (JSONL), `s0lite/acp` (JSON-RPC 2.0), `s0lite/voice`. | **Sehr passend** (*MonolithFirst*; vermeidet Verteilungs-, Netzwerk- und Saga-Overhead). |
| **§1.A.2 Interne Modulstruktur** | Kombination aus **Microkernel** (`internal/core`: `Kernel`, `HookRegistry`, `PluginRegistry`, `CommandRegistry`), **Modularem Monolithen** (`internal/*`, 18 `internal/plugins/*`) und **Hexagonal / Ports & Adapters** (`internal/llm`, `internal/mcp`, `internal/auth`). | **Guter Grundschnitt, aber erodierende Modulgrenzen** (14/18 Plugins hängen direkt an `internal/extensions`; keine automatisierten Dependency-Checks). |
| **§1.A.3 Kommunikation & Datenpfade** | Synchroner In-Process-Hook-Bus (`Before`/`After`/`Wrap` mit Prioritäts-`order`) + lokales Append-Only-JSONL-Log (`messages.jsonl`, `scrollback.jsonl`) + deterministischer Compaction-Anker (`internal/extensions/compact_anchor.go`). | **Zweckmäßig & nachvollziehbar**; Schwäche liegt in der fehlenden statischen Typisierung der Hook-Payloads (`[]any`). |

### 1.2 KI-spezifische Architekturmuster (§1.B)

1. **Zero Token Architecture (§1.B Nr. 11 — Regel-First mit LLM-Fallback):**
   - *Stärken:* Slash-Befehle werden in `Kernel.Handle` (`internal/core/kernel.go`) vor jedem LLM-Turn deterministisch abgefangen (`0` Token). `s0lite/router` klassifiziert Prompts deterministisch per Länge/RegEx, schützt warme Prompt-Caches (`cache_guard.go`) und erzwingt Mindest-Tiers über Tool-/Pfad-Guards (`router_guards.go`). MCP-Server laufen über die lokale HTTP-Code-Mode-Bridge (`internal/plugins/mcp`), sodass kein MCP-Schema-Bloat im System-Prompt landet.
   - *Lücke:* Dem Router fehlen die in §1.B.11 geforderten Anti-Drift-Mechanismen (`unknown case`-Telemetrie, statische Regel-Überlappungs-/Shadowing-Prüfung, Golden-Dataset-Evaluation).
2. **Workflow vs. Single-Agent & Agent Harness (§1.B Nr. 12):**
   - *Stärken:* Klarer Single-Agent-Loop (`internal/agent/loop_turn.go`) eingebettet in einen ausgereiften **Agent Harness**: deterministisch sortierte & per SHA-256-Präfix versionierte System-Prompt-Sections (`internal/agent/prompt.go`), Discovery-Isolation (`S0LITE_ISOLATE` / `context.isolate`), Projekt-Trust-Gate (`/trust`), `os.Root`-Symlink-Containment, Compaction-Anker und Spill-to-File.
   - *Lücke:* Einige Prüfschritte an der Grenze zwischen Modell und Tool-Ausführung (JSON-Schema-Validierung der Tool-Parameter, Erkennung identischer Fehl-Schleifen) sind noch nicht deterministisch im Harness verankert.
3. **Multi-Agent vs. Orchestrator-Workers (§1.B Nr. 13):**
   - *Stärken:* `s0lite` vermeidet die Koordinations-, Kosten- und Fehlerfortpflanzungsrisiken autonomer Multi-Agent-Schwärme. Wo Kontext-Isolation echten Mehrwert bietet (`review_run` Review-Kaskade, `review_plan` parallele Goldfish-Linsen `comprehension`, `facts_risk`, `readiness`), steuert Go-Code deterministisch begrenzte Einzelaufrufe über `llm.Client.CompleteIsolated`. Das entspricht exakt der Leitlinie aus §1.B.12/13 (Anthropic: *Building Effective Agents*).
4. **RAG & Langzeitgedächtnis (§1.B Nr. 14):**
   - *Stärken:* `s0lite/memory` trennt kompaktes prozedurales Preload-Wissen (`<memory>`) von bedarfsgesteuertem Recall (`memory_recall`, `OR`-Scoring) und hält Projekt-Wikis read-only (`Git as Source of Truth`).

### 1.3 Agentic Software Factory & 7 Iron Rules (§7.C, §8)

| Prinzip aus §7.C / §8 | Stand in `s0lite` | Einschätzung |
|---|---|---|
| **#1 Context Engineering (*Lost in the Middle*)** | Compaction-Anker, kompaktes Skill-Listing, MCP Code-Mode, Tool-Call-Brake, Spill-to-File (`DefaultSpillThresholdChars = 4000`). | **Stark angelegt**, wird aber durch den `CloseAll()`-Spill-Bug nach `/clear` und `/cd` im Betrieb ausgehebelt (siehe Paket `D1`). |
| **#2 Deterministische Regeln statt *Prose Engineering*** | Trust, Symlink-Schutz, Router-Guards, Review-Gate und Redaktion sind im Code erzwungen; Tool-Parameter-Verträge und Loop-Abbruch bei wiederholten Fehlern stehen teils nur als Prosa im Prompt. | **Ausbaupotenzial** (Kernhebel für deterministisches Handling: `D2`–`D5`). |
| **#3 Ausführbare Spezifikation (Test-Mix)** | Starke Unit-, Integrations- und Paritätstests (`internal/integration/`, `cmd/s0lite/memory_e2e_test.go`, `60.255` Test-LOC). | **Gut**; Architektur-Fitness-Tests fehlen noch (`D5`). |
| **#4 & §8.C.5 Review nach Blast Radius (Fail-Closed)** | `s0lite/review` ermittelt Scope/Stufe (`0–3`), erzwingt unabhängige Modelle/Vendors ab Stufe 2/3 und prüft Artefakte fail-closed gegen `HEAD` (`review_verify`). | **Referenznah umgesetzt**. |
| **#5 Hand-Off & Task/Model-Effort-Matrix** | `/compact`-Handoff mit deterministischem Faktenanker; `s0lite/router` + `switch_model_tier` + Reasoning-Steuerung. | **Stark**. |
| **#6 & §7.C Schutz gegen Architectural Drift** | `scripts/quality-gate.sh` prüft Formatierung, Zero-Dependency (`go.mod`), `go vet`, Race-Tests und `govulncheck`. | **Teilweise erfüllt** — Modulgrenzen und Dateigrößen-Budgets werden noch nicht automatisiert geprüft. |
| **#7 Always Back-propagate** | Erkenntnisse fließen bereits in Hooks/Guards/Memory; Reihenfolge *Linter/Test → Hook → Prosa* kann durch Architektur-Tests weiter gestärkt werden. | **Gut**. |

---

## 2. Architektonisches Verbesserungspotenzial (Strukturelle Hebel `H1`–`H5`)

### H1 — Modulgrenzen im Modularen Monolithen entkoppeln & erzwingen (§1.A.2, §7.C)
- **Befund:** `14` von `18` Plugins unter `internal/plugins/*` (`acp`, `anthropic`, `codex`, `gemini`, `goal`, `kimi`, `memory`, `pipe`, `review`, `router`, `tips`, `transcript`, `update`, `voice`) importieren direkt `internal/extensions` (`21.498` Prod-LOC). Zusätzlich existiert ein direkter Cross-Plugin-Import `internal/plugins/memory` → `internal/plugins/mcp`.
- **Risiko:** Laut §1.A.2 Nr. 2 erodiert ein Modularer Monolith ohne technisch erzwungene Schnittstellengrenzen schrittweise zum *Big Ball of Mud*; Änderungen an TUI-/Extension-Interna haben unnötig hohen Blast Radius.
- **Zielbild:** Schmale Ports (z. B. aktive Provider-/Model-Auflösung, Reasoning-Patch-Helper, Dialog-/Statusline-Verträge) nach `internal/core` (oder ein dediziertes Schnittstellenpaket) schneiden, sodass Plugins nur von `internal/core`, `internal/llm`, `internal/tools` und Domänen-Adaptern abhängen. Parallel per Fitness Function (`D5`) absichern.

### H2 — Typisierte Hook-Verträge & Rückbau stiller Global-Fallbacks (§1.A.2, Clean Code)
- **Befund:** `core.HookRegistry` (`internal/core/hooks.go`) arbeitet auf untypisierten `[]any`-Argumenten und `any`-Rückgabewerten. Aufrufer wie `internal/plugins/router/router_hooks.go` (`extractCurrentFromCall`) oder `internal/plugins/heal/heal.go` (`extractResponseFromCall`, `extractRequestFromCall`) benötigen fragile Laufzeit-Type-Switches auf Value- *und* Pointer-Varianten. Gleichzeitig fallen Konstruktoren bei `nil` still auf globale Singletons (`core.Hooks`, `tools.DefaultRegistry`, `llm.DefaultClient`) zurück (`internal/agent/loop.go:60-71`, `internal/tools/registry.go:135-142`).
- **Zielbild:** Generische, typisierte Hook-Wrapper auf `core.HookRegistry` für die zentralen Lebenszyklus-Events bereitstellen (volle Abwärtskompatibilität für dynamische Plugins bleibt erhalten) und `nil`-Fallbacks zugunsten expliziter Dependency Injection in `cmd/s0lite` abbauen.

### H3 — Komplexitätsreduktion beim Delivery-Guard (`internal/plugins/review/delivery_*.go`)
- **Befund:** Das Review-Plugin macht `26,2 %` des gesamten Produktionscodes aus (`23.091` LOC); allein `9.160` Prod-LOC entfallen auf die 15 `delivery_*.go`-Dateien zur statischen Shell-Befehlsanalyse. Wie der Code selbst dokumentiert, ist statische Analyse beliebiger Shell-Skripte, Aliase und bereits mutierter PTY-Umgebungen theoretisch nicht vollständig entscheidbar.
- **Zielbild:** Keine weiteren Shell-Parser-Schichten anhäufen; stattdessen perspektivisch deterministische Durchsetzung an der echten Prozess-/Transportgrenze prüfen (z. B. vorgelagerter `git`/`gh`-Shim im `PATH` der Agent-PTY oder Git-Hook-/Transport-Gate, das unmittelbar den aktuellen `git`-Aufruf gegen das Verify-Artefakt prüft).

### H4 — Kosten-Observability für alle isolierten LLM-Pfade vereinheitlichen (§1.B.12–13)
- **Befund:** `review_run` emittiert vor `PublishRun` den Hook `review.usage` (`internal/plugins/review/plugin_run.go:392`), `review_plan` hingegen aktuell nicht (`docs/architecture.md:62`).
- **Zielbild:** Alle `CompleteIsolated`-Aufrufe konsistent über `review.usage` (bzw. einen generischen `llm.isolated_usage`-Hook) abrechnen, damit Token- und Kosten-Budgets vollständig sichtbar sind.

### H5 — Expliziter Plattform-Vertrag (ADR + Build-Boundary, §7.B)
- **Befund:** `internal/terminal/pty_linux.go`, `commands.go` und `spill.go` tragen `//go:build linux`, während `internal/extensions/input_termios_darwin.go` und Cross-Platform-Auflösungen in `internal/plugins/update` existieren.
- **Zielbild:** Per kurzem ADR (Vorlage §7.B der Wissenssammlung) entscheiden: entweder offiziell Linux-only (inkl. Bereinigung verwaister Nicht-Linux-Fragmente) oder schmaler OS-Port für `internal/terminal` + CI-Cross-Compile-Check.

---

## 3. Konkreter Maßnahmenkatalog: Deterministisches Handling in `s0lite` (`D1`–`D5`)

Leitlinie aus **§8.A Nr. 2 & Nr. 7**: Jede Regel, die heute nur als Prosa im System-Prompt steht oder bei Fehlverhalten Modell-Disziplin voraussetzt, wird — wo technisch eindeutig entscheidbar — als **deterministischer Check im Go-Harness oder Quality Gate** verankert.

### Übersicht & empfohlene Umsetzungsreihenfolge

| Paket | Priorität | Thema | Hauptdateien | Warum diese Reihenfolge? |
|---|---|---|---|---|
| **D1** | **P0 (Bugfix)** | Spill-to-File-Lifecycle nach `/clear` & `/cd` reparieren | `internal/terminal/shell_manager.go`, `internal/terminal/spill.go`, `internal/terminal/commands.go`, `cmd/s0lite/main.go` | Kleinster, lokal isolierter Eingriff; behebt aktiven Kontext-Bloat im laufenden Betrieb sofort. |
| **D5** | **P1 (Gate)** | Architektur-Fitness-Functions im Test-/Quality-Gate | `internal/integration/architecture_test.go`, `scripts/quality-gate.sh` | Sichert Modulgrenzen deterministisch ab, bevor weitere Pakete geändert werden. |
| **D2** | **P1 (Harness)** | Deterministische JSON-Schema-Validierung vor `tools.invoke` | `internal/tools/schema.go`, `internal/tools/registry.go`, `internal/tools/registry_test.go` | Fängt ungültige Tool-Aufrufe zentral mit `0` Seiteneffekten ab (*Single Record Principle*). |
| **D3** | **P1 (Loop)** | Deterministischer Doom-Loop-Breaker im Agent-Loop | `internal/agent/loop.go`, `internal/agent/loop_turn.go`, `internal/agent/loop_test.go` | Verhindert Token-Verbrennung bei wiederholten identischen Fehlaufrufen vor `MaxSteps=200`. |
| **D4** | **P2 (Router)** | Zero-Token-Router: `unknown case`-Tracking, Shadowing-Check & Golden-Tests | `internal/plugins/router/router.go`, `internal/plugins/router/router_hooks.go`, `internal/plugins/router/ui_commands.go` | Vervollständigt die Pflichtmaßnahmen aus §1.B Nr. 11 gegen stille Routing-Drift. |

---

### Paket D1: Deterministischer Spill-to-File-Lifecycle (`internal/terminal`)

- **Ist-Befund (live verifiziert):**
  - `internal/terminal/commands.go:258` registriert auf `After("chat.end")` den Aufruf `mgr.CloseAll()`. Ebenso ruft `cmd/s0lite/main.go:248` beim Verzeichniswechsel (`/cd`) `mgr.CloseAll()` auf.
  - `Manager.CloseAll()` (`internal/terminal/shell_manager.go:512-526`) setzt `m.closed = true` dauerhaft und löscht `m.spillDir`.
  - Da dieselbe `Manager`-Instanz über `/clear` (`chat.end`) und `/cd` hinweg für die gesamte Prozesslaufzeit weiterverwendet wird, liefert `ensureSpillDirLocked()` (`internal/terminal/spill.go:68-70`) ab dem ersten `/clear` oder `/cd` bei jeder großen Terminal-Ausgabe (`> 4.000` Runes) deterministisch `errors.New("terminal manager closed")`.
  - Folge: `maybeSpillOutput` fällt auf `[spill failed: terminal manager closed]\n<bis zu 20.000 Runes Fallback>` zurück — Spill-to-File ist für den Rest der Prozesslaufzeit außer Kraft gesetzt.
- **Zielvertrag:**
  1. `Manager.ResetSessions()` einführen: beendet alle laufenden Shells, räumt das bisherige `spillDir` auf und setzt `spillSeq = 0`, lässt aber `m.closed = false`, sodass nachfolgende Befehle bei Bedarf deterministisch ein frisches `spillDir` anlegen.
  2. `After("chat.end")` (`internal/terminal/commands.go`) und `cwdExt.ReloadFunc` (`cmd/s0lite/main.go:248`) rufen `mgr.ResetSessions()` statt `mgr.CloseAll()` auf.
  3. `mgr.CloseAll()` bleibt der endgültige Shutdown-Pfad beim Prozessende (`cmd/s0lite/main.go:519`) und verweigert danach weiterhin deterministisch neue Spill-Verzeichnisse (und optional neue PTY-Spawns).
- **Abnahmetests (`internal/terminal/spill_test.go`):**
  - Großer Output (`> DefaultSpillThresholdChars`) → `/clear` (`chat.end` / `ResetSessions()`) → altes `spillDir` ist gelöscht → nächster großer Output erzeugt neues `spillDir` ohne `[spill failed: ...]`.
  - Nach finalem `CloseAll()` bleibt `ensureSpillDirLocked()` fail-closed.

---

### Paket D2: Deterministische JSON-Schema-Validierung im Tool-Harness (`internal/tools`)

- **Ist-Befund:**
  - Jedes Tool deklariert sein Vertragsschema in `Tool.Parameters` (`map[string]any`, OpenAI-kompatibles JSON-Schema-Subset).
  - `Registry.Run` (`internal/tools/registry.go:349-360`) prüft vor `tools.invoke` nur `json.Unmarshal([]byte(rawArgs), &args)`. Weder `required`, noch Feldtypen (`string`, `integer`, `number`, `boolean`, `array`, `object`), `enum`, `minimum`/`maximum`, `minLength` oder `additionalProperties: false` werden durch `Registry.Run` validiert.
  - Folge: Ungültige Modell-Aufrufe (z. B. Tippfehler in Parameternamen wie `cmd` statt `command`, falscher Typ `"session": "1"`, ungültiger Enum-Wert) laufen in Tool-Handler hinein und werden dort uneinheitlich, unvollständig oder stillschweigend mit Nullwerten verarbeitet.
- **Zielvertrag:**
  1. Reiner Go-Stdlib-Validator `ValidateArgs(schema map[string]any, args map[string]any) error` in `internal/tools/schema.go` für das in `s0lite` genutzte JSON-Schema-Subset (`type`, `properties`, `required`, `additionalProperties`, `enum`, `minimum`, `maximum`, `minLength`, verschachtelte `object`-/`array`-`items`).
  2. Keine stille Typ-Koerzierung (Ausnahme in Go `encoding/json`: ganzzahlige `float64` wie `2.0` ohne Nachkommaanteil erfüllen `integer`, nicht-ganzzahlige wie `2.5` oder Strings wie `"2"` werden abgewiesen).
  3. Validierung läuft in `Registry.Run` deterministisch unmittelbar nach `json.Unmarshal` und **vor** `tools.start`/`tools.invoke` (bzw. mit sauberem Fehler-Result `OK: BoolPtr(false)` ohne Handler-Seiteneffekt) und nennt den exakten Feldpfad + erwarteten Vertrag (z. B. `Error: invalid arguments for tool "terminal": field "session" must be integer (got string)`).
  4. Rückwärtskompatibilität: Ist `Tool.Parameters == nil` oder leer, bleibt das Verhalten unverändert. Bei `additionalProperties` gilt JSON-Schema-Standard (nur bei explizitem `additionalProperties: false` werden unbekannte Keys abgewiesen — oder optional strikt für Built-in-Tools durch explizites `additionalProperties: false` in deren Schema).

---

### Paket D3: Deterministischer Doom-Loop-Breaker im Agent-Loop (`internal/agent`)

- **Ist-Befund:**
  - `Agent.runLoop` (`internal/agent/loop_turn.go:208-358`) bricht erst bei `DefaultMaxSteps = 200` hart ab.
  - Für komplett leere Modellantworten existiert `s0lite/heal` (Abbruch nach 3 leeren Antworten). Für **identisch wiederholte Tool-Aufrufe** (insbesondere fehlgeschlagene Aufrufe mit `res.OK != nil && !*res.OK`) existiert jedoch keine deterministische Bremse.
- **Zielvertrag:**
  1. Pro `runLoop`-Aufruf (Turn-lokal, kein globaler Zustand) wird ein deterministischer Tracker geführt, der pro Schritt die Signatur ausgeführter Tool-Calls berechnet: `sha256(toolName + "\x00" + canonicalJSON(args))`.
  2. Schlägt exakt derselbe Tool-Call (identischer Name + identische kanonische Argumente) `N`-mal in Folge fehl (Default `agent.maxRepeatedToolErrors = 3`, über `Config` konfigurierbar, `<= 0` deaktiviert):
     - Beim `N`-ten Auftreten wird der identische Aufruf **nicht erneut ausgeführt** (Kurzschluss vor `tools.Run`), sondern deterministisch mit einer klaren Fehlermeldung beantwortet (`Error: identical failing tool call repeated 3 times in a row; do not retry the exact same arguments — inspect the error, adjust parameters, or report the blocker.`).
     - Ignoriert das Modell auch diesen Kurzschluss direkt im Folgeschritt erneut mit derselben Signatur (`N+1`), beendet `runLoop` den Turn kontrolliert mit `ErrRepeatedToolCallLoop`, statt bis Schritt 200 weiterzulaufen.
  3. Erfolgreiche identische Polling-Aufrufe — insbesondere `terminal` mit leerem `command` zum Warten auf eine laufende Session (`OK == true` oder geänderter Output) — werden **nicht** fälschlich als Fehler-Loop blockiert.

---

### Paket D4: Zero-Token-Router-Härtung gegen Regel-Drift (`internal/plugins/router`)

- **Ist-Befund:**
  - `onBeforeAgentTurn` (`internal/plugins/router/router_hooks.go:414-428`) iteriert linear über `rc.Rules` und bricht beim ersten Match ab (`break`).
  - Weder nicht klassifizierbare Prompts (`unknown case`), noch mehrfach matchende Regeln (Ambiguität), noch statisch unerreichbare Regeln (z. B. Catch-all-Regel vor spezifischer Regel) werden sichtbar gemacht (§1.B Nr. 11 der Wissenssammlung).
- **Zielvertrag:**
  1. **Statische Regel-Prüfung (`LoadConfig` / `/router status`):** Erkennt deterministisch unerreichbare/beschattete Regeln (z. B. eine Regel ohne `Match` und mit deckungsgleichem/offenem `MinLen..MaxLen`-Intervall steht vor einer spezielleren Regel desselben oder globalen Scopes) und meldet sie in `RouterConfig.Errors` / Warnungen.
  2. **`unknown case`- & Ambiguitäts-Zähler (in-memory Telemetrie):** Erfasst pro Session deterministisch `matched`, `unmatched (unknown)` und `multi_match`-Fälle (wenn `> 1` Regel denselben Prompt getroffen hätte) und weist diese in `/router status` datensparsam (ohne Speicherung roher PII-Prompts) aus.
  3. **Deterministischer Golden-Check (`/router check` / Config-Testfälle):** Optionales Feld `router.tests` (`[{prompt, expectTier}]`) bzw. CLI-/Slash-Subcommand `/router test <prompt>`, das deterministisch alle matchenden Regeln, die gewählte Regel, etwaige Cache-Guard-Entscheidungen und die Begründung ohne LLM-Call ausgibt.

---

### Paket D5: Automatisierte Architektur-Fitness-Functions (`internal/integration`)

- **Ist-Befund:**
  - `scripts/quality-gate.sh` sichert Formatierung, Zero-Dependency in `go.mod`, `go vet`, Race-Tests und `govulncheck` ab, enthält aber keinen Test gegen Paket-Kopplungsdrift oder Dateigrößen-Regressionen (§7.C der Wissenssammlung).
- **Zielvertrag:**
  - Deterministischer Go-Test `internal/integration/architecture_test.go` (reine Go-Stdlib via `go/parser` + `os`, `0` Subprozess-Overhead, läuft in `go test ./...` unter `--fast`, `--merge` und `--release`):
    1. **Kernel-Reinheit:** `internal/core` darf kein anderes Paket unter `internal/*` oder `cmd/*` importieren (nur Go-Stdlib + `assets`).
    2. **Cross-Plugin-Isolation (Ratchet):** Kein Paket unter `internal/plugins/<A>` darf `internal/plugins/<B>` importieren — mit expliziter, eingefrorener Legacy-Allowlist (`internal/plugins/memory -> internal/plugins/mcp`), die nur schrumpfen, nicht wachsen darf (schlägt fehl, sobald ein neuer Cross-Plugin-Import hinzukommt oder ein abgebauter Eintrag veraltet in der Allowlist stehen bleibt).
    3. **Plugin-zu-Extensions-Ratchet:** Friert die bestehenden 14 `internal/plugins/* -> internal/extensions`-Imports als Obergrenze ein, sodass keine weiteren Plugins an `internal/extensions` gekoppelt werden und jede Entkopplung (`H1`) sofort dauerhaft abgesichert wird.
    4. **Dateigrößen-Budget (Clean Code / God-File-Schutz):** Produktions-Go-Dateien (`!_test.go`, ohne generierte/eingebettete Datentabellen auf expliziter Ausnahmeliste) überschreiten ein definiertes LOC-Budget (z. B. `1.000` LOC) nicht unbemerkt.

---

## 4. Annahmen, Abgrenzung & Verifikationsstatus

- **Datenminimierung & Artefaktklasse:** Dieses Dokument ist eine statische, versionskontrollierte Architektur- und Potenzialanalyse im Repo (`docs/reviews/`). Es enthält ausschließlich technische Code-Metriken, Paketgraphen und Repo-relative Pfade — keine Secrets, keine personenbezogenen Daten und keine rohen Sitzungs-Payloads.
- **Keine Produktionscode-Änderung in diesem Schritt:** Gemäß §8.A Nr. 5 (*Plan → Code → Verify*) wurden zur Erstellung dieser Analyse keine Go-Quelldateien verändert. Vorbestehende lokale Arbeitsbaumänderungen in `examples/memory-mcp-markdown/*` blieben unberührt.
- **Verifikationsnachweis der erhobenen Fakten:**
  - `gofmt -l .` → `0` unformatierte Dateien.
  - `go vet ./...` → `exit 0`.
  - Paket-Imports und LOC-Metriken deterministisch über `go list -json ./...` und Datei-Zeilenzählung gegen `HEAD` `10f6603` (`v0.2.7`) erhoben.
  - Spill-to-File-Lifecycle-Befund (`D1`) sowohl im Quellcode (`internal/terminal/commands.go:258`, `shell_manager.go:512-514`, `spill.go:68-70`) als auch durch Live-Beobachtung (`[spill failed: terminal manager closed]`) bestätigt.
- **Verifikationslücke:** Ein vollständiger `go test -race ./...`-Lauf wurde für diesen reinen Dokumentationsschritt nicht ausgeführt (folgt verbindlich bei der Code-Umsetzung der Pakete `D1`–`D5` über `./scripts/quality-gate.sh --merge`).
