# s0lite Benutzerhandbuch

`s0lite` ist ein schlanker, erweiterbarer Terminal-Agent für LLM-gestützte Softwareentwicklung. Dieses Handbuch deckt Installation, Erstkonfiguration, die wichtigsten Befehle im Alltag, die Statuszeile und typische Fehlerbilder ab.

---

## 1. Installation & Start

Unterstützte Zielplattform ist aktuell **Linux (`amd64`/`arm64`)** (vorgebaute Release-Binaries über GitHub Releases bzw. `scripts/install.sh`). Voraussetzung für den Build aus den Quellen ist **Go 1.26+** (keine externen Modulabhängigkeiten); zur Laufzeit benötigt das fertige Binary nur eine Shell (`bash`).

> **Empfehlung zur Token- und Kostensenkung (`python3`):** `s0lite` funktioniert auch auf Systemen ohne Python (das Modell weicht dann automatisch auf Standard-Shell-Tools wie `awk`, `sed`, `grep` oder `jq` aus). Ist `python3` auf dem Zielsystem vorhanden, kann der Agent Datenfilterung, JSON-Verarbeitung und komplexe/mehrzeilige Datei-Edits jedoch in einem einzigen Code-Block statt über mehrere fehleranfällige Shell-Versuche ausführen – das reduziert Roundtrips, senkt den Tokenverbrauch und vermeidet unnötige Rohdaten im Kontext. Große `terminal`-Ausgaben über `4000` Zeichen lagert `s0lite` zudem automatisch in eine Session-Tempdatei aus (Spill-to-File) und hält nur eine kompakte Vorschau + Dateipfad im Kontext; beim Session-Ende werden die Tempdateien automatisch bereinigt (konfigurierbar über `terminal.spillChars` / `S0LITE_TERMINAL_SPILL_CHARS`).

```bash
# Für Self-Update-Erkennung (Kind() == "binary") nach ~/.s0lite/bin bauen:
mkdir -p ~/.s0lite/bin
go build -o ~/.s0lite/bin/s0lite ./cmd/s0lite

# Oder direkt in $GOBIN installieren:
go install ./cmd/s0lite
```

- Liegt das Binary unter `~/.s0lite/bin` (bzw. `$S0LITE_HOME/bin`) oder außerhalb eines Git-/Go-Checkouts, ist das automatische Update-Checking (`s0lite/update`) aktiv.
- In einem lokalen Dev-Checkout (`.git` oder `go.mod` im Pfad aufwärts) bleibt Self-Update deaktiviert.

### Häufige Startoptionen

```text
s0lite [Startoptionen] [Befehl [Argumente...]]
```

| Option / Aufruf | Wirkung |
|---|---|
| `s0lite` | Startet eine interaktive Session im aktuellen Verzeichnis |
| `s0lite --isolated` | Startet einen isolierten Chat mit eigener lokaler `config.json` und `.env` |
| `s0lite --session=<id>` | Sendet Befehle per Unix-Domain-Socket-IPC an eine laufende Session |
| `s0lite resume <id> [cmd]` | Setzt einen gespeicherten Chat fort |
| `s0lite -v` / `--version` | Zeigt die Version an |
| `s0lite -h` / `--help` | Zeigt Startoptionen und alle registrierten Befehle |

Einzelbefehle funktionieren auch nicht-interaktiv, z. B. `s0lite info`, `s0lite update check`, `s0lite pipe --check`, `s0lite acp` oder `s0lite message "Hallo"`.

---

## 2. Provider einrichten

`s0lite` unterstützt mehrere Provider parallel (`anthropic`, `codex`, `gemini`, `kimi` sowie OpenAI-kompatible Endpunkte):

- **API-Keys:** Über Umgebungsvariablen oder `.env` in `~/.s0lite/config/.s0lite/.env` setzen.
- **OAuth / Device-Code:** Für `codex` (OpenAI Codex Subscription) und `kimi` (Kimi Subscription) stehen interaktive Login-Flows über `/provider` bzw. beim ersten Aufruf bereit.
- **Wechseln zur Laufzeit:**
  - `/provider [<name>]` — Provider anzeigen oder wechseln
  - `/model [<id>]` — Modell anzeigen oder wechseln
  - `/reasoning [<level>]` — Reasoning-Tiefe setzen (`default`, `none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`)

---

## 3. Die wichtigsten Slash-Commands im Alltag

`s0lite` bringt über 30 Slash-Commands mit. Im Alltag reichen meist diese Gruppen:

### Täglicher Kern

| Befehl | Aliase | Zweck |
|---|---|---|
| `/clear` | `/new` | Neuen leeren Chat starten (setzt auch Session- & Review-Kosten zurück) |
| `/resume [<id>]` | — | Gespeicherte Chats auflisten oder fortsetzen |
| `/compact [<keep>]` | — | Verlauf kompaktieren, wenn das Kontextfenster voll wird |
| `/model [<id>]` | — | Aktives Modell wechseln |
| `/reasoning [<lvl>]` | `/thinking`, `/effort` | Reasoning-Stufe anpassen |
| `/pause` / `/stop` | — | Laufenden Turn pausieren bzw. sofort abbrechen |
| `/continue [<grund>]` | — | Konversation ohne neue Nutzernachricht fortsetzen |
| `/cwd [<pfad>]` | — | Arbeitsverzeichnis wechseln inkl. Config-/Terminal-Reload |
| `/info` | — | System-, Modell-, Config-, Plugin- und Skill-Diagnose anzeigen |
| `/help [<cmd>]` | `/h`, `/?` | Befehlsübersicht oder Detailhilfe |
| `/exit` | `/quit` | Sitzung sauber beenden |

### Workflow-spezifische Befehle

| Befehl | Zweck |
|---|---|
| `/router [<subcmd>]` | Flüchtiges Auto-Model-Tiering steuern (`status`, `auto`, `hint`, `off`, `set <tier>`, `reset`, `statusline on\|off`) |
| `/review [<subcmd>]` | Code-Review-Gate steuern (`status`, `mode assist\|enforce\|off`, `cascade`, `run`, `verify`, `approve`) |
| `/goal [<args>]` | Gesprächsziele verfolgen (`<text>`, `pause`, `resume`, `finish`, `fail`, `clear`) |
| `/trust [off]` | Projektlokalem `.s0lite/`-Ordner ab CWD aufwärts vertrauen oder Vertrauen entziehen |
| `/plugins [<subcmd>]` | Plugins verwalten (`list`, `on`, `off`, `check`, `install`, `update`, `remove`) |
| `/update [check\|-y\|on\|off]` | Updates mit SHA-256-Prüfung suchen/installieren |

### Weitere / Nischen-Befehle

- **Kontext & Verlauf:** `/context`, `/title`, `/redraw`, `/transcript`, `/cleanup [<days>]`
- **Steuerung & Tools:** `/message [--queue] <t>`, `/params [<k>=<v>]`, `/wait <min>`, `/terminals [kill ...]`, `/image <pfad>`
- **Anzeige & Automatisierung:** `/verbosity`, `/statusline`, `/tips`, `/sessions`, `/acp`, `/pipe`, `/init [shared]`, `/reload`

---

## 4. Statuszeile lesen

Am unteren Rand der interaktiven Session zeigt die Statuszeile laufend Kontext, Nutzung und Limits:

| Element | Bedeutung | Beispiel |
|---|---|---|
| `cwd` / `branch` | Arbeitsverzeichnis & aktueller Git-Branch | `s0lite (main)` |
| `context` | Belegte Kontext-Tokens & Füllgrad in `%` | `⊞ 82K (41%)` |
| `input` / `output` | Gesendete & empfangene Session-Tokens | `↓ 120K ↑ 8.4K` |
| `token_cache` | Cache-Reads (und Cache-Anteil an Input+Cache) | `⟲ 64M (93%)` |
| `cost` | Session-Kosten; sobald Reviews laufen getrennt als `<session>/<review>` | `¤ 20,29 $/< 0,01 $` |
| `limits` | Verbrauchte Provider-Kontingente | `⏱ 5h:23% Wk:49%` |

Reihenfolge und Sichtbarkeit lassen sich über `/statusline` sowie `status.order` / `status.off` in `config.json` anpassen (siehe [Konfigurationsreferenz](configuration.md)).

---

## 5. Voice-Diktat (`s0lite/voice`)

Voraussetzung ist ein lokaler Transkriptions-Server (Einrichtung im Hintergrund: [docs/voice-server.md](voice-server.md); optionales Desktop-Hilfsmittel zur Statusanzeige und Steuerung: [System-Tray-Applet](voice-server.md#6-system-tray-applet-status-start-stop-restart) unter `scripts/s0lite-voice-applet.py`).

Im interaktiven Prompt (außerhalb von `KeysOnly`-Dialogen und laufenden Turns):

- **`F5` (Leerlauf):** Sichert aktuellen Entwurf, startet PCM-Aufnahme (`16000 Hz`, Mono) und transkribiert fortlaufend in die Eingabebox.
- **`F5` oder `Enter` (Aufnahme aktiv):** Beendet die Aufnahme sauber, finalisiert mit `beam=3` und übernimmt den Text ohne sofortiges Absenden (`400 ms`-Enter-Guard).
- **`Esc` oder `Ctrl+C`:** Bricht Aufnahme/Transkription ab und stellt den vorherigen Entwurf wieder her.

---

## 6. Eigene Prompts anpassen

Alle eingebauten Prompts (`system.md`, `compaction.md`, `steer.md`, `goal.md` usw.) lassen sich ohne Rebuild überschreiben:

- **Global:** `~/.s0lite/config/.s0lite/prompts/<name>.md`
- **Projektlokal (nach `/trust`):** `<projekt>/.s0lite/prompts/<name>.md`
- **Isolierte Session (`--isolated`):** `~/.s0lite/chats/<id>/prompts/<name>.md`

Welcher Prompt in welcher Phase geladen wird, ist im [Prompt-Lifecycle der Architektur](architecture.md#6-prompt-lifecycle-assetsprompts) beschrieben.

---

## 7. Typische Probleme & Lösungen

- **Kostenanzeige zeigt `unbekannt` (z. B. `20,19 $/unbekannt`):** Das verwendete Modell fehlt in der Preistabelle. Lösung: Alias oder Preiseintrag unter `pricing` in `config.json` ergänzen (siehe [Konfigurationsreferenz](configuration.md)) oder in `assets/prices.json` nachtragen.
- **Projektlokale `.s0lite/`-Config oder `AGENTS.md` wird ignoriert:** Der Projektordner ist noch nicht freigegeben. Mit `/trust` im Projektverzeichnis freigeben.
- **`git push` / `gh pr` wird im `terminal`-Tool blockiert:** `s0lite/review` läuft im `enforce`-Modus und erwartet ein bestandenes `review_verify` auf dem aktuellen `HEAD`. Mit `/review status` prüfen oder `/review mode assist` wechseln.
- **Self-Update meldet nichts im Dev-Checkout:** Gewollt — sobald `.git` oder `go.mod` über dem Binary liegt, deaktiviert `s0lite/update` Updates automatisch.


---

## 8. MCP-Server & Code-Mode nutzen

1. **Einrichten:** Server global in `~/.s0lite/mcp.json` (`0600`) oder projektlokal in `.s0lite/mcp.json` (erfordert `/trust`) hinterlegen. Nach Änderungen in einer laufenden Session `/reload` ausführen.
2. **Status & Tools prüfen:**
   - `/mcp status` — zeigt Status und URL der lokalen Bridge (`127.0.0.1`).
   - `/mcp servers` — listet konfigurierte Server inkl. Trust-Status (`trusted` / `untrusted`).
   - `/mcp tools <server>` — ruft die verfügbaren Tools des Servers ab.
3. **OAuth2-Login (für HTTP-Server mit `oauth`-Block):**
   - `/mcp login <server>` öffnet den Browser für PKCE-Login; `/mcp logout <server>` löscht das lokale Token.
4. **Code-Mode im Terminal:** Im Terminal-Tool stehen `S0LITE_BRIDGE_URL` und `S0LITE_BRIDGE_TOKEN` bereit, z. B.:
   ```bash
   curl -sS -H "Authorization: Bearer $S0LITE_BRIDGE_TOKEN"      "$S0LITE_BRIDGE_URL/mcp/servers/<server>/tools"
   ```
