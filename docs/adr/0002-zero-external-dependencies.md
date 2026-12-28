# ADR-0002: Null externe Go-Abhängigkeiten (Stdlib-only Single Binary)

- **Status:** Angenommen
- **Datum:** 2026-12-28

## Kontext & Treiber

`s0lite` wird als eigenständiges CLI-Binary (`CGO_ENABLED=0`) für Linux und macOS (`amd64`/`arm64`) ausgeliefert und greift auf lokale Geheimnisse, Git-Repositories, PTY-Sitzungen sowie externe LLM- und MCP-Endpunkte zu. Priorisierte Qualitätsziele sind:
1. **Supply-Chain-Sicherheit & Auditierbarkeit:** Minimal mögliche Angriffsfläche ohne transitive Drittanbieter-Abhängigkeiten.
2. **Reproduzierbare, schnelle Builds:** Deterministisches Cross-Compiling ohne C-Toolchain, ohne Netzwerkzugriff im Offline-Build und ohne Dependency-Drift.
3. **Wartbarkeit:** Transparente Protokoll-Implementierungen (HTTP/SSE, OAuth2-PKCE, JSON-Schema-Teilmenge, PTY/Termios, ANSI/Markdown) vollständig unter eigener Kontrolle.

## Betrachtete Optionen

1. **Stdlib-only (`go.mod` ohne `require`-Einträge, Default):** Alle Laufzeitfunktionen (TUI/Termios, Markdown, HTTP/SSE, MCP-Client, JSON-Schema-Validator, PTY) direkt mit der Go-Standardbibliothek umsetzen.
2. **Selektive externe Kernbibliotheken** (z. B. Bubble Tea/Lipgloss für TUI, Cobra für CLI, YAML/JSON-Schema-Pakete).
3. **CGO-gebundene Systembibliotheken** (z. B. SQLite für Session-Store, libgit2 für Git-Scope).

## Entscheidung & Begründung

Wir behalten **Option 1 (Stdlib-only, `CGO_ENABLED=0`)** verbindlich bei. `go.mod` enthält keine externen Abhängigkeiten; Plattformunterschiede (PTY, `DupFD`, Termios) werden über kleine build-getaggte Dateien (`*_linux.go`, `*_darwin.go`) gekapselt (siehe [ADR-0001](0001-platform-support.md)). Damit entfallen CVE-Kaskaden, transitive Lizenzprüfungen und Cross-Compile-Hürden für alle vier Release-Targets.

## Bewusste Trade-offs & verworfene Alternativen

- **Akzeptierter Nachteil:** Höherer Eigenimplementierungsaufwand für Terminal-Rendering (`internal/extensions/tui`), Shell-Lexer (`internal/plugins/review/shellguard`) und Protokoll-Adapter (`internal/mcp`, `internal/auth`).
- **Verworfene Optionen:** Option 2 erhöht die Supply-Chain-Fläche und erzwingt Framework-Kopplung in Kernpaketen; Option 3 bricht das `CGO_ENABLED=0`-Cross-Compile-Versprechen.

## Revisit-Trigger (Wann wird neu entschieden?)

1. **Protokoll-/Kryptografie-Wartungskosten:** Wenn innerhalb eines rollierenden 6-Monats-Fensters (monatliche Prüfung über `git log --stat`) mehr als **20 %** aller nicht-trivialen Bugfixes auf eigenimplementierte Standardprotokolle (HTTP/2, SSE, OAuth2, JSON-Schema, PTY/Termios) entfallen oder ein kryptografischer Algorithmus benötigt wird, der nicht in der Go-Standardbibliothek enthalten ist.
2. **Sicherheitsbefund in Eigenimplementierung:** Bei mindestens **2** sicherheitsrelevanten Parser-/Protokoll-Befunden (Severity `high` oder höher) innerhalb von 12 Monaten im selben eigenimplementierten Protokoll-Subpaket.
