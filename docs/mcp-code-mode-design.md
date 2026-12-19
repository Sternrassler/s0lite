# Architektur-Entwurf: MCP-Client, OAuth-Manager & Code-Mode-Bridge für `s0lite`

**Status:** Umgesetzt (`internal/auth`, `internal/mcp`, `internal/plugins/mcp`, verdrahtet in `cmd/s0lite/main.go`)
**Ziel:** Sichere, token-sparende Anbindung externer Dienste (primär Google Stitch MCP, optional GitHub & Google Workspace) in `s0lite` ohne externe Go-Modulabhängigkeiten.

---

## 1. Kernentscheidungen

1. **Code-Mode über lokalen Loopback-Proxy (`127.0.0.1:<port>`):**
   - Statt alle MCP-Tool-Schemas in den LLM-Prompt zu laden, startet `s0lite` (pro aktiver Session) einen lokalen HTTP-Server (`internal/plugins/mcp/bridge.go`) auf `127.0.0.1` mit zufälligem Port und einem flüchtigen Session-Bearer-Token (`S0LITE_BRIDGE_TOKEN`), das per `terminal.spawn`-Hook nur im `terminal`-Env liegt.
   - Das LLM nutzt Python/Bash im `terminal` gegen diesen Proxy (`GET /mcp/servers`, `GET /mcp/servers/<name>/tools`, `POST /mcp/servers/<name>/call`), um Schleifen, Filterung und Aggregation lokal auszuführen.
   - **Vorteil:** `stdio`-MCP-Server bleiben warm; echte OAuth-Tokens verlassen niemals den `s0lite`-Prozess.

2. **Schlanker MCP-Client in Go-Standardbibliothek (`internal/mcp`):**
   - JSON-RPC 2.0 über `stdio` (Subprozess) und Streamable HTTP/SSE.
   - Primärer Anwendungsfall: **Google Stitch MCP** sowie beliebige externe MCP-Server.
   - Lebenszyklus-Management (Start, Trust-Gate für projektlokale Server, sauberes Shutdown).

3. **Zentraler OAuth- & Token-Manager (`internal/auth`):**
   - PKCE/Browser-Flow, automatischer Token-Refresh vor Ablauf (`RefreshSkew = 60s`), atomare Ablage (`0600` unter `~/.s0lite/auth/`).
   - **Vertrauensgrenze:** OAuth-Access- und Refresh-Tokens werden ausschließlich im `s0lite`-Prozess gehalten. Der MCP-HTTP-Transport injiziert `Authorization: Bearer ...` erst beim ausgehenden Request.

---

## 2. Konfiguration & Nutzung (Google Stitch MCP)

1. **Via Env-Variablen:**
   - `S0LITE_STITCH_MCP_URL` (z. B. `https://stitch.googleapis.com/mcp`)
   - `S0LITE_STITCH_CLIENT_ID` (und optional `S0LITE_STITCH_CLIENT_SECRET`)
   - Danach `/mcp login stitch` zum einmaligen Browser-Login.

2. **Via `mcp.json` (`~/.s0lite/mcp.json` oder projektlokal `.s0lite/mcp.json` mit `/trust`):**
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

3. **Code-Mode-Aufruf im Terminal:**
   ```bash
   curl -sS -H "Authorization: Bearer $S0LITE_BRIDGE_TOKEN" "$S0LITE_BRIDGE_URL/mcp/servers/stitch/tools"
   ```
