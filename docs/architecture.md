# s0lite Architektur

`s0lite` ist als Single-Binary-Go-Anwendung (`go1.26+`, ausschließlich Standardbibliothek) aufgebaut. Kernprinzip ist ein schlanker Kernel aus `HookRegistry`, `PluginRegistry`, `Config` und `UI`, an den alle 30 Basis-Extensions und 16 `s0lite/*`-Plugins lose gekoppelt sind.

---

## 1. System- & Paketarchitektur

![s0lite Systemarchitektur](diagrams/architecture.svg)

> Interaktives Archify-Diagramm: [docs/diagrams/architecture.html](diagrams/architecture.html)

### Paketgrenzen

| Pfad | Verantwortung |
|---|---|
| `cmd/s0lite/` | CLI-Einstieg, Bootstrap, Kernel-Initialisierung, Bündelung aller Extensions und Plugins |
| `internal/core/` | `HookRegistry`, `PluginRegistry`/`PluginRegistrar`, `Config`, `Trust`, `UI`, IPC |
| `internal/agent/` | Konversationsschleife (`loop.go`), Tool-Call-Ausführung, Compaction-Steuerung, `agent.Renew` |
| `internal/llm/` | Provider-unabhängiger LLM-Client, Streaming, `llm.current`/`llm.complete`, `CompleteIsolated` |
| `internal/chat/` | JSONL-basierte Chat-Persistenz, Transcript-Store, Secret-Redaction |
| `internal/tools/` | Eingebaute Werkzeuge (`read`, `edit`, `write`, `terminal`, `list`, `search`, …) |
| `internal/terminal/` | PTY-Session-Verwaltung, Spill-to-File-Auslagerung großer Ausgaben & `SanitizedChildEnv` |
| `internal/usage/` | Dezimal-Arithmetik, Kostenberechnung gegen `assets/prices.json` |
| `internal/redact/` | Pattern-basierte Secret-Erkennung & Redaction |
| `internal/extensions/` | 30 Kern-Extensions (Chat, Input, Usage, Statusline, Compact, Trust, Steer, …) |
| `internal/auth/` | Zentraler OAuth2-PKCE- (`S256`) & Token-Refresh-Manager, `FileTokenStore` (`0600`, `core.Locked`) |
| `internal/mcp/` | Zero-Dependency MCP-Client (`StdioTransport`, `HTTPTransport` JSON/SSE), `Manager` mit Lazy-Connect & `ReplaceAll` |
| `internal/plugins/` | 16 `s0lite/*`-Plugins (Provider-Adapter, `mcp`, `router`, `review`, `goal`, `update`, `voice`, `acp`, `pipe`, …) |
| `assets/` | Eingebettete Defaults (`config.json`, `prices.json`, `tips.txt`, `prompts/*.md`) via `embed.FS` |

---

## 2. Hook-Bus & Plugin-System

Alle Erweiterungen kommunizieren über `core.HookRegistry` (`Before`, `After`, `Wrap`) und `core.CommandRegistry`:

- **Prioritäten (`order`):** Kleinere Zahlen laufen früher; so steuert z. B. `router` in `llm.current` vor und nach `params` die Modell- und Reasoning-Auflösung.
- **Zwei Registrierungswege:** Extensions nutzen sowohl `RegisterHooks` (direkt in Tests/Bootstrap) als auch `Plugin().InitWith(*core.PluginRegistrar)` (einheitlicher Plugin-Lebenszyklus).
- **Bundled vs. Disk-Plugins:** Gebündelte Plugins werden über `RegisterBundled` registriert und können durch vertraute Disk-Plugins übersteuert werden.

---

## 3. Turn-, Router- & Tool-Lifecycle

![s0lite Turn-, Hook- und Tool-Lifecycle](diagrams/turn-and-hooks.svg)

> Interaktives Archify-Diagramm: [docs/diagrams/turn-and-hooks.html](diagrams/turn-and-hooks.html)

1. **Turn-Start (`Before("agent.turn")`):** `s0lite/router` wertet Regeln gegen die Eingabe aus und setzt bei Treffer ein flüchtiges Tier-Override im RAM (ohne `config.json` zu verändern).
2. **LLM-Auflösung (`llm.current`):** Phase A (vor `params`) bestimmt Provider/Modell, Phase B (nach `params`) setzt `reasoning.field` und Tier-`body`.
3. **Nutzung & Kosten (`After("llm.complete")`):** `UsageExtension` verbucht Input-, Output-, Cache-Read/Write-Tokens sowie `ReportedCostUSD` und aktualisiert die Statuszeile (`statusline.items`).
4. **Tool-Ausführung (`Before("tools.invoke")`):** Vor jedem Tool-Aufruf prüfen Router-Guards (Tier-Mindestanforderung) und der Review-Delivery-Guard (`s0lite/review` im `enforce`-Modus).
5. **Turn-Ende (`After("agent.turn")`):** Bei fehlerfreiem Turn (`call.Err == nil`) setzt `router` (bei `autoReset: true`) auf `resetTier` oder die Benutzer-Basis zurück.

### Isolierte LLM-Aufrufe (`CompleteIsolated`)

Für interne Aufgaben wie die Review-Kaskade nutzt `s0lite` `llm.Client.CompleteIsolated`:
- Umgeht bewusst `llm.complete`, damit Review-Calls weder den Chat-Verlauf noch die normalen Session-Token-Zähler verfälschen.
- Stattdessen emittiert `s0lite/review` gezielt den Hook `review.usage` mit `(provider, model, usage)` vor `PublishRun`, sodass `UsageExtension` die Review-Kosten getrennt als `<sessionCost>/<reviewCost>` ausweisen kann.

---

## 4. Review-Gate & Delivery-Guard

![s0lite Review-Gate & Delivery-Guard](diagrams/review-gate.svg)

> Interaktives Archify-Diagramm: [docs/diagrams/review-gate.html](diagrams/diagrams/review-gate.html)

- **`review_scope`:** Ermittelt die verbindliche Stufe (0–3), Pflichtsignale (`selfCheck`, `commitSnapshot`, …) und fehlende Nachweise.
- **`review_run`:** Führt je nach Stufe deterministische Checks bzw. die unabhängige Review-Kaskade via `CompleteIsolated` aus, emittiert `review.usage` und schreibt `record.json`, `diff.patch` und `review-r<N>.md` atomar.
- **`review_verify`:** Prüft fail-closed, ob das Gesamturteil `"erfuellt"` ist, kein Coverage-Defizit vorliegt und der aktuelle `HEAD` zum geprüften Snapshot passt.
- **Delivery-Guard (`enforce`):** Blockiert über `Before("tools.invoke")` externe Delivery-Kommandos (`git push`, `gh pr create|merge|ready`, `gh release ...`) im `terminal`-Tool, solange kein gültiges `review_verify` vorliegt.

---

## 5. Vertrauensgrenzen & Sicherheit

- **Projekt-Trust:** Projektlokale `.s0lite/`-Ordner (Config, `.env`, Extensions, Skills) werden nur geladen, wenn der Pfad explizit in `~/.s0lite/trust.json` per `/trust` freigegeben wurde.
- **Symlink-Sicherheit:** Datei- und Git-Branch-Zugriffe nutzen `os.Root` bzw. kanonische Pfadprüfungen gegen Symlink-Escapes.
- **Secret-Schutz:** `.env`-Injection wird in `SpawnPTY` durch `core.SanitizedChildEnv` wieder bereinigt; Chat-Logs werden vor dem Schreiben über `internal/redact` bereinigt.

---

## 6. Prompt-Lifecycle (`assets/prompts/`)

![s0lite Prompt-Lifecycle & Override-Kette](diagrams/prompt-lifecycle.svg)

> Interaktives Archify-Diagramm: [docs/diagrams/prompt-lifecycle.html](diagrams/prompt-lifecycle.html)

Alle 13 Prompt-Templates liegen unter `assets/prompts/` (via `embed.FS`) und können über `core.Prompt` in der Reihenfolge `LocalDir → Config-Roots → Plugin-Ordner → embed.FS` überschrieben werden:

| Phase | Templates | Auslöser / Quelle |
|---|---|---|
| **1. System-Prompt-Aufbau** (Session- & Turn-Start) | `system.md`, `cwd.md`, `context.md`, `image.md`, `skills.md`, `date.md`, `terminal.md`, `tools.md`, `goal.md` | `internal/agent/prompt.go` sowie die jeweiligen Extensions/Plugins (`goal.md` nur bei aktivem `/goal`, `tools.md` im Tool-Text-Modus). Änderungen an `AGENTS.md`/Skills lädt `agent.Renew` nach. |
| **2. Laufender Turn** (Steering) | `steer.md` | `internal/extensions/steer.go`, sobald der Nutzer während eines laufenden Turns eingreift. |
| **3. Compaction** (Kontext-Limit / `/compact`) | `compaction.md`, `compaction-summary.md`, `compaction-continue.md` | `internal/extensions/compact.go`: erst Zusammenfassungs-Instruktion (`compaction.md`), dann Summary-Wrapper (`compaction-summary.md`) und Fortsetzungs-Prompt (`compaction-continue.md`). |


---

## 7. MCP-Client, OAuth2 & Code-Mode-Bridge

![s0lite MCP-Client, OAuth2 & Code-Mode-Bridge](diagrams/mcp-code-mode.svg)

> Interaktives Archify-Diagramm: [docs/diagrams/mcp-code-mode.html](diagrams/mcp-code-mode.html)

- **Architekturprinzip (Code-Mode):** MCP-Tool-Schemas werden nicht vorab in den System-Prompt injiziert. Stattdessen stellt `s0lite/mcp` einen lokalen Loopback-HTTP-Proxy (`127.0.0.1`, ephemerer `S0LITE_BRIDGE_TOKEN` mit `subtle.ConstantTimeCompare`) bereit, den Skripte im `terminal`-Tool über `S0LITE_BRIDGE_URL` ansprechen.
- **Token-Isolation:** OAuth2-Access- und Refresh-Tokens liegen unter `~/.s0lite/tokens/<ProviderID>.json` (`0600`) und verlassen den `s0lite`-Prozess nie; Terminal-Subprozesse sehen ausschließlich `S0LITE_BRIDGE_URL` und `S0LITE_BRIDGE_TOKEN`.
- **Trust-Gate & Fail-Closed-Reload:** Globale Server aus `~/.s0lite/mcp.json` sind automatisch `trusted`. Projektlokale `.s0lite/mcp.json` erfordern `/trust`; `EnsureFresh()` synchronisiert Trust-Änderungen bei jedem Bridge-/`/mcp`-Aufruf und antwortet bei Reload-Fehlern fail-closed mit `HTTP 503`.
