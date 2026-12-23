# Router Plugin (`s0lite/router`)

The Router plugin implements ephemeral auto-model tiering, allowing `s0lite` to switch between configured model/reasoning tiers mid-turn based on task complexity while keeping `/model`, `/provider`, and `/reasoning` as the unchanged user baseline.

## Architecture

- **Package:** `internal/plugins/router`
- **Plugin ID:** `s0lite/router`
- **Ephemeral Overrides:** Automatic rule routing (`Before("agent.turn")`), the `switch_model_tier` LLM tool, and `/router set <tier>` act ephemerally in RAM via `llm.current` (Phase A before `params` for provider/model; Phase B after `params` for `reasoning.field` and tier `body`).
- **Guards:** Optional `router.guards` are enforced via `Before("tools.invoke")`.
- **Cache Guard:** `router.cache_guard` protects prompt-cache efficiency by blocking warm downgrades and same-rank model switches at or above a configured prompt token threshold.
- **Statusline:** Displays the active router mode and tier in the compact statusline (`⇄ <base>[-<effort>] -> <target>[-<effort>]` in `auto`, `⇄ <tier>:<target>[-<effort>]` when model and effort match, `⇄ <base>[-<effort>] ~> <target>[-<effort>]` in `hint`).

## Usage

- **Agent Tool:** `switch_model_tier` (`tier`, `reason`).
- **Slash Commands:**
  - `/router auto|hint|off` — persists the router mode in `config.json`.
  - `/router statusline on|off` — toggles the compact statusline item (persisted).
  - `/router set <tier>` — switches tier ephemerally in RAM without altering `config.json`.

## Setup & Configuration

- **Default State:** `"auto"` when `router.tiers` are configured.
- **Environment Variable:** `S0LITE_ROUTER_MODE` (`auto`/`hint`/`off`) overrides `router.mode` at runtime.
- **Configuration Keys (`config.json`):**

| Key | Type | Default | Description |
|---|---|---|---|
| `router.mode` | `string` | `"auto"` (with tiers) | `"auto"`, `"hint"` (notes & status bar only), or `"off"`. |
| `router.autoReset` | `bool` | `true` | Resets overrides after a clean turn (`call.Err == nil`) and on `chat.start`/`chat.end` back to `router.resetTier` or the user baseline. |
| `router.resetTier` | `string` | `""` | Optional tier name used for auto-reset in `"auto"` mode. |
| `router.statusline` | `bool` | `true` | Shows the compact `router` item in `statusline.items`. |
| `router.tiers` | `object` | `{}` | `<provider>` (exact, normalized, or `"*"` fallback) → `<tier>` → `{ model, models, provider, reasoning, description, body }`. |
| `router.rules` | `array` | `[]` | List of `{ tier, match, minLen, maxLen, reason }` (Go regexp). |
| `router.guards` | `array` | `[]` | Optional list of `{ tools, pathGlobs, commandPatterns, matchArgs, minTier, order, message }`. |
| `router.cache_guard.enabled` | `bool` | `true` | Enables the prompt-cache guard. |
| `router.cache_guard.downgrade_max_context_tokens` | `int` | `32000` | Blocks warm downgrades and same-rank switches at or above this prompt token count (`0` blocks every warm downgrade). |
| `router.cache_guard.allow_on_cold_cache` | `bool` | `true` | Allows switches when cache telemetry is cold or unknown. |

- **Disabling:** Set `router.mode: "off"` or add `"s0lite/router"` to `plugins.disabled` in `<S0LITE_HOME>/config/.s0lite/config.json`.
