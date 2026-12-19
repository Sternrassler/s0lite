# Architektur-Entwurf: MCP-Client, OAuth-Manager & Code-Mode-Bridge für `s0lite`

**Status:** Entwurf (vor Review & Umsetzungsplanung)
**Ziel:** Sichere, token-sparende Anbindung externer Dienste (primär Google Stitch MCP, optional GitHub & Google Workspace) in `s0lite` ohne externe Go-Modulabhängigkeiten.

---

## 1. Kernentscheidungen

1. **Code-Mode über lokalen Loopback-Proxy (`127.0.0.1:<port>`):**
   - Statt alle MCP-Tool-Schemas in den LLM-Prompt zu laden, startet `s0lite` (pro aktiver Session) einen lokalen HTTP-Server auf `127.0.0.1` mit zufälligem Port und einem flüchtigen Session-Bearer-Token (`S0LITE_BRIDGE_TOKEN`), das nur im `terminal`-Env liegt.
   - Das LLM nutzt Python/Bash im `terminal` gegen diesen Proxy (z. B. `GET /mcp/servers`, `POST /mcp/<server>/call`, `POST /api/<service>/...`), um Schleifen, Filterung und Aggregation lokal auszuführen.
   - **Vorteil:** `stdio`-MCP-Server bleiben warm; echte OAuth-Tokens verlassen niemals den `s0lite`-Prozess.

2. **Schlanker MCP-Client in Go-Standardbibliothek (`internal/mcp`):**
   - JSON-RPC 2.0 über `stdio` (Subprozess) und Streamable HTTP/SSE.
   - Primärer Anwendungsfall: **Google Stitch MCP** sowie beliebige externe MCP-Server.
   - Lebenszyklus-Management (Start, Health/Reconnect, sauberes Shutdown über `HookRegistry`/Session-Ende).

3. **Zentraler OAuth- & Token-Manager (`internal/auth` bzw. Plugin-Service):**
   - Aufbauend auf dem bestehenden Muster in `internal/plugins/gemini/oauth.go` (PKCE/Browser-Flow, automatischer Token-Refresh vor Ablauf, sichere Ablage).
   - **Vertrauensgrenze:** OAuth-Access- und Refresh-Tokens werden ausschließlich im `s0lite`-Prozess gehalten. Der Loopback-Proxy injiziert `Authorization`-Header/Credentials erst beim ausgehenden Request an MCP-Server oder direkte REST-APIs.
   - Secret-Redaction in Chat-Logs bleibt vollständig wirksam, da Tokens nie in `terminal`-Outputs erscheinen.

4. **Direkte Service-Plugins vs. MCP:**
   - **Google Stitch:** Über den MCP-Client (keine eigene API-Reimplementierung).
   - **GitHub / Google Workspace:** Können initial über MCP angebunden oder perspektivisch als schlanke, abhängigkeitsfreie Go-Plugins (`s0lite/github`, `s0lite/gworkspace`) über denselben Loopback-Proxy und OAuth-Manager bereitgestellt werden.

---

## 2. Sicherheits- & NFR-Leitplanken

- **Zero-Dependency:** Ausschließlich Go-Standardbibliothek (`net/http`, `os/exec`, `encoding/json`, `crypto/rand`, `crypto/sha256`).
- **Loopback-Bindung & Auth:** Bindung strikt an `127.0.0.1` (kein `0.0.0.0`), konstante Zeitprüfung für `S0LITE_BRIDGE_TOKEN`, keine Weitergabe echter OAuth-Tokens an Kindprozesse im `terminal`.
- **Projekt-Trust (`/trust`):** Projektlokale MCP-Server-Konfigurationen (`.s0lite/mcp.json` o. ä.) dürfen nur in vertrauenswürdigen Projekten gestartet werden (analog bestehendem Trust-Gate).
- **Timeouts & Fehlerbehandlung:** Explizite Context-Timeouts für MCP-Calls und OAuth-Refresh; keine stillen Fallbacks bei fehlgeschlagenem Refresh (klare Fehlermeldung mit Hinweis auf erneuten Login).

---

## 3. Offene Punkte für das Review

1. Reicht für den Google Stitch MCP initial **Streamable HTTP** oder wird auch **`stdio`** (inkl. `npx`/lokaler Wrapper) benötigt?
2. Wo sollen MCP-OAuth-Tokens gespeichert werden (zentral unter `~/.s0lite/` analog Provider-OAuth vs. pro Server-Keyring/Datei mit `0600`)?
3. Wie soll das LLM den Code-Mode-Proxy im System-Prompt kennenlernen (kompakter Hint mit `S0LITE_BRIDGE_URL` + Discovery-Endpoint `GET /mcp/servers`)?
