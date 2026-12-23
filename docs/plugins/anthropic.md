# Anthropic Provider Plugin (`s0lite/anthropic`)

The Anthropic plugin provides native support for the Anthropic Messages API, including streaming responses, API key authentication, and OAuth PKCE login.

## Architecture

- **Package:** `internal/plugins/anthropic` (`anthropic.go`, `anthropic_stream.go`, `oauth.go`, `oauth_flow.go`)
- **Plugin ID:** `s0lite/anthropic`
- **Auth Modes:** Supports both API key authentication (`$ANTHROPIC_API_KEY` or configured env var) and OAuth PKCE login flows with token storage in `~/.s0lite/.env`.
- **Streaming:** Dedicated SSE stream parser handling content blocks and tool-use events.

## Usage

- Select an Anthropic model via `/model` or configure Anthropic as the default provider in `config.json`.
- When choosing the provider interactively, the plugin offers API key entry or OAuth PKCE login depending on configured credentials.

## Setup & Configuration

- **Default State:** Enabled as a bundled plugin.
- **Environment Variables:**
  - `ANTHROPIC_API_KEY` — API key for direct Messages API access.
  - OAuth PKCE uses the plugin's `EnvClientID` and OAuth token keys in `~/.s0lite/.env` (`0600`).
- **Disabling:** Add `"s0lite/anthropic"` to `plugins.disabled` in `config.json`.
