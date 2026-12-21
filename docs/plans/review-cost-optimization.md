# Architektur- & Kostenoptimierungsplan: `s0lite/review`

**Status:** Schritte 1–4 umgesetzt; Schritt 5 offen (2026-12-21 geprüft)  
**Leitprinzip:** Maximale Review-Zuverlässigkeit bei minimalen Token- und Quota-Kosten durch kleine, inkrementelle Review-Schritte.

---

## 1. Ausgangslage & gemessene Kostentreiber

Messwerte aus den Review-Runden `r47`–`r59` (`ada8566~1..734665d`):
- ~234 KiB Diff pro Runde, bis zu **918k Prompt-Tokens** in einer einzigen Runde.
- Zweimaliges Überschreiten des `2 MiB`-Read-Budgets (`coverageDeficit: true`).
- Vermeidbare Re-Reviews wegen fehlendem `self_check`-Nachweis im Reviewer-Prompt und fehlendem JSON-Urteil (`kimi/k3`).

Identifizierte Strukturursachen in `/home/ix/vscode/Agents/s0lite/internal/plugins/review`:
1. **Voller Range-Diff bei Re-Reviews (`transport.go`):** Trotz `previous_run_id` wird in jeder Folgerunde erneut der gesamte Diff `base..HEAD` eingebettet.
2. **Kein Verified-Checkpoint-Fortschritt (`plugin.go`, `gate.go`, `git.go`):** Ohne automatischen Vorschlag `letzter_verifizierter_commit..HEAD` wachsen Sammel-Diffs quadratisch ($O(N^2)$).
3. **`self_check` fehlt im Prompt (`transport.go`):** `buildReviewUserPrompt` rendert `self_check` nicht, sodass Reviewer vermeidbare Lücken melden.
4. **Unbegrenzte Default-Reads & Budget-Spitzen (`tools.go`, `config.go`):** `review_read_file` ohne Zeilenbereich liefert bis zu 32 KiB; identische Reads werden nicht dedupliziert; Re-Reviews erhalten dasselbe Budget wie Erstdurchläufe.
5. **Fehlender JSON-Mode bei `Tools == nil` (`transport.go`):** Im finalen Schritt ohne Tools wird kein `response_format: {"type": "json_object"}` gesetzt.
6. **Große Einzeldateien (`delivery_guard.go`: 9.054 Zeilen, `git.go`: 2.156 Zeilen, `plugin.go`: 2.021 Zeilen):** Erhöhen dauerhaft den Kontext- und Lesebedarf.

---

## 2. Umsetzungsplan (kleine, einzeln reviewbare Schritte)

Jeder Schritt durchläuft den vollständigen Flow:  
`Implementierung -> Tests -> ./scripts/quality-gate.sh --fast -> Commit -> Build -> review_run -> Korrektur -> review_verify`.

### Schritt 1: `self_check` im Prompt + JSON-Mode im finalen Schritt
- **Dateien:** `internal/plugins/review/transport.go`, `internal/plugins/review/transport_test.go`
- **Änderungen:**
  - `buildReviewUserPrompt` rendert bei vorhandenem `req.SelfCheck` einen kompakten Block `## Verifikationsnachweis (selfCheck)` (Command, ExitCode, Timestamp).
  - Wenn `builtReq.Tools == nil` (finaler Schritt oder Format-Retry), setzt `RunReview` für OpenAI-kompatible/Kimi-Endpunkte `builtReq.Body["response_format"] = map[string]any{"type": "json_object"}` (sofern nicht bereits gesetzt).
- **Ziel:** Keine vermeidbaren `offen`-Runden wegen fehlendem Gate-Nachweis; kein Format-Retry bei JSON-fähigen Providern.

### Schritt 2: Inkrementelles Delta-Diff bei Re-Reviews
- **Dateien:** `internal/plugins/review/transport.go`, `internal/plugins/review/git.go`, `internal/plugins/review/transport_test.go`
- **Änderungen:**
  - Bei `Round >= 2` und gültigem `prevRec` mit gleichem `BaseSHA` und `prevRec.HeadSHA` als Ancestor von `HEAD`: im Prompt primär den inkrementellen Diff `prevRec.HeadSHA..HEAD` einbetten; für `base..HEAD` nur das kompakte Manifest anzeigen.
  - `previousRecord`-Formatierung auf offene `findings`, `gaps` und betroffene Pfade verdichten.
- **Ziel:** 70–90 % weniger Prompt-Tokens in Re-Review-Runden.

### Schritt 3: Re-Review-Budgets, `review_read_file`-Default-Cap & Read-Deduplizierung
- **Dateien:** `internal/plugins/review/tools.go`, `internal/plugins/review/transport.go`, `internal/plugins/review/config.go`, zugehörige Tests
- **Änderungen:**
  - `review_read_file` ohne explizites `start_line`/`end_line` auf 200 Zeilen cappen (mit Hinweis auf `start_line`/`end_line` für weitere Bereiche).
  - Identische `(path, start_line, end_line)`-Reads innerhalb eines Review-Laufs deduplizieren (kurzer Verweis statt erneuter Ausgabe).
  - Engeres Default-Budget für `Round >= 2` (z. B. `6 Steps / 8 ToolCalls / 512 KiB Read`).
- **Ziel:** Keine 2-MiB-Budget-Abbrüche (`coverageDeficit`) mehr.

### Schritt 4: Verified-Checkpoint-Vorschlag & Scope-Größenwarnung
- **Dateien:** `internal/plugins/review/plugin.go`, `internal/plugins/review/git.go`, zugehörige Tests
- **Änderungen:**
  - `review_scope` merkt sich bzw. ermittelt den letzten per `review_verify` bestandenen `HeadSHA` des Tasks und schlägt `lastVerified..HEAD` als nächsten Commit-Range vor.
  - Warnhinweis in `review_scope`, wenn ein Diff > 48 KiB oder > 8 Dateien umfasst.
- **Ziel:** Reviews standardmäßig in kleinen Schritten halten.

### Schritt 5 (Folgeschritt): Gestaffeltes Reasoning-Routing & Zerlegung von `delivery_guard.go`
- **Änderungen:**
  - Leichteres Reasoning/Modell für kleine Re-Reviews; `high` nur für Stage-2/3-Erstläufe und `criticalGlobs`.
  - Schrittweises Aufteilen von `delivery_guard.go` (9.054 Zeilen) in kohärente Module.
