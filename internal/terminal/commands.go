//go:build linux

package terminal

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
)

// NoRunningTerminalsMessage wird ausgegeben, wenn keine Terminal-Sessions aktiv laufen.
const NoRunningTerminalsMessage = "No running terminals"

// TerminalsHeader ist die Kopfzeile der /terminals-Tabelle.
const TerminalsHeader = "#   BG  Time      Command"

const plainWidthLimit = 100

func formatElapsed(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	secs := int(d.Seconds())
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	if secs < 3600 {
		return fmt.Sprintf("%dm%02ds", secs/60, secs%60)
	}
	return fmt.Sprintf("%dh%02dm", secs/3600, (secs%3600)/60)
}

func flattenSingleLine(s string) string {
	fields := strings.Fields(s)
	return strings.Join(fields, " ")
}

func buildTerminalsCommand(mgr *Manager, ui *core.UI) core.Command {
	if ui == nil {
		ui = core.DefaultUI
	}
	return core.Command{
		Name:        "terminals",
		Description: "Listet laufende Terminal-Sessions auf oder beendet sie",
		Aliases:     []string{"terminal"},
		Options: map[string]string{
			"kill": "Beendet eine laufende Session (<session>) oder alle (all)",
		},
		Run: func(ctx context.Context, args string) (int, error) {
			if mgr == nil {
				ui.Write(NoRunningTerminalsMessage+"\n", core.WriteOptions{})
				return 0, nil
			}
			var fields []string
			if raw, ok := core.CommandArgsFromContext(ctx); ok {
				fields = raw
			} else {
				fields = strings.Fields(args)
			}

			if len(fields) == 0 {
				return listRunningTerminals(mgr, ui)
			}

			sub := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(fields[0]), "--"))
			if sub != "kill" {
				return 1, fmt.Errorf("unbekannte Option %q (erwartet: kill <session|all>)", fields[0])
			}
			if len(fields) < 2 {
				return 1, fmt.Errorf("Verwendung: /terminals kill <session|all>")
			}
			return killTerminals(mgr, ui, fields[1])
		},
	}
}

func listRunningTerminals(mgr *Manager, ui *core.UI) (int, error) {
	sessions := mgr.RunningSessions()
	if len(sessions) == 0 {
		ui.Write(NoRunningTerminalsMessage+"\n", core.WriteOptions{})
		return 0, nil
	}

	isScreen := ui.IsTTY != nil && ui.IsTTY()
	if isScreen {
		ui.Write(ui.Cut(ui.Paint(TerminalsHeader, "muted", false), 0)+"\n", core.WriteOptions{Raw: true})
	} else {
		ui.Write(TerminalsHeader+"\n", core.WriteOptions{})
	}

	now := time.Now()
	for _, s := range sessions {
		bg := ""
		if s.Background {
			bg = "*"
		}
		elapsed := formatElapsed(now.Sub(s.StartedAt))
		cmdFlat := flattenSingleLine(Clean(s.Command))
		prefix := fmt.Sprintf("%-3d %-3s %-9s ", s.Session, bg, elapsed)
		if isScreen {
			line := ui.Cut(ui.Paint(prefix, "muted", false)+Highlight(ui, cmdFlat), 0)
			ui.Write(line+"\n", core.WriteOptions{Raw: true})
		} else {
			line := ui.Cut(prefix+cmdFlat, plainWidthLimit)
			ui.Write(line+"\n", core.WriteOptions{})
		}
	}
	return 0, nil
}

func killTerminals(mgr *Manager, ui *core.UI, target string) (int, error) {
	sessions := mgr.RunningSessions()
	if len(sessions) == 0 {
		ui.Write(NoRunningTerminalsMessage+"\n", core.WriteOptions{})
		return 0, nil
	}

	trimmed := strings.TrimSpace(target)
	if strings.EqualFold(trimmed, "all") {
		for _, s := range sessions {
			mgr.Kill(s.Session)
		}
		ui.Write(fmt.Sprintf("Killed %d terminal(s)\n", len(sessions)), core.WriteOptions{})
		return 0, nil
	}

	id, err := strconv.Atoi(trimmed)
	if err != nil {
		return 1, fmt.Errorf("ungültige Session-ID %q", target)
	}

	found := false
	for _, s := range sessions {
		if s.Session == id {
			found = true
			break
		}
	}
	if !found {
		return 1, fmt.Errorf("Terminal %d läuft nicht", id)
	}

	mgr.Kill(id)
	ui.Write(fmt.Sprintf("Killed terminal %d\n", id), core.WriteOptions{})
	return 0, nil
}

const compactSummaryTerminalsKey = "terminal.compact_summary.applied"

func onCompactSummary(mgr *Manager) core.AfterFunc {
	return func(call *core.Call) error {
		if call == nil || mgr == nil {
			return nil
		}
		if call.Extras != nil {
			applied, _ := call.Extras[compactSummaryTerminalsKey].(map[*Manager]bool)
			if applied[mgr] {
				return nil
			}
			if applied == nil {
				applied = make(map[*Manager]bool)
				call.Extras[compactSummaryTerminalsKey] = applied
			}
			applied[mgr] = true
		}
		sessions := mgr.RunningSessions()
		if len(sessions) == 0 {
			return nil
		}
		now := time.Now()
		var b strings.Builder
		b.WriteString("Running terminals:")
		for _, s := range sessions {
			elapsed := formatElapsed(now.Sub(s.StartedAt))
			cmdFlat := flattenSingleLine(Clean(s.Command))
			if s.Background {
				fmt.Fprintf(&b, "\n- session %d (background, %s): %s", s.Session, elapsed, cmdFlat)
			} else {
				fmt.Fprintf(&b, "\n- session %d (%s): %s", s.Session, elapsed, cmdFlat)
			}
		}
		cur, _ := call.Result.(string)
		if strings.TrimSpace(cur) == "" {
			call.SetResult(b.String())
		} else {
			call.SetResult(strings.TrimRight(cur, "\r\n") + "\n\n" + b.String())
		}
		return nil
	}
}

func onTerminalCwd(mgr *Manager) core.AfterFunc {
	return func(call *core.Call) error {
		if call == nil || mgr == nil || call.HasResult() || call.Err != nil {
			return nil
		}
		session := 0
		if len(call.Args) > 0 && call.Args[0] != nil {
			parsed, err := parseSessionArg(call.Args[0])
			if err != nil {
				return err
			}
			session = parsed
		}
		cwd, ok := mgr.SessionCwd(session)
		if !ok || strings.TrimSpace(cwd) == "" {
			return fmt.Errorf("Arbeitsverzeichnis für Session %d nicht ermittelbar", session)
		}
		call.SetResult(cwd)
		return nil
	}
}

func onTerminalRunning(mgr *Manager) core.AfterFunc {
	return func(call *core.Call) error {
		if call == nil || mgr == nil || call.HasResult() || call.Err != nil {
			return nil
		}
		call.SetResult(mgr.RunningCount())
		return nil
	}
}

// RegisterHooks registriert den chat.end-Cleanup-Hook, compact.summary, terminal.cwd sowie terminal.running.
func RegisterHooks(hooks *core.HookRegistry, mgr *Manager) {
	if hooks == nil || mgr == nil {
		return
	}
	hooks.After("chat.end", 0, func(_ *core.Call) error {
		mgr.ResetSession()
		return nil
	})
	hooks.After("compact.summary", 0, onCompactSummary(mgr))
	hooks.After("terminal.cwd", 0, onTerminalCwd(mgr))
	hooks.After("terminal.running", 0, onTerminalRunning(mgr))
}

// RegisterCommands registriert den Befehl /terminals (Alias /terminal, Option kill).
func RegisterCommands(cmds *core.CommandRegistry, mgr *Manager, ui *core.UI) {
	if cmds == nil {
		return
	}
	cmds.Register(buildTerminalsCommand(mgr, ui))
}

// Register registriert sowohl den chat.end-Hook als auch den Befehl /terminals.
func Register(hooks *core.HookRegistry, cmds *core.CommandRegistry, mgr *Manager, ui *core.UI) {
	RegisterHooks(hooks, mgr)
	RegisterCommands(cmds, mgr, ui)
}

// Plugin erzeugt das gebündelte terminal-Plugin für die PluginRegistry.
func Plugin(mgr *Manager, ui *core.UI) core.Plugin {
	return core.Plugin{
		Name: "terminal",
		Meta: core.PluginMeta{
			Description: "Persistente PTY-Bash-Sessions und /terminals-Verwaltung",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			if mgr != nil {
				reg.After("chat.end", 0, func(_ *core.Call) error {
					mgr.ResetSession()
					return nil
				})
				reg.After("compact.summary", 0, onCompactSummary(mgr))
				reg.After("terminal.cwd", 0, onTerminalCwd(mgr))
				reg.After("terminal.running", 0, onTerminalRunning(mgr))
			}
			reg.RegisterCommand(buildTerminalsCommand(mgr, ui))
		},
	}
}
