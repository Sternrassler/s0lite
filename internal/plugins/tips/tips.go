package tips

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/assets"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
)

const (
	// PluginName ist der kanonische Name des gebündelten Tips-Plugins.
	PluginName = "s0lite/tips"
	// RotateSeconds ist das Rotationsintervall in Sekunden.
	RotateSeconds = 10
)

// Extension lädt Tipps aus Config-Roots, aktiven Plugin-Ordnern und assets/tips.txt,
// rotiert sie alle 10s im Hook progress.rows und stellt /tips bereit.
type Extension struct {
	Config  *core.Config
	Hooks   *core.HookRegistry
	Plugins *core.PluginRegistry
	UI      *core.UI
	Now     func() time.Time
}

// NewExtension erzeugt eine konfigurierte Tips-Extension.
func NewExtension(cfg *core.Config, hooks *core.HookRegistry, plugins *core.PluginRegistry, ui *core.UI) *Extension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if plugins == nil {
		plugins = core.Plugins
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &Extension{
		Config:  cfg,
		Hooks:   hooks,
		Plugins: plugins,
		UI:      ui,
		Now:     time.Now,
	}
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

func (e *Extension) plugins() *core.PluginRegistry {
	if e != nil && e.Plugins != nil {
		return e.Plugins
	}
	return core.Plugins
}

func (e *Extension) now() time.Time {
	if e != nil && e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func isPersonalRootPath(root string) bool {
	personalBase := filepath.Clean(filepath.Join(core.Home(), "config"))
	cleanRoot := filepath.Clean(root)
	if cleanRoot == personalBase {
		return true
	}
	rel, err := filepath.Rel(personalBase, cleanRoot)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func resolveTrustedRoot(root string) (string, bool) {
	absRoot := filepath.Clean(root)
	if a, err := filepath.Abs(absRoot); err == nil {
		absRoot = filepath.Clean(a)
	}
	if isPersonalRootPath(absRoot) {
		return absRoot, true
	}
	v, err := core.Trust(filepath.Dir(absRoot))
	if err != nil || v == nil || !*v {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", false
	}
	canon := filepath.Clean(resolved)
	if filepath.Base(canon) != ".s0lite" {
		return "", false
	}
	cv, err := core.Trust(filepath.Dir(canon))
	if err != nil || cv == nil || !*cv {
		return "", false
	}
	return canon, true
}

func appendTipsFromContent(raw string, seen map[string]struct{}, dst []string) []string {
	normalized := strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n")
	for _, line := range strings.Split(normalized, "\n") {
		trimmed := strings.TrimSpace(core.SanitizeTerminalText(line))
		if trimmed == "" {
			continue
		}
		if _, exists := seen[trimmed]; exists {
			continue
		}
		seen[trimmed] = struct{}{}
		dst = append(dst, trimmed)
	}
	return dst
}

func appendTipsFromFile(path string, seen map[string]struct{}, dst []string) []string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return dst
	}
	return appendTipsFromContent(string(raw), seen, dst)
}

// Tips lädt tips.txt aus allen Config-Roots (LocalDir, core.Roots nächster zuerst unter
// Trust-Regeln), aktivierten Plugin-Ordnern und eingebetteter assets/tips.txt,
// trimmt alle Zeilen und dedupliziert unter Erhalt der Reihenfolge.
func (e *Extension) Tips() []string {
	cfg := e.config()
	cwd := ""
	localDir := ""
	if cfg != nil {
		cwd = cfg.Cwd
		localDir = cfg.LocalDir
	}
	if strings.TrimSpace(cwd) == "" {
		if wd, err := os.Getwd(); err == nil {
			cwd = wd
		}
	}

	seen := make(map[string]struct{})
	var out []string

	if strings.TrimSpace(localDir) != "" {
		out = appendTipsFromFile(filepath.Join(localDir, "tips.txt"), seen, out)
	}

	for _, root := range core.Roots(cwd, false) {
		safeRoot, ok := resolveTrustedRoot(root)
		if !ok {
			continue
		}
		out = appendTipsFromFile(filepath.Join(safeRoot, "tips.txt"), seen, out)
	}

	for _, dir := range e.plugins().Folders("") {
		out = appendTipsFromFile(filepath.Join(dir, "tips.txt"), seen, out)
	}

	if raw, err := assets.FS.ReadFile("tips.txt"); err == nil {
		out = appendTipsFromContent(string(raw), seen, out)
	}

	return out
}

// TipAt wählt deterministisch den Tipp für den Zeitpunkt now (10s-Rotation).
func (e *Extension) TipAt(now time.Time) string {
	list := e.Tips()
	if len(list) == 0 {
		return ""
	}
	slot := now.Unix() / RotateSeconds
	if slot < 0 {
		slot = -slot
	}
	return list[int(slot%int64(len(list)))]
}

// RenderRows formatiert tip als "└ Tip: <text>" in höchstens 2 Zeilen bis width
// und wendet Paint(..., "muted", false) erst nach Wrap und Cut an, sodass die
// sichtbare Breitenberechnung exakt bleibt.
func (e *Extension) RenderRows(tip string, width int) []string {
	clean := strings.TrimSpace(core.SanitizeTerminalText(strings.ReplaceAll(strings.ReplaceAll(tip, "\r\n", " "), "\r", " ")))
	clean = strings.Join(strings.Fields(clean), " ")
	if clean == "" {
		return nil
	}

	u := e.ui()
	if width <= 0 {
		width = u.Columns()
	}
	if width <= 0 {
		width = 80
	}

	const prefix1 = "└ Tip: "
	prefix2 := "       "
	if width < 16 {
		prefix2 = "  "
	}
	avail := width - extensions.Cells(prefix1)
	if avail < 1 {
		row := u.Cut(prefix1+clean, width)
		return []string{u.Paint(row, "muted", false)}
	}

	wrapped := extensions.Wrap(clean, avail)
	if len(wrapped) == 0 {
		return nil
	}

	var rawRows []string
	rawRows = append(rawRows, u.Cut(prefix1+wrapped[0], width))
	if len(wrapped) > 1 {
		second := wrapped[1]
		if len(wrapped) > 2 {
			rest := strings.Join(wrapped[1:], " ")
			second = extensions.Cut(rest, avail)
		}
		rawRows = append(rawRows, u.Cut(prefix2+second, width))
	}

	painted := make([]string, len(rawRows))
	for i, row := range rawRows {
		painted[i] = u.Paint(row, "muted", false)
	}
	return painted
}

func (e *Extension) onProgressRows(call *core.Call) error {
	if call == nil {
		return nil
	}
	now := e.now()
	width := 0
	for _, arg := range call.Args {
		switch v := arg.(type) {
		case time.Time:
			if !v.IsZero() {
				now = v
			}
		case int:
			if v > 0 {
				width = v
			}
		}
	}

	tip := e.TipAt(now)
	rows := e.RenderRows(tip, width)
	if len(rows) == 0 {
		return nil
	}

	if len(call.Args) > 0 {
		if dst, ok := call.Args[0].(*[]string); ok && dst != nil {
			*dst = append(*dst, rows...)
			return nil
		}
	}
	switch res := call.Result.(type) {
	case *[]string:
		if res != nil {
			*res = append(*res, rows...)
		}
	case []string:
		call.SetResult(append(res, rows...))
	default:
		if !call.HasResult() {
			call.SetResult(rows)
		}
	}
	return nil
}

func (e *Extension) runTipsCommand(_ context.Context, _ string) (int, error) {
	u := e.ui()
	list := e.Tips()
	if len(list) == 0 {
		u.Write("Keine Tipps verfügbar\n", core.WriteOptions{Color: "muted"})
		return 0, nil
	}
	for _, tip := range list {
		u.Write(tip+"\n", core.WriteOptions{})
	}
	return 0, nil
}

func (e *Extension) tipsCommand() core.Command {
	return core.Command{
		Name:        "tips",
		Description: "Gibt alle geladenen Tipps zeilenweise aus",
		Run:         e.runTipsCommand,
	}
}

// RegisterHooks registriert den Hook progress.rows der Tips-Extension.
func (e *Extension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.After("progress.rows", 0, e.onProgressRows)
}

// RegisterCommands registriert /tips in cmds.
func (e *Extension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(e.tipsCommand())
}

// Register registriert Hooks und Commands der Tips-Extension.
func (e *Extension) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	e.RegisterHooks(hooks)
	e.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte Plugin s0lite/tips für die PluginRegistry.
func (e *Extension) Plugin() core.Plugin {
	return core.Plugin{
		Name: PluginName,
		Meta: core.PluginMeta{
			Title:       "Tips",
			Description: "Rotierende Nutzungstipps unter laufenden Turns und /tips",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After("progress.rows", 0, e.onProgressRows)
			reg.RegisterCommand(e.tipsCommand())
		},
	}
}
