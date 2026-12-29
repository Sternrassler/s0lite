package terminal

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func TestTerminalsCommandPlainScreenAndKill(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	var stdout, stderr bytes.Buffer
	isTTY := false
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return isTTY })
	mgr := NewManager(hooks, ui)
	defer mgr.CloseAll()

	times := DefaultTimes()
	times.Grace = 50 * time.Millisecond
	mgr.SetTimes(times)

	testutil.InitPlugin(Plugin(mgr, ui), hooks, cmds)

	// Alias /terminal ohne laufende Sessions.
	code, err := cmds.Run(context.Background(), "/terminal")
	if err != nil || code != 0 {
		t.Fatalf("/terminal = (%d, %v), erwartet (0, nil)", code, err)
	}
	if strings.TrimSpace(stdout.String()) != NoRunningTerminalsMessage {
		t.Fatalf("/terminal Ausgabe = %q, erwartet %q", stdout.String(), NoRunningTerminalsMessage)
	}

	// /terminals kill all ohne laufende Sessions.
	stdout.Reset()
	code, err = cmds.Run(context.Background(), "/terminals kill all")
	if err != nil || code != 0 {
		t.Fatalf("/terminals kill all = (%d, %v), erwartet (0, nil)", code, err)
	}
	if strings.TrimSpace(stdout.String()) != NoRunningTerminalsMessage {
		t.Fatalf("Ausgabe = %q, erwartet %q", stdout.String(), NoRunningTerminalsMessage)
	}

	// Zwei laufende Background-Sessions starten (eine mit über 100 Zeichen langem Kommando).
	longCmd := `sleep 5 && echo --flag "wert" ` + strings.Repeat("a", 120)
	res0 := mgr.Execute(context.Background(), Request{Session: 0, Command: longCmd, Background: true})
	if res0.OK != nil {
		t.Fatalf("Session 0 Background erwartet, bekam %#v", res0)
	}
	res1 := mgr.Execute(context.Background(), Request{Session: 1, Command: `sleep 5 && git status -s "x"`, Background: true})
	if res1.OK != nil {
		t.Fatalf("Session 1 Background erwartet, bekam %#v", res1)
	}

	// Plain-Modus: Header, 100-Zeichen-Kürzung und keine ANSI-Codes.
	stdout.Reset()
	isTTY = false
	code, err = cmds.Run(context.Background(), "/terminals")
	if err != nil || code != 0 {
		t.Fatalf("/terminals (plain) = (%d, %v)", code, err)
	}
	plainOut := stdout.String()
	if strings.Contains(plainOut, "\x1b[") {
		t.Fatalf("Plain-Ausgabe darf keine ANSI-Codes enthalten: %q", plainOut)
	}
	lines := strings.Split(strings.TrimRight(plainOut, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("Erwartet 3 Zeilen (Header + 2 Sessions), bekam %d: %q", len(lines), plainOut)
	}
	if lines[0] != TerminalsHeader {
		t.Fatalf("Header = %q, erwartet %q", lines[0], TerminalsHeader)
	}
	if utf8.RuneCountInString(lines[1]) > plainWidthLimit {
		t.Fatalf("Plain-Zeile überschreitet %d Zeichen (%d): %q", plainWidthLimit, utf8.RuneCountInString(lines[1]), lines[1])
	}
	if !strings.HasSuffix(lines[1], "…") {
		t.Fatalf("Lange Plain-Zeile sollte mit … gekürzt sein: %q", lines[1])
	}

	// Screen-Modus: farbig mit UI.Cut auf COLUMNS begrenzt.
	stdout.Reset()
	isTTY = true
	t.Setenv("COLUMNS", "45")
	code, err = cmds.Run(context.Background(), "/terminals")
	if err != nil || code != 0 {
		t.Fatalf("/terminals (screen) = (%d, %v)", code, err)
	}
	screenOut := stdout.String()
	if !strings.Contains(screenOut, "\x1b["+core.ColorSGR("blue")+"m") {
		t.Fatalf("Screen-Ausgabe sollte blaues Kommando-Highlighting enthalten: %q", screenOut)
	}
	if !strings.Contains(screenOut, "\x1b["+core.ColorSGR("purple")+"m") {
		t.Fatalf("Screen-Ausgabe sollte purple Option-Highlighting enthalten: %q", screenOut)
	}
	if !strings.Contains(screenOut, "\x1b["+core.ColorSGR("green")+"m") {
		t.Fatalf("Screen-Ausgabe sollte grünes String-Highlighting enthalten: %q", screenOut)
	}
	if !strings.Contains(screenOut, "…") {
		t.Fatalf("Screen-Ausgabe sollte bei COLUMNS=45 gekürzt sein: %q", screenOut)
	}

	// /terminals kill 0 beendet nur Session 0.
	stdout.Reset()
	code, err = cmds.Run(context.Background(), "/terminals kill 0")
	if err != nil || code != 0 {
		t.Fatalf("/terminals kill 0 = (%d, %v)", code, err)
	}
	if mgr.RunningCount() != 1 {
		t.Fatalf("Nach kill 0 sollte noch 1 Session laufen, bekam %d", mgr.RunningCount())
	}

	// /terminals kill auf eine nicht laufende Session liefert genau einen deutschen Fehler ohne doppelte stdout-Meldung.
	stdout.Reset()
	code, err = cmds.Run(context.Background(), "/terminals kill 99")
	if code != 1 || err == nil || !strings.Contains(err.Error(), "Terminal 99 läuft nicht") {
		t.Fatalf("/terminals kill 99 = (%d, %v), erwartet (1, Terminal 99 läuft nicht)", code, err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("/terminals kill 99 darf keine doppelte stdout-Ausgabe schreiben, bekam %q", stdout.String())
	}

	// /terminals kill all beendet die verbleibende Session 1.
	stdout.Reset()
	code, err = cmds.Run(context.Background(), "/terminals kill all")
	if err != nil || code != 0 {
		t.Fatalf("/terminals kill all = (%d, %v)", code, err)
	}
	if mgr.RunningCount() != 0 {
		t.Fatalf("Nach kill all sollten 0 Sessions laufen, bekam %d", mgr.RunningCount())
	}

	stdout.Reset()
	code, err = cmds.Run(context.Background(), "/terminals")
	if err != nil || code != 0 {
		t.Fatalf("/terminals nach kill all = (%d, %v)", code, err)
	}
	if strings.TrimSpace(stdout.String()) != NoRunningTerminalsMessage {
		t.Fatalf("Nach kill all erwartet %q, bekam %q", NoRunningTerminalsMessage, stdout.String())
	}
}

func TestTerminalPluginRegistersCommandAndChatEnd(t *testing.T) {
	t.Setenv("S0LITE_HOME", t.TempDir())
	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	kernel := core.NewKernel(nil, hooks, cmds, plugins, ui)
	mgr := NewManager(hooks, ui)
	defer mgr.CloseAll()

	p := Plugin(mgr, ui)
	if p.Name != "terminal" || p.Meta.Description == "" {
		t.Fatalf("Plugin-Metadaten unerwartet: %#v", p)
	}
	kernel.Plugins.RegisterBundled(p)
	kernel.Plugins.Load(t.TempDir(), nil)

	if _, ok := cmds.Find("/terminals"); !ok {
		t.Fatal("Plugin hat /terminals nicht registriert")
	}
	if _, ok := cmds.Find("/terminal"); !ok {
		t.Fatal("Plugin hat Alias /terminal nicht registriert")
	}
}
