package extensions

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
)

// CwdExtension registriert die System-Prompt-Section "cwd" (Order -1, prompts/cwd.md)
// und stellt den Befehl /cwd [<path>] bereit.
type CwdExtension struct {
	Config     *core.Config
	Hooks      *core.HookRegistry
	Kernel     *core.Kernel
	Store      *chat.Store
	UI         *core.UI
	ReloadFunc func(context.Context) error
}

// NewCwdExtension erzeugt eine konfigurierte CwdExtension.
func NewCwdExtension(cfg *core.Config, hooks *core.HookRegistry, kernel *core.Kernel, store *chat.Store, ui *core.UI) *CwdExtension {
	if hooks == nil {
		hooks = core.NewHookRegistry()
	}
	ui = core.ResolveUI(ui)
	return &CwdExtension{
		Config: cfg,
		Hooks:  hooks,
		Kernel: kernel,
		Store:  store,
		UI:     ui,
	}
}

func (c *CwdExtension) currentCwd() string {
	if wd, err := os.Getwd(); err == nil && strings.TrimSpace(wd) != "" {
		return wd
	}
	if cfg := core.ResolveConfig(c.Config, nil); cfg != nil && strings.TrimSpace(cfg.Cwd) != "" {
		return cfg.Cwd
	}
	return "."
}

func (c *CwdExtension) LoadPromptTemplate() string {
	return LoadPromptTemplate(core.ResolveConfig(c.Config, nil), "cwd", "prompts/cwd.md", "Working directory, your shell starts here: {cwd}")
}

func (c *CwdExtension) onAgentSections(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	dst, ok := call.Args[0].(*[]agent.Section)
	if !ok || dst == nil {
		return nil
	}
	tmpl := strings.TrimRight(c.LoadPromptTemplate(), "\r\n")
	rendered := strings.ReplaceAll(tmpl, "{cwd}", c.currentCwd())
	*dst = append(*dst, agent.Section{
		Name:  "cwd",
		Text:  rendered,
		Order: -1,
	})
	return nil
}

type cwdSnapshot struct {
	prevWd          string
	wdErr           error
	cfg             *core.Config
	prevCfgCwd      string
	prevStoreCwd    string
	hasPrevStoreCwd bool
}

func (c *CwdExtension) captureCwdSnapshot() cwdSnapshot {
	prevWd, wdErr := os.Getwd()
	cfg := core.ResolveConfig(c.Config, nil)
	snap := cwdSnapshot{
		prevWd: prevWd,
		wdErr:  wdErr,
		cfg:    cfg,
	}
	if cfg != nil {
		snap.prevCfgCwd = cfg.Cwd
	}
	if c.Store != nil {
		snap.prevStoreCwd = c.Store.Cwd()
		snap.hasPrevStoreCwd = true
	}
	return snap
}

func (c *CwdExtension) restoreCwdSnapshot(ctx context.Context, snap cwdSnapshot, reloadInvoked, hookInvoked bool) {
	if snap.wdErr == nil && snap.prevWd != "" {
		_ = os.Chdir(snap.prevWd)
	}
	if snap.cfg != nil {
		snap.cfg.Cwd = snap.prevCfgCwd
	}
	if snap.hasPrevStoreCwd {
		if snap.prevStoreCwd != "" {
			_ = c.Store.Update("cwd", snap.prevStoreCwd)
		} else {
			_ = c.Store.Update("cwd", nil)
		}
	}
	if reloadInvoked {
		if c.Kernel != nil {
			_ = c.Kernel.Configure(nil)
		} else if snap.cfg != nil {
			_ = snap.cfg.Reload()
			_ = snap.cfg.ApplyEnv()
		}
	}
	if hookInvoked {
		prevTarget := snap.prevWd
		if prevTarget == "" {
			prevTarget = snap.prevCfgCwd
		}
		if hooks := c.Hooks; hooks != nil && prevTarget != "" {
			_, _ = hooks.InvokeContext(ctx, core.HookCwdReload, nil, prevTarget)
		}
	}
}

func (c *CwdExtension) reloadAfterCwdChange(ctx context.Context, cfg *core.Config) error {
	switch {
	case c.ReloadFunc != nil:
		return c.ReloadFunc(ctx)
	case c.Kernel != nil:
		return c.Kernel.Configure(nil)
	case cfg != nil:
		if err := cfg.Reload(); err != nil {
			return err
		}
		return cfg.ApplyEnv()
	default:
		return nil
	}
}

func (c *CwdExtension) resolveTargetCwd(fields []string) (string, error) {
	rawTarget := strings.TrimSpace(strings.Join(fields, " "))
	if len(fields) == 1 {
		rawTarget = fields[0]
	}
	expanded := core.ExpandHomePath(rawTarget)
	if !filepath.IsAbs(expanded) {
		expanded = filepath.Join(c.currentCwd(), expanded)
	}
	absTarget, err := filepath.Abs(expanded)
	if err != nil {
		return "", err
	}
	absTarget = filepath.Clean(absTarget)
	info, err := os.Stat(absTarget)
	if err != nil {
		return "", fmt.Errorf("Verzeichnis nicht erreichbar: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%q ist kein Verzeichnis", absTarget)
	}
	return absTarget, nil
}

func (c *CwdExtension) runCwdCommand(ctx context.Context, args string) (int, error) {
	ui := core.ResolveUI(c.UI)
	fields := core.CommandFieldArgs(ctx, args)
	if len(fields) == 0 {
		ui.Write(c.currentCwd()+"\n", core.WriteOptions{})
		return 0, nil
	}

	absTarget, err := c.resolveTargetCwd(fields)
	if err != nil {
		return 1, err
	}

	snap := c.captureCwdSnapshot()
	if err := os.Chdir(absTarget); err != nil {
		return 1, fmt.Errorf("Arbeitsverzeichnis wechseln fehlgeschlagen: %w", err)
	}

	if snap.cfg != nil {
		snap.cfg.Cwd = absTarget
	}
	if c.Store != nil {
		if err := c.Store.Update("cwd", absTarget); err != nil {
			c.restoreCwdSnapshot(ctx, snap, false, false)
			return 1, err
		}
	}

	if err := c.reloadAfterCwdChange(ctx, snap.cfg); err != nil {
		c.restoreCwdSnapshot(ctx, snap, true, false)
		return 1, err
	}

	if hooks := c.Hooks; hooks != nil {
		if _, err := hooks.InvokeContext(ctx, core.HookCwdReload, nil, absTarget); err != nil {
			c.restoreCwdSnapshot(ctx, snap, true, true)
			return 1, err
		}
	}

	ui.Write(absTarget+"\n", core.WriteOptions{})
	return 0, nil
}

func (c *CwdExtension) cwdCommand() core.Command {
	return core.Command{
		Name:        "cwd",
		Description: "Zeigt das Arbeitsverzeichnis an oder wechselt es (<path>)",
		Run:         c.runCwdCommand,
	}
}

func (c *CwdExtension) onStatuslineItems(call *core.Call) error {
	core.AppendStatusItem(call, Item{
		Title: "cwd",
		Text:  ShortenHome(c.currentCwd()),
	})
	return nil
}

// Plugin liefert das gebündelte cwd-Plugin für die PluginRegistry.
func (c *CwdExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "cwd",
		Meta: core.PluginMeta{
			Description: "System-Prompt-Section cwd und /cwd-Befehl",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After(core.HookAgentSections, -1, c.onAgentSections)
			reg.After(core.HookStatuslineItems, -5, c.onStatuslineItems)
			reg.RegisterCommand(c.cwdCommand())
		},
	}
}
