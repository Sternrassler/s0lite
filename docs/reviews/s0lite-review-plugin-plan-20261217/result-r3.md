Urteil: offen

**1. Geprüfter Scope, Stand und Grenzen**

Geprüft wurde der überarbeitete Plan gegen R1–R8 aus Runde 2 und die freigegebenen Codepfade: LLM-Client und Request-Typen, Router, vier Provider-Adapter einschließlich Auth-/Limit-Verarbeitung, Usage, Plugin-/Config-Infrastruktur, Tool-Dispatch und Terminal-Verdrahtung.

Der Plan-Digest wurde zu Beginn und Abschluss bestätigt:

`2d026b515292a0b4fd9c2c3ab0845a18533d3fa06f0836fd3752d4c9816b2e97`

`base=head=6064a61e78590ca939879c848391b2ee5a5f7a56` ist die übernommene Handoff-Angabe; geprüft wurden die freigegebenen Arbeitsbaumdateien.

Definition of Done: Alle acht Restbefunde einzeln abgleichen, verbleibende Vertragslücken anhand konkreter Fehlermodi belegen und behobene Punkte ausdrücklich abschließen.

| Restbefund | Ergebnis auf Planebene |
|---|---|
| R1 – Nachweise und Freigabebindung | Teilweise behoben; Pfadausnahme und Entscheidungsbindung bleiben unvollständig. |
| R2 – Modellparameter | Behoben: Modell-Body, Merge-Reihenfolge und Reasoning-Konflikte sind ausdrücklich geregelt. |
| R3 – Auth-/Limitbelege | Teilweise behoben; tatsächlicher Auth-Modus und Frischeprüfung bleiben unvollständig. |
| R4 – Vendor-Priorität | Nicht widerspruchsfrei behoben. |
| R5 – Stufen und Ausnahmen | Auf Planebene behoben: Erkennungsregeln, fehlende Signale, Urteilsaggregation und gemischte Ausschlussgründe sind festgelegt. |
| R6 – Dateifreigabe und vorherige Records | Teilweise behoben; autorisierte Lesemenge und Vorgängerlaufbindung fehlen weiterhin. |
| R7 – Coverage-Abbruch | Auf Planebene behoben: Ressourcenüberschreitung verhindert ausdrücklich `erfuellt`. |
| R8 – kanonischer Diff | Teilweise behoben; Manifestableitung korrigiert, Konfigurationsunabhängigkeit nicht erreicht. |

Keine Mutationen, Builds, Tests oder Provideraufrufe ausgeführt. Die geplanten Erweiterungen sind damit nicht laufzeitverifiziert. Insbesondere bleibt die Terminal-CWD-Ermittlung ungeprüft: `internal/terminal` liegt außerhalb des erlaubten Lesebereichs.

**2. Konkrete Befunde**

**R1 — Nachweisausnahme und Freigabe beziehen sich weiterhin nicht eindeutig auf den vollständigen geprüften Lauf. Schwere: erheblich.**

- **Beleg:** [Plan:20](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:20), [Plan:96](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:96), [Plan:98](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:98), [Plan:99](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:99).
- **Trigger:** Ein Folgecommit enthält erzeugte Records unter `<recordDir>/<task-id>/runs/<runId>/`. Die Ausnahme prüft dagegen `<recordDir>/runs/**`. Umgekehrt genügt nach ihrem Wortlaut jeder geänderte Pfad innerhalb dieses zweiten Verzeichnisses, unabhängig davon, ob die Datei tatsächlich zum verifizierten Lauf gehört.
- **Wirkung:** Reguläre Nachweiscommits können abgelehnt werden; beliebige zusätzliche Inhalte innerhalb des Ausnahmeverzeichnisses können ungeprüft passieren. Die Reservierung eines Verzeichnisses ersetzt keine Prüfung konkreter Nachweisdateien.
- **Zusätzliche Lücke:** `decisionDigest` enthält nur Diffdigest, Urteil, Lücken und Coverage-Flag. Änderungen an Reviewerberichten, Unabhängigkeitssignalen oder Ausnahmebelegen ändern diesen Digest nicht zwangsläufig. `recordSha256` ist nicht ausdrücklich Bestandteil der Nutzerfreigabe.
- **Korrektur:** Einen einheitlichen Ablagepfad festlegen und ausschließlich die konkreten, integritätsgeprüften Artefakte des betreffenden Laufs ausnehmen. Freigaben an den vollständigen Entscheidungsrecord einschließlich Revieweridentitäten, Ergebnissen, Signalen und Ausnahmebelegen binden. Kollisionen dürfen vorhandene veröffentlichte Läufe nicht ersetzen.

**R3 — Metadaten allein lösen weder veraltete Limitbelege noch die Wahl des tatsächlich aktiven Auth-Modus. Schwere: erheblich.**

- **Beleg:** [Plan:53](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:53), [Plan:85](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:85), [Anthropic-Auth:296](/home/ix/vscode/Agents/s0lite/internal/plugins/anthropic/oauth.go:296), [Gemini-Auth:248](/home/ix/vscode/Agents/s0lite/internal/plugins/gemini/oauth.go:248), [Kimi-Cache:250](/home/ix/vscode/Agents/s0lite/internal/plugins/kimi/usages.go:250).
- **Trigger:** Kimi liefert einen alten Limitwert mit unverändertem Auth-Kontext. `ObservedAt` und `AuthContextHash` sind vorhanden, aber die Messung ist veraltet oder ihr Reset bereits vergangen. Alternativ sind OAuth-Tokens vorhanden, während Anthropic ausdrücklich im API-Key-Modus läuft.
- **Wirkung:** Die definierte `unknown`-Regel erfasst fehlende Metadaten und Auth-Wechsel, jedoch keine Altersgrenze oder Reset-Auswertung. Gerade Kimi liefert veraltete Werte ausdrücklich bei **gleichem** Auth-Kontext. Dadurch können Kandidaten fälschlich ausgeschlossen und Limit-Selbstreviews begründet werden. Die Auth-Tabelle bewertet außerdem „OAuth-Adapter“ pauschal anhand ihrer Tokens, obwohl die realen Adapter vorher Modus, Schlüssel und Ziel berücksichtigen.
- **Korrektur:** Zuerst denselben effektiven Auth-Modus wie der jeweilige Requestpfad bestimmen; anschließend dessen Credentials bewerten. Für Limitbelege ursprüngliche Messzeit, maximale Gültigkeit, Reset-Auswertung und Bindung an Endpunkt/Modell/Auth-Kontext festlegen. Veraltete Werte werden `unknown`; der Hook-Abruf darf ihre Messzeit nicht erneuern. Der reale Kimi-Cache unterscheidet Kontext und Frische bereits separat in [usages.go:288](/home/ix/vscode/Agents/s0lite/internal/plugins/kimi/usages.go:288).

**R4 — Die neue Prioritätstabelle enthält weiterhin den alten Konflikt. Schwere: erheblich.**

- **Beleg:** [Plan:63](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:63), insbesondere Zeilen 66–68.
- **Trigger:** Provider `openai`, Modell `claude-*`, kein Benutzer-Override.
- **Wirkung:** Nach der nummerierten Priorität gewinnt die eingebaute Modellzuordnung vor dem Provider-Default. Die unmittelbar folgende Konfliktregel nennt genau diese Kombination dagegen „gleichrangig“ und verlangt `unknown`. Derselbe Kandidat kann somit abhängig von der Implementierung als Anthropic oder als unbekannt gelten; das verändert die Unabhängigkeitsentscheidung.
- **Korrektur:** Eine einzige Entscheidung festlegen: Entweder sind beide eingebauten Angaben gleichrangig und Widersprüche ergeben `unknown`, oder die Modellzuordnung gewinnt ausdrücklich. Den Beispielsfall als Resolver-Test aufnehmen. Die Benutzer-Override- und Aggregatorregeln sind gegenüber Runde 2 wesentlich klarer.

**R6 — Eine Ausschlussliste ist noch keine auftragsbezogene Lesefreigabe; vorherige Records sind nicht an einen Vorgängerlauf gebunden. Schwere: erheblich.**

- **Beleg:** [Plan:90](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:90), [Plan:93](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:93).
- **Trigger:** Im Snapshot liegt eine reguläre, nicht ausgeschlossene Datei außerhalb des freigegebenen Reviewumfangs, beispielsweise `data/kunden.csv`. `review_grep` oder `review_read_file` liest sie. Alternativ wird ein schema-valides Record aus einem anderen, überholten Lauf derselben Task als `previousRecord` geladen.
- **Wirkung:** Für die Tools ist keine explizite erlaubte Pfadmenge definiert. Ein Secret-Scanner kann weder eine Datenfreigabe ersetzen noch beliebige vertrauliche Inhalte erkennen. Repository- und Task-Gleichheit verhindern zudem nicht, dass ein unpassender Vorgängerlauf die aktuelle Bewertung beeinflusst.
- **Korrektur:** Die erlaubte Lesemenge als Bestandteil des Handoffs/Snapshots festlegen und bei allen Tools vor dem Lesen durchsetzen; Ausschlüsse gelten zusätzlich. `previousRecord` an die ausdrücklich referenzierte Vorgänger-`runId` und deren geprüften Digest binden. Die neuen `.s0lite`-/Symlink-Ausschlüsse sowie Schema- und Größenlimits schließen wichtige Teilprobleme, aber nicht diese beiden Verträge.

**R8 — Das Git-Profil bleibt von lokaler Konfiguration abhängig. Schwere: erheblich.**

- **Beleg:** [Plan:72](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:72), [Plan:74](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:74).
- **Trigger:** Ein Repository setzt beispielsweise `color.diff=always` oder abweichende `diff.srcPrefix`-/`diff.dstPrefix`-Werte.
- **Wirkung:** `GIT_CONFIG_NOSYSTEM` und `GIT_CONFIG_GLOBAL` deaktivieren keine lokale Repositorykonfiguration. `color.ui=false` neutralisiert die speziellere Einstellung `color.diff` nicht. Explizite Präfixoptionen fehlen ebenfalls. Derselbe Commitbereich kann daher unterschiedliche Patchbytes und Digests erzeugen.
- **Korrektur:** Das versionierte Profil muss die verbleibenden Konfigurationseinflüsse ausschließen, insbesondere mit `--no-color` und festen Quell-/Zielpräfixen sowie einer kontrollierten Git-Umgebung. Die Gegentestfälle müssen ausdrücklich lokale Konfiguration umfassen. Die getrennte Ableitung von Status, Binärmerkmal und Bundles ist jetzt sachlich richtig.

**3. Erwogene, aber ausgeschlossene Risiken und Annahmen**

- **Native Umsetzung grundsätzlich ungeeignet:** ausgeschlossen. [Client.Complete:1504](/home/ix/vscode/Agents/s0lite/internal/llm/client.go:1504), API-Dispatch und Pluginregistrierung bieten geeignete Erweiterungspunkte. `CompleteIsolated`, `Request.Isolated`, `auth_ready` und `RateLimitEvidence` sind geplante Erweiterungen, keine vorhandenen Fähigkeiten.
- **Erneut unberücksichtigte Streaming-Hooks:** auf Planebene ausgeschlossen. `Calling`, verschachtelte Aufrufe und lokaler Tooltext-Fallback sind ausdrücklich erfasst. Das passt zu den realen Aufrufen in Anthropic, Codex und Gemini. Die vorgesehenen Adaptertests bleiben erforderlich.
- **Automatisches Login-Popup:** in den geprüften normalen Auth-/Fetch-Pfaden nicht belegt. Sie verwenden Tokens, aktualisieren sie oder liefern Fehler. Codex kann ohne Token weiterlaufen; das ist eine Readiness-Frage, kein automatischer Login.
- **Routerzustand als verlässliche Writer-Herkunft:** wird richtigerweise nicht mehr vorausgesetzt. Der vorbereitete Request wird bei [client.go:1559](/home/ix/vscode/Agents/s0lite/internal/llm/client.go:1559) an `llm.complete` übergeben, auch bei API-Fehlern.
- **Fehlender blockierbarer Tool-Hook:** ausgeschlossen. [registry.go:405](/home/ix/vscode/Agents/s0lite/internal/tools/registry.go:405) umschließt den tatsächlichen Tool-Aufruf. Die Zielermittlung im Terminal bleibt ein noch nachzuweisender Integrationspunkt.
- **Ungeeignete Config-Persistenz:** ausgeschlossen. [config.go:455](/home/ix/vscode/Agents/s0lite/internal/core/config.go:455) bestätigt Lock und atomare Speicherung. Diese Eigenschaften gelten nicht automatisch für Reviewrecords.
- **`os.Root` als Sicherheitsgarantie:** nicht vorausgesetzt; der aktuelle Plan verwendet Git-Bäume beziehungsweise eingefrorene reguläre Dateien. **Annahme:** Die Isolation begrenzt Modellwerkzeuge innerhalb eines vertrauenswürdigen Hostprozesses und verspricht keine Prozess-Sandbox.
- **Exakte Brain-Policy-Parität:** **Annahme:** nicht verlangt. Native, konfigurierbare Regeln einschließlich ausdrücklich begründeter Ausnahmen sind zulässig. Deshalb werden die präzisierten Stufe-3- und Limit-Selbstreview-Ausnahmen nicht allein wegen ihrer Abweichung vom Brain beanstandet.

**4. Stärkster Einwand und fachliches Gesamturteil**

Der stärkste Einwand bleibt die Verlässlichkeit einer grünen Entscheidung: Nachweisintegrität, Nutzerfreigabe, Vendorzuordnung und zulässige Prüfdaten ergeben weiterhin keinen vollständig eindeutigen Vertrag.

Die native Go-Architektur ist tragfähig. **R2, R5 und R7 sind auf Planebene behoben; R1, R3, R4, R6 und R8 bleiben offen.** Die Statusbehauptung „R1–R8 behoben“ ist damit nicht bestätigt. Vor einer Umsetzung sollte insbesondere der Evidenzvertrag vereinheitlicht werden; weitere Einzelergänzungen ohne gemeinsame Prüfung seiner Invarianten würden die bereits erkennbare Widerspruchsgefahr erhöhen.