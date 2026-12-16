package extensions

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/Sternrassler/s0lite/internal/core"
)

// HeaderExtension gibt nach "kernel.start" den Session-Header aus und stellt
// Hierarchy(full) zur Wiederverwendung durch /info und /init bereit.
type HeaderExtension struct {
	Config  *core.Config
	Hooks   *core.HookRegistry
	Plugins *core.PluginRegistry
	UI      *core.UI
	Context *ContextExtension
	Skills  *SkillsExtension
}

// NewHeaderExtension erzeugt eine konfigurierte HeaderExtension.
func NewHeaderExtension(
	cfg *core.Config,
	hooks *core.HookRegistry,
	plugins *core.PluginRegistry,
	ui *core.UI,
	ctxExt *ContextExtension,
	skillsExt *SkillsExtension,
) *HeaderExtension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &HeaderExtension{
		Config:  cfg,
		Hooks:   hooks,
		Plugins: plugins,
		UI:      ui,
		Context: ctxExt,
		Skills:  skillsExt,
	}
}

func (h *HeaderExtension) hooks() *core.HookRegistry {
	if h != nil && h.Hooks != nil {
		return h.Hooks
	}
	return core.Hooks
}

func (h *HeaderExtension) ui() *core.UI {
	if h != nil && h.UI != nil {
		return h.UI
	}
	return core.DefaultUI
}

func (h *HeaderExtension) config() *core.Config {
	if h != nil && h.Config != nil {
		return h.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

func (h *HeaderExtension) currentCwd() string {
	return resolveExtensionCwd(h.Config, nil)
}

func hasConfigFiles(dir string) bool {
	return isExistingFile(filepath.Join(dir, "config.json")) || isExistingFile(filepath.Join(dir, ".env"))
}

func cwdHasOwnRoot(cwd string) bool {
	cleanCwd := absCleanPath(cwd)
	if isExistingDir(core.Personal(cleanCwd)) {
		return true
	}
	dotS0lite := filepath.Join(cleanCwd, ".s0lite")
	if !isSamePath(dotS0lite, core.Home()) && isExistingDir(dotS0lite) {
		isTrusted := newLazyTrustChecker()
		if isTrusted(cleanCwd) {
			return true
		}
	}
	return false
}

// Hierarchy liefert die Liste aller Config-Roots (mit ~-Kürzung für Home) und
// Kennzeichnung "(read)" bzw. "(read-write)" für cfg.Closest().
func (h *HeaderExtension) Hierarchy(full bool) []string {
	cfg := h.config()
	cwd := h.currentCwd()

	closest := absCleanPath(core.Personal("/"))
	if cfg != nil {
		closest = absCleanPath(cfg.Closest())
	}

	seen := make(map[string]struct{})
	var roots []string
	addRoot := func(r string) {
		clean := absCleanPath(r)
		if _, exists := seen[clean]; exists {
			return
		}
		seen[clean] = struct{}{}
		roots = append(roots, clean)
	}

	if cfg != nil && strings.TrimSpace(cfg.LocalDir) != "" {
		addRoot(cfg.LocalDir)
	}
	for _, r := range core.Roots(cwd, false) {
		cleanR := absCleanPath(r)
		if full || isSamePath(cleanR, closest) || hasConfigFiles(cleanR) {
			addRoot(cleanR)
		}
	}
	if closest != "" {
		addRoot(closest)
	}

	out := make([]string, 0, len(roots))
	for _, r := range roots {
		label := core.SanitizeTerminalText(shortenHome(r))
		if isSamePath(r, closest) {
			label += " (read-write)"
		} else {
			label += " (read)"
		}
		out = append(out, label)
	}
	return out
}

func (h *HeaderExtension) contextExtension() *ContextExtension {
	if h != nil && h.Context != nil {
		if h.Context.Config == nil {
			cp := *h.Context
			cp.Config = h.config()
			return &cp
		}
		return h.Context
	}
	return NewContextExtension(h.config(), h.hooks())
}

func (h *HeaderExtension) skillsExtension() *SkillsExtension {
	if h != nil && h.Skills != nil {
		return h.Skills
	}
	return NewSkillsExtension(h.config(), h.hooks(), h.Plugins)
}

func (h *HeaderExtension) onKernelStart(_ *core.Call) error {
	ui := h.ui()
	cwd := h.currentCwd()

	ui.Write(fmt.Sprintf("s0lite %s\n", core.SanitizeTerminalText(core.Version)), core.WriteOptions{Bold: true})
	ui.Write(fmt.Sprintf("CWD: %s\n", core.SanitizeTerminalText(shortenHome(cwd))), core.WriteOptions{Color: "muted"})

	if untrusted, err := untrustedProjectDirs(cwd); err == nil && len(untrusted) > 0 {
		shortDirs := make([]string, len(untrusted))
		for i, dir := range untrusted {
			shortDirs[i] = core.SanitizeTerminalText(shortenHome(dir))
		}
		ui.Write(fmt.Sprintf("▲ Untrusted: %s — run /trust\n", strings.Join(shortDirs, ", ")), core.WriteOptions{Color: "warning"})
	}

	configs := h.Hierarchy(false)
	if len(configs) > 0 {
		ui.Write("Configs:\n", core.WriteOptions{Color: "muted"})
		for _, line := range configs {
			safeLine := core.SanitizeTerminalText(line)
			if strings.HasSuffix(safeLine, " (read-write)") {
				ui.Write("  "+safeLine+"\n", core.WriteOptions{Color: "highlight", Bold: true})
			} else {
				ui.Write("  "+safeLine+"\n", core.WriteOptions{Color: "muted"})
			}
		}
	}

	if !cwdHasOwnRoot(cwd) {
		ui.Write("  Tip: run /init to create a local config/skills folder\n", core.WriteOptions{Color: "muted"})
	}

	ctxFiles := h.contextExtension().Files(cwd)
	if len(ctxFiles) > 0 {
		ui.Write("Context:\n", core.WriteOptions{Color: "muted"})
		for i := len(ctxFiles) - 1; i >= 0; i-- {
			ui.Write("  "+core.SanitizeTerminalText(shortenHome(ctxFiles[i]))+"\n", core.WriteOptions{Color: "muted"})
		}
	}

	builtin, custom := h.skillsExtension().Counts()
	ui.Write(fmt.Sprintf("Skills: %d built-in, %d custom\n", builtin, custom), core.WriteOptions{Color: "muted"})
	ui.Write("Run /info for full diagnostics\n", core.WriteOptions{Color: "muted"})
	return nil
}

// RegisterHooks registriert den After-Hook auf "kernel.start".
func (h *HeaderExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.After("kernel.start", 0, h.onKernelStart)
}

// Register registriert die Hooks der HeaderExtension.
func (h *HeaderExtension) Register(hooks *core.HookRegistry, _ *core.CommandRegistry) {
	h.RegisterHooks(hooks)
}

// Plugin liefert das gebündelte header-Plugin für die PluginRegistry.
func (h *HeaderExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "header",
		Meta: core.PluginMeta{
			Description: "Session-Header nach kernel.start und Config-Root-Hierarchie",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After("kernel.start", 0, h.onKernelStart)
		},
	}
}
