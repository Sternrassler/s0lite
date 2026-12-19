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
