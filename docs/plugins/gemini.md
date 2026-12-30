# Gemini Provider Plugin (`s0lite/gemini`)

The Gemini plugin provides native support for Google Gemini API, Gemini OAuth PKCE, and Google AI Ultra OAuth (PKCE + DPoP) presets, including thinking/reasoning level configuration.

## Architecture

- **Package:** `internal/plugins/gemini` (`gemini.go`, `oauth.go`, `oauth_flow.go`)
- **Plugin ID:** `s0lite/gemini`
- **Presets:** Registers the standard API preset (`PresetName`: `gemini`), the OAuth preset (`OAuthPresetName`: `gemini-oauth`), and the Google AI Ultra OAuth+DPoP preset (`UltraPresetName`: `google-ai-ultra`).
- **Reasoning:** Maps reasoning settings to `generationConfig/thinkingConfig/thinkingLevel`.
- **Hooks:** Observes `core.config.load` to track active provider configuration and persists Ultra DPoP tokens (`access_token`, `refresh_token`, `dpop_key`, `dpop_nonce`) with `0600` permissions in `<S0LITE_HOME>/auth/google-ai-ultra.json` (or `LocalDir` for `--isolated`).

## Usage

- Select `gemini` via `/provider` to choose between three authentication modes in the `"Gemini Auth"` dialog (without a blocking pre-prompt for the API key):
  - **API-Key (`$GEMINI_API_KEY`):** Stores `$GEMINI_API_KEY` in `.env` and restores `api: "gemini"`, `extras.auth: "api-key"`, `extras.dpop: false` on `providers.gemini`.
  - **Standard-Google-OAuth:** Runs an OAuth 2.0 PKCE loopback login, stores tokens in `.env`, and sets `api: "gemini"`, `extras.auth: "oauth"`, `extras.dpop: false` on `providers.gemini`.
  - **Google AI Ultra Subscription:** Runs an OAuth 2.0 PKCE + DPoP + OIDC ID-Token loopback login, stores the `TokenSet` (`0600`) in `<S0LITE_HOME>/auth/google-ai-ultra.json`, and sets `api: "google-interactions"`, `extras.auth: "oauth"`, `extras.dpop: true` on `providers.gemini`.
- Direct presets `gemini-oauth` and `google-ai-ultra` remain available via `/provider` and `/provider <name>`.
- Use `/reasoning` to adjust the thinking level when supported by the selected Gemini model.

## Setup & Configuration

- **Default State:** Enabled as a bundled plugin.
- **Auth Setup:** Configure your Gemini API key (`GEMINI_API_KEY`) or run the interactive OAuth PKCE flow via `/provider`. Standard Google OAuth and Google AI Ultra require `GOOGLE_OAUTH_CLIENT_ID` and `GOOGLE_OAUTH_CLIENT_SECRET` (in `.env` or environment); Google AI Ultra optionally supports dedicated overrides via `GOOGLE_AI_ULTRA_CLIENT_ID` and `GOOGLE_AI_ULTRA_CLIENT_SECRET`.
- **Backward Compatibility (`google-ai-ultra`):** The bundled `google-ai-ultra` preset sets `key: ""` and `extras: {"auth": "oauth", "dpop": true}`. Existing configurations that previously defined `providers.google-ai-ultra` without an explicit `key` (relying on the implicit `$GOOGLE_AI_ULTRA_API_KEY` default) must set `"key": "$GOOGLE_AI_ULTRA_API_KEY"` (or `"extras": {"auth": "api-key"}`) to keep using API-key authentication instead of Ultra OAuth.
- **Disabling:** Set `"plugins": { "s0lite/gemini": false }` in `config.json`.
