package extensions

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

// InfoSection beschreibt einen benannten Abschnitt der /info-Diagnoseausgabe
// (Type-Alias für core.InfoSection zur Abwärtskompatibilität).
type InfoSection = core.InfoSection

// InfoExtension stellt den Diagnosebefehl /info sowie den erweiterbaren Hook
// "extensions.info.info" bereit.
type InfoExtension struct {
	Config          *core.Config
	Hooks           *core.HookRegistry
	Plugins         *core.PluginRegistry
	Store           *chat.Store
	Client          *llm.Client
	UI              *core.UI
	Header          *HeaderExtension
	Context         *ContextExtension
	Skills          *SkillsExtension
	Model           *ModelExtension
	ExecutableFunc  func() (string, error)
	CommandPathFunc func() string
	SessionSocket   string
}

// NewInfoExtension erzeugt eine konfigurierte InfoExtension.
func NewInfoExtension(
	cfg *core.Config,
	hooks *core.HookRegistry,
	plugins *core.PluginRegistry,
	store *chat.Store,
	client *llm.Client,
	ui *core.UI,
	header *HeaderExtension,
	ctxExt *ContextExtension,
	skillsExt *SkillsExtension,
	modelExt *ModelExtension,
) *InfoExtension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &InfoExtension{
		Config:  cfg,
		Hooks:   hooks,
		Plugins: plugins,
		Store:   store,
		Client:  client,
		UI:      ui,
		Header:  header,
		Context: ctxExt,
		Skills:  skillsExt,
		Model:   modelExt,
	}
}

func (i *InfoExtension) hooks() *core.HookRegistry {
	if i != nil && i.Hooks != nil {
		return i.Hooks
	}
	return core.Hooks
}

func (i *InfoExtension) plugins() *core.PluginRegistry {
	if i != nil && i.Plugins != nil {
		return i.Plugins
	}
	return core.Plugins
}

func (i *InfoExtension) ui() *core.UI {
	if i != nil && i.UI != nil {
		return i.UI
	}
	return core.DefaultUI
}

func (i *InfoExtension) config() *core.Config {
	if i != nil && i.Config != nil {
		return i.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

func (i *InfoExtension) currentCwd() string {
	return resolveExtensionCwd(i.Config, nil)
}

func (i *InfoExtension) commandPath() string {
	if i != nil && i.CommandPathFunc != nil {
		return i.CommandPathFunc()
	}
	return core.CommandPath()
}

func (i *InfoExtension) headerExt(cfg *core.Config) *HeaderExtension {
	if i != nil && i.Header != nil {
		if i.Header.Config == nil {
			cp := *i.Header
			cp.Config = cfg
			return &cp
		}
		return i.Header
	}
	return NewHeaderExtension(cfg, i.hooks(), i.plugins(), i.ui(), i.Context, i.Skills)
}

func (i *InfoExtension) contextExt(cfg *core.Config) *ContextExtension {
	if i != nil && i.Context != nil {
		if i.Context.Config == nil {
			cp := *i.Context
			cp.Config = cfg
			return &cp
		}
		return i.Context
	}
	return NewContextExtension(cfg, i.hooks())
}

func (i *InfoExtension) skillsExt(cfg *core.Config) *SkillsExtension {
	if i != nil && i.Skills != nil {
		return i.Skills
	}
	return NewSkillsExtension(cfg, i.hooks(), i.plugins())
}

func (i *InfoExtension) modelExt(cfg *core.Config) *ModelExtension {
	if i != nil && i.Model != nil {
		return i.Model
	}
	return NewModelExtension(cfg, i.hooks(), i.Client, i.ui())
}

func filterNonEmptySections(sections []InfoSection) []InfoSection {
	out := make([]InfoSection, 0, len(sections))
	for _, sec := range sections {
		lines := make([]string, 0, len(sec.Lines))
		for _, line := range sec.Lines {
			cleaned := core.SanitizeTerminalText(line)
			if strings.TrimSpace(cleaned) != "" {
				lines = append(lines, cleaned)
			}
		}
		if len(lines) == 0 {
			continue
		}
		out = append(out, InfoSection{
			Title: strings.TrimSpace(core.SanitizeTerminalText(sec.Title)),
			Lines: lines,
		})
	}
	return out
}

// Collect sammelt alle Diagnose-Abschnitte und führt den Hook "extensions.info.info" aus.
func (i *InfoExtension) Collect(ctx context.Context) ([]InfoSection, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := i.config()
	cwd := i.currentCwd()

	exeFn := os.Executable
	if i != nil && i.ExecutableFunc != nil {
		exeFn = i.ExecutableFunc
	}
	var envLines []string
	envLines = append(envLines, fmt.Sprintf("Version: s0lite %s (%s)", core.Version, runtime.Version()))
	if exe, err := exeFn(); err == nil && strings.TrimSpace(exe) != "" {
		envLines = append(envLines, fmt.Sprintf("Binary: %s", exe))
	}
	envLines = append(envLines, fmt.Sprintf("Command: %s", i.commandPath()))
	envLines = append(envLines, fmt.Sprintf("CWD: %s", cwd))

	sections := []InfoSection{
		{Title: "System", Lines: envLines},
	}

	var sessionLines []string
	if i != nil && i.Store != nil && strings.TrimSpace(i.Store.ID()) != "" {
		chatLine := "Chat ID: " + i.Store.ID()
		if i.Store.Isolated() {
			chatLine += " (isolated)"
		}
		sessionLines = append(sessionLines, chatLine)
	}
	socket := ""
	if i != nil {
		socket = strings.TrimSpace(i.SessionSocket)
	}
	if socket != "" {
		sessionLines = append(sessionLines, "Session socket: "+socket)
	}
	sessionIdx := -1
	if len(sessionLines) > 0 {
		sessionIdx = len(sections)
		sections = append(sections, InfoSection{Title: "Session", Lines: sessionLines})
	}

	if cur, err := i.modelExt(cfg).Current(ctx); err == nil {
		var modelLines []string
		if strings.TrimSpace(cur.Provider.Name) != "" {
			modelLines = append(modelLines, "Provider: "+cur.Provider.Name)
		}
		if strings.TrimSpace(cur.Model) != "" {
			modelLines = append(modelLines, "Model: "+cur.Model)
		}
		if len(modelLines) > 0 {
			sections = append(sections, InfoSection{Title: "Model", Lines: modelLines})
		}
	}

	if hierarchy := i.headerExt(cfg).Hierarchy(true); len(hierarchy) > 0 {
		sections = append(sections, InfoSection{Title: "Config roots", Lines: hierarchy})
	}

	if untrusted, err := untrustedProjectDirs(cwd); err == nil && len(untrusted) > 0 {
		sections = append(sections, InfoSection{Title: "Untrusted", Lines: untrusted})
	}

	if ctxFiles := i.contextExt(cfg).Files(cwd); len(ctxFiles) > 0 {
		ordered := make([]string, 0, len(ctxFiles))
		for idx := len(ctxFiles) - 1; idx >= 0; idx-- {
			ordered = append(ordered, ctxFiles[idx])
		}
		sections = append(sections, InfoSection{Title: "Context", Lines: ordered})
	}

	if reg := i.plugins(); reg != nil {
		found := reg.Found(cwd)
		if len(found) > 0 {
			pluginLines := make([]string, 0, len(found))
			for _, p := range found {
				status := "off"
				if reg.Enabled(p, cfg) {
					status = "on"
				}
				line := fmt.Sprintf("%s (%s)", p.Name, status)
				if p.Path != "" {
					line += " — " + p.Path
				} else if p.Bundled {
					line += " (bundled)"
				}
				pluginLines = append(pluginLines, line)
			}
			sections = append(sections, InfoSection{Title: "Plugins", Lines: pluginLines})
		}
	}

	if skills := i.skillsExt(cfg).Skills(); len(skills) > 0 {
		skillLines := make([]string, 0, len(skills))
		for _, sk := range skills {
			skillLines = append(skillLines, fmt.Sprintf("%s — %s", sk.Name, sk.Path))
		}
		sections = append(sections, InfoSection{Title: "Skills", Lines: skillLines})
	}

	hookExtras := make(map[string]any)
	res, err := i.hooks().InvokeContext(ctx, "extensions.info.info", func(_ context.Context, _ *core.Call) (any, error) {
		return &sections, nil
	}, &sections, hookExtras)
	if err != nil {
		return nil, err
	}

	if sock, ok := hookExtras["session_socket"].(string); ok {
		sock = strings.TrimSpace(sock)
		if sock != "" && sock != socket {
			sockLine := "Session socket: " + sock
			if sessionIdx >= 0 {
				sections[sessionIdx].Lines = append(sections[sessionIdx].Lines, sockLine)
			} else {
				sections = append(sections, InfoSection{Title: "Session", Lines: []string{sockLine}})
			}
		}
	}

	switch extra := res.(type) {
	case []InfoSection:
		sections = append(sections, extra...)
	case InfoSection:
		sections = append(sections, extra)
	case string:
		if strings.TrimSpace(extra) != "" {
			sections = append(sections, InfoSection{Title: "Extra", Lines: []string{extra}})
		}
	case []string:
		if len(extra) > 0 {
			sections = append(sections, InfoSection{Title: "Extra", Lines: extra})
		}
	}

	return filterNonEmptySections(sections), nil
}

func (i *InfoExtension) runInfoCommand(ctx context.Context, _ string) (int, error) {
	sections, err := i.Collect(ctx)
	if err != nil {
		return 1, err
	}
	ui := i.ui()
	for idx, sec := range sections {
		if idx > 0 {
			ui.Write("\n", core.WriteOptions{})
		}
		title := core.SanitizeTerminalText(sec.Title)
		if title != "" {
			ui.Write(title+":\n", core.WriteOptions{Bold: true})
			for _, line := range sec.Lines {
				ui.Write("  "+core.SanitizeTerminalText(line)+"\n", core.WriteOptions{})
			}
		} else {
			for _, line := range sec.Lines {
				ui.Write(core.SanitizeTerminalText(line)+"\n", core.WriteOptions{})
			}
		}
	}
	return 0, nil
}

func (i *InfoExtension) infoCommand() core.Command {
	return core.Command{
		Name:        "info",
		Description: "Zeigt Versions-, Konfigurations-, Plugin-, Skill- und Diagnoseinformationen",
		Run:         i.runInfoCommand,
	}
}

// RegisterCommands registriert /info in cmds.
func (i *InfoExtension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(i.infoCommand())
}

// Register registriert Commands der InfoExtension.
func (i *InfoExtension) Register(_ *core.HookRegistry, cmds *core.CommandRegistry) {
	i.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte info-Plugin für die PluginRegistry.
func (i *InfoExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "info",
		Meta: core.PluginMeta{
			Description: "Diagnose-Befehl /info mit erweiterbarem Info-Hook",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.RegisterCommand(i.infoCommand())
		},
	}
}
