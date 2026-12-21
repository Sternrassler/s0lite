package voice

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
)

func (e *Extension) runLivePollLoop(
	liveCtx context.Context,
	sid uint64,
	rec Recorder,
	box *extensions.Box,
	prefix string,
	cfg Config,
) {
	pollDur := time.Duration(cfg.PollMs) * time.Millisecond
	lastText := ""

	for {
		tickCh, stopTick := e.newTimer(pollDur)
		select {
		case <-liveCtx.Done():
			stopTick()
			return
		case <-tickCh:
		}

		if !e.isPluginActive() {
			e.cancelActiveSession(true)
			return
		}

		pcm := rec.Snapshot()
		if len(pcm) < MinAudioBytes {
			continue
		}

		reqCtx, reqCancel := context.WithTimeout(liveCtx, e.pollTimeout())
		rawText, err := e.transcribe(reqCtx, cfg, pcm, 1)
		reqCancel()
		if err != nil || liveCtx.Err() != nil {
			// Transiente Live-Fehler still verwerfen.
			continue
		}

		if !e.isPluginActive() {
			e.cancelActiveSession(true)
			return
		}

		clean := sanitizeTranscript(rawText)
		if clean == "" || clean == lastText {
			continue
		}

		e.mu.Lock()
		stillActive := !e.stopped && e.sessionID == sid && e.state == stateRecording && liveCtx.Err() == nil
		if stillActive {
			lastText = clean
			if box != nil {
				box.SetText(prefix + clean)
			}
		}
		e.mu.Unlock()
		if !stillActive {
			return
		}
	}
}

func (e *Extension) transitionToFinalizingFromWatcher(sid uint64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopped || e.sessionID != sid {
		return false
	}
	if e.state == stateRecording {
		e.state = stateFinalizing
		e.finishCh = nil
		return true
	}
	return e.state == stateFinalizing
}

func (e *Extension) discardInactiveSession(sid uint64, box *extensions.Box, draft string) {
	e.mu.Lock()
	if e.stopped || e.sessionID != sid {
		e.mu.Unlock()
		return
	}
	cancel := e.cancelFunc
	fc := e.finalCancel
	e.state = stateIdle
	e.sessionID++
	e.rec = nil
	e.cancelFunc = nil
	e.finalCancel = nil
	e.finishCh = nil
	e.box = nil
	e.clearErrorNoteLocked()
	e.enterGuardUntil = time.Time{}
	if box != nil {
		box.SetText(draft)
	}
	e.mu.Unlock()

	if fc != nil {
		fc()
	}
	if cancel != nil {
		cancel()
	}
	e.refresh()
}

func (e *Extension) failSession(sid uint64, box *extensions.Box, draft, reason string) {
	e.mu.Lock()
	if e.stopped || e.sessionID != sid {
		e.mu.Unlock()
		return
	}
	e.state = stateIdle
	e.rec = nil
	e.cancelFunc = nil
	e.finalCancel = nil
	e.finishCh = nil
	e.box = nil
	e.setErrorNoteLocked(reason, false)
	if box != nil {
		box.SetText(draft)
	}
	e.mu.Unlock()

	e.refresh()
}

func (e *Extension) runFinalization(
	sid uint64,
	rec Recorder,
	box *extensions.Box,
	draft string,
	prefix string,
	cfg Config,
) {
	if !e.isPluginActive() {
		killRecorder(rec)
		e.discardInactiveSession(sid, box, draft)
		return
	}

	finalCtx, finalCancel := context.WithTimeout(context.Background(), e.finalTimeout())
	defer finalCancel()

	e.mu.Lock()
	if e.stopped || e.sessionID != sid || e.state != stateFinalizing {
		e.mu.Unlock()
		killRecorder(rec)
		return
	}
	e.finalCancel = finalCancel
	e.mu.Unlock()

	pcm, stopErr := rec.Stop(finalCtx)
	if !e.isPluginActive() {
		e.discardInactiveSession(sid, box, draft)
		return
	}
	if ctxErr := finalCtx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			e.failSession(sid, box, draft, "Aufnahme konnte nicht rechtzeitig beendet werden – bitte erneut versuchen")
		}
		return
	}
	if stopErr != nil {
		e.failSession(sid, box, draft, "Audio-Aufnahme fehlgeschlagen: "+stopErr.Error())
		return
	}
	if len(pcm) < MinAudioBytes {
		e.failSession(sid, box, draft, "Aufnahme zu kurz (mindestens ca. 0,1 s Sprache nötig) – bitte länger sprechen")
		return
	}

	rawText, err := e.transcribe(finalCtx, cfg, pcm, 3)
	if !e.isPluginActive() {
		e.discardInactiveSession(sid, box, draft)
		return
	}
	if ctxErr := finalCtx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			e.failSession(sid, box, draft, "Transkription hat zu lange gedauert (Zeitlimit überschritten) – bitte erneut versuchen")
		}
		return
	}
	if err != nil {
		e.failSession(sid, box, draft, formatTranscribeError(err))
		return
	}

	clean := sanitizeTranscript(rawText)
	if clean == "" {
		e.failSession(sid, box, draft, "Keine Sprache erkannt – bitte deutlicher sprechen oder Mikrofon prüfen")
		return
	}

	if !e.isPluginActive() {
		e.discardInactiveSession(sid, box, draft)
		return
	}

	e.mu.Lock()
	if e.stopped || e.sessionID != sid || e.state != stateFinalizing {
		e.mu.Unlock()
		return
	}
	if ctxErr := finalCtx.Err(); ctxErr != nil {
		e.mu.Unlock()
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			e.failSession(sid, box, draft, "Transkription hat zu lange gedauert (Zeitlimit überschritten) – bitte erneut versuchen")
		}
		return
	}
	e.state = stateIdle
	e.rec = nil
	e.cancelFunc = nil
	e.finalCancel = nil
	e.finishCh = nil
	e.box = nil
	e.clearErrorNoteLocked()
	e.enterGuardUntil = e.now().Add(EnterGuardDuration)
	if box != nil {
		box.SetText(prefix + clean)
	}
	e.mu.Unlock()

	e.refresh()
}

func (e *Extension) triggerFinish() {
	e.mu.Lock()
	if e.state != stateRecording {
		e.mu.Unlock()
		return
	}
	e.state = stateFinalizing
	ch := e.finishCh
	e.finishCh = nil
	e.mu.Unlock()

	if ch != nil {
		close(ch)
	}
	e.refresh()
}

func (e *Extension) cancelActiveSession(restoreDraft bool) bool {
	e.mu.Lock()
	if e.state == stateIdle {
		e.mu.Unlock()
		return false
	}
	draft := e.draft
	box := e.box
	cancel := e.cancelFunc
	fc := e.finalCancel
	e.state = stateIdle
	e.sessionID++
	e.rec = nil
	e.cancelFunc = nil
	e.finalCancel = nil
	e.finishCh = nil
	e.box = nil
	e.clearErrorNoteLocked()
	e.enterGuardUntil = time.Time{}
	if restoreDraft && box != nil {
		box.SetText(draft)
	}
	e.mu.Unlock()

	if fc != nil {
		fc()
	}
	if cancel != nil {
		cancel()
	}
	e.refresh()
	return true
}

// Stop beendet alle laufenden Aufnahmen, HTTP-Requests und Hintergrund-Goroutinen sauber.
func (e *Extension) Stop() {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.stopped = true
	cancel := e.cancelFunc
	fc := e.finalCancel
	e.state = stateIdle
	e.sessionID++
	e.rec = nil
	e.cancelFunc = nil
	e.finalCancel = nil
	e.finishCh = nil
	e.box = nil
	e.clearErrorNoteLocked()
	e.enterGuardUntil = time.Time{}
	e.mu.Unlock()

	if fc != nil {
		fc()
	}
	if cancel != nil {
		cancel()
	}
	e.wg.Wait()
}

func shouldClearErrorNoteOnKey(keyName string) bool {
	switch keyName {
	case "char", "paste", "enter", "backspace", "delete",
		"ctrl+backspace", "alt+backspace", "ctrl+w",
		"ctrl+delete", "alt+d", "ctrl+c", "ctrl+d":
		return true
	default:
		return false
	}
}

func (e *Extension) onInputKey(call *core.Call) error {
	if call == nil || call.HasResult() || !e.isPluginActive() {
		return nil
	}
	if len(call.Args) < 2 {
		return nil
	}
	box, _ := call.Args[0].(*extensions.Box)
	key, _ := call.Args[1].(extensions.KeyEvent)

	if box == nil || !box.Session || box.KeysOnly {
		return nil
	}

	keyName := strings.ToLower(strings.TrimSpace(key.Name))

	e.mu.Lock()
	st := e.state
	guardUntil := e.enterGuardUntil
	stopped := e.stopped
	hasErrNote := e.errorNote != ""
	errIsConfig := e.errorNoteIsConfig
	if hasErrNote && !e.errorNoteUntil.IsZero() && !e.now().Before(e.errorNoteUntil) {
		e.clearErrorNoteLocked()
		hasErrNote = false
		errIsConfig = false
	}
	e.mu.Unlock()
	if stopped {
		return nil
	}

	switch st {
	case stateRecording:
		switch keyName {
		case "f5":
			if !key.Repeat {
				e.triggerFinish()
			}
			call.SetResult(true)
		case "enter":
			e.triggerFinish()
			call.SetResult(true)
		case "esc", "ctrl+c":
			e.cancelActiveSession(true)
			call.SetResult(true)
		}
		return nil

	case stateFinalizing:
		switch keyName {
		case "f5", "enter":
			call.SetResult(true)
		case "esc", "ctrl+c":
			e.cancelActiveSession(true)
			call.SetResult(true)
		}
		return nil

	default: // stateIdle
		if e.turnActive() {
			return nil
		}
		switch keyName {
		case "esc":
			if hasErrNote {
				vcfg, cfgErr := e.LoadConfig()
				visible := cfgErr != nil || (vcfg.Enabled && !errIsConfig)
				e.mu.Lock()
				if e.state == stateIdle && e.errorNote != "" {
					e.clearErrorNoteLocked()
				}
				e.mu.Unlock()
				if visible {
					e.refresh()
					call.SetResult(true)
				}
			}
			return nil

		case "f5":
			vcfg, cfgErr := e.LoadConfig()
			if cfgErr != nil {
				if key.Repeat {
					call.SetResult(true)
					return nil
				}
				e.mu.Lock()
				if e.state == stateIdle && !e.stopped {
					e.setErrorNoteLocked("Voice-Konfiguration ungültig: "+cfgErr.Error()+" (config.json / S0LITE_VOICE_* prüfen)", true)
				}
				e.mu.Unlock()
				e.refresh()
				call.SetResult(true)
				return nil
			}
			if !vcfg.Enabled {
				return nil
			}
			if key.Repeat {
				call.SetResult(true)
				return nil
			}
			e.startRecording(box, vcfg)
			call.SetResult(true)
			return nil

		case "enter":
			if !guardUntil.IsZero() && e.now().Before(guardUntil) {
				if vcfg, cfgErr := e.LoadConfig(); cfgErr == nil && vcfg.Enabled {
					call.SetResult(true)
					return nil
				}
			}
			if hasErrNote {
				e.mu.Lock()
				if e.state == stateIdle && e.errorNote != "" {
					e.clearErrorNoteLocked()
				}
				e.mu.Unlock()
				e.refresh()
			}
			return nil

		default:
			if hasErrNote && shouldClearErrorNoteOnKey(keyName) {
				e.mu.Lock()
				if e.state == stateIdle && e.errorNote != "" {
					e.clearErrorNoteLocked()
				}
				e.mu.Unlock()
				e.refresh()
			}
		}
		return nil
	}
}

func (e *Extension) onInputNotes(call *core.Call) error {
	if call == nil || !e.isPluginActive() {
		return nil
	}
	vcfg, cfgErr := e.LoadConfig()
	if cfgErr == nil && !vcfg.Enabled {
		return nil
	}

	e.mu.Lock()
	st := e.state
	errNote := e.errorNote
	errIsConfig := e.errorNoteIsConfig
	if errNote != "" && !e.errorNoteUntil.IsZero() && !e.now().Before(e.errorNoteUntil) {
		e.clearErrorNoteLocked()
		errNote = ""
		errIsConfig = false
	} else if st == stateIdle && errNote != "" && errIsConfig && cfgErr == nil {
		e.clearErrorNoteLocked()
		errNote = ""
		errIsConfig = false
	}
	e.mu.Unlock()

	var line string
	var color string
	switch st {
	case stateRecording:
		line = NoteRecording
		color = "highlight"
	case stateFinalizing:
		line = NoteFinalizing
		color = "muted"
	default:
		if errNote == "" {
			return nil
		}
		line = errNote
		color = "warning"
	}

	painted := e.ui().Paint(line, color, false)
	if len(call.Args) > 0 {
		if dst, ok := call.Args[0].(*[]string); ok && dst != nil {
			*dst = append(*dst, painted)
			return nil
		}
	}
	if res, ok := call.Result.([]string); ok {
		call.SetResult(append(res, painted))
	} else if !call.HasResult() {
		call.SetResult([]string{painted})
	}
	return nil
}

func (e *Extension) onKernelConfigure(_ *core.Call) error {
	vcfg, err := e.LoadConfig()
	if err == nil {
		if !vcfg.Enabled {
			e.cancelActiveSession(true)
			e.mu.Lock()
			if e.errorNote != "" {
				e.clearErrorNoteLocked()
			}
			e.mu.Unlock()
			return nil
		}
		e.mu.Lock()
		cleared := false
		if e.errorNoteIsConfig && e.errorNote != "" {
			e.clearErrorNoteLocked()
			cleared = true
		}
		e.mu.Unlock()
		if cleared {
			e.refresh()
		}
	}
	return nil
}

func (e *Extension) onChatEnd(_ *core.Call) error {
	e.mu.Lock()
	e.clearErrorNoteLocked()
	e.enterGuardUntil = time.Time{}
	e.mu.Unlock()
	e.cancelActiveSession(false)
	return nil
}

// RegisterHooks registriert alle Hooks von s0lite/voice direkt auf hooks.
func (e *Extension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.Before("input.key", -10, e.onInputKey)
	hooks.After("input.notes", 0, e.onInputNotes)
	hooks.After("kernel.configure", 0, e.onKernelConfigure)
	hooks.After("chat.end", 0, e.onChatEnd)
}

// Register registriert Hooks (und etwaige Commands) der Voice-Extension.
func (e *Extension) Register(hooks *core.HookRegistry, _ *core.CommandRegistry) {
	e.RegisterHooks(hooks)
}

// Plugin liefert das gebündelte Plugin s0lite/voice für die PluginRegistry.
func (e *Extension) Plugin() core.Plugin {
	return core.Plugin{
		Name: PluginName,
		Meta: core.PluginMeta{
			Title:       "Voice",
			Description: "Lokales Live-Sprachdiktat via F5/Enter/Esc/Ctrl+C",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			e.registeredAsPlugin.Store(true)
			reg.Before("input.key", -10, e.onInputKey)
			reg.After("input.notes", 0, e.onInputNotes)
			reg.After("kernel.configure", 0, e.onKernelConfigure)
			reg.After("chat.end", 0, e.onChatEnd)
		},
	}
}
