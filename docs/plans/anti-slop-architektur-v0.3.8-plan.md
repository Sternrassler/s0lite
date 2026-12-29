# Architektur- & Anti-Slop-Umsetzungsplan (Post-v0.3.7)

- **Status:** Vollständig umgesetzt & verifiziert (2026-12-29)

## Zielsetzung & Bezugsrahmen

Systematischer Abbau der in `s0lite` (Stand `v0.3.7`, Commit `cfe9748`) empirisch gemessenen KI-Slop-Cluster anhand der Prinzipien aus der *Wissenssammlung: Architekturmuster, SWE-Prinzipien & KI-gestützte Softwareentwicklung* sowie der bestehenden Projekt-ADRs (`ADR-0002` bis `ADR-0006`):

1. **Single Record Principle & Modul-Sichtbarkeit** (Modularer Monolith): Duplikate und Kompatibilitäts-Aliase an der Ursache entfernen; package-interne `internal/`-Exports ent-exportieren und per AST-Fitness-Function absichern.
2. **Verifikationspyramide & Test-Hygiene**: Linter-Blindflug für `_test.go` (`errcheck`, `unparam`) beenden, geteilten Test-Harness (`internal/testutil`) ausbauen, Test-Monolithen (> 1.500 LOC) schneiden und Test-Dateibudget von `3.000` auf `1.500` LOC halbieren.
3. **Hexagonaler Ring-0-Schnitt & typisierte Config-Contracts**: Reine Terminal-/ANSI-/Wrapping-Algorithmen als Stdlib-only-Blattpaket `internal/termtext` extrahieren (ohne Forwarding-Wrapper in `core`), beide verbliebenen globalen exportierten Maps (`core.Colors`, `core.StartedEnv`) kapseln (`frozenExportedGlobalMaps = 0`), und typisiertes `core.DecodeSection[T]` unter Wahrung von `ADR-0004` einführen.
4. **ADR-0005 Revisit-Trigger (`s0lite/review`) & direkte `shellguard`-Verifikation (Option A)**: Fail-closed `shellguard` als Sicherheitsgrenze beibehalten, `internal/plugins/review` (aktuell 25 Prod-Dateien / 12.079 LOC > Limit 20 / 10.000) durch Abspaltung von `internal/plugins/review/cascade` + Löschung von `git_aliases.go` unter das Budget senken, Paketgrößen-Budget repo-weit als AST-Fitness-Function verankern und `shellguard` mit direkten Unit- und Fuzz-Tests härten.

---

## Arbeitspaket 1: Ring-0-Extraktion `internal/termtext`, Kapselung globaler Maps & Deduplizierung (Stufen 1 & 3a)

### 1.1 Neues Stdlib-only-Blattpaket `internal/termtext`
- Extrahiert aus `internal/core/ui.go`, `internal/core/ui_info.go` und `internal/extensions/tui/input_text.go`:
  - ANSI-/CSI-/OSC-/APC-/C1-Escape-Scanner (`SkipCSIPayload`, `SkipStringTerminated`, `SkipNestedAPC`)
  - Terminal-Sanitizing (`SanitizeTerminalText`, `SanitizeSingleLine`, `SanitizeSingleLineTrimmed` inkl. `ControlSanitizeOptions`)
  - Display-Breitenberechnung (`RuneDisplayWidth`, `Cells`)
  - Konsolidierte Span-Wrapping-Engine (`WrapSpans(text string, width int) []Span` + `WrapText(text string, width int) []string`), die das `nestif=7`-Duplikat zwischen `core.WrapText` und `tui.wrapWithSpans` eliminiert.
- **Kein Wrapper-Slop:** Alle ~45 Aufrufer im Repo werden direkt auf `termtext.*` umgestellt; in `internal/core` verbleiben keinerlei Forwarding-Funktionen oder Type-Aliases.
- **Fitness-Regel (`checkKernelPurity`):** `internal/termtext` (Ring 0) darf 0 `internal/*`- oder `cmd/*`-Pakete importieren; `internal/core` (Ring 1) darf außer der Go-Stdlib ausschließlich `internal/termtext` importieren.
- `internal/extensions/tui/input_text.go:wrapWithSpans` entfällt aus `frozenOversizedProductionFuncs`.

### 1.2 Abbau von `frozenExportedGlobalMaps` auf `0` (ADR-0006 Revisit-Trigger 2)
- `internal/core/ui.go`: `var Colors` wird package-privat (`colors`); Zugriff über `core.ColorSGR(name string) string` (unveränderlicher Lookup; 4 externe Testdateien werden migriert).
- `internal/core/config.go`: `var StartedEnv` wird package-privat (`startedEnv`, geschützt durch `startedEnvMu`); Zugriff für `internal/extensions/trust.go`, `internal/plugins/acp/router.go` und `internal/integration/parity_test.go` über `core.StartedEnvSnapshot() map[string]string`.
- `frozenExportedGlobalMaps` in `internal/integration/architecture_test.go` wird komplett geleert (`0` Einträge) und der Test verbietet jede exportierte globale Map im Produktionscode strikt.

### 1.3 Cross-Package- & Extension-Deduplizierung
- `internal/extensions/commands.go` ↔ `internal/extensions/trust.go`: Gemeinsame Helfer für Konstruktion/Reload-Command/Pfadvergleich konsolidieren; die explizite `dupl`-Ausnahme für `commands|trust` in `.golangci.yml` wird entfernt.
- `internal/auth`: `NeedsTokenRefresh` (`provider_flow.go`) wird package-privat `needsTokenRefresh` und nutzt `NeedsRefresh` (`provider_env.go`); redundante 1-Zeilen-Wrapper `isSubscriptionAuthActive` in `internal/plugins/anthropic/oauth.go` und `internal/plugins/kimi/oauth.go` werden auf direkte `auth.IsSubscriptionAuthActive`-Aufrufe (bzw. kompakte Provider-Methode ohne Namens-Klon) bereinigt; `llm.ResolveProviderKey` (`internal/llm/client.go`) wird zur klaren Abgrenzung von `core.ResolveProviderKey` in `llm.ResolveProviderAPIKey` umbenannt.

### 1.4 De-Export interner Symbole & `go/types`-Fitness-Function
- Alle 150 rein package-intern genutzten exportierten Top-Level-Funktionen (110) und -Typen (40) unter `internal/` (0 direkte oder transitive Referenzen außerhalb ihres eigenen Pakets in Prod & Test) wurden auf package-privat umgestellt.
- Neue `go/types`-Fitness-Function `TestArchitectureInternalExportSurface` in `internal/integration/architecture_exports_test.go`: Prüft über alle unterstützten Zielplattformen (`linux`/`darwin`, `amd64`/`arm64`) mit Budget `0`, dass kein exportiertes Top-Level-Symbol (Func/Type) unter `internal/` ohne direkte oder transitive externe API-Erreichbarkeit existiert.

---

## Arbeitspaket 2: Typisierte Config-Sektionen `core.DecodeSection[T]` & `map[string]any`-Ratchet (Stufe 3b, ADR-0004-konform)

- Gemäß `ADR-0004` bleibt der Hook-Bus auf `[]any`/`any` mit `core.CallArg[T]` und `core.CallResult[T]` (keine 93 Hook-Interfaces im Kernel).
- Neu in `internal/core/config_typed.go`:
  - `DecodeSection[T any](cfg *Config, dst *T, path ...string) (bool, error)`: Liest eine Konfigurationssektion thread-sicher über `cfg.Get(path...)` und dekodiert sie deterministisch in ein typisiertes Ziel-Struct `T`.
- Konsolidierung der `plugins.<name>`-Enable-Prüfung in `internal/core/plugins.go` sowie Migration bestehender manueller `map[string]any`-Config- und Wire-Parser (`internal/plugins/memory`, `internal/plugins/router`, `internal/extensions` Skills, `internal/extensions/compact`, `internal/plugins/stats`, `internal/plugins/websearch`, `internal/plugins/acp`, `internal/llm/provider.go`) auf typisierte Structs + `core.DecodeSection[T]`.
- Neue AST-Fitness-Function `TestArchitectureMapStringAnyRatchet` in `internal/integration/architecture_test.go`: Obergrenzen-Ratchet `maxProductionMapStringAnyASTNode = 526` (abgesenkt von `534`) für `map[string]any`-Typknoten im Produktionscode außerhalb `examples/`.

---

## Arbeitspaket 3: ADR-0005 Revisit-Trigger für `s0lite/review` & `shellguard`-Härtung (Stufe 4 — Option A)

### 3.1 Abspaltung `internal/plugins/review/cascade` & Entfernung von `git_aliases.go`
- `internal/plugins/review/git_aliases.go` (19 LOC reine Type-/Const-Aliase auf `gitscope`) wird gelöscht; alle Referenzen in `review` und `internal/integration/review_test.go` nutzen direkt `gitscope.*`.
- Neues azyklisches Subpaket `internal/plugins/review/cascade`:
  - Übernimmt die `Extension`-freien Domänendateien `config.go`, `config_parse.go`, `stages.go`, `vendor.go`, `tracker.go`, `cascade.go`, `cascade_select.go` (inkl. zugehöriger Tests `cascade_test.go`, `stages_test.go`, `tracker_test.go`, `vendor_test.go`, `config_test.go` soweit vorhanden).
  - Abhängigkeitsrichtung strikt azyklisch: `gitscope` ← `cascade` ← `review` (und `gitscope` ← `shellguard` ← `review`). Keine Alias-Reexports in `review`.
  - Ergebnis: `internal/plugins/review` sinkt von **25 Prod-Dateien / 12.079 LOC** auf **17 Prod-Dateien / ~8.730 LOC**; `cascade` liegt bei **7 Prod-Dateien / ~3.330 LOC**.
- Neue AST-Fitness-Function `TestArchitecturePackageSizeBudgets` in `internal/integration/architecture_test.go` erzwingt die ADR-0005-Grenzen (`<= 20` Produktionsdateien und `<= 10.000` Produktions-LOC) für alle Pakete im Repo; `docs/adr/0005-review-delivery-guard-modularization.md` und `docs/architecture.md` werden aktualisiert.

### 3.2 Direkte Unit- & Fuzz-Tests für `shellguard`
- Ausbau von `internal/plugins/review/shellguard/` (aktuell nur 60 LOC eigene Pakettests) um direkte, schnelle Unit-Tests für Lexer, Quoting/Command-Substitution, Env-Auflösung und Fail-Closed-Delivery-Erkennung sowie ein deterministisches Fuzz-Target `FuzzAnalyzeTerminalCommand` (mit Corpus-Seeds für komplexe Quoting-/Subshell-/Git-/GH-Konstrukte).

---

## Arbeitspaket 4: Test-Harness, Monolithen-Split & Test-Linter-Aktivierung (Stufe 2 & Ratchet-Nachzug)

### 4.1 Ausbau von `internal/testutil`
- `internal/testutil/llmserver.go`: Wiederverwendbarer OpenAI-kompatibler JSON-/SSE-`httptest.Server`-Helper mit Request-Aufzeichnung und Antwort-Queue.
- `internal/testutil/sync.go`: Deterministischer `WaitFor(tb testing.TB, timeout time.Duration, cond func() bool)`-Helper zur Ablösung starrer `time.Sleep`-Aufrufe in nebenläufigen Tests.

### 4.2 Schnitt der Test-Monolithen (> 1.500 LOC) & Halbierung des Test-Dateibudgets
- Thematischer Split aller 6 Testdateien über 1.500 LOC (ohne `RoundN`-Benennung):
  - `cmd/s0lite/main_test.go` (2.965 LOC)
  - `internal/llm/client_test.go` (2.372 LOC)
  - `internal/integration/review_test.go` (2.037 LOC)
  - `internal/plugins/voice/voice_test.go` (1.898 LOC)
  - `internal/plugins/kimi/kimi_test.go` (1.806 LOC)
  - `internal/extensions/tui/input_test.go` (1.560 LOC)
- Absenkung von `defaultMaxTestFileLines` in `internal/integration/architecture_test.go` von `3000` auf `1500`.

### 4.3 Aktivierung von `errcheck` & `unparam` für Tests + Produktions-Ratchet-Verschärfung
- Bereinigung aller 16 `unparam`- und 78 `errcheck`-Befunde in `*_test.go` und Streichung von `errcheck` sowie `unparam` aus der `_test\.go$`-Ausnahmeliste in `.golangci.yml`.
- Verschärfung der Produktions-Linter-Schwellen in `.golangci.yml` (mindestens `dupl: 60 → 50`, Prüfung weiterer Absenkung für `gocognit`/`nestif`) und Nachzug von `docs/adr/0006-architecture-fitness-functions-and-lint-ratchets.md`.

---

## Verifikations- & Abnahmekriterien

1. `gofmt -l .` leer.
2. `golangci-lint run ./...` grün (mit verschärften Schwellen, ohne `commands|trust`-Ausnahme und mit aktivem `errcheck` + `unparam` in Tests).
3. `go vet ./...` und `go test -race ./...` komplett grün (inkl. aller neuen AST-Fitness-Tests und `shellguard`-Fuzz-Seed-Corpus).
4. `govulncheck ./...` (falls installiert) ohne Befund.
5. Isoliertes Code-Review via `review_scope` → `review_run` → `review_verify` erfüllt.
