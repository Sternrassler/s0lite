package extensions

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Sternrassler/s0lite/assets"
	"github.com/Sternrassler/s0lite/internal/agent"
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
		hooks = core.Hooks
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
	return resolveExtensionCwd(c.Config, nil)
}

func (c *ContextExtension) loadPromptTemplate() string {
	if cfg := c.config(); cfg != nil {
		if content, err := cfg.Prompt("context"); err == nil && strings.TrimSpace(content) != "" {
			return content
		}
	}
	if content, err := core.Prompt("context"); err == nil && strings.TrimSpace(content) != "" {
		return content
	}
	if raw, err := assets.FS.ReadFile("prompts/context.md"); err == nil {
		return string(raw)
	}
	return "Instructions from AGENTS.md files that apply here. Follow them; later file overrides earlier.\n\n{files}"
}

// Files sammelt alle existierenden AGENTS.md-Dateien nächstgelegener-zuerst je Verzeichnis
// von cwd aufwärts bis /: zuerst Personal(dir)/AGENTS.md, danach (ausschließlich falls
// dir vertraut ist) dir/.s0lite/AGENTS.md und dir/AGENTS.md, mit Personal("/")/AGENTS.md zuletzt.
func (c *ContextExtension) Files(cwd string) []string {
	if strings.TrimSpace(cwd) == "" {
		cwd = c.currentCwd()
	}
	dir := absCleanPath(cwd)
	home := core.Home()
	personalGlobal := absCleanPath(core.Personal("/"))
	isTrusted := newLazyTrustChecker()

	isolated := isContextIsolated(c.config())
	seen := make(map[string]struct{})
	var files []string
	addFile := func(path string) {
		clean := absCleanPath(path)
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
			personalDir := absCleanPath(core.Personal(dir))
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
	for i := len(files) - 1; i >= 0; i-- {
		raw, err := os.ReadFile(files[i])
		if err != nil {
			continue
		}
		content := strings.TrimRight(string(raw), "\r\n")
		blocks = append(blocks, fmt.Sprintf("<file path=\"%s\">\n%s\n</file>", files[i], content))
	}
	if len(blocks) == 0 {
		return ""
	}
	return strings.Join(blocks, "\n\n")
}

func (c *ContextExtension) onAgentSections(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	dst, ok := call.Args[0].(*[]agent.Section)
	if !ok || dst == nil {
		return nil
	}
	filesText := c.Text()
	if strings.TrimSpace(filesText) == "" {
		return nil
	}
	tmpl := strings.TrimRight(c.loadPromptTemplate(), "\r\n")
	rendered := strings.ReplaceAll(tmpl, "{files}", filesText)
	*dst = append(*dst, agent.Section{
		Name:  "context",
		Text:  rendered,
		Order: 0,
	})
	return nil
}

// RegisterHooks registriert die Section "context" am Hook agent.sections.
func (c *ContextExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.After("agent.sections", 0, c.onAgentSections)
}

// Register registriert die Hooks der ContextExtension.
func (c *ContextExtension) Register(hooks *core.HookRegistry, _ *core.CommandRegistry) {
	c.RegisterHooks(hooks)
}

// Plugin liefert das gebündelte context-Plugin für die PluginRegistry.
func (c *ContextExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "context",
		Meta: core.PluginMeta{
			Description: "System-Prompt-Section context aus AGENTS.md-Dateien",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After("agent.sections", 0, c.onAgentSections)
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
