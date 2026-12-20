# Agent-Token- & Kosten-Benchmark

- **Zeitpunkt:** 2026-12-20T07:41:59Z
- **Ausführungsmodus:** strikt sequentiell (1 Agent nach dem anderen), frische isolierte Workspaces, 2 Wiederholung(en) je Aufgabe/Agent
- **Aufgaben:**
  1. `log_pipeline`: 40 JSONL-Dateien (4.000 Events) + `config/services.json` auswerten, `report.json` (SLA, p95, Top-3-Endpoints) und `SUMMARY.md` erzeugen
  2. `go_bugfix_feature`: Go-Paket mit 3 Bugs (`currency.go`, `batch.go`, `report.go`) beheben, `ExportCSV` implementieren und `go test -race ./...` bestehen
  3. `repo_audit_refactor`: 12 Python-Services + `shared/validator.py` + 12 JSON-Configs migrieren und `unittest` bestehen

## Gesamtergebnis je Agent

| Agent | Pass | Dauer (s) | Input-Tokens | Cache-Read | Cache-Write | Output-Tokens | Kosten ($) |
|---|---:|---:|---:|---:|---:|---:|---:|
| `s0lite-before` | 6/6 | 155.5 | 265,379 | 153,321 | 0 | 17,985 | 0.3799 |
| `s0lite-after` | 6/6 | 143.0 | 261,700 | 153,942 | 0 | 17,298 | 0.3756 |
| `pi` | 6/6 | 219.0 | 97,329 | 114,859 | 0 | 18,019 | — |
| `agy` | 6/6 | 162.9 | 118,827 | 795,677 | 0 | 20,303 | — |
| `codex` | 6/6 | 243.1 | 831,506 | 721,731 | 0 | 7,809 | — |
| `claude` | 6/6 | 119.6 | 46 | 828,184 | 197,861 | 11,123 | 0.9856 |

## Aufschlüsselung je Aufgabe (Mittelwerte)

| Aufgabe | Agent | Pass | Dauer (s) | Tools/Turns | Input | Cache-Read | Cache-Write | Output | Kosten ($) |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|
| `log_pipeline` | `s0lite-before` | 2/2 | 22.2 | 4.5 | 43,820 | 24,574 | 0 | 3,335 | 0.0557 |
| `log_pipeline` | `s0lite-after` | 2/2 | 26.6 | 5.0 | 51,027 | 31,142 | 0 | 4,176 | 0.0635 |
| `log_pipeline` | `pi` | 2/2 | 29.5 | 7.5 | 20,067 | 23,526 | 0 | 3,166 | — |
| `log_pipeline` | `agy` | 2/2 | 25.4 | 1.0 | 15,818 | 126,196 | 0 | 3,388 | — |
| `log_pipeline` | `codex` | 2/2 | 46.3 | 1.0 | 128,270 | 111,368 | 0 | 1,626 | — |
| `log_pipeline` | `claude` | 2/2 | 16.3 | 4.0 | 8 | 144,812 | 31,633 | 1,746 | 0.1585 |
| `go_bugfix_feature` | `s0lite-before` | 2/2 | 27.3 | 6.5 | 62,222 | 38,907 | 0 | 4,124 | 0.0688 |
| `go_bugfix_feature` | `s0lite-after` | 2/2 | 23.3 | 5.5 | 48,132 | 28,631 | 0 | 2,697 | 0.0516 |
| `go_bugfix_feature` | `pi` | 2/2 | 32.6 | 14.0 | 14,370 | 17,046 | 0 | 3,332 | — |
| `go_bugfix_feature` | `agy` | 2/2 | 34.4 | 1.0 | 21,030 | 166,599 | 0 | 4,595 | — |
| `go_bugfix_feature` | `codex` | 2/2 | 36.1 | 1.0 | 129,492 | 112,838 | 0 | 1,024 | — |
| `go_bugfix_feature` | `claude` | 2/2 | 22.6 | 4.0 | 8 | 144,292 | 33,716 | 2,296 | 0.1723 |
| `repo_audit_refactor` | `s0lite-before` | 2/2 | 28.2 | 3.0 | 26,648 | 13,180 | 0 | 1,534 | 0.0654 |
| `repo_audit_refactor` | `s0lite-after` | 2/2 | 21.6 | 3.5 | 31,691 | 17,198 | 0 | 1,776 | 0.0727 |
| `repo_audit_refactor` | `pi` | 2/2 | 47.4 | 59.0 | 14,228 | 16,858 | 0 | 2,512 | — |
| `repo_audit_refactor` | `agy` | 2/2 | 21.6 | 1.0 | 22,566 | 105,044 | 0 | 2,169 | — |
| `repo_audit_refactor` | `codex` | 2/2 | 39.2 | 1.0 | 157,992 | 136,659 | 0 | 1,254 | — |
| `repo_audit_refactor` | `claude` | 2/2 | 20.9 | 3.5 | 7 | 124,988 | 33,582 | 1,520 | 0.1620 |

## Testrahmen & Modelle

- **Skript:** [`scripts/benchmark-agents.py`](../../scripts/benchmark-agents.py) (Rohdaten: [`agent-token-benchmark.json`](agent-token-benchmark.json))
- **Reproduzieren:** `python3 scripts/benchmark-agents.py --reps 2`
- **Modelle:** `s0lite-before`, `s0lite-after`, `pi` und `agy` liefen auf `gemini-oauth/gemini-4-hydrogen`; `codex` und `claude` (`claude-sonnet-5-5`) jeweils auf ihrem konfigurierten Standardmodell.
- **Isolation:** `s0lite`-Läufe erfolgten mit `--isolated` und temporärem `S0LITE_HOME`, `pi` mit `--no-session --no-skills --no-context-files`, `claude` mit `--no-session-persistence`.

## Fazit & Einordnung

1. **System-Prompt-Änderung (`s0lite-before` → `s0lite-after`):** `s0lite-after` war im Gesamtlauf ~8 % schneller (`143,0 s` vs. `155,5 s`) und verbrauchte leicht weniger Input (`-1,4 %`), Output (`-3,8 %`) und Kosten (`0,3756 $` vs. `0,3799 $`). Der Effekt bleibt moderat, weil `s0lite` bereits zuvor auf `fewest round trips` und `bulk data` ausgerichtet war.
2. **Tool-Effizienz (`s0lite` vs. `pi`):** Bei größeren Codebase-Änderungen (`repo_audit_refactor`) brauchte `pi` im Schnitt **59** Einzel-Tool-Calls (`47,4 s`), `s0lite-after` dagegen nur **3,5** Tool-Calls (`21,6 s`). Dafür hat `pi` den kleineren Basis-Input-Sockel (`97k` vs. `262k`) und bleibt bei kurzen Einzelaufgaben sparsamer.
3. **`agy`:** Zeigte den höchsten Output-Verbrauch (`20.303`) und sehr hohen Cache-Read (`795.677`) bei mittlerer Laufzeit (`162,9 s`).
4. **`codex` und `claude`:** `claude` war am schnellsten (`119,6 s`), verursacht durch den ~33k-Prompt-Cache-Write je frischer Session aber die höchsten gemessenen Dollar-Kosten (`0,9856 $`). `codex` erzeugte die wenigsten Output-Tokens (`7.809`), benötigte aber das höchste Input-Volumen (`831.506`, davon `721.731` Cache-Read) und die längste Laufzeit (`243,1 s`).
5. **Nächster Hebel für `s0lite`:** Bei komplexen Aufgaben arbeitet der Tool-Loop bereits sehr sparsam; das größte verbliebene Einsparpotenzial liegt in der Größe des Basis-Input-Sockels (System-Prompt-Sektionen, Skills, Tool-Definitionen).
