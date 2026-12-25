//go:build darwin

package terminal

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/Sternrassler/s0lite/internal/core"
)

func startDarwinPTYChunkReader(r io.Reader) <-chan string {
	ch := make(chan string, 32)
	go func() {
		defer close(ch)
		buf := make([]byte, 1024)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				ch <- string(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	return ch
}

func readDarwinUntilMarker(t *testing.T, chunks <-chan string, re *regexp.Regexp, timeout time.Duration) (string, string) {
	t.Helper()
	var acc strings.Builder
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		select {
		case data, ok := <-chunks:
			if !ok {
				t.Fatalf("PTY unerwartet geschlossen vor Marker; bisher: %q", acc.String())
			}
			acc.WriteString(data)
			cleaned := Clean(acc.String())
			if m := re.FindStringSubmatch(cleaned); len(m) == 2 {
				return cleaned, m[1]
			}
		case <-deadline.C:
			t.Fatalf("Timeout beim Warten auf Marker; bisher: %q", acc.String())
		}
	}
}

func TestDarwinSpawnPTYSetupEnvTermiosWinsizeAndHook(t *testing.T) {
	hooks := core.NewHookRegistry()
	customDir := t.TempDir()

	hookCalled := false
	hooks.Before("terminal.spawn", 1, func(call *core.Call) error {
		hookCalled = true
		cfg, ok := call.Args[0].(*SpawnConfig)
		if !ok || cfg == nil {
			t.Fatalf("terminal.spawn Args[0] = %T, erwartet *SpawnConfig", call.Args[0])
		}
		if cfg.Command != "bash" {
			t.Fatalf("Standard-Command = %q, erwartet \"bash\"", cfg.Command)
		}
		cfg.Dir = customDir
		cfg.Env = append(cfg.Env, "S0LITE_SPAWN_TEST=ok")
		return nil
	})

	p, err := SpawnPTY(context.Background(), hooks, t.TempDir())
	if err != nil {
		t.Fatalf("SpawnPTY fehlgeschlagen: %v", err)
	}
	defer func() {
		if err := p.Close(); err != nil {
			t.Errorf("PTY.Close Fehler: %v", err)
		}
	}()

	if !hookCalled {
		t.Fatal("terminal.spawn Hook wurde nicht ausgelöst")
	}
	if !strings.HasPrefix(p.SlavePath, "/dev/tty") {
		t.Fatalf("SlavePath = %q, erwartet /dev/tty*", p.SlavePath)
	}

	var tios syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, p.Master.Fd(), syscall.TIOCGETA, uintptr(unsafe.Pointer(&tios))); errno != 0 {
		t.Fatalf("TIOCGETA auf PTY-Master fehlgeschlagen: %v", errno)
	}
	if tios.Lflag&syscall.ECHO != 0 {
		t.Fatalf("termios ECHO sollte deaktiviert sein, Lflag=%#x", tios.Lflag)
	}

	var ws ptyWinsize
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, p.Master.Fd(), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&ws))); errno != 0 {
		t.Fatalf("TIOCGWINSZ auf PTY-Master fehlgeschlagen: %v", errno)
	}
	if ws.Col != 80 || ws.Row != 25 {
		t.Fatalf("Winsize = %dx%d, erwartet 80x25", ws.Col, ws.Row)
	}

	chunks := startDarwinPTYChunkReader(p.Master)
	_, code := readDarwinUntilMarker(t, chunks, p.MarkerRe, 5*time.Second)
	if code != "0" {
		t.Fatalf("Initialer Exit-Code = %q, erwartet \"0\"", code)
	}

	if _, err := io.WriteString(p.Master, "pwd; printf '%s|%s|%s' \"$HISTFILE\" \"$PAGER\" \"$S0LITE_SPAWN_TEST\"; (exit 42)\n"); err != nil {
		t.Fatalf("Schreiben in PTY fehlgeschlagen: %v", err)
	}
	out, code := readDarwinUntilMarker(t, chunks, p.MarkerRe, 5*time.Second)
	if code != "42" {
		t.Fatalf("Exit-Code = %q, erwartet \"42\"; out=%q", code, out)
	}
	realCustomDir, _ := filepath.EvalSymlinks(customDir)
	if !strings.Contains(out, customDir) && (realCustomDir == "" || !strings.Contains(out, realCustomDir)) {
		t.Fatalf("Ausgabe %q enthält nicht angepasstes Arbeitsverzeichnis %q", out, customDir)
	}
	if !strings.Contains(out, "/dev/null|cat|ok") {
		t.Fatalf("Umgebung im Bash-Prozess unerwartet: %q", out)
	}

	if err := p.Close(); err != nil {
		t.Fatalf("Close fehlgeschlagen: %v", err)
	}
	select {
	case <-p.WaitDone():
	case <-time.After(2 * time.Second):
		t.Fatal("Kindprozess wurde nach Close nicht rechtzeitig beendet")
	}
}

func TestDarwinSpawnPTYIsolatesConfigManagedEnvSecrets(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("S0LITE_PTY_KEEP_VAR", "keep-visible")
	_ = os.Unsetenv("S0LITE_PTY_SECRET_API_KEY")
	t.Cleanup(func() {
		_ = os.Unsetenv("S0LITE_PTY_SECRET_API_KEY")
	})

	globalRoot := filepath.Join(home, "config", ".s0lite")
	if err := os.MkdirAll(globalRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalRoot, ".env"), []byte("S0LITE_PTY_SECRET_API_KEY=sk-secret-must-not-leak-to-pty\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := core.NewConfig(base, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ApplyEnv(); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("S0LITE_PTY_SECRET_API_KEY") == "" {
		t.Fatal("S0LITE_PTY_SECRET_API_KEY sollte im Host-Prozess gesetzt sein")
	}

	p, err := SpawnPTY(context.Background(), core.NewHookRegistry(), base)
	if err != nil {
		t.Fatalf("SpawnPTY fehlgeschlagen: %v", err)
	}
	defer func() { _ = p.Close() }()

	chunks := startDarwinPTYChunkReader(p.Master)
	_, initCode := readDarwinUntilMarker(t, chunks, p.MarkerRe, 5*time.Second)
	if initCode != "0" {
		t.Fatalf("Initialer Exit-Code = %q, erwartet 0", initCode)
	}
	if _, err := io.WriteString(p.Master, `printf "SECRET=%s KEEP=%s\n" "${S0LITE_PTY_SECRET_API_KEY:-}" "${S0LITE_PTY_KEEP_VAR:-}"`+"\n"); err != nil {
		t.Fatalf("Schreiben in PTY fehlgeschlagen: %v", err)
	}
	out, code := readDarwinUntilMarker(t, chunks, p.MarkerRe, 5*time.Second)
	if code != "0" {
		t.Fatalf("PTY Exit-Code = %q, erwartet 0; out=%q", code, out)
	}
	if strings.Contains(out, "sk-secret-must-not-leak-to-pty") {
		t.Fatalf("Secret aus .env wurde an PTY-Shell geleakt: %q", out)
	}
	if !strings.Contains(out, "SECRET= KEEP=keep-visible") {
		t.Fatalf("Unerwartete PTY-Ausgabe: %q", out)
	}
}

func TestDarwinManagerExecuteAndSessionCwdFailClosed(t *testing.T) {
	dir := t.TempDir()
	if realDir, err := filepath.EvalSymlinks(dir); err == nil {
		dir = realDir
	}

	mgr := NewManager(nil, nil)
	defer mgr.CloseAll()
	mgr.SetDir(dir)

	// Vor Erststart liefert SessionCwd das konfigurierte Manager-Verzeichnis.
	if got, ok := mgr.SessionCwd(0); !ok || got != filepath.Clean(dir) {
		t.Fatalf("SessionCwd vor Shell-Start = (%q, %v), erwartet (%q, true)", got, ok, filepath.Clean(dir))
	}

	res := mgr.Execute(context.Background(), Request{
		Session: 0,
		Command: "printf 'darwin-pty-ok\n'",
	})
	if res.ExitCode != 0 {
		t.Fatalf("Manager.Execute ExitCode = %d, out=%q", res.ExitCode, res.Output)
	}
	if !strings.Contains(res.Output, "darwin-pty-ok") {
		t.Fatalf("unerwartete Manager.Execute Ausgabe: %q", res.Output)
	}

	// Für laufende Shells auf Darwin ohne /proc/<pid>/cwd muss SessionCwd fail-closed ("", false) liefern (ADR 0001).
	if got, ok := mgr.SessionCwd(0); ok || got != "" {
		t.Fatalf("SessionCwd für laufende Darwin-Shell = (%q, %v), erwartet (\"\", false)", got, ok)
	}

	// Nach ResetSession greift wieder der deterministische Manager.Dir()-Fallback.
	mgr.ResetSession()
	if got, ok := mgr.SessionCwd(0); !ok || got != filepath.Clean(dir) {
		t.Fatalf("SessionCwd nach ResetSession = (%q, %v), erwartet (%q, true)", got, ok, filepath.Clean(dir))
	}
}
