# s0lite

Schmaler Terminal-Agent in Go (`go1.26+`) — vollständige Portierung und Go-Optimierung von `a0lite` als Single-Binary ohne externe Modulabhängigkeiten.

## Überblick

- **Single-Binary ohne externe Dependencies:** `go.mod` enthält ausschließlich das eigene Modul `github.com/Sternrassler/s0lite` (Go-Standardbibliothek only).
- **Persistente PTY-Bash-Session:** Echte Linux-PTY-Shells pro Session-ID (`0`, `1`, …), parallele Tool-Ausführung und nicht-blockierender Hintergrundmodus mit Abschlussbenachrichtigung.
- **Erweiterbare Kernel-/Hook-/Plugin-Architektur:** Vollständig hookbare Dispatch-Kette (`Before` / `After` / `Wrap`) über `core.Kernel`, `core.HookRegistry`, `core.CommandRegistry` und `core.PluginRegistry`.
- **Vollständige Session- und Protokollunterstützung:** Interaktive Scrollback-only Terminal-UI, Socket-IPC (`--session`), JSON-Lines-Protokoll (`pipe`), Agent Client Protocol v1 (`acp`) und Self-Update (`s0lite/update`).

## Architektur

```text
cmd/s0lite/                 CLI-Einstieg, Launch-Flags, Verdrahtung aller Core-/Extension-/Plugin-Module
assets/                     Eingebettete Defaults (config.json, prices.json, tips.txt, prompts/*.md) via embed.FS
internal/
  core/                     Kernel, HookRegistry, CommandRegistry, PluginRegistry, Config/.env,
                            Paths/Trust/Flock, Terminal-UI & Sanitization, Version
  llm/                      Streaming-LLM-Client (ChatAPI), Retry-Strategie (WAITS), Tooltext-Fallback, Presets
  usage/                    Exakte USD-Preisberechnung (28-stellige Dezimalarithmetik) & Formatierung
  tools/                    Tool-Registry, Parallel-Dispatch und Step-Tracking
  terminal/                 Linux-PTY-Manager (Sessions, Timeouts, Background-Handling, /terminals)
  chat/                     Chat-Persistenz (<HOME>/chats/<id>/), Scrollback, History, /clear, /resume, /redraw
  agent/                    Agent-Loop (Turn, Continue), System-Prompt-Sections, Opening & Renew
  extensions/               Eingebaute Extensions (Input-Box/Dialoge, Progress, Statusline, Markdown, Paste,
                            Model/Params/Reasoning/Cache, Compact/Context, Usage, Branch, Header/Info, Trust,
                            Cwd, Today, Title, Wait, Steer, Session-IPC, Plugins-Manager, GitHub-Quelle, Background)
  plugins/                  Gebündelte s0lite/*-Plugins (acp, pipe, goal, transcript, image, heal,
                            tips, update, voice, router, review, anthropic, gemini, codex, kimi)
  integration/              Offline-End-to-End-Paritätstests (Mock-LLM, temporäres S0LITE_HOME, Single-Binary)
```

## Gebündelte Plugins

Alle Standardfunktionen sind als gebündelte Plugins in `cmd/s0lite/main.go` registriert und lassen sich bei Bedarf über `/plugins off <name>` bzw. `/plugins on <name>` verwalten:

### Basis- & Extension-Plugins

| Plugin | Aufgabe |
|---|---|
| `terminal` | Persistente PTY-Bash-Sessions und `/terminals` |
| `background` | Überwachung von Hintergrund-Terminals (`agent.more`, Statusline `❯ <n>`) |
| `params` | Request-Body-Parameter pro Provider/Modell (`/params`) |
| `reasoning` | Reasoning-/Thinking-Stufen (`/reasoning`, `/thinking`, `/effort`) |
| `cache` | Prompt-Cache-Tracking für `/context` und Statusline (`cache`) |
| `usage` | Session-Token-Nutzung, exakte USD-Kosten und Provider-Rate-Limits (`input`, `output`, `token_cache`, `cost`, `limits`) |
| `model` | Provider- und Modellauswahl (`/provider`, `/model`) |
| `chat` | Chat-Persistenz, `/clear`, `/redraw`, `/resume`, Cleanup |
| `agent` | Agent-Loop, System-Prompt-Sections und `/continue` |
| `cwd` | Arbeitsverzeichnis-Section (`cwd`), Statusline-Item `cwd` und `/cwd` |
| `branch` | Aktueller Git-Branch für die Statusleiste (`branch`, ohne `git`-Subprozess) |
| `today` | System-Prompt-Section `date` (`YYYY-MM-DD`) |
| `title` | Chat-Titel (`/title`) und Statusline-Item |
| `wait` | Hintergrund-Timer (`/wait`) |
| `commands` | Basis-Commands (`/help`, `/init`, `/cleanup`, `/reload`, `/exit`) |
| `trust` | Projekt-Vertrauensprüfung beim Start und `/trust` |
| `context` | `AGENTS.md`-Hierarchie für den System-Prompt |
| `skills` | Skill-Erkennung aus `skills/<name>/SKILL.md` |
| `compact` | Kontext-Kompaktierung und Token-Breakdown (`/compact`, `/context`) |
| `header` | Session-Start-Header und Config-Root-Hierarchie |
| `info` | Diagnoseausgabe (`/info`) |
| `input` | Scrollback-only Terminal-UI, Dialoge, History und Slash-Menüs |
| `paste` | Langtext-Paste-Marker und Clipboard-Bilder |
| `markdown` | Terminal-Markdown-Rendering |
| `progress` | Turn-/Step-Fortschrittsdarstellung und `/verbosity` |
| `statusline` | Konfigurierbare Statusleiste (`/statusline`) |
| `plugins` | Plugin-Manager (`/plugins`, SemVer-/Dependency-Checks, GitHub-Install) |
| `github` | GitHub-Plugin-Quelle für `plugins.manifest` und `plugins.download` |
| `steer` | Turn-Steering, Warteschlangen, Pause/Stop (`F2`–`F7`/`Esc`), `/pause`, `/stop`, `/message` |
| `session` | Unix-Domain-Socket-IPC (`--session`, `S0LITE_SESSION`, `/sessions`) |

### `s0lite/*`-Plugins (`internal/plugins/`)

| Plugin | Aufgabe |
|---|---|
| `s0lite/acp` | Agent Client Protocol v1 (JSON-RPC 2.0 Router & isolierter Worker, `/acp`) |
| `s0lite/pipe` | Steuerbares JSON-Lines-Protokoll über stdin/stdout (`/pipe`) |
| `s0lite/goal` | Dauerhafte Gesprächsziele mit automatischen Folgerunden (`/goal`) |
| `s0lite/transcript` | Zeitstempel-Tracking und vollständiger Transkript-Viewer (`/transcript`) |
| `s0lite/image` | Bildanhang (`/image <pfad>`) und Refused-Image-Recovery |
| `s0lite/heal` | Automatische Wiederholung bei leeren Modellantworten |
| `s0lite/tips` | Rotierende Nutzungstipps unter laufenden Turns und `/tips` |
| `s0lite/update` | Self-Update mit SHA-256-Prüfung, atomarem Binary-Tausch, Start-Hinweis (`F8` dismiss) und `/update` |
| `s0lite/voice` | Lokales Live-Sprachdiktat über `F5`/`Enter`/`Esc`/`Ctrl+C` (`voice.*` / `S0LITE_VOICE_*`) |
| `s0lite/router` | Flüchtiges Modell-/Reasoning-Routing pro Turn und Tool-Step (`switch_model_tier`, Guards, Statuszeile, `/router`) |
| `s0lite/review` | Unabhängiges Code-Review-Gate (`/review`, Stufen 0–3, Kaskade, Delivery-Guard, `review_scope`, `review_run`, `review_verify`) |
| `s0lite/anthropic` | Anthropic Messages API Adapter & Preset |
| `s0lite/gemini` | Google Gemini API Adapter & Preset |
| `s0lite/codex` | OpenAI Codex Responses API Adapter, Device-Code-Login & Preset |
| `s0lite/kimi` | Kimi Subscription OAuth & Moonshot API Adapter, Usage-Abruf & Preset |

## Installation & Build

Voraussetzung: Go `1.26+` (keine externen Abhängigkeiten).

```bash
# Single-Binary direkt im Repository bauen
go build ./cmd/s0lite

# Alternativ für die Selbst-Update-Erkennung (Kind() == "binary") installieren:
mkdir -p ~/.s0lite/bin
go build -o ~/.s0lite/bin/s0lite ./cmd/s0lite
```

- Befindet sich das ausgeführte Binary unter `~/.s0lite/bin` (bzw. `$S0LITE_HOME/bin`) oder außerhalb eines Git-/Go-Checkouts (ohne `.git` oder `go.mod` im Pfad aufwärts), erkennt `s0lite/update` die Installationsart `"binary"`.
- In einem lokalen Dev-Checkout (`.git` oder `go.mod` am Binary-Pfad aufwärts) liefert `Kind()` immer `""` und `Mode()` stets `"off"`, sodass dort niemals automatisch Updates angeboten oder binär ersetzt werden.

## Startoptionen

```text
s0lite [Startoptionen] [Befehl [Argumente...]]
```

- `--isolated`: Startet einen isolierten Chat mit eigener lokaler `config.json` und `.env` im Chat-Ordner (nicht kombinierbar mit `--session=<id>`).
- `--session=<id>`: Leitet Befehle per Unix-Domain-Socket-IPC an eine laufende Session weiter (`--session=` deaktiviert eine gesetzte `S0LITE_SESSION`-Variable).
- `resume <id> [command]`: Setzt einen gespeicherten Chat fort (und betritt bei alleinigem `resume <id>` oder `resume <id> continue` anschließend die interaktive Session).
- `--version`, `-v`: Zeigt die Version an.
- `--help`, `-h`: Zeigt Startoptionen und alle registrierten Befehle an.

Einzelbefehle können auch direkt beim Start übergeben werden, z. B. `s0lite info`, `s0lite update check`, `s0lite pipe --check`, `s0lite acp` oder `s0lite message "Hallo"`.

## Slash-Commands

| Befehl | Aliase | Beschreibung |
|---|---|---|
| `/help [<command>]` | `/h`, `/?` | Zeigt Startoptionen, alle Befehle oder Detailhilfe |
| `/version` | `/v` | Zeigt die aktuelle `s0lite`-Version an |
| `/info` | — | Zeigt System-, Session-, Modell-, Config-, Plugin- und Skill-Diagnosen |
| `/init [shared]` | — | Legt `extensions/` und `skills/` persönlich oder als vertrautes `.s0lite/` an |
| `/trust [off]` | — | Vertraut Projektordnern ab CWD aufwärts oder entzieht Vertrauen |
| `/cwd [<path>]` | — | Zeigt oder wechselt das Arbeitsverzeichnis inkl. Config-/Terminal-Reload |
| `/provider [<name>]` | — | Zeigt oder wechselt den aktiven LLM-Provider |
| `/model [<id>]` | — | Zeigt oder wechselt das aktive Modell |
| `/params [<path>=<val>]` | — | Zeigt oder setzt Request-Body-Parameter |
| `/reasoning [<level>]` | `/thinking`, `/effort` | Setzt oder zeigt die Reasoning-Stufe (`default`, `none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`) |
| `/clear` | `/new` | Startet einen neuen leeren Chat |
| `/resume [<id> [cmd]]` | — | Listet gespeicherte Chats auf oder setzt einen Chat fort |
| `/redraw` | — | Zeichnet den gespeicherten Chat-Verlauf neu |
| `/cleanup [<days>]` | — | Löscht inaktive Chats älter als `<days>` Tage (Standard: `7`) |
| `/compact [<keep>]` | — | Kompaktiert den Konversationsverlauf |
| `/context [<c> <l>]` | — | Zeigt Token-Nutzung & Breakdown oder setzt `compact`-/`limit`-Schwellen |
| `/title [<text>]` | — | Zeigt oder setzt den Chat-Titel |
| `/transcript` | — | Zeigt das vollständige Gesprächstranskript inkl. Thinking und Tool-Calls |
| `/goal [<args>]` | — | Verwaltet Gesprächsziele (`<text>`, `pause`, `resume`, `finish`, `fail`, `clear`, `edit`, `limit`) |
| `/continue [<reason>]` | — | Setzt die Konversation ohne neue Nutzernachricht fort |
| `/message [--queue] <t>` | — | Sendet eine Nachricht (während laufendem Turn als Steering oder Follow-up) |
| `/pause` | — | Pausiert den laufenden Turn nach Abschluss laufender Tools |
| `/stop` | — | Bricht den laufenden Turn sofort ab |
| `/wait <minutes>` | — | Startet oder löscht (`0`) einen Hintergrund-Timer |
| `/terminals [kill ...]` | `/terminal` | Listet laufende PTY-Sessions auf oder beendet einzelne/`all` |
| `/image <pfad>` | — | Hängt ein Bild (`png`, `jpg`, `jpeg`, `gif`, `webp`) an den nächsten Turn an |
| `/verbosity [<level>]` | `/verbose` | Zeigt oder setzt das Ausgabedetail (`minimal`, `compact`, `default`, `preview`) |
| `/statusline [<args>]` | — | Konfiguriert Elemente und Reihenfolge der Statusleiste |
| `/plugins [<subcmd>]` | `/plugin` | Verwaltet Plugins (`list`, `on`, `off`, `check`, `install`, `update`, `remove`) |
| `/router [<subcmd>]` | — | Zeigt oder steuert das flüchtige Modell-Routing (`status`, `auto`, `hint`, `off`, `set <tier>`, `reset`, `statusline on\|off`) |
| `/review [<subcmd>]` | — | Steuert das Code-Review-Gate (`status`, `mode`, `cascade`, `on`/`off`/`suspend`/`resume`, `run`, `approve`, `verify`) |
| `/tips` | — | Gibt alle geladenen Nutzungstipps zeilenweise aus |
| `/update [check\|-y\|on\|off]` | — | Prüft auf neue Releases, installiert Updates mit SHA-256-Prüfung oder schaltet Auto-Checks um |
| `/sessions` | — | Listet erreichbare laufende Session-IDs auf |
| `/acp [worker]` | — | Startet den Agent Client Protocol v1 JSON-RPC-Server |
| `/pipe [--check]` | — | Startet einen steuerbaren JSON-Lines-Turn über stdin/stdout |
| `/reload` | `/restart` | Startet `s0lite` sauber neu und setzt den aktuellen Chat fort |
| `/exit` | `/quit` | Beendet die Sitzung sauber |

## Konfiguration (`~/.s0lite`, `.s0lite`, `.env`)

- **Basisverzeichnis:** `$S0LITE_HOME` (Standard: `~/.s0lite`).
- **Ladereihenfolge (`config.json`):**
  1. Eingebettete Standardkonfiguration (`assets/config.json`)
  2. `config.json` aktivierter Disk-Plugins
  3. Konfigurations-Roots entlang der Verzeichnishierarchie von der fernsten zur nächsten Ebene:
     - Global: `<HOME>/config/.s0lite/`
     - Projektlokal: `<projekt>/.s0lite/` (ausschließlich wenn `<projekt>` in `<HOME>/trust.json` per `/trust` freigegeben wurde)
     - Persönlich pro Ordner: `<HOME>/config/<pfad>/.s0lite/`
  4. `LocalDir` bei `--isolated` (`<HOME>/chats/<id>/`)
- **Schreibziel:** Konfigurationsänderungen über Befehle schreiben atomar unter `flock` in `Closest()/config.json` (`LocalDir` → nächster persönlicher Ordner → `<HOME>/config/.s0lite`). Projektlokale `.s0lite/`-Ordner werden niemals automatisch beschrieben.
- **`.env`-Dateien:** Werden über dieselbe vertraute Root-Hierarchie geladen und ergänzen fehlende Umgebungsvariablen ohne bereits beim Start gesetzte Variablen (`StartedEnv`) zu überschreiben. Sicherheitskritische Variablen (`HOME`, `S0LITE*`, `LD_*`, `DYLD_*` sowie in Projekt-`.env` u. a. `PATH`, `SHELL`, Proxy-, Zertifikats- und Git-/Laufzeitvariablen) werden blockiert.
- **Kontext & Skills:** `AGENTS.md` (über `context`) und `skills/<name>/SKILL.md` (über `skills`) werden entlang derselben Trust-gesicherten Hierarchie erkannt; Änderungen während einer Session werden von `agent.Renew` nachgeladen, ohne den ursprünglichen System-Prompt zu mutieren.
- **Self-Update (`s0lite/update`):**
  - Konfigurationsschlüssel `"update"`: `"on"` (Default für installierte Release-Binaries) oder `"off"`.
  - Beim ersten interaktiven Session-Start (`kernel.start` mit `input.Asking() == true`) erfolgt im Modus `"on"` eine nicht-blockierende Prüfung gegen `releases/latest/download/release.json` (bzw. GitHub Releases API). Bei neuerer SemVer-Version erscheint `▲ Update available: v<this> -> v<new>, run /update (F8 dismiss)`; `F8` blendet den Hinweis aus und reicht die Taste durch.
  - Vor jedem Binary-Austausch verifiziert `/update` die 64-stellige Hex-SHA-256-Checksumme strikt im Constant-Time-Vergleich, schreibt temporär mit Modus `0755` neben das Ziel-Binary (`Sync` + `Close`), ersetzt atomar per `os.Rename` und startet per Reload neu.
- **Voice-Diktat (`s0lite/voice`):**
  - **Tastenbelegung** (im interaktiven Session-Prompt außerhalb von `KeysOnly`-Dialogen und laufenden Turns):
    - `F5` (Leerlauf): Sichert den aktuellen Eingabeentwurf (`draft`), startet die PCM-Aufnahme (`16000 Hz`, Mono, `s16le`) und pollt ab `3200 Bytes` alle `pollMs` per HTTP `POST` (`?language=<lang>&beam=1`) live in die Eingabebox.
    - `F5` oder `Enter` (während aktiver Aufnahme) sowie Ablauf von `maxSeconds`: Beendet den Recorder sauber (`SIGINT`, Fallback `SIGKILL`), schließt mit `beam=3` ab, setzt `prefix + text` ohne automatisches Absenden und aktiviert einen `400 ms`-Enter-Guard.
    - `Esc` / `Ctrl+C` (während Aufnahme oder Abschluss): Bricht Recorder und laufende HTTP-Requests sofort ab und stellt `draft` wieder her. `F5`-Key-Repeat sowie `F5`/`Enter` während des Abschlusses werden ignoriert.
  - **Konfigurationsschlüssel (`voice` in `config.json`):** `voice.enabled` (`true`), `voice.url` (`http://127.0.0.1:8178/transcribe`), `voice.language` (`de`), `voice.ffmpeg` (`/usr/bin/ffmpeg`), `voice.inputFormat` (`pulse`), `voice.device` (`default`), `voice.maxSeconds` (`120`), `voice.pollMs` (`650`).
  - **Umgebungsvariablen (überschreiben `config.json`):** `S0LITE_VOICE_URL`, `S0LITE_VOICE_LANGUAGE`, `S0LITE_VOICE_DEVICE`, `S0LITE_VOICE_ENABLED` (`true`/`false`/`1`/`0`/`on`/`off`). Deaktivierung wirkt sowohl über `voice.enabled=false` (inkl. Env) als auch über `/plugins off s0lite/voice`.
- **Modell-Router (`s0lite/router`):**
  - **Flüchtiges Laufzeit-Routing ohne Mutation der Benutzer-Basis:** Automatisches Regel-Routing (`Before("agent.turn")`), das LLM-Tool `switch_model_tier` sowie `/router set <tier>` und `/router reset` wirken ausschließlich flüchtig im RAM über `llm.current` (Phase A vor `params` für Provider/Modell, Phase B nach `params` für `reasoning.field` und Tier-`body`). `/model`, `/provider` und `/reasoning` bleiben die unveränderte Benutzer-Basis in `config.json`.
  - **Konfigurationsschlüssel (`router` in `config.json`):**
    - `router.mode`: `"auto"` (Standard, sobald `router.tiers` konfiguriert sind), `"hint"` (nur Hinweise über `input.notes` und Statuszeile, kein automatisches Umschalten) oder `"off"`.
    - `router.autoReset`: `bool` (Standard `true`) — setzt Overrides nach erfolgreichem Turn (`call.Err == nil`) sowie bei `chat.start`/`chat.end` auf `router.resetTier` (nur im Modus `"auto"`, falls auflösbar) bzw. auf die Benutzer-Basis zurück. Bei `autoReset: false` bleibt das zuletzt gesetzte Tier über Folgeturns aktiv (auch wenn ein Folgeprompt keine Regel trifft), bis eine neue Regel greift, `switch_model_tier` umschaltet oder `/router reset` aufgerufen wird.
    - `router.resetTier`: optionaler Tier-Name für den Auto-Reset im Modus `"auto"`.
    - `router.statusline`: `bool` (Standard `true`) — zeigt bei konfigurierten Tiers für den aktiven Provider (bewusst auch im Modus `"off"`, solange das Plugin aktiv und `router.statusline != false` ist) im Session-Prompt (`box == nil || box.Session`) eine separate Statuszeile über `input.above` (Order `10`, nach `StatuslineExtension`) an.
    - `router.tiers`: `<provider>` (exakt, normalisiert oder `"*"`-Fallback) → `<tier>` → `{ model, models, provider, reasoning, description, body }`.
    - `router.rules`: Liste aus `{ tier, match, minLen, maxLen, reason }` (Go-Regexp).
    - `router.guards`: optionale Liste aus `{ tools, pathGlobs, commandPatterns, matchArgs, minTier, order, message }` über `Before("tools.invoke")` (greift nur bei aktivem Router mit konfigurierten Tiers für den aktiven Provider).
  - **Umgebungsvariable & Befehle:** `S0LITE_ROUTER_MODE` (`auto`/`hint`/`off`) überschreibt `router.mode`. `/router auto|hint|off` und `/router statusline on|off` steuern den Laufzeitzustand und speichern `router.mode` bzw. `router.statusline` analog anderen Konfigurationsbefehlen in der aktiven `config.json`. `/router set <tier>` wirkt rein flüchtig im RAM, pausiert das Regel-Routing und wird bei `router.autoReset: true` nach dem nächsten erfolgreichen Turn wieder zurückgesetzt (bei `autoReset: false` bis `/router reset`).
- **Code-Review-Gate (`s0lite/review`):**
  - **Modi (`review.mode` / `S0LITE_REVIEW_MODE`):** `assist` (Standard; `review_scope`, `review_run` und `review_verify` aktiv, kein harter Delivery-Block), `enforce` (harter, strikt fail-closed `Before("tools.invoke")`-Delivery-Guard für Delivery-Kommandos im `terminal`-Tool wie `git push`, `gh pr create|new|merge|ready`, `gh release create|new|upload`, sowie Blockade schreibender `gh api`-Aufrufe, `gh release edit --draft=false`, `gh workflow run`, `gh repo sync`, `gh repo create --push`, `input` an laufende Prozesse und Prüfung des aktuellen Shell-`cwd` sowie Ziel-Refs gegen das `Verify`-Gate), `off` (Review-Tools, System-Prompt-Section und Delivery-Guard deaktiviert).
  - **`/review`-Subcommands:** `/review` / `/review status` (Konfiguration, Kaskade, letzter Scope/Run/Verify), `/review mode assist|enforce|off`, `/review cascade <p1> ...`, `/review on|off|suspend|resume <provider>`, `/review run [<trigger>] [<base>..<head>]`, `/review approve <task-id> <runId>`, `/review verify [<task-id>]`.
  - **Nachweisablage (`review.recordDir`):** `home` (Standard: `<S0LITE_HOME>/reviews/<repo-id>/<task-id>/runs/<runId>/`) oder `repo` (projektlokal unter `docs/reviews/<task-id>/runs/<runId>/`, mit integritätsgeprüfter Artefakt-Folgecommit-Ausnahme im `Verify`-Gate).
  - **Grenzen des Delivery-Guards (`enforce`):** Der Guard entpackt gängige Kommando-Wrapper (`env`, `command`, `exec`, `nohup`, `builtin`, `time`, `timeout`, `nice`, `ionice`, `stdbuf`, `sudo`, `doas`, `chronic`, `unbuffer`, `setsid`, `eatmydata`), prüft Kommando-Ausführer und Inline-Interpreter (`xargs`, `find -exec`/`-execdir`/`-ok`, `watch`, `script -c`, `flock`, `ssh`, `su`/`runuser`/`sg`, `entr`, `parallel`, `python`/`perl`/`ruby`/`node`/`bun`/`deno`/`php`/`lua`/`awk`/`Rscript`/`julia` sowie generischen Argument-/Heredoc-/Pipe-Fallback inkl. Interpreter-Erkennung für nicht explizit gelistete Kommandos; reine Lese-/Suchwerkzeuge wie `grep`, `rg` ohne `--pre`/`--hostname-bin`, `cat`, `head`, `tail`, `wc`, `ls` sind ausgenommen), prüft kommando-ausführende Git-Builtins und Transportoptionen (`rebase -x`/`--exec`, `submodule foreach`, `bisect run`, `grep -O`/`--open-files-in-pager` inkl. Abkürzungen, `difftool`, `mergetool`, `--receive-pack`/`--exec`/`--upload-pack`/`-u` inkl. Abkürzungen, `ext::`-/`fd::`-URLs, `--recurse-submodules` außer `no`/`check`, `--follow-tags`), löst Inline- (`git -c alias.*`) und konfigurierte Git-Aliase rekursiv auf (harmlose Aliase mit nachgelagerten Befehlen wie `git co && git status` oder nach literalem `cd ... &&` bleiben erlaubt; `!`-Shell-Aliase, Zyklen, vorgelagerte Nicht-`cd`-Befehle, `cd`-Verkettungen ohne `&&` sowie Kommando-/Prozess-Substitutionen vor oder in konfigurierten Git-Aliasen werden blockiert), prüft zum Push-Zeitpunkt effektive Push- sowie repo-lokale und Worktree-Konfiguration inkl. Includes (`push.default`, `push.recurseSubmodules`, `submodule.recurse`, `push.followTags`, `remote.<name>.push`/`.mirror`/`.receivepack`, kommando-ausführende Schlüssel in `.git/config`, `.git/config.worktree` und deren Includes wie `core.sshCommand`/`core.hooksPath` sowie ausführbare `.git/hooks/pre-push`-Skripte ohne `--no-verify`) und blockiert zustandsverändernde Shell-/Alias-/Config-Konstrukte (`alias`, `enable`, `hash -p`, Funktionsdefinitionen, `trap`, `set -a`, `source`/`.`, Shell-Hintergrundjobs mit `&` sowie asynchrone Coprozesse mit `coproc`, Mutationen an `HOME`/`XDG_CONFIG_HOME`/`GIT_*`/`GH_*`/`PATH`/`PAGER`/`EDITOR`/`VISUAL`/`SSH_ASKPASS` sowie interaktiver Shell-/Integer-Variablen wie `PROMPT_COMMAND`/`PS0`–`PS4`/`MAIL`/`MAILPATH`/`MAILCHECK` inkl. `export`/`declare`/`unset`/`read`/`printf -v`/`mapfile`/`readarray`/`getopts`/`for`-Schleifen, `git config` für `alias.*`, `push.*`, `submodule.recurse`, `protocol.*` sowie `git config`/`git -c` für `push.*`, `submodule.recurse`, `protocol.*` und kommando-ausführende Schlüssel wie `core.pager`/`pager.*`/`core.editor`/`sequence.editor`/`core.fsmonitor`/`diff.external`/`credential.helper`/`filter.*`/`gpg.program`/`core.askPass`, `gh alias set`). Bekannte Einschränkung: Im Modus `enforce` sind Datei-/FD-Eingabeumleitungen an `read`/`mapfile`/`readarray` (z. B. `read -r v < VERSION` oder umschließende Blöcke/Schleifen wie `while read ...; done < file`) sowie `exec` mit Eingabeumleitung (`exec < f`, auch über Wrapper oder in Blöcken) fail-closed blockiert; Here-Strings (`<<<`) und unbeteiligte umgeleitete Blöcke (z. B. `{ sort; } < f; read -r x <<< hi`) bleiben nutzbar. Umgebungs- und Git-Config-Prüfungen basieren auf der Prozessumgebung von `s0lite`, nicht auf Laufzeit-Mutationen einer zuvor außerhalb von `enforce` (z. B. unter `assist`/`off` oder bei deaktiviertem Plugin) gestarteten PTY-Shell; beim Wechsel nach `enforce` empfiehlt sich daher ein Shell-Reset (`/terminals kill all` bzw. `reset=true`). Bei `gh pr create`/`gh release create` prüft das `Verify`-Gate offline gegen lokale Git-Refs (`--head`/`--target` bzw. lokalen Tag/`HEAD` inkl. lokalem Tag-vs-`--target`-Konflikt-Check); ohne Netzwerkabfrage können bereits auf GitHub abweichende Remote-Branches oder vorbestehende Remote-Tags nicht verifiziert werden. Unbekannte `git`-Subkommandos ohne Alias sowie sämtliche `git-*`-Dashed-Formen außerhalb der Nicht-Delivery-Allowlist (inkl. externer Tools wie `git-lfs`, `git-crypt` oder `git-filter-repo` sowie nicht gelisteter Git-Builtins) werden fail-closed blockiert; die Allowlist (`isKnownNonDeliveryGitBuiltin`) ist bei neuen Git-Versionen zu pflegen. Inline-Code in Skript-Interpretern wird auf Delivery-Muster sowie Prozess-Start-APIs (`os.system`, `subprocess`, `child_process`, `system`, `popen` usw.) fail-closed geprüft; tief obfuskierte bzw. dynamisch zur Laufzeit zusammengesetzte Aufrufe sowie beliebige opake Skriptdateien oder Binaries (z. B. `./deploy.sh`), die Delivery-Befehle indirekt intern aufrufen, liegen naturgemäß außerhalb der statischen Befehlsanalyse.

- **Statuszeile (`statusline`, `branch`, `usage`):**
  - **Items:** Neben den bestehenden Elementen (`cwd`, `model`, `context`, `wait`, `terminals`, `title`, `goal`, optional `cache`) stellt `branch` den aktuellen Git-Branch (`branch`, via symlinksicherem `os.Root`-Lesen ohne `git`-Subprozess) und `usage` dauerhaft die Sitzungssummen und Provider-Limits bereit: `input` (`↓`), `output` (`↑`), `token_cache` (`⟲ read[+write]`), `cost` (`¤` in USD mit deutschem Komma) und `limits` (`⏱ 5h:…% Wk:…%` aus `anthropic`, `codex` und `kimi`). Sortierung und Ausblendung erfolgen über `status.order` und `status.off` bzw. `/statusline`.
  - **Konfigurationsschlüssel `pricing` (`config.json`):** Optionaler Override auf die eingebettete Preistabelle (`assets/prices.json`) in zwei Formen:
    1. Modellweise Kurzform `pricing.<model-id>`: `{ "input", "cache_read", "cache_write_short", "cache_write_long", "output", "provider", "valid_from", "service_mode", "context" }` (Zahlenwerte pro 1M Tokens in USD).
    2. Vollständige Tabellenform `pricing.models`: Liste vollständiger Modelleinträge analog `assets/prices.json` (`id`, `provider`, `aliases`, `source_url`, `retrieved_at`, `prices`).
  - **Hook-Vertrag `llm.rate_limits`:** Synchrone Abfrage aktueller Provider-Rate-Limits durch `UsageExtension` mit den Argumenten `(Provider llm.Provider, Model string, handled *bool)`. Ein Handler liefert `*llm.RateLimits` als Ergebnis zurück; setzt er `*handled = true` bei Rückgabe `nil` (z. B. nach Logout oder Wechsel auf API-Key bei Kimi), löscht `UsageExtension` zwischengespeicherte Limits.

## Entwickler-Verifikation

Alle Prüfungen laufen vollständig offline ohne Netzwerkaufrufe:

```bash
gofmt -l .
go vet ./...
go test ./...
go test -race ./...
go build ./cmd/s0lite
```
