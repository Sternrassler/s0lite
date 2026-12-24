# Memory Plugin (`s0lite/memory`)

The Memory plugin connects `s0lite` to a long-term memory backend over MCP, providing typed recall/remember tools and the `/memory` command.

> Design & spec references:
> - [`docs/memory-design.md`](../memory-design.md)
> - [`docs/memory-spec-v1.md`](../memory-spec-v1.md)
> - [`docs/plans/memory-v1-plan.md`](../plans/memory-v1-plan.md)
> - Reference adapter: [`examples/memory-mcp-markdown/README.md`](../../examples/memory-mcp-markdown/README.md)

## Architecture

- **Package:** `internal/plugins/memory`
- **Plugin ID:** `s0lite/memory`
- **Integration:** Registers `/memory` unconditionally; registers memory tools and lifecycle hooks when `memory.enabled` is `true`.
- **MCP Server Reservation (`mcp.ServerReserver`):** Reserves the configured `memory.server` (default `"memory"`) via the `mcp.ServerReserver` port in `internal/mcp` (zero direct coupling to `internal/plugins/mcp`), filtering it out of the generic MCP bridge (HTTP `403`) even when `memory.enabled` is `false`.
- **Truth-Tier Hierarchy:** `Sourcecode > Repo-Doku > Memory`.

## Usage

- **Slash Command:** `/memory` to inspect adapter health and manage memories.
- **Required Agent Tools:** `memory_recall`, `memory_remember`, `memory_forget`, `memory_list`, `memory_get`.
- **Optional Agent Tools** (registered only when advertised by the adapter): `memory_update`, `memory_consolidate`, `memory_health`.
- **Safety:** `memory.write_policy` defaults to `"confirm"`; `"auto"` is only accepted from global `<S0LITE_HOME>/config/.s0lite/config.json` (default `~/.s0lite/config/.s0lite/config.json`) (repo configs may only tighten to `"confirm"`). `memory_consolidate` is strictly read-only (`dry_run: true`).
- **Workflow Harness:** When `memory.enabled` is `true`, `s0lite` injects a compact `<memory>` section into `agent.sections` (with any preloaded memory appended below it).

## Setup & Configuration

- **Default State:** Opt-in (`memory.enabled: false`).
- **Configuration (`config.json`):**

```json
{
  "memory": {
    "enabled": false,
    "server": "memory",
    "write_policy": "confirm",
    "timeout_seconds": 10,
    "consolidate_reminder_days": 0,
    "preload": {
      "enabled": false,
      "query": "",
      "limit": 10,
      "token_budget": 500
    }
  }
}
```

| Key | Type | Default | Description |
|---|---|---|---|
| `memory.enabled` | `bool` | `false` | Enables the memory plugin and starts the reserved MCP adapter. |
| `memory.server` | `string` | `"memory"` | Name of the reserved MCP server in `mcp.json`. Filtered from the generic MCP bridge even when `enabled` is `false`. |
| `memory.write_policy` | `string` | `"confirm"` | `"confirm"` or `"auto"` (`"auto"` accepted only globally). |
| `memory.timeout_seconds` | `int` | `10` | Per-call timeout for MCP adapter requests. |
| `memory.consolidate_reminder_days` | `int` | `0` | Optional read-only dreaming reminder interval in days (`0` disables; requires adapter `health` returning `last_consolidated_at`). |
| `memory.session_summary` | `bool` | `false` | Opt-in session-end hook writing a compact redacted `kind: "episodic"` entry (`scope: "project"`, `source: "session-end"`) when `write_policy` is `"auto"` and at least one tool call occurred. |
| `memory.preload.enabled` | `bool` | `false` | Opt-in session-start preload (`scope: "all"` normally, `"project"` when isolated). |
| `memory.preload.query` | `string` | `""` | Preload recall query (when empty, prefers `kind: "procedural"`, falling back to `"architecture decisions conventions"`). |
| `memory.preload.limit` | `int` | `10` | Maximum items requested during preload. |
| `memory.preload.token_budget` | `int` | `500` | Approximate budget (enforced as `token_budget * 4` runes). |

- **Reference Adapter Setup:** See [`examples/memory-mcp-markdown/README.md`](../../examples/memory-mcp-markdown/README.md).
