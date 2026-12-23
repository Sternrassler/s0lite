# ACP Plugin (`s0lite/acp`)

The ACP plugin implements worker/sub-agent routing over an Agent Client Protocol (ACP) interface, allowing `s0lite` to spawn isolated worker processes with clean session environments.

## Architecture

- **Package:** `internal/plugins/acp` (`acp.go`, `router.go`, `worker.go`)
- **Plugin ID:** `s0lite/acp`
- **Isolation:** `BuildWorkerEnv` constructs the worker environment from `cfg.StartedEnv` (or `core.StartedEnv`) while stripping `S0LITE_SESSION` so spawned workers do not inherit or hijack the parent session lock.
- **Working Directory:** Defaults to `cfg.Cwd` when no explicit directory is supplied.

## Usage

- Used internally when `s0lite` delegates work to an isolated ACP worker process.
- Workers run in headless mode using the same binary and project configuration rules as the parent session.

## Setup & Configuration

- **Default State:** Enabled automatically as a bundled plugin.
- **Dependencies:** No external dependencies or extra binaries required.
- **Disabling:** Add `"s0lite/acp"` to `plugins.disabled` in `config.json`.
