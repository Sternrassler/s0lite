package goal

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
)

func (e *Extension) StatusItem() string {
	g, ok := e.Goal()
	if !ok {
		return ""
	}
	clean := strings.Join(strings.Fields(core.SanitizeTerminalText(g.Text)), " ")
	if clean == "" {
		return ""
	}
	const prefix = "◎ "
	suffix := ""
	if g.State != StateActive {
		suffix = " [" + g.State + "]"
	}
	avail := maxStatusWidth - extensions.Cells(prefix) - extensions.Cells(suffix)
	if avail < 1 {
		avail = 1
	}
	short := extensions.Cut(clean, avail)
	return prefix + short + suffix
}

func (e *Extension) onStatuslineItems(call *core.Call) error {
	extensions.AppendItem(call, extensions.Item{
		Title: "goal",
		Text:  e.StatusItem(),
	})
	return nil
}

func parseCommandArgs(ctx context.Context, args string) (fields []string, rawText string) {
	if raw, ok := core.CommandArgsFromContext(ctx); ok {
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			if s := strings.TrimSpace(item); s != "" {
				out = append(out, s)
			}
		}
		return out, strings.TrimSpace(strings.Join(raw, " "))
	}
	trimmed := strings.TrimSpace(args)
	return strings.Fields(trimmed), trimmed
}

func isGoalSubcommandKeyword(word string) bool {
	switch strings.ToLower(strings.TrimSpace(word)) {
	case "pause", "finish", "fail", "resume", "clear", "edit", "limit":
		return true
	default:
		return false
	}
}

func (e *Extension) updateStateCommand(newState, msg string) (int, error) {
	e.opMu.Lock()
	defer e.opMu.Unlock()
	return e.updateStateCommandLocked(newState, msg)
}

func (e *Extension) updateStateCommandLocked(newState, msg string) (int, error) {
	g, ok := e.Goal()
	if !ok {
		return 1, errors.New("kein Ziel gesetzt")
	}
	g.State = newState
	if err := e.saveGoal(g); err != nil {
		return 1, err
	}
	e.cancelPendingAsync()
	e.mu.Lock()
	e.stalled = 0
	if newState != StateActive {
		e.round = 0
		e.goalGen++
	}
	e.mu.Unlock()
	e.ui().Write(msg+"\n", core.WriteOptions{})
	return 0, nil
}

func (e *Extension) runGoalCommand(ctx context.Context, args string) (int, error) {
	if h := e.hooks(); h != nil {
		_, _ = h.Invoke("stats.record", nil, "plugin", PluginName, true, 0)
	}
	if e == nil || e.Store == nil {
		return 1, errors.New("kein aktiver Chat-Store verfügbar")
	}
	ui := e.ui()
	fields, rawText := parseCommandArgs(ctx, args)

	if len(fields) == 0 {
		g, ok := e.Goal()
		if !ok {
			ui.Write("Kein Ziel gesetzt\n", core.WriteOptions{})
			return 0, nil
		}
		ui.Write(fmt.Sprintf("Ziel [%s]: %s\n", g.State, core.SanitizeTerminalText(g.Text)), core.WriteOptions{})
		return 0, nil
	}

	if len(fields) == 1 {
		switch strings.ToLower(fields[0]) {
		case "pause":
			return e.updateStateCommand(StatePaused, "Ziel pausiert")
		case "finish":
			return e.updateStateCommand(StateFinished, "Ziel abgeschlossen")
		case "fail":
			return e.updateStateCommand(StateFailed, "Ziel fehlgeschlagen")
		case "resume":
			e.opMu.Lock()
			e.mu.Lock()
			e.goalGen++
			gen := e.goalGen
			e.round = 0
			e.stalled = 0
			e.mu.Unlock()
			code, err := e.updateStateCommandLocked(StateActive, "Ziel fortgesetzt")
			e.opMu.Unlock()
			if code == 0 && err == nil && e.canAutoLaunch() {
				g, _ := e.Goal()
				e.launchGoalRoundForGen(1, g.Text, gen)
			}
			return code, err
		case "clear":
			e.opMu.Lock()
			e.mu.Lock()
			e.goalGen++
			e.round = 0
			e.stalled = 0
			e.mu.Unlock()
			e.cancelPendingAsync()
			err := e.Store.Update("goal", nil)
			e.opMu.Unlock()
			if err != nil {
				return 1, err
			}
			ui.Write("Ziel gelöscht\n", core.WriteOptions{})
			return 0, nil
		case "edit":
			g, ok := e.Goal()
			if !ok {
				return 1, errors.New("kein Ziel gesetzt")
			}
			if e.Input == nil {
				return 1, errors.New("keine Eingabebox verfügbar")
			}
			e.Input.Prefill("/goal " + g.Text)
			ui.Write("Ziel ins Eingabefeld übernommen\n", core.WriteOptions{Color: "muted"})
			return 0, nil
		case "limit":
			ui.Write(fmt.Sprintf("Rundenlimit: %d\n", e.Limit()), core.WriteOptions{})
			return 0, nil
		}
	}

	if len(fields) == 2 && strings.ToLower(fields[0]) == "limit" {
		if n, err := strconv.Atoi(fields[1]); err == nil {
			if n <= 0 {
				return 1, fmt.Errorf("ungültiges Rundenlimit %q (erwartet ganze Zahl > 0)", fields[1])
			}
			cfg := e.config()
			if cfg == nil {
				return 1, errors.New("keine Konfiguration verfügbar")
			}
			if err := cfg.Save(map[string]any{
				"goal": map[string]any{
					"limit": n,
				},
			}, true); err != nil {
				return 1, err
			}
			ui.Write(fmt.Sprintf("Rundenlimit gesetzt: %d\n", n), core.WriteOptions{})
			return 0, nil
		}
	}

	e.opMu.Lock()
	e.mu.Lock()
	e.goalGen++
	gen := e.goalGen
	e.round = 0
	e.stalled = 0
	e.mu.Unlock()
	err := e.saveGoal(Goal{Text: rawText, State: StateActive})
	e.opMu.Unlock()
	if err != nil {
		return 1, err
	}
	ui.Write(fmt.Sprintf("Ziel gesetzt (%s): %s\n", StateActive, core.SanitizeTerminalText(rawText)), core.WriteOptions{})
	if isGoalSubcommandKeyword(fields[0]) {
		ui.Write("Hinweis: Als Zieltext übernommen (Unterbefehle: pause, resume, finish, fail, clear, edit, limit <Runden>)\n", core.WriteOptions{Color: "muted"})
	}
	if e.canAutoLaunch() {
		e.launchGoalRoundForGen(1, rawText, gen)
	}
	return 0, nil
}

func (e *Extension) canAutoLaunch() bool {
	return e != nil && (e.TriggerFunc != nil || e.Agent != nil || e.Kernel != nil)
}

func (e *Extension) goalCommand() core.Command {
	return core.Command{
		Name:        "goal",
		Description: "Verwaltet ein dauerhaftes Gesprächsziel (<text>, pause, finish, fail, resume, clear, edit, limit)",
		Options: map[string]string{
			"pause":  "Pausiert das aktuelle Ziel",
			"finish": "Markiert das Ziel als abgeschlossen",
			"fail":   "Markiert das Ziel als fehlgeschlagen",
			"resume": "Setzt ein pausiertes Ziel fort",
			"clear":  "Entfernt das Ziel aus dem Chat",
			"edit":   "Übernimmt /goal <text> ins Eingabefeld",
			"limit":  "Zeigt oder setzt das Rundenlimit (<Runden>, Standard 50)",
		},
		Run: e.runGoalCommand,
	}
}

// RegisterHooks registriert alle Lifecycle-, Tool-, Turn- und Statusline-Hooks.
func (e *Extension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.Before("agent.turn", 0, e.onBeforeTurn)
	hooks.After("tools.start", 0, e.onToolsStart)
	hooks.After("agent.turn", 10, e.onAfterTurn)
	hooks.After("chat.new", 0, e.onChatReset)
	hooks.After("chat.start", 0, e.onChatReset)
	hooks.After("chat.end", 0, e.onChatReset)
	hooks.After("statusline.items", 1, e.onStatuslineItems)
}

// RegisterCommands registriert /goal in cmds.
func (e *Extension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(e.goalCommand())
}

// Register registriert Hooks und Commands der Goal-Extension.
func (e *Extension) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	e.RegisterHooks(hooks)
	e.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte Plugin s0lite/goal für die PluginRegistry.
func (e *Extension) Plugin() core.Plugin {
	return core.Plugin{
		Name: PluginName,
		Meta: core.PluginMeta{
			Title:       "Goal",
			Description: "Dauerhafte Gesprächsziele mit automatischen Runden (/goal)",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.Before("agent.turn", 0, e.onBeforeTurn)
			reg.After("tools.start", 0, e.onToolsStart)
			reg.After("agent.turn", 10, e.onAfterTurn)
			reg.After("chat.new", 0, e.onChatReset)
			reg.After("chat.start", 0, e.onChatReset)
			reg.After("chat.end", 0, e.onChatReset)
			reg.After("statusline.items", 1, e.onStatuslineItems)
			reg.RegisterCommand(e.goalCommand())
		},
	}
}
