# Projektregeln — s0lite

Dieses Projekt benötigt kein externes Brain-Repository; für dieses Repo gelten die hier dokumentierten Projektregeln. Hinweis: Die s0lite-Laufzeit kann je nach Konfiguration und Verzeichnishierarchie übergeordnete/persönliche AGENTS.md-Dateien sowie globale User-Skills (`~/.agents/skills`) laden; mit `S0LITE_ISOLATE=1` bzw. `context.isolate: true` werden persönliche und übergeordnete `AGENTS.md` übersprungen sowie globale/übergeordnete Skill-Roots ausgeschlossen; geprüft werden nur `cwd/AGENTS.md` bzw. `cwd/.s0lite/AGENTS.md` sowie `cwd/.agents` bzw. `cwd/.s0lite` (nicht zwingend Repo-Root) (ein reiner Discovery-Filter; ein gültiges `S0LITE_ISOLATE=0` überstimmt `context.isolate: true`, konfigurierte Plugin-Skills und `config.json` bleiben geladen).
Deutsch kommunizieren.
Projekt-Einstieg: [`README.md`](README.md).
Tech-Stack: Golang (`go1.26+`), Single-Binary, keine externen Modulabhängigkeiten.

<!-- nfr-template:v1 begin -->
<a id="nichtfunktionale-anforderungen"></a>
## Nichtfunktionale Anforderungen

Diese Anforderungen gelten für neue und geänderte Arbeit im Projektscope.
Strengere lokale Regeln bleiben verbindlich. Die Aufnahme dieses Abschnitts
ist kein Nachweis, dass der Bestand die Anforderungen bereits erfüllt.

- **Clean Code — Stufe Weiß:** Das gesamte
  [Clean-Code-Developer-Wertesystem](https://clean-code-developer.de/die-grade/weisser-grad/)
  (Bezugsstand 04.10.2026) als kontinuierliche Praxis anwenden: verständliche Namen, kleine kohärente
  Einheiten, klare Zuständigkeiten, explizite Verträge, KISS/DRY/SOLID mit
  Augenmaß, passende Tests, Refactoring und regelmäßige Reflexion.
  Keine unnötigen Abstraktionen; Weiß ist keine Zertifizierung oder Bewertung.
- **Wartbarkeit:** Änderungen lokal begrenzen, Schnittstellen und Abhängigkeiten
  nachvollziehbar halten. Entscheidungen und Betriebswissen im Repo pflegen;
  Doku bei Änderungen nachziehen. Reproduzierbare Builds und passende
  Format-, Analyse- und Regressionchecks für vorhandene Software verwenden.
- **Ausfallsicherheit:** Ungültige Eingaben und Ausfälle explizit behandeln;
  keine stillen Ersatzwerte oder Erfolgsmeldungen. Externe Aufrufe begrenzen
  (Timeouts, endliche Retries; Wiederholung nur bei sicherer Semantik).
  Teilfehler eingrenzen, Datenintegrität schützen und Fehler beobachtbar machen.
  Für persistente Nutzerdaten und betriebene Dienste Wiederherstellung,
  Backup/Restore und gegebenenfalls Rollback passend zum Risiko festlegen und prüfen.
- **Informationssicherheit:** Eingaben an Vertrauensgrenzen validieren,
  minimale Rechte und sichere Voreinstellungen verwenden. Secrets aus Git,
  Logs und Ausgaben fernhalten. Abhängigkeiten und betroffene Angriffsflächen
  prüfen; neue Sicherheitsbefunde bewerten und vor Auslieferung beheben oder
  eine begründete, ausdrücklich akzeptierte Ausnahme im Repo dokumentieren.
- **Datenschutz:** Nur zweckgebundene, erforderliche Daten verarbeiten und
  speichern. Datenflüsse, Zugriffe, Aufbewahrung und Löschung im Projekt
  festhalten, soweit personenbezogene Daten betroffen sind. Synthetische
  Testdaten bevorzugen; Logs und Telemetrie minimieren. Reale personenbezogene
  oder vertrauliche Daten nur innerhalb der konkret geltenden Anbieter-,
  Vertrags- und Freigabegrenzen an externe Dienste oder KI übergeben.

**Nachweis bei Änderungen:** Betroffene Qualitätsbereiche benennen und
passende Prüfungen mit beobachtetem Ergebnis dokumentieren. Bei Laufzeitwirkung
relevante Fehler-/Wiederanlaufpfade, bei Sicherheits- oder Datenschutzwirkung
Vertrauensgrenzen beziehungsweise Datenflüsse mitprüfen. Nicht anwendbare
Kriterien begründen; fehlende Prüfungen und verbleibende Risiken offen nennen.
Keine pauschale Konformitätsbehauptung ohne Nachweis.
Nachweise datensparsam führen: Test/Version, Status und knappe Ergebnisse
bevorzugen; keine Secrets, realen personenbezogenen Daten, vertraulichen
Payloads oder vollständigen Logs aufnehmen. Notwendige Ausschnitte redigieren
oder synthetische Werte verwenden; geschützte Artefakte nur innerhalb ihrer
Zugriffs- und Aufbewahrungsgrenzen referenzieren.
<!-- nfr-template:v1 end -->
