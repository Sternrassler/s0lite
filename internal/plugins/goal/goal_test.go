package goal

import (
	"bytes"
	"context"
	"errors"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/extensions/session"
	"github.com/Sternrassler/s0lite/internal/extensions/tui"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/testutil"
	"github.com/Sternrassler/s0lite/internal/tools"
)

type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBuf) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func setupGoalTest(t *testing.T) (*core.Config, *core.HookRegistry, *core.CommandRegistry, *core.Kernel, *chat.Store, *tui.InputExtension, *session.WaitExtension, *session.SteerExtension, *core.UI, *syncBuf) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Setenv("NO_COLOR", "1")

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	cfg, err := core.NewConfigWithHooks(base, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut syncBuf
	ui := core.NewUI(strings.NewReader(""), &out, &errOut, func() bool { return false })
	kernel := core.NewKernel(cfg, hooks, cmds, plugins, ui)
	store := chat.NewStore(cfg, hooks, cmds, ui)
	inp := tui.NewInputExtension(cfg, hooks, cmds, kernel, store, ui)
	wait := session.NewWaitExtension(hooks, kernel, nil, ui)
	steer := session.NewSteerExtension(cfg, hooks, cmds, kernel, store, nil, inp, nil, ui)
	return cfg, hooks, cmds, kernel, store, inp, wait, steer, ui, &out
}

func TestGoalCommandsMetaPersistenceEditPrefillAndLimit(t *testing.T) {
	cfg, hooks, cmds, kernel, store, inp, wait, steer, ui, out := setupGoalTest(t)
	g := NewExtension(cfg, hooks, kernel, store, nil, inp, wait, steer, ui)
	testutil.InitPlugin(g.Plugin(), hooks, cmds)
	defer g.Stop()

	// Ohne Ziel -> Meldung + leeres Statusline-Item.
	if code, err := cmds.Run(context.Background(), "/goal"); err != nil || code != 0 {
		t.Fatalf("/goal ohne Ziel Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(out.String(), "Kein Ziel gesetzt") {
		t.Fatalf("Unerwartete Ausgabe ohne Ziel: %q", out.String())
	}
	if got := g.StatusItem(); got != "" {
		t.Fatalf("StatusItem ohne Ziel = %q, erwartet leer", got)
	}
	if g.Limit() != DefaultLimit {
		t.Fatalf("Default Limit = %d, erwartet %d", g.Limit(), DefaultLimit)
	}

	// Ziel setzen.
	out.Reset()
	if code, err := cmds.Run(context.Background(), "/goal Baue ein CLI-Werkzeug mit vollständigen Tests"); err != nil || code != 0 {
		t.Fatalf("/goal setzen Fehler (%d, %v)", code, err)
	}
	gotGoal, ok := g.Goal()
	if !ok || gotGoal.Text != "Baue ein CLI-Werkzeug mit vollständigen Tests" || gotGoal.State != StateActive {
		t.Fatalf("Goal nach Setzen unerwartet: (%#v, %v)", gotGoal, ok)
	}

	// /goal ohne Argumente zeigt Ziel und Status.
	out.Reset()
	if code, err := cmds.Run(context.Background(), "/goal"); err != nil || code != 0 {
		t.Fatalf("/goal anzeigen Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(out.String(), "active") || !strings.Contains(out.String(), "Baue ein CLI-Werkzeug") {
		t.Fatalf("/goal Ausgabe unerwartet: %q", out.String())
	}

	// Statusline-Item (active ohne Suffix, order 1).
	stItem := g.StatusItem()
	if !strings.HasPrefix(stItem, "◎ ") || strings.Contains(stItem, "[active]") {
		t.Fatalf("StatusItem active unerwartet: %q", stItem)
	}
	if termtext.Cells(stItem) > maxStatusWidth {
		t.Fatalf("StatusItem Breite %d > %d: %q", termtext.Cells(stItem), maxStatusWidth, stItem)
	}

	// /goal edit übernimmt /goal <text> als Prefill in InputExtension.
	pr2, pw2 := io.Pipe()
	ttyUI2 := core.NewUI(pr2, io.Discard, io.Discard, func() bool { return true })
	ttyUI2.IsStdinTTY = func() bool { return true }
	inp.UI = ttyUI2
	if code, err := cmds.Run(context.Background(), "/goal edit"); err != nil || code != 0 {
		t.Fatalf("/goal edit Fehler (%d, %v)", code, err)
	}
	go func() {
		_, _ = io.WriteString(pw2, "\r")
	}()
	readLine, readErr := inp.Read(context.Background())
	_ = pw2.Close()
	_ = pr2.Close()
	if readErr != nil {
		t.Fatalf("inp.Read nach /goal edit Fehler: %v", readErr)
	}
	if readLine != "/goal Baue ein CLI-Werkzeug mit vollständigen Tests" {
		t.Fatalf("Prefill nach /goal edit = %q", readLine)
	}
	inp.UI = ui

	// pause / resume / finish / fail Statuswechsel & Statusline-Breitenprüfung inkl. Suffix.
	for _, tc := range []struct {
		cmd   string
		state string
	}{
		{"/goal pause", StatePaused},
		{"/goal resume", StateActive},
		{"/goal finish", StateFinished},
		{"/goal fail", StateFailed},
	} {
		if code, err := cmds.Run(context.Background(), tc.cmd); err != nil || code != 0 {
			t.Fatalf("%s Fehler (%d, %v)", tc.cmd, code, err)
		}
		cur, ok := g.Goal()
		if !ok || cur.State != tc.state {
			t.Fatalf("Nach %s: state=%q, erwartet %q", tc.cmd, cur.State, tc.state)
		}
		si := g.StatusItem()
		if tc.state != StateActive && !strings.HasSuffix(si, " ["+tc.state+"]") {
			t.Fatalf("StatusItem für %s fehlt Suffix: %q", tc.state, si)
		}
		if termtext.Cells(si) > maxStatusWidth {
			t.Fatalf("StatusItem mit Suffix für %s überschreitet %d Zellen (%d): %q", tc.state, maxStatusWidth, termtext.Cells(si), si)
		}
	}

	// /goal limit <rounds> und Fehler bei <= 0, sowie Zieltext beginnend mit "limit".
	if code, err := cmds.Run(context.Background(), "/goal limit 12"); err != nil || code != 0 {
		t.Fatalf("/goal limit 12 Fehler (%d, %v)", code, err)
	}
	if g.Limit() != 12 {
		t.Fatalf("Limit nach /goal limit 12 = %d, erwartet 12", g.Limit())
	}
	if code, err := cmds.Run(context.Background(), "/goal limit 0"); err == nil || code == 0 {
		t.Fatal("/goal limit 0 hätte fehlschlagen müssen")
	}
	out.Reset()
	if code, err := cmds.Run(context.Background(), "/goal limit 5x"); err != nil || code != 0 {
		t.Fatalf("/goal limit 5x (Zieltext) Fehler (%d, %v)", code, err)
	}
	if cur, ok := g.Goal(); !ok || cur.Text != "limit 5x" {
		t.Fatalf("Ziel mit 'limit' Präfix nicht gesetzt: %#v", cur)
	}
	if !strings.Contains(out.String(), "Unterbefehle") {
		t.Fatalf("Hinweis bei Subcommand-ähnlichem Zieltext fehlt: %q", out.String())
	}

	// /goal clear entfernt Ziel aus meta.
	if code, err := cmds.Run(context.Background(), "/goal clear"); err != nil || code != 0 {
		t.Fatalf("/goal clear Fehler (%d, %v)", code, err)
	}
	if _, ok := g.Goal(); ok {
		t.Fatal("Ziel hätte nach /goal clear entfernt sein müssen")
	}
}

func TestGoalAutoRoundsPromptReplacementLimitStalledWaitSteerAndCancel(t *testing.T) {
	cfg, hooks, cmds, kernel, store, inp, wait, steer, ui, out := setupGoalTest(t)

	// Statusline-Order prüfen (goal hat Order 1, nach title=0 und cwd=-5).
	statusline := extensions.NewStatuslineExtension(cfg, hooks, ui)
	titleExt := session.NewTitleExtension(store, ui)
	testutil.InitPlugin(titleExt.Plugin(), hooks, nil)

	var roundPrompts []string
	var promptsMu sync.Mutex
	var roundCalls atomic.Int32

	g := NewExtension(cfg, hooks, kernel, store, nil, inp, wait, steer, ui)
	testutil.InitPlugin(g.Plugin(), hooks, cmds)
	wait.Register(hooks, cmds)
	steer.Register(hooks, cmds)
	testutil.InitPlugin(statusline.Plugin(), hooks, cmds)
	defer g.Stop()
	defer wait.Stop()
	defer steer.Stop()

	roundDone := make(chan string, 10)
	g.TriggerFunc = func(_ context.Context, prompt string) error {
		promptsMu.Lock()
		roundPrompts = append(roundPrompts, prompt)
		promptsMu.Unlock()
		roundCalls.Add(1)
		roundDone <- prompt
		return nil
	}

	if err := store.Update("title", "MeinChat"); err != nil {
		t.Fatal(err)
	}
	if code, err := cmds.Run(context.Background(), "/goal Implementiere Feature X"); err != nil || code != 0 {
		t.Fatalf("/goal setzen Fehler (%d, %v)", code, err)
	}
	select {
	case <-roundDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Timeout beim Auto-Start nach /goal")
	}
	roundCalls.Store(0)

	// Statusline-Reihenfolge: title (order 0) vor goal (order 1).
	items := statusline.Items()
	titleIdx, goalIdx := -1, -1
	for idx, it := range items {
		if it.Title == "title" {
			titleIdx = idx
		}
		if it.Title == "goal" {
			goalIdx = idx
		}
	}
	if titleIdx < 0 || goalIdx < 0 || titleIdx > goalIdx {
		t.Fatalf("Statusline-Reihenfolge unerwartet: %#v", items)
	}

	// 1. Wait-Guard: aktiver Wait-Timer verhindert Folgerunde und meldet Defer.
	wait.Unit = time.Hour
	if code, err := cmds.Run(context.Background(), "/wait 1"); err != nil || code != 0 {
		t.Fatalf("/wait 1 Fehler (%d, %v)", code, err)
	}
	out.Reset()
	if _, err := hooks.Invoke("agent.turn", nil, "hallo"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Ziel zurückgestellt") {
		t.Fatalf("Synchroner Defer-Pfad hätte Meldung schreiben müssen: %q", out.String())
	}
	if roundCalls.Load() != 0 {
		t.Fatalf("Bei aktivem Wait durfte keine Goal-Runde starten")
	}
	_, _ = cmds.Run(context.Background(), "/wait 0")

	// 2. Steer-Guard: nicht-leere Steer-Queue verhindert Folgerunde.
	steer.EnqueueWaiting("wichtiger hinweis")
	out.Reset()
	if _, err := hooks.Invoke("agent.turn", nil, "hallo"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Ziel zurückgestellt") {
		t.Fatalf("Steer-Defer-Meldung fehlt: %q", out.String())
	}
	if roundCalls.Load() != 0 {
		t.Fatalf("Bei Steer-Queue durfte keine Goal-Runde starten")
	}
	// Steer leeren über onChatReset / neue SteerExtension.
	_, _ = hooks.Invoke("chat.end", nil)

	// 3. STALLED = 2: /goal startet Runde 1, zwei Turns ohne Tool-Call pausieren automatisch.
	_, _ = cmds.Run(context.Background(), "/goal Implementiere Feature X")
	select {
	case p := <-roundDone:
		if !strings.Contains(p, "Implementiere Feature X") || strings.Contains(p, "{goal}") {
			t.Fatalf("Prompt {goal} nicht ersetzt: %q", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Timeout beim Warten auf Goal round 1")
	}
	_, _ = hooks.Invoke("agent.turn", func(_ *core.Call) (any, error) { return nil, nil }, "start")
	select {
	case <-roundDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Timeout beim Warten auf Goal round 2")
	}

	// Zweiter Turn ohne Tool-Call -> STALLED = 2 -> automatische Pause!
	_, _ = hooks.Invoke("agent.turn", func(_ *core.Call) (any, error) { return nil, nil }, "weiter")
	cur, _ := g.Goal()
	if cur.State != StatePaused {
		t.Fatalf("Nach STALLED=2 hätte Goal pausieren müssen, bekam %q", cur.State)
	}

	// 4. Mit Tool-Call wird stalled zurückgesetzt und goal.limit (hier 2) greift exakt.
	_, _ = cmds.Run(context.Background(), "/goal limit 2")
	_, _ = cmds.Run(context.Background(), "/goal resume")
	// Runde 1 wird durch /goal resume automatisch gestartet.
	select {
	case <-roundDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Timeout bei Goal-Runde 1 nach resume")
	}
	// Abschluss von Runde 1 plant Runde 2.
	_, _ = hooks.Invoke("agent.turn", func(_ *core.Call) (any, error) {
		_, _ = hooks.Invoke("tools.start", nil, &tools.Step{Tool: "terminal"})
		return nil, nil
	}, "round1")
	select {
	case <-roundDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Timeout bei Goal-Runde 2")
	}
	// Abschluss von Runde 2 triggert Limit-Pause (goal.limit=2).
	out.Reset()
	_, _ = hooks.Invoke("agent.turn", func(_ *core.Call) (any, error) {
		_, _ = hooks.Invoke("tools.start", nil, &tools.Step{Tool: "terminal"})
		return nil, nil
	}, "round3")
	cur, _ = g.Goal()
	if cur.State != StatePaused || !strings.Contains(out.String(), "Rundenlimit 2") {
		t.Fatalf("Limit-Pause unerwartet: state=%q out=%q", cur.State, out.String())
	}

	// 5. Abbruch (call.Err != nil) pausiert automatisches Ziel.
	_, _ = cmds.Run(context.Background(), "/goal resume")
	out.Reset()
	_, _ = hooks.Invoke("agent.turn", func(_ *core.Call) (any, error) {
		return nil, context.Canceled
	}, "aborted")
	cur, _ = g.Goal()
	if cur.State != StatePaused || !strings.Contains(out.String(), "Turn abgebrochen") {
		t.Fatalf("Abbruch-Pause unerwartet: state=%q out=%q", cur.State, out.String())
	}
}

func TestGoalPauseDuringRunningRoundDoesNotCancelActiveTurn(t *testing.T) {
	cfg, hooks, cmds, kernel, store, inp, wait, steer, ui, _ := setupGoalTest(t)

	var reqCount atomic.Int32
	var secondRoundCompleted atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := reqCount.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			// Erster manueller Turn ohne Tool-Call -> stößt danach Goal round 1 (async) an.
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Erste Antwort.\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		if n == 2 {
			// In der automatisch gestarteten Goal round 1 ruft das Modell selbst /goal pause auf.
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"pause_goal\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		secondRoundCompleted.Store(true)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Pause-Report vollständig abgeschlossen.\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	if err := cfg.Save(map[string]any{
		"provider": "mock",
		"model":    "mock-model",
		"providers": map[string]any{
			"mock": map[string]any{"url": srv.URL, "key": ""},
		},
	}, false); err != nil {
		t.Fatal(err)
	}

	client := llm.NewClient(cfg, hooks, srv.Client())
	testutil.InitPlugin(extensions.NewModelExtension(cfg, hooks, client, ui).Plugin(), hooks, nil)
	toolsReg := tools.NewRegistry(hooks)
	ag := agent.NewAgent(store, client, toolsReg, hooks, cmds, cfg)
	ag.Register(hooks, cmds)

	reportFinished := make(chan struct{})
	toolsReg.Register(tools.Tool{
		Name: "pause_goal",
		Run: func(ctx context.Context, _ map[string]any) (tools.Result, error) {
			if code, err := cmds.Run(ctx, "/goal pause"); err != nil || code != 0 {
				return tools.Result{}, errors.New("goal pause fehlgeschlagen")
			}
			// Wenn /goal pause die laufende Auto-Goal-Runde abgebrochen hätte, wäre ctx jetzt canceled!
			if ctx.Err() != nil {
				return tools.Result{}, ctx.Err()
			}
			return tools.Result{Text: "paused", OK: new(true)}, nil
		},
	})

	g := NewExtension(cfg, hooks, kernel, store, ag, inp, wait, steer, ui)
	testutil.InitPlugin(g.Plugin(), hooks, cmds)
	defer g.Stop()

	hooks.After("agent.say", 0, func(c *core.Call) error {
		if c != nil && len(c.Args) > 0 {
			if s, _ := c.Args[0].(string); strings.Contains(s, "Pause-Report") {
				select {
				case <-reportFinished:
				default:
					close(reportFinished)
				}
			}
		}
		return nil
	})

	if code, err := cmds.Run(context.Background(), "/goal Starte Aufgabe"); err != nil || code != 0 {
		t.Fatalf("/goal Starte Aufgabe Fehler (%d, %v)", code, err)
	}

	if err := ag.Turn(context.Background(), "los"); err != nil {
		t.Fatalf("Erster Turn Fehler: %v", err)
	}

	select {
	case <-reportFinished:
	case <-time.After(3 * time.Second):
		t.Fatal("Laufende Runde wurde nach /goal pause abgebrochen oder nicht abgeschlossen")
	}

	if !secondRoundCompleted.Load() {
		t.Fatal("Report nach /goal pause in laufender Runde wurde nicht abgeschlossen")
	}
	cur, ok := g.Goal()
	if !ok || cur.State != StatePaused {
		t.Fatalf("Goal-Status = (%#v, %v), erwartet paused", cur, ok)
	}
}

func TestGoalCommandStartsAndResumesLoop(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg, err := core.DefaultConfig()
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	ui := core.NewUI(strings.NewReader(""), nil, nil, nil)
	store := chat.NewStore(cfg, hooks, cmds, ui)
	ext := NewExtension(nil, hooks, nil, store, nil, nil, nil, nil, ui)
	t.Cleanup(ext.Stop)

	triggered := make(chan string, 4)
	ext.TriggerFunc = func(_ context.Context, prompt string) error {
		triggered <- prompt
		return nil
	}
	testutil.InitPlugin(ext.Plugin(), hooks, cmds)

	if code, err := cmds.Run(context.Background(), "/goal Parität herstellen"); err != nil || code != 0 {
		t.Fatalf("/goal set Fehler (%d, %v)", code, err)
	}

	select {
	case prompt := <-triggered:
		if !strings.Contains(prompt, "Parität herstellen") {
			t.Fatalf("unerwarteter Start-Prompt: %q", prompt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("/goal <text> hat keinen Turn automatisch gestartet")
	}

	if code, err := cmds.Run(context.Background(), "/goal pause"); err != nil || code != 0 {
		t.Fatalf("/goal pause Fehler (%d, %v)", code, err)
	}
	if code, err := cmds.Run(context.Background(), "/goal resume"); err != nil || code != 0 {
		t.Fatalf("/goal resume Fehler (%d, %v)", code, err)
	}

	select {
	case prompt := <-triggered:
		if !strings.Contains(prompt, "Parität herstellen") {
			t.Fatalf("unerwarteter Resume-Prompt: %q", prompt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("/goal resume hat keinen Turn automatisch gestartet")
	}
}

func TestGoalAutoStartRespectsLimitAndActiveTurn(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg, err := core.DefaultConfig()
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	ui := core.NewUI(strings.NewReader(""), nil, nil, nil)
	kernel := core.NewKernel(cfg, hooks, cmds, nil, ui)
	store := chat.NewStore(cfg, hooks, cmds, ui)
	ext := NewExtension(cfg, hooks, kernel, store, nil, nil, nil, nil, ui)
	t.Cleanup(ext.Stop)

	var turns atomic.Int32
	var oldReleased atomic.Bool
	var newStarted atomic.Bool
	var orderViolation atomic.Bool
	ext.TriggerFunc = func(ctx context.Context, prompt string) error {
		if strings.Contains(prompt, "Neues Ziel") {
			newStarted.Store(true)
			if kernel.Busy() || !oldReleased.Load() {
				orderViolation.Store(true)
			}
		}
		turns.Add(1)
		return kernel.WithTurn(ctx, func(_ context.Context) error {
			_, err := hooks.Invoke("agent.turn", func(_ *core.Call) (any, error) {
				_, _ = hooks.Invoke("tools.start", nil)
				return nil, nil
			}, prompt)
			return err
		})
	}
	testutil.InitPlugin(ext.Plugin(), hooks, cmds)

	if code, err := cmds.Run(context.Background(), "/goal limit 1"); err != nil || code != 0 {
		t.Fatalf("/goal limit 1 Fehler (%d, %v)", code, err)
	}
	if code, err := cmds.Run(context.Background(), "/goal Limit testen"); err != nil || code != 0 {
		t.Fatalf("/goal set Fehler (%d, %v)", code, err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if g, ok := ext.Goal(); ok && g.State == StatePaused {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := turns.Load(); got != 1 {
		t.Fatalf("Anzahl Runden bei goal.limit=1 = %d, erwartet 1", got)
	}
	if g, ok := ext.Goal(); !ok || g.State != StatePaused {
		t.Fatalf("Goal-Status nach Limit 1 = (%#v, %v), erwartet paused", g, ok)
	}

	// Laufender alter Kernel-Turn darf neu gesetztes Ziel weder vorzeitig starten noch pausieren.
	oldEntered := make(chan struct{})
	oldRelease := make(chan struct{})
	oldDone := make(chan struct{})
	go func() {
		defer close(oldDone)
		_ = kernel.WithTurn(context.Background(), func(_ context.Context) error {
			_, err := hooks.Invoke("agent.turn", func(_ *core.Call) (any, error) {
				close(oldEntered)
				<-oldRelease
				return nil, context.Canceled
			}, "alter turn")
			return err
		})
	}()
	<-oldEntered

	waitingInLoop := make(chan struct{})
	var busyPolls atomic.Int32
	var waitOnce sync.Once
	ext.waitIdleHook = func() {
		if busyPolls.Add(1) >= 2 {
			waitOnce.Do(func() { close(waitingInLoop) })
		}
	}

	if code, err := cmds.Run(context.Background(), "/goal Neues Ziel"); err != nil || code != 0 {
		t.Fatalf("/goal Neues Ziel Fehler (%d, %v)", code, err)
	}

	select {
	case <-waitingInLoop:
	case <-time.After(2 * time.Second):
		t.Fatal("Hintergrundtask hat waitForIdle nicht erreicht")
	}
	if newStarted.Load() {
		t.Fatal("Neues Ziel startete bereits vor Freigabe des alten Kernel-Turns")
	}

	oldReleased.Store(true)
	close(oldRelease)
	<-oldDone

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if turns.Load() >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if orderViolation.Load() {
		t.Fatal("Neues Ziel startete während kernel.Busy() oder vor Freigabe")
	}
	if got := turns.Load(); got != 2 {
		t.Fatalf("Neues Ziel wurde nach altem Turn nicht gestartet (turns=%d, erwartet 2)", got)
	}
}
