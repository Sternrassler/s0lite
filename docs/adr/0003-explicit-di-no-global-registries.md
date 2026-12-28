# ADR-0003: Explizite Dependency Injection statt globaler Singletons und Goroutine-ID-Scoping

- **Status:** Angenommen
- **Datum:** 2026-12-28

## Kontext & Treiber

Historisch besaß `s0lite` prozessweite Global-Variablen (`core.Hooks`, `core.Commands`, `core.Plugins`, `tools.DefaultRegistry`, `llm.DefaultClient`) sowie ein Stack-Parsing-Verfahren (`currentGoroutineID()` / `activePluginScopes`), um Plugin-Registrierungen implizit zuzuordnen. Treiber für die Ablösung:
1. **Testisolation & Parallelität:** Parallele Unit- und Integrationstests (`go test -race ./...`) dürfen keinen versteckten Prozesszustand teilen.
2. **Explizite Verträge & Wartbarkeit:** Jede Komponente soll ihre Abhängigkeiten im Konstruktor deklarieren; keine Abhängigkeit von Go-Runtime-Interna (`runtime.Stack`-Format).
3. **Clean-Code-Disziplin:** Keine versteckten `init()`-Seiteneffekte für Plugin- oder Provider-Registrierung.

## Betrachtete Optionen

1. **Explizite Konstruktor-Injektion + `core.PluginRegistrar` (gewählt):** Alle globalen Registries und Clients entfernen; `cmd/s0lite/runtime.go` verdrahtet genau eine isolierte `bundledRuntime` pro Instanz; Plugins registrieren Hooks/Commands ausschließlich über `Plugin.InitWith(reg *core.PluginRegistrar)`.
2. **Hybrider Kompatibilitätsmodus:** Globale Singletons als Fallback beibehalten und nur neue Pakete auf DI umstellen.
3. **Externes DI-Framework** (z. B. `fx`/`wire`).

## Entscheidung & Begründung

Wir setzen **Option 1** vollständig um und sichern sie per AST-Fitness-Function `TestArchitectureNoGlobalRegistriesOrGoroutineIDHack` (`internal/integration/architecture_test.go`) ab:
- Keine globalen Registry-/Client-Variablen in `internal/core`, `internal/tools`, `internal/llm`.
- Kein `currentGoroutineID`/`activePluginScopes`-Scoping und kein Legacy-`Plugin.Init`.
- Keine `init()`-Funktionen in Produktionspaketen (außer explizit begründeten Ausnahmen, aktuell `0`).

## Bewusste Trade-offs & verworfene Alternativen

- **Akzeptierter Nachteil:** Etwas ausführlichere Konstruktor-Aufrufe in `cmd/s0lite/runtime.go` und Test-Fixtures (`internal/testutil`).
- **Verworfene Optionen:** Option 2 konserviert stillen Zustandsschlupf und Data-Race-Risiken in Tests; Option 3 widerspricht [ADR-0002](0002-zero-external-dependencies.md) und verschleiert Verdrahtung durch Reflexion/Codegen.

## Revisit-Trigger (Wann wird neu entschieden?)

1. **Verdrahtungskomplexität im Composition Root:** Wenn `cmd/s0lite/runtime.go` die Produktionsdatei-Obergrenze von **1000 LOC** überschreitet oder mehr als **65** explizite Plugin-Konstruktoren in einer einzelnen Funktion verdrahtet werden (gemessen bei jedem PR über `TestArchitectureProductionFileLineBudget` und `go test ./internal/integration`).
2. **Multi-Tenant-Laufzeit:** Falls `s0lite` künftig als langlebiger Multi-Session-Daemon betrieben wird, ist zu prüfen, ob zusätzlich ein expliziter Lebenszyklus-Container (`context.Context`-gekoppelte Scope-Verwaltung) oberhalb von `bundledRuntime` erforderlich wird.
