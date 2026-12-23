# s0lite — Langzeitgedächtnis (Memory) Designentscheidung & v1-Spezifikation

**Status:** Entschieden (Konzept & v1-Vertrag, noch nicht implementiert)  
**Datum:** 2026-12-23  
**Ziel:** Entkoppeltes, austauschbares Langzeitgedächtnis für `s0lite` ohne Festlegung auf ein bestimmtes Speicher- oder Wissenssystem und ohne externe Go-Modulabhängigkeiten.

---

## 1. Kontext & Motivation

Verschiedene Nutzer von `s0lite` haben unterschiedliche Vorstellungen von einem Langzeitgedächtnis (z. B. lokale Markdown-/Git-Ablage, Obsidian, SQLite/FTS, Vector-DB, Graph-System oder eine eigene API). `s0lite` bleibt deshalb backend-agnostisch und schreibt kein konkretes Memory-System vor.

Reines MCP standardisiert Transport und Tool-Aufruf, aber weder einen minimalen Memory-Vertrag (Tool-Namen, Semantik, Fehler) noch Harness-Lifecycle-Themen (Session-Start, Compaction, Isolation, Schreib-Policy).

---

## 2. Architekturentscheidung (Zwei Schichten)

1. **Dünnes `memory`-Plugin in `s0lite` (Vertrag & Harness-Lifecycle)**
   - Definiert den minimalen, stabilen MCP-Vertrag (`recall`, `remember`, `forget`, `list`, `get`; optional `update`, `consolidate`, `health`).
   - Steuert die Harness-Seite: Tool-Bereitstellung, Scope-/Projekt-Durchsetzung, `S0LITE_ISOLATE`-Sperre, Schreibfreigabe-Gate, Truth-Tier-Hinweis, Timeouts, explizite Fehlerbehandlung (keine stillen Ersatzwerte) sowie optionale Lifecycle-Hooks.
   - Spricht intern über `internal/mcp` mit genau einem konfigurierten Memory-Adapter-Server.

2. **Austauschbare Nutzer-Adapter via MCP (Backend-Freiheit)**
   - Jeder Nutzer kann einen eigenen MCP-Server als Adapter für sein System schreiben und per Konfiguration einbinden.
   - Speicherort, Indexierung, Credentials und Datenhaltung bleiben vollständig außerhalb von `s0lite` im jeweiligen Adapter-Prozess.

3. **Beispiel-/Referenz-MCP-Adapter (Opt-in, standardmäßig abgeschaltet)**
   - `s0lite` schlägt einen schlanken Referenz-MCP-Adapter vor (Plain-Markdown + Git + schlanke Index-Datei, kein Daemon, keine Vektor-DB).
   - **Standardzustand: deaktiviert (opt-in).** Ohne explizite Aktivierung startet `s0lite` keinen Memory-Adapter, und es erfolgt kein Memory-Zugriff oder Schreibvorgang.

---

## 3. Festgelegter v1-Vertrag (Entscheidungen 1–8)

### 3.1 Memory-Typen (`kind` optional)
- Minimaler Kern: Textinhalt + freie `tags` + `scope`.
- **Optionales `kind`-Feld** (CoALA-kompatibel, nicht verpflichtend für simple Adapter):
  - `semantic` — Fakten, Architekturentscheidungen, Präferenzen
  - `episodic` — datierte Ereignisse, Funde, Session-Notizen
  - `procedural` — Regeln, Workflows, wiederkehrende Vorgehensweisen

### 3.2 Semantisches MCP-API & Defaults
Pflicht-Tools für jeden v1-Adapter:

| Tool | Zweck | Wichtige Parameter (inkl. Defaults) | Rückgabe |
| --- | --- | --- | --- |
| `recall` | Relevante Erinnerungen suchen | `query` (Pflicht, string), `scope` (`project`\|`global`\|`all`, Default: `project`), `project_id` (Pflicht bei `project`/`all`), `kind` (opt.), `tags` (opt., string[]), `limit` (opt., Default: `10`, Max: `50`) | `{ "items": [{ "id", "content", "score", "scope", "project_id", "kind", "tags", "created_at", "source" }] }` |
| `remember` | Neue Erinnerung speichern | `content` (Pflicht, string), `scope` (`project`\|`global`, Default: `project`), `project_id` (Pflicht bei `project`), `kind` (opt.), `tags` (opt.), `source` (opt.) | `{ "id", "scope", "project_id", "created_at" }` |
| `forget` | Erinnerung aus aktivem Bestand entfernen | `id` (Pflicht, string), `scope` (`project`\|`global`, Default: `project`), `project_id` (Pflicht bei `project`) | `{ "deleted": true, "id", "history_retained": true\|false }` |
| `list` | Einträge stabil blättern | `scope` (`project`\|`global`\|`all`, Default: `project`), `project_id` (Pflicht bei `project`/`all`), `kind` (opt.), `tags` (opt.), `limit` (opt., Default: `20`, Max: `100`), `offset` (opt., Default: `0`) | `{ "items": [{ "id", "summary", "scope", "project_id", "kind", "tags", "created_at" }], "total", "next_offset" }` |
| `get` | Einzelnen Eintrag vollständig laden | `id` (Pflicht, string), `scope` (`project`\|`global`, Default: `project`), `project_id` (Pflicht bei `project`) | Vollständiger Eintrag inkl. Metadaten |

Optionale Tools (nur aufgerufen, wenn vom Adapter in `tools/list` gemeldet):
- `update` — bestehenden Eintrag per `id` + `scope` (+ `project_id`) aktualisieren
- `consolidate` — Konsolidierungs-/**„Dreaming“-Protokoll** im Read-only-Vorschlagsmodus erzeugen (keine direkte Änderung)
- `health` — Adapter-Status, Version, `history_retained`-Eigenschaft, Konnektivität

**Stabile Sortierung für `list`:** Deterministisch nach `created_at DESC, id ASC`, damit Blättern mit `offset` weder Einträge überspringt noch dupliziert.

**Maschinenlesbarer Fehlervertrag:** Bei jedem Fehler setzt der Adapter im MCP-Tool-Ergebnis `isError: true` und liefert JSON:
```json
{ "code": "not_found | permission_denied | invalid_argument | read_only | timeout | unavailable | conflict", "message": "..." }
```
Adapter-Ausfälle und Timeouts dürfen **niemals** als leere `items`-Liste maskiert werden.

### 3.3 Isolation & Projektgrenzen (Durchsetzung auf jedem Aufrufpfad)
- **Eindeutige Projekt-ID:** Das `memory`-Plugin berechnet `project_id` deterministisch aus dem kanonischen Repo-Root bzw. CWD-Pfad (SHA-256-Prefix, kein Klartext-Pfadzwang im Speicher) und injiziert sie bei jedem `project`-/`all`-Aufruf.
- **Harte Sperre bei `S0LITE_ISOLATE=1` bzw. `context.isolate: true`:**
  - Das Plugin erzwingt **vor** dem MCP-Call: `scope: "global"` und `scope: "all"` werden mit `permission_denied` abgelehnt (auch für Hooks).
  - Ein fehlender `scope` fällt immer auf `scope: "project"` zurück.
  - Bei `get`, `forget` und `update` wird `project_id` stets mitgesendet; der Adapter muss den Zugriff verweigern, wenn die ID einem anderen `scope` oder einer anderen `project_id` gehört (`not_found` oder `permission_denied`).

### 3.4 Schreib-Policy & Durchsetzungspunkt
- **Ein Tool-Aufruf des Modells gilt niemals selbst als Schreibfreigabe.**
- Das `memory`-Plugin (Harness) erzwingt vor jedem mutierenden Call (`remember`, `forget`, `update`) die konfigurierte `write_policy`:
  - `confirm` *(Default)*: erfordert eine explizite interaktive Bestätigung des Nutzers im Harness (mit Anzeige von Operation, `scope`, `kind` und Inhaltsvorschau).
  - `auto`: nur per bewusstem Opt-in in der Konfiguration.
- `/trust` für einen projektlokalen MCP-Adapter erlaubt **nur** das Starten/Aufrufen des Adapters und ersetzt **nicht** die Freigabe einer konkreten Schreiboperation.

### 3.5 Reaktive & proaktive Nutzung (beides unterstützt)
- **Reaktiv (Standard):** Das Modell ruft `recall`, `remember`, `forget`, `list`, `get` gezielt auf.
- **Proaktive Hooks (einzeln per Konfiguration aktivierbar, Default: aus):**
  - **Session-Start-Preload:** Sendet ein `recall` mit `scope: "project"` (query: konfigurierbar, Default: Projektname + `"architecture decisions conventions"`), `limit` (Default: `5`), hartem Token-Budget (Default: `800` Tokens). Bei Adapter-Timeout/-Ausfall: **sichtbare Warnung**, kein stiller Leertreffer und kein Session-Abbruch.
  - **Pre-Compaction-Hook (v1):** Reiner **Read-only-Hinweis** im Kontext, wichtige Entscheidungen explizit per `remember` zu sichern. Kein automatischer Schreib-Call und kein automatisches `consolidate`.

### 3.6 Konsolidierung & „Dreaming“ (mit Protokoll & manuellem Review)
- Konsolidierung kann adapterintern (z. B. eigene Skripte/Workflows) und/oder über das optionale Tool `consolidate` angestoßen werden.
- **Verbindliche Leitplanke:**
  - Kein stilles, automatisches Überschreiben oder Löschen.
  - Jeder Konsolidierungslauf liefert ein **klares Protokoll** (Duplikate, Widersprüche, veraltete Einträge, konkrete Änderungsvorschläge mit Quellen-/ID-Bezug).
  - Anwendung erfolgt ausschließlich nach **manuellem Review / expliziter Freigabe** durch den Nutzer (einzelne `update`/`forget`-Calls über die `write_policy`).

### 3.7 Speicherformat Referenz-Adapter & Löschsemantik
- **Format:** Plain-Markdown + Git + schlanke Index-Datei (menschenlesbar, diff- und rollback-fähig).
- **Ehrliche Löschsemantik für `forget`:**
  - `forget` entfernt den Eintrag verbindlich aus dem **aktiven Bestand und dem Index** (sofort nicht mehr über `recall`, `list` oder `get` erreichbar).
  - Historische Kopien in **Git-Commits** oder einem optionalen **Journal** werden durch `forget` **nicht** automatisch gelöscht. Der Adapter meldet dies explizit über `history_retained: true`.
  - Vollständiges Entfernen aus der Git-Historie erfordert einen separaten, bewussten manuellen Vorgang außerhalb des normalen `forget`-Calls.

### 3.8 Truth-Tiers, Datenschutz, Sicherheit & Konfiguration
- **Truth-Tier-Hierarchie (Vorrang bei Widersprüchen):** `Sourcecode > Repo-Doku > Memory`.
- **Keine Secrets/Credentials** im Memory-Inhalt oder im `s0lite`-Prompt.
- **Trust-Gate:** Projektlokale MCP-Adapter folgen `.s0lite/mcp.json` + `/trust`.
- **Path-Traversal-Schutz:** Dateibasierte Adapter validieren jeden Pfad gegen ihr Basisverzeichnis.
- **Minimal-Konfiguration (`config.json`):** `memory.enabled` (Default: `false`), `memory.server` (Name des MCP-Servers), `memory.timeout_seconds` (Default: `5`), `memory.write_policy` (`confirm`\|`auto`, Default: `confirm`), `memory.preload.enabled` (Default: `false`), `memory.preload.limit` (Default: `5`), `memory.preload.token_budget` (Default: `800`), `memory.pre_compaction_hint` (Default: `false`).

---

## 4. Abnahmetests (Mindestumfang vor Release)

1. **Opt-in-Default:** Bei `memory.enabled: false` (Default) startet kein Memory-Adapter und es erfolgt kein Tool- oder Hook-Zugriff.
2. **Isolation:** Bei `S0LITE_ISOLATE=1` / `context.isolate: true` werden `scope: "global"`, `scope: "all"`, globale IDs und projektfremde IDs bei `recall`, `list`, `get`, `forget` und `update` mit `permission_denied`/`not_found` abgewiesen.
3. **Fehlertransparenz:** Adapter-Timeout (`> timeout_seconds`) und Adapter-Ausfall werden explizit als Fehler gemeldet und niemals als leere Trefferliste (`items: []`) zurückgegeben.
4. **Schreib-Gate:** Bei `write_policy: confirm` wird kein `remember`/`forget`/`update` ohne explizite Nutzerbestätigung ausgeführt; weder Session-Start-Preload noch Pre-Compaction-Hook schreiben ungefragt.
5. **Löschsemantik:** Nach `forget` liefert `recall`/`list`/`get` den Eintrag nicht mehr; der Referenz-Adapter gibt ehrlich `history_retained: true` zurück, solange Git-Historie aktiv ist.
6. **Stabile Paginierung:** `list` mit `limit`/`offset` liefert unter `created_at DESC, id ASC` über mehrere Seiten keine Duplikate oder Lücken.
