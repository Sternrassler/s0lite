package session

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions/tui"
	"github.com/Sternrassler/s0lite/internal/llm"
)

func (s *SteerExtension) handleEnter(_ context.Context, box *tui.Box, _ tui.KeyEvent) bool {
	if !s.isPluginActive() || box == nil || !box.Session || !s.isTurnActive() {
		return false
	}
	trimmed := strings.TrimSpace(box.Text)
	if trimmed == "" || strings.HasPrefix(trimmed, "/") || s.hasOpenMenu(box) {
		return false
	}
	text := box.Text
	box.ClearInput()

	s.mu.Lock()
	inLLMWait := s.llmWaiting
	if inLLMWait {
		drained := append([]string(nil), s.waiting...)
		drained = append(drained, text)
		s.waiting = nil
		s.llmWaiting = false
		s.llmWaitAttempt = 0
		s.llmWaitReason = ""
		s.pauseRequested = false
		s.paused = false
		s.mu.Unlock()
		s.refresh()
		s.sendNow(strings.Join(drained, "\n\n"))
		return true
	}
	s.mu.Unlock()

	s.EnqueueWaiting(text)
	return true
}

func (s *SteerExtension) handleTab(_ context.Context, box *tui.Box, _ tui.KeyEvent) bool {
	if !s.isPluginActive() || box == nil || !box.Session || !s.isTurnActive() {
		return false
	}
	if s.hasOpenMenu(box) {
		return false
	}
	if strings.TrimSpace(box.Text) == "" {
		return false
	}
	text := box.Text
	box.ClearInput()
	s.EnqueueQueued(text)
	return true
}

func (s *SteerExtension) handleF2(_ context.Context, box *tui.Box, _ tui.KeyEvent) bool {
	if !s.isPluginActive() || box == nil || !box.Session {
		return false
	}
	s.mu.Lock()
	if len(s.waiting) == 0 {
		s.mu.Unlock()
		return false
	}
	drained := append([]string(nil), s.waiting...)
	s.waiting = nil
	s.pauseRequested = false
	s.paused = false
	s.mu.Unlock()
	s.refresh()

	s.sendNow(strings.Join(drained, "\n\n"))
	return true
}

func (s *SteerExtension) sendNow(combined string) {
	if !s.isTurnActive() {
		s.launchTurn(combined)
		return
	}

	bgCtx := s.ensureBgCtx()
	s.bgWG.Go(func() {
		s.cancelCurrentTurn()
		if err := s.waitTurnFinished(bgCtx); err != nil {
			return
		}
		err := s.runTurnSync(bgCtx, combined)
		s.reportBackgroundTurnErr(bgCtx, err)
	})
}

func (s *SteerExtension) drainQueueToBox(box *tui.Box, queue *[]string) bool {
	if !s.isPluginActive() || box == nil || !box.Session {
		return false
	}
	s.mu.Lock()
	if len(*queue) == 0 {
		s.mu.Unlock()
		return false
	}
	drained := append([]string(nil), (*queue)...)
	*queue = nil
	s.mu.Unlock()

	box.RecallLines(drained)
	s.refresh()
	return true
}

func (s *SteerExtension) handleF3(_ context.Context, box *tui.Box, _ tui.KeyEvent) bool {
	return s.drainQueueToBox(box, &s.waiting)
}

func (s *SteerExtension) handleF4(_ context.Context, box *tui.Box, _ tui.KeyEvent) bool {
	if !s.isPluginActive() || box == nil || !box.Session {
		return false
	}
	s.mu.Lock()
	if len(s.queued) == 0 {
		s.mu.Unlock()
		return false
	}
	s.waiting = append(s.waiting, s.queued...)
	s.queued = nil
	s.mu.Unlock()

	s.refresh()
	return true
}

func (s *SteerExtension) handleF5(_ context.Context, box *tui.Box, _ tui.KeyEvent) bool {
	return s.drainQueueToBox(box, &s.queued)
}

func (s *SteerExtension) handleF6(_ context.Context, box *tui.Box, _ tui.KeyEvent) bool {
	if !s.isPluginActive() || box == nil || !box.Session {
		return false
	}
	if s.isTurnActive() {
		s.mu.Lock()
		s.pauseRequested = !s.pauseRequested
		s.mu.Unlock()
		s.refresh()
		return true
	}
	if s.Paused() {
		return s.ResumePaused()
	}
	return false
}

func (s *SteerExtension) handleF7(_ context.Context, box *tui.Box, _ tui.KeyEvent) bool {
	if !s.isPluginActive() || box == nil || !box.Session {
		return false
	}
	return s.StopTurn()
}

func (s *SteerExtension) handleCtrlC(_ context.Context, box *tui.Box, _ tui.KeyEvent) bool {
	if !s.isPluginActive() || box == nil || !box.Session {
		return false
	}
	if box.Text != "" {
		return false
	}
	return s.StopTurn()
}

func (s *SteerExtension) handleEsc(ctx context.Context, box *tui.Box, _ tui.KeyEvent) bool {
	if !s.isPluginActive() || box == nil || !box.Session {
		return false
	}
	active := s.isTurnActive()
	paused := s.Paused()
	if !active && !paused {
		return false
	}

	dlg := tui.NewBox()
	dlg.Label = "Turn"
	dlg.KeysOnly = true
	if active {
		if s.PauseRequested() {
			dlg.Choices = []tui.Choice{
				{Value: "stop", Label: "Stop", Description: "Laufenden Turn sofort abbrechen"},
				{Value: "continue", Label: "Continue", Description: "Geplante Pause aufheben"},
			}
		} else {
			dlg.Choices = []tui.Choice{
				{Value: "stop", Label: "Stop", Description: "Laufenden Turn sofort abbrechen"},
				{Value: "pause", Label: "Pause", Description: "Turn nach Abschluss laufender Tools pausieren"},
			}
		}
	} else {
		dlg.Choices = []tui.Choice{
			{Value: "continue", Label: "Continue", Description: "Pausierten Turn fortsetzen"},
			{Value: "stop", Label: "Stop", Description: "Pause beenden"},
		}
	}

	selected, cancelled, err := tui.RunHookDialog(ctx, s.hooks(), s.ui(), dlg)
	if err != nil || cancelled {
		s.refresh()
		return true
	}
	switch selected {
	case "stop":
		if s.isTurnActive() {
			s.StopTurn()
		} else {
			s.mu.Lock()
			s.paused = false
			s.pauseRequested = false
			s.mu.Unlock()
			s.refresh()
		}
	case "pause":
		s.RequestPause()
	case "continue":
		if s.isTurnActive() {
			s.CancelPauseRequest()
		} else {
			s.ResumePaused()
		}
	}
	return true
}

func (s *SteerExtension) dispatchKey(ctx context.Context, box *tui.Box, key tui.KeyEvent) bool {
	switch strings.ToLower(strings.TrimSpace(key.Name)) {
	case "enter":
		return s.handleEnter(ctx, box, key)
	case "tab":
		return s.handleTab(ctx, box, key)
	case "f2":
		return s.handleF2(ctx, box, key)
	case "f3":
		return s.handleF3(ctx, box, key)
	case "f4":
		return s.handleF4(ctx, box, key)
	case "f5":
		return s.handleF5(ctx, box, key)
	case "f6":
		return s.handleF6(ctx, box, key)
	case "f7":
		return s.handleF7(ctx, box, key)
	case "ctrl+c":
		return s.handleCtrlC(ctx, box, key)
	case "esc":
		return s.handleEsc(ctx, box, key)
	default:
		return false
	}
}

func (s *SteerExtension) registerInputKeys() {
	if s == nil || s.Input == nil {
		return
	}
	s.Input.On("enter", s.handleEnter)
	s.Input.On("tab", s.handleTab)
	s.Input.On("f2", s.handleF2)
	s.Input.On("f3", s.handleF3)
	s.Input.On("f4", s.handleF4)
	s.Input.On("f5", s.handleF5)
	s.Input.On("f6", s.handleF6)
	s.Input.On("f7", s.handleF7)
	s.Input.On("ctrl+c", s.handleCtrlC)
	s.Input.On("esc", s.handleEsc)
}

func (s *SteerExtension) onInputKey(call *core.Call) error {
	if call == nil || s.Input != nil {
		return nil
	}
	if len(call.Args) < 2 {
		return nil
	}
	box, _ := call.Args[0].(*tui.Box)
	key, _ := call.Args[1].(tui.KeyEvent)
	if s.dispatchKey(call.Context, box, key) {
		call.SetResult(true)
	}
	return nil
}

func (s *SteerExtension) wrapAgentTurn(_ *core.Call, next func() error) error {
	s.mu.Lock()
	s.turnDepth++
	if s.turnDepth == 1 {
		s.turnDone = make(chan struct{})
		s.paused = false
		s.pauseRequested = false
	}
	s.mu.Unlock()
	s.refresh()

	err := next()

	var followUp string
	s.mu.Lock()
	if s.turnDepth > 0 {
		s.turnDepth--
	}
	if s.turnDepth == 0 {
		s.llmWaiting = false
		s.llmWaitAttempt = 0
		s.llmWaitReason = ""
		if s.turnDone != nil {
			close(s.turnDone)
			s.turnDone = nil
		}
		if errors.Is(err, core.ErrPaused) {
			s.paused = true
			s.pauseRequested = false
		} else {
			s.pauseRequested = false
			if err == nil && !s.paused && len(s.queued) > 0 {
				followUp = s.queued[0]
				s.queued = s.queued[1:]
			}
		}
	}
	s.mu.Unlock()
	s.refresh()

	if followUp != "" {
		s.launchTurn(followUp)
	}
	return err
}

func (s *SteerExtension) onAgentMorePause(call *core.Call) error {
	if call == nil || call.Err != nil {
		return nil
	}
	s.mu.Lock()
	shouldPause := s.pauseRequested
	if shouldPause {
		s.pauseRequested = false
		s.paused = true
	}
	s.mu.Unlock()
	if !shouldPause {
		return nil
	}
	if s.Agent != nil {
		s.Agent.State(call.Context, "paused")
	} else if hooks := s.hooks(); hooks != nil {
		_, _ = hooks.InvokeContext(call.Context, core.HookAgentState, nil, "paused")
	}
	s.refresh()
	return pausedTurnError{err: core.ErrPaused}
}

func (s *SteerExtension) onAgentMoreSteer(call *core.Call) error {
	if call == nil || call.Err != nil {
		return nil
	}
	s.mu.Lock()
	if len(s.waiting) == 0 {
		s.mu.Unlock()
		return nil
	}
	drained := append([]string(nil), s.waiting...)
	s.waiting = nil
	s.mu.Unlock()

	u := s.ui()
	for _, msg := range drained {
		if s.Store != nil {
			_ = s.Store.AddInput(msg)
			_ = s.Store.AppendScrollback("in", msg)
		}
		clean := core.SanitizeTerminalText(strings.TrimRight(msg, "\n"))
		u.Write("> "+clean+"\n", core.WriteOptions{Color: "highlight"})
	}

	combined := strings.Join(drained, "\n\n")
	formatted := s.formatSteerMessage(call.Context, combined)

	injectedToSink := false
	for _, arg := range call.Args {
		switch target := arg.(type) {
		case *[]string:
			if target != nil {
				*target = append(*target, formatted)
				injectedToSink = true
			}
		case func(string):
			if target != nil {
				target(formatted)
				injectedToSink = true
			}
		}
	}
	if !injectedToSink {
		switch res := call.Result.(type) {
		case []string:
			call.SetResult(append(res, formatted))
		case bool:
			call.SetResult(true)
		default:
			if !call.HasResult() {
				call.SetResult([]string{formatted})
			}
		}
	}
	s.refresh()
	return nil
}

func (s *SteerExtension) onLLMWaiting(call *core.Call) error {
	var (
		waitErr error
		attempt int
	)
	if call != nil {
		if len(call.Args) > 1 {
			waitErr, _ = call.Args[1].(error)
		}
		if len(call.Args) > 2 {
			attempt, _ = call.Args[2].(int)
		}
	}
	s.mu.Lock()
	s.llmWaiting = true
	s.llmWaitAttempt = attempt
	s.llmWaitReason = llm.FormatWaitReason(waitErr)
	s.mu.Unlock()
	s.refresh()
	return nil
}

func (s *SteerExtension) clearLLMWait(_ *core.Call) error {
	s.mu.Lock()
	wasWaiting := s.llmWaiting
	s.llmWaiting = false
	s.llmWaitAttempt = 0
	s.llmWaitReason = ""
	s.mu.Unlock()
	if wasWaiting {
		s.refresh()
	}
	return nil
}

func (s *SteerExtension) onInputNotes(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	dst, ok := call.Args[0].(*[]string)
	if !ok || dst == nil {
		return nil
	}

	s.mu.Lock()
	pauseReq := s.pauseRequested
	paused := s.paused
	llmWaiting := s.llmWaiting
	llmWaitAttempt := s.llmWaitAttempt
	llmWaitReason := s.llmWaitReason
	waiting := append([]string(nil), s.waiting...)
	queued := append([]string(nil), s.queued...)
	s.mu.Unlock()

	u := s.ui()
	if llmWaiting {
		label := "⏳ LLM-Retry-Pause (Enter sendet sofort · F7 Stop)"
		if llmWaitAttempt > 0 && llmWaitReason != "" {
			label = fmt.Sprintf("⏳ LLM-Retry #%d (%s) — Enter sendet sofort · F7 Stop", llmWaitAttempt, llmWaitReason)
		}
		*dst = append(*dst, u.Paint(label, "warning", false))
	}
	if pauseReq {
		*dst = append(*dst, u.Paint("‖ Pausing after current step… (F6 Resume)", "warning", false))
	} else if paused {
		*dst = append(*dst, u.Paint("‖ Paused (F6 Resume / /continue)", "warning", false))
	}

	if len(waiting) > 0 {
		*dst = append(*dst, u.Paint("Next (F2 Send now  F3 Edit)", "muted", false))
		for idx, msg := range waiting {
			branch := "├"
			if idx == len(waiting)-1 {
				branch = "└"
			}
			clean := core.SanitizeSingleLine(msg)
			*dst = append(*dst, u.Paint("  "+branch+" ", "muted", false)+clean)
		}
	}

	if len(queued) > 0 {
		*dst = append(*dst, u.Paint("Queued (F4 Move to next  F5 Edit)", "muted", false))
		for idx, msg := range queued {
			branch := "├"
			if idx == len(queued)-1 {
				branch = "└"
			}
			clean := core.SanitizeSingleLine(msg)
			*dst = append(*dst, u.Paint("  "+branch+" ", "muted", false)+clean)
		}
	}
	return nil
}

func (s *SteerExtension) onInputHints(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	box, ok := call.Args[0].(*tui.Box)
	if !ok || box == nil || !box.Session {
		return nil
	}

	active := s.isTurnActive()
	pauseReq := s.PauseRequested()
	paused := s.Paused()
	if !active && !paused {
		return nil
	}

	hints := core.CoerceStringSlice(call.Result)
	if active {
		pauseLabel := "F6 Pause"
		if pauseReq {
			pauseLabel = "F6 Resume"
		}
		hints = append(hints, "⇥ Queue  "+pauseLabel+"  F7 Stop")
	} else if paused {
		hints = append(hints, "F6 Resume")
	}
	call.SetResult(hints)
	return nil
}

func (s *SteerExtension) onChatEnd(_ *core.Call) error {
	s.mu.Lock()
	s.waiting = nil
	s.queued = nil
	s.pauseRequested = false
	s.paused = false
	s.llmWaiting = false
	s.llmWaitAttempt = 0
	s.llmWaitReason = ""
	s.mu.Unlock()
	s.refresh()
	return nil
}

func (s *SteerExtension) runPauseCommand(_ context.Context, _ string) (int, error) {
	if !s.isTurnActive() {
		return 1, errors.New("kein laufender Turn zum Pausieren")
	}
	s.RequestPause()
	s.ui().Write("Turn wird nach Abschluss laufender Tools pausiert\n", core.WriteOptions{Color: "muted"})
	return 0, nil
}

func (s *SteerExtension) runStopCommand(_ context.Context, _ string) (int, error) {
	if !s.isTurnActive() {
		return 1, errors.New("kein laufender Turn zum Abbrechen")
	}
	s.StopTurn()
	return 0, nil
}

func parseMessageCommandArgs(ctx context.Context, args string) (queue bool, text string) {
	if rawArgs, ok := core.CommandArgsFromContext(ctx); ok {
		if len(rawArgs) > 0 && rawArgs[0] == "--queue" {
			queue = true
			rawArgs = rawArgs[1:]
		}
		return queue, strings.TrimSpace(strings.Join(rawArgs, " "))
	}
	trimmed := strings.TrimSpace(args)
	if trimmed == "--queue" {
		return true, ""
	}
	if strings.HasPrefix(trimmed, "--queue ") || strings.HasPrefix(trimmed, "--queue\t") {
		return true, strings.TrimSpace(trimmed[len("--queue"):])
	}
	return false, trimmed
}

func (s *SteerExtension) runMessageCommand(ctx context.Context, args string) (int, error) {
	queue, text := parseMessageCommandArgs(ctx, args)
	if text == "" {
		return 1, errors.New("Verwendung: /message [--queue] <text>")
	}
	if !s.isLocal(ctx) {
		text = ExternalMessagePrefix + "\n" + text
	}
	if s.isTurnActive() {
		if queue {
			s.EnqueueQueued(text)
		} else {
			s.EnqueueWaiting(text)
		}
		return 0, nil
	}

	s.mu.Lock()
	s.paused = false
	s.pauseRequested = false
	s.mu.Unlock()

	if err := s.runTurnSync(ctx, text); err != nil {
		if errors.Is(err, core.ErrPaused) || core.IsTurnCanceled(err) {
			return 0, nil
		}
		return 1, err
	}
	return 0, nil
}

func (s *SteerExtension) pauseCommand() core.Command {
	return core.Command{
		Name:        "pause",
		Description: "Pausiert den laufenden Turn nach Abschluss laufender Tools",
		Run:         s.runPauseCommand,
	}
}

func (s *SteerExtension) stopCommand() core.Command {
	return core.Command{
		Name:        "stop",
		Description: "Bricht den laufenden Turn sofort ab",
		Run:         s.runStopCommand,
	}
}

func (s *SteerExtension) messageCommand() core.Command {
	return core.Command{
		Name:        "message",
		Description: "Sendet eine Nachricht (während laufendem Turn in waiting oder --queue in queued)",
		Options: map[string]string{
			"--queue": "Reiht die Nachricht in die Follow-up-Queue ein",
		},
		Run: s.runMessageCommand,
	}
}

// RegisterHooks registriert alle Hooks und Session-tui.Box-Tastenkürzel der SteerExtension.
func (s *SteerExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	s.registerInputKeys()
	hooks.Wrap(core.HookAgentTurn, -50, s.wrapAgentTurn)
	hooks.Before(core.HookAgentMore, -50, s.onAgentMorePause)
	hooks.Before(core.HookAgentMore, 0, s.onAgentMoreSteer)
	hooks.After(core.HookInputNotes, 0, s.onInputNotes)
	hooks.After(core.HookInputHints, 0, s.onInputHints)
	hooks.After(core.HookLLMWaiting, 0, s.onLLMWaiting)
	hooks.Before(core.HookLLMCalling, 0, s.clearLLMWait)
	hooks.After(core.HookAgentStream, 0, s.clearLLMWait)
	hooks.After(core.HookToolsStart, 0, s.clearLLMWait)
	hooks.After(core.HookChatEnd, 0, s.onChatEnd)
	hooks.Before(core.HookInputKey, 0, s.onInputKey)
}

// RegisterCommands registriert /pause, /stop und /message in cmds.
func (s *SteerExtension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(s.pauseCommand())
	cmds.Register(s.stopCommand())
	cmds.Register(s.messageCommand())
}

// Register registriert Hooks und Commands der SteerExtension.
func (s *SteerExtension) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	s.RegisterHooks(hooks)
	s.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte steer-Plugin für die PluginRegistry.
func (s *SteerExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "steer",
		Meta: core.PluginMeta{
			Description: "Turn-Steering, Warteschlangen, Pause/Stop, F2–F7/Esc sowie /pause, /stop, /message",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			s.registerInputKeys()
			reg.Wrap(core.HookAgentTurn, -50, s.wrapAgentTurn)
			reg.Before(core.HookAgentMore, -50, s.onAgentMorePause)
			reg.Before(core.HookAgentMore, 0, s.onAgentMoreSteer)
			reg.After(core.HookInputNotes, 0, s.onInputNotes)
			reg.After(core.HookInputHints, 0, s.onInputHints)
			reg.After(core.HookLLMWaiting, 0, s.onLLMWaiting)
			reg.Before(core.HookLLMCalling, 0, s.clearLLMWait)
			reg.After(core.HookAgentStream, 0, s.clearLLMWait)
			reg.After(core.HookToolsStart, 0, s.clearLLMWait)
			reg.After(core.HookChatEnd, 0, s.onChatEnd)
			reg.Before(core.HookInputKey, 0, s.onInputKey)
			reg.RegisterCommand(s.pauseCommand())
			reg.RegisterCommand(s.stopCommand())
			reg.RegisterCommand(s.messageCommand())
		},
	}
}
