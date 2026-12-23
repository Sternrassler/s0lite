# Stats Plugin (`s0lite/stats`)

The Stats plugin collects lightweight, content-free usage counters for plugins, tools, and MCP calls and lets you inspect them on demand via `/stats` or `s0lite stats`.

## Architecture

- **Package:** `internal/plugins/stats` (`stats.go`, `store.go`)
- **Plugin ID:** `s0lite/stats`
- **Storage:** `<S0LITE_HOME>/stats/counters.json` (`0600`, directory `0700`), written atomically (`temp + Sync + Rename`). Separate from chat JSONL sessions.
- **Data Minimization:** Stores only `kind`, `name`, `count`, `errors`, `duration_ms`, and `last_used_at`. Never stores prompts, answers, arguments, secrets, or payloads.
- **Rollup:** Active counts accumulate in `monthly["YYYY-MM"]`. Whenever the year advances, completed prior-year months are automatically rolled up into `yearly["YYYY"]`.
- **Hooks:**
  - `tools.finish` — automatically records built-in and plugin tool calls (`kind: "tool"`).
  - `stats.record` — generic hook accepting `(kind, name, ok, duration)` so plugins and MCP adapters can record `plugin` and `mcp` counters without tight coupling.

## Usage

- **Default (current month):**
  - `/stats` or `s0lite stats`
- **Specific month / year / range:**
  - `/stats 2026-12` — single month
  - `/stats 2025` — full year (from `yearly["2025"]` or summed months)
  - `/stats 2026-10..2026-12` — inclusive month or year range
- **Filters & output:**
  - `--kind plugin|tool|mcp` — filter by category
  - `--json` — machine-readable JSON output
- **Reset:**
  - `/stats reset` or `s0lite stats reset` — clears all stored counters.

## Setup & Configuration

- **Default State:** Enabled (`stats.enabled: true`).
- **Disable collection:** Set `"stats": { "enabled": false }` in `<S0LITE_HOME>/config/.s0lite/config.json`.
- **Disable plugin:** Set `"plugins": { "s0lite/stats": false }` in `<S0LITE_HOME>/config/.s0lite/config.json`.
