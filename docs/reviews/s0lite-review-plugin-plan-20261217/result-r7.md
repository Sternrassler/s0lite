Urteil: erfuellt

**1. Geprüfter Scope, Stand und nicht prüfbare Teile**

Re-Review des Plans mit Schwerpunkt R8 aus Runde 6. Abgeglichen wurden die Vorgängerreviews und die freigegebenen Schnittstellen: LLM-Client, Request-/Provider-Typen, Router, Anthropic/Codex/Gemini/Kimi einschließlich Auth- und Limitpfaden, Usage, Config-/Plugin-Infrastruktur, Tool-Dispatch und CLI-Verdrahtung.

Plan-SHA-256 zu Beginn und Abschluss bestätigt:

`4e547b20683519805fc9419bca60ab1f5d9d643fe887c1cd81a601e137133007`

`base=head=6064a61e78590ca939879c848391b2ee5a5f7a56` bleibt die übernommene Handoff-Angabe; geprüft wurden die freigegebenen Arbeitsbaumdateien.

**Definition of Done:** Den Runde-6-Gegenfall reproduzieren, die neue Umgebungsbereinigung dagegen prüfen und angrenzende Planverträge auf Regressionen abgleichen.

Keine Mutationen, Builds, Go-Tests oder Provideraufrufe. Die Git-Prüfungen waren lesende `--no-index`-Vergleiche, keine vollständigen Commit-Integrationstests. Künftige Laufzeitisolation und Terminal-CWD-Ermittlung sind nicht nachgewiesen; `internal/terminal` liegt außerhalb des Lesescopes.

**2. Konkrete Befunde**

**R8 — auf Planebene vollständig behoben. Ursprüngliche Schwere: erheblich. Keine neuen offenen Befunde.**

- **Beleg:** [review-plugin.md:72](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:72), gemeinsame Verwendung für Patch, Statusmanifest und Numstat in [Zeile 74](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:74).
- **Bisheriger Trigger:** Geerbtes `GIT_DIFF_OPTS=--unified=0` verändert trotz `diff.context=3` die Patchbytes.
- **Bisherige Wirkung:** Identische Eingaben ergeben unterschiedliche Evidenzdigests.
- **Korrektur:** Git erhält jetzt ausdrücklich eine Whitelist-Umgebung. Geerbte `GIT_*`-Variablen werden entfernt; ausschließlich die festgelegten Kontrollvariablen werden gesetzt. Die Prüfung geerbter Variablen ist ausdrücklich für Phase 5 verlangt. Damit wird die Einflussklasse behandelt.

**Reproduktionsnachweis:** Git 2.43.0, vollständiges Profil aus Zeile 72, Vergleich von `result-r3.md` und `result-r4.md`:

| Prüfung | Ergebnis |
|---|---|
| Negativkontrolle: `GIT_DIFF_OPTS` ungefiltert | 22.748 statt 21.612 Patchbytes; anderer Digest |
| Whitelist bei gesetztem `GIT_DIFF_OPTS` | Identisch zur bereinigten Referenz |
| Whitelist bei gesetztem `GIT_EXTERNAL_DIFF` | Identisch zur Referenz |
| Whitelist bei `GIT_CONFIG_PARAMETERS` und `GIT_CONFIG_COUNT` samt Einträgen | Identisch zur Referenz |
| Whitelist bei `GIT_DIR` und `GIT_WORK_TREE` | Identisch zur Referenz |
| Statusmanifest und Numstat unter denselben Varianten | Jeweils bytegleich |
| Vorangestelltes `diff.suppressBlankEmpty=true` beziehungsweise `false` | Durch Profiloverride identische Patchbytes |

Der bereinigte Patch besitzt weiterhin den bereits aus Runde 6 bekannten SHA-256:

`2ab1d7786a8cfae8bb3411cd62bf4e20ebe37bb4334c0e6dffe637ad53b834f1`

Alle bereinigten Vergleiche lieferten erwartungsgemäß Exit 1 für vorhandene Unterschiede, ohne Fehlermeldung. Geprüft wurde eine Umsetzung des dokumentierten Umgebungsvertrags im Prüfprozess; ein entsprechender Go-Runner existiert damit noch nicht.

**3. Erwogene, aber ausgeschlossene Risiken und Annahmen**

- **Ungeeignete native Erweiterungspunkte:** kein Befund. [Client.Complete:1504](/home/ix/vscode/Agents/s0lite/internal/llm/client.go:1504), Auth-/Fetch-/API-Dispatch, [Router-Hooks:2455](/home/ix/vscode/Agents/s0lite/internal/plugins/router/router.go:2455) und [Config.Save:455](/home/ix/vscode/Agents/s0lite/internal/core/config.go:455) tragen die Integration. `CompleteIsolated`, `Request.Isolated`, `auth_ready` und `RateLimitEvidence` bleiben ausdrücklich neue Fähigkeiten.
- **Übersehene Streaming- oder Parameterpfade:** auf Planebene berücksichtigt. `Calling`, geteilter `withoutTools`-Zustand und Modell-Body erfordern die beschriebenen Erweiterungen; die vorgesehenen Adapter-/Payloadtests bleiben notwendig.
- **Automatisches Login-Popup:** in den geprüften Auth-/Fetch-/Refreshpfaden nicht belegt. **Annahme:** Hostseitiger Token-Refresh einschließlich Credential-Persistierung bleibt zulässig; die Reviewer-Werkzeuge bleiben lesend.
- **Unpassende Limitbelege:** der Kandidaten-, Endpunkt-, Auth- und Frischeabgleich berücksichtigt die reale Auswahlprüfung in [usage.go:559](/home/ix/vscode/Agents/s0lite/internal/extensions/usage.go:559) und Kimis veraltete Cachewerte in [usages.go:239](/home/ix/vscode/Agents/s0lite/internal/plugins/kimi/usages.go:239).
- **`os.Root` oder Secret-Scan als vollständige Sicherheitsgrenze:** wird nicht vorausgesetzt. Snapshotbindung, Lesefreigabe, Symlink-Ausschluss und Prüfung direkter Diffs sind separat vorgeschrieben. **Annahme:** Der Hostprozess ist vertrauenswürdig; Secret-Erkennung ersetzt keine Datenfreigabe.
- **Delivery-Guard bereits bewiesen:** ausdrücklich nicht bestätigt. Der blockierbare [Tool-Hook:405](/home/ix/vscode/Agents/s0lite/internal/tools/registry.go:405) existiert; zuverlässige Zielermittlung bleibt Integrationsnachweis.
- **Brain-Parität:** **Annahme:** Exakte Regelparität ist nicht verlangt. Native konfigurierbare Produktregeln sind zulässig. Vendor-Priorität, Stufenaggregation und Kaskadenausschlüsse zeigen keinen durch diese Änderung entstandenen Widerspruch.
- **Universelle Git-Reproduzierbarkeit:** nicht aus diesem Gegencheck abgeleitet. Unterschiedliche Git-Versionen, Attribute sowie vollständige Commit-/Rename-/Binärfälle wurden nicht experimentell abgedeckt.

**4. Stärkster Einwand und fachliches Gesamturteil**

Der stärkste Einwand bleibt die Umsetzungskomplexität der durchgängigen Isolation und Evidenzbindung im gemeinsam genutzten Hostprozess. Die einzelnen Verträge müssen auch über Adapter, Werkzeuge, Persistierung und Delivery hinweg zusammenwirken; das erfordert die geplanten Integrationstests.

Die native Go-Architektur ist tragfähig. **Der verbliebene Runde-6-Befund R8 ist im Plan vollständig behoben; das gezielte Re-Review ist erfüllt.** Dies bestätigt den Planvertrag, nicht die Laufzeitkorrektheit einer späteren Implementierung.