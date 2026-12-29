# ADR-0006: Automatisierte Architektur-Fitness-Functions und Linter-Ratchets

- **Status:** Angenommen (aktualisiert 2026-12-29 nach Post-v0.3.7 Anti-Slop-Härtung)
- **Datum:** 2026-12-28

## Kontext & Treiber

Architekturregeln, die nur in Prosa dokumentiert sind, erodieren unter KI-gestützter und iterativer Weiterentwicklung (Architectural Drift, stille Fehlerbehandlung, steigende kognitive Komplexität, toter Code und Duplikate). Treiber sind:
1. **Fail-Closed-Verifikation im lokalen Gate (`./scripts/quality-gate.sh`, `./.dswf/checks.sh`) und in der CI (`.github/workflows/ci.yml`):** Regelverstöße schlagen sofort deterministisch fehl.
2. **Messbare Schwellen ohne Lähmung:** Realistische Ratchet-Grenzen für Bestands-Hotspots, die nach gezieltem Abbau sofort nachgezogen werden.
3. **Null externe Laufzeit-/Test-Abhängigkeiten:** Alle Architektur-Fitness-Functions laufen ausschließlich mit der Go-Standardbibliothek (`go/parser`, `go/ast`, `go/types`); externe Analyse-Tools (`golangci-lint`, `deadcode`, `staticcheck`, `govulncheck`) sind reine Build-/Gate-Werkzeuge außerhalb von `go.mod`.

## Betrachtete Optionen

1. **Kombinierte Go-AST-Fitness-Functions + `.golangci.yml`-Ratchets + Reachability-/Staticcheck-Gates (gewählt):**
   - `internal/integration/architecture_test.go` & `architecture_exports_test.go`:
     - `TestArchitectureKernelPurity` (Ring 0 `internal/termtext` stdlib-only ohne `internal/*`-Imports; Ring 1 `internal/core` importiert außer Stdlib ausschließlich `internal/termtext`; alle Kernel-Pakete ohne Imports auf `cmd/*`, `internal/extensions/...` oder `internal/plugins/*`)
     - `TestArchitectureCrossPluginRatchet` (`0` Cross-Plugin-Imports)
     - `TestArchitecturePluginExtensionsRatchet` (`0` Plugin-Imports auf `internal/extensions/...`)
     - `TestArchitectureProductionFileLineBudget` (`<= 1000` LOC pro Produktionsdatei)
     - `TestArchitecturePackageSizeBudgets` (`<= 20` Produktionsdateien und `<= 10.000` Produktions-LOC pro Paket gemäß ADR-0005)
     - `TestArchitectureNoGlobalRegistriesOrGoroutineIDHack` (verbietet Goroutine-ID-Hacks sowie neue globale `sync.Mutex`/`sync.RWMutex`-Locks via `frozenGlobalSyncLocks` und jegliche exportierten globalen `map`-Registries: `frozenExportedGlobalMaps = 0`)
     - `TestArchitectureHookContract` (typgeprüfte Hook-Konstanten)
     - `TestArchitectureExtensionsLayering` (azyklische Schichtentrennung in `internal/extensions/...` und `internal/plugins/review/...` inkl. `gitscope`, `cascade`, `shellguard`)
     - `TestArchitectureProductionFuncLineRatchet` (Shrinking-Ratchet für Produktionsfunktionen `> 120` Zeilen)
     - `TestArchitectureMapStringAnyRatchet` (`<= 526` `map[string]any`-AST-Knoten im Produktionscode außerhalb `examples/`; typisierte Sektionen über `core.DecodeSection[T]`)
     - `TestArchitectureInternalExportSurface` (`0` unreferenzierte exportierte Top-Level-Funktionen und -Typen unter `internal/`, geprüft über transitive `go/types`-Erreichbarkeit über alle `linux`/`darwin`-Zielplattformen)
     - `TestArchitectureTestHygiene` (`<= 1500` Zeilen pro `*_test.go`-Datei, halbiert von `3000`; Verbot chronologischer `Test*RoundN*`-Namen)
   - `.golangci.yml`:
     - `gocognit` (`min-complexity: 58`, abgesenkt von `75` -> `60` -> `58`)
     - `nestif` (`min-complexity: 9`, abgesenkt von `13` -> `10` -> `9`)
     - `dupl` (`threshold: 50`, abgesenkt von `150` -> `75` -> `60` -> `50`, ohne Paket-Sonderausnahmen)
     - `errcheck`, `unparam`, `staticcheck`, `bodyclose`, `errorlint`, `govet`, `ineffassign`, `unused`, `unconvert`, `modernize` (aktiv für Produktions- **und** `_test.go`-Dateien)
     - `noctx` (aktiv für Produktionscode)
   - `scripts/quality-gate.sh` (`--merge` und `--release`) sowie `.github/workflows/ci.yml`:
     - `deadcode ./cmd/s0lite` (`0` unerreichbare Produktionsfunktionen; Zombie-Code inklusive reiner Zombie-Tests wird entfernt statt künstlich referenziert)
     - `staticcheck` (eigenständiger Lauf über `./...` inklusive Tests)
     - `golangci-lint run ./...`, `go test -race -count=1 ./...` und `govulncheck ./...`
2. **Nur manuelle Code-Reviews** ohne automatisierte Schwellenwerte.
3. **Sofortige strikte Maximalgrenzen** (`gocognit: 20`, `nestif: 5`) über die gesamte Bestands-Codebase in einem Big-Bang-Umbau.

## Entscheidung & Begründung

Wir wählen **Option 1**: Alle Architektur-Fitness-Functions laufen automatisch in `go test ./...`; `scripts/quality-gate.sh` (`--merge` / `--release`) und CI erzwingen zusätzlich `golangci-lint`, `deadcode`, `staticcheck` und `govulncheck` fail-closed. Gemeinsame Adapter-Querschnittslogik (ANSI-/Wrapping-Algorithmen in Ring 0 `internal/termtext`, `DecodeSection[T]`/`ResolveConfig`/`ResolveUI`/`EnsureHooks`/`ResolveCommands` in `internal/core`, OAuth-Hook-/Refresh-Helfer in `internal/auth`, kanonische LLM-Rollen- und ContentPart-Konstanten in `internal/llm`, geteilter Test-Harness in `internal/testutil`) liegt in den freigegebenen Blatt-, Port- und Domänenpaketen, sodass Plugin-Isolation ohne Copy-Paste gewahrt bleibt.

## Bewusste Trade-offs & verworfene Alternativen

- **Akzeptierter Nachteil:** `gocognit: 58`, `nestif: 9` und `dupl: 50` sind als verschärfte Ratchet-Oberkante kalibriert und werden durch das AST-Funktionslängen-Ratchet (`<= 120` Zeilen) sowie das Paketgrößen-Budget (`<= 20` Dateien / `<= 10.000` LOC) ergänzt. Testdateien (`_test.go`) sind nur noch für `gocognit`/`nestif`/`dupl`/`noctx` ausgenommen und unterliegen vollwertig `errcheck`, `unparam`, `staticcheck`, `bodyclose`, `errorlint`, `govet`, `unused`, `ineffassign`, `unconvert`, `modernize` sowie `TestArchitectureTestHygiene` (`<= 1500` Zeilen, keine `RoundN`-Namen).
- **Verworfene Optionen:** Option 2 verhindert Drift nicht reproduzierbar; Option 3 hätte unverhältnismäßig große Risiko-Refactorings in stabilen Streaming-/Parser-/TUI-Pfaden erzwungen.

## Revisit-Trigger (Wann wird neu entschieden?)

1. **Ratchet-Verschärfung (quartalsweise Prüfung):** Sobald im Produktionscode keine Funktion mehr `gocognit >= 45` bzw. `nestif >= 8` aufweist (gemessen über `golangci-lint run`), werden die Grenzwerte in `.golangci.yml` schrittweise auf `gocognit: 45` und `nestif: 8` abgesenkt.
2. **Global-State-Ratchet-Abbau:** Jede Reduktion in `frozenGlobalSyncLocks` (aktuell nur Process-/Runtime-Singletons) wird sofort im AST-Test nachgezogen; `frozenExportedGlobalMaps` steht auf `0` und darf nicht wieder geöffnet werden.
3. **Ausnahme-/Suppression-Drift:** Wenn die Anzahl von `//nolint`-Direktiven im Produktionscode um mehr als **5** innerhalb eines Quartals steigt oder absolut **15** überschreitet (gemessen per `grep -rn '//nolint' cmd/ internal/ --exclude='*_test.go'`), sind Ursachenanalyse und Schwellenwert-Review verpflichtend.
