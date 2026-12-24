# Router Plugin (`s0lite/router`)

The Router plugin implements ephemeral auto-model tiering, allowing `s0lite` to switch between configured model/reasoning tiers mid-turn based on task complexity while keeping `/model`, `/provider`, and `/reasoning` as the unchanged user baseline.

## Architecture

- **Package:** `internal/plugins/router`
- **Plugin ID:** `s0lite/router`
- **Ephemeral Overrides:** Automatic rule routing (`Before("agent.turn")`), the `switch_model_tier` LLM tool, and `/router set <tier>` act ephemerally in RAM via `llm.current` (Phase A before `params` for provider/model; Phase B after `params` for `reasoning.field` and tier `body`).
- **Static Rule Validation:** `ValidateRuleReachability` deterministically checks `router.rules` in evaluation order for rules completely shadowed by earlier catch-all or identical-pattern rules with covering `[minLen, maxLen]` intervals, surfacing warnings in `RouterConfig.Warnings` (`/router status` and `/router check`).
- **Privacy-Preserving Telemetry:** `EvaluateRules` records content-free in-memory session counters (`matched`, `unmatched`, `multi_match`) without storing prompt text or PII; counters are displayed in `/router status` and reset on `chat.start`/`chat.end`.
- **Guards:** Optional `router.guards` are enforced via `Before("tools.invoke")`.
- **Cache Guard:** `router.cache_guard` protects prompt-cache efficiency by blocking warm downgrades and same-rank model switches at or above a configured prompt token threshold.
- **Statusline:** Displays the active router mode and tier in the compact statusline (`⇄ <base>[-<effort>] -> <target>[-<effort>]` in `auto`, `⇄ <tier>:<target>[-<effort>]` when model and effort match, `⇄ <base>[-<effort>] ~> <target>[-<effort>]` in `hint`).

## Usage

- **Agent Tool:** `switch_model_tier` (`tier`, `reason`).
- **Slash Commands:**
  - `/router [status]` — displays mode, active tier, target model, configured tiers, last routing decision, session telemetry (`matched`/`unmatched`/`multi_match`), and any config/shadowing warnings.
  - `/router auto|hint|off` — persists the router mode in `config.json`.
  - `/router set <tier>` — switches tier ephemerally in RAM without altering `config.json`.
  - `/router reset` — resets manual/ephemeral tier overrides back to `router.resetTier` or the user baseline.
  - `/router statusline on|off` — toggles the dedicated router statusline (persisted).
  - `/router check` — validates router configuration, rule reachability, and all configured `router.tests` golden assertions deterministically without any LLM call.
  - `/router test <prompt>` — simulates rule evaluation for `<prompt>` without an LLM call or mutating session state/telemetry.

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
| `router.tests` | `array` | `[]` | Optional golden routing assertions `{ prompt, expectTier }` (`""` expects no rule match) verified by `/router check`. |
| `router.guards` | `array` | `[]` | Optional list of `{ tools, pathGlobs, commandPatterns, matchArgs, minTier, order, message }`. |
| `router.cache_guard.enabled` | `bool` | `true` | Enables the prompt-cache guard. |
| `router.cache_guard.downgrade_max_context_tokens` | `int` | `32000` | Blocks warm downgrades and same-rank switches at or above this prompt token count (`0` blocks every warm downgrade). |
| `router.cache_guard.allow_on_cold_cache` | `bool` | `true` | Allows switches when cache telemetry is cold or unknown. |

- **Disabling:** Set `router.mode: "off"` or set `"plugins": { "s0lite/router": false }` in `<S0LITE_HOME>/config/.s0lite/config.json`.
