Urteil: offen

**1. Geprüfter Scope, Stand und Grenzen**

Geprüft wurde der überarbeitete Plan gegen B1–B13 des Vorgängerreviews und die freigegebenen Implementierungen: LLM-Client und Typen, Router, vier Provider-Adapter einschließlich relevanter Auth-/Usage-Pfade, Config-/Plugin-Infrastruktur, Tool-Dispatch und Terminal-Verdrahtung.

Der Plan-Digest wurde zu Beginn und Abschluss bestätigt: `ffdf462b6b90abb36fdfe1f79a8e233299a00f34f6b587f85a2865de1fb95a2b`. `base=head=6064a61e78590ca939879c848391b2ee5a5f7a56` bleibt die übernommene Handoff-Angabe; geprüft wurde der Arbeitsbaum.

Definition of Done: Jeden Altbefund gegen den neuen Plan und die realen Schnittstellen einordnen, verbleibende Fehlermodi belegen und neue Widersprüche benennen. Diese Prüfung ist abgeschlossen; **nicht alle 13 Befunde sind vollständig behoben**.

| Altbefund | Ergebnis auf Planebene |
|---|---|
| B1 – durchgängige Isolation | Behoben: `Calling`, verschachtelte Aufrufe und lokaler Tooltext-Zustand ausdrücklich erfasst. |
| B2 – Request-Vertrag | Teilweise behoben; R2. |
| B3 – Auth-/Limit-Vorprüfung | Teilweise behoben; R3. |
| B4 – Retry/Fallback | Behoben: endliche Retries, sofortige 429-Rückgabe, getrennte Deadlines und Fehlererhalt. |
| B5 – Writer-Herkunft/Vendor | Wesentlich behoben: taskbezogene Menge statt momentaner Auswahl, unbekannte Herkunft bleibt offen. Prioritätswiderspruch verbleibt; R4. |
| B6 – konsistenter Quellstand | Snapshot-Trennung behoben; Behandlung unvollständiger Coverage bleibt offen; R7. |
| B7 – Secret-Pfadausschlüsse | Symlink-Umgehung behoben; Lesemenge und private Konfiguration bleiben unvollständig; R6. |
| B8 – lokale Ressourcenlimits | Für die beschriebenen Read-Tools auf Planebene behoben. |
| B9 – durchgängiger Datenschutz | Gemeinsames Scan-Gate ergänzt; Herkunft und Umfang vorheriger Records bleiben offen; R6. |
| B10 – Evidenzbindung | Teilweise behoben; R1. |
| B11 – Stufen-/Ausnahmeverträge | Teilweise behoben; R5. |
| B12 – Delivery-Zielbindung | Auf Anforderungsebene behoben; technische Terminal-Anbindung noch nicht nachgewiesen. |
| B13 – reproduzierbarer Diff | Nicht vollständig behoben; R8. |

Keine Mutationen, Builds oder Tests ausgeführt. `go test ./...` und `go test -race ./...` bleiben Umsetzungsnachweise; ihre Ausführung wäre mit Schreibverbot und dem begrenzten Lesescope nicht vereinbar. Reale Provider-Verfügbarkeit, künftige Laufzeitisolation und die interne Terminal-CWD-Ermittlung sind nicht nachgewiesen. `internal/terminal` liegt außerhalb des erlaubten Lesebereichs.

**2. Konkrete Befunde**

**R1 — Die Ausnahme für Nachweisdateien kann ungeprüfte Änderungen freigeben; Freigaben bleiben unvollständig gebunden. Schwere: erheblich.**

- **Beleg:** [Plan:20](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:20), [Plan:107](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:107), [Plan:109](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:109), [Plan:110](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:110).
- **Trigger:** `recordDir` wird auf einen bestehenden relativen Ordner wie `docs` gesetzt. Nach dem Review ändert ein Folgecommit dort einen Architekturplan oder Regeln. Alternativ ändern sich Reviewergebnisse bei gleichem Lauf-/Diffbezug.
- **Wirkung:** `<recordDir>/**` erklärt sämtliche Dateien unter diesem konfigurierbaren Ordner zu zulässigen Nachweisänderungen. Die Ausnahme kann damit B10 erneut erzeugen. `runId + diffSha256` bindet eine Nutzerfreigabe außerdem nicht ausdrücklich an Ergebnisinhalte und offene Lücken. Eine unveränderliche **ID** allein garantiert keine unveränderlichen Artefakte. Einzelne Tempfile-Renames definieren noch keinen vollständigen Veröffentlichungs- und Integritätsvertrag.
- **Korrektur:** Ausnahme auf konkret erzeugte Nachweisdateien in einem reservierten Verzeichnis beschränken; relative Pfade einschließlich Traversal/Symlinks validieren. Freigaben an einen Digest des vollständigen Entscheidungsrecords binden. Veröffentlichung vollständiger Läufe, Kollisionsbehandlung und Ablehnung beschädigter oder nachträglich veränderter Records festlegen.

**R2 — Der Request-Builder verliert bestehende Modellparameter. Schwere: erheblich.**

- **Beleg:** [Plan:43](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:43), [Plan:46](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:46), [params.go:125](/home/ix/vscode/Agents/s0lite/internal/extensions/params.go:125), [params.go:137](/home/ix/vscode/Agents/s0lite/internal/extensions/params.go:137), [types.go:804](/home/ix/vscode/Agents/s0lite/internal/llm/types.go:804).
- **Trigger:** Das gewählte Modell benötigt Einstellungen aus `providers.<provider>.models.<model>.body`; der isolierte Aufruf überspringt `llm.current`.
- **Wirkung:** Die neue Merge-Reihenfolge enthält nur `Provider.Body` und das Reviewprofil. Der im Bestand ausdrücklich eingemischte Modell-Body entfällt. Ein vollständiger `Provider` übernimmt diese Parameter nicht automatisch in `Request.Body`. Zusätzlich fehlt die Priorität zwischen dem gemappten Reasoning-Wert und einem widersprechenden Reasoning-Feld im Profil-Body.
- **Korrektur:** Modell-Body ausdrücklich in die Merge-Reihenfolge aufnehmen oder dessen Nichtübernahme als bewussten Produktvertrag festlegen. Reasoning-Konflikte deterministisch auflösen beziehungsweise ablehnen. Tatsächlich gesendete Payloads je Adapter prüfen; die derzeit genannte Streaming-Isolationsprüfung deckt diesen Fehler nicht ab.

**R3 — Limitbelege lassen sich mit der bestehenden Schnittstelle nicht zuverlässig als frisch und zum Auth-Kontext passend bewerten. Schwere: erheblich.**

- **Beleg:** [Plan:51](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:51), [Plan:89](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:89), [types.go:264](/home/ix/vscode/Agents/s0lite/internal/llm/types.go:264), [kimi/usages.go:226](/home/ix/vscode/Agents/s0lite/internal/plugins/kimi/usages.go:226), [kimi/usages.go:250](/home/ix/vscode/Agents/s0lite/internal/plugins/kimi/usages.go:250).
- **Trigger:** Kimi liefert einen veralteten Cachewert vor Abschluss des Hintergrund-Refreshs; oder ein eigener Review-Cache wird nach Konto-/Auth-Wechsel weiterverwendet.
- **Wirkung:** `RateLimits` enthält weder Beobachtungszeit noch Auth-Zuordnung. Kimi gibt bewusst alte Werte zurück. Ein beim Hook-Aufruf gesetztes `observedAt` würde deren Alter verschleiern. Der Plan ergänzt Metadaten für den eigenen Response-Cache, aber keinen entsprechenden Vertrag für Hook-Ergebnisse und keine Auth-Bindung. Dadurch können Kandidaten falsch ausgeschlossen und Ausnahmebelege falsch erzeugt werden.
- **Korrektur:** Einen Limitbeleg mit ursprünglicher Messzeit, Quelle, Endpunkt sowie nicht geheimem Auth-Kontextbezug definieren. Fehlende Metadaten müssen `unknown` ergeben. Für `auth_ready` zusätzlich eine Entscheidungstabelle verlangen: tatsächlich aktiver API-Key-/OAuth-Modus, abgelaufenes Token mit Refresh-Möglichkeit und unbekannte Ablaufzeit. Tokenbesitz allein beweist keine Verfügbarkeit; die vorhandenen Adapter wählen den Auth-Modus bereits unterschiedlich, etwa [anthropic.go:136](/home/ix/vscode/Agents/s0lite/internal/plugins/anthropic/anthropic.go:136).

**R4 — Die Vendor-Priorität widerspricht der Konfliktregel. Schwere: erheblich.**

- **Beleg:** [Plan:65](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:65), [Plan:68](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:68).
- **Trigger:** Eine ausdrückliche Benutzerzuordnung widerspricht einem eingebauten Provider-Default; oder ein Modell hinter `custom` benötigt eine Benutzerzuordnung.
- **Wirkung:** Einerseits haben Benutzerzuordnungen höchste Priorität, andererseits führen Provider-/Modellwidersprüche zu `unknown`; bei Aggregatoren soll ausschließlich die Modell-ID entscheiden. Es bleibt offen, ob eine explizite Providerzuordnung dort überhaupt zulässig ist und welche Zuordnungen einen Konflikt auslösen. Unterschiedliche Implementierungen können denselben Reviewer als unabhängig zulassen oder sperren.
- **Korrektur:** Konfliktprüfung und Prioritätsauflösung in einer gemeinsamen Entscheidungstabelle festlegen. Insbesondere unterscheiden zwischen einem absichtlichen Benutzer-Override und widersprüchlichen gleichrangigen Angaben. Die API-Modell-ID unverändert zu lassen ist dagegen richtig.

**R5 — Stufenmatrix, Ausnahmen und Zweitreviewer ergeben noch keinen eindeutigen Entscheidungsautomaten. Schwere: erheblich.**

- **Beleg:** [Plan:77](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:77), [Plan:81](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:81), [Plan:86](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:86), [Plan:91](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:91), [Plan:110](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:110).
- **Trigger:** Ein kleiner Architekturplan wird ohne expliziten Trigger gestartet; ein Stufe-3-Lauf enthält fehlende Signalfelder oder widersprechende Reviewerurteile; Kandidat A scheitert mit 429 und Kandidat B mit Auth-Fehler.
- **Wirkung:** Die behauptete automatische Plan-/Architekturerkennung hat weiterhin keine konkrete Ableitungsregel. Nur explizit `false` erzwingt einen Zweitreviewer; fehlende Werte und die Aggregation widersprechender Ergebnisse bleiben ungeregelt. Die globale Same-Vendor-Ausnahme kollidiert mit „anbieterübergreifend“ in Stufe 3. Beim Limit-Selbstreview erfüllt das gemischte Beispiel wörtlich „alle geprüft, mindestens einer Limit“, obwohl Auth-Fehler ausdrücklich keinen Limitnachweis liefern sollen.
- **Korrektur:** Mindeststufe einschließlich Triggererkennung, Pflichtfeldvalidierung, zulässige Ausnahmen je Stufe und Ergebnisaggregation festlegen. Fehlende Signale müssen offen bleiben. Für jeden Kandidaten einen zulässigen Ausschlussgrund verlangen und ausdrücklich entscheiden, ob gemischte Limit-/Auth-Ausfälle ein Selbstreview erlauben. Das Gate muss diese Regeln selbst prüfen.

**R6 — Die Dateifreigabe und der Vertrag für vorherige Records bleiben unvollständig. Schwere: erheblich.**

- **Beleg:** [Plan:95](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:95), [Plan:101](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:101), [Plan:103](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:103), [types.go:314](/home/ix/vscode/Agents/s0lite/internal/llm/types.go:314).
- **Trigger:** Eine private `.s0lite/config.json` mit einem direkt eingetragenen, nicht signaturerkennbaren Schlüssel liegt im lesbaren Snapshot. Oder `previousRecord` stammt aus einem anderen Repository beziehungsweise Auftrag.
- **Wirkung:** Die Ausschlussliste blockiert diesen Konfigurationspfad nicht; der Provider-Typ erlaubt direkte Schlüsselwerte. Eine explizit freigegebene Lesemenge fehlt weiterhin. Das gemeinsame Scan-Gate ist eine Verbesserung, ersetzt aber weder Pfadautorisierung noch Herkunftsprüfung. Für `previousRecord` fehlen außerdem Größen- und Herkunftsgrenzen.
- **Korrektur:** Gemeinsame Lesefreigabe für beide Snapshot-Modi definieren, private Konfigurationsbereiche standardmäßig ausschließen und Ausnahmen bewusst freigeben. Vorherige Records an Repository, Task und Vorgängerlauf binden und vor dem Laden begrenzen. Das Symlink-Verbot schließt den ursprünglichen Alias-Angriff; daraus folgt keine allgemeine Secretfreiheit.

**R7 — Ressourcenabbruch ist nicht an das Reviewurteil gebunden. Schwere: erheblich.**

- **Beleg:** [Plan:22](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:22), [Plan:95](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:95), [Plan:98](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:98), [Plan:110](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:110).
- **Trigger:** Der vollständige Diff überschreitet das Provider-Kontextfenster, oder die neuen Byte-/Datei-/Toolgrenzen verhindern die benötigte Prüfung.
- **Wirkung:** Alte und neue Git-Stände sind jetzt konsistent lesbar. Nicht geregelt sind jedoch ein begrenzter Diff-/Patchzugriff, die Darstellung ausgelassener Inhalte und deren Gatewirkung. Der Verifier prüft kein strukturiertes Coverage-Defizit. Ein formal erfülltes Reviewerurteil könnte daher trotz technisch unvollständiger Prüfbasis akzeptiert werden.
- **Korrektur:** Größenbehandlung schon vor Promptaufbau festlegen. Entweder begrenzten Zugriff mit expliziter Coverage-Dokumentation anbieten oder den Lauf offen abbrechen. Budgetbedingte Auslassungen müssen im Record stehen und vom Gate berücksichtigt werden.

**R8 — Das Diffprofil ist weiterhin nicht kanonisch; der Manifestbefehl liefert die behaupteten Daten nicht. Schwere: erheblich.**

- **Beleg:** [Plan:74](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:74), [Plan:75](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:75), [Plan:76](/home/ix/vscode/Agents/s0lite/docs/plans/review-plugin.md:76).
- **Trigger:** Unterschiedliche Git-Einstellungen für beispielsweise `diff.interHunkContext`, `diff.indentHeuristic`, `diff.orderFile` oder `diff.abcPrefix`; unterschiedliche Rename-Limits.
- **Wirkung:** Trotz der ergänzten Optionen können Patchbytes beziehungsweise Reihenfolge variieren. Das Manifest verwendet zudem nicht dasselbe Diffprofil. `git diff --name-status -z` liefert Pfade und Status, aber **keine Binär-Markierung und keine Bundle-Zuordnung**.
- **Korrektur:** Sämtliche relevanten Einflüsse durch eine kontrollierte Git-Umgebung beziehungsweise explizite Optionen neutralisieren und Patch-/Manifest-Erzeugung auf dasselbe Profil setzen. Binärstatus und Bundles separat ableiten. Gegensätzliche Konfigurationen sowie Binärdateien, Renames und Submodule ausdrücklich als Verifikation aufnehmen.

**3. Erwogene, aber ausgeschlossene Risiken und Annahmen**

- **Native Umsetzung grundsätzlich unmöglich:** ausgeschlossen. `Request`, API-Dispatch und Plugin-Hooks bieten geeignete Erweiterungspunkte. `go.mod` bestätigt Go 1.26.8 ohne externe Module.
- **Automatisches Login-Popup beim normalen Aufruf:** weiterhin nicht belegt. Die geprüften Auth-/Fetch-Pfade aktualisieren Tokens oder geben Fehler zurück. Readiness ist dennoch separat zu spezifizieren.
- **Writer-Tracking technisch nicht möglich:** ausgeschlossen. [client.go:1559](/home/ix/vscode/Agents/s0lite/internal/llm/client.go:1559) übergibt den vorbereiteten Request an `llm.complete`. Fehleraufrufe müssen dabei berücksichtigt werden.
- **Fehlender blockierbarer Tool-Hook:** ausgeschlossen. [registry.go:405](/home/ix/vscode/Agents/s0lite/internal/tools/registry.go:405) umschließt den tatsächlichen Tool-Aufruf. Die Zielermittlung aus einer persistenten Shell ist damit noch nicht implementiert.
- **Config-Persistenz ungeeignet:** ausgeschlossen. [config.go:455](/home/ix/vscode/Agents/s0lite/internal/core/config.go:455) bietet Lock und atomare Speicherung. Diese Eigenschaften gelten nicht automatisch für Reviewrecords.
- **`os.Root` als Prozess-Sandbox:** wird nicht vorausgesetzt. Der neue Plan nennt `os.Root` nicht mehr und setzt auf Git-Bäume beziehungsweise eingefrorene reguläre Dateien. **Annahme:** Gemeint ist eine Beschränkung der Reviewer-Werkzeuge innerhalb eines vertrauenswürdigen Hostprozesses.
- **Exakte Brain-Policy-Parität:** **Annahme:** nicht verlangt. Native, konfigurierbare Produktregeln sind zulässig; Widersprüche innerhalb dieser Regeln bleiben dennoch Befunde.
- **Schutz gegen absichtliche Shell-Umgehung:** ausdrücklich keine zugesicherte Eigenschaft. Die bekannte Regex-Grenze wird deshalb nicht erneut als Befund gewertet.

**4. Stärkster Einwand und fachliches Gesamturteil**

Der stärkste Einwand bleibt die **Verlässlichkeit einer grünen Evidenzentscheidung**: Der Plan verbessert Isolation und Snapshot-Konsistenz erheblich, lässt aber weiterhin Freigaben trotz ungeprüfter Folgeänderungen, unvollständiger Coverage oder uneindeutiger Ausnahmebedingungen zu.

Die native Go-Architektur ist tragfähig. **Der überarbeitete Plan ist mit den genannten Korrekturen weiterzuführen, aber noch nicht vollständig widerspruchsfrei und nicht als abschließend umsetzungsreif freizugeben.**