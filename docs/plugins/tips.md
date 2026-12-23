# Tips Plugin (`s0lite/tips`)

The Tips plugin displays contextual usage tips loaded from configuration roots, active plugin folders, and embedded `assets/tips.txt`.

## Architecture

- **Package:** `internal/plugins/tips` (`tips.go`)
- **Plugin ID:** `s0lite/tips`
- **Hooks:** Registers on `progress.rows` to display tips while waiting for LLM/tool execution.
- **Source Resolution:** Merges `tips.txt` from local config roots, `core.Roots` (nearest first), plugin folders, and embedded `assets/tips.txt`.

## Usage

- `/tips` — displays tips on demand.
- Tips also appear automatically in progress rows during interactive sessions.

## Setup & Configuration

- **Default State:** Enabled as a bundled plugin.
- **Customization:** Add or override `tips.txt` inside `.s0lite/` or `~/.s0lite/`.
- **Disabling:** Add `"s0lite/tips"` to `plugins.disabled` in `config.json`.
