# Konfigurationsreferenz (`~/.s0lite`, `.s0lite`, `.env`)

Diese Referenz beschreibt Verzeichnishierarchie, Ladereihenfolge, Vertrauensgrenzen sowie die Konfigurationsschlüssel der einzelnen Module.

---

## 1. Verzeichnisse & Ladereihenfolge (`config.json`)

Basisverzeichnis ist `$S0LITE_HOME` (Standard: `~/.s0lite`).

`config.json` wird in folgender Reihenfolge zusammengeführt (spätere Ebenen überschreiben frühere):

1. Eingebettete Standardkonfiguration (`assets/config.json`)
2. `config.json` aktivierter Disk-Plugins
3. Konfigurations-Roots entlang der Verzeichnishierarchie von der fernsten zur nächsten Ebene:
   - **Global:** `<S0LITE_HOME>/config/.s0lite/`
   - **Projektlokal:** `<projekt>/.s0lite/` (nur aktiv, wenn `<projekt>` in `<S0LITE_HOME>/trust.json` per `/trust` freigegeben wurde)
   - **Persönlich pro Ordner:** `<S0LITE_HOME>/config/<pfad>/.s0lite/`
4. `LocalDir` bei `--isolated` (`<S0LITE_HOME>/chats/<id>/`)

**Schreibziel:** Konfigurationsbefehle (`/model`, `/provider`, `/router`, `/review` usw.) schreiben atomar unter `flock` in `Closest()/config.json` (`LocalDir` → nächster persönlicher Ordner → `<S0LITE_HOME>/config/.s0lite`). Projektlokale `.s0lite/`-Ordner werden niemals automatisch beschrieben.

---

## 2. Umgebungsvariablen & `.env`-Sicherheit

`.env`-Dateien werden entlang derselben vertrauten Root-Hierarchie geladen und ergänzen fehlende Variablen, ohne beim Start bereits gesetzte Variablen (`StartedEnv`) zu überschreiben.

- **Blockierte Variablen:** Sicherheitskritische Namen (`HOME`, `S0LITE*`, `LD_*`, `DYLD_*` sowie in Projekt-`.env` u. a. `PATH`, `SHELL`, Proxy-, Zertifikats- und Git-/Laufzeitvariablen) werden aus `.env` ignoriert.
- **PTY-Isolation:** Über `.env` oder `SetEnv` injizierte Variablen werden beim Starten von Shell-Kindprozessen (`SpawnPTY`) per `core.SanitizedChildEnv` wieder herausgefiltert, damit Provider-Secrets nicht an Shell-Tools abfließen.

---

## 3. Chat-Persistenz, Datenschutz & Kontext

- **`chat.redact_secrets`** (`bool`, Default `true`): Redigiert erkannte API-Keys, Tokens, JWTs, PEM-Schlüssel und Secret-Zuweisungen vor dem Schreiben von `messages.jsonl`, `scrollback.jsonl`, `inputs.json` und `meta.json` zu `[REDACTED]`.
- **`chat.retention_days`** (`int`, optional, `> 0`): Bereinigt beim Start (`kernel.start`) automatisch ältere inaktive Chat-Ordner.
- **Kontext & Skills:** `AGENTS.md` (über `context`) und `skills/<name>/SKILL.md` (über `skills`) werden entlang derselben Trust-gesicherten Hierarchie erkannt. Änderungen während einer Session lädt `agent.Renew` nach, ohne den ursprünglichen System-Prompt zu mutieren.

---

## 4. Statuszeile & Preistabelle (`status`, `pricing`)

- **Statuszeilen-Items:** `cwd`, `branch` (symlinksicheres `os.Root`-Lesen ohne `git`-Subprozess), `model`, `context` (`⊞ 82K (41%)`), `wait`, `terminals`, `title`, `goal`, `input` (`↓`), `output` (`↑`), `token_cache` (`⟲ read[+write] (XX%)`), `cost` (`¤ <session>` bzw. `¤ <session>/<review>`), `limits` (`⏱ 5h:…% Wk:…%` aus `anthropic`, `codex`, `kimi`), optional `cache`.
- **`status.order` / `status.off`:** Steuern Reihenfolge und Ausblendung (alternativ über `/statusline`).
- **`pricing` (Override auf `assets/prices.json`):**
  1. **Kompaktform `pricing.<provider>.<model>`:** `{ input, output, cache_read?, cache_write?, cache_write_long?, long_context_threshold?, long_input?, long_output? }` in USD pro 1M Tokens.
  2. **Tabellenform `pricing.models`:** Liste vollständiger Modelleinträge analog `assets/prices.json` (`id`, `provider`, `aliases`, `source_url`, `retrieved_at`, `prices`).

---

## 5. Modell-Router (`s0lite/router`)

Automatisches Regel-Routing (`Before("agent.turn")`), das LLM-Tool `switch_model_tier` sowie `/router set <tier>` wirken ausschließlich flüchtig im RAM über `llm.current` (Phase A vor `params` für Provider/Modell, Phase B nach `params` für `reasoning.field` und Tier-`body`). `/model`, `/provider` und `/reasoning` bleiben die unveränderte Benutzer-Basis in `config.json`.

- **`router.mode`:** `"auto"` (Standard bei konfigurierten `router.tiers`), `"hint"` (nur Hinweise über `input.notes` & Statuszeile) oder `"off"`.
- **`router.autoReset`:** `bool` (Default `true`) — setzt Overrides nach erfolgreichem Turn (`call.Err == nil`) sowie bei `chat.start`/`chat.end` auf `router.resetTier` (im Modus `"auto"`, falls auflösbar) bzw. auf die Benutzer-Basis zurück.
- **`router.resetTier`:** Optionaler Tier-Name für den Auto-Reset im Modus `"auto"`.
- **`router.statusline`:** `bool` (Default `true`) — zeigt im Session-Prompt eine eigene Statuszeile über `input.above` (Order `10`).
- **`router.tiers`:** `<provider>` (exakt, normalisiert oder `"*"`-Fallback) → `<tier>` → `{ model, models, provider, reasoning, description, body }`.
- **`router.rules`:** Liste aus `{ tier, match, minLen, maxLen, reason }` (Go-Regexp).
- **`router.guards`:** Optionale Liste aus `{ tools, pathGlobs, commandPatterns, matchArgs, minTier, order, message }` über `Before("tools.invoke")`.
- **Env & Befehle:** `S0LITE_ROUTER_MODE` (`auto`/`hint`/`off`) überschreibt `router.mode`. `/router auto|hint|off` und `/router statusline on|off` speichern persistent; `/router set <tier>` wirkt nur flüchtig im RAM.

---

## 6. Code-Review-Gate (`s0lite/review`)

- **`review.mode` / `S0LITE_REVIEW_MODE`:**
  - `assist` (Default): `review_scope`, `review_run` und `review_verify` aktiv, kein Delivery-Block.
  - `enforce`: Zielgebundener, fail-closed `Before("tools.invoke")`-Delivery-Guard für `terminal`-Kommandos wie `git push`, `git-push`, `gh pr create|merge|ready`, `gh release create|upload`, `input` an laufende Prozesse, unbekannte `git`-Subkommandos ohne Alias, `git --exec-path` sowie geschützte Variablen (`HOME`, `XDG_CONFIG_HOME`, `GIT_*`).
  - `off`: Review-Tools, System-Prompt-Section und Delivery-Guard deaktiviert.
- **`review.recordDir`:** `home` (Default: `<S0LITE_HOME>/reviews/<repo-id>/<task-id>/runs/<runId>/`) oder `repo` (`docs/reviews/<task-id>/runs/<runId>/`).
- **`/review`-Subcommands:** `/review` / `status`, `mode assist|enforce|off`, `cascade <p1> ...`, `on|off|suspend|resume <provider>`, `run [<trigger>] [<base>..<head>]`, `approve <task-id> <runId>`, `verify [<task-id>]`.

> Siehe auch das Ablaufdiagramm in [docs/architecture.md](architecture.md#4-review-gate--delivery-guard) ([Interaktives Review-Gate-Diagramm](diagrams/review-gate.html)).

---

## 7. Self-Update & Voice-Diktat

### Self-Update (`s0lite/update`)
- **`update`:** `"on"` (Default für installierte Release-Binaries) oder `"off"`.
- Beim ersten interaktiven Session-Start (`input.Asking() == true`) prüft das Plugin nicht-blockierend `releases/latest/download/release.json`. Bei neuerer Version erscheint `▲ Update available: v<this> -> v<new>, run /update (F8 dismiss)`.
- `/update` prüft die 64-stellige Hex-SHA-256-Checksumme im Constant-Time-Vergleich, schreibt temporär (`0755`, `Sync` + `Close`), ersetzt atomar per `os.Rename` und startet per Reload neu.

### Voice-Diktat (`s0lite/voice`)
- **`voice`-Schlüssel in `config.json`:** `voice.enabled` (`true`), `voice.url` (`http://127.0.0.1:8178/transcribe`), `voice.language` (`de`), `voice.ffmpeg` (`/usr/bin/ffmpeg`), `voice.inputFormat` (`pulse`), `voice.device` (`default`), `voice.maxSeconds` (`120`), `voice.pollMs` (`650`).
- **Umgebungsvariablen (überschreiben `config.json`):** `S0LITE_VOICE_URL`, `S0LITE_VOICE_LANGUAGE`, `S0LITE_VOICE_DEVICE`, `S0LITE_VOICE_ENABLED` (`true`/`false`/`1`/`0`/`on`/`off`).


---

## 8. Terminal & Spill-to-File

- **`terminal.spillChars` / `S0LITE_TERMINAL_SPILL_CHARS`:** Schwellenwert in Zeichen (Default `4000`), ab dem große `terminal`-Ausgaben automatisch in eine Session-Tempdatei (`/tmp/s0lite-out-*/out-*.txt`) ausgelagert werden. Im LLM-Kontext erscheinen nur Dateipfad, Zeilen-/Zeichen-/Byte-Zahl sowie Anfang und Ende (je `1000` Zeichen); das Modell kann Details bei Bedarf gezielt per `grep`/`sed` nachlesen.
- Werte `<= 0` deaktivieren Spill-to-File (Rückfall auf das `20000`-Zeichen-Limit).
- Ausgelagerte Tempdateien werden beim Session-Ende (`chat.end`) automatisch gelöscht.


---

## 9. MCP-Server & Code-Mode-Bridge (`mcp.json`, OAuth2)

`s0lite` lädt MCP-Server-Konfigurationen in fester Reihenfolge:
1. **Global (`~/.s0lite/mcp.json`):** Automatisch `trusted`, gilt für alle Projekte.
2. **Projektlokal (`<cwd>/.s0lite/mcp.json`):** Nur aktiv nach Freigabe über `/trust` (darf globale Server sonst nicht überschreiben).
3. **Stitch-Env-Preset:** `S0LITE_STITCH_MCP_URL` (optional mit `S0LITE_STITCH_OAUTH_CLIENT_ID` und `S0LITE_STITCH_OAUTH_CLIENT_SECRET`).

### Beispiel `~/.s0lite/mcp.json` (`0600`)

```json
{
  "servers": [
    {
      "name": "google-workspace",
      "transport": "stdio",
      "command": "uvx",
      "args": ["workspace-mcp", "--single-user"],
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

- **Token-Speicher:** OAuth-Tokens werden mit `0600`-Rechten unter `~/.s0lite/tokens/<ProviderID>.json` abgelegt.
