//go:build linux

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

func TestNewMarkerAndRegex(t *testing.T) {
	m1, err := NewMarker()
	if err != nil {
		t.Fatalf("NewMarker fehlgeschlagen: %v", err)
	}
	m2, err := NewMarker()
	if err != nil {
		t.Fatalf("NewMarker (2) fehlgeschlagen: %v", err)
	}
	if m1 == m2 {
		t.Fatalf("Marker müssen eindeutig sein, beide = %q", m1)
	}
	formatRe := regexp.MustCompile(`^\[s0:[0-9a-f]{8}:$`)
	if !formatRe.MatchString(m1) {
		t.Fatalf("Marker-Format ungültig: %q", m1)
	}

	re := MarkerRegex(m1)
	match := re.FindStringSubmatch("ausgabe\n" + m1 + "42]")
	if len(match) != 2 || match[1] != "42" {
		t.Fatalf("MarkerRegex-Match = %#v, erwartet Exit-Code 42", match)
	}
	if re.MatchString(m1 + "42]nachlauf") {
		t.Fatal("MarkerRegex darf nicht matchen, wenn Text nach ']' folgt")
	}
}

func startPTYChunkReader(r io.Reader) <-chan string {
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

func readUntilMarker(t *testing.T, chunks <-chan string, re *regexp.Regexp, timeout time.Duration) (string, string) {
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

func TestSpawnPTYSetupEnvTermiosWinsizeAndHook(t *testing.T) {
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
	if !strings.HasPrefix(p.SlavePath, "/dev/pts/") {
		t.Fatalf("SlavePath = %q, erwartet /dev/pts/<n>", p.SlavePath)
	}

	// ECHO muss über termios deaktiviert sein.
	var tios syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, p.Master.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&tios))); errno != 0 {
		t.Fatalf("TCGETS auf PTY-Master fehlgeschlagen: %v", errno)
	}
	if tios.Lflag&syscall.ECHO != 0 {
		t.Fatalf("termios ECHO sollte deaktiviert sein, Lflag=%#x", tios.Lflag)
	}

	// Fenstergröße muss 80x25 betragen.
	var ws ptyWinsize
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, p.Master.Fd(), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&ws))); errno != 0 {
		t.Fatalf("TIOCGWINSZ auf PTY-Master fehlgeschlagen: %v", errno)
	}
	if ws.Col != 80 || ws.Row != 25 {
		t.Fatalf("Winsize = %dx%d, erwartet 80x25", ws.Col, ws.Row)
	}

	// Umgebungsvariablen auf Config prüfen.
	envMap := make(map[string]string)
	for _, entry := range p.Config.Env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			envMap[k] = v
		}
	}
	if envMap["PS1"] != p.Marker+"$?]" {
		t.Fatalf("PS1 = %q, erwartet %q", envMap["PS1"], p.Marker+"$?]")
	}
	if val, ok := envMap["PS2"]; !ok || val != "" {
		t.Fatalf("PS2 = (%q, %v), erwartet (\"\", true)", val, ok)
	}
	if envMap["HISTFILE"] != "/dev/null" {
		t.Fatalf("HISTFILE = %q, erwartet \"/dev/null\"", envMap["HISTFILE"])
	}
	if envMap["PAGER"] != "cat" {
		t.Fatalf("PAGER = %q, erwartet \"cat\"", envMap["PAGER"])
	}
	if envMap["GIT_PAGER"] != "cat" {
		t.Fatalf("GIT_PAGER = %q, erwartet \"cat\"", envMap["GIT_PAGER"])
	}
	if envMap["S0LITE_SPAWN_TEST"] != "ok" {
		t.Fatalf("S0LITE_SPAWN_TEST = %q, erwartet \"ok\"", envMap["S0LITE_SPAWN_TEST"])
	}

	// Initialen Bash-Prompt abwarten und laufende Shell inklusive Cwd + Controlling-TTY prüfen.
	chunks := startPTYChunkReader(p.Master)
	_, code := readUntilMarker(t, chunks, p.MarkerRe, 5*time.Second)
	if code != "0" {
		t.Fatalf("Initialer Exit-Code = %q, erwartet \"0\"", code)
	}

	if _, err := io.WriteString(p.Master, "pwd; printf '%s|%s|%s' \"$HISTFILE\" \"$PAGER\" \"$S0LITE_SPAWN_TEST\"; (exit 42)\n"); err != nil {
		t.Fatalf("Schreiben in PTY fehlgeschlagen: %v", err)
	}
	out, code := readUntilMarker(t, chunks, p.MarkerRe, 5*time.Second)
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

func TestSpawnPTYHookCanOverrideCommand(t *testing.T) {
	hooks := core.NewHookRegistry()
	markerFile := filepath.Join(t.TempDir(), "ran.txt")

	hooks.Before("terminal.spawn", 1, func(call *core.Call) error {
		cfg := call.Args[0].(*SpawnConfig)
		cfg.Command = "sh"
		cfg.Args = []string{"-c", "echo hook-ran > " + markerFile}
		return nil
	})

	p, err := SpawnPTY(context.Background(), hooks, "")
	if err != nil {
		t.Fatalf("SpawnPTY mit Kommando-Override fehlgeschlagen: %v", err)
	}
	defer p.Close()

	select {
	case <-p.WaitDone():
	case <-time.After(3 * time.Second):
		t.Fatal("Override-Prozess hat nicht rechtzeitig beendet")
	}

	data, err := os.ReadFile(markerFile)
	if err != nil {
		t.Fatalf("Marker-Datei nicht erstellt: %v", err)
	}
	if strings.TrimSpace(string(data)) != "hook-ran" {
		t.Fatalf("Marker-Datei Inhalt = %q, erwartet \"hook-ran\"", string(data))
	}
}

func TestSpawnPTYIsolatesConfigManagedEnvSecrets(t *testing.T) {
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

	chunks := startPTYChunkReader(p.Master)
	_, initCode := readUntilMarker(t, chunks, p.MarkerRe, 5*time.Second)
	if initCode != "0" {
		t.Fatalf("Initialer Exit-Code = %q, erwartet 0", initCode)
	}
	if _, err := io.WriteString(p.Master, `printf "SECRET=%s KEEP=%s\n" "${S0LITE_PTY_SECRET_API_KEY:-}" "${S0LITE_PTY_KEEP_VAR:-}"`+"\n"); err != nil {
		t.Fatalf("Schreiben in PTY fehlgeschlagen: %v", err)
	}
	out, code := readUntilMarker(t, chunks, p.MarkerRe, 5*time.Second)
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
