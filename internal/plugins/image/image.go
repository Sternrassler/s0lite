package image

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Sternrassler/s0lite/assets"
	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

const (
	// PluginName ist der kanonische Name des gebündelten Image-Plugins.
	PluginName    = "s0lite/image"
	maxImageBytes = 32 << 20
)

// Extension stellt /image <pfad>, die System-Prompt-Section "image" sowie die
// zweistufige Refused-Image-Recovery im Hook llm.complete bereit.
type Extension struct {
	Config *core.Config
	Hooks  *core.HookRegistry
	Store  *chat.Store
	Agent  *agent.Agent
	Client *llm.Client
	UI     *core.UI
}

// NewExtension erzeugt eine konfigurierte Image-Extension.
func NewExtension(
	cfg *core.Config,
	hooks *core.HookRegistry,
	store *chat.Store,
	ag *agent.Agent,
	client *llm.Client,
	ui *core.UI,
) *Extension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &Extension{
		Config: cfg,
		Hooks:  hooks,
		Store:  store,
		Agent:  ag,
		Client: client,
		UI:     ui,
	}
}

func (e *Extension) hooks() *core.HookRegistry {
	if e != nil && e.Hooks != nil {
		return e.Hooks
	}
	return core.Hooks
}

func (e *Extension) ui() *core.UI {
	if e != nil && e.UI != nil {
		return e.UI
	}
	return core.DefaultUI
}

func (e *Extension) config() *core.Config {
	if e != nil && e.Config != nil {
		return e.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

func (e *Extension) currentCwd() string {
	if e != nil && e.Config != nil && strings.TrimSpace(e.Config.Cwd) != "" {
		return e.Config.Cwd
	}
	if e != nil && e.Store != nil && strings.TrimSpace(e.Store.Cwd()) != "" {
		return e.Store.Cwd()
	}
	if wd, err := os.Getwd(); err == nil && strings.TrimSpace(wd) != "" {
		return wd
	}
	return "."
}

func supportedImageMIME(path string) (string, bool) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png", true
	case ".jpg", ".jpeg":
		return "image/jpeg", true
	case ".gif":
		return "image/gif", true
	case ".webp":
		return "image/webp", true
	default:
		return "", false
	}
}

func expandImagePath(raw string) string {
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

func (e *Extension) resolvePath(raw string) (string, error) {
	expanded := expandImagePath(raw)
	if expanded == "" {
		return "", errors.New("Verwendung: /image <pfad>")
	}
	if !filepath.IsAbs(expanded) {
		expanded = filepath.Join(e.currentCwd(), expanded)
	}
	abs, err := filepath.Abs(expanded)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

func readLimitedFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%q ist ein Verzeichnis, keine Bilddatei", path)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("Bilddatei %q überschreitet die Maximalgröße (%d MiB)", path, maxBytes>>20)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("Bilddatei %q ist leer", path)
	}
	return data, nil
}

func (e *Extension) attachPart(ctx context.Context, part llm.ContentPart) error {
	if e != nil && e.Agent != nil {
		return e.Agent.Attach(ctx, part)
	}
	_, err := e.hooks().InvokeContext(ctx, "agent.attach", nil, part)
	return err
}

func (e *Extension) runImageCommand(ctx context.Context, args string) (int, error) {
	if h := e.hooks(); h != nil {
		_, _ = h.Invoke("stats.record", nil, "plugin", PluginName, true, 0)
	}
	var rawPath string
	if rawArgs, ok := core.CommandArgsFromContext(ctx); ok {
		rawPath = strings.TrimSpace(strings.Join(rawArgs, " "))
	} else {
		rawPath = strings.TrimSpace(args)
	}
	if rawPath == "" {
		return 1, errors.New("Verwendung: /image <pfad>")
	}

	absPath, err := e.resolvePath(rawPath)
	if err != nil {
		return 1, err
	}
	mime, ok := supportedImageMIME(absPath)
	if !ok {
		return 1, fmt.Errorf("nicht unterstütztes Bildformat %q (erlaubt: png, jpg, jpeg, gif, webp)", filepath.Ext(absPath))
	}

	data, err := readLimitedFile(absPath, maxImageBytes)
	if err != nil {
		return 1, fmt.Errorf("Bild laden fehlgeschlagen: %w", err)
	}

	dataURL := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
	textPart := llm.ContentPart{
		Type: "text",
		Text: fmt.Sprintf("[Image %s]", absPath),
	}
	imgPart := llm.ContentPart{
		Type:     "image_url",
		ImageURL: &llm.ImageURL{URL: dataURL},
	}

	if err := e.attachPart(ctx, textPart); err != nil {
		return 1, err
	}
	if err := e.attachPart(ctx, imgPart); err != nil {
		return 1, err
	}

	e.ui().Write(fmt.Sprintf("Bild angehängt: %s\n", core.SanitizeTerminalText(absPath)), core.WriteOptions{})
	return 0, nil
}

func (e *Extension) loadPromptTemplate() string {
	if cfg := e.config(); cfg != nil {
		if content, err := cfg.Prompt("image"); err == nil && strings.TrimSpace(content) != "" {
			return content
		}
	}
	if content, err := core.Prompt("image"); err == nil && strings.TrimSpace(content) != "" {
		return content
	}
	if raw, err := assets.FS.ReadFile("prompts/image.md"); err == nil && strings.TrimSpace(string(raw)) != "" {
		return string(raw)
	}
	return "See an image: `$S0LITE image <absolute path>`."
}

func (e *Extension) onAgentSections(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	dst, ok := call.Args[0].(*[]agent.Section)
	if !ok || dst == nil {
		return nil
	}
	rendered := strings.TrimRight(e.loadPromptTemplate(), "\r\n")
	if strings.TrimSpace(rendered) == "" {
		return nil
	}
	*dst = append(*dst, agent.Section{
		Name:  "image",
		Text:  rendered,
		Order: 0,
	})
	return nil
}

func (e *Extension) imageCommand() core.Command {
	return core.Command{
		Name:        "image",
		Description: "Hängt eine Bilddatei an die nächste Nachricht an (<pfad>: png, jpg, jpeg, gif, webp)",
		Run:         e.runImageCommand,
	}
}

// RegisterHooks registriert die System-Prompt-Section "image" und die Refused-Image-Recovery.
func (e *Extension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.After("agent.sections", 0, e.onAgentSections)
	hooks.After("llm.complete", -1, e.onLLMComplete)
}

// RegisterCommands registriert /image in cmds.
func (e *Extension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(e.imageCommand())
}

// Register registriert Hooks und Commands der Image-Extension.
func (e *Extension) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	e.RegisterHooks(hooks)
	e.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte Plugin s0lite/image für die PluginRegistry.
func (e *Extension) Plugin() core.Plugin {
	return core.Plugin{
		Name: PluginName,
		Meta: core.PluginMeta{
			Title:       "Image",
			Description: "Bild-Anhänge (/image), System-Prompt-Section und Refused-Image-Recovery",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After("agent.sections", 0, e.onAgentSections)
			reg.After("llm.complete", -1, e.onLLMComplete)
			reg.RegisterCommand(e.imageCommand())
		},
	}
}
