Urteil: offen

**1. Geprüfter Scope, Stand und nicht prüfbare Teile**

Geprüft wurde der Plan gegen R1, R3, R4, R6 und R8 aus Runde 3 sowie die freigegebenen Implementierungen: LLM-Client und Typen, Router, vier Provider-Adapter samt Auth-/Limitpfaden, Usage, Config-/Plugin-Infrastruktur, Tool-Dispatch und Terminal-Verdrahtung.

Der Plan-Digest wurde zu Beginn und Abschluss bestätigt:

`0287fae9107aa84c196aae2bd827c42f827adeefdffd0c02a80efa34f3bbb506`

`base=head=6064a61e78590ca939879c848391b2ee5a5f7a56` bleibt die übernommene Handoff-Angabe; geprüft wurden die freigegebenen Arbeitsbaumdateien.

Definition of Done: Jeden der fünf Restbefunde anhand des aktuellen Vertrags und realer Schnittstellen abschließen oder mit konkretem verbleibendem Fehlermodus belegen.

| Befund | Ergebnis auf Planebene |
|---|---|
| R1 – Nachweise/Freigabebindung | Behoben: einheitlicher Laufpfad, konkrete integritätsgeprüfte Artefakte, Kollisionsabbruch und Freigabe über `runId + recordSha256`. |
| R3 – Auth-/Limitbelege | Teilweise behoben: Auth-Modus und Frische geregelt; verbindlicher Kandidatenabgleich unvollständig. |
| R4 – Vendor-Priorität | Behoben: Modellzuordnung gewinnt ausdrücklich vor Provider-Default; widersprechende Konfliktregel entfernt. |
| R6 – Dateifreigabe/Vorgängerlauf | Teilweise behoben: Werkzeugfreigabe und Vorgängerlaufbindung ergänzt; direkter Diff-Handoff bleibt unzureichend begrenzt. |
| R8 – kanonischer Diff | Offen: reproduzierbarer Befehlsfehler und verbleibende Konfigurationsabhängigkeit. |

Keine Mutationen, Builds, Go-Tests oder Provideraufrufe ausgeführt. Die Git-Gegenprüfung erfolgte lesend mit `--no-index`. Laufzeitisolation, tatsächliche Provider-Verfügbarkeit und Terminal-CWD-Ermittlung sind nicht nachgewiesen; `internal/terminal` liegt außerhalb des erlaubten Lesebereichs.

**2. Konkrete Befunde**

**R3 — Limitbelege werden nicht ausdrücklich gegen Modell und Endpunkt des Kandidaten validiert. Schwere: erheblich.**

- **Beleg:** [Plan:85](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:85), [Plan:87](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:87). Der Bestand prüft Modellzugehörigkeit in [usage.go:559](/home/ix/vscode/Agents/s0lite/internal/extensions/usage.go:559); Kimi verwendet einen modellbezogenen Cache-Schlüssel und prüft zusätzlich den Endpunkt in [usages.go:239](/home/ix/vscode/Agents/s0lite/internal/plugins/kimi/usages.go:239).
- **Trigger:** Ein frischer Beleg für Modell A wird bei gleichem Auth-Kontext für Kandidat B ausgewertet. `Model` und `Endpoint` stehen zwar im Beleg, ihre Übereinstimmung gehört aber nicht zu den vorgeschriebenen Gültigkeitsprüfungen. Auch die Zusammensetzung von `AuthContextHash` garantiert diese Bindung nicht ausdrücklich.
- **Wirkung:** Ein Kandidat kann aufgrund fremder Limits ausgeschlossen werden. Das kann anschließend einen unberechtigten `limitSelfReview`-Ausnahmebeleg erzeugen.
- **Korrektur:** Vor jeder Ausschlussentscheidung Auth-Kontext, effektiven Endpunkt und Modell beziehungsweise ausdrücklich definierten gemeinsamen Limitbereich abgleichen. Fehlende oder unpassende Zuordnung ergibt `unknown`. Die jetzt geregelten Alters-, Reset- und Auth-Modusprüfungen lösen die übrigen Teile des Runde-3-Befunds.

**R6 — Die Lesefreigabe schützt Werkzeuge, aber nicht ausdrücklich den direkt übergebenen Diff. Schwere: erheblich.**

- **Beleg:** [Plan:22](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:22), [Plan:74](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:74), [Plan:90](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:90), [Plan:93](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:93).
- **Trigger:** Der Commitbereich enthält Änderungen an `data/kunden.csv`, während der Handoff ausschließlich Codepfade freigibt. Die Read-Tools verweigern die CSV korrekt; der vollständige Diff wird dennoch direkt in den Prompt aufgenommen. Entsprechend fehlt für Commit-Diffs eine ausdrückliche Anwendung der `.s0lite`-/`excludeGlobs`-Ausschlüsse.
- **Wirkung:** Nicht freigegebene Inhalte können den Reviewer erreichen, ohne dass dieser ein Werkzeug aufruft. `SanitizeAndScan` ersetzt keine Datenfreigabe und erkennt gewöhnliche vertrauliche Inhalte nicht zuverlässig.
- **Korrektur:** Dieselbe Freigabeprüfung vor Promptaufbau und Artefaktpersistierung auf sämtliche dateibasierten Inhalte anwenden. Enthält der Reviewumfang nicht freigegebene Änderungen, muss der Lauf abbrechen oder die Auslassung als Coverage-Defizit behandeln; ein vollständiges grünes Review darf daraus nicht entstehen.
- **Behobener Teil:** `previousRecord` ist jetzt ausdrücklich an Repository, Task, `previousRunId` und geprüften `recordSha256` gebunden.

**R8 — Das Git-Profil ist weder unmittelbar ausführbar noch vollständig konfigurationsunabhängig. Schwere: erheblich.**

- **Beleg:** [Plan:72](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:72), [Plan:74](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:74), [Plan:115](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:115).
- **Trigger und Nachweis:** Das vollständige Profil wurde unter Git 2.43.0 mit einem lesenden Diff zwischen `/dev/null` und dem Plan ausgeführt. `-c diff.orderFile=` führte zu Exit 128: `fatal: failed to read orderfile '': No such file or directory`.
- **Weiterer Nachweis:** Nach ausschließlich prozesslokaler Ergänzung von `-O/dev/null` erzeugten `core.abbrev=7` und `core.abbrev=12` unterschiedliche Indexzeilen:
  - `index 0000000..6425f7c`
  - `index 000000000000..6425f7c486e6`
- **Wirkung:** Das vorgesehene Profil kann bereits die Diff-Erzeugung abbrechen. Nach Behebung dieses Fehlers bleiben Patchbytes und Digest von einer nicht neutralisierten Git-Einstellung abhängig.
- **Korrektur:** Die Orderfile-Konfiguration wirksam neutralisieren, beispielsweise mit `-O/dev/null`, und vollständige Objekt-IDs durch `--full-index` erzwingen. Den ausführbaren Gesamtaufruf mit gegensätzlichen Konfigurationen prüfen. Die ergänzten Farb- und Präfixregeln beheben die Beispiele aus Runde 3, aber noch nicht die zugrunde liegende Fehlerklasse.
- **Nachweisgrenze:** Dies war eine Prüfung des Diff-Ausgabeprofils mit `--no-index`, kein vollständiger Commit-/Manifest-Integrationstest.

**3. Erwogene, aber ausgeschlossene Risiken und Annahmen**

- **Native Integration grundsätzlich ungeeignet:** ausgeschlossen. [Client.Complete:1504](/home/ix/vscode/Agents/s0lite/internal/llm/client.go:1504), API-Dispatch und Pluginregistrierung bieten passende Erweiterungspunkte. `CompleteIsolated`, `Request.Isolated`, `auth_ready` und `RateLimitEvidence` sind korrekt als neue Fähigkeiten geplant.
- **Streaming-Isolation erneut vergessen:** ausgeschlossen auf Planebene. Die realen `Calling`-Aufrufe in Anthropic, Codex und Gemini sowie der geteilte `withoutTools`-Zustand sind ausdrücklich berücksichtigt. Die vorgesehenen Adaptertests bleiben erforderlich.
- **Automatisches Login-Popup:** in den geprüften normalen Auth-/Fetch-Pfaden nicht belegt. Diese erneuern Tokens oder liefern Fehler. **Annahme:** Isolation erlaubt die bestehende Auth-Erneuerung einschließlich Credential-Persistierung; sie bedeutet keine vollständig schreibfreie Hostausführung.
- **Routerzustand als Writer-Herkunft:** nicht mehr vorausgesetzt. Der vorbereitete Request wird bei [client.go:1559](/home/ix/vscode/Agents/s0lite/internal/llm/client.go:1559) an `llm.complete` übergeben. Taskbezogenes Tracking ist dort grundsätzlich möglich.
- **Fehlende Integrationshooks:** ausgeschlossen. `agent.sections`, `statusline.items` und der blockierbare [tools.invoke-Dispatch:405](/home/ix/vscode/Agents/s0lite/internal/tools/registry.go:405) existieren. [Config.Save:455](/home/ix/vscode/Agents/s0lite/internal/core/config.go:455) bietet gesperrte atomare Persistierung.
- **`os.Root` als ausreichender Datenschutz:** wird nicht mehr vorausgesetzt. Der Plan setzt auf Git-Bäume beziehungsweise eingefrorene reguläre Dateien und schließt Symlinks aus. **Annahme:** Der Hostprozess ist vertrauenswürdig; eine Prozess-Sandbox ist nicht zugesichert.
- **Delivery-Guard bereits technisch bewiesen:** ausdrücklich nicht bestätigt. Ziel-Repo, Ziel-Ref und unbestimmbare Aufrufe sind auf Anforderungsebene geregelt; die Terminal-Anbindung bleibt nachzuweisen.
- **Brain-Parität als Pflicht:** **Annahme:** nicht verlangt. Native konfigurierbare Produktregeln sind zulässig. Stufenaggregation, fehlende Zweitreviewer-Signale und gemischte Kaskadenausschlüsse sind weiterhin ausdrücklich geregelt; R2, R5 und R7 werden dadurch nicht erneut geöffnet.

**4. Stärkster Einwand und fachliches Gesamturteil**

Der stärkste Einwand bleibt die durchgängige Bindung zwischen freigegebenen Prüfdaten, Kandidatenevidenz und grüner Entscheidung: Einzelne Schutzregeln sind präzise, gelten aber noch nicht ausdrücklich an allen Übergängen.

Die native Go-Architektur ist tragfähig. **R1 und R4 sind auf Planebene behoben; R3, R6 und R8 bleiben offen.** Der Plan ist mit den genannten Korrekturen weiterzuführen, aber noch nicht vollständig widerspruchsfrei freizugeben.