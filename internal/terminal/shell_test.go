//go:build linux

package terminal

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func TestCleanANSIAndCarriageReturn(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "CSI und OSC entfernen",
			in:   "\x1b[31mrot\x1b[0m \x1b]0;titel\x07ok\x1b]8;;https://x\x1b\\link\x1b]8;;\x1b\\",
			want: "rot oklink",
		},
		{
			name: "ESC-Single und Steuerzeichen außer Tab und Newline",
			in:   "\x1b(B\x1b=hallo\x07\x08\x7f\twelt\nzeile2",
			want: "hallo\twelt\nzeile2",
		},
		{
			name: "CRLF normalisieren und CR-Überschreibung auf letzten Zustand kürzen",
			in:   "zeile1\r\n10%\r50%\r100%\r\nfoo\rbar\r\n",
			want: "zeile1\n100%\nbar\n",
		},
		{
			name: "Nachlaufendes CR löscht Zeile nicht",
			in:   "fortschritt 80%\r",
			want: "fortschritt 80%",
		},
		{
			name: "CR mit anschließendem CSI-Erase",
			in:   "alt\r\x1b[Kneu",
			want: "neu",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := clean(tc.in); got != tc.want {
				t.Fatalf("Clean(%q) = %q, erwartet %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestShellPersistenceExitCodesSyntaxErrorAndFragmentedReads(t *testing.T) {
	mgr := NewManager(core.NewHookRegistry(), nil)
	defer mgr.CloseAll()

	dir := t.TempDir()
	res := mgr.Execute(context.Background(), Request{Command: "cd " + shellQuote(dir) + " && export S0_VAR=persist_ok"})
	if res.OK == nil || !*res.OK || res.ExitCode != 0 {
		t.Fatalf("cd/export Ergebnis = %#v, erwartet OK=true, ExitCode=0", res)
	}

	res = mgr.Execute(context.Background(), Request{Command: `pwd; printf '%s' "$S0_VAR"`})
	if res.OK == nil || !*res.OK {
		t.Fatalf("Persistenz-Prüfung fehlgeschlagen: %#v", res)
	}
	realDir, _ := filepath.EvalSymlinks(dir)
	if !strings.Contains(res.Output, dir) && (realDir == "" || !strings.Contains(res.Output, realDir)) {
		t.Fatalf("pwd Ausgabe = %q, erwartet %q", res.Output, dir)
	}
	if !strings.Contains(res.Output, "persist_ok") {
		t.Fatalf("env Ausgabe = %q, erwartet persist_ok", res.Output)
	}

	// Syntaxfehler darf die Session und den Zustand nicht zerstören.
	res = mgr.Execute(context.Background(), Request{Command: "if then fi"})
	if res.OK == nil || *res.OK || res.ExitCode == 0 {
		t.Fatalf("Syntaxfehler sollte OK=false und ExitCode!=0 liefern: %#v", res)
	}

	res = mgr.Execute(context.Background(), Request{Command: `printf '%s' "$S0_VAR"`})
	if res.OK == nil || !*res.OK || res.Output != "persist_ok" {
		t.Fatalf("Zustand nach Syntaxfehler verloren: %#v", res)
	}

	// Exakte Exit-Codes 1 und 42 prüfen.
	res = mgr.Execute(context.Background(), Request{Command: "false"})
	if res.OK == nil || *res.OK || res.ExitCode != 1 {
		t.Fatalf("false = %#v, erwartet OK=false, ExitCode=1", res)
	}
	res = mgr.Execute(context.Background(), Request{Command: "(exit 42)"})
	if res.OK == nil || *res.OK || res.ExitCode != 42 {
		t.Fatalf("(exit 42) = %#v, erwartet OK=false, ExitCode=42", res)
	}

	// Fragmentierte Reads über Chunk-Grenzen direkt auf handleChunk prüfen.
	sh := newShell(99, mgr)
	marker := "[s0:deadbeef:"
	p := &terminalPTY{
		Marker:   marker,
		MarkerRe: markerRegex(marker),
	}
	sh.pty = p
	sh.running = true
	sh.fgWaiting = true
	sh.doneCh = make(chan struct{})

	chunks := [][]byte{
		[]byte("\x1b[32mok"),
		[]byte("\x1b[0m\r\n[s0:dead"),
		[]byte("beef:4"),
		[]byte("2]"),
	}
	for _, ch := range chunks {
		sh.handleChunk(p, ch, func() {})
	}
	if sh.running {
		t.Fatal("Shell sollte nach fragmentiertem Marker fertig sein")
	}
	if sh.cmdResult.ExitCode != 42 || sh.cmdResult.OK == nil || *sh.cmdResult.OK {
		t.Fatalf("fragmentiertes Ergebnis = %#v, erwartet ExitCode=42, OK=false", sh.cmdResult)
	}
	if sh.cmdResult.Output != "ok" {
		t.Fatalf("fragmentierte Ausgabe = %q, erwartet \"ok\"", sh.cmdResult.Output)
	}
}

func TestShellParallelSessions(t *testing.T) {
	mgr := NewManager(core.NewHookRegistry(), nil)
	defer mgr.CloseAll()

	var wg sync.WaitGroup
	var res0, res1 Result
	start := time.Now()

	wg.Add(2)
	go func() {
		defer wg.Done()
		res0 = mgr.Execute(context.Background(), Request{Session: 0, Command: "sleep 0.25 && echo s0"})
	}()
	go func() {
		defer wg.Done()
		res1 = mgr.Execute(context.Background(), Request{Session: 1, Command: "sleep 0.25 && echo s1"})
	}()
	wg.Wait()
	elapsed := time.Since(start)

	if res0.OK == nil || !*res0.OK || res0.Output != "s0" {
		t.Fatalf("Session 0 = %#v", res0)
	}
	if res1.OK == nil || !*res1.OK || res1.Output != "s1" {
		t.Fatalf("Session 1 = %#v", res1)
	}
	// Beide Sessions müssen parallel gelaufen sein (deutlich unter 2x Boot+Sleep).
	if elapsed > 2*time.Second {
		t.Fatalf("Parallele Sessions dauerten unerwartet lange: %v", elapsed)
	}
}

func TestShellRejectRunningCommandInputPriorityResetAndTimeouts(t *testing.T) {
	mgr := NewManager(core.NewHookRegistry(), nil)
	defer mgr.CloseAll()

	times := DefaultTimes()
	times.Run = TimeoutProfile{
		NoOutput: 150 * time.Millisecond,
		Idle:     150 * time.Millisecond,
		Total:    2 * time.Second,
		Dialog:   80 * time.Millisecond,
	}
	times.Wait = TimeoutProfile{
		NoOutput: 2 * time.Second,
		Idle:     2 * time.Second,
		Total:    4 * time.Second,
		Dialog:   100 * time.Millisecond,
	}
	times.Grace = 120 * time.Millisecond
	mgr.SetTimes(times)

	// 1. Dialog-Timeout prüfen und per input beantworten (inkl. Vorrang von input vor command).
	res := mgr.Execute(context.Background(), Request{
		Command: `printf 'Continue? [y/n] '; read -r ans; echo "got:$ans"`,
	})
	if res.OK != nil {
		t.Fatalf("Dialog-Prompt sollte OK=nil liefern, bekam %#v", res)
	}
	if !strings.Contains(res.Output, TimeoutHint) {
		t.Fatalf("Timeout-Ausgabe %q enthält nicht Hinweis %q", res.Output, TimeoutHint)
	}

	// Während der Befehl noch auf input wartet, muss ein neues command abgelehnt werden.
	reject := mgr.Execute(context.Background(), Request{Command: "echo blocked"})
	if reject.OK == nil || *reject.OK {
		t.Fatalf("Laufender Befehl muss weiteres command mit OK=false ablehnen: %#v", reject)
	}

	// input hat Vorrang vor command und hängt \n an.
	ansRes := mgr.Execute(context.Background(), Request{
		Command: "echo ignored",
		Input:   "yes",
	})
	if ansRes.OK == nil || !*ansRes.OK || !strings.Contains(ansRes.Output, "got:yes") {
		t.Fatalf("input-Antwort = %#v, erwartet got:yes mit OK=true", ansRes)
	}

	// 2. "\n" als Enter und \x03 als Ctrl+C prüfen.
	resEnter := mgr.Execute(context.Background(), Request{
		Command: `printf 'Press Enter: '; IFS= read -r line; echo "empty:${#line}"`,
	})
	if resEnter.OK != nil {
		t.Fatalf("Erwartete Dialog-Timeout für Enter-Test: %#v", resEnter)
	}
	afterEnter := mgr.Execute(context.Background(), Request{Input: "\n"})
	if afterEnter.OK == nil || !*afterEnter.OK || !strings.Contains(afterEnter.Output, "empty:0") {
		t.Fatalf("Enter-Input lieferte %#v, erwartet empty:0", afterEnter)
	}

	// NoOutput-Timeout mit anschließendem Wait und Ctrl+C (\x03).
	resSleep := mgr.Execute(context.Background(), Request{Command: "sleep 10"})
	if resSleep.OK != nil || !strings.Contains(resSleep.Output, TimeoutHint) {
		t.Fatalf("sleep 10 sollte NoOutput-Timeout liefern: %#v", resSleep)
	}
	ctrlC := mgr.Execute(context.Background(), Request{Input: "\x03"})
	if ctrlC.OK == nil || *ctrlC.OK {
		t.Fatalf("Ctrl+C sollte mit OK=false beenden: %#v", ctrlC)
	}

	// Idle-Timeout gefolgt von Wait (leeres command/input) bis zum Abschluss.
	resIdle := mgr.Execute(context.Background(), Request{Command: "echo part1; sleep 0.35; echo part2"})
	if resIdle.OK != nil || !strings.Contains(resIdle.Output, "part1") || !strings.Contains(resIdle.Output, TimeoutHint) {
		t.Fatalf("Idle-Timeout erwartet mit part1: %#v", resIdle)
	}
	resWait := mgr.Execute(context.Background(), Request{})
	if resWait.OK == nil || !*resWait.OK || !strings.Contains(resWait.Output, "part2") {
		t.Fatalf("Wait nach Idle-Timeout = %#v, erwartet part2 mit OK=true", resWait)
	}

	// 3. Call mit map[string]any ("true", numerischer String-Session, reset).
	mgr.Execute(context.Background(), Request{Session: 2, Command: "export KEEP=1"})
	resetRes := mgr.Call(context.Background(), map[string]any{
		"session": "2",
		"reset":   "TRUE",
	})
	if resetRes.OK == nil || !*resetRes.OK {
		t.Fatalf("Reset per Call fehlgeschlagen: %#v", resetRes)
	}
	afterReset := mgr.Call(context.Background(), map[string]any{
		"session": "2",
		"command": `printf '%s' "${KEEP:-empty}"`,
	})
	if afterReset.Output != "empty" {
		t.Fatalf("Nach Reset sollte KEEP leer sein, bekam %q", afterReset.Output)
	}
}

func TestShellContextCancelOutputLimitBackgroundAndChatEnd(t *testing.T) {
	hooks := core.NewHookRegistry()
	mgr := NewManager(hooks, nil)
	testutil.InitPlugin(Plugin(mgr, nil), hooks, nil)
	defer mgr.CloseAll()

	times := DefaultTimes()
	times.Grace = 80 * time.Millisecond
	mgr.SetTimes(times)

	// 1. Session vorwärmen, dann ctx.Done() sendet \x03.
	warm := mgr.Execute(context.Background(), Request{Command: "true"})
	if warm.OK == nil || !*warm.OK {
		t.Fatalf("Vorwärmen der Session fehlgeschlagen: %#v", warm)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	cancelRes := mgr.Execute(ctx, Request{Command: "echo before-cancel; sleep 10"})
	if cancelRes.OK == nil || *cancelRes.OK {
		t.Fatalf("Abgebrochener Befehl sollte OK=false liefern: %#v", cancelRes)
	}
	if !strings.Contains(cancelRes.Output, "before-cancel") {
		t.Fatalf("Ausgabe vor Abbruch fehlt: %q", cancelRes.Output)
	}

	// 2. 20000-Zeichen-Begrenzung unter Erhalt von Anfang und Ende (ohne Spill-to-File).
	mgr.SetSpillThreshold(-1)
	limitRes := mgr.Execute(context.Background(), Request{
		Command: `printf 'START_MARK'; python3 -c 'print("x"*25000)' 2>/dev/null || printf '%025000d' 0 | tr 0 x; printf 'END_MARK'`,
	})
	if limitRes.OK == nil || !*limitRes.OK {
		t.Fatalf("20000-Limit-Befehl fehlgeschlagen: %#v", limitRes)
	}
	if utf8.RuneCountInString(limitRes.Output) > MaxOutputChars {
		t.Fatalf("Ausgabelänge = %d, erlaubt max %d", utf8.RuneCountInString(limitRes.Output), MaxOutputChars)
	}
	if !strings.HasPrefix(limitRes.Output, "START_MARK") || !strings.HasSuffix(limitRes.Output, "END_MARK") {
		n := len(limitRes.Output)
		end := min(20, n)
		start := max(0, n-20)
		t.Fatalf("Start/Ende nicht erhalten (len=%d): prefix=%q suffix=%q", n, limitRes.Output[:end], limitRes.Output[start:])
	}

	mgr.SetSpillThreshold(0)

	// 3. background=true: schneller Befehl innerhalb Grace liefert direkt Ergebnis.
	fastBG := mgr.Call(context.Background(), map[string]any{
		"command":    "echo fast-bg",
		"background": "true",
	})
	if fastBG.OK == nil || !*fastBG.OK || fastBG.Output != "fast-bg" {
		t.Fatalf("Schneller BG-Befehl = %#v, erwartet direktes Ergebnis", fastBG)
	}
	if got := mgr.DrainEnded(); len(got) != 0 {
		t.Fatalf("Schneller BG-Befehl darf kein Ended-Event erzeugen: %#v", got)
	}

	// 4. background=true: langer Befehl überschreitet Grace und erzeugt genau ein Ended-Event.
	slowBG := mgr.Execute(context.Background(), Request{
		Command:    "sleep 0.2 && echo slow-bg-done",
		Background: true,
	})
	if slowBG.OK != nil || slowBG.Output != BackgroundRunningMessage {
		t.Fatalf("Langsamer BG-Befehl = %#v, erwartet %q mit OK=nil", slowBG, BackgroundRunningMessage)
	}

	deadline := time.Now().Add(3 * time.Second)
	var ended []BackgroundCompletion
	for time.Now().Before(deadline) {
		ended = mgr.DrainEnded()
		if len(ended) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(ended) != 1 || ended[0].Output != "slow-bg-done" || !ended[0].OK {
		t.Fatalf("DrainEnded = %#v, erwartet slow-bg-done", ended)
	}
	if second := mgr.DrainEnded(); len(second) != 0 {
		t.Fatalf("Zweiter DrainEnded muss leer sein: %#v", second)
	}

	// 5. Temporäre Skriptdatei existiert während offener Session und wird bei chat.end gelöscht.
	sh := mgr.getOrCreateShell(0)
	sh.mu.Lock()
	scriptPath := sh.scriptPath
	sh.mu.Unlock()
	if scriptPath == "" {
		t.Fatal("scriptPath sollte für aktive Session gesetzt sein")
	}
	if _, err := os.Stat(scriptPath); err != nil {
		t.Fatalf("Temporäres Skript %q fehlt: %v", scriptPath, err)
	}

	if _, err := hooks.Invoke("chat.end", nil); err != nil {
		t.Fatalf("chat.end Hook Fehler: %v", err)
	}
	if _, err := os.Stat(scriptPath); !os.IsNotExist(err) {
		t.Fatalf("Temporäres Skript %q wurde bei chat.end nicht gelöscht (err=%v)", scriptPath, err)
	}
	if count := mgr.RunningCount(); count != 0 {
		t.Fatalf("Nach chat.end sollten 0 Sessions laufen, bekam %d", count)
	}
}

func TestCompactRawBufDeltaStartInTail(t *testing.T) {
	const sep = "\n...[truncated]...\n"
	const keepHead = 32 * 1024
	const keepTail = 64 * 1024

	// 1. deltaStart im Tail-Bereich wird relativ zu tailStart umgerechnet.
	sh := newShell(0, nil)
	raw := strings.Repeat("a", 100*1024) + strings.Repeat("b", 40*1024) + "UNSEEN_TAIL"
	sh.rawBuf = []byte(raw)
	sh.deltaStart = len(raw) - len("UNSEEN_TAIL")
	sh.compactRawBufLocked()

	if got := string(sh.rawBuf[sh.deltaStart:]); got != "UNSEEN_TAIL" {
		t.Fatalf("Delta nach Kompaktierung (Tail) = %q, erwartet %q", got, "UNSEEN_TAIL")
	}

	// 2. deltaStart im verworfenen Mittelteil wird auf Beginn des Tails gesetzt.
	shMid := newShell(0, nil)
	shMid.rawBuf = []byte(raw)
	shMid.deltaStart = keepHead + 1024
	shMid.compactRawBufLocked()

	wantMidStart := keepHead + len(sep)
	if shMid.deltaStart != wantMidStart {
		t.Fatalf("deltaStart im Mittelteil = %d, erwartet %d", shMid.deltaStart, wantMidStart)
	}
	if !strings.HasSuffix(string(shMid.rawBuf[shMid.deltaStart:]), "UNSEEN_TAIL") {
		t.Fatal("Tail-Suffix nach Mittelteil-Kompaktierung fehlt")
	}

	// 3. deltaStart im Head-Bereich bleibt unverändert.
	shHead := newShell(0, nil)
	shHead.rawBuf = []byte(raw)
	shHead.deltaStart = 123
	shHead.compactRawBufLocked()
	if shHead.deltaStart != 123 {
		t.Fatalf("deltaStart im Head = %d, erwartet 123", shHead.deltaStart)
	}
	if len(shHead.rawBuf) != keepHead+len(sep)+keepTail {
		t.Fatalf("kompaktierte Länge = %d, erwartet %d", len(shHead.rawBuf), keepHead+len(sep)+keepTail)
	}
}

func TestShellKillDuringWaitReturnsSessionClosedNotStaleResult(t *testing.T) {
	mgr := NewManager(core.NewHookRegistry(), nil)
	defer mgr.CloseAll()

	for i := range 6 {
		prev := mgr.Execute(context.Background(), Request{Session: 0, Command: "echo prev-ok"})
		if prev.OK == nil || !*prev.OK || prev.Output != "prev-ok" {
			t.Fatalf("Vorlauf %d fehlgeschlagen: %#v", i, prev)
		}

		resCh := make(chan Result, 1)
		go func() {
			resCh <- mgr.Execute(context.Background(), Request{Session: 0, Command: "sleep 10"})
		}()

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if mgr.RunningCount() > 0 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if mgr.RunningCount() == 0 {
			t.Fatalf("Lauf %d: sleep 10 wurde nicht als laufend erkannt", i)
		}

		mgr.Kill(0)

		select {
		case res := <-resCh:
			if res.OK == nil || *res.OK || res.ExitCode != 1 || res.Output != "[session closed]" {
				t.Fatalf("Lauf %d: Kill während Wait lieferte %#v, erwartet [session closed] mit OK=false, ExitCode=1", i, res)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("Lauf %d: Timeout beim Warten auf Execute-Rückkehr nach Kill", i)
		}
	}
}

func TestShellQueuedExecuteReResolvesAfterKill(t *testing.T) {
	mgr := NewManager(core.NewHookRegistry(), nil)
	defer mgr.CloseAll()

	firstDone := make(chan Result, 1)
	go func() {
		firstDone <- mgr.Execute(context.Background(), Request{Session: 0, Command: "sleep 10"})
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if mgr.RunningCount() > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if mgr.RunningCount() == 0 {
		t.Fatal("Erster Befehl lief nicht an")
	}

	oldShell := mgr.getOrCreateShell(0)

	secondDone := make(chan Result, 1)
	go func() {
		secondDone <- mgr.Execute(context.Background(), Request{Session: 0, Command: "echo after-kill"})
	}()
	time.Sleep(30 * time.Millisecond)

	mgr.Kill(0)

	select {
	case res1 := <-firstDone:
		if res1.OK == nil || *res1.OK || res1.Output != "[session closed]" {
			t.Fatalf("Erster Call nach Kill = %#v, erwartet [session closed] mit OK=false", res1)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Timeout für ersten Call nach Kill")
	}

	select {
	case res2 := <-secondDone:
		if res2.OK == nil || !*res2.OK || res2.Output != "after-kill" {
			t.Fatalf("Wartender zweiter Call nach Kill = %#v, erwartet after-kill mit OK=true", res2)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Timeout für wartenden zweiten Call nach Kill")
	}

	newShell := mgr.getOrCreateShell(0)
	if newShell == oldShell {
		t.Fatal("Nach Kill sollte eine neue Shell in mgr.shells registriert sein")
	}
	oldShell.mu.Lock()
	oldPTY := oldShell.pty
	oldShell.mu.Unlock()
	if oldPTY != nil {
		t.Fatal("Alte gekillte Shell darf keinen verwaisten PTY besitzen")
	}
}

func TestCompactSummaryHookIncludesRunningSessions(t *testing.T) {
	hooks := core.NewHookRegistry()
	mgr := NewManager(hooks, nil)
	testutil.InitPlugin(Plugin(mgr, nil), hooks, nil)
	defer mgr.CloseAll()

	times := DefaultTimes()
	times.Grace = 30 * time.Millisecond
	mgr.SetTimes(times)

	// Ohne laufende Sessions bleibt Summary unverändert.
	resEmpty, err := hooks.Invoke("compact.summary", func(_ *core.Call) (any, error) {
		return "Summary of our conversation so far:\n\nbase", nil
	}, "base")
	if err != nil {
		t.Fatalf("compact.summary ohne Sessions Fehler: %v", err)
	}
	if resEmpty != "Summary of our conversation so far:\n\nbase" {
		t.Fatalf("Summary ohne Sessions verändert: %q", resEmpty)
	}

	// Laufende Background-Session starten.
	bgRes := mgr.Execute(context.Background(), Request{
		Session:    3,
		Command:    "sleep 5 && echo done",
		Background: true,
	})
	if bgRes.OK != nil {
		t.Fatalf("Background-Start erwartet, bekam %#v", bgRes)
	}

	resWithSession, err := hooks.Invoke("compact.summary", func(_ *core.Call) (any, error) {
		return "Summary of our conversation so far:\n\nbase", nil
	}, "base")
	if err != nil {
		t.Fatalf("compact.summary mit laufender Session Fehler: %v", err)
	}
	summaryStr, _ := resWithSession.(string)
	if !strings.Contains(summaryStr, "Running terminals:") ||
		!strings.Contains(summaryStr, "session 3") ||
		!strings.Contains(summaryStr, "sleep 5 && echo done") {
		t.Fatalf("Laufende Terminal-Session fehlt in Compaction-Summary:\n%s", summaryStr)
	}

	// Auch wenn RegisterHooks und Plugin() auf derselben Registry kombiniert werden,
	// darf "Running terminals:" nur einmal in der Summary erscheinen.
	t.Setenv("S0LITE_HOME", t.TempDir())
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	kernel := core.NewKernel(nil, hooks, cmds, plugins, nil)
	kernel.Plugins.RegisterBundled(Plugin(mgr, nil))
	kernel.Plugins.Load(t.TempDir(), nil)

	resCombined, err := hooks.Invoke("compact.summary", func(_ *core.Call) (any, error) {
		return "Summary of our conversation so far:\n\nbase", nil
	}, "base")
	if err != nil {
		t.Fatalf("compact.summary kombiniert Fehler: %v", err)
	}
	combinedStr, _ := resCombined.(string)
	if count := strings.Count(combinedStr, "Running terminals:"); count != 1 {
		t.Fatalf("Running terminals erschien %dx statt 1x bei kombiniertem RegisterHooks+Plugin:\n%s", count, combinedStr)
	}
}

func TestManagerSessionCwdAndTerminalCwdHook(t *testing.T) {
	hooks := core.NewHookRegistry()
	mgr := NewManager(hooks, nil)
	testutil.InitPlugin(Plugin(mgr, nil), hooks, nil)
	defer mgr.CloseAll()

	// 1. Ohne gesetztes Dir vor Erststart liefert SessionCwd den os.Getwd()-Fallback.
	wantWd, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	if cwd, ok := mgr.SessionCwd(0); !ok || cwd != filepath.Clean(wantWd) {
		t.Fatalf("SessionCwd(0) ohne Dir = (%q, %v), erwartet (%q, true)", cwd, ok, filepath.Clean(wantWd))
	}
	if hookWd, err := hooks.InvokeContext(context.Background(), "terminal.cwd", nil, 0); err != nil || hookWd != filepath.Clean(wantWd) {
		t.Fatalf("terminal.cwd ohne Dir = (%#v, %v), erwartet %q", hookWd, err, filepath.Clean(wantWd))
	}

	// 2. Vor Erststart liefert SessionCwd/terminal.cwd Manager.Dir().
	dirA := t.TempDir()
	dirB := t.TempDir()
	realDirA, err := filepath.EvalSymlinks(dirA)
	if err != nil {
		realDirA = filepath.Clean(dirA)
	}
	realDirB, err := filepath.EvalSymlinks(dirB)
	if err != nil {
		realDirB = filepath.Clean(dirB)
	}

	mgr.SetDir(dirA)
	gotPre, okPre := mgr.SessionCwd(0)
	if !okPre || gotPre != filepath.Clean(dirA) {
		t.Fatalf("SessionCwd(0) vor Start = (%q, %v), erwartet (%q, true)", gotPre, okPre, filepath.Clean(dirA))
	}
	hookPre, err := hooks.InvokeContext(context.Background(), "terminal.cwd", nil)
	if err != nil || hookPre != filepath.Clean(dirA) {
		t.Fatalf("terminal.cwd vor Start = (%#v, %v), erwartet %q", hookPre, err, filepath.Clean(dirA))
	}

	// 3. Nach Shell-Start und cd spiegelt SessionCwd /proc/<pid>/cwd je Session wider.
	res0 := mgr.Execute(context.Background(), Request{Session: 0, Command: "cd " + shellQuote(dirB)})
	if res0.OK == nil || !*res0.OK {
		t.Fatalf("cd in Session 0 fehlgeschlagen: %#v", res0)
	}
	res1 := mgr.Execute(context.Background(), Request{Session: 1, Command: "cd " + shellQuote(dirA)})
	if res1.OK == nil || !*res1.OK {
		t.Fatalf("cd in Session 1 fehlgeschlagen: %#v", res1)
	}

	got0, ok0 := mgr.SessionCwd(0)
	if !ok0 || got0 != realDirB {
		t.Fatalf("SessionCwd(0) nach cd = (%q, %v), erwartet (%q, true)", got0, ok0, realDirB)
	}
	got1, ok1 := mgr.SessionCwd(1)
	if !ok1 || got1 != realDirA {
		t.Fatalf("SessionCwd(1) nach cd = (%q, %v), erwartet (%q, true)", got1, ok1, realDirA)
	}

	hook0, err := hooks.InvokeContext(context.Background(), "terminal.cwd", nil, 0)
	if err != nil || hook0 != realDirB {
		t.Fatalf("terminal.cwd(0) nach cd = (%#v, %v), erwartet %q", hook0, err, realDirB)
	}
	hook1, err := hooks.InvokeContext(context.Background(), "terminal.cwd", nil, 1)
	if err != nil || hook1 != realDirA {
		t.Fatalf("terminal.cwd(1) nach cd = (%#v, %v), erwartet %q", hook1, err, realDirA)
	}

	// 4. Nach regulärem Shell-Exit fällt Session 0 wieder auf Manager.Dir() zurück (Neustart-Verzeichnis).
	_ = mgr.Execute(context.Background(), Request{Session: 0, Command: "exit"})
	gotAfterExit, okAfterExit := mgr.SessionCwd(0)
	if !okAfterExit || gotAfterExit != filepath.Clean(dirA) {
		t.Fatalf("SessionCwd(0) nach Exit = (%q, %v), erwartet (%q, true)", gotAfterExit, okAfterExit, filepath.Clean(dirA))
	}
	hookAfterExit, err := hooks.InvokeContext(context.Background(), "terminal.cwd", nil, 0)
	if err != nil || hookAfterExit != filepath.Clean(dirA) {
		t.Fatalf("terminal.cwd(0) nach Exit = (%#v, %v), erwartet %q", hookAfterExit, err, filepath.Clean(dirA))
	}

	// 5. Nach Kill fällt Session 1 ebenfalls auf Manager.Dir() zurück.
	mgr.Kill(1)
	gotAfterKill, okAfterKill := mgr.SessionCwd(1)
	if !okAfterKill || gotAfterKill != filepath.Clean(dirA) {
		t.Fatalf("SessionCwd(1) nach Kill = (%q, %v), erwartet (%q, true)", gotAfterKill, okAfterKill, filepath.Clean(dirA))
	}

	// 6. Bei fehlender/unlesbarer PID einer laufenden Shell liefert SessionCwd false und terminal.cwd einen Fehler.
	badShell := mgr.getOrCreateShell(99)
	badShell.mu.Lock()
	badShell.pty = &terminalPTY{PID: 0}
	badShell.mu.Unlock()
	if cwdBad, okBad := mgr.SessionCwd(99); okBad || cwdBad != "" {
		t.Fatalf("SessionCwd(99) mit PID=0 = (%q, %v), erwartet (\"\", false)", cwdBad, okBad)
	}
	if _, err := hooks.InvokeContext(context.Background(), "terminal.cwd", nil, 99); err == nil {
		t.Fatal("terminal.cwd(99) mit PID=0 hätte einen Fehler liefern müssen")
	}

	// 6b. Ohne lesbares procfs (/proc/<pid>/cwd) oder bei gelöschtem Verzeichnis liefert SessionCwd fail-closed false.
	badShell.mu.Lock()
	badShell.pty = &terminalPTY{PID: os.Getpid()}
	badShell.mu.Unlock()

	origReadProcCwdLink := readProcCwdLink
	defer func() { readProcCwdLink = origReadProcCwdLink }()

	readProcCwdLink = func(string) (string, error) {
		return "", os.ErrNotExist
	}
	if cwdNoProc, okNoProc := mgr.SessionCwd(99); okNoProc || cwdNoProc != "" {
		t.Fatalf("SessionCwd(99) ohne procfs = (%q, %v), erwartet (\"\", false)", cwdNoProc, okNoProc)
	}
	if _, err := hooks.InvokeContext(context.Background(), "terminal.cwd", nil, 99); err == nil {
		t.Fatal("terminal.cwd(99) ohne procfs hätte einen Fehler liefern müssen")
	}

	readProcCwdLink = func(string) (string, error) {
		return "/tmp/deleted-repo (deleted)", nil
	}
	if cwdDel, okDel := mgr.SessionCwd(99); okDel || cwdDel != "" {
		t.Fatalf("SessionCwd(99) mit gelöschtem Ziel = (%q, %v), erwartet (\"\", false)", cwdDel, okDel)
	}
	readProcCwdLink = origReadProcCwdLink

	// 6c. terminal.running meldet 0 im Leerlauf und >0 bei aktiver Session.
	if runIdle, err := hooks.InvokeContext(context.Background(), "terminal.running", nil); err != nil || runIdle != 0 {
		t.Fatalf("terminal.running im Leerlauf = (%#v, %v), erwartet (0, nil)", runIdle, err)
	}
	badShell.mu.Lock()
	badShell.running = true
	badShell.mu.Unlock()
	if runBusy, err := hooks.InvokeContext(context.Background(), "terminal.running", nil); err != nil || runBusy != 1 {
		t.Fatalf("terminal.running bei aktiver Session = (%#v, %v), erwartet (1, nil)", runBusy, err)
	}
	badShell.mu.Lock()
	badShell.running = false
	badShell.mu.Unlock()

	mgr.mu.Lock()
	delete(mgr.shells, 99)
	mgr.mu.Unlock()

	// 7. Plugin-Registrierung über core.PluginRegistrar und Deaktivierung per config.plugins.terminal=false.
	t.Setenv("S0LITE_HOME", t.TempDir())
	pHooks := core.NewHookRegistry()
	pCmds := core.NewCommandRegistry()
	pPlugins := core.NewPluginRegistry()
	pMgr := NewManager(pHooks, nil)
	pMgr.SetDir(dirB)
	defer pMgr.CloseAll()

	pKernel := core.NewKernel(nil, pHooks, pCmds, pPlugins, nil)
	pKernel.Plugins.RegisterBundled(Plugin(pMgr, nil))
	if err := pKernel.Configure(nil); err != nil {
		t.Fatalf("pKernel.Configure: %v", err)
	}
	pRes, err := pHooks.InvokeContext(context.Background(), "terminal.cwd", nil, 0)
	if err != nil || pRes != filepath.Clean(dirB) {
		t.Fatalf("Plugin terminal.cwd(0) = (%#v, %v), erwartet %q", pRes, err, filepath.Clean(dirB))
	}

	if err := pKernel.Config.Save(map[string]any{"plugins": map[string]any{"terminal": false}}, false); err != nil {
		t.Fatal(err)
	}
	pKernel.Plugins.Load(pKernel.Config.Cwd, pKernel.Config)
	pDisabledRes, err := pHooks.InvokeContext(context.Background(), "terminal.cwd", nil, 0)
	if err != nil || pDisabledRes != nil {
		t.Fatalf("Deaktiviertes terminal-Plugin darf terminal.cwd nicht beantworten: (%#v, %v)", pDisabledRes, err)
	}
}
