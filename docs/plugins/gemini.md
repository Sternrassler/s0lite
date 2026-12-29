# Gemini Provider Plugin (`s0lite/gemini`)

The Gemini plugin provides native support for Google Gemini API, Gemini OAuth PKCE, and Google AI Ultra OAuth (PKCE + DPoP) presets, including thinking/reasoning level configuration.

## Architecture

- **Package:** `internal/plugins/gemini` (`gemini.go`, `oauth.go`, `oauth_flow.go`)
- **Plugin ID:** `s0lite/gemini`
- **Presets:** Registers the standard API preset (`PresetName`: `gemini`), the OAuth preset (`OAuthPresetName`: `gemini-oauth`), and the Google AI Ultra OAuth+DPoP preset (`UltraPresetName`: `google-ai-ultra`).
- **Reasoning:** Maps reasoning settings to `generationConfig/thinkingConfig/thinkingLevel`.
- **Hooks:** Observes `core.config.load` to track active provider configuration and persists Ultra DPoP tokens (`access_token`, `refresh_token`, `dpop_key`, `dpop_nonce`) with `0600` permissions in `<S0LITE_HOME>/auth/google-ai-ultra.json` (or `LocalDir` for `--isolated`).

## Usage

- Select a Gemini API, Gemini OAuth, or Google AI Ultra model via `/provider` and `/model`.
- Use `/reasoning` to adjust the thinking level when supported by the selected Gemini model.

## Setup & Configuration

- **Default State:** Enabled as a bundled plugin.
- **Auth Setup:** Configure your Gemini API key or run the interactive OAuth PKCE flow via `/provider` (requires the configured `GOOGLE_OAUTH_CLIENT_ID` / `GOOGLE_OAUTH_CLIENT_SECRET`, optionally overridden for Ultra via `GOOGLE_AI_ULTRA_CLIENT_ID` / `GOOGLE_AI_ULTRA_CLIENT_SECRET`).
- **Backward Compatibility (`google-ai-ultra`):** The bundled `google-ai-ultra` preset sets `key: ""` and `extras: {"auth": "oauth", "dpop": true}`. Existing configurations that previously defined `providers.google-ai-ultra` without an explicit `key` (relying on the implicit `$GOOGLE_AI_ULTRA_API_KEY` default) must set `"key": "$GOOGLE_AI_ULTRA_API_KEY"` (or `"extras": {"auth": "api-key"}`) to keep using API-key authentication instead of Ultra OAuth.
- **Disabling:** Set `"plugins": { "s0lite/gemini": false }` in `config.json`.
