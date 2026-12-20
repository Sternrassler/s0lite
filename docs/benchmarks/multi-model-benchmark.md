# Agent-Token- & Kosten-Benchmark

- **Zeitpunkt:** 2026-12-20T10:49:11Z
- **Ausführungsmodus:** strikt sequentiell (1 Agent nach dem anderen), frische isolierte Workspaces, 1 Wiederholung(en) je Aufgabe/Agent
- **Aufgaben:**
  1. `log_pipeline`: 40 JSONL-Dateien (4.000 Events) + `config/services.json` auswerten, `report.json` (SLA, p95, Top-3-Endpoints) und `SUMMARY.md` erzeugen
  2. `go_bugfix_feature`: Go-Paket mit 3 Bugs (`currency.go`, `batch.go`, `report.go`) beheben, `ExportCSV` implementieren und `go test -race ./...` bestehen
  3. `repo_audit_refactor`: 12 Python-Services + `shared/validator.py` + 12 JSON-Configs migrieren und `unittest` bestehen

## Gesamtergebnis je Agent

| Agent | Pass | Dauer (s) | Input-Tokens | Cache-Read | Cache-Write | Output-Tokens | Kosten ($) |
|---|---:|---:|---:|---:|---:|---:|---:|
| `s0lite:gemini-oauth/gemini-4-hydrogen` | 3/3 | 69.5 | 99,724 | 55,842 | 0 | 8,200 | 0.1620 |
| `s0lite:gemini-oauth/gemini-4-neon` | 3/3 | 86.1 | 104,760 | 56,819 | 0 | 9,450 | 0.2422 |
| `s0lite:codex/gpt-6.2-sol` | 3/3 | 145.5 | 86,990 | 64,955 | 0 | 5,693 | 0.2568 |
| `pi:google-ai-ultra/gemini-4-hydrogen` | 3/3 | 85.3 | 51,936 | 65,401 | 0 | 9,269 | — |
| `pi:google-ai-ultra/gemini-4-neon` | 3/3 | 192.3 | 57,229 | 78,353 | 0 | 11,205 | — |
| `pi:openai/gpt-6.2-sol` | 1/3 | 72.3 | 60 | 199,952 | 81,365 | 3,580 | — |
| `agy:gemini-4-hydrogen` | 3/3 | 90.4 | 44,263 | 345,521 | 0 | 10,119 | — |
| `agy:gemini-4-neon` | 3/3 | 229.4 | 101,764 | 531,923 | 0 | 19,681 | — |
| `codex:gpt-6.2-sol` | 3/3 | 137.8 | 523,547 | 461,151 | 0 | 4,599 | — |
| `claude:haiku` | 3/3 | 88.1 | 26 | 511,319 | 113,339 | 14,678 | 0.0351 |
| `claude:sonnet` | 3/3 | 57.6 | 22 | 395,427 | 100,191 | 5,245 | 0.4928 |
| `claude:opus` | 3/3 | 163.9 | 30 | 596,676 | 112,950 | 12,250 | 1.7601 |

## Aufschlüsselung je Aufgabe (Mittelwerte)

| Aufgabe | Agent | Pass | Dauer (s) | Tools/Turns | Input | Cache-Read | Cache-Write | Output | Kosten ($) |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|
| `log_pipeline` | `s0lite:gemini-oauth/gemini-4-hydrogen` | 1/1 | 18.7 | 4.0 | 32,732 | 18,226 | 0 | 3,684 | 0.0508 |
| `log_pipeline` | `s0lite:gemini-oauth/gemini-4-neon` | 1/1 | 45.4 | 5.0 | 44,993 | 27,516 | 0 | 5,129 | 0.1335 |
| `log_pipeline` | `s0lite:codex/gpt-6.2-sol` | 1/1 | 58.2 | 5.0 | 31,950 | 24,355 | 0 | 2,494 | 0.0450 |
| `log_pipeline` | `pi:google-ai-ultra/gemini-4-hydrogen` | 1/1 | 25.5 | 8.0 | 20,989 | 30,243 | 0 | 3,679 | — |
| `log_pipeline` | `pi:google-ai-ultra/gemini-4-neon` | 1/1 | 113.4 | 8.0 | 22,288 | 31,467 | 0 | 5,024 | — |
| `log_pipeline` | `pi:openai/gpt-6.2-sol` | 1/1 | 32.3 | 17.0 | 24 | 75,110 | 17,640 | 2,004 | — |
| `log_pipeline` | `agy:gemini-4-hydrogen` | 1/1 | 29.3 | 1.0 | 12,707 | 102,396 | 0 | 3,534 | — |
| `log_pipeline` | `agy:gemini-4-neon` | 1/1 | 85.5 | 1.0 | 25,616 | 219,873 | 0 | 7,665 | — |
| `log_pipeline` | `codex:gpt-6.2-sol` | 1/1 | 48.8 | 1.0 | 155,308 | 137,217 | 0 | 1,753 | — |
| `log_pipeline` | `claude:haiku` | 1/1 | 22.1 | 4.0 | 8 | 149,913 | 34,653 | 3,562 | 0.0102 |
| `log_pipeline` | `claude:sonnet` | 1/1 | 19.5 | 4.0 | 8 | 145,437 | 33,070 | 1,876 | 0.1656 |
| `log_pipeline` | `claude:opus` | 1/1 | 68.2 | 5.0 | 12 | 242,089 | 36,707 | 3,465 | 0.9035 |
| `go_bugfix_feature` | `s0lite:gemini-oauth/gemini-4-hydrogen` | 1/1 | 26.8 | 7.0 | 44,751 | 27,289 | 0 | 2,931 | 0.0502 |
| `go_bugfix_feature` | `s0lite:gemini-oauth/gemini-4-neon` | 1/1 | 22.7 | 6.0 | 44,252 | 24,091 | 0 | 2,648 | 0.0519 |
| `go_bugfix_feature` | `s0lite:codex/gpt-6.2-sol` | 1/1 | 38.6 | 4.0 | 24,547 | 17,526 | 0 | 1,575 | 0.0333 |
| `go_bugfix_feature` | `pi:google-ai-ultra/gemini-4-hydrogen` | 1/1 | 23.5 | 13.0 | 14,381 | 13,091 | 0 | 3,497 | — |
| `go_bugfix_feature` | `pi:google-ai-ultra/gemini-4-neon` | 1/1 | 51.5 | 16.0 | 18,777 | 26,821 | 0 | 4,124 | — |
| `go_bugfix_feature` | `pi:openai/gpt-6.2-sol` | 0/1 | 8.9 | 2.0 | 9 | 6,088 | 3,258 | 189 | — |
| `go_bugfix_feature` | `agy:gemini-4-hydrogen` | 1/1 | 36.1 | 1.0 | 14,984 | 123,510 | 0 | 4,305 | — |
| `go_bugfix_feature` | `agy:gemini-4-neon` | 1/1 | 92.3 | 1.0 | 41,211 | 183,500 | 0 | 8,246 | — |
| `go_bugfix_feature` | `codex:gpt-6.2-sol` | 1/1 | 58.1 | 1.0 | 234,498 | 210,118 | 0 | 1,843 | — |
| `go_bugfix_feature` | `claude:haiku` | 1/1 | 36.3 | 4.0 | 8 | 158,558 | 39,406 | 6,063 | 0.0125 |
| `go_bugfix_feature` | `claude:sonnet` | 1/1 | 20.7 | 3.0 | 6 | 101,486 | 33,489 | 1,856 | 0.1627 |
| `go_bugfix_feature` | `claude:opus` | 1/1 | 58.5 | 4.0 | 8 | 150,776 | 37,421 | 5,670 | 0.4430 |
| `repo_audit_refactor` | `s0lite:gemini-oauth/gemini-4-hydrogen` | 1/1 | 24.0 | 3.0 | 22,241 | 10,327 | 0 | 1,585 | 0.0611 |
| `repo_audit_refactor` | `s0lite:gemini-oauth/gemini-4-neon` | 1/1 | 18.0 | 2.0 | 15,515 | 5,212 | 0 | 1,673 | 0.0568 |
| `repo_audit_refactor` | `s0lite:codex/gpt-6.2-sol` | 1/1 | 48.6 | 5.0 | 30,493 | 23,074 | 0 | 1,624 | 0.1785 |
| `repo_audit_refactor` | `pi:google-ai-ultra/gemini-4-hydrogen` | 1/1 | 36.3 | 56.0 | 16,566 | 22,067 | 0 | 2,093 | — |
| `repo_audit_refactor` | `pi:google-ai-ultra/gemini-4-neon` | 1/1 | 27.4 | 56.0 | 16,164 | 20,065 | 0 | 2,057 | — |
| `repo_audit_refactor` | `pi:openai/gpt-6.2-sol` | 0/1 | 31.1 | 24.0 | 27 | 118,754 | 60,467 | 1,387 | — |
| `repo_audit_refactor` | `agy:gemini-4-hydrogen` | 1/1 | 25.0 | 1.0 | 16,572 | 119,615 | 0 | 2,280 | — |
| `repo_audit_refactor` | `agy:gemini-4-neon` | 1/1 | 51.6 | 1.0 | 34,937 | 128,550 | 0 | 3,770 | — |
| `repo_audit_refactor` | `codex:gpt-6.2-sol` | 1/1 | 30.9 | 1.0 | 133,741 | 113,816 | 0 | 1,003 | — |
| `repo_audit_refactor` | `claude:haiku` | 1/1 | 29.8 | 5.0 | 10 | 202,848 | 39,280 | 5,053 | 0.0124 |
| `repo_audit_refactor` | `claude:sonnet` | 1/1 | 17.4 | 4.0 | 8 | 148,504 | 33,632 | 1,513 | 0.1645 |
| `repo_audit_refactor` | `claude:opus` | 1/1 | 37.2 | 6.0 | 10 | 203,811 | 38,822 | 3,115 | 0.4137 |

## Fazit (Multi-Agent- & Multi-Model-Vergleich)

- **Modell-für-Modell-Vergleich (gleiches Modell über verschiedene Agenten):**
  - **`gemini-4-hydrogen`:** `s0lite` (`69.5 s`, `99,724` Input, `8,200` Output) ist schneller als `pi` (`85.3 s`) und `agy` (`90.4 s`). `agy` hat die niedrigsten ungecachten Input-Tokens (`44,263`), erzeugt jedoch sehr hohe Cache-Read-Werte (`345,521`); beim gesamten Input-Volumen (Input + Cache-Read) liegt `pi` (`51,936 + 65,401 = 117,337`) vor `s0lite` (`99,724 + 55,842 = 155,566`) und `agy` (`389,784`), benötigt dafür aber deutlich mehr Einzel-Tool-Calls (bis zu `56` bei `repo_audit_refactor` vs. `3` bei `s0lite`).
  - **`gemini-4-neon`:** `s0lite` (`86.1 s`, `3/3`) ist mehr als doppelt so schnell wie `pi` (`192.3 s`, `3/3`) und `agy` (`229.4 s`, `3/3`), bei deutlich geringerem Output-Volumen als `agy` (`9,450` vs. `19,681`).
  - **`gpt-6.2-sol`:** `s0lite` (`145.5 s`, `3/3`) und `codex` (`137.8 s`, `3/3`) lösen alle 3 Aufgaben; `s0lite` benötigt dabei weniger als ein Fünftel des Input-Volumens von `codex` (`86,990` vs. `523,547`). `pi:openai/gpt-6.2-sol` scheiterte in diesem Lauf an 2 von 3 Aufgaben (`1/3`).
- **`claude` (5.5-Modellfamilie):** Alle drei Varianten (`haiku`, `sonnet`, `opus`) bestehen `3/3`. `claude:sonnet` ist mit `57.6 s` der schnellste Agent insgesamt; `claude:haiku` ist mit `$0.0351` am günstigsten, `claude:opus` mit `$1.7601` am teuersten (alle drei schreiben ~`100k–113k` Prompt-Cache-Tokens über die 3 frischen Sessions).
