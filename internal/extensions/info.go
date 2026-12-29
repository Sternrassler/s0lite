package extensions

import (
	"context"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"os"
	"runtime"
	"slices"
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
		hooks = core.NewHookRegistry()
	}
	ui = core.ResolveUI(ui)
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

func (i *InfoExtension) currentCwd() string {
	return ResolveExtensionCwd(i.Config, nil)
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
	return NewHeaderExtension(cfg, i.Hooks, i.Plugins, core.ResolveUI(i.UI), i.Context, i.Skills)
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
	return NewContextExtension(cfg, i.Hooks)
}

func (i *InfoExtension) skillsExt(cfg *core.Config) *SkillsExtension {
	if i != nil && i.Skills != nil {
		return i.Skills
	}
	return NewSkillsExtension(cfg, i.Hooks, i.Plugins)
}

func (i *InfoExtension) modelExt(cfg *core.Config) *ModelExtension {
	if i != nil && i.Model != nil {
		return i.Model
	}
	return NewModelExtension(cfg, i.Hooks, i.Client, core.ResolveUI(i.UI))
}

func filterNonEmptySections(sections []InfoSection) []InfoSection {
	out := make([]InfoSection, 0, len(sections))
	for _, sec := range sections {
		lines := make([]string, 0, len(sec.Lines))
		for _, line := range sec.Lines {
			cleaned := termtext.SanitizeTerminalText(line)
			if strings.TrimSpace(cleaned) != "" {
				lines = append(lines, cleaned)
			}
		}
		if len(lines) == 0 {
			continue
		}
		out = append(out, InfoSection{
			Title: strings.TrimSpace(termtext.SanitizeTerminalText(sec.Title)),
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
	cfg := core.ResolveConfig(i.Config, nil)
	cwd := i.currentCwd()

	exeFn := os.Executable
	if i != nil && i.ExecutableFunc != nil {
		exeFn = i.ExecutableFunc
	}
	var envLines []string
	envLines = append(envLines, fmt.Sprintf("Version: s0lite %s (%s)", core.Version, runtime.Version()))
	if exe, err := exeFn(); err == nil && strings.TrimSpace(exe) != "" {
		envLines = append(envLines, "Binary: "+exe)
	}
	envLines = append(envLines, "Command: "+i.commandPath())
	envLines = append(envLines, "CWD: "+cwd)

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

	if untrusted := untrustedProjectDirs(cwd); len(untrusted) > 0 {
		sections = append(sections, InfoSection{Title: "Untrusted", Lines: untrusted})
	}

	if ctxFiles := i.contextExt(cfg).Files(cwd); len(ctxFiles) > 0 {
		ordered := make([]string, 0, len(ctxFiles))
		for _, ctxFile := range slices.Backward(ctxFiles) {
			ordered = append(ordered, ctxFile)
		}
		sections = append(sections, InfoSection{Title: "Context", Lines: ordered})
	}

	sections = i.appendPluginsAndSkillsSections(sections, cfg, cwd)

	hookExtras := make(map[string]any)
	res, err := i.Hooks.InvokeContext(ctx, core.HookExtensionsInfo, func(_ context.Context, _ *core.Call) (any, error) {
		return &sections, nil
	}, &sections, hookExtras)
	if err != nil {
		return nil, err
	}

	sections = appendHookSessionSocket(sections, sessionIdx, socket, hookExtras)
	sections = appendExtraInfoSections(sections, res)
	return filterNonEmptySections(sections), nil
}

func (i *InfoExtension) appendPluginsAndSkillsSections(sections []InfoSection, cfg *core.Config, cwd string) []InfoSection {
	if reg := i.Plugins; reg != nil {
		if found := reg.Found(cwd); len(found) > 0 {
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
	return sections
}

func appendHookSessionSocket(sections []InfoSection, sessionIdx int, socket string, hookExtras map[string]any) []InfoSection {
	sock, ok := hookExtras["session_socket"].(string)
	if !ok {
		return sections
	}
	sock = strings.TrimSpace(sock)
	if sock == "" || sock == socket {
		return sections
	}
	sockLine := "Session socket: " + sock
	if sessionIdx >= 0 {
		sections[sessionIdx].Lines = append(sections[sessionIdx].Lines, sockLine)
		return sections
	}
	return append(sections, InfoSection{Title: "Session", Lines: []string{sockLine}})
}

func appendExtraInfoSections(sections []InfoSection, res any) []InfoSection {
	switch extra := res.(type) {
	case []InfoSection:
		return append(sections, extra...)
	case InfoSection:
		return append(sections, extra)
	case string:
		if strings.TrimSpace(extra) != "" {
			return append(sections, InfoSection{Title: "Extra", Lines: []string{extra}})
		}
	case []string:
		if len(extra) > 0 {
			return append(sections, InfoSection{Title: "Extra", Lines: extra})
		}
	}
	return sections
}

func (i *InfoExtension) runInfoCommand(ctx context.Context, _ string) (int, error) {
	sections, err := i.Collect(ctx)
	if err != nil {
		return 1, err
	}
	ui := core.ResolveUI(i.UI)
	for idx, sec := range sections {
		if idx > 0 {
			ui.Write("\n", core.WriteOptions{})
		}
		title := termtext.SanitizeTerminalText(sec.Title)
		if title != "" {
			ui.Write(title+":\n", core.WriteOptions{Bold: true})
			for _, line := range sec.Lines {
				ui.Write("  "+termtext.SanitizeTerminalText(line)+"\n", core.WriteOptions{})
			}
		} else {
			for _, line := range sec.Lines {
				ui.Write(termtext.SanitizeTerminalText(line)+"\n", core.WriteOptions{})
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

// Plugin liefert das gebündelte info-Plugin für die PluginRegistry.
func (i *InfoExtension) Plugin() core.Plugin {
	return newCommandPlugin("info", "Diagnose-Befehl /info mit erweiterbarem Info-Hook", i.infoCommand())
}
