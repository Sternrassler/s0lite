# Kimi Provider Plugin (`s0lite/kimi`)

The Kimi plugin registers the Moonshot AI / Kimi provider preset for use with `s0lite`.

## Architecture

- **Package:** `internal/plugins/kimi`
- **Plugin ID:** `s0lite/kimi`
- **Integration:** Hooks into the core provider preset registry so Kimi models behave identically to other OpenAI-compatible providers in `s0lite`.

## Usage

- Select a Kimi model via `/model` or configure it as the default provider in `config.json`.

## Setup & Configuration

- **Default State:** Enabled as a bundled plugin.
- **Auth Setup:** Provide the Kimi/Moonshot API key in `~/.s0lite/.env` (`0600`) or the process environment.
- **Disabling:** Set `"plugins": { "s0lite/kimi": false }` in `config.json`.
