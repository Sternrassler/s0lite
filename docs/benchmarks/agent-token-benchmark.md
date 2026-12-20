# Agent Token & Cost Benchmark

- **Timestamp:** 2026-12-20T07:41:59Z
- **Execution mode:** strictly sequential (one agent after another), fresh isolated workspaces, 2 repetition(s) per task/agent
- **Tasks:**
  1. `log_pipeline`: aggregate 40 JSONL files (4,000 events) + `config/services.json`, generate `report.json` (SLA, p95, top 3 endpoints) and `SUMMARY.md`
  2. `go_bugfix_feature`: fix 3 bugs in a Go package (`currency.go`, `batch.go`, `report.go`), implement `ExportCSV`, and pass `go test -race ./...`
  3. `repo_audit_refactor`: migrate 12 Python services + `shared/validator.py` + 12 JSON configs and pass `unittest`

## Overall Results by Agent

| Agent | Pass | Duration (s) | Input Tokens | Cache Read | Cache Write | Output Tokens | Cost ($) |
|---|---:|---:|---:|---:|---:|---:|---:|
| `s0lite-before` | 6/6 | 155.5 | 265,379 | 153,321 | 0 | 17,985 | 0.3799 |
| `s0lite-after` | 6/6 | 143.0 | 261,700 | 153,942 | 0 | 17,298 | 0.3756 |
| `pi` | 6/6 | 219.0 | 97,329 | 114,859 | 0 | 18,019 | — |
| `agy` | 6/6 | 162.9 | 118,827 | 795,677 | 0 | 20,303 | — |
| `codex` | 6/6 | 243.1 | 831,506 | 721,731 | 0 | 7,809 | — |
| `claude` | 6/6 | 119.6 | 46 | 828,184 | 197,861 | 11,123 | 0.9856 |

## Breakdown by Task (Averages)

| Task | Agent | Pass | Duration (s) | Tools/Turns | Input | Cache Read | Cache Write | Output | Cost ($) |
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

## Test Setup & Models

- **Script:** [`scripts/benchmark-agents.py`](../../scripts/benchmark-agents.py) (raw data: [`agent-token-benchmark.json`](agent-token-benchmark.json))
- **Reproduce:** `python3 scripts/benchmark-agents.py --reps 2`
- **Models:** `s0lite-before`, `s0lite-after`, `pi`, and `agy` ran on `gemini-oauth/gemini-4-hydrogen`; `codex` and `claude` (`claude-sonnet-5-5`) ran on their configured default models.
- **Isolation:** `s0lite` runs used `--isolated` and a temporary `S0LITE_HOME`, `pi` used `--no-session --no-skills --no-context-files`, `claude` used `--no-session-persistence`.

## Summary & Takeaways

1. **System prompt change (`s0lite-before` → `s0lite-after`):** `s0lite-after` was ~8% faster overall (`143.0 s` vs. `155.5 s`) and used slightly fewer input tokens (`-1.4%`), output tokens (`-3.8%`), and cost (`$0.3756` vs. `$0.3799`). The delta stays moderate because `s0lite` was already tuned for `fewest round trips` and `bulk data`.
2. **Tool efficiency (`s0lite` vs. `pi`):** On larger codebase edits (`repo_audit_refactor`), `pi` averaged **59** individual tool calls (`47.4 s`), whereas `s0lite-after` needed only **3.5** tool calls (`21.6 s`). Conversely, `pi` has a smaller base input footprint (`97k` vs. `262k`) and remains leaner on short single-shot tasks.
3. **`agy`:** Produced the highest output volume (`20,303`) and very high cache reads (`795,677`) at moderate runtime (`162.9 s`).
4. **`codex` and `claude`:** `claude` was fastest (`119.6 s`) but incurred the highest measured dollar cost (`$0.9856`) due to ~33k prompt cache writes per fresh session. `codex` emitted the fewest output tokens (`7,809`) but required the highest input volume (`831,506`, including `721,731` cache reads) and longest runtime (`243.1 s`).
5. **Next lever for `s0lite`:** The tool loop is already highly efficient on complex tasks; the largest remaining savings potential is the base input footprint (system prompt sections, skills, tool definitions).
