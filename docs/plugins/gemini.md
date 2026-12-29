# Gemini Provider Plugin (`s0lite/gemini`)

The Gemini plugin provides native support for Google Gemini API (`gemini` / `streamGenerateContent`), Gemini OAuth PKCE (`gemini-oauth`), and Google AI Ultra OAuth (PKCE + DPoP) via the Google Interactions API (`google-interactions` / `interactions:createPerUserQuota`), including thinking/reasoning level configuration.

## Architecture

- **Package:** `internal/plugins/gemini` (`gemini.go`, `interactions.go`, `oauth.go`, `oauth_flow.go`)
- **Plugin ID:** `s0lite/gemini`
- **Presets:** Registers the standard API preset (`PresetName`: `gemini`, `api: "gemini"`), the OAuth preset (`OAuthPresetName`: `gemini-oauth`, `api: "gemini"`), and the Google AI Ultra OAuth+DPoP preset (`UltraPresetName`: `google-ai-ultra`, `api: "google-interactions"` / `InteractionsAPI`).
- **Interactions API (`google-interactions`):** Sends `POST <baseUrl>/interactions:createPerUserQuota` with `store: false`, `stream: true`, `Authorization: Bearer <access_token>` (without `DPoP` or `x-goog-api-key` headers in Ultra OAuth mode), typed input steps (`user_input`, `thought`, `model_output`, `function_call`, `function_result`), and SSE streaming (`step.start`, `step.delta`, `step.stop`, `interaction.completed`).
- **Reasoning:** Maps reasoning settings from `generationConfig/thinkingConfig/thinkingLevel` (and normalizes them to `generation_config.thinking_level` in `google-interactions`).
- **Hooks:** Registers `core.config.load`, `llm.auth`, `llm.auth_ready`, `llm.models`, `llm.api` (for both `"gemini"` and `"google-interactions"`), and `model.choose_provider`; persists Ultra DPoP tokens (`access_token`, `refresh_token`, `dpop_key`, `dpop_nonce`) with `0600` permissions in `<S0LITE_HOME>/auth/google-ai-ultra.json` (or `LocalDir` for `--isolated`).

## Usage

- Select a Gemini API, Gemini OAuth, or Google AI Ultra model via `/provider` and `/model`.
- Use `/reasoning` to adjust the thinking level when supported by the selected Gemini model.

## Setup & Configuration

- **Default State:** Enabled as a bundled plugin.
- **Auth Setup:** Configure your Gemini API key or run the interactive OAuth PKCE flow via `/provider` (requires the configured `GOOGLE_OAUTH_CLIENT_ID` / `GOOGLE_OAUTH_CLIENT_SECRET`, optionally overridden for Ultra via `GOOGLE_AI_ULTRA_CLIENT_ID` / `GOOGLE_AI_ULTRA_CLIENT_SECRET`).
- **Backward Compatibility (`google-ai-ultra`):** The bundled `google-ai-ultra` preset sets `api: "google-interactions"`, `key: ""`, and `extras: {"auth": "oauth", "dpop": true}`. Existing configurations that override `providers.google-ai-ultra` with `"api": "gemini"` or a custom API key (`"key": "$GOOGLE_AI_ULTRA_API_KEY"`) keep using API-key authentication and the `gemini` (`streamGenerateContent`) path unless `"api": "google-interactions"` is explicitly configured.
- **Disabling:** Set `"plugins": { "s0lite/gemini": false }` in `config.json`.
