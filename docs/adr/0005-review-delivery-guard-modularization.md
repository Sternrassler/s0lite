# ADR-0005: Domänen-Modularisierung für `s0lite/review` (`gitscope`, `shellguard`) und `internal/extensions`

- **Status:** Angenommen
- **Datum:** 2026-12-28

## Kontext & Treiber

Zwei zentrale Pakete waren organisch zu flachen Großpaketen angewachsen:
- `internal/plugins/review`: vermischte Git-Scope-/Diff-Ermittlung, fail-closed Shell-Befehlsanalyse (`DeliveryGuard`), Review-Kaskade und 46 flache Zustandsfelder auf `review.Extension`.
- `internal/extensions`: enthielt 46 Produktionsdateien (~20.300 LOC) in einem einzigen Go-Paket ohne durchgesetzte interne Modulgrenzen, inklusive direkter Zugriffe auf private Felder von `Box` und `SkillsExtension`.

Priorisierte Treiber: niedrige kognitive Last, eindeutige Sicherheitsgrenzen (fail-closed Shell-/Git-Analyse isoliert testbar), Kapselung und azyklische Abhängigkeiten ohne Wrapper-Boilerplate.

## Betrachtete Optionen

1. **Azyklische interne Subpakete entlang Domänengrenzen (gewählt):**
   - Unter `internal/plugins/review/`: `gitscope` (Blattpaket für Git-Diff/Snapshots/Globs) und `shellguard` (Shell-Lexer & Delivery-Intent-Auflösung, importiert nur `gitscope`); `review.Extension` komponiert `deliveryGuardState`, `pluginLifecycleState` und `reviewSessionState` (`extension_state.go`).
   - Unter `internal/extensions/`: `tui` (Blattpaket: `input*`, `markdown*`, `progress*`), `session` (`session*`, `steer*`, `background`, `branch`, `title`, `wait` -> importiert nur `tui`), `extensions` (Workspace/Konfiguration/Chrome -> importiert nur `tui`), `compact` (`compact*`, `cache`, `usage` -> importiert nur `extensions` + `tui`).
2. **Alles flach belassen** und nur Dateigrößen unter 1000 LOC begrenzen.
3. **Jede einzelne Extension als eigenes Top-Level-Paket** (`internal/ext_*`, 27 Einzelpakete).

## Entscheidung & Begründung

Wir setzen **Option 1** um und sichern die gerichtete Schichtung dauerhaft über `TestArchitectureExtensionsLayering` ab. Private Zugriffe über Paketgrenzen hinweg (`Box.ClearInput`, `Box.RecallLines`, `Box.DeleteRuneRange`, `Box.SelectedChoice`, `Box.UpdateMenuState`, `SkillsExtension.CloneWithConfig`) wurden durch schmale, explizite Methoden ersetzt; gemeinsame Kleinhilfen wanderten an ihre natürliche Heimat (`internal/core`, `internal/llm`). `TestArchitecturePluginExtensionsRatchet` schützt weiterhin automatisch alle Subpakete unter `internal/extensions/...`.

## Bewusste Trade-offs & verworfene Alternativen

- **Akzeptierter Nachteil:** `cmd/s0lite/runtime.go` und Integrationstests importieren die vier `extensions`-Pakete explizit statt eines einzelnen Pakets.
- **Verworfene Optionen:** Option 2 erlaubt unkontrollierte interne Feldzugriffe und erschwert Sicherheitsreviews des Delivery-Guards; Option 3 erzeugt unnötige Paket-Fragmentierung und Zirkelrisiken zwischen eng gekoppelten Workspace-Erweiterungen (`context`/`skills`/`trust`/`cwd`).

## Revisit-Trigger (Wann wird neu entschieden?)

1. **Paketgröße & Dateien pro Subpaket:** Wenn ein einzelnes Subpaket unter `internal/extensions/...` oder `internal/plugins/review/...` **20 Produktionsdateien** oder **10.000 Produktions-LOC** überschreitet (monatliche Prüfung bzw. im PR-Review), ist eine weitere Domänen-Abspaltung vorzunehmen.
2. **Sicherheitskritische Änderungen am Delivery-Guard:** Wenn neue Shell-Dialekte oder Non-Git-Delivery-Kanäle hinzukommen und die Fehlerquote in `shellguard`-Tests/Fuzz-Cases steigt, ist `shellguard` als eigenständiges Top-Level-Verifikationspaket mit eigenem Fuzz-Target in der CI auszukoppeln.
