# Gemini Provider Plugin (`s0lite/gemini`)

The Gemini plugin provides native support for Google Gemini API, Gemini OAuth PKCE, and Google AI Ultra OAuth (PKCE + DPoP) presets, including thinking/reasoning level configuration.

## Architecture

- **Package:** `internal/plugins/gemini` (`gemini.go`, `interactions.go`, `oauth.go`, `oauth_flow.go`)
- **Plugin ID:** `s0lite/gemini`
- **Presets & API Modes:** Registers the standard API preset (`PresetName`: `gemini`, API `"gemini"` -> `models/<model>:streamGenerateContent?alt=sse`), the OAuth preset (`OAuthPresetName`: `gemini-oauth`, API `"gemini"`), and the Google AI Ultra OAuth+DPoP preset (`UltraPresetName`: `google-ai-ultra`, API `"google-interactions"` -> `POST <baseUrl>/interactions:createPerUserQuota` with `store: false` and `Authorization: Bearer <access_token>` without `DPoP` header).
- **Reasoning:** Maps reasoning settings to `generationConfig/thinkingConfig/thinkingLevel` (for `"gemini"`) and normalizes them to `generation_config.thinking_level` with `generation_config.thinking_summaries: "auto"` (for `"google-interactions"`, unless `thinking_level` is `none`/`off` or `includeThoughts: false`).
- **Hooks:** Observes `core.config.load` to track active provider configuration and persists Ultra DPoP tokens (`access_token`, `refresh_token`, `dpop_key`, `dpop_nonce`) with `0600` permissions in `<S0LITE_HOME>/auth/google-ai-ultra.json` (or `LocalDir` for `--isolated`).

## Usage

- Select a Gemini API, Gemini OAuth, or Google AI Ultra model via `/provider` and `/model`.
- Use `/reasoning` to adjust the thinking level when supported by the selected Gemini model.

## Setup & Configuration

- **Default State:** Enabled as a bundled plugin.
- **Auth Setup:** Configure your Gemini API key or run the interactive OAuth PKCE flow via `/provider` (requires the configured `GOOGLE_OAUTH_CLIENT_ID` / `GOOGLE_OAUTH_CLIENT_SECRET`, optionally overridden for Ultra via `GOOGLE_AI_ULTRA_CLIENT_ID` / `GOOGLE_AI_ULTRA_CLIENT_SECRET`).
- **Backward Compatibility (`google-ai-ultra`):** The bundled `google-ai-ultra` preset sets `key: ""` and `extras: {"auth": "oauth", "dpop": true}`. Existing configurations that previously defined `providers.google-ai-ultra` without an explicit `key` (relying on the implicit `$GOOGLE_AI_ULTRA_API_KEY` default) must set `"key": "$GOOGLE_AI_ULTRA_API_KEY"` (or `"extras": {"auth": "api-key"}`) to keep using API-key authentication instead of Ultra OAuth.
- **Disabling:** Set `"plugins": { "s0lite/gemini": false }` in `config.json`.
