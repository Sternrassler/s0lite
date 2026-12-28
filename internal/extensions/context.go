package extensions

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Sternrassler/s0lite/internal/core"
)

// ContextExtension sammelt anwendbare AGENTS.md-Dateien entlang der Verzeichnishierarchie
// und registriert über "agent.sections" die System-Prompt-Section "context".
type ContextExtension struct {
	Config *core.Config
	Hooks  *core.HookRegistry
}

// NewContextExtension erzeugt eine konfigurierte ContextExtension.
func NewContextExtension(cfg *core.Config, hooks *core.HookRegistry) *ContextExtension {
	if hooks == nil {
		hooks = core.NewHookRegistry()
	}
	return &ContextExtension{
		Config: cfg,
		Hooks:  hooks,
	}
}

func (c *ContextExtension) config() *core.Config {
	if c != nil && c.Config != nil {
		return c.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

func (c *ContextExtension) currentCwd() string {
	return ResolveExtensionCwd(c.Config, nil)
}

func (c *ContextExtension) LoadPromptTemplate() string {
	return LoadPromptTemplate(c.config(), "context", "prompts/context.md", "Instructions from AGENTS.md files that apply here. Follow them; later file overrides earlier.\n\n{files}")
}

// Files sammelt alle existierenden AGENTS.md-Dateien nächstgelegener-zuerst je Verzeichnis
// von cwd aufwärts bis /: zuerst Personal(dir)/AGENTS.md, danach (ausschließlich falls
// dir vertraut ist) dir/.s0lite/AGENTS.md und dir/AGENTS.md, mit Personal("/")/AGENTS.md zuletzt.
func (c *ContextExtension) Files(cwd string) []string {
	if strings.TrimSpace(cwd) == "" {
		cwd = c.currentCwd()
	}
	dir := core.AbsClean(cwd)
	home := core.Home()
	personalGlobal := core.AbsClean(core.Personal("/"))
	isTrusted := core.NewLazyTrustChecker()

	isolated := isContextIsolated(c.config())
	seen := make(map[string]struct{})
	var files []string
	addFile := func(path string) {
		clean := core.AbsClean(path)
		if _, exists := seen[clean]; exists {
			return
		}
		if isExistingFile(clean) {
			seen[clean] = struct{}{}
			files = append(files, clean)
		}
	}

	for {
		if !isolated {
			personalDir := core.AbsClean(core.Personal(dir))
			if personalDir != personalGlobal {
				addFile(filepath.Join(personalDir, "AGENTS.md"))
			}
		}

		if isTrusted(dir) {
			dotS0lite := filepath.Join(dir, ".s0lite")
			if !isSamePath(dotS0lite, home) && isTrustedProjectSubdir(dotS0lite, ".s0lite", isTrusted) {
				cand := filepath.Join(dotS0lite, "AGENTS.md")
				if !isolated || isPathWithinDir(cand, dir) {
					addFile(cand)
				}
			}
			cand := filepath.Join(dir, "AGENTS.md")
			if !isolated || isPathWithinDir(cand, dir) {
				addFile(cand)
			}
		}

		if isolated {
			break
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	if !isolated {
		addFile(filepath.Join(personalGlobal, "AGENTS.md"))
	}
	return files
}

// Text formatiert die gefundenen AGENTS.md-Dateien in umgekehrter Reihenfolge
// (fernster → nächster, nächste Datei zuletzt) als <file path="...">\n...\n</file>.
func (c *ContextExtension) Text() string {
	files := c.Files(c.currentCwd())
	if len(files) == 0 {
		return ""
	}
	blocks := make([]string, 0, len(files))
	for _, file := range slices.Backward(files) {
		raw, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		content := strings.TrimRight(string(raw), "\r\n")
		blocks = append(blocks, fmt.Sprintf("<file path=\"%s\">\n%s\n</file>", file, content))
	}
	if len(blocks) == 0 {
		return ""
	}
	return strings.Join(blocks, "\n\n")
}

func (c *ContextExtension) onAgentSections(call *core.Call) error {
	appendRenderedSection(call, "context", 0, c.LoadPromptTemplate(), "{files}", c.Text())
	return nil
}

// Plugin liefert das gebündelte context-Plugin für die PluginRegistry.
func (c *ContextExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "context",
		Meta: core.PluginMeta{
			Description: "System-Prompt-Section context aus AGENTS.md-Dateien",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After(core.HookAgentSections, 0, c.onAgentSections)
		},
	}
}

func isContextIsolated(cfg *core.Config) bool {
	if raw := strings.TrimSpace(strings.ToLower(os.Getenv("S0LITE_ISOLATE"))); raw != "" {
		switch raw {
		case "1", "true", "yes", "on":
			return true
		case "0", "false", "no", "off":
			return false
		}
	}
	if cfg != nil {
		if v, ok := cfg.Get("context", "isolate"); ok {
			if b, ok := v.(bool); ok {
				return b
			}
		}
	}
	return false
}
