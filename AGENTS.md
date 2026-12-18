# Projektregeln — s0lite

Vor substantieller Arbeit `~/vscode/brain/INDEX.md` und den Bootstrap-Kern
des dort verlinkten Workflow-Harness lesen (`workflow-harness.md#bootstrap-kern`
bis `Detailrouting`), danach nur ausgelöste Detailmodule. Deutsch kommunizieren.
Projekt-Einstieg: [`README.md`](README.md).

<!-- nfr-template:v1 begin -->
<a id="nichtfunktionale-anforderungen"></a>
## Nichtfunktionale Anforderungen & Leitplanken

Diese Leitplanken gelten verbindlich für neue und geänderte Arbeit im Projektscope:

- **Tech-Stack & Architektur:** Golang (`go1.26+`), Single-Binary, minimale Abhängigkeiten.
- **Kommunikation & Sprache:** Deutsch. Alle Dokumentationen, Commit-Nachrichten und Ausgaben erfolgen auf Deutsch.
- **Informationssicherheit & Secrets:** Keine Secrets, API-Tokens oder Zugangsdaten in Git, Logs oder Reviews.
- **Wartbarkeit & Tests:** Reale, reproduzierbare Tests (`go test ./...`) und Verifikationsnachweise sind Pflicht.
- **Datenschutz & Datensparsamkeit:** Nur zweckgebundene Daten verarbeiten. Synthetische Testdaten bevorzugen; Logs und Telemetrie minimieren.
<!-- nfr-template:v1 end -->

## Bekannte Test-Hinweise
- Läuft `go test ./cmd/s0lite/...` aus einer aktiven `s0lite`-Session, schlagen CLI-Tests wegen der geerbten Umgebungsvariable `S0LITE_SESSION` fehl; für saubere lokale Testläufe `env -u S0LITE_SESSION go test ./...` verwenden.
