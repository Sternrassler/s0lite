# Agent-Token- & Kosten-Benchmark

- **Zeitpunkt:** 2026-12-22T12:34:59Z
- **Ausführungsmodus:** strikt sequentiell (1 Agent nach dem anderen), frische isolierte Workspaces, 1 Wiederholung(en) je Aufgabe/Agent
- **Aufgaben:**
  1. `log_pipeline`: 40 JSONL-Dateien (4.000 Events) + `config/services.json` auswerten, `report.json` (SLA, p95, Top-3-Endpoints) und `SUMMARY.md` erzeugen
  2. `go_bugfix_feature`: Go-Paket mit 3 Bugs (`currency.go`, `batch.go`, `report.go`) beheben, `ExportCSV` implementieren und `go test -race ./...` bestehen
  3. `repo_audit_refactor`: 12 Python-Services + `shared/validator.py` + 12 JSON-Configs migrieren und `unittest` bestehen

## Gesamtergebnis je Agent

| Agent | Pass | Dauer (s) | Input-Tokens | Cache-Read | Cache-Write | Output-Tokens | Kosten ($) |
|---|---:|---:|---:|---:|---:|---:|---:|
| `s0lite-before` | 3/3 | 123.5 | 106,821 | 61,323 | 0 | 11,361 | 0.2002 |
| `s0lite-after` | 3/3 | 117.3 | 114,707 | 62,287 | 0 | 10,259 | 0.2027 |

## Aufschlüsselung je Aufgabe (Mittelwerte)

| Aufgabe | Agent | Pass | Dauer (s) | Tools/Turns | Input | Cache-Read | Cache-Write | Output | Kosten ($) |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|
| `log_pipeline` | `s0lite-before` | 1/1 | 44.2 | 5.0 | 50,003 | 31,673 | 0 | 5,844 | 0.0737 |
| `log_pipeline` | `s0lite-after` | 1/1 | 42.0 | 5.0 | 43,008 | 25,514 | 0 | 4,852 | 0.0645 |
| `go_bugfix_feature` | `s0lite-before` | 1/1 | 39.1 | 3.0 | 24,407 | 12,208 | 0 | 3,064 | 0.0422 |
| `go_bugfix_feature` | `s0lite-after` | 1/1 | 28.6 | 6.0 | 42,928 | 23,971 | 0 | 3,073 | 0.0533 |
| `repo_audit_refactor` | `s0lite-before` | 1/1 | 40.1 | 4.0 | 32,411 | 17,442 | 0 | 2,453 | 0.0843 |
| `repo_audit_refactor` | `s0lite-after` | 1/1 | 46.7 | 4.0 | 28,771 | 12,802 | 0 | 2,334 | 0.0848 |
