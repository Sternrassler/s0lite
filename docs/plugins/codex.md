# Codex Provider Plugin (`s0lite/codex`)

The Codex plugin provides support for OpenAI Codex / ChatGPT subscription-backed models, including tool calling and rate-limit telemetry.

## Architecture

- **Package:** `internal/plugins/codex` (`codex.go`, `codex_complete.go`, `codex_ratelimits.go`, `auth.go`)
- **Plugin ID:** `s0lite/codex`
- **Hooks:** Subscribes to `core.config.load` to observe active configuration changes.
- **Auth Context:** Computes an `AuthContextHash` to detect credential changes across turns and supports token refresh.
- **Telemetry:** Parses and exposes rate-limit headers via `codex_ratelimits.go`.

## Usage

- Select a Codex model via `/model` or set the provider preset in `config.json`.
- Supports reasoning configuration and structured tool calling.

## Setup & Configuration

- **Default State:** Enabled as a bundled plugin.
- **Environment Variables (stored in `~/.s0lite/.env`, `0600`):**
  - `CODEX_ACCESS_TOKEN`
  - `CODEX_REFRESH_TOKEN`
- **Disabling:** Set `"plugins": { "s0lite/codex": false }` in `config.json`.
