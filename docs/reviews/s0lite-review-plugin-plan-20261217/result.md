Urteil: offen

**1. Geprüfter Scope, Stand und Grenzen**

Geprüft wurde `docs/plans/review-plugin.md` gegen die benannten Schnittstellen und deren relevante Implementierungen im aktuellen Workspace, einschließlich der vorhandenen Änderungen an `internal/extensions/usage.go`. Keine Dateien, Git-Zustände oder externen Systeme wurden verändert.

Der SHA-256 des Plans wurde zu Beginn und am Ende bestätigt: `f77e10c91bc97406cf52520780bbd8d0fa8f2f5353266f9adb6a0d9062b9ca62`. `base=head=6064a61e78590ca939879c848391b2ee5a5f7a56` ist die übernommene Handoff-Angabe; der geprüfte Code stammt aus dem Arbeitsbaum.

Definition of Done dieses Reviews: Schnittstellenannahmen, Isolation, Sicherheitsgrenzen, Auswahlregeln und Evidenzbindung am Bestand abgleichen; entscheidende Lücken mit Trigger, Wirkung und Korrektur benennen. Diese Prüfung ist abgeschlossen. Die Umsetzungsreife ist wegen der folgenden Befunde noch offen.

Nicht nachgewiesen sind Laufzeitverhalten der zukünftigen Implementierung, reale Provider-Verfügbarkeit und erfolgreiche Tests. `go test`, Builds und temporäre Reproduktionstests wurden wegen des ausdrücklichen Schreibverbots nicht ausgeführt. Die fachliche Unabhängigkeit dieses Reviewlaufs vom ursprünglichen Writer lässt sich ohne dessen Modell-/Vendor-Nachweis nicht separat bestätigen.

**2. Konkrete Befunde**

**B1 — Hook-Unterdrückung muss auch innerhalb der Adapter gelten. Schwere: erheblich.**

- **Beleg:** [Plan:40](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:40), [client.go:515](/home/ix/vscode/Agents/s0lite/internal/llm/client.go:515), [client.go:1223](/home/ix/vscode/Agents/s0lite/internal/llm/client.go:1223), [anthropic.go:800](/home/ix/vscode/Agents/s0lite/internal/plugins/anthropic/anthropic.go:800), [codex.go:666](/home/ix/vscode/Agents/s0lite/internal/plugins/codex/codex.go:666), [gemini.go:648](/home/ix/vscode/Agents/s0lite/internal/plugins/gemini/gemini.go:648).
- **Trigger:** Ein isolierter Reviewer erzeugt Tool-Calls. Neben `invokeAPI` rufen die Streaming-Implementierungen selbst `client.Calling` auf. Diese Methode dispatcht weiterhin `llm.calling`.
- **Wirkung:** Nur die Hook-Aufrufe im äußeren `Complete`-Ablauf auszulassen reicht nicht. Writer-Fortschritt und Request-Zähler werden weiterhin verändert; [progress.go:1402](/home/ix/vscode/Agents/s0lite/internal/extensions/progress.go:1402) zählt jeden solchen Aufruf. Außerdem ist der Tooltext-Fallback im Client geteilter, providerbezogener Zustand ([client.go:365](/home/ix/vscode/Agents/s0lite/internal/llm/client.go:365)).
- **Korrektur:** Isolation als durchgängigen Aufrufmodus definieren, der auch `Calling`, Tooltext-Fallback und verschachtelte Adapteraufrufe umfasst, ohne globale Hooks vorübergehend abzuschalten. Tests müssen echte Adapter mit synthetischen Tool-Call-Streams und unverändertem Writer-Zustand prüfen; ein Mock des äußeren Clients genügt dafür nicht.

**B2 — Der isolierte Request hat keinen vollständigen Parametervertrag. Schwere: erheblich.**

- **Beleg:** [Plan:42](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:42), [Plan:130](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:130), [types.go:804](/home/ix/vscode/Agents/s0lite/internal/llm/types.go:804), [params.go:125](/home/ix/vscode/Agents/s0lite/internal/extensions/params.go:125), [params.go:248](/home/ix/vscode/Agents/s0lite/internal/extensions/params.go:248).
- **Trigger:** `CompleteIsolated` überspringt `llm.current`, während das Reviewerprofil `reasoning` und optional `body` vorgibt.
- **Wirkung:** `llm.Request` hat kein eigenes Reasoning-Feld. Provider-/Modell-Body und Reasoning werden bisher über die übersprungenen Extensions vorbereitet. Ohne neuen Vertrag können vorgeschriebene Reasoning-Stufen wirkungslos bleiben oder erforderliche Providerparameter fehlen. Umgekehrt darf ein beliebiger Profil-Body keine serverseitigen Kontextreferenzen einschleusen und damit den „leeren Kontext“ aufheben; etwa Codex übernimmt zunächst sämtliche Body-Felder ([codex.go:294](/home/ix/vscode/Agents/s0lite/internal/plugins/codex/codex.go:294)).
- **Korrektur:** Einen expliziten Request-Builder für den ausgewählten Reviewer festlegen: vollständiger Provider, genaue Modell-ID, providerabhängiges Reasoning-Feld, definierte Merge-Reihenfolge und gesperrte Kontext-/Werkzeugfelder. Die tatsächlich gesendeten Payloads je Adapter testen.

**B3 — Limit- und Auth-Vorprüfung beruhen teilweise auf einem falschen Ist-Bild. Schwere: erheblich.**

- **Beleg:** [Plan:29](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:29), [Plan:46](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:46), [usage.go:559](/home/ix/vscode/Agents/s0lite/internal/extensions/usage.go:559), [kimi.go:86](/home/ix/vscode/Agents/s0lite/internal/plugins/kimi/kimi.go:86), [anthropic.go:624](/home/ix/vscode/Agents/s0lite/internal/plugins/anthropic/anthropic.go:624), [codex.go:877](/home/ix/vscode/Agents/s0lite/internal/plugins/codex/codex.go:877).
- **Trigger:** Die Kaskade fragt vor einem Lauf Anthropic-/Codex-Limits ab oder bewertet abgelaufene OAuth-Zugangstokens.
- **Wirkung:** Nur Kimi registriert aktuell `llm.rate_limits`; Anthropic und Codex liefern Limits in `Response.RateLimits`. `usage` besitzt einen Cache für die aktive Auswahl, keinen allgemeinen Kandidaten-Limitdienst. Kimi liefert zudem bewusst veraltete Cachewerte während eines asynchronen Refreshs ([usages.go:250](/home/ix/vscode/Agents/s0lite/internal/plugins/kimi/usages.go:250)). Bei Codex liefern fehlende Tokens lokal sogar `"" , nil`; der Fetch-Hook sendet dann ohne OAuth-Authorization weiter ([auth.go:243](/home/ix/vscode/Agents/s0lite/internal/plugins/codex/auth.go:243)). Die pauschale Behauptung eines lokalen Fehlers bei allen vier Adaptern stimmt daher nicht.
- **Korrektur:** Verfügbarkeit als `bekannt verfügbar`, `bekannt ausgeschlossen`, `unbekannt` modellieren. Limitbelege brauchen Quelle, Beobachtungszeit, Modell-/Auth-Zuordnung und Reset-Auswertung. Auth-Readiness muss gültige Zugangstokens, vorhandene Refresh-Möglichkeit und tatsächlichen Auth-Modus unterscheiden; ein lokal vorhandenes Refresh-Token beweist keine serverseitige Gültigkeit. `EffectiveKey()` liefert nur einen Ausdruck, dessen Auflösung zusätzlich erforderlich ist ([client.go:466](/home/ix/vscode/Agents/s0lite/internal/llm/client.go:466)).

**B4 — Interner Retry und äußerer Fallback haben widersprüchliche Zuständigkeiten. Schwere: erheblich.**

- **Beleg:** [Plan:43](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:43), [Plan:95](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:95), [Plan:108](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:108), [client.go:677](/home/ix/vscode/Agents/s0lite/internal/llm/client.go:677).
- **Trigger:** Ein Kandidat antwortet dauerhaft mit 429 oder 5xx.
- **Wirkung:** `Patient` wiederholt bis zum Context-Abbruch; der Fehler erreicht die Kaskade nicht unmittelbar. Bei Ablauf gibt `Patient` den Context-Fehler zurück. Damit kann ein belegtes Limit als bloßer Timeout erscheinen, und das Limit-Selbstreview verliert seinen Beleg. Außerdem bezeichnet `timeoutSeconds` einmal die Fallback-Grenze und später ausdrücklich die Zeit pro Kandidat.
- **Korrektur:** Retry-Besitz und Budgets festlegen: endliche Versuche pro Kandidat, gemeinsame Laufdeadline einschließlich Zweitreview/Korrekturrunde, separate Kandidatendeadline, kein Fallback nach Nutzerabbruch. Den letzten strukturierten Providerfehler erhalten. Für 429 konkret entscheiden, ob sofort gewechselt oder begrenzt wiederholt wird.

**B5 — Momentanes `llm.current` beweist die Writer-Herkunft des Diffs nicht. Schwere: erheblich.**

- **Beleg:** [Plan:55](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:55), [Plan:166](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:166), [router.go:1101](/home/ix/vscode/Agents/s0lite/internal/plugins/router/router.go:1101), [router.go:1329](/home/ix/vscode/Agents/s0lite/internal/plugins/router/router.go:1329), [router.go:1475](/home/ix/vscode/Agents/s0lite/internal/plugins/router/router.go:1475).
- **Trigger:** Ein Task verwendet mehrere Provider-Tiers oder `/review run` erfolgt nach dem automatischen Router-Reset.
- **Wirkung:** Der abgefragte Provider kann vom tatsächlich schreibenden Modell abweichen. Ein Reviewer desselben ursprünglichen Vendors wird dann fälschlich als unabhängig zugelassen. „Den letzten effektiven Writer konservativ berücksichtigen“ ist bei mehreren beteiligten Vendoren nicht konservativ.
- **Korrektur:** Tatsächliche Writer-Aufrufe taskbezogen erfassen und die Menge beteiligter Vendoren an den Snapshot binden. Bei unbekannter Herkunft bleibt die Trennung offen. Für Vendor-Auflösung zusätzlich die Priorität von Modell-, Provider- und Benutzerzuordnung sowie das Verhalten bei widersprüchlichen Zuordnungen festlegen; Aggregatorpräfixe dürfen für den API-Aufruf nicht versehentlich entfernt werden.

**B6 — Diff und Lesewerkzeuge betrachten unterschiedliche Quellstände. Schwere: erheblich.**

- **Beleg:** [Plan:69](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:69), [Plan:101](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:101), [Plan:108](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:108), [Plan:116](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:116).
- **Trigger:** `BASE..HEAD` wird reviewt, während uncommittete Änderungen vorhanden sind oder Dateien während des Reviews geändert werden. Bei großen Diffs wird außerdem auf Manifest und Read-Tools ausgewichen.
- **Wirkung:** Der Reviewer liest Arbeitsbaumdateien, das Gate bescheinigt jedoch Commit-Inhalte. Gelöschte Dateien und entfernte Codeabschnitte sind über die vorgesehenen Tools überhaupt nicht verfügbar, wenn der Diff entfällt. Ein grünes Urteil kann damit den falschen oder unvollständigen Stand betreffen.
- **Korrektur:** Commit-Reviews müssen beide Git-Baumstände lesen können. Arbeitsbaumreviews brauchen einen eingefrorenen, gehashten Snapshot einschließlich untracked Dateien, Dateimodi und Löschungen. Große Diffs benötigen begrenzte Patch-/Alt-/Neu-Leseoperationen und explizite Coverage-Lücken. Alle Ausgaben müssen auf dieselbe Snapshot-ID verweisen.

**B7 — `os.Root` erzwingt die angekündigten Secret-Ausschlüsse nicht. Schwere: kritisch.**

- **Beleg:** [Plan:100](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:100), [Plan:106](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:106).
- **Trigger:** Ein erlaubter Name wie `docs/example.txt` verweist innerhalb des Repositorys per Symlink auf `.env`; der Inhalt enthält ein gewöhnliches Passwort ohne bekannte Tokensignatur.
- **Wirkung:** `os.Root` verhindert den Ausbruch aus dem Root, erlaubt aber interne Symlinks. Eine Prüfung nur des angeforderten Pfads lässt das ausgeschlossene Ziel passieren. Der Signaturscanner fängt beliebige Passwörter nicht zuverlässig ab. Das widerspricht „werden nie an den Reviewer übergeben“.
- **Korrektur:** Für alle Tools einen gemeinsamen, verbindlichen Pfadvertrag definieren: freigegebene Lesemenge, Ausschlüsse auf tatsächlich gelesene Ziele, keine Alias-Umgehung. Symlinks können für Version 1 vollständig ausgeschlossen werden. `.git`, private Konfigurationsbereiche und nicht reguläre Dateien müssen ausdrücklich behandelt werden. Der Scanner ist eine zusätzliche Erkennung, keine Garantie der Secretfreiheit.

**B8 — Zeit-/Schrittlimits begrenzen die lokale Dateiarbeit nicht ausreichend. Schwere: erheblich.**

- **Beleg:** [Plan:101](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:101), [Plan:108](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:108).
- **Trigger:** `review_grep` durchsucht sehr viele Dateien ohne Treffer; `review_read_file` liest eine FIFO oder sucht einen späten Zeilenbereich; eine Antwort enthält viele Tool-Calls in einer Runde.
- **Wirkung:** Treffer- und Ausgabegrenzen begrenzen weder eingelesene Bytes noch Dateianzahl oder blockierende Dateizugriffe. Ein Context-Timeout allein unterbricht einen gewöhnlichen blockierenden Dateiread nicht. Zwölf Tool-Runden sind zudem keine Grenze für zwölf Tool-Aufrufe.
- **Korrektur:** Nur reguläre Snapshot-Dateien zulassen; gemeinsame Grenzen für gelesene Bytes, Dateien, Tool-Aufrufe und Antwortgröße festlegen. Kontextprüfung in Traversierung/Suche und ein definiertes Abbruchverhalten verlangen. Diese Fälle gehören in Phase 3.

**B9 — Secret-Schutz endet vor mehreren Daten- und Persistenzpfaden. Schwere: erheblich.**

- **Beleg:** [Plan:99](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:99), [Plan:107](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:107), [Plan:115](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:115), [client.go:95](/home/ix/vscode/Agents/s0lite/internal/llm/client.go:95).
- **Trigger:** `objective`, `success_criteria`, `previousRecord` oder ein Providerfehler enthalten vertrauliche Werte; ein fehlgeschlagener Lauf soll mit Fehlergrund und `diff.patch` gespeichert werden.
- **Wirkung:** Vorgeschrieben ist nur das Scannen von Diff und gelesenen Snippets. Andere Promptbestandteile, Reviewerantworten und Fehlertexte bleiben ungeregelt. `HTTPError.Error()` übernimmt bis zu 512 Zeichen des Response-Bodys; Terminal-Sanitizing entfernt daraus keine Secrets.
- **Korrektur:** Einen gemeinsamen Schutzpunkt vor jedem Handoff und jeder Persistierung definieren. Technische Ausschlussgründe strukturiert statt als rohe Providerantwort speichern. Scanfehler müssen vor der Ablage von `diff.patch` abbrechen; auch `previousRecord` und Ergebnisartefakte benötigen Größen-, Herkunfts- und Datenprüfungen.

**B10 — Das Evidenz-Gate bindet Freigabe und Folgeänderungen nicht hinreichend. Schwere: erheblich.**

- **Beleg:** [Plan:115](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:115), [Plan:116](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:116), [Plan:138](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:138).
- **Trigger:** Nach dem Review folgt ein „Doku-Commit“, eine Task-ID wird erneut verwendet oder ein neuer Lauf ersetzt vorhandene Nachweise.
- **Wirkung:** Eine Vorfahrenprüfung plus Hash des alten Diffs beweist nicht, dass die aktuelle auszuliefernde Änderung geprüft wurde. Auch Pläne, `AGENTS.md` und Sicherheitsregeln sind Dokumentation. `userApproval` ist nicht ausdrücklich an Snapshot, Reviewergebnisse und offene Lücken gebunden. Der Speicherpfad pro Task enthält keine festgelegte unveränderliche Laufidentität.
- **Korrektur:** Standardmäßig exakten Ziel-Commit verlangen; Ausnahmen ausschließlich für klar definierte Nachweisdateien mit geprüfter Folgedifferenz. Freigaben an Lauf-ID und Inhaltsdigest binden und bei relevanten Änderungen verwerfen. Atomare Veröffentlichung vollständiger Records, Konfliktbehandlung bei parallelen Läufen, sichere Task-IDs/relative Pfade und Umgang mit beschädigten Records spezifizieren.

**B11 — Die Stufen- und Ausnahmeverträge sind nicht vollständig verifizierbar. Schwere: erheblich.**

- **Beleg:** [Plan:74](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:74), [Plan:82](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:82), [Plan:96](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:96), [Plan:109](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:109), [Plan:116](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:116).
- **Trigger:** Kleine Architekturänderung ohne expliziten Trigger; Stufe-1-Nachweis ohne bestandene Checks; ungelöste Kernannahme nach Reviewer 1; Limit-Selbstreview nach einem Auth-Fehler eines anderen Kandidaten.
- **Wirkung:** Architektur-/Plan-Trigger schließen Stufe 1 aus, ihre automatische Ermittlung und zwingende Hochstufung sind aber nicht festgelegt. Der Verifier nennt weder den Stufe-1-Testnachweis noch die Zweitreviewer-Signale als Prüfpflicht. Eine Urteilszeile kann diese Signale nicht zuverlässig transportieren. Beim Limit-Selbstreview fehlen zulässige Ausschlussgründe, Belegfrische und der Umgang mit Kandidaten, die wegen `maxCandidates` gar nicht geprüft wurden.
- **Korrektur:** Eine Zustands- und Entscheidungstabelle samt strukturierten Nachweisen festlegen: Mindeststufe, Prüfresultate, Unabhängigkeit versus Ausnahme, offene Befunde/Kernannahmen, erforderlicher zweiter Lauf und aggregiertes Urteil. Ungeprüfte oder nur wegen Timeout ausgefallene Kandidaten dürfen keinen Limitnachweis erzeugen. Das Gate muss diese Felder selbst validieren.

**B12 — Der Delivery-Guard hat keine Bindung an das tatsächliche Auslieferungsziel. Schwere: erheblich.**

- **Beleg:** [Plan:129](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:129), [Plan:148](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:148), [main.go:208](/home/ix/vscode/Agents/s0lite/cmd/s0lite/main.go:208), [main.go:227](/home/ix/vscode/Agents/s0lite/cmd/s0lite/main.go:227).
- **Trigger:** Die persistente Shell steht nach `cd` in einem anderen Repository, oder `git push origin anderer-branch` liefert einen anderen Ref als den geprüften aktuellen `HEAD` aus.
- **Wirkung:** Selbst bei erfolgreichem Regex-Treffer kann ein Nachweis für Repository/Ref A die Auslieferung von B freigeben. Das ist eine Lücke innerhalb des vorgesehenen Guards, unabhängig von absichtlicher Regex-Umgehung. Das Terminal unterstützt außerdem `input` für bereits laufende Prozesse.
- **Korrektur:** Für unterstützte Befehlsformen Repository und auszuliefernde Refs bestimmen und gegen die passende Evidenz prüfen. Bei unbestimmbarem Ziel im Enforce-Modus offen bleiben. Unterstützte Aufruf-, Session- und Input-Formen ausdrücklich begrenzen; das bekannte allgemeine Shell-Umgehungsrisiko bleibt davon getrennt.

**B13 — Der angegebene Git-Aufruf ist noch nicht byte-reproduzierbar. Schwere: erheblich.**

- **Beleg:** [Plan:70](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:70).
- **Trigger:** Unterschiedliche Git-Konfigurationen setzen beispielsweise `color.ui=always`, `diff.context`, Rename-Erkennung oder Submodul-Darstellung.
- **Wirkung:** Derselbe Commitbereich kann unterschiedliche Patchbytes und damit unterschiedliche Digests erzeugen. Die genannten Optionen neutralisieren nur einen Teil der Einflüsse. Für Arbeitsbaum-Snapshots ist auch die Aufnahme untracked Dateien noch unbestimmt.
- **Korrektur:** Ein versioniertes kanonisches Diffprofil definieren, Commit-IDs vorab auflösen und Manifestpfade separat NUL-getrennt erfassen. Konfigurationsunabhängigkeit mit gegensätzlichen Git-Einstellungen testen; binäre Dateien, Renames, Submodule und Arbeitsbaumdateien ausdrücklich behandeln.

**3. Erwogene, aber ausgeschlossene Risiken und Annahmen**

- **Grundsätzliche Unmöglichkeit eines nativen Reviewers:** ausgeschlossen. `llm.Request`/`Response`, Adapterdispatch und die Plugin-Infrastruktur bieten die nötigen Ansatzpunkte. `go.mod` bestätigt Go 1.26.8 ohne externe Modulabhängigkeiten.
- **Automatisches Login-Popup beim normalen LLM-Aufruf:** im geprüften Bestand nicht belegt. Die Auth-/Fetch-Pfade aktualisieren Tokens oder liefern Fehler; interaktive Anmeldung hängt an gesonderten Provider-Dialogen. Die Codex-Abweichung betrifft den fehlenden lokalen Fehler, keinen automatischen Login.
- **Fehlender blockierbarer Tool-Hook:** ausgeschlossen. [registry.go:405](/home/ix/vscode/Agents/s0lite/internal/tools/registry.go:405) führt `tools.invoke` vor `matched.Run` aus. Ein Guard ist dort technisch möglich.
- **Ungeeignete Config-Persistenz:** ausgeschlossen. [config.go:455](/home/ix/vscode/Agents/s0lite/internal/core/config.go:455) bietet atomare Speicherung unter Lock und aktualisiert den Speicherstand erst nach Erfolg. Dies gilt nicht automatisch für die neu geplanten Reviewrecords.
- **Brain-Abhängigkeit als notwendige Laufzeitvoraussetzung:** ausgeschlossen. Die Regeln lassen sich nativ konfigurieren. **Annahme:** Die allgemeinen Same-Vendor-Ausnahmen sind bewusst neue Produktregeln; eine exakte Brain-Policy-Parität wird nicht vorausgesetzt.
- **Zwei Reviewer müssten zwingend untereinander verschiedene Vendoren haben:** kein Befund. Der Plan verlangt einen anderen Kandidaten und jeweils Unabhängigkeit vom Writer; eine weitergehende Regel ist nicht autoritativ festgelegt.
- **Regex-Guard als Schutz gegen einen absichtlich manipulierenden Writer:** ausdrücklich nicht vorausgesetzt. Seine generelle Umgehbarkeit ist dokumentiert. B12 betrifft falsche Freigaben bereits bei regulären, erkannten Kommandos.
- **„Go-Prozess-Isolation“:** **Annahme:** Gemeint ist eine Beschränkung der Modellfähigkeiten im selben vertrauenswürdigen Hostprozess. `os.Root` erzeugt keine Prozess-Sandbox und verhindert keine Netzwerk- oder Schreibaktionen beliebigen Plugin-Codes. Diese Formulierung sollte entsprechend präzisiert werden.

**4. Stärkster Einwand und fachliches Gesamturteil**

Der stärkste Einwand ist die fehlende durchgängige Bindung zwischen **tatsächlich schreibenden Modellen, tatsächlich gelesenen Quelldaten, Reviewentscheidung und tatsächlich ausgeliefertem Ref**. Der Plan definiert diese Teile einzeln, aber noch keinen gemeinsamen überprüfbaren Vertrag. Dadurch könnte das Plugin formal grüne Evidenz für einen anderen Stand oder eine nur vermeintlich unabhängige Prüfung erzeugen.

Die native Go-Architektur ist tragfähig. **Der vorliegende Plan ist jedoch erst nach Korrektur der Isolations-, Snapshot-, Sicherheits- und Gateverträge umsetzungsreif.** Die vorgesehenen Offline-Tests sind ein geeigneter Rahmen; ihre Abnahmekriterien müssen die oben beschriebenen Fehlermodi ausdrücklich einschließen.