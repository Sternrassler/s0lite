# Gemini Provider Plugin (`s0lite/gemini`)

The Gemini plugin provides native support for Google Gemini API and Gemini OAuth PKCE presets, including thinking/reasoning level configuration.

## Architecture

- **Package:** `internal/plugins/gemini` (`gemini.go`, `oauth.go`, `oauth_flow.go`)
- **Plugin ID:** `s0lite/gemini`
- **Presets:** Registers both the standard API preset (`PresetName`) and the OAuth preset (`OAuthPresetName`).
- **Reasoning:** Maps reasoning settings to `generationConfig/thinkingConfig/thinkingLevel`.
- **Hooks:** Observes `core.config.load` to track active provider configuration.

## Usage

- Select a Gemini API or Gemini OAuth model via `/model`.
- Use `/reasoning` to adjust the thinking level when supported by the selected Gemini model.

## Setup & Configuration

- **Default State:** Enabled as a bundled plugin.
- **Auth Setup:** Configure your Gemini API key or run the interactive OAuth PKCE flow via `/model` (requires the configured OAuth client ID/secret environment variables).
- **Disabling:** Add `"s0lite/gemini"` to `plugins.disabled` in `config.json`.
