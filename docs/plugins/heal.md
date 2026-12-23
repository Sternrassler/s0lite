# Heal Plugin (`s0lite/heal`)

The Heal plugin intercepts `llm.complete` calls to recover gracefully from transient or malformed LLM responses.

## Architecture

- **Package:** `internal/plugins/heal` (`heal.go`)
- **Plugin ID:** `s0lite/heal`
- **Hooks:** Registers on `llm.complete` to inspect and heal recoverable completion failures before they abort a turn.

## Usage

- Runs automatically in the background during LLM turns. No slash commands are required.

## Setup & Configuration

- **Default State:** Enabled as a bundled plugin.
- **Disabling:** Add `"s0lite/heal"` to `plugins.disabled` in `config.json`.
