# Agent-Token- & Kosten-Benchmark

- **Zeitpunkt:** 2026-12-22T12:28:43Z
- **Ausführungsmodus:** strikt sequentiell (1 Agent nach dem anderen), frische isolierte Workspaces, 1 Wiederholung(en) je Aufgabe/Agent
- **Aufgaben:**
  1. `log_pipeline`: 40 JSONL-Dateien (4.000 Events) + `config/services.json` auswerten, `report.json` (SLA, p95, Top-3-Endpoints) und `SUMMARY.md` erzeugen
  2. `go_bugfix_feature`: Go-Paket mit 3 Bugs (`currency.go`, `batch.go`, `report.go`) beheben, `ExportCSV` implementieren und `go test -race ./...` bestehen
  3. `repo_audit_refactor`: 12 Python-Services + `shared/validator.py` + 12 JSON-Configs migrieren und `unittest` bestehen

## Gesamtergebnis je Agent

| Agent | Pass | Dauer (s) | Input-Tokens | Cache-Read | Cache-Write | Output-Tokens | Kosten ($) |
|---|---:|---:|---:|---:|---:|---:|---:|
| `s0lite-after` | 3/3 | 86.4 | 80,282 | 39,800 | 0 | 8,663 | 0.1655 |

## Aufschlüsselung je Aufgabe (Mittelwerte)

| Aufgabe | Agent | Pass | Dauer (s) | Tools/Turns | Input | Cache-Read | Cache-Write | Output | Kosten ($) |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|
| `log_pipeline` | `s0lite-after` | 1/1 | 20.6 | 4.0 | 31,678 | 16,631 | 0 | 4,017 | 0.0539 |
| `go_bugfix_feature` | `s0lite-after` | 1/1 | 41.3 | 3.0 | 21,305 | 10,330 | 0 | 2,763 | 0.0380 |
| `repo_audit_refactor` | `s0lite-after` | 1/1 | 24.5 | 4.0 | 27,299 | 12,839 | 0 | 1,883 | 0.0736 |
