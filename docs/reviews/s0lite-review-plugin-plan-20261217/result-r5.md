Urteil: offen

**1. Geprüfter Scope, Stand und nicht prüfbare Teile**

Re-Review von R3, R6 und R8 aus Runde 4 gegen den aktuellen Plan, die Vorgängerreviews und die freigegebenen Codepfade: LLM-Client und Typen, Router, vier Provider einschließlich Auth-/Limitpfaden, Usage, Plugin-/Config-Infrastruktur, Tool-Dispatch und Terminal-Verdrahtung.

Plan-SHA-256 zu Beginn und Abschluss bestätigt:

`19afb90c23fd650281a775b7fe9a66fbacb31fc7fc5b7cb76660c1bf0c31ab38`

`base=head=6064a61e78590ca939879c848391b2ee5a5f7a56` bleibt die übernommene Handoff-Angabe; geprüft wurden die freigegebenen Arbeitsbaumdateien.

Definition of Done: Jeden Restbefund anhand des aktuellen Planvertrags und realer Schnittstellen abschließen oder einen konkreten verbleibenden Fehlermodus belegen.

| Befund | Ergebnis auf Planebene |
|---|---|
| R3 – Auth-/Limitbelege | Behoben |
| R6 – Dateifreigabe/direkter Diff | Behoben |
| R8 – kanonischer Diff | Teilweise behoben; weiterhin offen |

Keine Mutationen, Builds, Go-Tests oder Provideraufrufe ausgeführt. Die Git-Gegenprüfung erfolgte lesend mit `--no-index`. Künftige Laufzeitisolation, Provider-Verfügbarkeit und Terminal-CWD-Ermittlung sind nicht nachgewiesen; `internal/terminal` liegt außerhalb des Lesescopes.

**2. Konkrete Befunde**

**R8 — Das Git-Profil bleibt konfigurationsabhängig. Schwere: erheblich.**

- **Beleg:** [docs/plans/review-plugin.md:72](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:72), gemeinsame Prof ilverwendung in [Zeile 74](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:74).
- **Trigger:** `diff.suppressBlankEmpty=true` gegenüber `false`, sobald der Patch leere Kontextzeilen enthält. Das Profil überschreibt diese Einstellung nicht.
- **Reproduktion:** Unter Git 2.43.0 wurde das vollständige neue Profil einschließlich der vorgesehenen Umgebungsvariablen auf einen `--no-index`-Vergleich von `result-r3.md` und `result-r4.md` angewandt. Die Einstellung wurde ausschließlich prozesslokal mit `git -c` variiert.
- **Nachweis:** Mit `false` enthielt der Patch 20 Kontextzeilen mit einem einzelnen Leerzeichen; mit `true` stattdessen 20 vollständig leere Zeilen. Die SHA-256-Digests unterschieden sich:

  ```text
  false: 2ab1d7786a8cfae8bb3411cd62bf4e20ebe37bb4334c0e6dffe637ad53b834f1
  true:  29b5a9d564c2b5fa85948badc66e74f6e3e9cc50790ed557ce7d3ef2dd49687f
  ```

  Beide Aufrufe lieferten erwartungsgemäß Exit 1 für vorhandene Unterschiede, ohne Fehlermeldung.
- **Wirkung:** Identische Eingaben erzeugen unterschiedliche Nachweisdigests. Die zugesicherte kanonische Evidenzbasis ist damit weiterhin nicht erfüllt; erneute Erzeugung kann unbegründete Abweichungen verursachen. Eine falsche grüne Freigabe ist durch diesen Gegencheck allein nicht belegt.
- **Korrektur:** Mindestens `diff.suppressBlankEmpty=false` verbindlich setzen. Darüber hinaus die Konfigurationsabschirmung als Ganzes prüfen und diesen Gegenfall in die vorgesehenen Git-Konfigurationstests aufnehmen. Eine weitere Einzeloption allein beweist noch keine vollständige Unabhängigkeit.

**Behobene Teile von R8:** `-O/dev/null` beseitigt den bisherigen Orderfile-Fehler. Mit `--full-index` erzeugten `core.abbrev=7` und `core.abbrev=12` im Gegencheck identische Patchbytes.

**R3 abgeschlossen:** [Plan:85](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:85) verlangt jetzt vor jeder Ausschlussentscheidung den Kandidatenabgleich von Auth-Kontext, effektivem Endpunkt und Modell beziehungsweise ausdrücklich definiertem gemeinsamem Limitbereich. Fehlende, abweichende oder veraltete Belege ergeben `unknown`. Das berücksichtigt die reale Modellprüfung in [usage.go:559](/home/ix/vscode/Agents/s0lite/internal/extensions/usage.go:559) und den modellbezogenen Kimi-Cache mit Auth-/Endpunktprüfung in [usages.go:239](/home/ix/vscode/Agents/s0lite/internal/plugins/kimi/usages.go:239).

**R6 abgeschlossen:** [Plan:90](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:90) erstreckt Lesefreigabe und Ausschlüsse ausdrücklich auf direkte Commit-/Arbeitsbaum-Diffs vor Promptaufbau und Persistierung. Nicht freigegebene Inhalte führen zum Abbruch oder zu einem Coverage-Defizit, das `erfuellt` verhindert. Die Vorgängerlaufbindung bleibt in [Plan:93](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:93) erhalten.

**3. Erwogene, aber ausgeschlossene Risiken und Annahmen**

- **Ungeeignete native Schnittstellen:** ausgeschlossen. `Complete`, API-/Auth-/Fetch-Dispatch, Router-Hooks und Config-Persistenz bieten die vorgesehenen Erweiterungspunkte. `CompleteIsolated`, `Request.Isolated`, `auth_ready` und `RateLimitEvidence` sind ausdrücklich geplante Erweiterungen.
- **Erneut übersehene Streaming-Hooks:** auf Planebene ausgeschlossen. Die realen `Calling`-Aufrufe in Anthropic, Codex und Gemini sowie der geteilte `withoutTools`-Zustand sind ausdrücklich berücksichtigt.
- **Automatisches Login-Popup:** in den geprüften normalen Auth-/Fetch-Pfaden nicht belegt. Diese verwenden beziehungsweise erneuern Tokens oder liefern Fehler. Die Readiness-Prüfung muss weiterhin den jeweiligen effektiven Auth-Modus übernehmen.
- **Secret-Scan als Datenfreigabe oder `os.Root` als Sandbox:** wird nicht vorausgesetzt. Freigabeprüfung, Snapshotbindung und Symlink-Ausschluss bilden eigene Grenzen. **Annahme:** Der Hostprozess ist vertrauenswürdig; der Scanner garantiert keine Erkennung beliebiger vertraulicher Inhalte.
- **Delivery-Guard bereits bewiesen:** ausdrücklich nicht bestätigt. Der blockierbare Hook existiert in [registry.go:405](/home/ix/vscode/Agents/s0lite/internal/tools/registry.go:405); die tatsächliche Zielermittlung bleibt Integrationsnachweis.
- **Brain-Parität als Pflicht:** **Annahme:** nicht verlangt. Native konfigurierbare Produktregeln sind zulässig. Vendor-Priorität, Stufenaggregation und Kaskadenausschlüsse enthalten durch die aktuellen Korrekturen keinen belegten neuen Widerspruch.

**4. Stärkster Einwand und fachliches Gesamturteil**

Der stärkste Einwand bleibt die zugesicherte Reproduzierbarkeit der Evidenz: Eine wachsende Liste einzelner Git-Overrides ersetzt noch keinen nachgewiesen kontrollierten Erzeugungspfad.

Die native Go-Architektur ist tragfähig. **R3 und R6 sind auf Planebene vollständig behoben; R8 bleibt wegen des reproduzierten Konfigurationseinflusses offen.**