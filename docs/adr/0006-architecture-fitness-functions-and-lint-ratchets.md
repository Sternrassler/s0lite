# ADR-0006: Automatisierte Architektur-Fitness-Functions und Linter-Ratchets

- **Status:** Angenommen (aktualisiert nach Slop-Remediation Stufen 1–4 / v0.3.7)
- **Datum:** 2026-12-28

## Kontext & Treiber

Architekturregeln, die nur in Prosa dokumentiert sind, erodieren unter KI-gestützter und iterativer Weiterentwicklung (Architectural Drift, stille Fehlerbehandlung, steigende kognitive Komplexität, toter Code und Duplikate). Treiber sind:
1. **Fail-Closed-Verifikation im lokalen Gate (`./scripts/quality-gate.sh`, `./.dswf/checks.sh`) und in der CI (`.github/workflows/ci.yml`):** Regelverstöße schlagen sofort deterministisch fehl.
2. **Messbare Schwellen ohne Lähmung:** Realistische Ratchet-Grenzen für Bestands-Hotspots, die nach gezieltem Abbau sofort nachgezogen werden.
3. **Null externe Laufzeit-/Test-Abhängigkeiten:** Alle AST-Prüfungen laufen ausschließlich mit der Go-Standardbibliothek (`go/parser`, `go/ast`); externe Analyse-Tools (`golangci-lint`, `deadcode`, `staticcheck`, `govulncheck`) sind reine Build-/Gate-Werkzeuge außerhalb von `go.mod`.

## Betrachtete Optionen

1. **Kombinierte Go-AST-Fitness-Functions + `.golangci.yml`-Ratchets + Reachability-/Staticcheck-Gates (gewählt):**
   - `internal/integration/architecture_test.go`:
     - `TestArchitectureKernelPurity` (hexagonale Reinheit von `internal/core`)
     - `TestArchitectureCrossPluginRatchet` (`0` Cross-Plugin-Imports)
     - `TestArchitecturePluginExtensionsRatchet` (`0` Plugin-Imports auf `internal/extensions`)
     - `TestArchitectureProductionFileLineBudget` (`<= 1000` LOC pro Produktionsdatei)
     - `TestArchitectureNoGlobalRegistriesOrGoroutineIDHack` (verbietet Goroutine-ID-Hacks sowie neue globale `sync.Mutex`/`sync.RWMutex`-Locks und exportierte globale `map`-Registries via `frozenGlobalSyncLocks` / `frozenExportedGlobalMaps`)
     - `TestArchitectureHookContract` (typgeprüfte Hook-Konstanten)
     - `TestArchitectureExtensionsLayering` (Schichtentrennung in `internal/extensions` und `internal/plugins/review`)
     - `TestArchitectureProductionFuncLineRatchet` (Shrinking-Ratchet für Produktionsfunktionen `> 120` Zeilen)
     - `TestArchitectureTestHygiene` (`<= 3000` Zeilen pro `*_test.go`-Datei; Verbot chronologischer `Test*RoundN*`-Namen)
   - `.golangci.yml`:
     - `gocognit` (`min-complexity: 58`, abgesenkt von `75` -> `60` -> `58`)
     - `nestif` (`min-complexity: 9`, abgesenkt von `13` -> `10` -> `9`)
     - `dupl` (`threshold: 60`, abgesenkt von `150` -> `75` -> `60`)
     - `staticcheck`, `bodyclose`, `errorlint` (aktiv für Produktions- **und** `_test.go`-Dateien)
     - `errcheck`, `noctx`, `govet`, `ineffassign`, `unused`, `unparam`, `unconvert`, `modernize`
   - `scripts/quality-gate.sh` (`--merge` und `--release`) sowie `.github/workflows/ci.yml`:
     - `deadcode ./cmd/s0lite` (`0` unerreichbare Produktionsfunktionen; Zombie-Code inklusive reiner Zombie-Tests wird entfernt statt künstlich referenziert)
     - `staticcheck` (eigenständiger Lauf über `./...` inklusive Tests)
     - `golangci-lint run ./...`, `go test -race -count=1 ./...` und `govulncheck ./...`
2. **Nur manuelle Code-Reviews** ohne automatisierte Schwellenwerte.
3. **Sofortige strikte Maximalgrenzen** (`gocognit: 20`, `nestif: 5`) über die gesamte Bestands-Codebase in einem Big-Bang-Umbau.

## Entscheidung & Begründung

Wir wählen **Option 1**: Alle Architektur-Fitness-Functions laufen automatisch in `go test ./...`; `scripts/quality-gate.sh` (`--merge` / `--release`) und CI erzwingen zusätzlich `golangci-lint`, `deadcode`, `staticcheck` und `govulncheck` fail-closed. Gemeinsame Adapter-Querschnittslogik (Terminal-Sanitizing, `ResolveConfig`/`ResolveUI`, OAuth-Hook-/Refresh-Helfer, kanonische LLM-Rollen- und ContentPart-Konstanten) liegt in den freigegebenen Port-/Domänenpaketen (`internal/core`, `internal/tools`, `internal/auth`, `internal/llm`), sodass Plugin-Isolation ohne Copy-Paste gewahrt bleibt.

## Bewusste Trade-offs & verworfene Alternativen

- **Akzeptierter Nachteil:** `gocognit: 58`, `nestif: 9` und `dupl: 60` sind als verschärfte Ratchet-Oberkante kalibriert und werden durch das AST-Funktionslängen-Ratchet (`<= 120` Zeilen) ergänzt. Testdateien (`_test.go`) bleiben für `errcheck`/`gocognit`/`nestif`/`dupl`/`noctx`/`unparam` ausgenommen, um lesbare Integrationstests nicht künstlich aufzublähen — unterliegen aber bewusst `staticcheck`, `bodyclose`, `errorlint`, `govet`, `unused`, `ineffassign` sowie `TestArchitectureTestHygiene` (`<= 3000` Zeilen, keine `RoundN`-Namen).
- **Verworfene Optionen:** Option 2 verhindert Drift nicht reproduzierbar; Option 3 hätte unverhältnismäßig große Risiko-Refactorings in stabilen Streaming-/Parser-/TUI-Pfaden erzwungen.

## Revisit-Trigger (Wann wird neu entschieden?)

1. **Ratchet-Verschärfung (quartalsweise Prüfung):** Sobald im Produktionscode keine Funktion mehr `gocognit >= 45` bzw. `nestif >= 8` aufweist (gemessen über `golangci-lint run`), werden die Grenzwerte in `.golangci.yml` schrittweise auf `gocognit: 45` und `nestif: 8` abgesenkt.
2. **Global-State-Ratchet-Abbau:** Jede Reduktion in `frozenGlobalSyncLocks` (aktuell nur Process-/Runtime-Singletons) wird sofort im AST-Test nachgezogen; `frozenExportedGlobalMaps` steht auf `0` und darf nicht wieder geöffnet werden.
3. **Ausnahme-/Suppression-Drift:** Wenn die Anzahl von `//nolint`-Direktiven im Produktionscode um mehr als **5** innerhalb eines Quartals steigt oder absolut **15** überschreitet (gemessen per `grep -rn '//nolint' cmd/ internal/ --exclude='*_test.go'`), sind Ursachenanalyse und Schwellenwert-Review verpflichtend.
