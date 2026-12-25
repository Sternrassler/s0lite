# ADR 0001: Offizieller Plattformvertrag (`linux` und `darwin`)

- **Status:** Akzeptiert
- **Datum:** 2026-12-24
- **Bezug:** `internal/terminal/pty_darwin.go`, `internal/terminal/pty_darwin_test.go`, `internal/terminal/pty_linux.go`, `internal/terminal/shell_manager.go`, `internal/integration/platform_build_test.go`, `.github/workflows/ci.yml`

## Kontext

`s0lite` verfolgt eine strikte Single-Binary- und Zero-Dependency-Architektur auf Basis der Go-Standardbibliothek (`go1.26+`, kein externer `require`-Block in `go.mod`). Historisch war `internal/terminal` über `pty_linux.go` (`//go:build linux`) auf Linux festgelegt, obwohl Teile der Codebasis (z. B. `internal/extensions/input_termios_darwin.go`, `internal/core/fd_darwin.go`, Clipboard- und Update-Hilfsfunktionen) bereits Darwin-Unterstützung enthielten. Ohne Darwin-PTY-Implementierung schlug ein Cross-Build für macOS fehl, und ein formalisierter Plattformvertrag inklusive automatisierter Build-Absicherung fehlte.

## Entscheidung

### 1. Unterstützte Zielplattformen

Offiziell unterstützt werden genau die vier Zielplattformen:
- `linux/amd64`
- `linux/arm64`
- `darwin/amd64`
- `darwin/arm64`

Nicht im Scope liegen Windows sowie weitere Betriebssysteme oder CPU-Architekturen.

### 2. CGO-freier Go-Stdlib-Build-Vertrag

Alle vier Zielplattformen müssen jederzeit mit `CGO_ENABLED=0` und ausschließlich gegen die Go-Standardbibliothek kompilierbar sein (`go build ./...` inklusive `cmd/s0lite` und `internal/terminal`). Externe Modulabhängigkeiten (wie `golang.org/x/sys`) sowie die Aktivierung von CGO bleiben ausgeschlossen.

### 3. Plattformspezifische Implementierungsgrenzen

- **PTY-Allokation und Prozess-Spawn (`internal/terminal`)**:
  - **Linux (`pty_linux.go`, `//go:build linux`):** Öffnet `/dev/ptmx`, entsperrt und ermittelt `/dev/pts/<n>` via `TIOCSPTLCK` und `TIOCGPTN`, deaktiviert `ECHO` via `TCGETS`/`TCSETS`, setzt `80x25` via `TIOCSWINSZ` und startet die Shell (`bash --noprofile --norc --noediting`) mit `Setsid: true`, `Setctty: true`, `Ctty: 0`.
  - **macOS/Darwin (`pty_darwin.go`, `//go:build darwin`):** Implementiert denselben `PTY`-Vertrag (`SpawnConfig`, `PTY`, `NewMarker`, `MarkerRegex`, `SpawnPTY`, `WaitDone`, `Close`), öffnet `/dev/ptmx`, führt `TIOCPTYGRANT`, `TIOCPTYUNLK` und `TIOCPTYGNAME` (128-Byte-Puffer, NUL-terminierter Slave-Pfad) aus, öffnet das Slave-Device, deaktiviert `ECHO` via `TIOCGETA`/`TIOCSETA`, setzt `80x25` via `TIOCSWINSZ` und startet die Shell analog mit `Setsid`/`Setctty`/`Ctty: 0` sowie Prozessgruppen-Shutdown (`SIGHUP`, nach 150 ms `SIGKILL`).
- **Termios & FD-Umleitung**:
  - Raw-Mode-Eingabe (`internal/extensions/input_termios_{linux,darwin}.go`) verwendet `TCGETS`/`TCSETS` unter Linux und `TIOCGETA`/`TIOCSETA` unter Darwin.
  - FD-Duplizierung (`internal/core/fd_{linux,darwin}.go`) verwendet `syscall.Dup3` unter Linux und `syscall.Dup2` unter Darwin.
- **`Manager.SessionCwd` und `procfs`-Fallback (`internal/terminal/shell_manager.go`)**:
  - Für laufende Shells fragt `Manager.SessionCwd` `/proc/<pid>/cwd` über `readProcCwdLink` ab.
  - Auf macOS/Darwin existiert kein `/proc`-Dateisystem. Bei fehlendem oder nicht lesbarem `/proc/<pid>/cwd` verhält sich `SessionCwd` bewusst **fail-closed** (`"", false`) ohne Laufzeitfehler, sodass Sicherheits-/Delivery-Guards (`s0lite/review` im Modus `enforce`) deterministisch blockieren können.
  - Vor Erststart oder nach Beendigung einer Shell greift plattformunabhängig der Fallback auf `Manager.Dir()` bzw. `os.Getwd()`.
  - Eine native Darwin-Prozess-CWD-Abfrage (etwa via `libproc`/CGO oder `lsof`-Subprozess) wird bewusst nicht eingeführt, um den CGO-freien Stdlib-Vertrag einzuhalten.

### 4. Automatisierte Cross-Build-Absicherung & Release-Distribution

Die Cross-Kompilierbarkeit aller vier Zielplattformen wird im Integrations-Testgate durch `internal/integration/platform_build_test.go` (`TestPlatform*`) automatisiert abgesichert und in `.github/workflows/release.yml` (inkl. `release.json`, `SHA256SUMS` und `scripts/install.sh`) als Release-Binaries ausgeliefert:
- `CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build ./...`
- `CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build ./...`
- `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./...`
- `CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build ./...`

## Konsequenzen

- Positiv: Vollständige Kompilierbarkeit auf Linux und Apple Silicon / Intel macOS ohne CGO, ohne externe Abhängigkeiten und ohne plattformspezifische CI-Lücken beim Build.
- Positiv: Einheitlicher `PTY`-Vertrag und unverändertes Linux-Verhalten.
- Positiv: Native Laufzeit- und Race-Tests laufen in `.github/workflows/ci.yml` sowohl auf `ubuntu-latest` (`pty_linux_test.go`, `shell_test.go`) als auch auf `macos-latest` (`pty_darwin_test.go`).
- Einschränkung: Unter Darwin greift für laufende Shells bei `SessionCwd` das dokumentierte fail-closed-Verhalten (`"", false`) bis zur etwaigen künftigen Einführung einer Stdlib-kompatiblen Alternative.
