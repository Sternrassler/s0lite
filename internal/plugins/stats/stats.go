package stats

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/tools"
)

// PluginName is the bundled plugin ID.
const PluginName = "s0lite/stats"

// Extension tracks aggregated, content-free usage counters for plugins, tools, and MCP calls.
type Extension struct {
	cfgMu  sync.RWMutex
	Config *core.Config
	Hooks  *core.HookRegistry
	UI     *core.UI
	Store  *Store
}

// DefaultStorePath resolves <S0LITE_HOME>/stats/counters.json.
func DefaultStorePath() string {
	home := strings.TrimSpace(os.Getenv("S0LITE_HOME"))
	if home == "" {
		if uhome, err := os.UserHomeDir(); err == nil && uhome != "" {
			home = filepath.Join(uhome, ".s0lite")
		}
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, "stats", "counters.json")
}

// NewExtension constructs the s0lite/stats plugin.
func NewExtension(cfg *core.Config, hooks *core.HookRegistry, ui *core.UI) *Extension {
	return &Extension{
		Config: cfg,
		Hooks:  hooks,
		UI:     ui,
		Store:  NewStore(DefaultStorePath()),
	}
}

// SetConfig replaces the active config pointer safely under lock.
func (e *Extension) SetConfig(cfg *core.Config) {
	if e == nil {
		return
	}
	e.cfgMu.Lock()
	e.Config = cfg
	e.cfgMu.Unlock()
}

func (e *Extension) config() *core.Config {
	if e == nil {
		return nil
	}
	e.cfgMu.RLock()
	defer e.cfgMu.RUnlock()
	return e.Config
}

func (e *Extension) enabled() bool {
	cfg := e.config()
	if cfg == nil {
		return true
	}
	if raw, ok := cfg.Get("stats", "enabled"); ok {
		if b, ok := raw.(bool); ok {
			return b
		}
	}
	return true
}

// Record increments a counter when stats collection is enabled.
func (e *Extension) Record(kind, name string, ok bool, dur time.Duration) {
	if e == nil || e.Store == nil || !e.enabled() {
		return
	}
	_ = e.Store.Record(kind, name, ok, dur)
}

func (e *Extension) onToolsFinish(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	if step, ok := call.Args[0].(*tools.Step); ok && step != nil && step.Tool != "" {
		okVal := step.OK == nil || *step.OK
		e.Record("tool", step.Tool, okVal, step.Duration)
	}
	return nil
}

func (e *Extension) onStatsRecord(call *core.Call) error {
	if call == nil || len(call.Args) < 2 {
		return nil
	}
	kind, _ := call.Args[0].(string)
	name, _ := call.Args[1].(string)
	okVal := true
	if len(call.Args) >= 3 {
		if b, ok := call.Args[2].(bool); ok {
			okVal = b
		}
	}
	var dur time.Duration
	if len(call.Args) >= 4 {
		if d, ok := call.Args[3].(time.Duration); ok {
			dur = d
		}
	}
	e.Record(kind, name, okVal, dur)
	return nil
}

func (e *Extension) runStatsCommand(_ context.Context, args string) (int, error) {
	fields := strings.Fields(args)
	var period, kindFilter string
	asJSON := false
	doReset := false

	for i := 0; i < len(fields); i++ {
		f := fields[i]
		switch {
		case f == "reset":
			doReset = true
		case f == "--json":
			asJSON = true
		case f == "--kind" && i+1 < len(fields):
			i++
			kindFilter = fields[i]
		case strings.HasPrefix(f, "--kind="):
			kindFilter = strings.TrimPrefix(f, "--kind=")
		case f == "--period" && i+1 < len(fields):
			i++
			period = fields[i]
		case strings.HasPrefix(f, "--period="):
			period = strings.TrimPrefix(f, "--period=")
		case !strings.HasPrefix(f, "-") && period == "":
			period = f
		default:
			return 1, fmt.Errorf("unknown stats flag: %s", f)
		}
	}

	if doReset {
		if err := e.Store.Reset(); err != nil {
			return 1, err
		}
		if e.UI != nil {
			out, _ := e.UI.Writers()
			_, _ = fmt.Fprint(out, "Usage statistics reset.\n")
		}
		return 0, nil
	}

	label, rows, err := e.Store.Query(period, kindFilter)
	if err != nil {
		return 1, err
	}

	if asJSON {
		out := map[string]any{
			"period": label,
			"rows":   rows,
		}
		raw, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return 1, err
		}
		if e.UI != nil {
			outW, _ := e.UI.Writers()
			_, _ = fmt.Fprint(outW, string(raw)+"\n")
		}
		return 0, nil
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Usage stats (%s)\n", label)
	if len(rows) == 0 {
		b.WriteString("  (no entries)\n")
	} else {
		fmt.Fprintf(&b, "  %-8s %-32s %8s %8s %10s\n", "KIND", "NAME", "COUNT", "ERRORS", "AVG_MS")
		for _, r := range rows {
			avg := int64(0)
			if r.Count > 0 {
				avg = r.DurationMs / r.Count
			}
			fmt.Fprintf(&b, "  %-8s %-32s %8d %8d %10d\n", r.Kind, r.Name, r.Count, r.Errors, avg)
		}
	}
	if e.UI != nil {
		outW, _ := e.UI.Writers()
		_, _ = fmt.Fprint(outW, b.String())
	}
	return 0, nil
}

func (e *Extension) statsCommand() core.Command {
	return core.Command{
		Name:        "stats",
		Description: "Shows aggregated plugin, tool, and MCP usage statistics ([YYYY-MM|YYYY|START..END] [--kind plugin|tool|mcp] [--json] [reset])",
		Run:         e.runStatsCommand,
	}
}

// RegisterHooks registers tools.finish and stats.record hooks.
func (e *Extension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.After("tools.finish", 0, e.onToolsFinish)
	hooks.After("stats.record", 0, e.onStatsRecord)
}

// RegisterCommands registers /stats (and CLI `s0lite stats`).
func (e *Extension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(e.statsCommand())
}

// Plugin returns the bundled core.Plugin definition for s0lite/stats.
func (e *Extension) Plugin() core.Plugin {
	return core.Plugin{
		Name: PluginName,
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After("tools.finish", 0, e.onToolsFinish)
			reg.After("stats.record", 0, e.onStatsRecord)
			reg.RegisterCommand(e.statsCommand())
		},
	}
}
