# Entwicklerhandbuch

Dieses Handbuch beschreibt Build, Verifikation, Plugin-/Extension-Konventionen sowie die Pflege von Preistabellen und eingebetteten Assets in `s0lite`.

---

## 1. Voraussetzungen & Build

- **Go:** `go1.26+`
- **Abhängigkeiten:** Strikte Zero-Dependency-Regel — `go.mod` enthält ausschließlich Standardbibliothek, keine externen Go-Module.

```bash
# Im Repo testen und bauen:
go build ./cmd/s0lite

# Installierte Binary-Variante aktualisieren:
go build -o ~/.s0lite/bin/s0lite ./cmd/s0lite
go install ./cmd/s0lite
```

---

## 2. Quality-Gates & Tests

Vor jedem Commit/Review:

```bash
# Schnelles Gate (gofmt, Zero-Dependency-Check, go vet, go test ./...):
./scripts/quality-gate.sh --fast

# Vollständiges Gate (inkl. Race-Detector):
./scripts/quality-gate.sh
```

- **Gezielte Paket-Tests:** `go test -v ./internal/extensions/...` oder `go test -v ./internal/plugins/review/...`
- **NFR-Profil:** Verbindliche Qualitäts- und Nachweisanforderungen stehen in [AGENTS.md](../AGENTS.md) und [docs/nfr/profil-und-szenarien.md](nfr/profil-und-szenarien.md).

---

## 3. Erweiterungen & Plugins entwickeln

Die Gesamtarchitektur und der Hook-Lebenszyklus sind in [docs/architecture.md](architecture.md) beschrieben.

### Basis-Extension (`internal/extensions/`)
1. Extension-Struct mit `RegisterHooks(reg *core.HookRegistry)` und `Plugin() core.Plugin` (`InitWith: func(reg *core.PluginRegistrar)`) implementieren.
2. **Wichtig:** Neue Hooks müssen in **beiden** Pfaden (`RegisterHooks` **und** `Plugin().InitWith`) registriert werden, da der Bootstrap `Plugin().InitWith` nutzt und Unit-Tests oft `RegisterHooks` aufrufen.
3. Im `cmd/s0lite/main.go`-Bootstrap registrieren.
4. Unit-Tests in `internal/extensions/<name>_test.go` ergänzen.

### `s0lite/*`-Plugin (`internal/plugins/<name>/`)
1. Paket unter `internal/plugins/<name>/` anlegen und `Plugin() core.Plugin` exportieren.
2. Falls das Plugin ein Tool oder einen Slash-Command bereitstellt, über `PluginRegistrar` (`RegisterCommand`, `Before`, `After`, `Wrap`) anbinden.
3. Externe LLM-/HTTP-Aufrufe innerhalb von Plugins, die keinen Chat-Verlauf mutieren dürfen, über `llm.Client.CompleteIsolated` ausführen (und ggf. dedizierte Hooks wie `review.usage` emittieren).
4. In `cmd/s0lite/main.go` als gebündeltes Plugin einbinden.

---

## 4. Assets pflegen (`assets/`)

Alle Dateien unter `assets/` werden über `embed.FS` direkt ins Binary kompiliert:

- **Preistabelle (`assets/prices.json`):**
  - Jeder Modelleintrag enthält `id`, `provider`, `aliases`, `source_url`, `retrieved_at` sowie Preise pro 1M Tokens (`input`, `output`, optional `cache_read`, `cache_write`, `cache_write_long`, `long_context_threshold`).
  - Neue Modellversionen ohne geänderte Preise können als Alias in `aliases` des Basismodells ergänzt werden (z. B. `"gpt-6.2-sol"` bei `"gpt-6-sol"`).
  - Nach Änderungen `go test ./internal/usage/...` ausführen.
- **Prompts (`assets/prompts/*.md`):**
  - System-, Tool-, Compaction- und Goal-Prompts. Änderungen wirken erst nach Rebuild des Binary.
- **Standard-Konfiguration (`assets/config.json`):**
  - Bildet die unterste Ebene der Config-Hierarchie (Details in [docs/configuration.md](configuration.md)).


---

## 5. MCP-Server & OAuth2-Provider anbinden

Das Design ist in [docs/mcp-code-mode-design.md](mcp-code-mode-design.md) dokumentiert.

- **Zentraler OAuth2-Manager (`internal/auth/`):** `auth.OAuthConfig` unterstützt PKCE (`S256`), `ExtraAuthParams` (z. B. `access_type=offline`, `prompt=consent`) und automatischen Token-Refresh unter Per-Provider-Mutex.
- **MCP-Transports (`internal/mcp/`):** `StdioTransport` (warme Subprozesse über `lifecycleCtx`) und `HTTPTransport` (Streamable HTTP JSON + SSE mit ID-Matching und `TokenProvider`-Bearer-Injektion).
- **Bridge & Presets (`internal/plugins/mcp/`):**
  - `terminal.spawn` Before-Hook injiziert `S0LITE_BRIDGE_URL` und `S0LITE_BRIDGE_TOKEN` in Child-Envs.
  - Endpunkte: `GET /health`, `GET /mcp/servers`, `GET /mcp/servers/{name}/tools`, `POST /mcp/servers/{name}/call`.
  - Neue Env-Presets (analog zu `S0LITE_STITCH_MCP_URL`) werden in `Extension.LoadConfigs()` ergänzt.
- **Tests:** `go test -race ./internal/auth/... ./internal/mcp/... ./internal/plugins/mcp/...`

---

## 6. Erweiterung ohne Rebuild (Zero-Rebuild-Pfad)

Da Go-Binaries keine Laufzeit-`.py`-Drop-in-Plugins wie `a0lite` nachladen, erfolgt die Erweiterung ohne Neukompilierung über drei deklarative Pfade (global unter `~/.s0lite/` oder projektlokal unter `.s0lite/` nach `/trust`):

### 6.1 Prompt-Overrides (`prompts/<name>.md`)
Dateien unter `~/.s0lite/prompts/<name>.md` oder `.s0lite/prompts/<name>.md` überschreiben die eingebetteten Prompts aus `assets/prompts/` (z. B. `system.md`, `context.md`, `skills.md`) beim nächsten Start ohne Rebuild:

```markdown
<!-- .s0lite/prompts/context.md -->
Arbeitskontext: Go 1.26 Single-Binary. Tests immer mit `./scripts/quality-gate.sh --fast` prüfen.
```

### 6.2 Eigene Skills (`skills/<name>/SKILL.md`)
Skills werden beim Start automatisch aus `.s0lite/skills/` (und `~/.s0lite/skills/` sowie `~/.agents/skills/`) erkannt und im `<skills>`-Abschnitt des System-Prompts mit Namen, Pfad und Beschreibung (auf 160 Runen gekürzt) gelistet:

```markdown
---
name: release-check
description: Prüft Changelog, Version und Quality-Gate vor einem Release-Tag.
---

# Release-Check
1. `./scripts/quality-gate.sh --fast` ausführen.
2. `git status --short` auf uncommittete Änderungen prüfen.
```

### 6.3 Externe Tools per MCP & Code-Mode-Bridge (`.s0lite/mcp.json`)
Statt neuer Go-Tool-Implementierungen lassen sich beliebige CLI-/HTTP-Tools als MCP-Server in `.s0lite/mcp.json` (nach `/trust`) oder `~/.s0lite/mcp.json` eintragen. Der Agent ruft sie über die lokale Code-Mode-Bridge (`S0LITE_BRIDGE_URL` + `S0LITE_BRIDGE_TOKEN`) per `curl` im Terminal auf, ohne den System-Prompt mit JSON-Schemas aufzublähen:

```json
{
  "servers": [
    {
      "name": "local-tools",
      "transport": "stdio",
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-filesystem", "."]
    }
  ]
}
```
