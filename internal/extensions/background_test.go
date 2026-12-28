package extensions

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/terminal"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func TestBackgroundEndedOnceAndAgentMoreSilent(t *testing.T) {
	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })

	mgr := terminal.NewManager(hooks, ui)
	defer mgr.CloseAll()

	times := terminal.DefaultTimes()
	times.Grace = 40 * time.Millisecond
	mgr.SetTimes(times)

	kernel := core.NewKernel(nil, hooks, cmds, plugins, ui)
	bg := NewBackgroundExtension(mgr, hooks, kernel, ui)
	if bg.PollInterval != 500*time.Millisecond {
		t.Fatalf("Default PollInterval = %v, erwartet 500ms", bg.PollInterval)
	}
	testutil.InitPlugin(bg.Plugin(), hooks, nil)
	defer bg.Stop()

	res := mgr.Execute(context.Background(), terminal.Request{
		Session:    0,
		Command:    "sleep 0.12 && printf 'zeile1\\nzeile2'",
		Background: true,
	})
	if res.OK != nil {
		t.Fatalf("Erwartete Background-Start (OK=nil), bekam %#v", res)
	}

	// Auf Abschluss der Background-Session warten.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if mgr.EndedCount() > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if mgr.EndedCount() == 0 {
		t.Fatal("Background-Session wurde nicht rechtzeitig abgeschlossen")
	}

	// agent.more speist Ergebnisse still ein.
	var injected []string
	moreRes, err := hooks.Invoke("agent.more", func(_ *core.Call) (any, error) {
		return false, nil
	}, &injected)
	if err != nil {
		t.Fatalf("agent.more Invoke Fehler: %v", err)
	}
	if moreRes != true {
		t.Fatalf("agent.more Result = %#v, erwartet true", moreRes)
	}
	if stdout.Len() != 0 {
		t.Fatalf("agent.more muss still bleiben, schrieb aber %q", stdout.String())
	}
	want := "[system] Background session 0 has finished\nzeile1\nzeile2"
	if len(injected) != 1 || injected[0] != want {
		t.Fatalf("injected = %#v, erwartet [%q]", injected, want)
	}

	// Einmalige Auslieferung: zweites Ended() / agent.more darf nichts mehr liefern.
	if second := bg.Ended(); len(second) != 0 {
		t.Fatalf("Zweites Ended() muss leer sein, bekam %#v", second)
	}
}

func TestBackgroundAgentTurnWatcherReadyMutedAndStatusline(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return true })

	mgr := terminal.NewManager(hooks, ui)
	defer mgr.CloseAll()

	times := terminal.DefaultTimes()
	times.Grace = 40 * time.Millisecond
	mgr.SetTimes(times)

	kernel := core.NewKernel(nil, hooks, cmds, plugins, ui)
	answerCh := make(chan string, 2)
	kernel.SetAnswerChannel(answerCh)

	bg := NewBackgroundExtension(mgr, hooks, kernel, ui)
	bg.PollInterval = 25 * time.Millisecond
	testutil.InitPlugin(bg.Plugin(), hooks, nil)
	defer bg.Stop()

	// Statusline bei 0 laufenden Sessions leer.
	if got := bg.StatusItem(); got != "" {
		t.Fatalf("StatusItem bei 0 = %q, erwartet \"\"", got)
	}
	statusMap := map[string]string{}
	if _, err := hooks.Invoke("statusline", nil, statusMap); err != nil {
		t.Fatalf("statusline Invoke Fehler: %v", err)
	}
	if _, exists := statusMap["terminals"]; exists {
		t.Fatalf("statusline sollte terminals bei 0 nicht setzen: %#v", statusMap)
	}

	// Background-Job starten.
	res := mgr.Execute(context.Background(), terminal.Request{
		Session:    1,
		Command:    "sleep 0.15 && printf 'erste\\nzweite'",
		Background: true,
	})
	if res.OK != nil {
		t.Fatalf("Background-Start erwartet, bekam %#v", res)
	}

	// Statusline liefert "❯ bg:1".
	if got := bg.StatusItem(); got != "❯ bg:1" {
		t.Fatalf("StatusItem bei 1 Background-Session = %q, erwartet \"❯ bg:1\"", got)
	}
	if _, err := hooks.Invoke("statusline", nil, statusMap); err != nil {
		t.Fatalf("statusline Invoke Fehler: %v", err)
	}
	if statusMap["terminals"] != "❯ bg:1" {
		t.Fatalf("statusMap[\"terminals\"] = %q, erwartet \"❯ bg:1\"", statusMap["terminals"])
	}

	// agent.ready blockiert zunächst 2x mit false, bevor true zurückgegeben wird.
	var readyCalls atomic.Int32
	hooks.Before("agent.ready", 1, func(c *core.Call) error {
		if readyCalls.Add(1) < 3 {
			c.SetResult(false)
		} else {
			c.SetResult(true)
		}
		return nil
	})

	// agent.turn löst den Background-Watcher aus.
	if _, err := hooks.Invoke("agent.turn", nil); err != nil {
		t.Fatalf("agent.turn Invoke Fehler: %v", err)
	}

	select {
	case ans := <-answerCh:
		wantAns := "[system] Background session 1 has finished\nerste\nzweite"
		if ans != wantAns {
			t.Fatalf("kernel.Answer = %q, erwartet %q", ans, wantAns)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Timeout beim Warten auf kernel.Answer durch Background-Watcher")
	}

	if readyCalls.Load() < 3 {
		t.Fatalf("agent.ready sollte mindestens 3x geprüft worden sein, bekam %d", readyCalls.Load())
	}

	// Erste Zeile muss in muted ausgegeben worden sein (zweite Zeile nicht auf stdout).
	gotOut := stdout.String()
	wantMutedFirst := "\x1b[" + core.Colors["muted"] + "m[system] Background session 1 has finished\n\x1b[0m"
	if gotOut != wantMutedFirst {
		t.Fatalf("UI-Ausgabe = %q, erwartet %q", gotOut, wantMutedFirst)
	}

	// Nach Abschluss ist Statusline wieder leer.
	if got := bg.StatusItem(); got != "" {
		t.Fatalf("StatusItem nach Abschluss = %q, erwartet \"\"", got)
	}
}

func TestBackgroundPluginRegistersHooks(t *testing.T) {
	t.Setenv("S0LITE_HOME", t.TempDir())
	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	kernel := core.NewKernel(nil, hooks, cmds, plugins, ui)
	mgr := terminal.NewManager(hooks, ui)
	defer mgr.CloseAll()

	bg := NewBackgroundExtension(mgr, hooks, kernel, ui)
	defer bg.Stop()

	p := bg.Plugin()
	if p.Name != "background" || p.Meta.Description == "" {
		t.Fatalf("Background-Plugin-Metadaten unerwartet: %#v", p)
	}
	kernel.Plugins.RegisterBundled(p)
	kernel.Plugins.Load(t.TempDir(), nil)

	statusMap := map[string]string{"terminals": "stale"}
	if _, err := hooks.Invoke("statusline", nil, statusMap); err != nil {
		t.Fatalf("statusline Invoke Fehler: %v", err)
	}
	if _, exists := statusMap["terminals"]; exists {
		t.Fatalf("statusline-Hook des Plugins sollte terminals bei 0 entfernen: %#v", statusMap)
	}
}

func TestBackgroundStopConcurrentWithAgentTurnAndPreservesEndedOnCancel(t *testing.T) {
	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })

	mgr := terminal.NewManager(hooks, ui)
	defer mgr.CloseAll()

	times := terminal.DefaultTimes()
	times.Grace = 30 * time.Millisecond
	mgr.SetTimes(times)

	kernel := core.NewKernel(nil, hooks, cmds, plugins, ui)
	bg := NewBackgroundExtension(mgr, hooks, kernel, ui)
	bg.PollInterval = 15 * time.Millisecond
	testutil.InitPlugin(bg.Plugin(), hooks, nil)
	defer bg.Stop()

	// agent.ready blockiert dauerhaft mit false, damit watchLoop in waitAgentReady verbleibt.
	readyHit := make(chan struct{}, 1)
	hooks.Before("agent.ready", 1, func(c *core.Call) error {
		select {
		case readyHit <- struct{}{}:
		default:
		}
		c.SetResult(false)
		return nil
	})

	res := mgr.Execute(context.Background(), terminal.Request{
		Session:    0,
		Command:    "sleep 0.08 && echo keep-me",
		Background: true,
	})
	if res.OK != nil {
		t.Fatalf("Background-Start erwartet, bekam %#v", res)
	}

	if _, err := hooks.Invoke("agent.turn", nil); err != nil {
		t.Fatalf("agent.turn Invoke Fehler: %v", err)
	}

	select {
	case <-readyHit:
	case <-time.After(3 * time.Second):
		t.Fatal("Timeout beim Warten auf agent.ready")
	}

	// Stop während waitAgentReady darf die fertige Nachricht nicht verloren gehen lassen.
	bg.Stop()
	ended := bg.Ended()
	want := "[system] Background session 0 has finished\nkeep-me"
	if len(ended) != 1 || ended[0] != want {
		t.Fatalf("Ended nach Stop während waitAgentReady = %#v, erwartet [%q]", ended, want)
	}

	// Parallele Stop()- und agent.turn-Aufrufe dürfen keine WaitGroup-Reuse-Race auslösen.
	res2 := mgr.Execute(context.Background(), terminal.Request{
		Session:    1,
		Command:    "sleep 0.25 && echo race-check",
		Background: true,
	})
	if res2.OK != nil {
		t.Fatalf("Zweiter Background-Start erwartet, bekam %#v", res2)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 20 {
			_, _ = hooks.Invoke("agent.turn", nil)
			time.Sleep(2 * time.Millisecond)
		}
	}()
	go func() {
		defer wg.Done()
		for range 20 {
			bg.Stop()
			time.Sleep(2 * time.Millisecond)
		}
	}()
	wg.Wait()
	bg.Stop()
}

func TestBackgroundStatusItemForegroundAndMixed(t *testing.T) {
	hooks := core.NewHookRegistry()
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	mgr := terminal.NewManager(hooks, ui)
	defer mgr.CloseAll()
	times := terminal.DefaultTimes()
	times.Grace = 40 * time.Millisecond
	mgr.SetTimes(times)

	bg := NewBackgroundExtension(mgr, hooks, nil, ui)

	// 0 laufende Sessions.
	if got := bg.StatusItem(); got != "" {
		t.Fatalf("StatusItem bei 0 = %q, erwartet \"\"", got)
	}

	// Reine Foreground-Session über Gate-Datei deterministisch offenhalten.
	gate := filepath.Join(t.TempDir(), "fg.release")
	fgDone := make(chan struct{})
	go func() {
		defer close(fgDone)
		_ = mgr.Execute(context.Background(), terminal.Request{
			Session: 1,
			Command: "while [ ! -f '" + strings.ReplaceAll(gate, "'", "'\\''") + "' ]; do sleep 0.02; done",
		})
	}()
	deadline := time.Now().Add(2 * time.Second)
	for mgr.RunningCount() < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := bg.StatusItem(); got != "❯ 1" {
		t.Fatalf("StatusItem bei 1 Foreground-Session = %q, erwartet \"❯ 1\"", got)
	}

	// Zusätzlich eine Background-Session starten -> gemischt.
	res := mgr.Execute(context.Background(), terminal.Request{
		Session:    2,
		Command:    "sleep 60",
		Background: true,
	})
	if res.OK != nil {
		t.Fatalf("Background-Start erwartet, bekam %#v", res)
	}
	if got := bg.StatusItem(); got != "❯ 2 (bg:1)" {
		t.Fatalf("StatusItem gemischt = %q, erwartet \"❯ 2 (bg:1)\"", got)
	}

	// Foreground-Session gezielt freigeben; danach bleibt nur noch die Background-Session übrig.
	if err := os.WriteFile(gate, []byte("ok"), 0o600); err != nil {
		t.Fatalf("Gate-Datei konnte nicht geschrieben werden: %v", err)
	}
	select {
	case <-fgDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Foreground-Session endete nicht nach Freigabe der Gate-Datei")
	}
	if got := bg.StatusItem(); got != "❯ bg:1" {
		t.Fatalf("StatusItem bei 1 Background-Session = %q, erwartet \"❯ bg:1\"", got)
	}

	mgr.CloseAll()
	if got := bg.StatusItem(); got != "" {
		t.Fatalf("StatusItem nach CloseAll = %q, erwartet \"\"", got)
	}
}
