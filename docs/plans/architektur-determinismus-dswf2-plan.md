# s0lite — Umsetzungsplan mit `dswf-2`: Architektur-Härtung & Deterministisches Handling

**Status:** Abgeschlossen (2026-12-24; alle 20 Issues `#144`–`#163` / PRs `#164`–`#183` auf `main` gemergt)  
**Datum:** 2026-12-23 (aktualisiert 2026-12-24 nach `v0.2.8` / `#141`)  
**Grundlage:** [`docs/reviews/s0lite-architektur-determinismus-review-20261223.md`](../reviews/s0lite-architektur-determinismus-review-20261223.md) (Code-Snapshot `v0.2.7` / `10f6603`; abgeglichen gegen `v0.2.8` / `f383230`)  
**Ausführung:** Deterministische Software-Factory `dswf-2` (`.dswf/config.toml`: `base_branch = "main"`, `queue_label = "factory"`, `concurrency = 1`, `agent_timeout_seconds = 900`, `gate_timeout_seconds = 300`, `[merge] policy = "auto"`)

---

## 1. Leitplanken für den `dswf-2`-Zuschnitt (Timeout-, Gate- & Konfliktschutz)

Damit weder der Builder-/Reviewer-Lauf (`900 s`) noch das Sandbox-Gate (`300 s`, `.dswf/checks.sh`: `gofmt -l .`, `go vet ./...`, `go test ./...`) in Timeouts oder Merge-Konflikte laufen, gelten für alle Issues verbindliche Regeln:

1. **Kleiner, kohärenter Dateischnitt je Issue:**
   - Maximal **1–4 Produktionsdateien** (+ gezielte `*_test.go`-Dateien) und **≤ 220 Netto-Prod-LOC** je Issue.
   - Große Bestandsdateien (z. B. `internal/plugins/router/router_hooks.go` mit `863` LOC, `internal/plugins/router/router.go` mit `745` LOC, `internal/agent/loop.go` mit `526` LOC) werden nicht monolithisch aufgebläht; neue Logik wird in eigene fokussierte Dateien (`schema.go`, `loop_breaker.go`, `router_validate.go`, `router_telemetry.go`, `router_check.go`) gelegt.
   - Jedes Issue benennt im Abschnitt `## Tests` einen schnellen, paketlokalen `go test`-Befehl für die Builder-Iteration, bevor am Ende das Voll-Gate (`.dswf/checks.sh`) läuft.
2. **Strikte Abhängigkeitskette (`depends_on:`) ohne Dateiüberlappung:**
   - `dswf-2` wertet `depends_on: #<nr>, #<nr>` im Issue-Body deterministisch aus und startet einen Job erst, wenn alle referenzierten Vorgänger-Issues im Zustand `merged` sind.
   - Alle Issues, die gemeinsame Dateien berühren (z. B. `internal/tools/registry.go`, `internal/plugins/router/*`, `internal/integration/architecture_test.go`, `cmd/s0lite/main.go`), sind im DAG streng totalgeordnet.
3. **Zweistufige Issue-Anlage mit `dswf issue check` (Exit `0` vor Queue-Freigabe):**
   - **Schritt A:** Issues in topologischer Reihenfolge auf GitHub **ohne** Label `factory` anlegen, sodass echte Issue-Nummern existieren (keine `#<I-...>`-Platzhalter).
   - **Schritt B:** Finale Issue-Bodies (mit echten `depends_on: #<nr>`-Nummern und den vier Pflichtabschnitten `## Ziel`, `## Betroffene Dateien`, `## Akzeptanzkriterien` mit `- [ ]`-Checkboxen, `## Tests`) gegen `dswf issue check` prüfen:
     - Kein Pfad aus der vollständigen `protected_paths`-Liste in `.dswf/config.toml` (`.dswf/**`, `.github/**`, `AGENTS.md`, `CLAUDE.md`, `GEMINI.md`, `.mcp.json`, Editor-/CI-Verzeichnisse usw.) unter `## Betroffene Dateien`.
     - Keine Substrings der Host-Mess-Heuristik (`messen` inkl. `angemessen`/`bemessen`, `gemessen`, `laufzeit`, `sekunden`, `auf dem host`) in `## Akzeptanzkriterien` und keine Platzhalter-Tokens im Text.
   - **Schritt C:** Erst nach `dswf issue check` mit Exit-Code `0` wird das Label `factory` gesetzt und `dswf queue --sync` ausgeführt.

---

## 2. Operator-Vorbereitung (`OP-0`) vor dem ersten Fabriklauf

Vor dem Start von `dswf run` müssen folgende Vorbedingungen als Operator-Schritte hergestellt und verifiziert werden:

1. **Haupt-Checkout sauber & mit `origin/main` synchron (`base_sync_dirty`-Schutz):**
   - Die früheren lokalen Änderungen in `examples/memory-mcp-markdown/{README.md,main.go,main_test.go}` sind per PR `#139` auf `main` gemergt. Vor `dswf run` muss `git status --porcelain` außerhalb `.dswf/` leer sein (inkl. gemergtem Plan-Update nach `v0.2.8`).
2. **Go-Toolchain im `bwrap`-Sandbox-Profil verankern & Gate gegen `300 s` prüfen *(erledigt in PR `#140`)*:**
   - Auf dem Host liegt `go` (`go1.26.8`) unter `/home/ix/.local/go/bin/go`.
   - Per Operator-PR `#140` wurden `.dswf/config.toml` (`[sandbox]` mit `tool_dirs`, `ro_paths`, `cache_env`) sowie diese Plan-Datei auf `main` aufgenommen:
     ```toml
     [sandbox]
     tool_dirs = ["~/.local/go/bin", "~/go/bin"]
     ro_paths = ["~/.local/go", "~/go/pkg/mod"]
     cache_env = ["GOCACHE"]
     ```
3. **Verifizierbare `OP-0`-Abnahme vor Queue-Freigabe:**
   - `git status --porcelain` leer, `HEAD == origin/main`.
   - `dswf doctor` ohne `stack_tools`-Warnung (`go` + `gofmt` im Sandbox-Profil verfügbar, Branch-Protection auf `main` aktiv, Provider-CLIs bereit).
   - Sandbox-/Gate-Probelauf von `.dswf/checks.sh` schließt deutlich innerhalb von `gate_timeout_seconds = 300` mit Exit `0` ab (verifiziert am 2026-12-23: `dswf doctor` meldet `[PASS] builder_sandbox`, `[PASS] builder_commands`, `[PASS] stack_tools`; `./.dswf/checks.sh` läuft in `15 s` mit Exit `0`).

---

## 3. Abhängigkeitsgraph (DAG) & Wellenplan

### Tranche 1 — Deterministisches Handling (`D1`–`D5`) & Kosten-Observability (`H4`) *(Kernumfang, 9 Issues)*

```text
[OP-0: Arbeitsbaum sauber + .dswf/config.toml Sandbox-Profil auf main verifiziert]
   │
   ├──► I-01 (D1-Rest nach #141: Terminal Spill-Lifecycle ResetSession für /cd & spillSeq-Reset)
   │
   └──► I-02 (D5: Architektur-Fitness-Functions in internal/integration/architecture_test.go)
          │
          ├──► I-03 (D2a: Reiner JSON-Schema-Validator ValidateArgs in internal/tools)
          │      └──► I-04 (D2b: ValidateArgs in Registry.Run vor tools.title/start/invoke)
          │             └──► I-05 (D3: Turn-lokaler Doom-Loop-Breaker in internal/agent)
          │
          ├──► I-06 (D4a: Router Statische Shadowing-/Erreichbarkeitsprüfung)
          │      └──► I-07 (D4b: Router In-Memory-Telemetrie + /router status)
          │             └──► I-08 (D4c: Router Golden-Check router.tests + /router test)
          │
          └──► I-09 (H4: Kosten-Observability review.usage in review_plan)
```

### Tranche 2 — Strukturelle Architektur-Hebel (`H1`, `H2`, `H5`) *(freigegeben, 11 kleine Issues, konfliktfrei geordnet)*

```text
I-01 + I-02 ──► I-10 (H1a: Cross-Plugin-Import memory -> plugins/mcp auflösen; Cross-Plugin-Ratchet 1 -> 0)
                  └──► I-11 (H1b: Model-/Reasoning-/Ask-Ports in core; anthropic, codex, gemini entkoppeln; Ratchet 14 -> 11)
                         └──► I-12 (H1c: kimi, memory, tips von extensions entkoppeln; Ratchet 11 -> 8)
                                └──► I-13a (H1d-1: Statusline-/Box-Ports in core; goal & update entkoppeln; Ratchet 8 -> 6)
                                       └──► I-13b (H1d-2: voice & transcript von extensions entkoppeln; Ratchet 6 -> 4)

I-08 + I-13b ──► I-14 (H2a: Generische typisierte Hook-Helfer in core + Migration heal & router)
                  └──► I-15 (H1e: Session-/Dialog-Ports; pipe, acp, router entkoppeln; Ratchet 4 -> 1)
I-09 + I-15 ─────────► I-16 (H1f: review von extensions entkoppeln; Plugin->Extensions-Ratchet 1 -> 0)
I-01 + I-04 + I-05 + I-16 ──► I-17 (H2b: Explizite Dependency Injection statt stiller nil-Globals in agent/tools/main)
I-01 + I-15 ──► I-18a (H5a: Darwin-FD-Dup für pipe/acp + Bereinigung unnötiger linux-Build-Tags)
                  └──► I-18b (H5b: pty_darwin.go + ADR 0001 Linux/macOS + Cross-Compile-Test darwin/arm64 & amd64)
```

> **Abgrenzung `H3` (`internal/plugins/review/delivery_*.go`, `9.160` LOC):** Gemäß Review-Empfehlung keine weiteren Shell-Parser-Schichten anhäufen; eine Verlagerung an die Prozess-/Transportgrenze (`git`/`gh`-Shim) betrifft eine zentrale Sicherheitsgrenze und wird bei Bedarf als eigenständiger Architektur-Spike/ADR außerhalb dieses Batch-Laufs geplant.

---

## 4. Issue-Spezifikationen — Tranche 1 (`I-01` bis `I-09`)

### `I-01` — `D1`: Verbleibenden Spill-to-File-Lifecycle für `/cd` und `spillSeq` vervollständigen (`ResetSession`)
- **Abhängigkeiten:** keine Issue-Abhängigkeiten (setzt `OP-0`-Abnahme vor Queue-Freigabe voraus)
- **Vorarbeit auf `main` (`v0.2.8` / PR `#141`):** `Manager.ResetSession()` (`closeShells(false)`) in `internal/terminal/shell_manager.go` sowie die `After("chat.end")`-Anbindung (`/clear`, `/new`, `/resume`) in `internal/terminal/commands.go` samt Basis-Tests in `internal/terminal/spill_test.go` sind bereits umgesetzt. Die eingeführte Methodensignatur `ResetSession()` (Singular) wird beibehalten.
- **Betroffene Dateien (4):**
  - `internal/terminal/shell_manager.go`
  - `cmd/s0lite/main.go`
  - `internal/terminal/spill_test.go`
  - `cmd/s0lite/main_test.go`
- **Vertrag:**
  - `Manager.ResetSession()` (`closeShells(false)` in `internal/terminal/shell_manager.go`) setzt beim Session-Reset zusätzlich `m.spillSeq = 0` zurück, sodass eine Folgesession im frischen `spillDir` deterministisch wieder bei `out-1.txt` beginnt. Ist der Manager bereits final geschlossen (`m.closed == true`), bleibt `m.closed == true` unverändert (ein geschlossener Manager darf durch `ResetSession()` niemals wieder geöffnet werden).
  - `cwdExt.ReloadFunc` (`/cd`, `cmd/s0lite/main.go`) ruft `mgr.ResetSession()` statt `mgr.CloseAll()` auf (analog zu `After("chat.end")` in `internal/terminal/commands.go`).
  - `mgr.CloseAll()` bleibt der endgültige Shutdown-Pfad beim Prozessende (`cmd/s0lite/main.go`) und hält `ensureSpillDirLocked()` danach fail-closed.
- **Akzeptanzkriterien:**
  - [ ] Nach großem Output (`> DefaultSpillThresholdChars`) löscht `ResetSession()` das bisherige `spillDir`, setzt `spillSeq` auf `0` zurück, und der nächste große Output legt fehlerfrei `out-1.txt` in einem frischen `spillDir` ohne `[spill failed: terminal manager closed]` an.
  - [ ] Der `/cd`-Reload-Pfad (`cwdExt.ReloadFunc` in `cmd/s0lite/main.go`) nutzt `ResetSession()` statt `CloseAll()`, sodass Spill-to-File auch nach einem Verzeichniswechsel aktiv bleibt.
  - [ ] Die Sequenz `CloseAll()` gefolgt von `ResetSession()` öffnet den Manager nicht wieder; `ensureSpillDirLocked()` schlägt danach weiterhin fehl.
- **Gezielter Testbefehl:** `go test -race ./internal/terminal/... ./cmd/s0lite/...`

---

### `I-02` — `D5`: Automatisierte Architektur-Fitness-Functions in `internal/integration`
- **Abhängigkeiten:** keine Issue-Abhängigkeiten (setzt `OP-0`-Abnahme vor Queue-Freigabe voraus)
- **Betroffene Dateien (1):**
  - `internal/integration/architecture_test.go` *(neu; läuft automatisch in `.dswf/checks.sh` und `scripts/quality-gate.sh` über `go test ./...` ohne doppelte Testausführung)*
- **Vertrag:**
  - Reiner Go-Stdlib-AST-Scan (`go/parser.ParseFile` mit `parser.ImportsOnly` über alle `.go`-Dateien des Repos unabhängig von `//go:build`-Tags, `0` Subprozesse):
    1. **Kernel-Reinheit:** Produktions- und Testdateien in `internal/core` (exkl. externe `core_test`-Pakete, falls vorhanden — konkret alle Produktionsdateien `!_test.go` unter `internal/core`) importieren kein Paket unter `github.com/Sternrassler/s0lite/internal/*` oder `cmd/*` (nur Stdlib + `assets`).
    2. **Cross-Plugin-Ratchet (eindeutige Paketkanten):** Über alle Produktionsdateien (`!_test.go`) unter `internal/plugins/<A>` werden eindeutige Importkanten `A -> B` zu anderen Paketen `internal/plugins/<B>` erhoben und exakt gegen die eingefrorene Menge `{"memory -> mcp"}` geprüft (schlägt fehl bei jeder neuen Kante **und** sobald eine abgebaute Kante noch in der Allowlist steht).
    3. **Plugin-zu-Extensions-Ratchet (eindeutige Paketkanten):** Prüft über alle Produktionsdateien (`!_test.go`) unter `internal/plugins/<P>`, dass die Menge der Plugins mit Import `github.com/Sternrassler/s0lite/internal/extensions` exakt der eingefrorenen 14er-Menge (`acp`, `anthropic`, `codex`, `gemini`, `goal`, `kimi`, `memory`, `pipe`, `review`, `router`, `tips`, `transcript`, `update`, `voice`) entspricht (wächst nie; muss bei Entkopplung nachgezogen werden).
    4. **Dateigrößen-Budget:** Keine Produktions-Go-Datei (`!_test.go`) im Repo überschreitet `1.000` Zeilen (explizite, initial leere Ausnahmekarte `map[string]int` nur für dokumentierte eingebettete Datentabellen).
- **Akzeptanzkriterien:**
  - [ ] Alle vier Fitness-Prüfungen laufen ohne Subprozess-Aufrufe rein über die Go-Stdlib grün gegen den aktuellen Repo-Stand.
  - [ ] Die Ratchet-Helfer schlagen in Unit-Tests sowohl bei einer neu hinzugekommenen Importkante als auch bei einem veralteten Allowlist-Eintrag deterministisch fehl.
  - [ ] Der Dateigrößen-Prüfer erkennt Überschreitungen von `1.000` Zeilen an synthetischen Testdaten zuverlässig.
- **Gezielter Testbefehl:** `go test -race ./internal/integration -run TestArchitecture`

---

### `I-03` — `D2a`: Deterministischer JSON-Schema-Validator `ValidateArgs` in `internal/tools`
- **Abhängigkeiten:** `depends_on: #<I-02>`
- **Betroffene Dateien (2):**
  - `internal/tools/schema.go` *(neu)*
  - `internal/tools/schema_test.go` *(neu)*
- **Vertrag:**
  - `ValidateArgs(schema map[string]any, args map[string]any) error` validiert Tool-Argumente ohne externe Abhängigkeiten gegen das in `s0lite` genutzte JSON-Schema-Subset: `type` (Einzelstring oder `[]any`/`[]string`, inkl. `"null"`), `properties`, `required`, `additionalProperties` (`bool` oder Sub-Schema-Map; Default `true` gemäß JSON-Schema-Standard), `enum`, `minimum`, `maximum`, `minLength`, `items` (für Arrays) und verschachtelte `object`-Eigenschaften. Unbekannte Schema-Schlüsselwörter werden vorwärtskompatibel ignoriert; `schema == nil` oder leeres Schema liefert `nil`.
  - Typstrenge ohne stille Koerzierung: unterstützt sowohl Standard-`encoding/json`-Typen (`float64`) als auch `json.Number` (präzisionssicher für 64-Bit-Ganzzahlen); `"2"` oder `2.5` scheitern bei `integer`, `2` und `2.0` bestehen; ausgelassene optionale Felder sind gültig, explizites JSON-`null` ist nur gültig, wenn das Feldschema `"null"` zulässt oder kein `type` erzwingt.
  - Deterministische Fehlerreihenfolge: `required`-Felder in Deklarationsreihenfolge, `properties`- und `additionalProperties`-Prüfungen in lexikografisch sortierter Schlüsselreihenfolge; Fehlermeldung nennt den exakten Feldpfad (z. B. `field "self_check.exitCode" must be integer (got string)`).
- **Akzeptanzkriterien:**
  - [ ] `ValidateArgs` prüft `type`, `required`, `properties`, `additionalProperties`, `enum`, `minimum`, `maximum`, `minLength`, `items` und verschachtelte Objekte deterministisch.
  - [ ] Fehlermeldungen sind bei mehreren gleichzeitigen Verstößen durch sortierte Schlüsselreihenfolge reproduzierbar stabil und nennen den exakten Feldpfad.
  - [ ] Alle bestehenden Built-in-Tool-Schemata in `s0lite` akzeptieren ihre regulären gültigen Aufrufe (inkl. ausgelassener optionaler Parameter) fehlerfrei.
- **Gezielter Testbefehl:** `go test -race ./internal/tools -run TestValidateArgs`

---

### `I-04` — `D2b`: Schema-Validierung in `Registry.Run` vor Hook- & Handler-Ausführung verdrahten
- **Abhängigkeiten:** `depends_on: #<I-03>`
- **Betroffene Dateien (2):**
  - `internal/tools/registry.go`
  - `internal/tools/registry_test.go`
- **Vertrag:**
  - In `Registry.Run` erfolgt das JSON-Parsing präzisionssicher (`json.NewDecoder` mit `UseNumber()`, falls `ValidateArgs` `json.Number` nutzt, bzw. kompatible Normalisierung für Handler, die `float64` erwarten — wichtig: nach erfolgreicher Validierung oder vor Übergabe an bestehende Handler bleiben `args`-Werttypen zu `json.Unmarshal` kompatibel, damit kein bestehender Tool-Handler bei `args["limit"].(float64)` bricht!).
  - Unmittelbar nach dem JSON-Unmarshal und **vor** `Step`-Anlage, `tools.title`, `tools.start`, `tools.invoke` und `tools.finish` ruft `Registry.Run` `ValidateArgs(matched.Parameters, args)` auf.
  - Schlägt `ValidateArgs` fehl, kehrt `Registry.Run` exakt wie beim Ungültiges-JSON-Pfad sofort mit `Result{Text: Shorten(fmt.Sprintf("Error: invalid arguments for tool %q: %v", matched.Name, err), MaxOutputChars), OK: BoolPtr(false)}, nil` zurück (`0` Handler-Aufrufe, `0` `tools.start`/`tools.invoke`-Seiteneffekte).
- **Akzeptanzkriterien:**
  - [ ] Ungültige Tool-Argumente werden in `Registry.Run` vor `tools.title`, `tools.start` und `tools.invoke` abgewiesen; weder Tool-Handler noch Start-/Invoke-Hooks feuern.
  - [ ] Gültige Aufrufe erhalten in `args` weiterhin exakt dieselben Go-Werttypen wie unter `json.Unmarshal` (`float64` für Zahlen), sodass bestehende Tool-Handler unverändert funktionieren.
  - [ ] Tools ohne `Parameters`-Schema (`nil` oder leer) behalten ihr bisheriges Verhalten bei.
- **Gezielter Testbefehl:** `go test -race ./internal/tools/...`

---

### `I-05` — `D3`: Deterministischer Turn-lokaler Doom-Loop-Breaker im Agent-Loop
- **Abhängigkeiten:** `depends_on: #<I-04>` *(transitiv nach `I-02` und `I-03`)*
- **Betroffene Dateien (4):**
  - `internal/agent/loop_breaker.go` *(neu)*
  - `internal/agent/loop.go`
  - `internal/agent/loop_turn.go`
  - `internal/agent/loop_breaker_test.go` *(neu)*
- **Vertrag:**
  -Konfiguration: `DefaultMaxRepeatedToolErrors = 3`; Feld `MaxRepeatedToolErrors int` auf `agent.Agent` (`0` = `DefaultMaxRepeatedToolErrors`, `< 0` = deaktiviert) sowie optionales JSON-Config-Feld `agent.maxRepeatedToolErrors` (Werte `<= 0` in der JSON-Config setzen `Agent.MaxRepeatedToolErrors = -1`, deaktivieren also gemäß Review-Vertrag).
  - Signatur: `sha256(toolName + "\x00" + canonicalArgs(rawArgs))`; gültiges JSON wird mit sortierten Objektschlüsseln kanonisiert, ungültiges Roh-JSON wird getrimmt als Rohstring gehasht (damit auch identisch kaputtes JSON erfasst wird).
  - Zähl- & Kurzschluss-Semantik (widerspruchsfrei):
    - Pro Turn verfolgt der Tracker aufeinanderfolgende Fehlschläge (`res.OK != nil && !*res.OK`) derselben Signatur (in parallelen Tool-Batches deterministisch in `msg.ToolCalls`-Indexreihenfolge ausgewertet).
    - Die ersten `N` identischen Versuche (bei Default `N = 3`: Versuche 1, 2 und 3) werden regulär über `tools.Run` ausgeführt — erholt sich ein transienter Fehler beim 2. oder 3. Versuch (`OK == true`), wird der Zähler auf `0` zurückgesetzt.
    - Schlagen `N` identische Aufrufe in Folge fehl, wird der **`(N+1)`-te** identische Aufruf **vor** `tools.Run` kurzgeschlossen und erhält als Tool-Result `OK: BoolPtr(false)` mit `Error: identical failing tool call repeated 3 times in a row; do not retry the exact same arguments — inspect the error, adjust parameters, or report the blocker.`.
    - Sendet das Modell unmittelbar im nächsten Schritt denselben Aufruf ein **`(N+2)`-tes** Mal, beendet `runLoop` den Turn kontrolliert mit `ErrRepeatedToolCallLoop`.
  - Jeder erfolgreiche Aufruf (`res.OK == nil || *res.OK`, z. B. `terminal`-Polling mit leerem `command`) oder ein Aufruf mit anderer Signatur setzt die Fehlerserie zurück.
- **Akzeptanzkriterien:**
  - [ ] Äquivalente JSON-Objekte mit unterschiedlicher Schlüsselreihenfolge sowie identisch ungültige Roh-Argumente erzeugen jeweils dieselbe Signatur.
  - [ ] Nach `N` (`3`) echten identischen Fehlaufrufen in Folge wird Versuch `N+1` ohne erneuten `tools.Run`-Aufruf kurzgeschlossen; ein weiterer unmittelbarer Wiederholungsversuch `N+2` bricht den Loop mit `ErrRepeatedToolCallLoop` ab.
  - [ ] Erfolgreiche identische Aufrufe (wie `terminal`-Polling) sowie geänderte Parameter setzen die Serie zurück und werden nicht blockiert; `agent.maxRepeatedToolErrors <= 0` in der Config deaktiviert den Breaker.
- **Gezielter Testbefehl:** `go test -race ./internal/agent/...`

---

### `I-06` — `D4a`: Zero-Token-Router (1/3) — Statische Regel-Shadowing- & Erreichbarkeitsprüfung
- **Abhängigkeiten:** `depends_on: #<I-02>`
- **Betroffene Dateien (4):**
  - `internal/plugins/router/router_validate.go` *(neu)*
  - `internal/plugins/router/router.go`
  - `internal/plugins/router/ui_commands.go`
  - `internal/plugins/router/router_validate_test.go` *(neu)*
- **Vertrag:**
  - Reine Funktion `ValidateRuleReachability(rules []RuleSpec) []string` prüft gültige (`!rule.invalid`) Regeln in Evaluationsreihenfolge auf deterministische Beschattung:
    - Eine frühere Regel `A` beschattet eine spätere Regel `B` vollständig, wenn `(A.Match == "" || A.Match == B.Match)` **und** das Längenintervall von `A` (`[A.MinLen, effMax(A.MaxLen)]` mit `MaxLen == 0` als `∞`) das Längenintervall von `B` (`[B.MinLen, effMax(B.MaxLen)]`) vollständig einschließt (`A.MinLen <= B.MinLen && effMax(A.MaxLen) >= effMax(B.MaxLen)`).
  - Neues Feld `Warnings []string` auf `RouterConfig` (getrennt von harten `Errors`, damit bestehende Konfigurationen aktiv bleiben); `/router status` gibt vorhandene `Warnings` in einem eigenen Warnblock aus.
- **Akzeptanzkriterien:**
  - [ ] Catch-all-Regeln (`match == ""`, offenes `maxLen == 0`) und identische Regex-Regeln mit umfassenderem `[minLen, maxLen]`-Intervall melden beschattete Folgeregeln deterministisch in `RouterConfig.Warnings`.
  - [ ] Teilüberlappende Längengrenzen oder unterschiedliche Regex-Muster erzeugen keinen Fehlalarm.
  - [ ] `/router status` zeigt erkannte Shadowing-Warnungen klar an, ohne valide Regeln zu deaktivieren.
- **Gezielter Testbefehl:** `go test -race ./internal/plugins/router -run TestValidateRule`

---

### `I-07` — `D4b`: Zero-Token-Router (2/3) — Datensparsame In-Memory-Telemetrie (`unknown case` & Ambiguität)
- **Abhängigkeiten:** `depends_on: #<I-06>`
- **Betroffene Dateien (4):**
  - `internal/plugins/router/router_telemetry.go` *(neu)*
  - `internal/plugins/router/router_hooks.go`
  - `internal/plugins/router/ui_commands.go`
  - `internal/plugins/router/router_telemetry_test.go` *(neu)*
- **Vertrag:**
  - Gemeinsame deterministische Klassifikationsfunktion `EvaluateRules(rules []RuleSpec, prompt string) (firstIdx int, matchCount int)` nutzt exakt dieselbe Match-Semantik (`minLen`, `maxLen`, `regex`, `!invalid`, Rune-/Zeichenlänge wie im bestehenden Hook) sowohl für die produktive Auswahl in `onBeforeAgentTurn` als auch für die Diagnose.
  - Thread-sicherer In-Memory-Zähler auf der Router-Instanz (`Matched uint64`, `Unmatched uint64`, `MultiMatch uint64`): `matchCount == 0` erhöht `Unmatched` (`unknown case`), `matchCount >= 1` erhöht `Matched`, `matchCount > 1` erhöht zusätzlich `MultiMatch`. Es werden **keine** Prompt-Inhalte oder Snippets gespeichert (0 PII).
  - `/router status` gibt die aktuellen Session-Zähler kompakt aus (`matched`, `unmatched`, `multi_match`).
- **Akzeptanzkriterien:**
  - [ ] Produktives Routing in `onBeforeAgentTurn` wählt weiterhin die erste passende Regel, zählt aber über `EvaluateRules` konsistent `matched`, `unmatched` und `multi_match`.
  - [ ] Die Telemetrie speichert keinerlei Prompt-Texte im Speicher oder Log und ist unter parallelen Zugriffen race-frei.
  - [ ] `/router status` zeigt die drei Telemetrie-Zählerwerte nachvollziehbar an.
- **Gezielter Testbefehl:** `go test -race ./internal/plugins/router -run TestRouterTelemetry`

---

### `I-08` — `D4c`: Zero-Token-Router (3/3) — Deterministischer Golden-Check (`router.tests` & `/router test`)
- **Abhängigkeiten:** `depends_on: #<I-07>`
- **Betroffene Dateien (4):**
  - `internal/plugins/router/router_check.go` *(neu)*
  - `internal/plugins/router/router.go`
  - `internal/plugins/router/ui_commands.go`
  - `internal/plugins/router/router_check_test.go` *(neu)*
- **Vertrag:**
  - Neues optionales `camelCase`-Config-Feld `router.tests` (`[]RouterTestSpec` mit `prompt` und `expectTier`; leerer `expectTier` prüft explizit auf `unknown case` / keinen Regel-Match):
    - Syntaktisch ungültige Einträge (z. B. fehlendes `prompt`-Feld oder unbekanntes `expectTier`) landen in `RouterConfig.Errors`.
    - Inhaltliche Golden-Abweichungen (Regel-Klassifikation über `EvaluateRules` liefert ein anderes Tier als `expectTier`) landen in `RouterConfig.Warnings` (kein harter Startup-Abbruch) und werden über den neuen Slash-Subcommand `/router check` explizit mit Pass/Fail-Zusammenfassung ausgegeben.
  - Neuer Slash-Subcommand `/router test <prompt>` wertet `<prompt>` mit `0` LLM-Tokens über `EvaluateRules` aus und zeigt alle matchenden Regeln (Index, Tier, Reason), das gewählte Regel-Tier (bzw. `unmatched`) sowie einen klaren Hinweis auf aktive Laufzeit-Kontextfaktoren (`mode`, `cache_guard`) an.
- **Akzeptanzkriterien:**
  - [ ] `router.tests` mit `{ "prompt": "...", "expectTier": "..." }` wird beim Config-Load deterministisch gegen `EvaluateRules` geprüft; Abweichungen erscheinen in `RouterConfig.Warnings` und in `/router check`.
  - [ ] `/router test <prompt>` gibt ohne LLM-Aufruf alle treffenden Regeln, die gewählte Regel bzw. `unmatched` und den aktiven Router-Modus aus.
  - [ ] Ungültige `router.tests`-Schemata (unbekanntes `expectTier`, Nicht-Objekt) werden sauber in `RouterConfig.Errors` gemeldet.
- **Gezielter Testbefehl:** `go test -race ./internal/plugins/router/...`

---

### `I-09` — `H4`: Kosten-Observability für `review_plan` vereinheitlichen (`review.usage`)
- **Abhängigkeiten:** `depends_on: #<I-02>`
- **Betroffene Dateien (3):**
  - `internal/plugins/review/plan_review.go`
  - `internal/plugins/review/plan_review_test.go`
  - `docs/architecture.md`
- **Vertrag:**
  - Sobald `client.CompleteIsolated(ctx, builtReq)` in `RunPlanReview` eine `resp` mit nicht-leerer `resp.Usage` zurückgibt (auch wenn die nachgelagerte Verdict-/Output-Validierung einer Linse fehlschlägt oder eine Nachbar-Linse einen Fehler meldet), wird `resp.Usage` auf dem jeweiligen Linsen-Slot festgehalten.
  - Im `review_plan`-Ausführungspfad emittiert das Plugin analog zu `plugin_run.go:389-396` für jeden ausgeführten Linsenlauf mit Token-/Kostenverbrauch deterministisch **in `lenses`-Slice-Reihenfolge** den Hook `review.usage` (`hooks.InvokeContext(ctx, "review.usage", nil, cand.Provider.Name, cand.Model, usage)`).
  - `docs/architecture.md` dokumentiert die konsistente `review.usage`-Emission für `review_run` und `review_plan`.
- **Akzeptanzkriterien:**
  - [ ] Ein `review_plan`-Lauf mit drei parallelen Linsen emittiert die `review.usage`-Events deterministisch in Linsen-Reihenfolge mit korrektem Provider, Modell und `llm.Usage`.
  - [ ] Auch bei einem Teillauf (z. B. Linse 1 liefert Usage, Linse 2 schlägt fehl oder liefert ungültiges Format nach `CompleteIsolated`) geht kein bereits angefallenes `review.usage`-Event verloren.
  - [ ] `docs/architecture.md` beschreibt die vereinheitlichte `review.usage`-Abrechnung zutreffend.
- **Gezielter Testbefehl:** `go test -race ./internal/plugins/review -run TestPlanReview`

---

## 5. Issue-Spezifikationen — Tranche 2 (`I-10` bis `I-18b`, freigegeben)

Tranche 2 ist in kleine, dateikonfliktfreie Einheiten (`≤ 4` Produktionsbereiche je Issue) zerlegt:

1. **`I-10` (`H1a`, `depends_on: #<I-01>, #<I-02>`):** Schmalen `ServerReserver`-Vertrag in `internal/mcp` ergänzen, `internal/plugins/mcp` & `internal/plugins/memory` sowie `cmd/s0lite/main.go` darauf umstellen und Cross-Plugin-Ratchet in `internal/integration/architecture_test.go` von `{"memory -> mcp"}` auf `{}` senken. *(Dateien: `internal/mcp/...`, `internal/plugins/mcp/plugin.go`, `internal/plugins/memory/plugin.go`, `cmd/s0lite/main.go`, `internal/integration/architecture_test.go` — falls nötig in `I-10a` Port + `I-10b` Migration/Ratchet teilbar).*
2. **`I-11` (`H1b`, `depends_on: #<I-10>`):** Schmale OAuth-/Prompt-/Model-Ports in `internal/core` bereitstellen und `anthropic`, `codex`, `gemini` von `internal/extensions` entkoppeln; Ratchet in `architecture_test.go` von `14` auf `11` senken.
3. **`I-12` (`H1c`, `depends_on: #<I-11>`):** `kimi`, `memory`, `tips` auf `internal/core`-Ports umstellen; Ratchet in `architecture_test.go` von `11` auf `8` senken.
4. **`I-13a` (`H1d-1`, `depends_on: #<I-12>`):** Statusline-/Box-Verträge in `internal/core` schneiden; `goal` und `update` von `internal/extensions` entkoppeln (max. 3–4 Produktionsdateien; `architecture_test.go` ist `*_test.go`); Ratchet von `8` auf `6` senken.
5. **`I-13b` (`H1d-2`, `depends_on: #<I-13a>`):** `voice` und `transcript` auf `internal/core`-Ports umstellen (max. 3–4 Produktionsdateien); Ratchet von `6` auf `4` senken.
6. **`I-14` (`H2a`, `depends_on: #<I-08>, #<I-13b>`):** Generische Paketfunktionen (`core.BeforeTyped`, `core.AfterTyped`, `core.WrapTyped` — Go-konform als generische Funktionen auf `*HookRegistry`, volle `[]any`-Abwärtskompatibilität) in `internal/core/hooks_typed.go` einführen und `internal/plugins/heal` + `internal/plugins/router` darauf migrieren.
7. **`I-15` (`H1e`, `depends_on: #<I-14>`):** Session-/Dialog-/Input-Ports in `internal/core` schneiden; `pipe`, `acp`, `router` von `internal/extensions` entkoppeln; Ratchet von `4` auf `1` senken.
8. **`I-16` (`H1f`, `depends_on: #<I-09>, #<I-15>`):** `internal/plugins/review` auf `internal/core`-Ports umstellen; Plugin-zu-Extensions-Ratchet in `architecture_test.go` von `1` auf `0` schließen.
9. **`I-17` (`H2b`, `depends_on: #<I-01>, #<I-04>, #<I-05>, #<I-16>`):** Stille globale `nil`-Fallbacks (`core.Hooks`, `tools.DefaultRegistry`, `llm.DefaultClient`) in `internal/agent` und `internal/tools` durch explizite Pflicht-Injection in `cmd/s0lite` und Tests ablösen.
10. **`I-18a` (`H5a`, `depends_on: #<I-01>, #<I-15>`):** OS-spezifischen FD-Redirect-Helfer (`syscall.Dup3` auf Linux, `syscall.Dup2` auf macOS/Darwin) für `internal/plugins/pipe` und `internal/plugins/acp` einführen sowie unnötige `//go:build linux`-Tags aus OS-agnostischen Dateien (`internal/terminal/spill.go`, `internal/terminal/commands.go`, `internal/extensions/background.go` samt Tests) entfernen.
11. **`I-18b` (`H5b`, `depends_on: #<I-18a>`):** `internal/terminal/pty_darwin.go` (`/dev/ptmx` mit `TIOCPTYGRANT`/`TIOCPTYUNLK`/`TIOCPTYGNAME` und `TIOCGETA`/`TIOCSETA`) ergänzen, ADR `docs/adr/0001-platform-support.md` (offizieller Support: Linux + macOS `amd64`/`arm64`) anlegen und Cross-Compile-Test (`GOOS=darwin GOARCH=arm64` & `amd64`) in `internal/integration/platform_build_test.go` verankern.

---

## 6. Einspeise- & Überwachungsablauf

1. **Operator-Vorbereitung (`OP-0`):** Nach `#139`/`#140` aktualisierten Plan-Stand per PR auf `main` mergen, sauberen Haupt-Checkout (`git status --porcelain` leer, `HEAD == origin/main`) sowie `dswf doctor` & Gate-Lauf bestätigen.
2. **Validierte Einspeisung:** Freigegebene Tranche topologisch ohne `factory`-Label auf GitHub anlegen → echte `#<id>` in `depends_on:` einsetzen → jeden finalen Issue-Text mit `dswf issue check` (Exit `0`) prüfen → Label `factory` setzen → `dswf queue --sync`.
3. **Fabrik-Start & Monitoring:** `dswf run` für `s0lite` starten und ereignisgesteuert via `dswf watch --repo /home/ix/vscode/Agents/s0lite --until attention --until terminal` sowie GitHub-CI-Checks nach jedem Merge überwachen.
4. **Operator-Eingriff bei Bedarf:** Bei `needs-human` (Review-Rückfrage, Gate-Fehler, Provider-Limit/Token-Ablauf) `.dswf/jobs/issue-<N>/events.jsonl` und `review_last.json` auswerten, gezieltes `dswf job feedback` geben bzw. nach Auth-/Token-Erneuerung `dswf job resume` auslösen.
