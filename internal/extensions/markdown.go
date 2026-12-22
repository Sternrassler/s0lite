package extensions

import (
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
		hooks = core.Hooks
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
	if m != nil && m.UI != nil {
		return m.UI
	}
	return core.DefaultUI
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

// CacheLen liefert die Anzahl aktuell zwischengespeicherter Render-Einträge.
func (m *MarkdownExtension) CacheLen() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.cache)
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

// RegisterHooks registriert den Before-Hook auf "input.layout" für Mark "md"
// sowie den After-Hook auf "core.ui.clear" zur Cache-Invalidierung.
func (m *MarkdownExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.Before("input.layout", 0, m.onInputLayout)
	hooks.After("core.ui.clear", 0, m.onUIClear)
}

// Register registriert die Hooks der MarkdownExtension.
func (m *MarkdownExtension) Register(hooks *core.HookRegistry, _ *core.CommandRegistry) {
	m.RegisterHooks(hooks)
}

// Plugin liefert das gebündelte markdown-Plugin für die PluginRegistry.
func (m *MarkdownExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "markdown",
		Meta: core.PluginMeta{
			Description: "Streaming-fähiger Terminal-Markdown-Renderer für Mark md",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.Before("input.layout", 0, m.onInputLayout)
			reg.After("core.ui.clear", 0, m.onUIClear)
		},
	}
}

// Inline rendert Inline-Markdown (Inline-Code, Fett, Kursiv, Links) über DefaultUI.
func Inline(text string) string {
	return renderInlineTop(core.DefaultUI, text)
}

// Inline rendert Inline-Markdown (Inline-Code, Fett, Kursiv, Links) wortweise gepaintet,
// sodass Styles bei Zeilenumbrüchen je Zeile erhalten bleiben.
func (m *MarkdownExtension) Inline(text string) string {
	return renderInlineTop(m.ui(), text)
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
		if sgr, ok := core.Colors[color]; ok {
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
	closeBracket := -1
	depth := 1
	for i := start + 1; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == '\n' {
			return "", "", 0, false
		}
		if s[i] == '[' {
			depth++
		} else if s[i] == ']' {
			depth--
			if depth == 0 {
				closeBracket = i
				break
			}
		}
	}
	if closeBracket < 0 || closeBracket+1 >= len(s) || s[closeBracket+1] != '(' {
		return "", "", 0, false
	}
	parenDepth := 1
	closeParen := -1
	for i := closeBracket + 2; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == '\n' {
			return "", "", 0, false
		}
		if s[i] == '(' {
			parenDepth++
		} else if s[i] == ')' {
			parenDepth--
			if parenDepth == 0 {
				closeParen = i
				break
			}
		}
	}
	if closeParen < 0 {
		return "", "", 0, false
	}
	return s[start+1 : closeBracket], strings.TrimSpace(s[closeBracket+2 : closeParen]), closeParen + 1, true
}

func isASCIIPunct(b byte) bool {
	return (b >= '!' && b <= '/') || (b >= ':' && b <= '@') || (b >= '[' && b <= '`') || (b >= '{' && b <= '~')
}

func renderInlineTop(u *core.UI, text string) string {
	clean := core.SanitizeTerminalText(text)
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
			tickCount := 1
			for i+tickCount < len(text) && text[i+tickCount] == '`' {
				tickCount++
			}
			if closeIdx := findClosingBackticks(text, i+tickCount, tickCount); closeIdx >= 0 {
				flushPlain(plainStart, i)
				code := text[i+tickCount : closeIdx]
				if tickCount > 1 && len(code) >= 2 && code[0] == ' ' && code[len(code)-1] == ' ' && strings.TrimSpace(code) != "" {
					code = code[1 : len(code)-1]
				}
				b.WriteString(paintInlineWords(u, code, "highlight", bold, italic))
				i = closeIdx + tickCount
				plainStart = i
				continue
			}
			i += tickCount

		case '[':
			if label, url, end, ok := parseInlineLink(text, i); ok {
				flushPlain(plainStart, i)
				renderedLabel := renderInlineStyled(u, label, color, bold, italic)
				renderedURL := paintInlineWords(u, url, "muted", false, false)
				switch {
				case strings.TrimSpace(label) == "":
					b.WriteString(renderedURL)
				case strings.TrimSpace(label) == url:
					b.WriteString(renderedURL)
				case url == "":
					b.WriteString(renderedLabel)
				default:
					b.WriteString(renderedLabel)
					b.WriteByte(' ')
					b.WriteString(renderedURL)
				}
				i = end
				plainStart = i
				continue
			}
			i++

		case '*', '_':
			delimChar := ch
			wb := delimChar == '_'
			if wb {
				if prev, ok := prevRuneBefore(text, i); ok && isAlnumRune(prev) {
					i++
					continue
				}
			}
			if strings.HasPrefix(text[i:], string([]byte{delimChar, delimChar, delimChar})) {
				delim := string([]byte{delimChar, delimChar, delimChar})
				if end := findClosingDelimiter(text, i+3, delim, wb); end > i+3 {
					if next, ok := nextRuneAfter(text, i+3); !ok || !unicode.IsSpace(next) {
						flushPlain(plainStart, i)
						b.WriteString(renderInlineStyled(u, text[i+3:end], color, true, true))
						i = end + 3
						plainStart = i
						continue
					}
				}
			}
			if strings.HasPrefix(text[i:], string([]byte{delimChar, delimChar})) {
				delim := string([]byte{delimChar, delimChar})
				if end := findClosingDelimiter(text, i+2, delim, wb); end > i+2 {
					if next, ok := nextRuneAfter(text, i+2); !ok || !unicode.IsSpace(next) {
						flushPlain(plainStart, i)
						b.WriteString(renderInlineStyled(u, text[i+2:end], color, true, italic))
						i = end + 2
						plainStart = i
						continue
					}
				}
			}
			delim := string(delimChar)
			if end := findClosingDelimiter(text, i+1, delim, wb); end > i+1 {
				if next, ok := nextRuneAfter(text, i+1); !ok || !unicode.IsSpace(next) {
					flushPlain(plainStart, i)
					b.WriteString(renderInlineStyled(u, text[i+1:end], color, bold, true))
					i = end + 1
					plainStart = i
					continue
				}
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
