# MCP Plugin (`s0lite/mcp`)

The MCP plugin integrates external Model Context Protocol (MCP) servers into `s0lite` using a local Code-Mode HTTP bridge rather than injecting all external tool schemas into the LLM prompt.

> Deep-dive design notes: [`docs/mcp-code-mode-design.md`](../mcp-code-mode-design.md) · Diagram: [`docs/diagrams/mcp-code-mode.svg`](../diagrams/mcp-code-mode.svg)

## Architecture

- **Packages:** `internal/plugins/mcp`, `internal/mcp` (`client.go`, `manager.go`, `types.go`)
- **Plugin ID:** `s0lite/mcp`
- **Code-Mode Bridge:** Exposes configured MCP servers over a loopback HTTP proxy (`127.0.0.1`) authenticated with an ephemeral per-session bearer token (`$S0LITE_BRIDGE_TOKEN`, checked with `subtle.ConstantTimeCompare`). Terminal subprocesses only see `S0LITE_BRIDGE_URL` and `S0LITE_BRIDGE_TOKEN`.
- **Token Isolation:** OAuth2 access and refresh tokens reside under `~/.s0lite/tokens/<ProviderID>.json` (`0600`) and never leave the `s0lite` process.
- **Trust Gate & Fail-Closed Reload:** Global `~/.s0lite/mcp.json` is trusted automatically. Project-local `<cwd>/.s0lite/mcp.json` is active only after `/trust` approval (cannot override global servers otherwise). `EnsureFresh()` synchronizes trust updates on every bridge/`/mcp` call and fails closed with `HTTP 503` on reload errors.
- **Reserved Servers (`mcp.ServerReserver`):** Implements `mcp.ServerReserver` (`ReserveServer`) so plugins such as `s0lite/memory` can reserve `memory.server` (default `"memory"`) without cross-plugin imports; reserved servers are filtered from the generic MCP bridge (`HTTP 403`) even when `memory.enabled` is `false`.

## Usage

- **Slash Commands:**
  - `/mcp status` — displays status and URL of the local bridge (`127.0.0.1`).
  - `/mcp servers` — lists configured servers with trust status (`trusted` / `untrusted`).
  - `/mcp tools <server>` — fetches available tools for that server.
  - `/mcp login <server>` — opens the browser for OAuth2 PKCE login (for HTTP servers with an `oauth` block).
  - `/mcp logout <server>` — deletes the local OAuth token.
  - `/reload` — reloads `mcp.json` changes in an active session.
- **Code-Mode in `terminal`:**
  - List tools: `curl -sS -H "Authorization: Bearer $S0LITE_BRIDGE_TOKEN" "$S0LITE_BRIDGE_URL/mcp/servers/<server>/tools"`
  - Call tool: `curl -sS -X POST -H "Authorization: Bearer $S0LITE_BRIDGE_TOKEN" -H "Content-Type: application/json" -d '{"name":"<tool>","arguments":{}}' "$S0LITE_BRIDGE_URL/mcp/servers/<server>/call"`

## Setup & Configuration

- **Default State:** Opt-in (active when servers are configured in `mcp.json`).
- **Load Order:**
  1. **Global (`~/.s0lite/mcp.json`, `0600`):** Automatically `trusted`; applies to all projects.
  2. **Project-local (`<cwd>/.s0lite/mcp.json`):** Requires `/trust` approval.
  3. **Stitch env preset:** `S0LITE_STITCH_MCP_URL` (optionally with `S0LITE_STITCH_OAUTH_CLIENT_ID` and `S0LITE_STITCH_OAUTH_CLIENT_SECRET`).
- **Per-Server Timeout:** Optional `timeout_seconds` integer (default: `DefaultCallTimeout = 60s` when unset or `0`; negative values are rejected). On `context.DeadlineExceeded`, the bridge returns HTTP `504 Gateway Timeout` (`"upstream mcp call timed out"`).
- **Example `~/.s0lite/mcp.json` (`0600`):**

```json
{
  "servers": [
    {
      "name": "google-workspace",
      "transport": "stdio",
      "command": "uvx",
      "args": ["workspace-mcp", "--single-user"],
      "timeout_seconds": 120,
      "env": {
        "USER_GOOGLE_EMAIL": "name@example.com",
        "GOOGLE_CLIENT_SECRET_PATH": "/home/user/.google_workspace_mcp/client_secret.json"
      }
    },
    {
      "name": "remote-service",
      "transport": "http",
      "url": "https://example.invalid/mcp",
      "oauth": {
        "ProviderID": "remote-service",
        "AuthURL": "https://accounts.google.com/o/oauth2/v2/auth",
        "TokenURL": "https://oauth2.googleapis.com/token",
        "ClientID": "<CLIENT_ID>",
        "ClientSecret": "<CLIENT_SECRET>",
        "Scopes": ["openid", "email"],
        "ExtraAuthParams": {"access_type": "offline", "prompt": "consent"}
      }
    }
  ]
}
```

- **Disabling:** Remove servers from `mcp.json` or set `"plugins": { "s0lite/mcp": false }` in `<S0LITE_HOME>/config/.s0lite/config.json`.
