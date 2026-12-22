# Umsetzungsplan: Kontext- & Token-Effizienz für `s0lite`

**Datum:** 2026-12-22
**Quelle / Anlass:** Auswertung von *„Mein KI-System löst das #1 Claude-Problem (2027): MASSIV Token sparen“* (`https://www.youtube.com/watch?v=N50a2qbPq9s`) im Abgleich mit `s0lite`.
**Verbindliche Vorgaben:**
- Neue Schutz- und Effizienz-Defaults sind **sofort aktiv** (opt-out über Konfiguration möglich).
- Verifikation von Paket 3 umfasst neben `/context` auch einen **echten Benchmark-Lauf** (`docs/benchmarks/agent-token-benchmark.md`).
- Umsetzungsreihenfolge: **Paket 1 → Paket 4 → Paket 3 → Paket 2** (kleinster, isolierter Eingriff zuerst; Router-Cache-Logik zuletzt).
- Reine Go-Standardbibliothek (`go1.26+`), keine externen Abhängigkeiten (`go.mod`).

---

## Überblick der Arbeitspakete

| Paket | Thema | Kernhebel | Betroffene Hauptdateien |
|---|---|---|---|
| 1 | Deterministischer Faktenanker nach `/compact` | Verhindert Kontextverlust auch über mehrere Kompaktierungen | `internal/extensions/compact.go`, `internal/extensions/compact_commands.go`, `internal/extensions/compact_test.go` |
| 4 | Weiche Kontext-Bremse bei vielen Tool-Aufrufen | Einmalige Hook-Erinnerung ab Schwellwert im selben Turn | `internal/extensions/compact.go`, `internal/extensions/compact_commands.go`, `internal/extensions/compact_test.go` |
| 3 | Grund-Input-Fußabdruck senken | Kompaktes Skill-Listing, `AGENTS.md`-Warnung, System-Prompt-Audit | `internal/extensions/skills.go`, `internal/extensions/skills_test.go`, `internal/extensions/context.go`, `internal/extensions/compact_commands.go`, `assets/prompts/system.md` |
| 2 | Prompt-Cache-bewusstes Auto-Model-Tiering | Keine teuren Downgrades bei warmem Cache über Schwelle | `internal/plugins/router/router.go`, `internal/plugins/router/router_hooks.go`, `internal/plugins/router/router_test.go` |

---

## Übergreifender Defaulting-Vertrag

Alle neuen Konfigurationswerte werden über `cfg.Get(path...)` (`internal/core/config.go`) ausgelesen. Dabei gilt strikt:
- **Fehlender Schlüssel** (`ok == false` oder falscher Typ): festgelegten **Default** verwenden.
- **Explizit gesetzter Schlüssel** (`ok == true`, inklusive `false` oder `0`): Wert **unverändert übernehmen**, niemals durch den Default überschreiben.
- Für jedes Paket ist ein dedizierter Config-Test Pflicht, der sowohl den fehlenden Schlüssel als auch explizites `false` bzw. `0` prüft.

---

## Paket 1: Deterministischer Faktenanker nach `/compact`

**Ziel:** Nach manueller (`/compact`) und automatischer Kompaktierung (`onAgentMore`, `onKernelMessage`) bleiben der ursprüngliche Startauftrag, die jüngsten Nutzervorgaben und der aktuelle Git-Status deterministisch im frischen Kontext erhalten.

**Vertrag & Kantenfälle:**
1. **Startauftrag („substanziell“) & fälschungssichere Herkunft:**
   - Ein User-Prompt gilt als substanziell, wenn er nach `strings.TrimSpace` nicht leer ist.
   - **Herkunft & Persistenz:** Der ursprüngliche `initial_task` wird **nicht** durch Parsen von `<anchor>` aus Nachrichtentexten rekonstruiert, sondern analog zu `c.Store.Update("sections", checksums)` in den **Store-Metadaten** unter `"anchor_initial_task"` persistiert.
   - **Was genau & wann persistiert wird:** Gespeichert wird ausschließlich die **bereits redigierte, escaped und auf max. `600` Runes gekürzte Fassung** — bekannte Secret-Muster gemäß `internal/redact` gelangen damit nicht in die Store-Metadaten. Geschrieben wird `c.Store.Update("anchor_initial_task", ...)` erst **nach** erfolgreichem `c.Agent.Restart(ctx, newMsgs)`, analog zu `c.Store.Update("sections", checksums)` (bei Fehler bleiben Metadaten unverändert; ein neuer Chat startet mit leerem Store-Scope).
   - Der Startauftrag erscheint **genau einmal** im Feld `initial_task` (wird nicht zusätzlich in `recent_user_messages` dupliziert).
2. **Kürzung, Redaktion & Escaping (strikte Reihenfolge):**
   - **Schritt 1 — Redaktion:** Alle übernommenen Texte (Startauftrag, letzte `N` User-Nachrichten, vollständige Git-Zeilen) **zuerst** über `internal/redact` redigieren.
   - **Schritt 2 — Escaping:** Literale `<anchor>` / `</anchor>`-Trennzeichen in **allen** übernommenen Texten **sowie in der generierten LLM-Summary** vor dem Anhängen neutralisieren (`<` → `&lt;`), damit weder User-Input noch Summary einen Block spoofen oder vorzeitig schließen können.
   - **Schritt 3 — Kürzung:**
     - `initial_task`: max. `600` Runes.
     - `recent_user_messages`: die letzten `context.anchor_messages` (Default `4`) User-Nachrichten (ohne `initial_task`), jeweils max. `300` Runes.
3. **Git-Snapshot (ohne Pipe-Deadlock, ohne halbe Secrets/UTF-8):**
   - **Arbeitsverzeichnis:** `c.config().Cwd` (falls leer, `os.Getwd()`).
   - **Befehle:** `git rev-parse --abbrev-ref HEAD` und `git status --short`.
   - **Limits:** Timeout `2s` via `context.WithTimeout`. Die Stdout-Ausgabe wird mit einem begrenzten Writer (behält die ersten `2048` Bytes, verwirft den Rest ohne Blockieren, damit der Kindprozess nicht an einer vollen Pipe hängen bleibt) gelesen.
   - **Sicherer Zeilenschnitt bei Truncation:** Wird das `2048`-Byte-Limit überschritten, wird bis zum **letzten vollständigen `\n`** innerhalb der `2048` Bytes zurückgeschnitten (nie mitten in einer UTF-8-Sequenz oder einem Secret; ein abgeschnittener Rest wird pauschal mit `… (truncated)` markiert). Exakt `2048` Bytes ohne Überlauf werden nicht als gekürzt markiert. Anschließend erfolgt `internal/redact`, danach das Cap auf max. `20` Zeilen (ebenfalls mit Marker `… (truncated)`).
   - **Fehlerfall:** Nicht-Git-Repo, fehlendes `git`, Timeout oder Exit != 0 lassen den Git-Abschnitt still aus; die Kompaktierung bricht nicht ab. Kürzung ist **kein** Fehler.
4. **Einstiegspunkt & Injektion:**
   - Beide Pfade (manuelles `/compact` und automatisches `onAgentMore` / `onKernelMessage`) laufen über `CompactExtension.Compact(...)` in `internal/extensions/compact_commands.go`.
   - Vor `c.Agent.Restart(ctx, newMsgs)` wird die Summary escaped und der `<anchor>...</anchor>`-Block angehängt.
5. **Konfiguration unter `context`:**
   - `context.anchor` (`bool`, **Default: `true`**)
   - `context.anchor_messages` (`int`, **Default: `4`**, negative Werte werden als `0` behandelt → keine `recent_user_messages`, Startauftrag und Git bleiben erhalten).

**Tests (`internal/extensions/compact_test.go`):**
- Anker enthält Startauftrag, letzte `N` User-Nachrichten (ohne Duplikat des Startauftrags) sowie Git-Branch/Status.
- Zwei aufeinanderfolgende `Compact`-Aufrufe erhalten einen mehrzeiligen `initial_task` über Store-Metadaten; im Store liegt nur die redigierte Fassung.
- Ein gefälschter `<anchor>...</anchor>`-Block in User-Nachricht oder LLM-Summary wird nicht als `initial_task` übernommen und in der an `Restart` übergebenen Nachricht escaped.
- Synthetische Secrets werden vor der Kürzung redigiert (auch wenn das Secret über die Kürzungsgrenze oder die `2048`-Byte-Git-Grenze hinausragt).
- Echter Kindprozess / Git-Repo mit >2048 Bytes, exakt 2048 Bytes ohne Überlauf und >20 Zeilen Ausgabe wird an Zeilengrenze sauber behandelt (kein Pipe-Timeout, kein halbes UTF-8/Secret).
- `context.anchor: false` lässt den Block vollständig weg; `context.anchor_messages: 0` wird nicht überschrieben.
- Nicht-Git-Verzeichnis führt nicht zu einem Fehler; bei fehlgeschlagener Summary oder fehlgeschlagenem `Restart` bleiben `origMsgs` und `anchor_initial_task` unverändert.

---

## Paket 4: Weiche Kontext-Bremse bei vielen Tool-Aufrufen

**Ziel:** Kompensiert das Vergessen von Textregeln in langen Sessions durch einen dezenten, hook-gesteuerten Hinweis bei vielen Tool-Aufrufen im selben Turn. Keine harte Blockierung.

**Hinweis zum Bestand:** `internal/terminal/spill.go` lagert große Einzelausgaben bereits ab `DefaultSpillThresholdChars = 4000` Runes in Dateien aus — keine Änderung an `spill.go` nötig.

**Vertrag & Zustandsgrenze:**
1. **Zustandsgrenze:** Die Zähler (`toolCallsInTurn int`, `toolWarnedInTurn bool`) liegen mutex-geschützt direkt auf der Instanz von `CompactExtension` (pro Agent/Session isoliert, kein globaler Zustand).
2. **Hook-Reihenfolge (gemäß `internal/agent/loop_turn.go`):**
   - `agent.turn`: Zähler `toolCallsInTurn = 0` und `toolWarnedInTurn = false` zurücksetzen.
   - `tools.group` (Argument: `len(calls)` als `int`): `toolCallsInTurn += count` (nur positive Werte addieren).
   - `agent.more`: Wenn `threshold > 0`, `toolCallsInTurn >= threshold` und `!toolWarnedInTurn`, dann `toolWarnedInTurn = true` setzen und über das bestehende `injectAgentMoreMessage(call, msg)` einen kurzen Einzeiler injizieren (Ausgaben gezielt filtern, Zwischenstände in Temp-Datei ablegen oder `/compact` erwägen).
   - Falls nach dem Schwellenübertritt kein weiteres `agent.more` folgt (Turn endet direkt), entfällt der Hinweis bewusst — kein Nachklappern im nächsten Turn.
3. **Konfiguration unter `context`:**
   - `context.tool_warn_threshold` (`int`, **Default: `10`**, explizites `0` deaktiviert die Bremse).
4. **Sichtbarkeit:** Anzeige des aktiven Schwellwerts in `/context`.

**Tests (`internal/extensions/compact_test.go`):**
- Zähler wird bei neuem `agent.turn` zurückgesetzt.
- Mehrere `tools.group`-Aufrufe im selben Turn werden korrekt aufsummiert.
- Exakter Schwellwert (`toolCallsInTurn == threshold`) löst den Hinweis genau einmal aus; weitere Calls im selben Turn erzeugen keinen zweiten Hinweis.
- Schwellenübertritt ohne nachfolgendes `agent.more` erzeugt keinen verzögerten Hinweis im Folgeturn.
- Explizites `context.tool_warn_threshold: 0` deaktiviert die Bremse.

---

## Paket 3: Grund-Input-Fußabdruck (`base input footprint`) senken

**Ziel:** Messbare Reduktion des **fixen Prompt-Anteils pro Turn** (`System prompt + Skills`).

**Umsetzung:**
1. **Kompaktes Skill-Listing (`internal/extensions/skills.go`):**
   - `skills.mode`: `"compact"` (**Default**), `"full"`, `"names"`.
     - `compact`: `path | name | description` mit auf `skills.max_description_chars` (Default: `80` Runes, Wortgrenze oder `…`) gekürzter Beschreibung.
     - `full`: ungekürzte Beschreibung (bisheriges Verhalten als einfaches Opt-out).
     - `names`: nur `path | name`.
   - `skills.max_description_chars` (`int`, **Default: `80`**, gilt im Modus `compact`):
     - Bei explizitem `0` entfällt das Beschreibungsfeld vollständig (Ausgabe entspricht `names`: `path | name`, ohne leeres `|`-Feld und ohne `…`).
   - **Scope:** Wirkt ausschließlich auf das in den System-Prompt injizierte `<skills>`-Listing (Skill-Dateien selbst bleiben auf Disk unverändert lesbar).
   - **Filterregeln (`skills.include` / `skills.exclude`):**
     - Matching: exakter Name (case-insensitive) oder einfaches Glob (`path.Match`).
     - Gilt einheitlich für globale **und** lokale Skills (`.agents/skills`, `.s0lite/skills`).
     - Vorrang: Wenn `include` nicht leer ist, werden nur passende Skills gelistet (auch lokale Skills ohne Treffer werden ausgeblendet); `exclude` wird **danach** abgezogen (`exclude` gewinnt bei Überschneidung).
     - **Benchmark-Trennung:** Im Vorher/Nachher-Benchmark bleiben `include`/`exclude` unverändert (leer). Die `/context`-Summe (`System prompt + Skills`) misst den **Gesamteffekt von Paket 3**; wird `assets/prompts/system.md` geändert, erfolgt zusätzlich ein isolierter `/context`-Vergleich `skills.mode: "full"` vs. `"compact"` bei identischem System-Prompt.
2. **Sichtbarkeit in `/context` (`internal/extensions/compact_commands.go`):**
   - Warnhinweis für geladene `AGENTS.md`-Dateien mit `> 150` Zeilen (keine stille Kürzung).
   - Anzeige von Skill-Anzahl und aktivem `skills.mode`.
3. **System-Prompt-Audit (`assets/prompts/system.md`):**
   - Redundanten Boilerplate nur nach vorheriger `/context`-Messung straffen; keine funktionalen Sicherheits- oder Workflow-Regeln entfernen.

**Mess- & Abnahmekriterium:**
- **Vergleichsbasis:** Stand **nach Paket 1 & 4** (vor Paket 3) vs. **nach Paket 3** bei identischem Repo-Stand, identischer Skill-Menge, identischen Tasks und identischem Modell.
- **Getrennte Ausweisung:**
  1. Fixer Basis-Input pro Turn (`System prompt + Skills` als Summe im `/context`-Breakdown).
  2. Echter Benchmark-Lauf analog `docs/benchmarks/agent-token-benchmark.md` (Input-Tokens gesamt, Output-Tokens, Laufzeit, Pass/Fail **je einzelnem Task**).
- **Bestehensregel:**
  - Die **Summe** `System prompt + Skills` im `/context`-Breakdown ist nach Paket 3 messbar kleiner als vor Paket 3.
  - Jeder einzelne Task im Benchmark hat denselben oder besseren Status wie in der Baseline (keine Task-Regression).
  - Repräsentative Skill-Trigger werden im Unit-Test auf Lesbarkeit/Erkennbarkeit nach `compact`-Kürzung geprüft.

**Tests:**
- `internal/extensions/skills_test.go`: Modi `compact`, `full`, `names`; `max_description_chars: 0` rendert als `path | name` ohne leeres Feld/`…`; Vorrang `include` vor `exclude` (`exclude` gewinnt bei Überschneidung) inkl. lokaler Skills; fehlender Key nutzt Default `compact`/`80`.
- `internal/extensions/compact_test.go`: Warnhinweis in `/context` bei `AGENTS.md` >150 Zeilen, Anzeige von `skills.mode`.

---

## Paket 2: Prompt-Cache-bewusstes Auto-Model-Tiering (`s0lite/router`)

**Ziel:** Verhindert teure Modell-Downgrades oder gleichrangige Modellwechsel mitten im Chat, wenn ein warmer Prompt-Cache durch den Wechsel auf ein anderes `provider/model`-Paar verworfen würde.

**Telemetrie-Quelle, Bindung & Invalidierung (`internal/llm/types.go` → `llm.Usage`):**
- Der Router erfasst die tatsächliche Call-Identität `(pendingProvider, pendingModel)` **unmittelbar beim LLM-Dispatch** (`llm.complete`-Hook) und verknüpft sie mit dem anschließenden Ergebnis (`llm.Usage` im `After`-Pfad von `llm.complete`, wo `req` und `resp.Usage` zusammen vorliegen).
- Gespeicherter Zustand:
  - `lastProvider`, `lastModel`
  - `lastPromptTokens` (`usage.PromptTokens`; Fallback `usage.TotalTokens - usage.CompletionTokens`, falls `PromptTokens == 0`)
  - `cacheWarm` (`usage.CachedTokens > 0 || usage.CacheWriteTokens > 0 || usage.CacheWriteLongTokens > 0`)
  - `hasTelemetry` (`bool`, initial `false`)
- **Sofortige Invalidierung & Generation-Schutz (auch gegen A → B → A und verspätete Antworten):**
  - Der Router führt einen monotonen Zähler `telemetryGen uint64`. Beim Dispatch von `llm.complete` wird `(gen, provider, model)` erfasst; im `After`-Pfad von `llm.complete` wird das Ergebnis **verworfen**, wenn `gen != e.telemetryGen` oder `(provider, model)` nicht mehr zum aktiven Modell passt.
  - `agent.restart`, `chat.new` und `compaction.finish` erhöhen `telemetryGen` und setzen `hasTelemetry = false` und `cacheWarm = false`.
  - **Alle** Modellwechsel (`/router set`, `runSwitchModelTier` **und** `onBeforeAgentTurn`) laufen über einen gemeinsamen Helper, der bei geändertem `(provider, model)` sofort `telemetryGen++`, `hasTelemetry = false` und `cacheWarm = false` setzt (ein Rückwechsel A → B → A ohne neuen LLM-Call oder eine verspätete Call-Antwort kann also keine alte Cache-Wärme wiederbeleben).

**Konfiguration (`cache_guard` in `RouterConfig`, `internal/plugins/router/router.go`):**
- `enabled` (`bool`, **Default: `true`**)
- `downgrade_max_context_tokens` (`int`, **Default: `32000`**; Schwelle ist **exklusiv**: Sperre greift bei `lastPromptTokens >= downgrade_max_context_tokens`. Ein expliziter Wert `0` deaktiviert den Guard **nicht** — er sperrt jeden warmen Downgrade mit `lastPromptTokens >= 0`; zum Deaktivieren dient `enabled: false`).
- `allow_on_cold_cache` (`bool`, **Default: `true`**)

**Entscheidungstabelle (gilt für `onBeforeAgentTurn` und `runSwitchModelTier`, sofern `enabled == true`):**

| Situation | Ergebnis |
|---|---|
| Ziel ist identisches `provider/model` (z. B. nur Reasoning-Stufe) | **Erlaubt** |
| Ziel ist ein **Upgrade** (höherer Tier-Rang) oder Guard-Anforderung (`min_tier`) | **Erlaubt** |
| Manueller Override (`/router set <tier>`) | **Erlaubt** (invalidiert dabei Telemetrie bei Modellwechsel) |
| **Downgrade oder gleichrangiger Wechsel** auf anderes `provider/model`, `hasTelemetry == false` (kein Call nach Start/Reset/Compact/Modellwechsel) | **Erlaubt**, falls `allow_on_cold_cache == true`; **gesperrt**, falls `allow_on_cold_cache == false` |
| **Downgrade oder gleichrangiger Wechsel** auf anderes `provider/model`, `cacheWarm == false` | **Erlaubt**, falls `allow_on_cold_cache == true`; **gesperrt**, falls `allow_on_cold_cache == false` |
| **Downgrade oder gleichrangiger Wechsel** auf anderes `provider/model`, `cacheWarm == true` und `lastPromptTokens < downgrade_max_context_tokens` | **Erlaubt** |
| **Downgrade oder gleichrangiger Wechsel** auf anderes `provider/model`, `cacheWarm == true` und `lastPromptTokens >= downgrade_max_context_tokens` | **Gesperrt**: in `onBeforeAgentTurn` überspringen; in `runSwitchModelTier` mit klarer Begründung ablehnen (Hinweis auf `/router set <tier>`; Hinweis auf `/compact` **nur** wenn `allow_on_cold_cache == true`) |

**Tests (`internal/plugins/router/router_test.go`):**
- Alle Zeilen der Entscheidungstabelle sowohl für `onBeforeAgentTurn` als auch für `runSwitchModelTier` (inkl. gleichrangigem Wechsel auf anderes `provider/model`).
- Exakter Grenzfall `lastPromptTokens == 32000` (gesperrt) vs. `31999` (erlaubt).
- Explizites `downgrade_max_context_tokens: 0` sperrt jeden warmen Downgrade mit `lastPromptTokens >= 0` (deaktiviert den Guard nicht).
- Modellwechsel **A → B → A** ohne neuen LLM-Call (sowohl manuell als auch automatisch via `onBeforeAgentTurn`) invalidiert Telemetrie sofort; eine verspätete `llm.complete`-Antwort mit alter `telemetryGen` wird verworfen.
- `allow_on_cold_cache: false` blockiert Downgrade auch nach `chat.new`/`compaction.finish`/`agent.restart`; Fehlermeldung empfiehlt in diesem Fall **nicht** `/compact`.
- Fehlende Config-Keys laden Defaults (`enabled: true`, `32000`, `true`); explizites `enabled: false` deaktiviert den Guard.

---

## Verifikation, Doku & Qualitätsgates

1. Nach jedem Paket: `./scripts/quality-gate.sh --fast`
2. Nach Abschluss aller Pakete: `./scripts/quality-gate.sh` (inkl. Race-Detector & `govulncheck`)
3. Doku nachziehen: `docs/configuration.md` (neue `context.*`, `skills.*`, `router.cache_guard`-Keys) und `docs/user-guide.md`.
4. Echten Benchmark-Lauf durchführen und Ergebnis getrennt (Summe `System prompt + Skills` aus `/context` + Benchmark-Ergebnisse je Task) gegen `docs/benchmarks/agent-token-benchmark.md` ausweisen.
5. Vor Delivery/Merge: Review-Gate über `review_run` / `review_verify` gemäß Projekt-Review-Workflow (`review`-Skill / System-`<review>`-Block).

## Risiken & Gegenmaßnahmen

- **Sofort aktive Defaults könnten bestehende Tests beeinflussen:** Bestehende Tests gezielt auf explizite Config-Werte prüfen; falls nötig, Test-Fixtures anpassen und Abwärtskompatibilität dokumentieren.
- **Git-Aufruf im Faktenanker:** Strikter `2s`-Timeout, begrenzter Writer mit Verwerfen der Restausgabe (2048 Bytes) und sauberem Zeilenschnitt vor Redaktion, `20`-Zeilen-Cap; kein Pipe-Deadlock, kein Fehlerabbruch in Nicht-Git-Verzeichnissen.
- **Verhaltensänderung bei `skills.mode: "compact"`:** Trigger-Wörter am Ende langer Skill-Beschreibungen könnten gekürzt werden → `docs/configuration.md` weist darauf hin und dokumentiert `skills.mode: "full"` als Opt-out.
