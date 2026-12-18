package extensions

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/Sternrassler/s0lite/internal/core"
)

// Item beschreibt ein Element der Statusleiste für den Hook "statusline.items".
type Item struct {
	Text  string
	Title string
	Off   bool
}

// StatuslineExtension sammelt Statusline-Items über "statusline.items",
// packt sie per Bin-Packing in "ui.bottom_lines" und stellt /statusline bereit.
type StatuslineExtension struct {
	Config *core.Config
	Hooks  *core.HookRegistry
	UI     *core.UI

	mu           sync.Mutex
	previewBox   *Box
	previewOrder []string
	previewOff   map[string]bool
	hasPreview   bool
}

// NewStatuslineExtension erzeugt eine konfigurierte StatuslineExtension.
func NewStatuslineExtension(cfg *core.Config, hooks *core.HookRegistry, ui *core.UI) *StatuslineExtension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &StatuslineExtension{
		Config: cfg,
		Hooks:  hooks,
		UI:     ui,
	}
}

func (s *StatuslineExtension) hooks() *core.HookRegistry {
	if s != nil && s.Hooks != nil {
		return s.Hooks
	}
	return core.Hooks
}

func (s *StatuslineExtension) ui() *core.UI {
	if s != nil && s.UI != nil {
		return s.UI
	}
	return core.DefaultUI
}

func (s *StatuslineExtension) config() *core.Config {
	if s != nil && s.Config != nil {
		return s.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

// AppendItem hängt ein Statusline-Item an einen "statusline.items"-Hook-Call an.
func AppendItem(call *core.Call, item Item) {
	appendStatuslineItem(call, item)
}

func appendStatuslineItem(call *core.Call, item Item) {
	if call == nil || len(call.Args) == 0 {
		return
	}
	dst, ok := call.Args[0].(*[]Item)
	if !ok || dst == nil {
		return
	}
	*dst = append(*dst, item)
}

func coerceConfigStringSlice(v any) []string {
	switch val := v.(type) {
	case []string:
		out := make([]string, 0, len(val))
		for _, s := range val {
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(val))
		for _, raw := range val {
			if s, ok := raw.(string); ok {
				if t := strings.TrimSpace(s); t != "" {
					out = append(out, t)
				}
			}
		}
		return out
	case string:
		return strings.Fields(val)
	default:
		return nil
	}
}

func (s *StatuslineExtension) rawItems() []Item {
	var collected []Item
	res, err := s.hooks().Invoke("statusline.items", func(_ *core.Call) (any, error) {
		return nil, nil
	}, &collected)
	if err == nil {
		if ret, ok := res.([]Item); ok && len(ret) > 0 && len(collected) == 0 {
			collected = append([]Item(nil), ret...)
		}
	}

	// Deterministische Tie-Breaker je Order-Stufe, unabhängig von alphabetischer Plugin-Init-Reihenfolge.
	reorderStatuslineGroup(collected, []string{"cwd", "branch"})
	reorderStatuslineGroup(collected, []string{"context", "input", "output", "token_cache", "cost", "limits"})
	reorderStatuslineGroup(collected, []string{"wait", "terminals"})
	return collected
}

func reorderStatuslineGroup(items []Item, wantOrder []string) {
	if len(items) <= 1 || len(wantOrder) <= 1 {
		return
	}
	rank := make(map[string]int, len(wantOrder))
	for i, title := range wantOrder {
		rank[title] = i
	}
	var slots []int
	var group []Item
	for i, it := range items {
		if _, ok := rank[it.Title]; ok {
			slots = append(slots, i)
			group = append(group, it)
		}
	}
	if len(group) <= 1 {
		return
	}
	slices.SortStableFunc(group, func(a, b Item) int {
		ra, rb := rank[a.Title], rank[b.Title]
		switch {
		case ra < rb:
			return -1
		case ra > rb:
			return 1
		default:
			return 0
		}
	})
	for idx, slot := range slots {
		items[slot] = group[idx]
	}
}

func applyStatuslineOrderAndOff(raw []Item, order []string, hasOff bool, offMap map[string]bool) []Item {
	if len(raw) == 0 {
		return nil
	}
	out := make([]Item, 0, len(raw))
	used := make([]bool, len(raw))

	for _, want := range order {
		for idx, it := range raw {
			if used[idx] {
				continue
			}
			if it.Title == want || strings.EqualFold(it.Title, want) {
				if hasOff {
					it.Off = offMap[it.Title]
				}
				out = append(out, it)
				used[idx] = true
				break
			}
		}
	}
	for idx, it := range raw {
		if used[idx] {
			continue
		}
		if hasOff {
			it.Off = offMap[it.Title]
		}
		out = append(out, it)
	}
	return out
}

// Items sammelt alle Items über "statusline.items" und wendet "status.order" sowie "status.off" an.
func (s *StatuslineExtension) Items() []Item {
	raw := s.rawItems()
	if len(raw) == 0 {
		return nil
	}

	var order []string
	var offMap map[string]bool
	var hasOff bool

	if cfg := s.config(); cfg != nil {
		if rawOrder, ok := cfg.Get("status.order"); ok {
			order = coerceConfigStringSlice(rawOrder)
		} else if rawOrder, ok := cfg.Get("status", "order"); ok {
			order = coerceConfigStringSlice(rawOrder)
		}
		if rawOff, ok := cfg.Get("status.off"); ok {
			hasOff = true
			offMap = make(map[string]bool)
			for _, name := range coerceConfigStringSlice(rawOff) {
				offMap[name] = true
			}
		} else if rawOff, ok := cfg.Get("status", "off"); ok {
			hasOff = true
			offMap = make(map[string]bool)
			for _, name := range coerceConfigStringSlice(rawOff) {
				offMap[name] = true
			}
		}
	}
	return applyStatuslineOrderAndOff(raw, order, hasOff, offMap)
}

func paintStatusFirstChar(u *core.UI, text string) string {
	clean := core.SanitizeTerminalText(strings.ReplaceAll(strings.ReplaceAll(text, "\r", ""), "\n", " "))
	if clean == "" {
		return ""
	}
	r, size := utf8.DecodeRuneInString(clean)
	if r == utf8.RuneError && size == 0 {
		return ""
	}
	// Variation Selector (U+FE0F) ggf. beim ersten Symbol belassen.
	end := size
	for end < len(clean) {
		nextR, nextSize := utf8.DecodeRuneInString(clean[end:])
		if nextR == 0xFE0F {
			end += nextSize
			continue
		}
		break
	}
	head := clean[:end]
	tail := clean[end:]
	return u.Paint(head, "highlight", false) + tail
}

// Pack packt Item-Texte mit 2 Leerzeichen Abstand in Zeilen bis width (bricht niemals innerhalb eines Items um)
// und färbt das erste Zeichen jedes Items als "highlight".
func (s *StatuslineExtension) Pack(texts []string, width int) []string {
	u := s.ui()
	type packedEntry struct {
		styled string
		cells  int
	}
	entries := make([]packedEntry, 0, len(texts))
	for _, raw := range texts {
		clean := core.SanitizeTerminalText(strings.ReplaceAll(strings.ReplaceAll(raw, "\r", ""), "\n", " "))
		if strings.TrimSpace(clean) == "" {
			continue
		}
		w := Cells(clean)
		if w <= 0 {
			continue
		}
		entries = append(entries, packedEntry{
			styled: paintStatusFirstChar(u, clean),
			cells:  w,
		})
	}
	if len(entries) == 0 {
		return nil
	}

	var lines []string
	var cur []string
	curWidth := 0

	flushRow := func() {
		if len(cur) == 0 {
			return
		}
		lines = append(lines, strings.Join(cur, "  "))
		cur = cur[:0]
		curWidth = 0
	}

	for _, ent := range entries {
		if len(cur) == 0 {
			cur = append(cur, ent.styled)
			curWidth = ent.cells
			continue
		}
		if width > 0 && curWidth+2+ent.cells > width {
			flushRow()
			cur = append(cur, ent.styled)
			curWidth = ent.cells
			continue
		}
		cur = append(cur, ent.styled)
		curWidth += 2 + ent.cells
	}
	flushRow()
	return lines
}

// Lines liefert die gepackten sichtbaren Statusline-Zeilen für width.
func (s *StatuslineExtension) Lines(width int) []string {
	return s.linesWithItems(s.Items(), width)
}

func (s *StatuslineExtension) linesWithItems(items []Item, width int) []string {
	if width <= 0 {
		width = s.ui().Columns()
	}
	texts := make([]string, 0, len(items))
	for _, it := range items {
		if it.Off || strings.TrimSpace(it.Text) == "" {
			continue
		}
		texts = append(texts, it.Text)
	}
	return s.Pack(texts, width)
}

func (s *StatuslineExtension) onInputAbove(call *core.Call) error {
	if call == nil {
		return nil
	}
	var box *Box
	var dst *[]string
	for _, arg := range call.Args {
		switch v := arg.(type) {
		case *Box:
			box = v
		case *[]string:
			dst = v
		}
	}
	if dst == nil {
		return nil
	}

	width := s.ui().Columns()

	s.mu.Lock()
	inPreview := s.hasPreview && (box == nil || box == s.previewBox)
	var pOrder []string
	var pOff map[string]bool
	if inPreview {
		pOrder = append([]string(nil), s.previewOrder...)
		pOff = make(map[string]bool, len(s.previewOff))
		for k, v := range s.previewOff {
			pOff[k] = v
		}
	}
	s.mu.Unlock()

	var lines []string
	if inPreview {
		items := applyStatuslineOrderAndOff(s.rawItems(), pOrder, true, pOff)
		lines = s.linesWithItems(items, width)
		if len(lines) == 0 {
			lines = []string{s.ui().Paint("(keine aktiven Statusline-Items)", "muted", false)}
		}
	} else {
		lines = s.Lines(width)
	}
	if len(lines) > 0 {
		*dst = append(*dst, lines...)
	}
	return nil
}

func (s *StatuslineExtension) statuslineCommand() core.Command {
	return core.Command{
		Name:        "statusline",
		Description: "Konfiguriert Reihenfolge und Sichtbarkeit der Statusline ([<item> ...])",
		Run:         s.runStatuslineCommand,
	}
}

func (s *StatuslineExtension) runStatuslineCommand(ctx context.Context, args string) (int, error) {
	cfg := s.config()
	if cfg == nil {
		return 1, errors.New("keine Konfiguration verfügbar")
	}
	ui := s.ui()
	fields := commandFieldArgs(ctx, args)
	items := s.Items()

	if len(fields) > 0 {
		return s.applyStatuslineArgs(cfg, ui, items, fields)
	}

	if !asking(ctx, s.hooks(), ui) {
		var active, off []string
		for _, it := range items {
			if it.Off {
				off = append(off, it.Title)
			} else {
				active = append(active, it.Title)
			}
		}
		ui.Write(fmt.Sprintf("Statusline aktiv: %s\n", strings.Join(active, " ")), core.WriteOptions{})
		if len(off) > 0 {
			ui.Write(fmt.Sprintf("Statusline aus: %s\n", strings.Join(off, " ")), core.WriteOptions{})
		}
		return 0, nil
	}

	return s.runStatuslineDialog(ctx, cfg, ui, items)
}

func (s *StatuslineExtension) applyStatuslineArgs(cfg *core.Config, ui *core.UI, items []Item, fields []string) (int, error) {
	known := make(map[string]string, len(items))
	for _, it := range items {
		known[strings.ToLower(it.Title)] = it.Title
	}

	order := make([]string, 0, len(fields))
	activeSet := make(map[string]bool, len(fields))
	for _, f := range fields {
		key := strings.ToLower(strings.TrimSpace(f))
		canonical := f
		if len(known) > 0 {
			c, ok := known[key]
			if !ok {
				avail := make([]string, 0, len(items))
				for _, it := range items {
					avail = append(avail, it.Title)
				}
				return 1, fmt.Errorf("unbekanntes Statusline-Item %q (verfügbar: %s)", f, strings.Join(avail, ", "))
			}
			canonical = c
		}
		if activeSet[canonical] {
			continue
		}
		activeSet[canonical] = true
		order = append(order, canonical)
	}

	off := make([]string, 0)
	for _, it := range items {
		if !activeSet[it.Title] {
			off = append(off, it.Title)
		}
	}

	if err := cfg.Save(map[string]any{
		"status.order": order,
		"status.off":   off,
	}, true); err != nil {
		return 1, err
	}
	ui.Write(fmt.Sprintf("Statusline: %s\n", strings.Join(order, " ")), core.WriteOptions{})
	return 0, nil
}

const statuslineSepValue = "__sep__"

func (s *StatuslineExtension) runStatuslineDialog(ctx context.Context, cfg *core.Config, ui *core.UI, items []Item) (int, error) {
	var stateMu sync.Mutex
	var active []Item
	var off []Item
	for _, it := range items {
		if it.Off {
			off = append(off, it)
		} else {
			active = append(active, it)
		}
	}

	selectedTitle := ""
	if len(active) > 0 {
		selectedTitle = active[0].Title
	} else if len(off) > 0 {
		selectedTitle = off[0].Title
	}

	buildChoicesAndDraft := func() ([]Choice, []string, map[string]bool) {
		choices := make([]Choice, 0, len(active)+1+len(off))
		order := make([]string, 0, len(active)+len(off))
		offMap := make(map[string]bool, len(off))

		for _, it := range active {
			desc := it.Text
			if strings.TrimSpace(desc) == "" {
				desc = "(leer)"
			}
			choices = append(choices, Choice{
				Value:       it.Title,
				Label:       it.Title,
				Description: desc,
				Current:     it.Title == selectedTitle,
			})
			order = append(order, it.Title)
		}
		choices = append(choices, Choice{
			Value:       statuslineSepValue,
			Label:       "──────────",
			Description: "Inaktiv (←/→ über Grenze)",
		})
		for _, it := range off {
			desc := it.Text
			if strings.TrimSpace(desc) == "" {
				desc = "(aus)"
			}
			choices = append(choices, Choice{
				Value:       it.Title,
				Label:       it.Title,
				Description: desc,
				Current:     it.Title == selectedTitle,
			})
			order = append(order, it.Title)
			offMap[it.Title] = true
		}
		return choices, order, offMap
	}

	updatePreview := func(order []string, offMap map[string]bool) {
		s.mu.Lock()
		s.previewOrder = order
		s.previewOff = offMap
		s.mu.Unlock()
	}

	note := "↑↓ Wählen  ←→ Verschieben (inkl. aktiv/inaktiv)  Enter Speichern  Esc Abbruch"
	initialChoices, initOrder, initOff := buildChoicesAndDraft()

	box := NewBox()
	box.Label = "Statusline"
	box.KeysOnly = true
	box.AllowEmpty = true
	box.SetUpdate(initialChoices, note)

	s.mu.Lock()
	s.previewBox = box
	s.previewOrder = initOrder
	s.previewOff = initOff
	s.hasPreview = true
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.previewBox = nil
		s.previewOrder = nil
		s.previewOff = nil
		s.hasPreview = false
		s.mu.Unlock()
	}()

	findSelected := func() (inActive bool, idx int) {
		for i, it := range active {
			if it.Title == selectedTitle {
				return true, i
			}
		}
		for i, it := range off {
			if it.Title == selectedTitle {
				return false, i
			}
		}
		return true, -1
	}

	box.OnKey = func(_ context.Context, b *Box, key KeyEvent) bool {
		switch key.Name {
		case "up", "down", "left", "right":
		default:
			return false
		}

		stateMu.Lock()
		defer stateMu.Unlock()

		flat := make([]Item, 0, len(active)+len(off))
		flat = append(flat, active...)
		flat = append(flat, off...)
		if len(flat) == 0 {
			return true
		}

		switch key.Name {
		case "up":
			cur := 0
			for i, it := range flat {
				if it.Title == selectedTitle {
					cur = i
					break
				}
			}
			if cur > 0 {
				selectedTitle = flat[cur-1].Title
			}

		case "down":
			cur := 0
			for i, it := range flat {
				if it.Title == selectedTitle {
					cur = i
					break
				}
			}
			if cur+1 < len(flat) {
				selectedTitle = flat[cur+1].Title
			}

		case "left":
			inActive, idx := findSelected()
			if idx < 0 {
				return true
			}
			if inActive {
				if idx > 0 {
					active[idx], active[idx-1] = active[idx-1], active[idx]
				}
			} else {
				if idx == 0 {
					// Erstes inaktives Item über Trennlinie ans Ende der aktiven Items verschieben.
					moved := off[0]
					moved.Off = false
					off = off[1:]
					active = append(active, moved)
				} else {
					off[idx], off[idx-1] = off[idx-1], off[idx]
				}
			}

		case "right":
			inActive, idx := findSelected()
			if idx < 0 {
				return true
			}
			if inActive {
				if idx == len(active)-1 {
					// Letztes aktives Item über Trennlinie an den Anfang der inaktiven Items verschieben.
					moved := active[idx]
					moved.Off = true
					active = active[:idx]
					off = append([]Item{moved}, off...)
				} else {
					active[idx], active[idx+1] = active[idx+1], active[idx]
				}
			} else {
				if idx+1 < len(off) {
					off[idx], off[idx+1] = off[idx+1], off[idx]
				}
			}
		}

		newChoices, newOrder, newOff := buildChoicesAndDraft()
		updatePreview(newOrder, newOff)
		b.SetUpdate(newChoices, note)
		return true
	}

	_, cancelled, err := runDialog(ctx, s.hooks(), ui, box)
	if err != nil {
		return 1, err
	}
	if cancelled {
		return 0, nil
	}

	stateMu.Lock()
	order := make([]string, 0, len(active)+len(off))
	for _, it := range active {
		order = append(order, it.Title)
	}
	offTitles := make([]string, 0, len(off))
	for _, it := range off {
		order = append(order, it.Title)
		offTitles = append(offTitles, it.Title)
	}
	stateMu.Unlock()

	if err := cfg.Save(map[string]any{
		"status.order": order,
		"status.off":   offTitles,
	}, true); err != nil {
		return 1, err
	}
	activeOnly := make([]string, 0, len(order)-len(offTitles))
	for _, title := range order {
		if !slices.Contains(offTitles, title) {
			activeOnly = append(activeOnly, title)
		}
	}
	ui.Write(fmt.Sprintf("Statusline: %s\n", strings.Join(activeOnly, " ")), core.WriteOptions{})
	return 0, nil
}

// onInputAbovePreview rendert die Live-Vorschau nur während des interaktiven /statusline-Dialogs
// direkt über der Dialog-Box; im normalen Prompt bleibt input.above leer.
func (s *StatuslineExtension) onInputAbovePreview(call *core.Call) error {
	if call == nil {
		return nil
	}
	var box *Box
	var dst *[]string
	for _, arg := range call.Args {
		switch v := arg.(type) {
		case *Box:
			box = v
		case *[]string:
			dst = v
		}
	}
	if box == nil || dst == nil {
		return nil
	}
	s.mu.Lock()
	inPreview := s.hasPreview && box == s.previewBox
	s.mu.Unlock()
	if !inPreview {
		return nil
	}
	return s.onInputAbove(call)
}

// RegisterHooks registriert den "ui.bottom_lines"-Hook der StatuslineExtension.
func (s *StatuslineExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.After("ui.bottom_lines", 0, s.onInputAbove)
	hooks.After("input.above", 0, s.onInputAbovePreview)
}

// RegisterCommands registriert /statusline in cmds.
func (s *StatuslineExtension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(s.statuslineCommand())
}

// Register registriert Hooks und Commands der StatuslineExtension.
func (s *StatuslineExtension) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	s.RegisterHooks(hooks)
	s.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte statusline-Plugin für die PluginRegistry.
func (s *StatuslineExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "statusline",
		Meta: core.PluginMeta{
			Description: "Konfigurierbare Statusline über der Input-Box (/statusline)",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After("ui.bottom_lines", 0, s.onInputAbove)
			reg.After("input.above", 0, s.onInputAbovePreview)
			reg.RegisterCommand(s.statuslineCommand())
		},
	}
}
