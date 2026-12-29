# ACP Plugin (`s0lite/acp`)

The ACP plugin exposes `s0lite` as an **Agent Client Protocol (ACP) v1 JSON-RPC server** over non-interactive stdin/stdout pipes (`s0lite acp` and `s0lite acp worker`). It allows external clients (such as editors/IDEs or custom orchestrators) to drive `s0lite` sessions programmatically instead of using the interactive terminal UI.

## Architecture

- **Package:** `internal/plugins/acp` (`acp.go`, `router.go`, `worker.go`)
- **Plugin ID:** `s0lite/acp`
- **Transport:** Non-interactive JSON-RPC over stdin/stdout pipes; rejects TTY stdin/stdout explicitly.
- **Router / Worker Split:** `s0lite acp` runs the router process and spawns isolated `s0lite acp worker` processes per session.
- **Environment Isolation:** `BuildWorkerEnv` constructs the worker environment from `cfg.StartedEnv` (or `core.StartedEnvSnapshot()`) while stripping `S0LITE_SESSION` so spawned workers do not inherit or hijack the parent session lock.
- **Working Directory:** Defaults to `cfg.Cwd` when no explicit directory is supplied.
- **Hooks:** Registers worker hooks on `chat.change`, `progress.begin`, `session.receive`, `agent.stream`, `tools.start`, and `tools.finish`.

## Usage

- **CLI Command:**
  - `s0lite acp` — starts the ACP v1 JSON-RPC router server over stdin/stdout pipes.
  - `s0lite acp worker` — starts an individual worker process (normally spawned by the router).
- In interactive terminal sessions, `s0lite/acp` is not invoked directly.

## Setup & Configuration

- **Default State:** Enabled automatically as a bundled plugin (part of `a0lite` parity).
- **Dependencies:** No external dependencies or extra binaries required.
- **Disabling:** Set `"plugins": { "s0lite/acp": false }` in `<S0LITE_HOME>/config/.s0lite/config.json`.
