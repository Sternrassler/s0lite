# s0lite — Umsetzungsplan: Langzeitgedächtnis (Memory) v1

**Status:** Geplant (noch nicht implementiert)  
**Datum:** 2026-12-23  
**Grundlage:** [`docs/memory-design.md`](../memory-design.md) (`ad5b0fd`), [`docs/memory-spec-v1.md`](../memory-spec-v1.md) (`1a1c1ad`)  
**Ziel:** Minimales, backend-agnostisches `internal/plugins/memory`-Plugin inkl. exklusivem MCP-Lifecycle, strikter Scope-/Isolation-Prüfung, Schreib-Gate, optionalen Hooks und Test-Suite ohne externe Go-Abhängigkeiten.

---

## 1. Betroffene Dateien & neue Komponenten

### Neu anzulegen
1. **`internal/plugins/memory/config.go`**
   - Config-Struct `MemoryConfig` (Defaults: `enabled: false`, `timeout_seconds: 5`, `write_policy: "confirm"`, `preload.enabled: false`, `preload.query: "architecture decisions conventions"`, `preload.limit: 5`, `preload.token_budget: 800`, `pre_compaction_hint: false`, `consolidate_reminder_days: 0`).
   - Herkunfts-sichere Auflösung für `write_policy`: liest `memory.write_policy` **vor** dem Config-Merge direkt aus der globalen Config-Schicht (`~/.s0lite/config.json`). Projektlokale Configs dürfen `"auto"` nie aktivieren, eine strengere Repo-Policy (`"confirm"`) bleibt aber wirksam (`global=auto × repo=confirm -> confirm`).
2. **`internal/plugins/memory/project.go`**
   - `ResolveProjectID(cwd string) (string, error)`: `git rev-parse --show-toplevel` (bei „kein Git-Repo“ Fallback auf `cwd`; sonstige Git-Fehler explizit zurückgeben), `filepath.EvalSymlinks` → `filepath.Clean` (Ausnahme Dateisystemwurzel) → erste 16 Hex-Zeichen von `SHA-256`.
3. **`internal/plugins/memory/types.go`**
   - Wire-Typen gemäß `docs/memory-spec-v1.md` §3 (`MemoryItem`, `RecallResult`, `RememberResult`, `ForgetResult`, `ListResult`, `GetResult`, `UpdateResult`, `ConsolidateResult`, `HealthResult`, `MemoryError`).
   - Strikte JSON-Parser & Validatoren (`content[0].type == "text"`, Pflichtfelder, erlaubte Fehlercodes, `total`/`next_offset`-Konsistenz).
4. **`internal/plugins/memory/client.go`**
   - Dünner Wrapper um `internal/mcp` für genau einen reservierten `memory.server`.
   - Setzt `context.WithTimeout` (`memory.timeout_seconds`) für Start, `tools/list` **und** jeden Tool-Call (`timeout` hat Vorrang vor `unavailable`).
   - `Close(ctx)` beendet den gestarteten Adapter deterministisch (Grace-Period `2s`, danach `Kill` + `Wait`; auch bei Timeout/fehlenden Pflicht-Tools/Session-Ende). Start-Timeout-Kontext ist von der Prozess-Lebensdauer getrennt.
   - Mappt JSON-RPC-Fehler und unbekannte Adapter-Fehlercodes eindeutig auf `unavailable` bzw. `invalid_response` (niemals leere `items: []`).
5. **`internal/plugins/memory/guard.go`**
   - Scope-/Isolation-Prüfung (`S0LITE_ISOLATE=1` / `context.isolate: true`): blockt `global` und `all` vor dem MCP-Call (`permission_denied`), Default-Scope `"project"`.
   - Entfernt/überschreibt etwaige vom Modell gelieferte `project_id`.
   - **Defense-in-Depth auf Antworten:** prüft jedes Element von `recall`/`list` (bei `all`: `project` mit passender `project_id` oder `global` ohne `project_id`) sowie `get`/`update` (`id`, `scope`, `project_id`); jeder Verstoß verwirft die **gesamte** Antwort mit `invalid_response`.
   - `WriteGate`: erzwingt `confirm` (interaktive Bestätigung; bei Ablehnung oder nicht-interaktiv → `permission_denied`, kein Adapter-Call).
6. **`internal/plugins/memory/plugin.go`**
   - Registriert die 5 Pflicht-Tools (`memory_recall`, `memory_remember`, `memory_forget`, `memory_list`, `memory_get`) sowie optional `memory_update`, `memory_consolidate`, `memory_health` (nur wenn in `tools/list` vorhanden).
   - Injiziert den Truth-Tier-Hinweis (`Sourcecode > Repo-Doku > Memory`).
   - Optionale Hooks (nur bei `memory.enabled: true`):
     - Session-Start-Preload (`memory.preload.enabled`, Rune-Budget `token_budget * 4` inkl. Trennzeichen und `...`).
     - Dreaming-Erinnerung (`memory.consolidate_reminder_days > 0`, `health` auch im Isolationsmodus erlaubt, genau 1 Hinweis bei `>`).
     - Pre-Compaction-Hinweis (`memory.pre_compaction_hint: true`, rein read-only).
   - Session-Ende-Cleanup (`Close`).
7. **`internal/plugins/memory/memory_test.go`** (+ Fake-/Stub-MCP-Adapter als Test-Helper im Paket)
   - Deckt alle unten aufgeführten Testfälle deterministisch ohne externe Dienste ab.

### Minimal anzupassende Bestandsdateien
1. **`internal/plugins/mcp/plugin.go` & `internal/plugins/mcp/bridge.go`**
   - Reserve-Liste (`ReserveServer(name string)`): Der vom `memory`-Plugin reservierte Servername wird vom generischen MCP-Lifecycle **nicht** gestartet, seine Roh-Tools werden **nicht** registriert und die Code-Mode-Bridge blockt `/mcp/servers/<name>/...` mit HTTP 403/404.
2. **`cmd/s0lite/main.go`**
   - `ReserveServer(cfg.Memory.Server)` wird **vor** dem generischen MCP-Start/Discovery aufgerufen (auch bei `memory.enabled: false`). Erst danach startet `internal/plugins/memory` seinen Adapter unter Nutzung der bestehenden `/trust`-Prüfung von `mcpplugin`.
3. **`docs/configuration.md`**
   - Kurzer Abschnitt für den neuen `memory`-Block (Opt-in, Default `false`).

### Optionales eigenständiges Referenz-Beispiel (Phase 2, nach Kern-Plugin)
- **`examples/memory-mcp-markdown/`** (separates kleines Go- oder Python-Programm, nicht in das `s0lite`-Binary gelinkt): Plain-Markdown + optionales Git + rekonstruierbarer Index, ehrliche `history_retained`-Meldung bei `forget`.

---

## 2. Arbeitspakete & Reihenfolge

| Schritt | Inhalt | Abhängigkeiten | Verifikation |
| --- | --- | --- | --- |
| **1. MCP-Reservierung** | `ReserveServer(name)` in `internal/plugins/mcp/{plugin,bridge}.go` | keine | `go test ./internal/plugins/mcp/...` |
| **2. Kern-Paket (ohne Hooks)** | `config.go`, `project.go`, `types.go`, `client.go`, `guard.go` | Schritt 1 | `go test ./internal/plugins/memory/...` |
| **3. Plugin & Lifecycle** | `plugin.go` + Tool-Registrierung + Cleanup + Truth-Tier-Hinweis | Schritt 2 | `go test ./internal/plugins/memory/...` |
| **4. Proaktive Hooks** | Preload (Budget-Kürzung), Dreaming-Reminder (`health`), Pre-Compaction-Hinweis | Schritt 3 | `go test ./internal/plugins/memory/...` |
| **5. Verdrahtung & Doku** | `cmd/s0lite/main.go` + `docs/configuration.md` | Schritt 4 | `go test ./... && go vet ./...` |
| **6. Referenz-Adapter (Phase 2)** | `examples/memory-mcp-markdown/` (opt-in Beispiel) | Schritt 5 | Smoke-Test mit realem `stdio`-Adapter |

---

## 3. Verbindliche Testfälle (Test-Matrix)

### A. Opt-in, Exklusivität, Trust & Cleanup (`mcp` + `memory`)
| ID | Testfall | Erwartung |
| --- | --- | --- |
| **T01** | `memory.enabled: false` (Default) | Adapter startet nicht, keine Memory-Tools registriert, Bridge liefert Fehler für `memory.server`. |
| **T02** | `memory.enabled: true` | Adapter startet **genau einmal** durch das Memory-Plugin (nicht zusätzlich durch generischen MCP-Lifecycle); Roh-Tools fehlen in generischer Tool-Registrierung und Bridge. |
| **T03** | Projektlokaler `memory.server` ohne `/trust` | Adapter startet nicht; sichtbare Statusmeldung (`permission_denied`). |
| **T04** | Leerer/unbekannter `memory.server` oder fehlende Pflicht-Tools in `tools/list` | Keine Memory-Tools registriert; sichtbare Statusmeldung (`unavailable`); bereits gestarteter Prozess ist beendet. |
| **T05** | Timeout bei Start oder `tools/list` (`> timeout_seconds`) | Fehlercode `timeout` (Vorrang vor `unavailable`); bereits gestarteter Prozess wird per Grace-Period (`2s`) oder anschließendem `Kill` + `Wait` eingesammelt. |
| **T06** | Session-Ende bei laufendem Adapter | `Close()` beendet den Adapter-Prozess sauber (kein verwaistes Kind). |

### B. Projekt-ID, Scope & Defense-in-Depth (`project.go` + `guard.go`)
| ID | Testfall | Erwartung |
| --- | --- | --- |
| **T07** | `ResolveProjectID` in Git-Repo vs. Symlink vs. Non-Repo vs. Git-Fehler | Git-Root und Symlink liefern identische 16-Hex-`project_id`; Non-Repo nutzt kanonischen `cwd`; sonstiger Git-Fehler bricht explizit ab (`unavailable`). |
| **T08** | Modell übergibt manipulierte `project_id` | Plugin verwirft den Modellwert und sendet ausschließlich die selbst berechnete `project_id` an den Adapter. |
| **T09** | `S0LITE_ISOLATE=1` / `context.isolate: true` bei `recall`/`list`/`remember`/`forget`/`get`/`update` | `scope: "global"` und `scope: "all"` werden vor dem MCP-Call mit `permission_denied` abgelehnt; fehlender Scope fällt auf `"project"`. |
| **T10** | Stub-Adapter liefert gemischte `recall`-/`list`-Antwort mit fremder `project_id` oder unerlaubtem `scope` | Harness verwirft die **gesamte** Antwort und gibt `invalid_response` zurück (kein stilles Herausfiltern). |
| **T11** | ID-Isolation: a) fremde ID bei `get`/`forget`/`update` im Adapter; b) Stub liefert falsche Antwortfelder | a) `not_found` ohne Löschung/Änderung; b) `invalid_response` (`get`/`update`: `id`, `scope`, `project_id`; `forget`: `id`). |
| **T12** | `scope: "all"` (ohne Isolation) | Erlaubt für `recall`/`list`; akzeptiert `project` mit passender `project_id` und `global` ohne `project_id`. |

### C. Wire-Vertrag & Fehlertransparenz (`types.go` + `client.go`)
| ID | Testfall | Erwartung |
| --- | --- | --- |
| **T13** | Tool-Timeout, abgestürzter Adapter / EOF | `timeout` bzw. `unavailable`; niemals `{ "items": [] }`. |
| **T14** | Nicht-JSON, fehlendes `content[0].text`, falscher `content[0].type`, fehlendes Pflichtfeld | `invalid_response`. |
| **T15** | JSON-RPC-Fehlerantwort & unbekannter `code` in `isError: true` | Eindeutige Abbildung auf `unavailable` (JSON-RPC) bzw. `invalid_response` (unbekannter Fehlercode). |
| **T16** | `list`-Paginierung bei unverändertem Bestand | `created_at DESC, id ASC`, keine Duplikate/Lücken; `total` vor `offset`/`limit`; `next_offset: null` auf letzter Seite und bei `offset >= total` (`items: []`). |

### D. Schreib-Policy & Read-only-Konsolidierung (`config.go` + `guard.go`)
| ID | Testfall | Erwartung |
| --- | --- | --- |
| **T17** | `write_policy: "confirm"` + nicht-interaktiv | Kein Adapter-Call für `remember`/`forget`/`update`; `permission_denied`. |
| **T18** | `write_policy: "confirm"` + interaktive Ablehnung vs. Zustimmung | Ablehnung → kein Call (`permission_denied`); Zustimmung → Call wird ausgeführt. |
| **T19** | `global=confirm` (oder fehlend) × `repo=auto` (auch nach `/trust`) | Effektiv `confirm` (Repo-`auto` wirkt nicht). |
| **T20** | `global=auto` × `repo=confirm` | Effektiv `confirm` (Repo darf verschärfen). |
| **T21** | `global=auto` × `repo` ohne Vorgabe | Effektiv `auto`. |
| **T22** | `consolidate`-Toolaufruf | Rein read-only (`dry_run: true`), keinerlei Mutation im Stub-Adapter. |

### E. Optionale Hooks & Löschsemantik (`plugin.go`)
| ID | Testfall | Erwartung |
| --- | --- | --- |
| **T23** | Session-Start-Preload mit kleinem `token_budget` & überlangem erstem Treffer | Vollständige Ausgabe inkl. Trennzeichen und `...` überschreitet `token_budget * 4` Runes nie (inkl. Kleinstbudget `<= 3` Runes). |
| **T24** | Preload-Timeout / Adapter-Ausfall | Sichtbare Warnung, kein Session-Abbruch, kein Vortäuschen leerer Treffer. |
| **T25** | Dreaming-Erinnerung (feste Uhr): deaktiviert / `ok: false` / fehlender Zeitstempel / exakt `==` Tage / strikt `>` Tage | Nur bei `>` genau **ein** Hinweis; kein `consolidate`- oder Schreib-Call; auch im Isolationsmodus zulässig. |
| **T26** | `pre_compaction_hint: true` bei `memory.enabled: false` vs. `true` | Bei `false` kein Hinweis; bei `true` genau ein read-only Hinweis, kein Schreib-Call. |
| **T27** | `forget` mit dateibasierter Test-Fixture (in v1-Suite): veralteter Index, sowie Git allein und Journal allein | Eintrag sofort nicht mehr in `recall`/`list`/`get`; `history_retained: true` jeweils für Git und Journal. |

---

## 4. Abschlusskriterien & Abnahme

- `go test ./internal/plugins/mcp/... ./internal/plugins/memory/...` grün (inkl. `-race`).
- `go test ./...` und `go vet ./...` ohne neue Fehler.
- Keine neuen externen Modulabhängigkeiten in `go.mod`.
- **NFR-Nachweis:** Keine Secrets in Logs/Prompts; alle Fehlerpfade explizit getestet; Dokumentation in `docs/configuration.md` nachgezogen.
