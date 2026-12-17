package extensions

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Sternrassler/s0lite/assets"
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
		hooks = core.Hooks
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
	return core.Hooks
}

func (c *CwdExtension) ui() *core.UI {
	if c != nil && c.UI != nil {
		return c.UI
	}
	return core.DefaultUI
}

func (c *CwdExtension) config() *core.Config {
	if c != nil && c.Config != nil {
		return c.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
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

func (c *CwdExtension) loadPromptTemplate() string {
	if cfg := c.config(); cfg != nil {
		if content, err := cfg.Prompt("cwd"); err == nil && strings.TrimSpace(content) != "" {
			return content
		}
	}
	if content, err := core.Prompt("cwd"); err == nil && strings.TrimSpace(content) != "" {
		return content
	}
	if raw, err := assets.FS.ReadFile("prompts/cwd.md"); err == nil {
		return string(raw)
	}
	return "Working directory, your shell starts here: {cwd}"
}

func (c *CwdExtension) onAgentSections(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	dst, ok := call.Args[0].(*[]agent.Section)
	if !ok || dst == nil {
		return nil
	}
	tmpl := strings.TrimRight(c.loadPromptTemplate(), "\r\n")
	rendered := strings.ReplaceAll(tmpl, "{cwd}", c.currentCwd())
	*dst = append(*dst, agent.Section{
		Name:  "cwd",
		Text:  rendered,
		Order: -1,
	})
	return nil
}

func expandCwdPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "~" || strings.HasPrefix(trimmed, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if trimmed == "~" {
				return home
			}
			return filepath.Join(home, trimmed[2:])
		}
	}
	return trimmed
}

func (c *CwdExtension) runCwdCommand(ctx context.Context, args string) (int, error) {
	ui := c.ui()
	fields := commandFieldArgs(ctx, args)
	if len(fields) == 0 {
		ui.Write(c.currentCwd()+"\n", core.WriteOptions{})
		return 0, nil
	}

	rawTarget := strings.TrimSpace(strings.Join(fields, " "))
	if len(fields) == 1 {
		rawTarget = fields[0]
	}
	expanded := expandCwdPath(rawTarget)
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
				_, _ = hooks.InvokeContext(ctx, "cwd.reload", nil, prevTarget)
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

	if c.ReloadFunc != nil {
		if err := c.ReloadFunc(ctx); err != nil {
			rollback(true, false)
			return 1, err
		}
	} else if c.Kernel != nil {
		if err := c.Kernel.Configure(nil); err != nil {
			rollback(true, false)
			return 1, err
		}
	} else if cfg != nil {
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
		if _, err := hooks.InvokeContext(ctx, "cwd.reload", nil, absTarget); err != nil {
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
	appendStatuslineItem(call, Item{
		Title: "cwd",
		Text:  shortenHome(c.currentCwd()),
	})
	return nil
}

// RegisterHooks registriert die Section "cwd" am Hook agent.sections (Order -1)
// sowie das Statusline-Item "cwd" an statusline.items (Order -5).
func (c *CwdExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.After("agent.sections", -1, c.onAgentSections)
	hooks.After("statusline.items", -5, c.onStatuslineItems)
}

// RegisterCommands registriert /cwd in cmds.
func (c *CwdExtension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(c.cwdCommand())
}

// Register registriert Hooks und Commands der CwdExtension.
func (c *CwdExtension) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	c.RegisterHooks(hooks)
	c.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte cwd-Plugin für die PluginRegistry.
func (c *CwdExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "cwd",
		Meta: core.PluginMeta{
			Description: "System-Prompt-Section cwd und /cwd-Befehl",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After("agent.sections", -1, c.onAgentSections)
			reg.After("statusline.items", -5, c.onStatuslineItems)
			reg.RegisterCommand(c.cwdCommand())
		},
	}
}
