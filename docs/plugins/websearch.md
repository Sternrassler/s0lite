# Web Search Plugin (`s0lite/websearch`)

The Web Search plugin adds grounded web search via the `web_search` tool and the `/search` slash command.

## Architecture

- **Package:** `internal/plugins/websearch` (`websearch.go`)
- **Plugin ID:** `s0lite/websearch`
- **Registration:** Registers the `web_search` tool in `tools.Registry` and `/search` in `core.CommandRegistry`.
- **Security:** Sends the API key strictly in the `x-goog-api-key` header and rejects HTTP redirects (`http.ErrUseLastResponse`) so the key cannot leak to another host.
- **Grounding:** Responses without verified grounding sources fail explicitly.

## Usage

- **Slash Command:** `/search <query>` (zero system-prompt overhead).
- **Agent Tool:** `web_search` (`query`, optional `model` defaulting to `gemini-3.5-flash-lite`) — returns a compact answer with up to 8 deduplicated source URLs.

## Setup & Configuration

- **Default State:** Opt-in (requires a configured API key).
- **Accepted API Keys:** Set `GEMINI_API_KEY` or `GOOGLE_API_KEY` in the environment, or `gemini_api_key` / `google_api_key` in `config.json`.
- **Default Model:** `gemini-3.5-flash-lite` (overridable via the optional `model` tool parameter).
- **Disabling:** Set `"plugins": { "s0lite/websearch": false }` in `<S0LITE_HOME>/config/.s0lite/config.json`.
