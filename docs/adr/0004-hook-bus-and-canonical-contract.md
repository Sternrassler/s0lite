# ADR-0004: Zentraler Hook-Bus mit kanonischer Konstanten-Registry und AST-Vertragsprüfung

- **Status:** Angenommen
- **Datum:** 2026-12-28

## Kontext & Treiber

Die 27 Kern-Erweiterungen, 3 Subsystem-Plugins und 19 `s0lite/*`-Plugins kommunizieren entkoppelt über `core.HookRegistry` (`Before`, `After`, `Wrap`, `Invoke`, `InvokeContext`), ohne sich direkt zu importieren. Zuvor waren 93 Hook-Namen als ungetypte String-Literale über 78 Produktionsdateien verteilt — Tippfehler und Drift fielen erst zur Laufzeit auf.

## Betrachtete Optionen

1. **Kanonische Konstanten in `internal/core/hook_names.go` + AST-Vertragstest (gewählt):** Alle 93 Hook-Namen als `core.Hook*`-Konstanten zentralisieren und rohe String-Literale an Hook-Aufrufen im Produktionscode per AST-Test verbieten.
2. **Nur Doku-Konvention:** Hook-Namen ausschließlich in `docs/architecture.md` dokumentieren.
3. **Vollständig statisch typisierte Callback-Interfaces pro Hook:** Für jeden der 93 Hooks eigene Go-Interfaces im Kernel definieren.

## Entscheidung & Begründung

Wir wählen **Option 1**:
- Alle kanonischen Hook-Namen liegen zentral in `internal/core/hook_names.go`, gruppiert nach Domäne (`agent.*`, `chat.*`, `compaction.*`, `input.*`, `llm.*`, `plugin.*`, `review.*`, `session.*`, `statusline.*`, `tools.*`, `ui.*`, …).
- Typisierte Zugriffe auf Argumente nutzen `core.CallArg[T]` (`internal/core/hooks_typed.go`).
- `TestArchitectureHookContract` (`internal/integration/architecture_test.go`) prüft bei jedem Lauf, dass alle `Hook*`-Konstanten eindeutig und wohlgeformt sind und kein Produktionscode rohe String-Literale an `Before`/`After`/`Wrap`/`Invoke`/`InvokeContext` übergibt.

## Bewusste Trade-offs & verworfene Alternativen

- **Akzeptierter Nachteil:** Hook-Payloads bleiben auf der Bus-Schicht `[]any`/`any` (abgesichert durch `CallArg[T]` und Integrationstests statt Compile-Time-Signaturprüfung pro Hook).
- **Verworfene Optionen:** Option 2 verhindert Tippfehler nicht automatisch; Option 3 würde den Kernel mit 93 domänenspezifischen Interfaces aufblähen und die strikte Plugin-Entkopplung aushöhlen.

## Revisit-Trigger (Wann wird neu entschieden?)

1. **Payload-Typfehler im Betrieb/Test:** Wenn innerhalb von 6 Monaten (Auswertung über Issue-/Test-Historie bei jedem Minor-Release) mehr als **3** Regressionen durch inkompatible `call.Args`/`call.Result`-Typänderungen zwischen Hook-Produzenten und -Konsumenten auftreten, sind die betroffenen Hot-Path-Hooks auf explizite typisierte Payload-Structs in `internal/core` umzustellen.
2. **Wachstum der Hook-Oberfläche:** Wenn die Anzahl kanonischer Konstanten in `internal/core/hook_names.go` **130** überschreitet (gemessen im AST-Test `TestArchitectureHookContract`), ist die Zerlegung in domänenspezifische Typed-Event-Ports zu prüfen.
