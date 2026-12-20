# Agent-Token- & Kosten-Benchmark

- **Zeitpunkt:** 2026-12-20T10:01:00Z
- **Ausführungsmodus:** strikt sequentiell (1 Agent nach dem anderen), frische isolierte Workspaces, 1 Wiederholung(en) je Aufgabe/Agent
- **Aufgaben:**
  1. `log_pipeline`: 40 JSONL-Dateien (4.000 Events) + `config/services.json` auswerten, `report.json` (SLA, p95, Top-3-Endpoints) und `SUMMARY.md` erzeugen
  2. `go_bugfix_feature`: Go-Paket mit 3 Bugs (`currency.go`, `batch.go`, `report.go`) beheben, `ExportCSV` implementieren und `go test -race ./...` bestehen
  3. `repo_audit_refactor`: 12 Python-Services + `shared/validator.py` + 12 JSON-Configs migrieren und `unittest` bestehen

## Gesamtergebnis je Agent

| Agent | Pass | Dauer (s) | Input-Tokens | Cache-Read | Cache-Write | Output-Tokens | Kosten ($) |
|---|---:|---:|---:|---:|---:|---:|---:|
| `s0lite:gemini-oauth/gemini-4-hydrogen` | 3/3 | 65.0 | 91,815 | 48,744 | 0 | 7,851 | 0.1553 |
| `s0lite:gemini-oauth/gemini-4-neon` | 3/3 | 86.7 | 103,425 | 59,404 | 0 | 10,107 | 0.2366 |
| `s0lite:codex/gpt-6.2-sol` | 3/3 | 145.6 | 79,462 | 58,231 | 0 | 5,093 | 0.2362 |

## Aufschlüsselung je Aufgabe (Mittelwerte)

| Aufgabe | Agent | Pass | Dauer (s) | Tools/Turns | Input | Cache-Read | Cache-Write | Output | Kosten ($) |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|
| `log_pipeline` | `s0lite:gemini-oauth/gemini-4-hydrogen` | 1/1 | 20.9 | 4.0 | 30,592 | 15,702 | 0 | 3,420 | 0.0492 |
| `log_pipeline` | `s0lite:gemini-oauth/gemini-4-neon` | 1/1 | 37.4 | 4.0 | 39,968 | 25,259 | 0 | 4,009 | 0.1081 |
| `log_pipeline` | `s0lite:codex/gpt-6.2-sol` | 1/1 | 43.1 | 4.0 | 25,307 | 17,990 | 0 | 1,868 | 0.0369 |
| `go_bugfix_feature` | `s0lite:gemini-oauth/gemini-4-hydrogen` | 1/1 | 24.3 | 6.0 | 45,142 | 26,523 | 0 | 2,649 | 0.0498 |
| `go_bugfix_feature` | `s0lite:gemini-oauth/gemini-4-neon` | 1/1 | 24.8 | 5.0 | 40,546 | 23,145 | 0 | 3,750 | 0.0560 |
| `go_bugfix_feature` | `s0lite:codex/gpt-6.2-sol` | 1/1 | 41.0 | 5.0 | 30,394 | 23,181 | 0 | 1,627 | 0.0353 |
| `repo_audit_refactor` | `s0lite:gemini-oauth/gemini-4-hydrogen` | 1/1 | 19.8 | 2.0 | 16,081 | 6,519 | 0 | 1,782 | 0.0564 |
| `repo_audit_refactor` | `s0lite:gemini-oauth/gemini-4-neon` | 1/1 | 24.6 | 3.0 | 22,911 | 11,000 | 0 | 2,348 | 0.0726 |
| `repo_audit_refactor` | `s0lite:codex/gpt-6.2-sol` | 1/1 | 61.5 | 4.0 | 23,761 | 17,060 | 0 | 1,598 | 0.1640 |

## Fazit (Multi-Model-Vergleich)

- **Alle 3 Modelle (`3/3` Pass):** `gemini-4-hydrogen`, `gemini-4-neon` und `codex/gpt-6.2-sol` lösen alle drei Benchmark-Aufgaben zuverlässig im ersten Durchlauf (`2`–`6` Tool-Calls je Aufgabe).
- **Geschwindigkeit & Kosten:** `gemini-oauth/gemini-4-hydrogen` ist mit `65.0 s` Gesamtlaufzeit und `$0.1553` Gesamtkosten am schnellsten und günstigsten.
- **Token-Sparsamkeit:** `codex/gpt-6.2-sol` benötigt mit `79,462` Input- und `5,093` Output-Tokens die wenigsten Tokens insgesamt (bei höherer Laufzeit von `145.6 s`).
