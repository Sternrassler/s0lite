package tui

import (
	"github.com/Sternrassler/s0lite/internal/termtext"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/Sternrassler/s0lite/internal/core"
)

// NARROW ist die minimale Spaltenbreite beim schrittweisen Tabellen-Reflow vor dem Record-Fallback.
const NARROW = 12

const maxMarkdownCacheEntries = 512

// MarkdownExtension rendert Markdown-Ausgaben (Mark "md" vor "input.layout")
// mit Breiten-Cache und Invalidierung über "core.ui.clear".
type MarkdownExtension struct {
	Hooks *core.HookRegistry
	UI    *core.UI

	mu         sync.Mutex
	cacheWidth int
	cache      map[string]string
}

// NewMarkdownExtension erzeugt eine konfigurierte MarkdownExtension.
func NewMarkdownExtension(hooks *core.HookRegistry, ui *core.UI) *MarkdownExtension {
	if hooks == nil {
		hooks = core.NewHookRegistry()
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &MarkdownExtension{
		Hooks: hooks,
		UI:    ui,
	}
}

func (m *MarkdownExtension) ui() *core.UI {
	if m == nil {
		return core.DefaultUI
	}
	return core.ResolveUI(m.UI)
}

// ClearCache invalidiert den Breiten- und Render-Cache (z. B. bei "core.ui.clear").
func (m *MarkdownExtension) ClearCache() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.cacheWidth = 0
	m.cache = nil
	m.mu.Unlock()
}

func (m *MarkdownExtension) onInputLayout(call *core.Call) error {
	if call == nil || call.HasResult() || len(call.Args) < 2 {
		return nil
	}
	text, _ := call.Args[0].(string)
	mark, _ := call.Args[1].(string)
	if mark != "md" {
		return nil
	}
	width := 0
	if len(call.Args) > 2 {
		width, _ = call.Args[2].(int)
	}
	if width <= 0 {
		width = m.ui().Columns()
	}
	call.SetResult(m.Render(text, width))
	return nil
}

func (m *MarkdownExtension) onUIClear(_ *core.Call) error {
	m.ClearCache()
	return nil
}

// Plugin liefert das gebündelte markdown-Plugin für die PluginRegistry.
func (m *MarkdownExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "markdown",
		Meta: core.PluginMeta{
			Description: "Streaming-fähiger Terminal-Markdown-Renderer für Mark md",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.Before(core.HookInputLayout, 0, m.onInputLayout)
			reg.After(core.HookCoreUIClear, 0, m.onUIClear)
		},
	}
}

// Render rendert einen vollständigen Markdown-Text auf die angegebene Terminal-Breite.
func (m *MarkdownExtension) Render(text string, width int) string {
	u := m.ui()
	if width <= 0 {
		width = u.Columns()
	}
	if width <= 0 {
		width = 80
	}
	colorKey := "0"
	if uiColorsEnabled(u) {
		colorKey = "1"
	}
	cacheKey := colorKey + ":" + text

	m.mu.Lock()
	if m.cacheWidth == width && m.cache != nil {
		if cached, ok := m.cache[cacheKey]; ok {
			m.mu.Unlock()
			return cached
		}
	}
	m.mu.Unlock()

	rendered := renderMarkdownBlocks(u, text, width)

	m.mu.Lock()
	if m.cacheWidth != width || m.cache == nil {
		m.cacheWidth = width
		m.cache = make(map[string]string)
	}
	if len(m.cache) >= maxMarkdownCacheEntries {
		m.cache = make(map[string]string)
	}
	m.cache[cacheKey] = rendered
	m.mu.Unlock()

	return rendered
}

func uiColorsEnabled(u *core.UI) bool {
	if u == nil {
		u = core.DefaultUI
	}
	return u.Paint("x", "primary", false) != "x"
}

func buildSGRPrefix(u *core.UI, color string, bold, italic bool) string {
	if !uiColorsEnabled(u) {
		return ""
	}
	var codes []string
	if bold {
		codes = append(codes, "1")
	}
	if italic {
		codes = append(codes, "3")
	}
	if color != "" {
		if sgr := core.ColorSGR(color); sgr != "" {
			codes = append(codes, sgr)
		}
	}
	if len(codes) == 0 {
		return ""
	}
	return "\x1b[" + strings.Join(codes, ";") + "m"
}

func paintInlineWords(u *core.UI, text, color string, bold, italic bool) string {
	if text == "" {
		return ""
	}
	prefix := buildSGRPrefix(u, color, bold, italic)
	if prefix == "" {
		return text
	}
	var b strings.Builder
	b.Grow(len(text) * 2)
	i := 0
	for i < len(text) {
		r, size := utf8.DecodeRuneInString(text[i:])
		if unicode.IsSpace(r) {
			j := i + size
			for j < len(text) {
				nr, nsize := utf8.DecodeRuneInString(text[j:])
				if !unicode.IsSpace(nr) {
					break
				}
				j += nsize
			}
			b.WriteString(text[i:j])
			i = j
			continue
		}
		j := i + size
		for j < len(text) {
			nr, nsize := utf8.DecodeRuneInString(text[j:])
			if unicode.IsSpace(nr) {
				break
			}
			j += nsize
		}
		b.WriteString(prefix)
		b.WriteString(text[i:j])
		b.WriteString("\x1b[0m")
		i = j
	}
	return b.String()
}

func isAlnumRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func prevRuneBefore(s string, idx int) (rune, bool) {
	if idx <= 0 {
		return 0, false
	}
	r, _ := utf8.DecodeLastRuneInString(s[:idx])
	return r, true
}

func nextRuneAfter(s string, idx int) (rune, bool) {
	if idx >= len(s) {
		return 0, false
	}
	r, _ := utf8.DecodeRuneInString(s[idx:])
	return r, true
}

func findClosingDelimiter(s string, start int, delim string, wordBoundary bool) int {
	for i := start; i <= len(s)-len(delim); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i:i+len(delim)] != delim {
			continue
		}
		if i == start {
			continue
		}
		if prev, ok := prevRuneBefore(s, i); ok && unicode.IsSpace(prev) {
			continue
		}
		if wordBoundary {
			if next, ok := nextRuneAfter(s, i+len(delim)); ok && isAlnumRune(next) {
				continue
			}
		}
		return i
	}
	return -1
}

func findClosingBackticks(s string, start int, count int) int {
	for i := start; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		j := i
		for j < len(s) && s[j] == '`' {
			j++
		}
		if j-i == count {
			return i
		}
		i = j
	}
	return -1
}

func parseInlineLink(s string, start int) (label, url string, end int, ok bool) {
	if start >= len(s) || s[start] != '[' {
		return "", "", 0, false
	}
	closeBracket := findBalancedInlineDelim(s, start+1, '[', ']')
	if closeBracket < 0 || closeBracket+1 >= len(s) || s[closeBracket+1] != '(' {
		return "", "", 0, false
	}
	closeParen := findBalancedInlineDelim(s, closeBracket+2, '(', ')')
	if closeParen < 0 {
		return "", "", 0, false
	}
	return s[start+1 : closeBracket], strings.TrimSpace(s[closeBracket+2 : closeParen]), closeParen + 1, true
}

func findBalancedInlineDelim(s string, from int, openCh, closeCh byte) int {
	depth := 1
	for i := from; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == '\n' {
			return -1
		}
		if s[i] == openCh {
			depth++
		} else if s[i] == closeCh {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func isASCIIPunct(b byte) bool {
	return (b >= '!' && b <= '/') || (b >= ':' && b <= '@') || (b >= '[' && b <= '`') || (b >= '{' && b <= '~')
}

func renderInlineTop(u *core.UI, text string) string {
	clean := termtext.SanitizeTerminalText(text)
	return renderInlineStyled(u, clean, "", false, false)
}

func renderInlineStyled(u *core.UI, text, color string, bold, italic bool) string {
	if text == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(text))

	flushPlain := func(from, to int) {
		if to > from {
			b.WriteString(paintInlineWords(u, text[from:to], color, bold, italic))
		}
	}

	plainStart := 0
	for i := 0; i < len(text); {
		ch := text[i]
		switch ch {
		case '\\':
			if i+1 < len(text) && isASCIIPunct(text[i+1]) {
				flushPlain(plainStart, i)
				b.WriteString(paintInlineWords(u, text[i+1:i+2], color, bold, italic))
				i += 2
				plainStart = i
				continue
			}
			i++

		case '`':
			rendered, nextIdx, matched := tryRenderInlineCode(u, text, i, bold, italic)
			if matched {
				flushPlain(plainStart, i)
				b.WriteString(rendered)
				i = nextIdx
				plainStart = i
				continue
			}
			i = nextIdx

		case '[':
			if rendered, end, ok := tryRenderInlineLink(u, text, i, color, bold, italic); ok {
				flushPlain(plainStart, i)
				b.WriteString(rendered)
				i = end
				plainStart = i
				continue
			}
			i++

		case '*', '_':
			if rendered, end, ok := tryRenderInlineEmphasis(u, text, i, ch, color, bold, italic); ok {
				flushPlain(plainStart, i)
				b.WriteString(rendered)
				i = end
				plainStart = i
				continue
			}
			i++

		default:
			_, size := utf8.DecodeRuneInString(text[i:])
			i += size
		}
	}
	flushPlain(plainStart, len(text))
	return b.String()
}

func tryRenderInlineCode(u *core.UI, text string, i int, bold, italic bool) (string, int, bool) {
	tickCount := 1
	for i+tickCount < len(text) && text[i+tickCount] == '`' {
		tickCount++
	}
	closeIdx := findClosingBackticks(text, i+tickCount, tickCount)
	if closeIdx < 0 {
		return "", i + tickCount, false
	}
	code := text[i+tickCount : closeIdx]
	if tickCount > 1 && len(code) >= 2 && code[0] == ' ' && code[len(code)-1] == ' ' && strings.TrimSpace(code) != "" {
		code = code[1 : len(code)-1]
	}
	return paintInlineWords(u, code, "highlight", bold, italic), closeIdx + tickCount, true
}

func tryRenderInlineLink(u *core.UI, text string, i int, color string, bold, italic bool) (string, int, bool) {
	label, url, end, ok := parseInlineLink(text, i)
	if !ok {
		return "", 0, false
	}
	renderedLabel := renderInlineStyled(u, label, color, bold, italic)
	renderedURL := paintInlineWords(u, url, "muted", false, false)
	switch {
	case strings.TrimSpace(label) == "" || strings.TrimSpace(label) == url:
		return renderedURL, end, true
	case url == "":
		return renderedLabel, end, true
	default:
		return renderedLabel + " " + renderedURL, end, true
	}
}

func tryRenderInlineEmphasis(u *core.UI, text string, i int, delimChar byte, color string, bold, italic bool) (string, int, bool) {
	wb := delimChar == '_'
	if wb {
		if prev, ok := prevRuneBefore(text, i); ok && isAlnumRune(prev) {
			return "", 0, false
		}
	}
	specs := [3]struct {
		width  int
		bold   bool
		italic bool
	}{
		{3, true, true},
		{2, true, italic},
		{1, bold, true},
	}
	fullDelim := [3]byte{delimChar, delimChar, delimChar}
	for _, sp := range specs {
		delim := string(fullDelim[:sp.width])
		if !strings.HasPrefix(text[i:], delim) {
			continue
		}
		contentStart := i + sp.width
		end := findClosingDelimiter(text, contentStart, delim, wb)
		if end <= contentStart {
			continue
		}
		if next, ok := nextRuneAfter(text, contentStart); ok && unicode.IsSpace(next) {
			continue
		}
		return renderInlineStyled(u, text[contentStart:end], color, sp.bold, sp.italic), end + sp.width, true
	}
	return "", 0, false
}
