# ADR-0006: Automatisierte Architektur-Fitness-Functions und Linter-Ratchets

- **Status:** Angenommen
- **Datum:** 2026-12-28

## Kontext & Treiber

Architekturregeln, die nur in Prosa dokumentiert sind, erodieren unter KI-gestützter und iterativer Weiterentwicklung (Architectural Drift, stille Fehlerbehandlung, steigende kognitive Komplexität). Treiber sind:
1. **Fail-Closed-Verifikation im lokalen Gate (`./.dswf/checks.sh`) und in der CI:** Regelverstöße schlagen sofort deterministisch fehl.
2. **Messbare Schwellen ohne Lähmung:** Realistische Ratchet-Grenzen für Bestands-Hotspots, die schrittweise verschärft werden können.
3. **Null externe Test-Abhängigkeiten:** Alle AST-Prüfungen laufen ausschließlich mit `go/parser` und `go/ast`.

## Betrachtete Optionen

1. **Kombinierte Go-AST-Fitness-Functions + `.golangci.yml`-Ratchets (gewählt):**
   - `internal/integration/architecture_test.go`: `TestArchitectureKernelPurity`, `TestArchitectureCrossPluginRatchet` (`0`), `TestArchitecturePluginExtensionsRatchet` (`0`), `TestArchitectureProductionFileLineBudget` (`<= 1000` LOC), `TestArchitectureNoGlobalRegistriesOrGoroutineIDHack`, `TestArchitectureHookContract`, `TestArchitectureExtensionsLayering`.
   - `.golangci.yml`: `errcheck` (Produktion strikt, ohne `_test.go`), `gocognit` (`min-complexity: 75`), `nestif` (`min-complexity: 13`), `dupl`, `errorlint`, `bodyclose`, `noctx`, `staticcheck`, `unused`, `unparam`, `unconvert`, `modernize`.
2. **Nur manuelle Code-Reviews** ohne automatisierte Schwellenwerte.
3. **Sofortige strikte Maximalgrenzen** (`gocognit: 20`, `nestif: 5`) über die gesamte Bestands-Codebase.

## Entscheidung & Begründung

Wir wählen **Option 1**: Alle 7 Architektur-Fitness-Functions laufen automatisch in `go test ./...` und `./.dswf/checks.sh`; `golangci-lint` blockiert neue `errcheck`-, Komplexitäts- und Verschachtelungs-Hotspots deterministisch.

## Bewusste Trade-offs & verworfene Alternativen

- **Akzeptierter Nachteil:** `gocognit: 75` und `nestif: 13` sind bewusst als Ratchet-Oberkante für den bestehenden Code kalibriert und noch kein Idealziel für neue Funktionen. Testdateien (`_test.go`) sind für `errcheck`/`gocognit`/`nestif`/`dupl` ausgenommen, um lesbare Integrationstests nicht künstlich aufzublähen.
- **Verworfene Optionen:** Option 2 verhindert Drift nicht reproduzierbar; Option 3 hätte unverhältnismäßig große Risiko-Refactorings in stabilen Parsern/TUI-Schleifen erzwungen.

## Revisit-Trigger (Wann wird neu entschieden?)

1. **Ratchet-Verschärfung (quartalsweise Prüfung):** Sobald im Produktionscode keine Funktion mehr `gocognit >= 50` bzw. `nestif >= 9` aufweist (gemessen über `golangci-lint run`), werden die Grenzwerte in `.golangci.yml` schrittweise auf `gocognit: 50` und `nestif: 9` abgesenkt.
2. **Ausnahme-/Suppression-Drift:** Wenn die Anzahl von `//nolint`-Direktiven im Produktionscode um mehr als **5** innerhalb eines Quartals steigt oder absolut **15** überschreitet (gemessen per `grep -rn '//nolint' cmd/ internal/ --exclude='*_test.go'`), sind Ursachenanalyse und Schwellenwert-Review verpflichtend.
