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
	if ui == nil {
		ui = core.DefaultUI
	}
	return &CwdExtension{
		Config: cfg,
		Hooks:  hooks,
		Kernel: kernel,
		Store:  store,
		UI:     ui,
	}
}

func (c *CwdExtension) hooks() *core.HookRegistry {
	if c != nil && c.Hooks != nil {
		return c.Hooks
	}
	return nil
}

func (c *CwdExtension) ui() *core.UI {
	if c == nil {
		return core.DefaultUI
	}
	return core.ResolveUI(c.UI)
}

func (c *CwdExtension) config() *core.Config {
	if c == nil {
		return core.ResolveConfig(nil, nil)
	}
	return core.ResolveConfig(c.Config, nil)
}

func (c *CwdExtension) currentCwd() string {
	if wd, err := os.Getwd(); err == nil && strings.TrimSpace(wd) != "" {
		return wd
	}
	if cfg := c.config(); cfg != nil && strings.TrimSpace(cfg.Cwd) != "" {
		return cfg.Cwd
	}
	return "."
}

func (c *CwdExtension) LoadPromptTemplate() string {
	return LoadPromptTemplate(c.config(), "cwd", "prompts/cwd.md", "Working directory, your shell starts here: {cwd}")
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

func (c *CwdExtension) runCwdCommand(ctx context.Context, args string) (int, error) {
	ui := c.ui()
	fields := core.CommandFieldArgs(ctx, args)
	if len(fields) == 0 {
		ui.Write(c.currentCwd()+"\n", core.WriteOptions{})
		return 0, nil
	}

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
		return 1, err
	}
	absTarget = filepath.Clean(absTarget)

	info, err := os.Stat(absTarget)
	if err != nil {
		return 1, fmt.Errorf("Verzeichnis nicht erreichbar: %w", err)
	}
	if !info.IsDir() {
		return 1, fmt.Errorf("%q ist kein Verzeichnis", absTarget)
	}

	prevWd, wdErr := os.Getwd()
	cfg := c.config()
	var prevCfgCwd string
	if cfg != nil {
		prevCfgCwd = cfg.Cwd
	}
	var prevStoreCwd string
	hasPrevStoreCwd := false
	if c.Store != nil {
		prevStoreCwd = c.Store.Cwd()
		hasPrevStoreCwd = true
	}

	rollback := func(reloadInvoked, hookInvoked bool) {
		if wdErr == nil && prevWd != "" {
			_ = os.Chdir(prevWd)
		}
		if cfg != nil {
			cfg.Cwd = prevCfgCwd
		}
		if hasPrevStoreCwd {
			if prevStoreCwd != "" {
				_ = c.Store.Update("cwd", prevStoreCwd)
			} else {
				_ = c.Store.Update("cwd", nil)
			}
		}
		if reloadInvoked {
			if c.Kernel != nil {
				_ = c.Kernel.Configure(nil)
			} else if cfg != nil {
				_ = cfg.Reload()
				_ = cfg.ApplyEnv()
			}
		}
		if hookInvoked {
			prevTarget := prevWd
			if prevTarget == "" {
				prevTarget = prevCfgCwd
			}
			if hooks := c.hooks(); hooks != nil && prevTarget != "" {
				_, _ = hooks.InvokeContext(ctx, core.HookCwdReload, nil, prevTarget)
			}
		}
	}

	if err := os.Chdir(absTarget); err != nil {
		return 1, fmt.Errorf("Arbeitsverzeichnis wechseln fehlgeschlagen: %w", err)
	}

	if cfg != nil {
		cfg.Cwd = absTarget
	}
	if c.Store != nil {
		if err := c.Store.Update("cwd", absTarget); err != nil {
			rollback(false, false)
			return 1, err
		}
	}

	switch {
	case c.ReloadFunc != nil:
		if err := c.ReloadFunc(ctx); err != nil {
			rollback(true, false)
			return 1, err
		}
	case c.Kernel != nil:
		if err := c.Kernel.Configure(nil); err != nil {
			rollback(true, false)
			return 1, err
		}
	case cfg != nil:
		if err := cfg.Reload(); err != nil {
			rollback(true, false)
			return 1, err
		}
		if err := cfg.ApplyEnv(); err != nil {
			rollback(true, false)
			return 1, err
		}
	}

	if hooks := c.hooks(); hooks != nil {
		if _, err := hooks.InvokeContext(ctx, core.HookCwdReload, nil, absTarget); err != nil {
			rollback(true, true)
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
