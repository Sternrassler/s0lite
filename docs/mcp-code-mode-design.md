# s0lite — MCP, OAuth & Code-Mode Design

**Status:** Implemented (`internal/auth`, `internal/mcp`, `internal/plugins/mcp`, wired into `cmd/s0lite/main.go`)
**Goal:** Secure, token-efficient integration of external services (primarily Google Stitch MCP, optionally GitHub & Google Workspace) in `s0lite` without external Go module dependencies.

---

## 1. Key Design Decisions

1. **Code-Mode via Local Loopback Proxy (`127.0.0.1:<port>`):**
   - Instead of loading every MCP tool schema into the LLM prompt, `s0lite` starts a per-session local HTTP server (`internal/plugins/mcp/bridge.go`) on `127.0.0.1` with an ephemeral port and session bearer token (`S0LITE_BRIDGE_TOKEN`), injected only into the `terminal` environment via the `terminal.spawn` hook.
   - The LLM calls this proxy via Python/Bash in `terminal` (`GET /mcp/servers`, `GET /mcp/servers/<name>/tools`, `POST /mcp/servers/<name>/call`) to run loops, filtering, and aggregation locally.
   - **Benefit:** `stdio` MCP servers stay warm; real OAuth tokens never leave the `s0lite` process.

2. **Lean Standard-Library MCP Client (`internal/mcp`):**
   - JSON-RPC 2.0 over `stdio` (subprocess) and Streamable HTTP/SSE.
   - Primary use case: **Google Stitch MCP** as well as any external MCP server.
   - Lifecycle management (startup, trust gate for project-local servers, clean shutdown).

3. **Central OAuth & Token Manager (`internal/auth`):**
   - PKCE browser flow, automatic pre-expiry token refresh (`RefreshSkew = 60s`), atomic storage (`0600` under `~/.s0lite/auth/`).
   - **Trust boundary:** OAuth access and refresh tokens remain exclusively inside the `s0lite` process. The MCP HTTP transport injects `Authorization: Bearer ...` only on outbound requests.

---

## 2. Configuration & Usage (Google Stitch MCP)

1. **Via environment variables:**
   - `S0LITE_STITCH_MCP_URL` (e.g. `https://stitch.googleapis.com/mcp`)
   - `S0LITE_STITCH_CLIENT_ID` (and optional `S0LITE_STITCH_CLIENT_SECRET`)
   - Then run `/mcp login stitch` for the one-time browser login.

2. **Via `mcp.json` (`~/.s0lite/mcp.json` or project-local `.s0lite/mcp.json` with `/trust`):**
   ```json
   {
     "servers": [
       {
         "name": "stitch",
         "transport": "http",
         "url": "https://stitch.googleapis.com/mcp"
       }
     ]
   }
   ```

3. **Code-Mode invocation from `terminal`:**
   ```bash
   curl -sS -H "Authorization: Bearer $S0LITE_BRIDGE_TOKEN" "$S0LITE_BRIDGE_URL/mcp/servers/stitch/tools"
   ```
