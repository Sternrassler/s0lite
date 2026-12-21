# Architektur- und Umsetzungsplan: Reviewer-Plugin `s0lite/review`

**Status:** Umgesetzt (2026-12-21 geprüft — historischer Architekturentwurf; Produktivstand in `internal/plugins/review/`)
**Ziel-Repository:** `/home/ix/vscode/Agents/s0lite` (Go 1.26+, Single-Binary, Go-Standardbibliothek only)
**Autor-Kontext:** Entwurf auf Basis des realen `s0lite`-Quellcodes; alle 4 zentralen Designentscheidungen fixiert.

---

## 1. Zielbild & Abkopplung vom Brain

`s0lite` erhält ein gebündeltes Plugin `s0lite/review` (`internal/plugins/review/`), das kaskadierte Review-Governance (Stufen 0–3, Anbieterunabhängigkeit, Provider-Kaskade, Fallback, Re-Review, Evidenz-Gate) eigenständig und konfigurierbar direkt in `s0lite` abbildet.

- **Brain-Entkopplung:** Das Plugin kennt kein externes Brain-Repository. Alle Regeln, Provider-Kaskaden, Schwellenwerte, Trigger-Profile und Guards werden über `config.json` (Sektion `"review"`) und `/review`-Befehle konfiguriert.
- **Kein eigenes Modell nötig:** `s0lite` tritt nur als Single-Writer-Host auf und nutzt ausschließlich die bereits in `s0lite` konfigurierten/registrierten Provider (`codex`, `gemini-oauth`/`gemini`, `kimi`, `anthropic`, `openai`, `deepseek`, `openrouter`, `custom`/Azure usw.) als Reviewer.
- **NFR-Leitplanken:** Go 1.26+, keine externen Go-Modulabhängigkeiten (`go.mod` bleibt stdlib-only), deutschsprachige Ausgaben/Doku, keine Secrets in Git/Logs/Records, vollständig offline testbar (`go test -race ./...`).

## 2. Verbindliche Nutzerentscheidungen (Fixiert)

1. **Transport in Version 1 (`native` + erweiterbares Interface):** Version 1 implementiert ausschließlich `transport: "native"` über `s0lite`s eingebaute Provider-Adapter. Intern wird `ReviewerTransport` getrennt, sodass ein späterer `transport: "cli"`-Adapter ohne Umbau ergänzt werden kann.
2. **Nachweis-Ablage (`recordDir`):** Standard ist `"home"` (`$S0LITE_HOME/reviews/<repo-id>/<task-id>/runs/<runId>/`). Über `review.recordDir: "repo"` (reserviertes Verzeichnis `docs/reviews`) sind projektlokale Nachweise unter `docs/reviews/<task-id>/runs/<runId>/` optional umschaltbar; beliebige freie Pfade sind nicht zulässig.
3. **Standard-Modus (`review.mode`):** Default ist `"assist"`. Mit `/review mode enforce` (oder `config.json` / `S0LITE_REVIEW_MODE=enforce`) wird der harte Delivery-Guard aktiviert; `"off"` schaltet das Plugin inaktiv.
4. **Read-only-Werkzeuge für den nativen Reviewer:** Der Reviewer erhält Diff/Manifest direkt im Prompt **plus** einen eng begrenzten, rein lesenden Go-Werkzeugsatz (`review_read_file`, `review_list_files`, `review_grep`) mit durchgängigem Snapshot-, Freigabe- und Ressourcenvertrag (Abschnitt 4.4). Kein `terminal`-Tool, keine Schreibtools, kein Netzwerk.

---

## 3. Technische Ist-Analyse & Core-Voraussetzungen

### 3.1 Vorhandene Bausteine in `s0lite`
- **Provider-Plugins:** `internal/plugins/{anthropic,codex,gemini,kimi}` registrieren sich über `llm.auth`, `llm.fetch`, `llm.api`, `llm.models` und (bei `kimi`) `llm.rate_limits`.
- **Rate-Limits:** `internal/extensions/usage.go` fragt `llm.rate_limits` für die aktive Auswahl ab (aktuell nur `kimi`); `anthropic` und `codex` liefern Limits erst in `Response.RateLimits`.
- **Router-Integration:** `internal/plugins/router/router.go` nutzt `llm.current` (Phase A `-5`, Phase B `10`) für flüchtige Provider-/Modell-/Reasoning-Overrides im RAM.
- **Config-/Hook-/Tool-Infrastruktur:** `core.PluginRegistry`, `core.HookRegistry`, `core.Config` (`flock`-gesichertes atomares Schreiben in `Closest()/config.json`), `tools.Registry`, `agent.sections`, `Before("tools.invoke")`, `statusline.items`.

### 3.2 Erforderliche Core-Erweiterung: Isolation, Request-Builder & Readiness (`internal/llm/client.go`)
1. **Durchgängiger Isolationsmodus:**
   - `Request.Isolated bool` (gesetzt durch `(*llm.Client).CompleteIsolated(ctx, req)`) wird über den gesamten Aufrufpfad einschließlich verschachtelter Adapteraufrufe geführt.
   - `CompleteIsolated` setzt voraus, dass `req.Provider` und `req.Model` explizit übergeben sind (fail-closed bei leerem Provider/Modell).
   - Bei `req.Isolated == true`:
     - **übersprungen:** `llm.current`, `llm.calling` (auch in `(*Client).Calling(...)` aus den Streaming-Adaptern `anthropic`, `codex`, `gemini`), `llm.complete`,
     - **entkoppelt:** `withoutTools`-Fallback bleibt lokal auf den isolierten Lauf begrenzt (keine Mutation von `c.withoutTools`),
     - **beibehalten:** `llm.api`, `llm.auth`, `llm.fetch`, `llm.pace`, `llm.waiting`.
2. **Expliziter Parameter- und Request-Builder-Vertrag:**
   - `ReviewRequestBuilder` baut `llm.Request` deterministisch in fester Merge-Reihenfolge auf:
     1. `Provider.Body` (Basis-Provider-Body),
     2. `Provider.Models[model].Body` (modellspezifische Parameter aus `providers.<p>.models.<m>.body`, sofern vorhanden),
     3. `models.<trigger>.body` (Review-Trigger-Body),
     4. gemapptes Reasoning-Feld aus `Provider.Reasoning.Field` + `models.<trigger>.reasoning` (überschreibt widersprechende Reasoning-Felder aus dem Body; bei explizitem Konflikt im Trigger-Body → Konfigurationsfehler),
     5. Isolations-Sperren (entfernt `previous_response_id`, `conversation_id`, `session_id`, `tools`; setzt `store: false` sofern unterstützt).
3. **Retry-Besitz und Fehlererhalt:**
   - `CompleteIsolated` nutzt eine eigene Retry-Grenze (`MaxRetries` pro Kandidat, Default `1` für transiente 5xx; **bei `429` sofortiger Rückgabe-Abbruch an die Kaskade**).
   - Bei Ablauf der Kandidaten-Deadline bleibt der letzte strukturierte Providerfehler (`*HTTPError` mit `StatusCode` und sanitisiertem Code) erhalten; nur bei explizitem Abbruch des Eltern-Kontexts wird `context.Canceled` durchgereicht.
4. **Nicht-interaktive Auth-Readiness (`llm.auth_ready`):**
   - `llm.auth_ready` (`Provider llm.Provider`, `handled *bool`) bestimmt **zuerst exakt denselben effektiven Auth-Modus wie der jeweilige Requestpfad** (`oauth` vs. `api-key` vs. `none`, z. B. API-Key-Header/Env vor OAuth) und bewertet anschließend dessen Credentials zu `AuthReadiness{Status: "available"|"excluded"|"unknown", Mode, Reason, AuthContextHash}`:
     - **Effektiver Modus `oauth` (`anthropic`, `codex`, `gemini`, `kimi`):** gültiges Access-Token (`exp > now + skew`) → `available`; fehlende Credentials → `excluded`; abgelaufenes Access-Token mit lokalem Refresh-Token oder unbekannter Ablaufzeit → `unknown`.
     - **Effektiver Modus `api-key` / generische Provider:** `Provider.EffectiveKey()` env-aufgelöst und nicht leer (oder explizit leerer Key wie `ollama`) → `available`; fehlende/leere Env-Variable → `excluded`.

---

## 4. Fachmodell von `s0lite/review`

### 4.1 Erkennung der effektiven Writer-Vendoren & Vendor-Priorität
- **Task-bezogenes Writer-Tracking:** Ein Hook `After("llm.complete", ...)` (nur für nicht-isolierte Writer-Calls, inkl. fehlgeschlagener Calls mit Teilauswirkung) protokolliert für die aktive Session/Task-ID alle genutzten `(provider, model, vendor)`-Tupel. Der Snapshot bindet `writerVendors[]` und `writerModels[]`; ist `writerVendors` leer/unbekannt, bleibt Unabhängigkeit fail-loud **offen**.
- **Eindeutige Vendor-Priorität (strikte Reihenfolge, ohne Konflikt-Override):**
  1. **Expliziter Benutzer-Override:** `review.modelVendors[model]` hat Vorrang vor `review.vendors[provider]` (bei Aggregatoren greift nur `modelVendors[model]`).
  2. **Aggregatoren (`openrouter`, `a0`, `vercel`, `custom`):** Vendor wird ausschließlich aus der normalisierten Modell-ID abgeleitet (z. B. `anthropic/claude-sonnet-5` → `anthropic`); unbekannte Modell-ID → `unknown` (fail-loud).
  3. **Eingebaute Modell-ID-Zuordnung** (nach Präfix-Normalisierung wie `gemini-oauth/gemini-4-neon` → `gemini-4-neon`; **der API-Call erhält immer die ungekürzte Modell-ID**). Diese Stufe gewinnt ausdrücklich vor dem Provider-Default (z. B. `openai` + `claude-*` → `anthropic`).
  4. **Eingebaute Provider-Defaults** (`codex`/`openai`/`azure` → `openai`, `gemini`/`gemini-oauth` → `google`, `anthropic` → `anthropic`, `kimi`/`moonshot` → `moonshot`, `deepseek` → `deepseek`).
  5. Sind weder Modell-ID noch Provider-Default bekannt → `unknown`.

### 4.2 Review-Stufen (0–3), Entscheidungsautomat & kanonischer Coverage-Pass
1. **Stufe 0 — Kanonischer Coverage-Pass (kontrollierte Git-Umgebung):**
   - **Bereinigte Git-Umgebung & Profil:** `exec.Cmd` startet Git mit einer expliziten Whitelist-Umgebung (`PATH`, `HOME`, `LANG=C`, `LC_ALL=C`, `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_TERMINAL_PROMPT=0` — alle geerbten `GIT_*`-Variablen wie `GIT_DIFF_OPTS`, `GIT_EXTERNAL_DIFF`, `GIT_CONFIG_PARAMETERS`, `GIT_CONFIG_COUNT` werden entfernt), plus explizite `-c`-Overrides gegen lokale Repo-Config: `-c color.ui=false -c color.diff=false -c diff.noprefix=false -c diff.mnemonicPrefix=false -c diff.srcPrefix=a/ -c diff.dstPrefix=b/ -c diff.algorithm=myers -c diff.context=3 -c diff.interHunkContext=0 -c diff.indentHeuristic=false -c diff.renames=true -c diff.renameLimit=1000 -c diff.suppressBlankEmpty=false -c core.autocrlf=false -c core.quotePath=false`, plus `-O/dev/null --full-index --no-color --no-ext-diff --no-textconv --submodule=short` (lokale Repo-`config` sowie geerbte `GIT_DIFF_OPTS`/`GIT_EXTERNAL_DIFF` werden in Phase-5-Tests explizit geprüft).
   - **Commit-Modus (`BASE..HEAD`):** `BASE` und `HEAD` werden auf volle 40-stellige SHAs aufgelöst; `git merge-base --is-ancestor BASE HEAD` ist Pflicht.
   - **Manifest & Binär-/Bundle-Erkennung:** Dasselbe Git-Profil erzeugt Patch (`git diff`), NUL-getrenntes Status-Manifest (`git diff --name-status -z`) und Binär-Erkennung (`git diff --numstat -z`, `-\t-\t` = binär); Bundles werden deterministisch aus Top-Level-Verzeichnissen abgeleitet.
   - **Arbeitsbaum-Modus (`snapshotMode: "working-tree"`, nur Vorab-Reviews):** Eingefrorener, gehashter Snapshot regulärer Dateien (inkl. untracked unter Ausschluss von `.git/**`, `.s0lite/**`, `excludeGlobs`, inkl. Löschungen/Dateimodi).
2. **Eindeutiger Entscheidungsautomat (Stufen 0–3):**
   - **Automatische Plan-/Architektur-Erkennung:** Treffer auf `planGlobs` (Default `["docs/plans/**", "docs/specs/**", "docs/architecture/**", "AGENTS.md"]`) erzwingen automatisch mindestens **Stufe 2** (`multipath` bei mehreren Optionen).
   - **Stufe 0:** nur nicht-normative Doku ohne Treffer in `planGlobs`/`criticalGlobs`/`stage3Globs`.
   - **Stufe 1:** `files <= stage1MaxFiles` (5), `bundles <= stage1MaxBundles` (1), keine Risiko-/Plan-Globs; **Pflicht im Record:** `selfCheck: { command, exitCode: 0, timestamp }`.
   - **Stufe 2:** > 5 Dateien, > 1 Bundle, `criticalGlobs`, `planGlobs` oder Trigger `bounded-standard`/`cross-component`/`multipath`.
   - **Stufe 3:** `stage3Globs` oder Trigger `stage3`. **Pflicht:** `userApproval` + alle drei Zweitreviewer-Signale (`contradictionResolved == true`, `providerIndependent == true`, `coreAssumptionsVerified == true`). Fehlende Signale gelten als `false` und erzwingen einen zweiten unabhängigen Reviewer. Bei zwei Reviewern gilt als Gesamturteil das strengere Urteil (`gestoppt` > `offen` > `erfuellt`).
   - **Ausnahmen je Stufe:** `allowSameVendorDifferentModel` ist in Stufe 2 regulär zulässig; in Stufe 3 hebt es `providerIndependent: false` nicht auf und erzwingt damit den zweiten unabhängigen Reviewer (außer explizite `userApproval` mit `overrideReason`).

### 4.3 Kaskaden-Selektion, Limit-Belege & `limitSelfReview`
- **Limit-Evidenz (`RateLimitEvidence`):** Jeder Limit-Check trägt `{ ObservedAt, MaxAgeSeconds (Default 120), Source, Endpoint, AuthContextHash, Model, ResetAt, RemainingPct }`. Vor jeder Ausschlussentscheidung werden `AuthContextHash`, effektiver `Endpoint` und `Model` (bzw. ein explizit definierter gemeinsamer Limitbereich) gegen den Kandidaten abgeglichen; fehlen Metadaten, weicht eines der Felder ab, ist `now - ObservedAt > MaxAgeSeconds` oder `now >= ResetAt`, gilt der Limit-Status als **`unknown`**; der Hook-Abruf darf `ObservedAt` eines Cachewerts niemals erneuern.
- **Budgets:** Getrennte `budget.candidateTimeoutSeconds` (`120 s`) und `budget.totalTimeoutSeconds` (`300 s`).
- **`limitSelfReview` (nur Stufe 2):** Zulässig nur, wenn **alle** anderen aktiven Kandidaten anderer Vendoren in `candidatesTried` tatsächlich geprüft wurden, mindestens einer mit `limit` (429 / frischer `RateLimitEvidence`) ausfiel, und die übrigen ausschließlich aus `limit`, `excluded_auth` oder `unsupported_trigger` ausschieden — **ungeprüfte oder wegen Timeout/Netzwerkfehler ausgefallene Kandidaten schließen `limitSelfReview` aus**.

### 4.4 Snapshot-gebundene Read-only-Tools, Lesefreigabe & Ressourcen
- **Explizite Lesefreigabe (`allowedReads[]`):** Jeder Handoff/Snapshot definiert eine explizite erlaubte Pfadmenge `allowedReads[]` (Default: alle im Diff/Manifest berührten Dateien + konfigurierbare Code-/Doku-Globs wie `**/*.go`, `go.mod`, `README.md`, `docs/plans/**`, `AGENTS.md`). Dieselbe Prüfung (`allowedReads[]` plus Ausschlüsse `.git/**`, `.s0lite/**`, `excludeGlobs`, Symlinks, nicht-reguläre Dateien) gilt **vor Promptaufbau und Persistierung auch für jeden direkt übergebenen Commit- oder Arbeitsbaum-Diff** sowie für alle Read-Tools; enthält der Reviewumfang nicht freigegebene Pfade, bricht der Lauf fail-loud ab (oder markiert die Auslassung als `coverageDeficit: true`, womit kein `erfuellt` möglich ist).
- **Konsistenter Quellstand:** Commit-Reviews lesen über `git` aus den Bäumen `BASE`/`HEAD` (`ref: "head" | "base"`); Arbeitsbaum-Reviews aus dem eingefrorenen Snapshot.
- **Größen- & Ressourcenlimits:** `maxStepsPerReview` (12), `maxToolCallsTotal` (24), `maxReadBytesTotal` (512 KiB), `maxFilesScanned` (500), `maxToolOutputBytes` (32 KiB). Überschreitet der Diff `maxDiffBytes` (256 KiB) oder bricht ein Lauf am Ressourcen-/Tool-Budget ab, wird `coverageDeficit: true` (inkl. Grund) im Record markiert — **das Gate lässt bei `coverageDeficit: true` kein `erfuellt` zu**.
- **Durchgängiges `SanitizeAndScan`:** Läuft vor jedem externen Handoff und vor jeder Persistierung über Diff, Snippets, `objective`, `success_criteria`, `previousRecord` und Reviewer-Antwort. `previousRecord` wird nur geladen, wenn er auf die explizit referenzierte `previousRunId` (desselben Repos + derselben `taskId`) und deren geprüften `recordSha256` passt (max. 64 KiB). `HTTPError` wird nur als strukturierter Code (`http_429`, `http_401`, `timeout`, `http_5xx`) gespeichert.

### 4.5 Persistenz & Evidenz-Gate
- **Einheitlicher Ablagepfad & atomare Veröffentlichung:** Jeder Lauf erhält eine unveränderliche `runId` (`<timestamp>-<rand>`), wird in ein Temp-Verzeichnis geschrieben und atomar per Rename nach `<recordDir>/<task-id>/runs/<runId>/` (`record.json`, `diff.patch`, `review-r<N>.md`) überführt; existiert der Zielordner bereits, bricht die Veröffentlichung fail-loud ab. `record.json` enthält `recordSha256` über den vollständigen kanonischen Entscheidungsrecord (inkl. Reviewer-IDs, Ergebnissen, Signalen, `gaps`, `coverageDeficit`, `diffSha256`, `diff.patch`-Digest).
- **Strikte Folgecommit- & Freigabebindung:**
  - `userApproval` bindet an `runId` + `recordSha256`.
  - `Verify` verlangt exakt `reviewedHead == HEAD`. Eine Ausnahme gilt ausschließlich für Commits, deren geänderte Pfade **vollständig** innerhalb der konkreten, integritätsgeprüften Artefaktdateien von `<recordDir>/<task-id>/runs/<runId>/` (`record.json`, `diff.patch`, `review-r<N>.md`) liegen (kein Traversal, keine Symlinks).

---

## 5. Integration in `s0lite` (Commands, Tools, Delivery-Guard)

- **Slash-Commands (`/review`):** `status`, `on|off|suspend|resume <provider>`, `cascade <p1> ...`, `mode assist|enforce|off`, `run [<trigger>] [<base>..<head>]`, `approve <task-id> <runId>`, `verify [<task-id>]`.
- **LLM-Tools:** `review_scope`, `review_run`, `review_verify`.
- **Delivery-Guard (`Before("tools.invoke")`, `enforce`):** Prüft Ziel-Repo (aktuelles Shell-`cwd` aus `terminal`) und Ziel-Ref (`HEAD` bzw. expliziter Push-Ref); bei nicht eindeutig bestimmbarem Ziel oder `input` an laufenden Prozess fail-closed.
- **Statusline:** Item `review` (`rev:S2✓`, `rev:S2!`, `rev:S3?`, `rev:off`).

---

## 6. Umsetzungsphasen & Verifikationsplan

1. **Phase 1 (`internal/llm` + Provider):** `CompleteIsolated` (inkl. `Calling`-Isolation, lokalem `withoutTools`, `ReviewRequestBuilder` mit `Provider.Models[model].Body`, Fehlererhalt) + `llm.auth_ready` + `RateLimitEvidence`. *Test:* echte Streaming-Adapter mit synthetischen Tool-Calls + Payload-Verifikation.
2. **Phase 2 (`internal/plugins/review` Kern):** Config, Vendor-Prioritätstabelle, Writer-Vendor-Tracker, kontrollierte Git-Umgebung (`--no-color`, `color.diff=false`, `srcPrefix`/`dstPrefix`) + Manifest/Numstat, Entscheidungsautomat 0–3, Kaskaden-Selektor.
3. **Phase 3 (`internal/plugins/review` Transport & Gate):** `ReviewerTransport`, `NativeTransport`, Git-Tree-/Snapshot-Read-Tools (`allowedReads[]` + Ausschlüsse), `coverageDeficit`-Handling, `SanitizeAndScan`, atomare `runId`-Records, `Verify`-Gate.
4. **Phase 4 (`s0lite`-Integration):** `/review`-Commands, Tools, `agent.sections`, zielgebundener `Before("tools.invoke")`-Guard, Statusline, `cmd/s0lite/main.go`, `README.md`.
5. **Phase 5 (Offline-E2E & Gesamtcheck):** `internal/integration/review_test.go` (429-Fallback, Vendor-Trennung inkl. `openai`+`claude-*`, Symlink-/`.s0lite`-Blockade, `coverageDeficit`-Gate, lokale Git-Repo-Configs, Stufe-3-Zweitreviewer, `limitSelfReview`, Guard-Ref-Check); `gofmt -l .`, `go vet ./...`, `go test ./...`, `go test -race ./...`, `go build ./cmd/s0lite`.
