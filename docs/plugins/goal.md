# Goal Plugin (`s0lite/goal`)

The Goal plugin runs an autonomous multi-turn objective loop via `/goal`, keeping the agent focused on a defined target until completion or interruption.

## Architecture

- **Package:** `internal/plugins/goal` (`goal.go`, `goal_commands.go`)
- **Plugin ID:** `s0lite/goal`
- **Hooks:** Registers lifecycle, tool (`tools.start`), turn, and statusline hooks.
- **Lifecycle:** Managed by `goalExt.Stop()` on shutdown to clean up active goal state.

## Usage

- `/goal <objective>` — starts an autonomous multi-turn run toward the specified objective.
- `/goal` subcommands allow inspecting or stopping the active goal.
- Active goal state is reflected in the statusline.

## Setup & Configuration

- **Default State:** Enabled as a bundled plugin.
- **Disabling:** Add `"s0lite/goal"` to `plugins.disabled` in `config.json`.
