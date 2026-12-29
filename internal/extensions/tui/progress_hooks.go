package tui

import (
	"context"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"slices"
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/tools"
)

func (p *ProgressExtension) onAgentState(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	state, _ := call.Args[0].(string)

	if state == "retry" {
		p.handleAgentRetryState(call.Args)
		return nil
	}

	p.mu.Lock()
	if p.skipped {
		p.mu.Unlock()
		return nil
	}
	switch state {
	case "thinking":
		p.turnState = "thinking"
		p.clearLLMWaitLocked()
		p.mu.Unlock()
		if core.ResolveUI(p.UI).TTY() {
			p.updateLive(p.pendingStreamText())
		}
		return nil

	case "tools", "working":
		p.turnState = "working"
		p.clearLLMWaitLocked()
		p.mu.Unlock()
		if core.ResolveUI(p.UI).TTY() {
			p.updateLive(p.pendingStreamText())
		}
		return nil

	case "paused":
		p.paused = true
		p.mu.Unlock()
		return nil

	case "":
		wasStreamed := p.streamedInRound
		endedNL := p.streamEndedNL
		p.streamedInRound = false
		p.streamEndedNL = false
		p.mu.Unlock()
		if !core.ResolveUI(p.UI).TTY() && wasStreamed && !endedNL {
			core.ResolveUI(p.UI).Write("\n", core.WriteOptions{})
		}
		return nil

	default:
		p.turnState = "working"
		p.clearLLMWaitLocked()
		p.mu.Unlock()
		if core.ResolveUI(p.UI).TTY() {
			p.updateLive(p.pendingStreamText())
		}
		return nil
	}
}

func (p *ProgressExtension) pendingStreamText() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.streamBuf.String()
}

// onAgentStream sammelt Stream-Chunks für TTY-Flush oder schreibt in Pipes direkt.
// Ist der Turn per Before("progress.begin") übersprungen (p.skipped == true),
// unterdrückt ProgressExtension bewusst jede Ausgabe, sodass ACP-/Pipe-Bridges (#13)
// die Stream-Verarbeitung exklusiv übernehmen können.
func (p *ProgressExtension) onAgentStream(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	chunk, _ := call.Args[0].(string)
	if chunk == "" {
		return nil
	}

	p.mu.Lock()
	if p.skipped {
		p.mu.Unlock()
		return nil
	}
	p.turnState = "writing"
	p.clearLLMWaitLocked()
	tty := core.ResolveUI(p.UI).TTY()
	if tty {
		normalized := strings.ReplaceAll(strings.ReplaceAll(chunk, "\r\n", "\n"), "\r", "\n")
		p.streamBuf.WriteString(normalized)
		p.streamedInRound = true
		p.streamEndedNL = strings.HasSuffix(normalized, "\n")
		p.mu.Unlock()
		return nil
	}
	if cleaned := termtext.SanitizeTerminalText(chunk); cleaned != "" {
		p.streamedInRound = true
		p.streamEndedNL = strings.HasSuffix(cleaned, "\n")
	}
	p.mu.Unlock()

	core.ResolveUI(p.UI).Write(chunk, core.WriteOptions{})
	return nil
}

func (p *ProgressExtension) onAgentCount(call *core.Call) error {
	usage, ok := llm.ExtractUsageFromCall(call)
	if !ok {
		return nil
	}
	p.mu.Lock()
	if !p.skipped {
		p.inTokens += usage.PromptTokens
		p.outTokens += usage.CompletionTokens
	}
	p.mu.Unlock()
	return nil
}

func (p *ProgressExtension) onLLMCalling(call *core.Call) error {
	var model string
	if call != nil && len(call.Args) > 0 {
		switch req := call.Args[0].(type) {
		case llm.Request:
			model = req.Model
		case *llm.Request:
			if req != nil {
				model = req.Model
			}
		}
	}
	p.mu.Lock()
	if p.skipped {
		p.mu.Unlock()
		return nil
	}
	p.requests++
	if strings.TrimSpace(model) != "" {
		p.modelName = strings.TrimSpace(model)
	}
	p.turnState = "thinking"
	p.clearLLMWaitLocked()
	tty := core.ResolveUI(p.UI).TTY()
	pending := p.streamBuf.String()
	p.mu.Unlock()

	if tty {
		p.updateLive(pending)
	}
	return nil
}

func (p *ProgressExtension) onLLMWaiting(call *core.Call) error {
	var (
		wait    time.Duration
		waitErr error
		attempt int
	)
	if call != nil {
		if len(call.Args) > 0 {
			wait, _ = call.Args[0].(time.Duration)
		}
		if len(call.Args) > 1 {
			waitErr, _ = call.Args[1].(error)
		}
		if len(call.Args) > 2 {
			attempt, _ = call.Args[2].(int)
		}
	}
	reason := llm.FormatWaitReason(waitErr)
	now := core.Now(p.Now)

	p.mu.Lock()
	if p.skipped {
		p.mu.Unlock()
		return nil
	}
	p.turnState = "waiting"
	p.waitUntil = now.Add(wait)
	p.waitAttempt = attempt
	p.waitReason = reason
	tty := core.ResolveUI(p.UI).TTY()
	pending := p.streamBuf.String()
	p.mu.Unlock()

	if tty {
		p.updateLive(pending)
		return nil
	}
	if attempt > 0 {
		core.ResolveUI(p.UI).Write(fmt.Sprintf("Warte %s vor Retry #%d (%s)...\n", core.FormatElapsed(wait), attempt, reason), core.WriteOptions{Color: "warning"})
	} else {
		core.ResolveUI(p.UI).Write(fmt.Sprintf("Warte %s vor Retry (%s)...\n", core.FormatElapsed(wait), reason), core.WriteOptions{Color: "warning"})
	}
	return nil
}

func (p *ProgressExtension) onAgentSay(call *core.Call) error {
	var text string
	if call != nil && len(call.Args) > 0 {
		text, _ = call.Args[0].(string)
	}

	p.writeMu.Lock()
	defer p.writeMu.Unlock()

	p.mu.Lock()
	if p.skipped {
		p.mu.Unlock()
		return nil
	}
	tty := core.ResolveUI(p.UI).TTY()
	wasStreamed := p.streamedInRound
	endedNL := p.streamEndedNL
	remaining := p.streamBuf.String()
	p.streamBuf.Reset()
	p.streamedInRound = false
	p.streamEndedNL = false
	p.flushedLinesInRound = 0

	// Falls noch eine offene kompakte Zeile von vorherigen Steps aussteht, zuerst ausgeben.
	var compactLine string
	if tty {
		for _, st := range p.steps[p.compactStartIdx:] {
			if st.verbosity == "compact" {
				compactLine = p.compactLineLocked(core.Now(p.Now), core.ResolveUI(p.UI).Columns())
				p.compactStartIdx = len(p.steps)
				break
			}
		}
	}
	p.mu.Unlock()

	if tty {
		p.flushSayTTY(compactLine, text, remaining, wasStreamed)
		return nil
	}

	if text != "" {
		if wasStreamed {
			if !endedNL && !strings.HasSuffix(text, "\n") {
				core.ResolveUI(p.UI).Write("\n", core.WriteOptions{})
			}
		} else {
			core.ResolveUI(p.UI).Write(strings.TrimRight(text, "\n")+"\n", core.WriteOptions{})
		}
	}
	return nil
}

func (p *ProgressExtension) onToolsGroup(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	count, ok := call.Args[0].(int)
	if !ok {
		return nil
	}
	p.mu.Lock()
	if !p.skipped {
		p.pendingGroupSize = count
		p.pendingGroupNext = 0
		p.groupSeq++
	}
	p.mu.Unlock()
	return nil
}

func (p *ProgressExtension) onToolsStart(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	step, ok := call.Args[0].(*tools.Step)
	if !ok || step == nil {
		return nil
	}
	if step.Tool == "terminal" && step.Title == step.Tool && len(call.Args) > 2 {
		if args, ok := call.Args[2].(map[string]any); ok {
			if cmd, ok := args["command"].(string); ok && strings.TrimSpace(cmd) != "" {
				step.Title = strings.Join(strings.Fields(cmd), " ")
			}
		}
	}

	verbosity := p.Verbosity()

	p.mu.Lock()
	if p.skipped {
		p.mu.Unlock()
		return nil
	}
	p.turnState = "working"
	groupIdx := 0
	groupSize := 1
	var groupID uint64
	if p.pendingGroupSize > 0 {
		groupIdx = p.pendingGroupNext
		groupSize = p.pendingGroupSize
		groupID = p.groupSeq
		p.pendingGroupNext++
		if p.pendingGroupNext >= p.pendingGroupSize {
			p.pendingGroupSize = 0
		}
	}
	entry := &progressStepEntry{
		step:      step,
		tool:      step.Tool,
		title:     step.Title,
		startedAt: core.Now(p.Now),
		groupIdx:  groupIdx,
		groupSize: groupSize,
		groupID:   groupID,
		verbosity: verbosity,
	}
	if p.stepByPtr == nil {
		p.stepByPtr = make(map[*tools.Step]*progressStepEntry)
	}
	p.steps = append(p.steps, entry)
	p.stepByPtr[step] = entry
	tty := core.ResolveUI(p.UI).TTY()
	pending := p.streamBuf.String()
	p.mu.Unlock()

	if tty {
		p.updateLive(pending)
	}
	return nil
}

func (p *ProgressExtension) onToolsFinish(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	step, ok := call.Args[0].(*tools.Step)
	if !ok || step == nil {
		return nil
	}

	now := core.Now(p.Now)
	width := core.ResolveUI(p.UI).Columns()
	if width <= 0 {
		width = 80
	}

	p.writeMu.Lock()
	defer p.writeMu.Unlock()

	p.mu.Lock()
	if p.skipped {
		p.mu.Unlock()
		return nil
	}
	entry := p.stepByPtr[step]
	if entry == nil {
		entry = &progressStepEntry{
			step:      step,
			tool:      step.Tool,
			title:     step.Title,
			startedAt: now,
			groupSize: 1,
			verbosity: p.Verbosity(),
		}
		p.steps = append(p.steps, entry)
		p.stepByPtr[step] = entry
	}
	entry.finished = true
	entry.tool = step.Tool
	entry.title = step.Title
	if step.Duration > 0 {
		entry.duration = step.Duration
	} else {
		entry.duration = now.Sub(entry.startedAt)
	}
	entry.ok = copyBoolPtr(step.OK)
	entry.output = step.Output

	tty := core.ResolveUI(p.UI).TTY()
	verbosity := entry.verbosity
	var snap *tools.Step
	var dur time.Duration
	var groupIdx, groupSize int
	var outText string
	if tty && (verbosity == "default" || verbosity == "preview") {
		snap = entry.stepSnapshot(nil)
		dur = entry.duration
		groupIdx = entry.groupIdx
		groupSize = entry.groupSize
		outText = entry.output
	}
	pending := p.streamBuf.String()
	p.mu.Unlock()

	if tty {
		if snap != nil {
			bracket := p.GroupBracket(groupIdx, groupSize)
			p.writeScrollbackLine(p.Row(snap, false, dur, bracket, width))
			if verbosity == "preview" && outText != "" {
				for _, pl := range formatStepPreviewLines(core.ResolveUI(p.UI), outText, groupIdx, groupSize, width) {
					p.writeScrollbackLine(pl)
				}
			}
		}
		p.updateLive(pending)
	}
	return nil
}

func (p *ProgressExtension) verbosityCommand() core.Command {
	return core.Command{
		Name:        "verbosity",
		Description: "Setzt oder wählt die Step-Anzeigestufe (minimal, compact, default, preview)",
		Aliases:     []string{"verbose"},
		Options: map[string]string{
			"minimal": "Nur Turn-Statuszeile ohne Steps",
			"compact": "Kompakte Symbolzeile pro Turn",
			"default": "Eine Zeile pro Step",
			"preview": "Step-Zeile plus bis zu 5 Ausgabezeilen",
		},
		Run: p.runVerbosityCommand,
	}
}

func (p *ProgressExtension) runVerbosityCommand(ctx context.Context, args string) (int, error) {
	cfg := core.ResolveConfig(p.Config, nil)
	if cfg == nil {
		return 1, errors.New("keine Konfiguration verfügbar")
	}
	ui := core.ResolveUI(p.UI)
	fields := core.CommandFieldArgs(ctx, args)

	if len(fields) == 0 {
		cur := p.Verbosity()
		if core.Asking(ctx, p.Hooks, ui) {
			opts := p.verbosityCommand().Options
			choices := make([]Choice, len(validVerbosityLevels))
			for i, lvl := range validVerbosityLevels {
				choices[i] = Choice{
					Value:       lvl,
					Label:       lvl,
					Description: opts[lvl],
					Current:     lvl == cur,
				}
			}
			box := NewBox()
			box.Label = "Verbosity"
			box.Choices = choices
			selected, cancelled, err := RunHookDialog(ctx, p.Hooks, ui, box)
			if err != nil {
				return 1, err
			}
			if cancelled || strings.TrimSpace(selected) == "" {
				return 0, nil
			}
			fields = []string{selected}
		} else {
			ui.Write(fmt.Sprintf("Verbosity: %s (Optionen: %s)\n", cur, strings.Join(validVerbosityLevels, ", ")), core.WriteOptions{})
			return 0, nil
		}
	}

	level := strings.ToLower(strings.TrimSpace(fields[0]))
	if !slices.Contains(validVerbosityLevels, level) {
		return 1, fmt.Errorf("ungültige Verbosity-Stufe %q (erlaubt: %s)", fields[0], strings.Join(validVerbosityLevels, ", "))
	}
	if err := cfg.Save(map[string]any{"verbosity": level}, true); err != nil {
		return 1, err
	}
	ui.Write(fmt.Sprintf("Verbosity: %s\n", level), core.WriteOptions{})
	return 0, nil
}

// Plugin liefert das gebündelte progress-Plugin für die PluginRegistry.
func (p *ProgressExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "progress",
		Meta: core.PluginMeta{
			Description: "Animierter Turn-/Step-Fortschritt, Streaming-Markdown-Flush und /verbosity",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.Wrap(core.HookAgentWork, 0, p.wrapWork)
			reg.After(core.HookAgentState, 0, p.onAgentState)
			reg.After(core.HookAgentStream, 0, p.onAgentStream)
			reg.After(core.HookAgentCount, 0, p.onAgentCount)
			reg.After(core.HookAgentSay, 0, p.onAgentSay)
			reg.Before(core.HookLLMCalling, 0, p.onLLMCalling)
			reg.After(core.HookLLMWaiting, 0, p.onLLMWaiting)
			reg.After(core.HookToolsGroup, 0, p.onToolsGroup)
			reg.After(core.HookToolsStart, 0, p.onToolsStart)
			reg.After(core.HookToolsFinish, 0, p.onToolsFinish)
			reg.RegisterCommand(p.verbosityCommand())
		},
	}
}

func (p *ProgressExtension) handleAgentRetryState(args []any) {
	var attempt, maxAttempts int
	if len(args) > 1 {
		attempt, _ = args[1].(int)
	}
	if len(args) > 2 {
		maxAttempts, _ = args[2].(int)
	}

	p.writeMu.Lock()
	defer p.writeMu.Unlock()

	p.mu.Lock()
	if p.skipped {
		p.mu.Unlock()
		return
	}
	wasStreamed := p.streamedInRound
	endedNL := p.streamEndedNL
	flushedLines := p.flushedLinesInRound
	p.streamBuf.Reset()
	p.streamedInRound = false
	p.streamEndedNL = false
	p.flushedLinesInRound = 0
	p.turnState = "thinking"
	p.clearLLMWaitLocked()
	p.mu.Unlock()

	tty := core.ResolveUI(p.UI).TTY()
	if tty {
		if p.Input != nil {
			p.Input.ClearLive()
		}
		if scr := p.activeScreen(); scr != nil {
			scr.Clear()
		}
		if flushedLines > 0 {
			// EraseLines nutzt relative Cursor-Bewegung (\x1b[NA); Zeilen, die bei sehr
			// langen Teilantworten bereits aus dem sichtbaren Terminal-Viewport gescrollt
			// sind, können bauartbedingt nicht rückwirkend gelöscht werden.
			core.ResolveUI(p.UI).EraseLines(flushedLines)
		}
	} else if wasStreamed && !endedNL {
		core.ResolveUI(p.UI).Write("\n", core.WriteOptions{})
	}
	if attempt > 0 && maxAttempts > 0 {
		core.ResolveUI(p.UI).Write(fmt.Sprintf("Verbindung unterbrochen, neuer Versuch (%d/%d)\n", attempt, maxAttempts), core.WriteOptions{Color: "warning"})
	} else {
		core.ResolveUI(p.UI).Write("Verbindung unterbrochen, neuer Versuch\n", core.WriteOptions{Color: "warning"})
	}
	if p.Input != nil && tty {
		p.updateLive("")
	}
}

func (p *ProgressExtension) flushSayTTY(compactLine, text, remaining string, wasStreamed bool) {
	if compactLine != "" {
		p.writeScrollbackLine(compactLine)
	}
	if wasStreamed {
		if remaining != "" {
			if !strings.HasSuffix(remaining, "\n") {
				remaining += "\n"
			}
			p.writeScrollbackText(remaining, true)
		}
	} else if text != "" {
		p.writeScrollbackText(strings.TrimRight(text, "\n")+"\n", true)
	}
	p.updateLive("")
}
