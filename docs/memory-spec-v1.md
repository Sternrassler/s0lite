# s0lite — Langzeitgedächtnis (Memory) Spezifikation v1

**Status:** Freigabefähige v1-Spezifikation (bei Detailabweichungen Vorrang vor [`docs/memory-design.md`](memory-design.md))  
**Datum:** 2026-12-23  
**Ziel:** Eindeutiger, testbarer Wire- und Harness-Vertrag für `internal/plugins/memory` und kompatible MCP-Adapter.

---

## 1. Exklusiver MCP-Aufrufpfad & Lifecycle

- `memory.server` benennt genau einen MCP-Server-Eintrag.
- **Exklusivität:** Der konfigurierte `memory.server` wird **ausschließlich** vom `memory`-Plugin gestartet und aufgerufen.
  - Der generische MCP-Lifecycle startet ihn **nicht**, solange `memory.enabled: false` ist.
  - Seine Roh-Tools erscheinen **weder** in der generischen MCP-Tool-Registrierung **noch** über die Code-Mode-Bridge (`$S0LITE_BRIDGE_URL/mcp/servers/<memory.server>/...`), damit Isolation und Schreib-Gate nicht umgangen werden können.
  - Die durchsetzbare Exklusivität gilt **pro konfiguriertem Servernamen (`memory.server`)**. Dasselbe Backend nicht zusätzlich unter einem Aliasnamen einzubinden, ist Betreiberpflicht.
- **Trust-Gate:** Ist `memory.server` in `.s0lite/mcp.json` (projektlokal) definiert, gilt vor dem ersten Start das bestehende `/trust`-Gate. Fehlt Trust oder wird er verweigert, startet der Adapter nicht und das Plugin meldet eine sichtbare Warnung (`permission_denied`).
- **Start-/Discovery-Timeout:** `memory.timeout_seconds` gilt für Start, `tools/list` **und** jeden einzelnen Tool-Aufruf.
- **Capability-Check & Cleanup:** Nach dem Start prüft das Plugin `tools/list`. Bei leerem/unbekanntem `memory.server`, Startfehler oder fehlenden Pflicht-Tools (`recall`, `remember`, `forget`, `list`, `get`) schließt das Plugin einen bereits gestarteten Adapter-Prozess deterministisch, registriert keine Memory-Tools und gibt eine sichtbare Statusmeldung auf `stderr`/Session-Ausgabe aus. Beim Session-Ende beendet das Plugin den Adapter ebenfalls sauber. **Fehlerpriorität:** Überschreitet Start oder `tools/list` `memory.timeout_seconds`, gilt `timeout` (Vorrang vor `unavailable`).

---

## 2. Projektidentität (`project_id`) & Scope-Durchsetzung

### 2.1 Berechnung von `project_id`
1. Basis-Pfad: `git rev-parse --show-toplevel`; falls kein Git-Repo, `cwd`.
2. Kanonisierung: `filepath.EvalSymlinks` → `filepath.Clean` → absoluter Pfad ohne abschließenden Slash.
3. `project_id` = erste 16 Hex-Zeichen von `SHA-256(kanonischer_pfad)`.
4. **Fehlerfall:** Schlägt die Kanonisierung fehl, fällt das Plugin **nicht** still auf einen leeren String zurück; `project`-/`all`-Calls schlagen explizit mit `unavailable` fehl.

### 2.2 Trennung Modell-Eingabe vs. Adapter-Wire & Scope-Semantik
- **Modell-Schnittstelle:** Das Modell übergibt **nie** eine `project_id`. Wird sie dennoch mitgegeben, verwirft das Plugin sie und ersetzt sie ausschließlich durch die selbst berechnete `project_id`.
- **Adapter-Wire-Schnittstelle:**

| `scope` | Bedeutung | `project_id` | Erlaubte Tools |
| --- | --- | --- | --- |
| `project` *(Default)* | Nur aktuelles Projekt | Pflicht (vom Plugin injiziert) | alle |
| `global` | Nur nutzerweiter Speicher | nicht gesendet / vom Adapter ignoriert | alle |
| `all` | Aktuelles Projekt (`project_id`) **plus** `global` | Pflicht (vom Plugin injiziert) | nur `recall`, `list` |

- **Harte Isolation (`S0LITE_ISOLATE=1` bzw. `context.isolate: true`):**
  - Das Plugin prüft **vor** dem MCP-Call: `scope: "global"` und `scope: "all"` werden sofort mit `permission_denied` abgelehnt (gilt auch für Hooks).
  - Ein fehlender `scope` fällt immer auf `"project"` zurück.
- **ID-gebundene Tools (`get`, `forget`, `update`):**
  - Der Adapter prüft stets `(id, scope, project_id)`. Gehört die ID zu einem anderen `scope` oder einer anderen `project_id`, liefert er `not_found`.
- **Defense-in-Depth bei Such-Antworten (`recall`, `list`):**
  - Das Harness prüft jedes zurückgelieferte Element gegen den angefragten `scope` und `project_id`. Enthält die Antwort einen fremden `scope` oder eine fremde `project_id`, verwirft das Harness die gesamte Antwort und gibt `invalid_response` zurück.

---

## 3. MCP-Wire-Vertrag (JSON-Schemas)

### 3.1 Erfolgs- und Fehlerhülle (verbindlich)
- **Erfolg (`isError: false` oder weggelassen):** `content[0].type == "text"` und `content[0].text` ist ein JSON-String der jeweiligen Nutzlast (kein `structuredContent` erforderlich).
- **Fehler (`isError: true`):** `content[0].type == "text"` und `content[0].text` ist ein JSON-String:
  ```json
  { "code": "not_found | permission_denied | invalid_argument | read_only | timeout | unavailable | conflict", "message": "..." }
  ```
- **Schema-Verletzung:** Fehlt `content[0].text`, ist es kein gültiges JSON oder fehlt ein Pflichtfeld → Harness gibt `invalid_response` zurück.

### 3.2 Gemeinsames Eintragsformat (`MemoryItem`)
```json
{
  "id": "string (eindeutig, stabil)",
  "content": "string",
  "scope": "project | global",
  "project_id": "string (Pflicht bei scope=project, sonst weggelassen)",
  "kind": "semantic | episodic | procedural (optional)",
  "tags": ["string"],
  "created_at": "RFC3339-UTC",
  "updated_at": "RFC3339-UTC (optional)",
  "source": "string (optional)"
}
```

### 3.3 Pflicht-Tools

#### `recall`
- **Input:** `{ "query": string, "scope"?: "project"|"global"|"all", "project_id"?: string, "kind"?: "semantic"|"episodic"|"procedural", "tags"?: string[] (ODER-Logik), "limit"?: int (Default 10, Min 1, Max 50) }`
- **Output:** `{ "items": [ { ...MemoryItem, "score": number (0..1) } ] }`
- **Sortierung:** Absteigend nach `score DESC, created_at DESC, id ASC`.

#### `remember`
- **Input:** `{ "content": string (nicht leer), "scope"?: "project"|"global", "project_id"?: string, "kind"?: ..., "tags"?: string[], "source"?: string }`
- **Output:** `{ "id": string, "scope": "project"|"global", "project_id"?: string, "created_at": string }`

#### `forget`
- **Input:** `{ "id": string, "scope"?: "project"|"global", "project_id"?: string }`
- **Output:** `{ "deleted": true, "id": string, "history_retained": boolean }`

#### `list`
- **Input:** `{ "scope"?: "project"|"global"|"all", "project_id"?: string, "kind"?: ..., "tags"?: string[] (ODER-Logik), "limit"?: int (Default 20, Min 1, Max 100), "offset"?: int (Default 0, Min 0) }`
- **Output:** `{ "items": [ { "id", "summary" (max 200 Runes), "scope", "project_id"?, "kind"?, "tags", "created_at" } ], "total": int, "next_offset": int | null }`
- **Sortierung & Paginierung:** Deterministisch nach `created_at DESC, id ASC`. `total` ist die Gesamtzahl der Treffer vor `offset`/`limit`. `next_offset` ist `offset + len(items)`, falls `< total`, sonst `null`. Bei `offset >= total` liefert der Adapter `items: []` und `next_offset: null`. Lücken- und duplikatfreie Offset-Paginierung gilt in v1 **nur bei unverändertem Bestand** (kein Snapshot-Vertrag).

#### `get`
- **Input:** `{ "id": string, "scope"?: "project"|"global", "project_id"?: string }`
- **Output:** `{ "item": MemoryItem }`

### 3.4 Optionale Tools (nur genutzt, wenn in `tools/list` vorhanden)

#### `update`
- **Input:** `{ "id": string, "scope"?: "project"|"global", "project_id"?: string, "content"?: string, "kind"?: ..., "tags"?: string[] }` (mindestens ein Änderungsfeld Pflicht)
- **Output:** `{ "item": MemoryItem }`

#### `consolidate` *(v1: rein read-only)*
- **Input:** `{ "scope"?: "project"|"global", "project_id"?: string, "dry_run": true }`
- **Output:** `{ "report": string, "proposals": [ { "proposal_id": string, "action": "update"|"forget"|"merge", "target_ids": string[], "reason": string, "proposed_content"?: string } ] }`
- `consolidate` verändert **nie** selbst gespeicherte Einträge. Die automatische Anwendung von Vorschlägen (einschließlich `merge`) ist in v1 **ausdrücklich nicht enthalten**; Änderungen werden ausschließlich als reguläre `update`/`forget`-Calls über die `write_policy` ausgeführt.

#### `health`
- **Input:** `{}`
- **Output:** `{ "ok": boolean, "version": string, "history_retained": boolean, "backend": string, "last_consolidated_at"?: "RFC3339-UTC" }`

---

## 4. Harness-Fehlervertrag

- Überschreitet ein Call (inkl. Start / `tools/list`) `memory.timeout_seconds` → `{ "code": "timeout", "message": "..." }`.
- Adapter nicht erreichbar, Absturz, EOF, leerer/unbekannter Servername oder fehlende Pflicht-Tools → `{ "code": "unavailable", "message": "..." }`.
- Nicht-JSON oder schemawidrige Antwort → `{ "code": "invalid_response", "message": "..." }`.
- **Verbot stiller Fallbacks:** Fehler dürfen niemals als `{ "items": [] }` oder Erfolg maskiert werden.

---

## 5. Schreib-Policy, Truth-Tiers & Sicherheit

- **Ein Tool-Aufruf des Modells gilt niemals selbst als Nutzerfreigabe.**
- `memory.write_policy`:
  - `confirm` *(Default)*: Vor jedem `remember`, `forget` oder `update` verlangt das Harness eine explizite interaktive Bestätigung (Anzeige von Operation, `scope`, `kind`, Ziel-ID bzw. Inhaltsvorschau).
    - Bei Ablehnung oder im **nicht-interaktiven Modus**: kein Adapter-Call, Rückgabe `{ "code": "permission_denied", "message": "user confirmation required" }`.
  - `auto`: **vor** dem Config-Merge geprüft — ausschließlich ein explizites `"auto"` in der globalen `~/.s0lite/config.json` aktiviert `auto`; fehlt es dort oder steht dort `"confirm"`, gilt effektiv immer `"confirm"` (auch bei getrusteter Repo-Config).
- **Truth-Tier-Hierarchie (Pflicht-Hinweis im Plugin-Kontext):** `Sourcecode > Repo-Doku > Memory`.
- **Secrets:** Keine Secrets/Credentials im Memory-Inhalt oder im `s0lite`-Prompt.
- **Pfadvalidierung:** Dateibasierte Adapter validieren jeden Dateipfad gegen ihr Basisverzeichnis (Path-Traversal-Schutz).

---

## 6. Proaktive Hooks & Konfiguration (`config.json`)

```json
{
  "memory": {
    "enabled": false,
    "server": "",
    "timeout_seconds": 5,
    "write_policy": "confirm",
    "preload": {
      "enabled": false,
      "query": "architecture decisions conventions",
      "limit": 5,
      "token_budget": 800
    },
    "pre_compaction_hint": false,
    "consolidate_reminder_days": 0
  }
}
```

- **Session-Start-Preload:** Läuft nur bei `memory.enabled && memory.preload.enabled`. Sendet `recall` mit `scope: "project"`, `query: memory.preload.query` (optional ergänzt um Projektname), `limit: memory.preload.limit`.
  - **Budget-Regel:** Maximale Zeichenzahl = `token_budget * 4` Runes (inklusive Trennzeichen und abschließendem `...`). Da `recall` nach `score DESC` sortiert ist, werden Treffer vom Ende entfernt; passt bereits der erste Treffer nicht, wird er auf `max_runes - 3` Runes gekürzt und mit `...` abgeschlossen (bei `max_runes <= 3` ohne Text).
  - **Fehlerverhalten:** Timeout/Ausfall → sichtbare Warnung an den Nutzer, kein Session-Abbruch, kein Vortäuschen leerer Treffer.
- **Pre-Compaction-Hook (v1):** Nur bei `memory.enabled && memory.pre_compaction_hint: true`. Injiziert einen knappen Read-only-Hinweis, relevante Entscheidungen bei Bedarf explizit via `remember` zu sichern. Keine automatischen Schreib-Calls.
- **Dreaming-Erinnerung (v1, read-only):** Läuft nur bei `memory.enabled && memory.consolidate_reminder_days > 0`. `health` liefert ausschließlich Betriebsmetadaten (keine Erinnerungsinhalte) und ist daher auch im Isolationsmodus erlaubt. Nur wenn `health` (`ok: true`) ein gültiges adapterweites `last_consolidated_at` liefert, das strikt älter als `consolidate_reminder_days` Tage ist (`>`). Bei `ok: false`, Timeout, fehlendem Zeitstempel oder exakt erreichter Schwelle (`<=`) erfolgt kein Hinweis. Zeigt beim Session-Start genau **einen** kurzen Hinweis; kein automatischer `consolidate`- oder Schreib-Aufruf.

---

## 7. Referenz-Adapter (Minimal-Leitplanken)

- **Format:** Plain-Markdown-Dateien + optionales Git; ein etwaiger Suchindex ist **rein rekonstruierbar** (keine zweite autoritative Wahrheitsquelle).
- **Löschsemantik:** `forget` entfernt die Datei aus dem aktiven Bestand; selbst ein veralteter Index darf den Eintrag danach nicht mehr liefern. Bei aktivem Git **oder** Journal meldet `forget` ehrlich `history_retained: true`.

---

## 8. Abnahmetests (Pflicht vor Freigabe)

1. **Opt-in, Exklusivität & Trust:**
   - Bei `memory.enabled: false` startet `memory.server` nicht und ist über die Bridge nicht erreichbar.
   - Bei `memory.enabled: true` erscheinen Roh-Tools weder in der generischen Tool-Registrierung noch über die Bridge.
   - Ungetrusteter projektlokaler Adapter startet nicht (`permission_denied`).
   - Leerer/unbekannter `memory.server` oder fehlende Pflicht-Tools liefern sichtbar `unavailable`.
2. **Isolation (Suchtools vs. ID-Tools):**
   - Manipulierte `project_id` vom Modell wird verworfen/überschrieben.
   - `recall`/`list`: Bei Isolation werden `global` und `all` mit `permission_denied` abgelehnt; fremde Projekt-Einträge erscheinen nie (auch ohne Isolation).
   - `get`/`forget`/`update`: Falsche `scope`/`project_id`-Kombination liefert `not_found`.
3. **Fehlertransparenz:** Timeout (inkl. Start/`tools/list`) → `timeout`; abgestürzter Adapter → `unavailable`; invalides JSON / fehlendes Pflichtfeld → `invalid_response` (nie `items: []`).
4. **Schreib-Gate & Read-only-Konsolidierung:** Bei `confirm` erfolgen für `remember`/`forget`/`update` weder im nicht-interaktiven Fall noch bei interaktiver Ablehnung Adapter-Calls (`permission_denied`), bei expliziter Zustimmung schon. Ein projektlokales `write_policy: "auto"` bleibt selbst nach `/trust` wirkungslos; nur ein explizites globales `"auto"` in `~/.s0lite/config.json` wirkt. `consolidate` verändert niemals Einträge.
5. **Löschsemantik:** Nach `forget` ist der Eintrag in `recall`, `list` und `get` sofort verschwunden (auch bei veraltetem Index); bei Git oder Journal liefert `forget` `history_retained: true`.
6. **Paginierung (unveränderter Bestand):** `list` über mehrere Seiten unter `created_at DESC, id ASC` ohne Duplikate oder Lücken.
7. **Token-Budget im Preload:** Vollständige Ausgabe inkl. Trennzeichen und `...` überschreitet `token_budget * 4` Runes nie (inkl. Test für Kleinstbudget und überlangen ersten Treffer).
