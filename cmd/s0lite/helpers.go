package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/Sternrassler/s0lite/assets"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/terminal"
	"github.com/Sternrassler/s0lite/internal/tools"
)

type launchOptions struct {
	isolated    bool
	sessionID   string
	sessionSet  bool
	maxSteps    int
	maxStepsSet bool
	rest        []string
}

func isLaunchFlag(arg string) bool {
	if arg == "--isolated" || arg == "-isolated" {
		return true
	}
	if arg == "--session" || arg == "-session" {
		return true
	}
	if strings.HasPrefix(arg, "--session=") || strings.HasPrefix(arg, "-session=") {
		return true
	}
	if arg == "--max-steps" || arg == "-max-steps" {
		return true
	}
	if strings.HasPrefix(arg, "--max-steps=") || strings.HasPrefix(arg, "-max-steps=") {
		return true
	}
	return false
}

func parseMaxStepsFlag(arg, raw string) (int, error) {
	val := strings.TrimSpace(raw)
	if val == "" {
		return 0, fmt.Errorf("Startoption %q erwartet eine ganze Zahl (--max-steps=<n>)", arg)
	}
	n, err := strconv.Atoi(val)
	if err != nil {
		return 0, fmt.Errorf("Startoption %q erwartet eine ganze Zahl (--max-steps=<n>)", arg)
	}
	return n, nil
}

func parseLaunchArgs(argv []string) (launchOptions, error) {
	var opts launchOptions
	i := 0
	for i < len(argv) {
		arg := argv[i]
		switch {
		case arg == "--isolated" || arg == "-isolated":
			opts.isolated = true
			i++
		case strings.HasPrefix(arg, "--session="):
			opts.sessionSet = true
			opts.sessionID = strings.TrimSpace(strings.TrimPrefix(arg, "--session="))
			i++
		case strings.HasPrefix(arg, "-session="):
			opts.sessionSet = true
			opts.sessionID = strings.TrimSpace(strings.TrimPrefix(arg, "-session="))
			i++
		case arg == "--session" || arg == "-session":
			return launchOptions{}, fmt.Errorf("Startoption %q erwartet die Form --session=<id>", arg)
		case strings.HasPrefix(arg, "--max-steps="):
			n, err := parseMaxStepsFlag(arg, strings.TrimPrefix(arg, "--max-steps="))
			if err != nil {
				return launchOptions{}, err
			}
			opts.maxStepsSet = true
			opts.maxSteps = n
			i++
		case strings.HasPrefix(arg, "-max-steps="):
			n, err := parseMaxStepsFlag(arg, strings.TrimPrefix(arg, "-max-steps="))
			if err != nil {
				return launchOptions{}, err
			}
			opts.maxStepsSet = true
			opts.maxSteps = n
			i++
		case arg == "--max-steps" || arg == "-max-steps":
			return launchOptions{}, fmt.Errorf("Startoption %q erwartet die Form --max-steps=<n>", arg)
		default:
			goto doneFlags
		}
	}
doneFlags:
	opts.rest = argv[i:]
	for _, arg := range opts.rest {
		if arg == "--" {
			break
		}
		if isLaunchFlag(arg) {
			return launchOptions{}, fmt.Errorf("Startoption %q muss vor Befehlen angegeben werden", arg)
		}
	}
	if opts.isolated && opts.sessionSet && opts.sessionID != "" {
		return launchOptions{}, errors.New("Startoptionen --isolated und --session=<id> können nicht kombiniert werden")
	}
	if opts.maxStepsSet && opts.sessionSet && opts.sessionID != "" {
		return launchOptions{}, errors.New("Startoptionen --max-steps=<n> und --session=<id> können nicht kombiniert werden")
	}
	return opts, nil
}

func shouldEnterSessionAfterCLI(argv []string) bool {
	if len(argv) < 2 {
		return false
	}
	head := strings.ToLower(strings.TrimLeft(strings.TrimSpace(argv[0]), "-"))
	if head != "resume" {
		return false
	}
	if len(argv) == 2 {
		return true
	}
	sub := strings.ToLower(strings.TrimLeft(strings.TrimSpace(argv[2]), "-/"))
	return sub == "continue"
}

func isStandaloneInfoFlag(argv []string) bool {
	if len(argv) != 1 {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(argv[0])) {
	case "--version", "-v", "version", "--help", "-h", "help":
		return true
	default:
		return false
	}
}

func isResumeWithID(argv []string) bool {
	if len(argv) < 2 {
		return false
	}
	head := strings.ToLower(strings.TrimLeft(strings.TrimSpace(argv[0]), "-/"))
	if head != "resume" {
		return false
	}
	return strings.TrimSpace(argv[1]) != ""
}

// resetStreamedOnRetry verwirft eine nach ErrStreamLost abgebrochene Teilantwort.
// Im TTY-Modus werden die gestreamten Zeilen per EraseLines gelöscht (konstruktionsbedingt
// maximal bis zum oberen Rand des sichtbaren Viewports).
// Im Nicht-TTY-/Pipe-Modus können bereits geflushte Bytes nicht rückwirkend gelöscht
// werden; die abgebrochene Teilantwort bleibt dort technisch bedingt in stdout stehen
// und wird lediglich per Zeilenumbruch vom Retry-Hinweis getrennt (weiterhin auf stdout,
// damit Pipe-Konsumenten den Ablauf im selben Ausgabestrom erhalten).
func resetStreamedOnRetry(ui *core.UI, partial string, wasStreamed, endedNL bool) {
	if ui == nil || !wasStreamed {
		return
	}
	cleaned := core.SanitizeTerminalText(partial)
	if cleaned == "" {
		return
	}
	if ui.EraseLines(core.CountWrappedLines(cleaned, ui.Columns())) {
		return
	}
	if !endedNL && !strings.HasSuffix(cleaned, "\n") {
		ui.Write("\n", core.WriteOptions{})
	}
}

func isPluginLoaded(plugins *core.PluginRegistry, name string) bool {
	if plugins == nil {
		return false
	}
	for _, p := range plugins.Loaded() {
		if p.Name == name {
			return true
		}
	}
	return false
}

func loadTerminalToolDescription(cfg *core.Config) string {
	if cfg != nil {
		if content, err := cfg.Prompt("terminal"); err == nil && strings.TrimSpace(content) != "" {
			return strings.TrimSpace(content)
		}
	}
	if content, err := core.Prompt("terminal"); err == nil && strings.TrimSpace(content) != "" {
		return strings.TrimSpace(content)
	}
	if raw, err := assets.FS.ReadFile("prompts/terminal.md"); err == nil {
		return strings.TrimSpace(string(raw))
	}
	return "persistent bash per session, starts in cwd"
}

func configureTerminalSpill(mgr *terminal.Manager, cfg *core.Config, ui *core.UI) {
	if mgr == nil {
		return
	}
	if raw := strings.TrimSpace(os.Getenv("S0LITE_TERMINAL_SPILL_CHARS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			if ui != nil {
				_, stderr := ui.Writers()
				fmt.Fprintf(stderr, "Warnung: Ungültiger S0LITE_TERMINAL_SPILL_CHARS=%q: %v\n", raw, err)
			}
			return
		}
		if n <= 0 {
			mgr.SetSpillThreshold(-1)
		} else {
			mgr.SetSpillThreshold(n)
		}
		return
	}
	if cfg == nil {
		return
	}
	if val, ok := cfg.Get("terminal", "spillChars"); ok {
		var n int
		switch v := val.(type) {
		case float64:
			n = int(v)
		case int:
			n = v
		case int64:
			n = int(v)
		default:
			if ui != nil {
				_, stderr := ui.Writers()
				fmt.Fprintf(stderr, "Warnung: Ungültiger config-Wert terminal.spillChars=%v\n", val)
			}
			return
		}
		if n <= 0 {
			mgr.SetSpillThreshold(-1)
		} else {
			mgr.SetSpillThreshold(n)
		}
	}
}

func registerTerminalTool(toolsReg *tools.Registry, mgr *terminal.Manager, kernel *core.Kernel) {
	if toolsReg == nil || mgr == nil {
		return
	}
	var cfg *core.Config
	if kernel != nil {
		cfg = kernel.Config
	}
	toolsReg.Register(tools.Tool{
		Name:        "terminal",
		Description: loadTerminalToolDescription(cfg),
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command": map[string]any{
					"type":        "string",
					"description": "Shell command to execute in the session",
				},
				"input": map[string]any{
					"type":        "string",
					"description": "Input to send to a running command",
				},
				"session": map[string]any{
					"type":        "integer",
					"description": "Session ID (default 0; distinct IDs for parallel calls)",
				},
				"background": map[string]any{
					"type":        "boolean",
					"description": "Run in background and notify on completion",
				},
				"reset": map[string]any{
					"type":        "boolean",
					"description": "Reset/kill the session",
				},
			},
		},
		Run: func(ctx context.Context, args map[string]any) (tools.Result, error) {
			res := mgr.Call(ctx, args)
			return tools.Result{
				Text: res.Output,
				OK:   res.OK,
			}, nil
		},
	})
}
