# Plugins & Extensions Catalog

This directory contains dedicated documentation for every bundled plugin under `internal/plugins/`.
Each plugin document follows a consistent three-section structure:

1. **Architecture** — package boundaries, hooks, tools, and trust/safety boundaries.
2. **Usage** — slash commands, tools, keybindings, and runtime behavior.
3. **Setup & Configuration** — activation, `config.json` keys, environment variables, and external requirements.

Core runtime components (`internal/core`, `internal/agent`, `internal/llm`, `internal/chat`, `internal/terminal`, `internal/tools`, `internal/usage`, `internal/redact`, and built-in `internal/extensions/*`) are documented in the main guides:

- [Architecture](../architecture.md)
- [User Guide](../user-guide.md)
- [Configuration Reference](../configuration.md)
- [Developer Guide](../development.md)

## Bundled Plugins (`internal/plugins/`)

| Plugin | ID | Category | Default State | Summary | Doc |
| :--- | :--- | :--- | :--- | :--- | :--- |
| ACP | `s0lite/acp` | Orchestration | Enabled | Headless worker/sub-agent routing over Agent Client Protocol | [acp.md](acp.md) |
| Anthropic | `s0lite/anthropic` | Provider | Enabled | Native Anthropic Messages API provider with API key & OAuth PKCE | [anthropic.md](anthropic.md) |
| Codex | `s0lite/codex` | Provider | Enabled | OpenAI Codex / ChatGPT subscription provider with rate-limit telemetry | [codex.md](codex.md) |
| Gemini | `s0lite/gemini` | Provider | Enabled | Google Gemini API & OAuth PKCE provider | [gemini.md](gemini.md) |
| Goal | `s0lite/goal` | Workflow | Enabled | Autonomous multi-turn goal runner (`/goal`) with stop checks | [goal.md](goal.md) |
| Heal | `s0lite/heal` | Reliability | Enabled | Automatic recovery for transient/malformed LLM responses | [heal.md](heal.md) |
| Image | `s0lite/image` | Tooling | Enabled | Local image inspection and attachment handling | [image.md](image.md) |
| Kimi | `s0lite/kimi` | Provider | Enabled | Kimi / Moonshot AI OpenAI-compatible provider preset | [kimi.md](kimi.md) |
| MCP | `s0lite/mcp` | Integration | Opt-in (`mcp.json`) | MCP client, OAuth2-PKCE, and local Code-Mode HTTP bridge | [mcp.md](mcp.md) |
| Memory | `s0lite/memory` | Integration | Opt-in (`memory.enabled`) | Long-term memory adapter over MCP with typed tools & `/memory` | [memory.md](memory.md) |
| Pipe | `s0lite/pipe` | CLI / IO | Enabled | Non-interactive stdin/stdout pipe mode | [pipe.md](pipe.md) |
| Review | `s0lite/review` | Governance | Enabled (assist) | Isolated multi-stage code review gate & delivery guard | [review.md](review.md) |
| Router | `s0lite/router` | Orchestration | Opt-in / configurable | Ephemeral auto-model tiering & cache-guard switching | [router.md](router.md) |
| Stats | `s0lite/stats` | Observability | Enabled (`stats.enabled: true`) | Content-free plugin, tool, and MCP usage counters with monthly/yearly rollup | [stats.md](stats.md) |
| Tips | `s0lite/tips` | UX | Enabled | Contextual usage tips in progress rows and `/tips` | [tips.md](tips.md) |
| Transcript | `s0lite/transcript` | Session | Enabled | Timestamped transcript rendering and `/transcript` viewer | [transcript.md](transcript.md) |
| Update | `s0lite/update` | Maintenance | Enabled | Self-update checker and SHA-256 verified binary updater (`/update`) | [update.md](update.md) |
| Voice | `s0lite/voice` | Input | Enabled (`voice.enabled: true`; requires server) | Local voice dictation via `ffmpeg` + Whisper HTTP server | [voice.md](voice.md) |
| Web Search | `s0lite/websearch` | Tooling | Opt-in (API key) | Grounded web search via `web_search` tool and `/search` | [websearch.md](websearch.md) |

## Disabling Bundled Plugins

Bundled plugins can be disabled in `config.json` (global `<S0LITE_HOME>/config/.s0lite/config.json` — default `~/.s0lite/config/.s0lite/config.json` — or project `.s0lite/config.json`) by setting the plugin ID to `false` (or `{"disabled": true}`):

```json
{
  "plugins": {
    "s0lite/acp": false,
    "s0lite/tips": false
  }
}
```
