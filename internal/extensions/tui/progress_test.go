package tui

import (
	"bytes"
	"context"
	"errors"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/testutil"
	"github.com/Sternrassler/s0lite/internal/tools"
)

type progressSyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *progressSyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *progressSyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *progressSyncBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

func (b *progressSyncBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func setupProgressTestEnv(t *testing.T, tty bool) (*core.Config, *core.HookRegistry, *core.CommandRegistry, *core.UI, *InputExtension, *progressSyncBuffer) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("COLUMNS", "80")

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	cfg, err := core.NewConfigWithHooks(base, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr progressSyncBuffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return tty })
	ui.Hooks = hooks
	inp := NewInputExtension(cfg, hooks, cmds, nil, nil, ui)
	return cfg, hooks, cmds, ui, inp, &stdout
}

func TestProgressBeginSkippable(t *testing.T) {
	cfg, hooks, cmds, ui, inp, stdout := setupProgressTestEnv(t, true)
	prog := NewProgressExtension(cfg, hooks, nil, nil, inp, ui)
	testutil.InitPlugin(prog.Plugin(), hooks, cmds)

	var beginCalled atomic.Bool
	hooks.Before("progress.begin", 0, func(c *core.Call) error {
		beginCalled.Store(true)
		c.SetResult(false)
		return nil
	})

	_, err := hooks.Invoke("agent.work", func(_ *core.Call) (any, error) {
		_, _ = hooks.Invoke("agent.state", nil, "thinking")
		_, _ = hooks.Invoke("llm.calling", nil, llm.Request{Model: "gpt-4o"})
		_, _ = hooks.Invoke("agent.stream", nil, "Hallo\n")
		_, _ = hooks.Invoke("agent.say", nil, "Hallo\n")
		return nil, nil
	}, "turn")
	if err != nil {
		t.Fatal(err)
	}
	if !beginCalled.Load() {
		t.Fatal("progress.begin Hook wurde nicht ausgelöst")
	}
	if stdout.Len() != 0 || len(inp.LiveLines()) != 0 {
		t.Fatalf("Übersprungener Progress darf weder Scrollback noch Live schreiben: out=%q live=%v", stdout.String(), inp.LiveLines())
	}
}

func TestProgressStreaming100msFlushLiveHoldRetryAndSay(t *testing.T) {
	cfg, hooks, cmds, ui, inp, stdout := setupProgressTestEnv(t, true)
	md := NewMarkdownExtension(hooks, ui)
	testutil.InitPlugin(md.Plugin(), hooks, nil)

	// Screen + Layout verdrahten ohne stdin-Pipe-Leser
	ui.WrapWriters(func(out, err io.Writer) (io.Writer, io.Writer) {
		scr := newScreen(out)
		scr.onLayout = func(text, mark string) string {
			return inp.LayoutMarked(text, mark, 80)
		}
		return scr, err
	})

	prog := NewProgressExtension(cfg, hooks, nil, nil, inp, ui)
	prog.TickInterval = 20 * time.Millisecond
	testutil.InitPlugin(prog.Plugin(), hooks, cmds)

	// 1. splitStableMarkdown hält angebrochene Zeile, offene Tabelle und offenen Code-Fence zurück
	s1, p1 := splitStableMarkdown("# Titel\nAngebro")
	if s1 != "# Titel\n" || p1 != "Angebro" {
		t.Fatalf("splitStableMarkdown(angebrochen) = (%q, %q)", s1, p1)
	}
	s2, p2 := splitStableMarkdown("Vorher\n```go\nfmt.Println()\n")
	if s2 != "Vorher\n" || p2 != "```go\nfmt.Println()\n" {
		t.Fatalf("splitStableMarkdown(offener Fence) = (%q, %q)", s2, p2)
	}
	s3, p3 := splitStableMarkdown("Vorher\n```go\nfmt.Println()\n```\n")
	if s3 != "Vorher\n```go\nfmt.Println()\n```\n" || p3 != "" {
		t.Fatalf("splitStableMarkdown(geschlossener Fence) = (%q, %q)", s3, p3)
	}
	s4, p4 := splitStableMarkdown("Vorher\n| A | B |\n| - | - |\n| 1 | 2 |\n")
	if s4 != "Vorher\n" || p4 != "| A | B |\n| - | - |\n| 1 | 2 |\n" {
		t.Fatalf("splitStableMarkdown(offene Tabelle) = (%q, %q)", s4, p4)
	}
	s5, p5 := splitStableMarkdown("Vorher\n| A | B |\n| - | - |\n| 1 | 2 |\n\n")
	if s5 == "" || p5 != "" {
		t.Fatalf("splitStableMarkdown(geschlossene Tabelle) = (%q, %q)", s5, p5)
	}

	// 2. Live-Streaming mit 100ms-Konstante, Zurückhalten in Live, Retry-Bereinigung und agent.say-Flush
	if StreamFlushInterval != 100*time.Millisecond {
		t.Fatalf("StreamFlushInterval = %v, erwartet 100ms", StreamFlushInterval)
	}

	_, err := hooks.Invoke("agent.work", func(_ *core.Call) (any, error) {
		_, _ = hooks.Invoke("agent.stream", nil, "Abgebrochener Text\nohne ende")
		prog.FlushStream()
		live := strings.Join(inp.LiveLines(), "\n")
		if !strings.Contains(live, "ohne ende") {
			t.Fatalf("Angebrochene Zeile fehlt in InputExtension.Live: %v", inp.LiveLines())
		}

		// Retry verwirft gepufferte Reste, löscht bereits geflushte Zeilen via EraseLines und leert Live-Preview
		_, _ = hooks.Invoke("agent.state", nil, "retry", 1, 3)
		liveAfterRetry := strings.Join(inp.LiveLines(), "\n")
		if strings.Contains(liveAfterRetry, "ohne ende") {
			t.Fatalf("Retry muss Live-Preview bereinigen: %v", inp.LiveLines())
		}
		if !strings.Contains(stdout.String(), "\x1b[1A\r\x1b[J") {
			t.Fatalf("Retry muss bereits geflushte Scrollback-Zeile im TTY per EraseLines zurücknehmen: %q", stdout.String())
		}
		if !strings.Contains(stdout.String(), "Verbindung unterbrochen, neuer Versuch (1/3)") {
			t.Fatalf("Retry-Meldung fehlt: %q", stdout.String())
		}

		// Neuer Versuch mit vollständiger Markdown-Zeile + offener Tabelle in Live
		stdout.Reset()
		_, _ = hooks.Invoke("agent.stream", nil, "# Kopf\n| K | V |\n| - | - |\n| a | b |")
		prog.FlushStream()
		if !strings.Contains(stdout.String(), "\x1b[1;"+core.ColorSGR("highlight")+"mKopf\x1b[0m") {
			t.Fatalf("Abgeschlossene Markdown-Überschrift wurde nicht mit Mark 'md' geflusht: %q", stdout.String())
		}
		if strings.Contains(stdout.String(), "| a | b |") {
			t.Fatalf("Offene Tabelle durfte noch nicht in Scrollback geflusht werden: %q", stdout.String())
		}
		liveTable := strings.Join(inp.LiveLines(), "\n")
		if !strings.Contains(liveTable, "K") || !strings.Contains(liveTable, "a") {
			t.Fatalf("Offene Tabelle fehlt in Live: %v", inp.LiveLines())
		}

		// agent.say flusht Rest und leert Markdown aus Live
		_, _ = hooks.Invoke("agent.say", nil, "# Kopf\n| K | V |\n| - | - |\n| a | b |")
		if !strings.Contains(stdout.String(), "━━") || !strings.Contains(stdout.String(), "a") {
			t.Fatalf("agent.say muss offene Tabelle über Mark 'md' in Scrollback flushen: %q", stdout.String())
		}
		return nil, nil
	}, "turn")
	if err != nil {
		t.Fatal(err)
	}

	// 3. Hintergrund-Ticker (100ms-Taktung, hier TickInterval=20ms) flusht ohne manuellen FlushStream-Aufruf
	stdout.Reset()
	_, err = hooks.Invoke("agent.work", func(_ *core.Call) (any, error) {
		_, _ = hooks.Invoke("agent.stream", nil, "Ticker-Zeile\nticker-rest")
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if strings.Contains(stdout.String(), "Ticker-Zeile") && strings.Contains(strings.Join(inp.LiveLines(), "\n"), "ticker-rest") {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if !strings.Contains(stdout.String(), "Ticker-Zeile") {
			t.Fatalf("Ticker-Goroutine hat abgeschlossene Zeile nicht automatisch geflusht: %q", stdout.String())
		}
		if !strings.Contains(strings.Join(inp.LiveLines(), "\n"), "ticker-rest") {
			t.Fatalf("Ticker-Goroutine hat angebrochene Zeile nicht in Live gehalten: %v", inp.LiveLines())
		}
		_, _ = hooks.Invoke("agent.say", nil, "Ticker-Zeile\nticker-rest")
		return nil, nil
	}, "turn")
	if err != nil {
		t.Fatal(err)
	}
}

func TestProgressTurnLineShineAndFinishOutcomes(t *testing.T) {
	cfg, hooks, cmds, ui, inp, stdout := setupProgressTestEnv(t, true)

	curNow := time.Date(2026, 5, 1, 14, 30, 0, 0, time.UTC)
	prog := NewProgressExtension(cfg, hooks, nil, nil, inp, ui)
	prog.Now = func() time.Time { return curNow }
	prog.TickInterval = time.Hour // manueller Flush für deterministische Zeitpunkte
	testutil.InitPlugin(prog.Plugin(), hooks, cmds)

	// 1. Während Ausführung: Thinking.../Writing.../Working..., Shine (bold highlight), Modell, Laufzeit, ↻, ↓/↑
	_, _ = hooks.Invoke("agent.work", func(_ *core.Call) (any, error) {
		_, _ = hooks.Invoke("llm.calling", nil, llm.Request{Model: "anthropic/claude-3.5-sonnet"})
		curNow = curNow.Add(5 * time.Second)
		thinkLine := prog.Line(curNow)
		if !strings.Contains(thinkLine, core.ColorSGR("highlight")) || !strings.Contains(thinkLine, "claude-3.5-sonnet") || !strings.Contains(thinkLine, "5s") || !strings.Contains(thinkLine, "↻ 1") {
			t.Fatalf("Thinking-Statuszeile unerwartet: %q", thinkLine)
		}
		for _, ch := range "Thinking..." {
			if !strings.ContainsRune(thinkLine, ch) {
				t.Fatalf("Thinking-Statuszeile fehlt Zeichen %q: %q", ch, thinkLine)
			}
		}

		_, _ = hooks.Invoke("agent.stream", nil, "hi")
		writeLine := prog.Line(curNow)
		for _, ch := range "Writing..." {
			if !strings.ContainsRune(writeLine, ch) {
				t.Fatalf("Writing-Statuszeile fehlt Zeichen %q: %q", ch, writeLine)
			}
		}

		_, _ = hooks.Invoke("agent.count", nil, llm.Usage{PromptTokens: 1500, CompletionTokens: 42})
		_, _ = hooks.Invoke("agent.state", nil, "tools")
		workLine := prog.Line(curNow)
		if !strings.Contains(workLine, "↓1.5K ↑42") {
			t.Fatalf("Tokens via core.Number fehlen in Turn-Zeile: %q", workLine)
		}
		for _, ch := range "Working..." {
			if !strings.ContainsRune(workLine, ch) {
				t.Fatalf("Working-Statuszeile fehlt Zeichen %q: %q", ch, workLine)
			}
		}
		return nil, nil
	}, "turn")

	// Done-Ausgang einmalig mit HH:MM im Scrollback
	doneOut := stdout.String()
	if strings.Count(doneOut, "✔ Done") != 1 || !strings.Contains(doneOut, "14:30") || !strings.Contains(doneOut, "↓1.5K ↑42") || !strings.Contains(doneOut, "\x1b["+core.ColorSGR("primary")+"m✔ Done\x1b[0m") {
		t.Fatalf("Done-Scrollback unerwartet: %q", doneOut)
	}

	// 2. Interrupted, Failed, Paused prüfen
	stdout.Reset()
	_, _ = hooks.Invoke("agent.work", func(_ *core.Call) (any, error) {
		return nil, context.Canceled
	}, "turn")
	if !strings.Contains(stdout.String(), "\x1b["+core.ColorSGR("primary")+"m■ Interrupted\x1b[0m") {
		t.Fatalf("Interrupted-Ausgang fehlt: %q", stdout.String())
	}

	stdout.Reset()
	_, _ = hooks.Invoke("agent.work", func(_ *core.Call) (any, error) {
		return nil, errors.New("boom")
	}, "turn")
	if !strings.Contains(stdout.String(), "\x1b["+core.ColorSGR("error")+"m▲ Failed\x1b[0m") {
		t.Fatalf("Failed-Ausgang (error) fehlt: %q", stdout.String())
	}

	stdout.Reset()
	_, _ = hooks.Invoke("agent.work", func(_ *core.Call) (any, error) {
		return nil, core.ErrPaused
	}, "turn")
	if !strings.Contains(stdout.String(), "\x1b["+core.ColorSGR("primary")+"m‖ Paused\x1b[0m") {
		t.Fatalf("Paused-Ausgang fehlt: %q", stdout.String())
	}
}

func TestProgressStepRowGlowTintSlowGroupsAndCancelCleanup(t *testing.T) {
	cfg, hooks, cmds, ui, inp, stdout := setupProgressTestEnv(t, true)
	t.Setenv("COLUMNS", "40")

	curNow := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	prog := NewProgressExtension(cfg, hooks, nil, nil, inp, ui)
	prog.Now = func() time.Time { return curNow }
	prog.TickInterval = time.Hour
	testutil.InitPlugin(prog.Plugin(), hooks, cmds)

	// 1. Glow im 1.6s-Takt und Endfarben
	g0 := prog.GlowHex(0)
	gPeak := prog.GlowHex(800 * time.Millisecond)
	gCycle := prog.GlowHex(1600 * time.Millisecond)
	if !strings.Contains(g0, core.ColorSGR("blue")) || g0 == gPeak || g0 != gCycle {
		t.Fatalf("GlowHex 1.6s-Zyklus unerwartet: t0=%q peak=%q cycle=%q", g0, gPeak, gCycle)
	}

	stepTerm := &tools.Step{Tool: "terminal", Title: "git status --short --branch --verbose --extra-long-argument"}
	rowRun := prog.Row(stepTerm, true, 2*time.Second, "", 36)
	if !strings.Contains(rowRun, core.ColorSGR("blue")) || !strings.Contains(rowRun, "…") || termtext.Cells(rowRun) > 36 {
		t.Fatalf("Laufende Step-Row unerwartet (Cells=%d): %q", termtext.Cells(rowRun), rowRun)
	}
	// progress.tint nutzt terminal.Highlight (blue für Kommando, purple für Option)
	if !strings.Contains(rowRun, core.ColorSGR("purple")) {
		t.Fatalf("progress.tint hat terminal.Highlight (purple für Option) nicht angewendet: %q", rowRun)
	}

	// Abgeschlossener Step: success / error / highlight (OK==nil), Dauer ab SLOW=10s
	stepSlow := &tools.Step{Tool: "terminal", Title: "sleep 12", OK: new(true)}
	rowSlow := prog.Row(stepSlow, false, 12*time.Second, "", 40)
	if !strings.Contains(rowSlow, "\x1b["+core.ColorSGR("success")+"m⬢\x1b[0m") || !strings.Contains(rowSlow, "12s") {
		t.Fatalf("Langsamer Erfolgs-Step unerwartet: %q", rowSlow)
	}

	stepNil := &tools.Step{Tool: "terminal", Title: "bg task", OK: nil}
	rowNil := prog.Row(stepNil, false, 3*time.Second, "", 40)
	if !strings.Contains(rowNil, "\x1b["+core.ColorSGR("highlight")+"m⬢\x1b[0m") || strings.Contains(rowNil, "3s") {
		t.Fatalf("OK==nil Step unter SLOW=10s unerwartet: %q", rowNil)
	}

	// 2. GroupBracket(index, count): muted Klammern mit führendem Backspace
	brackets := []string{prog.GroupBracket(0, 3), prog.GroupBracket(1, 3), prog.GroupBracket(2, 3)}
	if len(brackets) != 3 ||
		!strings.HasPrefix(brackets[0], "\b\x1b["+core.ColorSGR("muted")+"m┌") ||
		!strings.HasPrefix(brackets[1], "\b\x1b["+core.ColorSGR("muted")+"m│") ||
		!strings.HasPrefix(brackets[2], "\b\x1b["+core.ColorSGR("muted")+"m└") {
		t.Fatalf("Group(3) Klammern unerwartet: %#v", brackets)
	}

	// 3. Laufende Steps werden bei Turn-Abbruch sauber abgeschlossen
	stdout.Reset()
	openStep := &tools.Step{Tool: "terminal", Title: "long-cmd"}
	_, _ = hooks.Invoke("agent.work", func(_ *core.Call) (any, error) {
		_, _ = hooks.Invoke("tools.group", nil, 2)
		_, _ = hooks.Invoke("tools.start", nil, openStep, tools.Tool{Name: "terminal"}, map[string]any{"command": "long-cmd"})
		s2 := &tools.Step{Tool: "terminal", Title: "other-cmd"}
		_, _ = hooks.Invoke("tools.start", nil, s2, tools.Tool{Name: "terminal"}, map[string]any{"command": "other-cmd"})
		curNow = curNow.Add(11 * time.Second)
		return nil, context.Canceled
	}, "turn")

	out := stdout.String()
	if !strings.Contains(out, "long-cmd") || !strings.Contains(out, "other-cmd") || !strings.Contains(out, "■ Interrupted") {
		t.Fatalf("Laufende Steps wurden bei Turn-Abbruch nicht sauber abgeschlossen:\n%s", out)
	}
	if !strings.Contains(out, "┌") || !strings.Contains(out, "└") {
		t.Fatalf("Gruppenklammern fehlen bei Turn-Abbruch:\n%s", out)
	}
}

func TestProgressVerbosityModesDialogAndImmediateEffect(t *testing.T) {
	cfg, hooks, cmds, ui, inp, stdout := setupProgressTestEnv(t, true)

	curNow := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	prog := NewProgressExtension(cfg, hooks, nil, nil, inp, ui)
	prog.Now = func() time.Time { return curNow }
	prog.TickInterval = time.Hour
	testutil.InitPlugin(prog.Plugin(), hooks, cmds)

	// 1. /verbosity ohne Args im TTY öffnet Dialog und speichert Auswahl
	hooks.After("input.asking", 0, func(c *core.Call) error {
		c.Result = true
		return nil
	})
	hooks.Before("input.run", 0, func(c *core.Call) error {
		box := c.Args[0].(*Box)
		if box.Label != "Verbosity" || len(box.Choices) != 4 {
			t.Fatalf("Verbosity-Dialog unerwartet: %#v", box)
		}
		c.SetResult("compact")
		return nil
	})
	if code, err := cmds.Run(context.Background(), "/verbose"); err != nil || code != 0 {
		t.Fatalf("/verbose Dialog Fehler (%d, %v)", code, err)
	}
	if got, _ := cfg.Get("verbosity"); got != "compact" {
		t.Fatalf("verbosity in Config = %v, erwartet \"compact\"", got)
	}

	// 2. compact-Modus: "⬢ ⬢13s ⬢─⬢15s─⬢"
	stdout.Reset()
	_, _ = hooks.Invoke("agent.work", func(_ *core.Call) (any, error) {
		runStep := func(title string, dur time.Duration) {
			st := &tools.Step{Tool: "terminal", Title: title}
			_, _ = hooks.Invoke("tools.start", nil, st, tools.Tool{Name: "terminal"}, nil)
			curNow = curNow.Add(dur)
			st.Duration = dur
			st.OK = new(true)
			_, _ = hooks.Invoke("tools.finish", nil, st, &tools.Result{OK: st.OK}, tools.Tool{Name: "terminal"}, nil)
		}
		runStep("fast", 2*time.Second)
		runStep("slow1", 13*time.Second)

		_, _ = hooks.Invoke("tools.group", nil, 3)
		g1 := &tools.Step{Tool: "terminal", Title: "g1"}
		g2 := &tools.Step{Tool: "terminal", Title: "g2"}
		g3 := &tools.Step{Tool: "terminal", Title: "g3"}
		_, _ = hooks.Invoke("tools.start", nil, g1, tools.Tool{Name: "terminal"}, nil)
		_, _ = hooks.Invoke("tools.start", nil, g2, tools.Tool{Name: "terminal"}, nil)
		_, _ = hooks.Invoke("tools.start", nil, g3, tools.Tool{Name: "terminal"}, nil)
		g1.Duration, g1.OK = 2*time.Second, new(true)
		g2.Duration, g2.OK = 15*time.Second, new(true)
		g3.Duration, g3.OK = 3*time.Second, new(true)
		_, _ = hooks.Invoke("tools.finish", nil, g1, &tools.Result{OK: g1.OK}, tools.Tool{Name: "terminal"}, nil)
		_, _ = hooks.Invoke("tools.finish", nil, g2, &tools.Result{OK: g2.OK}, tools.Tool{Name: "terminal"}, nil)
		_, _ = hooks.Invoke("tools.finish", nil, g3, &tools.Result{OK: g3.OK}, tools.Tool{Name: "terminal"}, nil)
		return nil, nil
	}, "turn")

	compactOut := termtext.SanitizeTerminalText(stdout.String())
	if !strings.Contains(compactOut, "⬢ ⬢13s ⬢─⬢15s─⬢") {
		t.Fatalf("compact-Ausgabe = %q, erwartet %q", compactOut, "⬢ ⬢13s ⬢─⬢15s─⬢")
	}

	// 3. minimal-Modus: keine Steps, nur Turn-Zeile
	if code, err := cmds.Run(context.Background(), "/verbosity minimal"); err != nil || code != 0 {
		t.Fatalf("/verbosity minimal Fehler (%d, %v)", code, err)
	}
	stdout.Reset()
	_, _ = hooks.Invoke("agent.work", func(_ *core.Call) (any, error) {
		st := &tools.Step{Tool: "terminal", Title: "hidden-step"}
		_, _ = hooks.Invoke("tools.start", nil, st, tools.Tool{Name: "terminal"}, nil)
		st.OK = new(true)
		_, _ = hooks.Invoke("tools.finish", nil, st, &tools.Result{OK: st.OK}, tools.Tool{Name: "terminal"}, nil)
		return nil, nil
	}, "turn")
	if strings.Contains(stdout.String(), "hidden-step") || strings.Contains(stdout.String(), "⬢") {
		t.Fatalf("minimal-Modus darf keine Steps ausgeben: %q", stdout.String())
	}
	if !strings.Contains(stdout.String(), "✔ Done") {
		t.Fatalf("minimal-Modus muss Turn-Zeile ausgeben: %q", stdout.String())
	}

	// 4. preview-Modus: Row + erste PEEK=5 Output-Zeilen mit └ / … + sofortige Wirkung ab nächstem Tool-Call
	if PEEK != 5 {
		t.Fatalf("PEEK = %d, erwartet 5", PEEK)
	}
	if code, err := cmds.Run(context.Background(), "/verbosity default"); err != nil || code != 0 {
		t.Fatal(err)
	}
	stdout.Reset()
	_, _ = hooks.Invoke("agent.work", func(_ *core.Call) (any, error) {
		s1 := &tools.Step{Tool: "terminal", Title: "step-default"}
		_, _ = hooks.Invoke("tools.start", nil, s1, tools.Tool{Name: "terminal"}, nil)
		s1.OK = new(true)
		s1.Output = "soll-nicht-erscheinen"
		_, _ = hooks.Invoke("tools.finish", nil, s1, &tools.Result{Text: s1.Output, OK: s1.OK}, tools.Tool{Name: "terminal"}, nil)

		// Umschaltung auf preview wirkt ab dem nächsten Tool-Call
		if code, err := cmds.Run(context.Background(), "/verbosity preview"); err != nil || code != 0 {
			t.Fatal(err)
		}
		s2 := &tools.Step{Tool: "terminal", Title: "step-preview"}
		_, _ = hooks.Invoke("tools.start", nil, s2, tools.Tool{Name: "terminal"}, nil)
		s2.OK = new(true)
		s2.Output = "L1\nL2\nL3\nL4\nL5\nL6\nL7"
		_, _ = hooks.Invoke("tools.finish", nil, s2, &tools.Result{Text: s2.Output, OK: s2.OK}, tools.Tool{Name: "terminal"}, nil)
		return nil, nil
	}, "turn")

	prevOut := termtext.SanitizeTerminalText(stdout.String())
	if strings.Contains(prevOut, "soll-nicht-erscheinen") {
		t.Fatalf("default-Step durfte Output nicht vorschauen:\n%s", prevOut)
	}
	for _, want := range []string{"└ L1", "L5", "…"} {
		if !strings.Contains(prevOut, want) {
			t.Fatalf("preview-Ausgabe fehlt %q:\n%s", want, prevOut)
		}
	}
	if strings.Contains(prevOut, "L6") {
		t.Fatalf("preview darf nach PEEK=5 keine L6 zeigen:\n%s", prevOut)
	}
}

func TestProgressConcurrentTickerAndToolFinishNoRace(t *testing.T) {
	cfg, hooks, cmds, ui, inp, _ := setupProgressTestEnv(t, true)
	prog := NewProgressExtension(cfg, hooks, nil, nil, inp, ui)
	prog.TickInterval = 2 * time.Millisecond
	testutil.InitPlugin(prog.Plugin(), hooks, cmds)

	toolsReg := tools.NewRegistry(hooks)
	toolsReg.Register(tools.Tool{
		Name: "terminal",
		Run: func(_ context.Context, args map[string]any) (tools.Result, error) {
			time.Sleep(5 * time.Millisecond)
			cmd, _ := args["command"].(string)
			return tools.Result{Text: "ok:" + cmd, OK: new(true)}, nil
		},
	})

	_, err := hooks.Invoke("agent.work", func(_ *core.Call) (any, error) {
		var wg sync.WaitGroup
		for i := range 6 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				res := toolsReg.Run(context.Background(), llm.ToolCall{
					ID:   "c",
					Type: "function",
					Function: llm.ToolCallFunction{
						Name:      "terminal",
						Arguments: `{"command":"echo test"}`,
					},
				})
				if res.OK == nil || !*res.OK {
					t.Errorf("Tool #%d fehlgeschlagen: %#v", idx, res)
				}
			}(i)
		}
		wg.Wait()
		return nil, nil
	}, "turn")
	if err != nil {
		t.Fatal(err)
	}
}

func simulateProgressTerminal(raw string) (lines []string, cursorRow, cursorCol int) {
	var rows [][]rune
	ensureRow := func(r int) {
		for len(rows) <= r {
			rows = append(rows, nil)
		}
	}
	row, col := 0, 0
	for i := 0; i < len(raw); {
		if raw[i] == 0x1b && i+1 < len(raw) && raw[i+1] == '[' {
			j := i + 2
			for j < len(raw) && raw[j] >= 0x30 && raw[j] <= 0x3f {
				j++
			}
			for j < len(raw) && raw[j] >= 0x20 && raw[j] <= 0x2f {
				j++
			}
			if j < len(raw) && raw[j] >= 0x40 && raw[j] <= 0x7e {
				paramStr := raw[i+2 : j]
				final := raw[j]
				i = j + 1
				switch final {
				case 'A':
					n := 1
					if parsed, err := strconv.Atoi(paramStr); err == nil && parsed > 0 {
						n = parsed
					}
					row -= n
					if row < 0 {
						row = 0
					}
				case 'K':
					ensureRow(row)
					if col < len(rows[row]) {
						rows[row] = rows[row][:col]
					}
				case 'J':
					ensureRow(row)
					if col < len(rows[row]) {
						rows[row] = rows[row][:col]
					}
					if row+1 < len(rows) {
						rows = rows[:row+1]
					}
				}
				continue
			}
		}
		if raw[i] == '\r' {
			col = 0
			i++
			continue
		}
		if raw[i] == '\n' {
			row++
			col = 0
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(raw[i:])
		i += size
		if r < 0x20 {
			continue
		}
		ensureRow(row)
		for len(rows[row]) < col {
			rows[row] = append(rows[row], ' ')
		}
		if col < len(rows[row]) {
			rows[row][col] = r
		} else {
			rows[row] = append(rows[row], r)
		}
		col++
	}
	lines = make([]string, len(rows))
	for idx, r := range rows {
		lines[idx] = string(r)
	}
	return lines, row, col
}

type progressRetryOrderSpy struct {
	dst                io.Writer
	inp                *InputExtension
	sawErase           bool
	liveLenDuringErase int
}

func (s *progressRetryOrderSpy) Write(p []byte) (int, error) {
	if !s.sawErase && strings.Contains(string(p), "\x1b[2A\r\x1b[J") {
		s.sawErase = true
		s.liveLenDuringErase = len(s.inp.LiveLines())
	}
	return s.dst.Write(p)
}

func TestProgressRetryClearsLiveBoxBeforeEraseLinesAndPreservesCursorPosition(t *testing.T) {
	cfg, hooks, cmds, ui, inp, stdout := setupProgressTestEnv(t, true)
	md := NewMarkdownExtension(hooks, ui)
	testutil.InitPlugin(md.Plugin(), hooks, nil)

	spy := &progressRetryOrderSpy{dst: stdout, inp: inp}
	var scr *Screen
	ui.WrapWriters(func(_, err io.Writer) (io.Writer, io.Writer) {
		scr = newScreen(spy)
		scr.onLayout = func(text, mark string) string {
			return inp.LayoutMarked(text, mark, 80)
		}
		return scr, err
	})

	curNow := time.Date(2026, 5, 1, 15, 0, 0, 0, time.UTC)
	prog := NewProgressExtension(cfg, hooks, nil, nil, inp, ui)
	prog.Now = func() time.Time { return curNow }
	prog.TickInterval = time.Hour
	testutil.InitPlugin(prog.Plugin(), hooks, cmds)

	// Vorherige Scrollback-Zeile darf beim Retry nicht überschrieben werden.
	ui.Write("Vorherige Zeile\n", core.WriteOptions{})

	_, err := hooks.Invoke("agent.work", func(_ *core.Call) (any, error) {
		_, _ = hooks.Invoke("agent.stream", nil, "# Abgebrochener Kopf\nAbgebrochene Zeile 2\nOffener Rest")
		prog.FlushStream()

		liveBeforeRetry := inp.LiveLines()
		if len(liveBeforeRetry) != 2 {
			t.Fatalf("Erwartete 2 Live-Zeilen vor Retry, bekam %d: %#v", len(liveBeforeRetry), liveBeforeRetry)
		}
		// Live-Box real auf den Screen zeichnen, sodass der Cursor am Ende der Box steht.
		scr.Draw(liveBeforeRetry, false)
		if scr.DrawnLines() != 2 {
			t.Fatalf("scr.DrawnLines() = %d, erwartet 2", scr.DrawnLines())
		}

		beforeRetry := stdout.Len()
		_, _ = hooks.Invoke("agent.state", nil, "retry", 1, 3)

		if !spy.sawErase {
			t.Fatalf("EraseLines(2) wurde beim Retry nicht aufgerufen: %q", stdout.String()[beforeRetry:])
		}
		if spy.liveLenDuringErase != 0 {
			t.Fatalf("Live-Box war beim EraseLines-Aufruf nicht geleert (len=%d)", spy.liveLenDuringErase)
		}
		if scr.DrawnLines() != 0 {
			t.Fatalf("scr.DrawnLines() nach Retry = %d, erwartet 0", scr.DrawnLines())
		}

		retrySlice := stdout.String()[beforeRetry:]
		boxClearIdx := strings.Index(retrySlice, "\r\x1b[1A\x1b[J")
		eraseIdx := strings.Index(retrySlice, "\x1b[2A\r\x1b[J")
		warnIdx := strings.Index(retrySlice, "Verbindung unterbrochen, neuer Versuch (1/3)")
		if boxClearIdx < 0 || eraseIdx < 0 || warnIdx < 0 || !(boxClearIdx < eraseIdx && eraseIdx < warnIdx) {
			t.Fatalf("Reihenfolge im Retry-Pfad fehlerhaft (boxClear=%d, erase=%d, warn=%d): %q", boxClearIdx, eraseIdx, warnIdx, retrySlice)
		}

		linesAfterRetry, curRow, curCol := simulateProgressTerminal(stdout.String())
		if curRow != 2 || curCol != 0 {
			t.Fatalf("Cursor nach Retry = (%d, %d), erwartet (2, 0); Zeilen=%#v", curRow, curCol, linesAfterRetry)
		}
		if len(linesAfterRetry) != 2 || linesAfterRetry[0] != "Vorherige Zeile" || linesAfterRetry[1] != "Verbindung unterbrochen, neuer Versuch (1/3)" {
			t.Fatalf("Terminal-Inhalt nach Retry unerwartet: %#v", linesAfterRetry)
		}

		liveAfterRetry := inp.LiveLines()
		if len(liveAfterRetry) != 1 || !strings.Contains(termtext.SanitizeTerminalText(liveAfterRetry[0]), "Thinking...") {
			t.Fatalf("Live-Statuszeile nach Retry unerwartet: %#v", liveAfterRetry)
		}

		// Aktualisierte Live-Box wird sauber ab Zeile 2 gezeichnet und beim neuen Stream korrekt ersetzt.
		scr.Draw(liveAfterRetry, false)
		linesWithLive, liveRow, liveCol := simulateProgressTerminal(stdout.String())
		if liveRow != 2 || liveCol != 0 || len(linesWithLive) != 3 || !strings.Contains(linesWithLive[2], "Thinking...") {
			t.Fatalf("Live-Box nach Retry fehlerhaft (cursor=(%d,%d)): %#v", liveRow, liveCol, linesWithLive)
		}

		_, _ = hooks.Invoke("agent.stream", nil, "Neue Antwort\n")
		prog.FlushStream()
		_, _ = hooks.Invoke("agent.say", nil, "Neue Antwort\n")

		finalLines, finalRow, finalCol := simulateProgressTerminal(stdout.String())
		if finalRow != 3 || finalCol != 0 {
			t.Fatalf("Cursor nach neuer Antwort = (%d, %d), erwartet (3, 0); Zeilen=%#v", finalRow, finalCol, finalLines)
		}
		if len(finalLines) != 3 || finalLines[0] != "Vorherige Zeile" || finalLines[1] != "Verbindung unterbrochen, neuer Versuch (1/3)" || finalLines[2] != "Neue Antwort" {
			t.Fatalf("Finaler Terminal-Inhalt nach Retry unerwartet: %#v", finalLines)
		}
		return nil, nil
	}, "turn")
	if err != nil {
		t.Fatal(err)
	}
}

func TestProgressWriteScrollbackWithoutScreenDoesNotEmitAPCMarks(t *testing.T) {
	cfg, hooks, cmds, ui, inp, stdout := setupProgressTestEnv(t, true)
	ui.SetMarked(true)

	prog := NewProgressExtension(cfg, hooks, nil, nil, inp, ui)
	prog.TickInterval = time.Hour
	testutil.InitPlugin(prog.Plugin(), hooks, cmds)

	_, err := hooks.Invoke("agent.work", func(_ *core.Call) (any, error) {
		_, _ = hooks.Invoke("agent.stream", nil, "Zeile 1\nZeile 2\n")
		prog.FlushStream()
		if strings.Contains(stdout.String(), "\x1b_") {
			t.Fatalf("Ohne Screen mit onLayout dürfen keine rohen APC-Marks emittiert werden: %q", stdout.String())
		}
		if !strings.Contains(stdout.String(), "Zeile 1\nZeile 2\n") {
			t.Fatalf("Klartext-Fallback im TTY ohne Screen fehlt: %q", stdout.String())
		}
		_, _ = hooks.Invoke("agent.state", nil, "retry", 1, 3)
		if !strings.Contains(stdout.String(), "\x1b[2A\r\x1b[J") {
			t.Fatalf("Retry-EraseLines muss exakt 2 Zeilen zurücknehmen: %q", stdout.String())
		}
		return nil, nil
	}, "turn")
	if err != nil {
		t.Fatal(err)
	}
}

func TestProgressPanicInBeforeHookDoesNotLeakWorkDepth(t *testing.T) {
	cfg, hooks, cmds, ui, inp, stdout := setupProgressTestEnv(t, true)
	prog := NewProgressExtension(cfg, hooks, nil, nil, inp, ui)
	prog.TickInterval = 5 * time.Millisecond
	testutil.InitPlugin(prog.Plugin(), hooks, cmds)

	// 1. Panic in einem Before("progress.begin")-Hook innerhalb von onWorkBegin
	panicBegin := true
	hooks.Before("progress.begin", 0, func(_ *core.Call) error {
		if panicBegin {
			panic("kaputter progress.begin hook")
		}
		return nil
	})
	var recBegin any
	func() {
		defer func() { recBegin = recover() }()
		_, _ = hooks.Invoke("agent.work", func(_ *core.Call) (any, error) {
			return nil, nil
		}, "turn")
	}()
	if recBegin == nil {
		t.Fatal("Erwartete Panic aus progress.begin")
	}
	prog.mu.Lock()
	depthAfterBegin := prog.workDepth
	activeAfterBegin := prog.turnActive
	prog.mu.Unlock()
	if depthAfterBegin != 0 || activeAfterBegin {
		t.Fatalf("workDepth/turnActive nach Panic in progress.begin = (%d, %v), erwartet (0, false)", depthAfterBegin, activeAfterBegin)
	}
	panicBegin = false

	// 2. Panic in einem Before("agent.work")-Hook nach onWorkBegin
	panicWorkBefore := true
	hooks.Before("agent.work", 0, func(_ *core.Call) error {
		if panicWorkBefore {
			panic("kaputter agent.work before hook")
		}
		return nil
	})
	var recWork any
	func() {
		defer func() { recWork = recover() }()
		_, _ = hooks.Invoke("agent.work", func(_ *core.Call) (any, error) {
			return nil, nil
		}, "turn")
	}()
	if recWork == nil {
		t.Fatal("Erwartete Panic aus Before(agent.work)")
	}
	prog.mu.Lock()
	depthAfterWork := prog.workDepth
	activeAfterWork := prog.turnActive
	tickDoneAfterWork := prog.tickDone
	prog.mu.Unlock()
	if depthAfterWork != 0 || activeAfterWork || tickDoneAfterWork != nil {
		t.Fatalf("Zustand nach Panic in Before(agent.work) nicht bereinigt: depth=%d active=%v tickDone=%v", depthAfterWork, activeAfterWork, tickDoneAfterWork != nil)
	}
	panicWorkBefore = false

	// 3. Nachfolgender Turn funktioniert wieder vollständig
	stdout.Reset()
	_, err := hooks.Invoke("agent.work", func(_ *core.Call) (any, error) {
		return nil, nil
	}, "turn")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "✔ Done") {
		t.Fatalf("Nachfolgender Turn nach Hook-Panic hat keine FinishLine geschrieben: %q", stdout.String())
	}
}

func TestProgressRowsHookInvokedAndSanitized(t *testing.T) {
	cfg, hooks, cmds, ui, inp, _ := setupProgressTestEnv(t, true)
	curNow := time.Date(2026, 5, 1, 15, 0, 20, 0, time.UTC)
	prog := NewProgressExtension(cfg, hooks, nil, nil, inp, ui)
	prog.Now = func() time.Time { return curNow }
	prog.TickInterval = time.Hour
	testutil.InitPlugin(prog.Plugin(), hooks, cmds)

	var seenWidth int
	var seenNow time.Time
	hooks.After("progress.rows", 0, func(call *core.Call) error {
		if len(call.Args) >= 3 {
			if rows, ok := call.Args[0].(*[]string); ok && rows != nil {
				*rows = append(*rows,
					"\x1b[2m└ Tip: nutze /goal\x1b[0m\x1b[2J\x1b]0;evil\x07\x1b_apc\x1b\\\xc2\x9b31m\x07",
					"\x1b[2J\x07",
				)
			}
			if tm, ok := call.Args[1].(time.Time); ok {
				seenNow = tm
			}
			if w, ok := call.Args[2].(int); ok {
				seenWidth = w
			}
		}
		return nil
	})

	var live []string
	if _, err := hooks.Invoke("agent.work", func(_ *core.Call) (any, error) {
		prog.updateLive("")
		live = inp.LiveLines()
		return nil, nil
	}, "turn"); err != nil {
		t.Fatal(err)
	}

	if !seenNow.Equal(curNow) || seenWidth <= 0 {
		t.Fatalf("progress.rows Argumente unerwartet: now=%v width=%d", seenNow, seenWidth)
	}
	joined := strings.Join(live, "\n")
	if !strings.Contains(joined, "\x1b[2m└ Tip: nutze /goal\x1b[0m") {
		t.Fatalf("Sicheres SGR + Tip-Text fehlt in Live-Zeilen: %#v", live)
	}
	for _, forbidden := range []string{"\x1b[2J", "\x1b]0;", "\x1b_apc", "\xc2\x9b", "\x07"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("Unsichere Steuersequenz %q wurde nicht aus progress.rows entfernt: %q", forbidden, joined)
		}
	}
}

func TestProgressLLMWaitingDisplaysCountdownAndClears(t *testing.T) {
	cfg, hooks, cmds, ui, inp, _ := setupProgressTestEnv(t, true)
	prog := NewProgressExtension(cfg, hooks, nil, nil, inp, ui)
	curNow := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	prog.Now = func() time.Time { return curNow }
	prog.TickInterval = time.Hour
	testutil.InitPlugin(prog.Plugin(), hooks, cmds)

	if _, err := hooks.Invoke("agent.work", func(_ *core.Call) (any, error) {
		if _, err := hooks.Invoke("llm.waiting", nil, 60*time.Second, &llm.HTTPError{StatusCode: 429}, 2); err != nil {
			return nil, err
		}
		line0 := stripTestANSI(prog.Line(curNow))
		if !strings.Contains(line0, "Waiting 1m00s (retry #2: HTTP 429)...") {
			t.Fatalf("Line(t0) = %q, erwartet Waiting-Countdown mit HTTP 429", line0)
		}
		line1 := stripTestANSI(prog.Line(curNow.Add(15 * time.Second)))
		if !strings.Contains(line1, "Waiting 45s (retry #2: HTTP 429)...") {
			t.Fatalf("Line(t+15s) = %q, erwartet Countdown auf 45s", line1)
		}
		if _, err := hooks.Invoke("llm.calling", nil, llm.Request{Model: "gemini-4-carbon"}); err != nil {
			return nil, err
		}
		line2 := stripTestANSI(prog.Line(curNow.Add(60 * time.Second)))
		if !strings.Contains(line2, "Thinking...") {
			t.Fatalf("Line nach llm.calling = %q, erwartet Thinking...", line2)
		}
		return nil, nil
	}, "turn"); err != nil {
		t.Fatal(err)
	}

	// Non-TTY schreibt kompakte Statusmeldung.
	cfg2, hooks2, _, nonTTYUI, _, nonTTYOut := setupProgressTestEnv(t, false)
	prog2 := NewProgressExtension(cfg2, hooks2, nil, nil, nil, nonTTYUI)
	prog2.Now = func() time.Time { return curNow }
	testutil.InitPlugin(prog2.Plugin(), hooks2, nil)
	if _, err := hooks2.Invoke("llm.waiting", nil, 30*time.Second, llm.ErrLocalTimeout, 1); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stripTestANSI(nonTTYOut.String()), "Warte 30s vor Retry #1 (Timeout)") {
		t.Fatalf("Non-TTY Ausgabe unerwartet: %q", nonTTYOut.String())
	}
}

func stripTestANSI(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			i, _, _ = termtext.SkipEscapeSequence(s, i)
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

// LiveLines liefert eine threadsichere Kopie der aktuellen Live-Zeilen.
func (i *InputExtension) LiveLines() []string {
	if i == nil {
		return nil
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if len(i.Live) == 0 {
		return nil
	}
	cp := make([]string, len(i.Live))
	copy(cp, i.Live)
	return cp
}
