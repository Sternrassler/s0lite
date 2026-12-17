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

func parseFenceOpen(line string) (fenceChar byte, fenceLen int, ok bool) {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 {
		return 0, 0, false
	}
	if len(trimmed) < 3 {
		return 0, 0, false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	if ch == '`' && strings.ContainsRune(trimmed[n:], '`') {
		return 0, 0, false
	}
	return ch, n, true
}

func isFenceClose(line string, fenceChar byte, minLen int) bool {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 {
		return false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == fenceChar {
		n++
	}
	if n < minLen {
		return false
	}
	return strings.TrimSpace(trimmed[n:]) == ""
}

func isHorizontalRule(line string) bool {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) < 3 {
		return false
	}
	var marker rune
	count := 0
	for _, r := range trimmed {
		if r == ' ' || r == '\t' {
			continue
		}
		if r != '-' && r != '*' && r != '_' {
			return false
		}
		if marker == 0 {
			marker = r
		} else if r != marker {
			return false
		}
		count++
	}
	return count >= 3
}

func parseHeading(line string) (string, bool) {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 {
		return "", false
	}
	level := 0
	for level < len(trimmed) && trimmed[level] == '#' {
		level++
	}
	if level == 0 || level > 6 {
		return "", false
	}
	if level < len(trimmed) && trimmed[level] != ' ' && trimmed[level] != '\t' {
		return "", false
	}
	text := strings.TrimSpace(trimmed[level:])
	text = strings.TrimSpace(strings.TrimRight(text, "#"))
	return text, true
}

func parseBlockquoteLine(line string) (string, bool) {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 || !strings.HasPrefix(trimmed, ">") {
		return "", false
	}
	rest := trimmed[1:]
	rest = strings.TrimPrefix(rest, " ")
	return rest, true
}

func parseListItem(line string) (indentCols int, ordered bool, marker string, text string, ok bool) {
	leading := 0
	for leading < len(line) && line[leading] == ' ' {
		leading++
	}
	rest := line[leading:]
	if len(rest) >= 2 && (rest[0] == '-' || rest[0] == '*' || rest[0] == '+') && (rest[1] == ' ' || rest[1] == '\t') {
		return leading, false, "•", strings.TrimSpace(rest[2:]), true
	}
	digits := 0
	for digits < len(rest) && rest[digits] >= '0' && rest[digits] <= '9' {
		digits++
	}
	if digits > 0 && digits <= 9 && digits+1 < len(rest) && (rest[digits] == '.' || rest[digits] == ')') && (rest[digits+1] == ' ' || rest[digits+1] == '\t') {
		return leading, true, rest[:digits] + ".", strings.TrimSpace(rest[digits+2:]), true
	}
	return 0, false, "", "", false
}

func isTableRow(line string) bool {
	return strings.Contains(line, "|")
}

func splitTableCells(line string) []string {
	trimmed := strings.TrimSpace(line)
	trimmed = strings.TrimPrefix(trimmed, "|")
	trimmed = strings.TrimSuffix(trimmed, "|")

	var cells []string
	var cur strings.Builder
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] == '\\' && i+1 < len(trimmed) && trimmed[i+1] == '|' {
			cur.WriteByte('|')
			i++
			continue
		}
		if trimmed[i] == '|' {
			cells = append(cells, strings.TrimSpace(cur.String()))
			cur.Reset()
			continue
		}
		cur.WriteByte(trimmed[i])
	}
	cells = append(cells, strings.TrimSpace(cur.String()))
	return cells
}

func isTableSeparator(line string) bool {
	if !strings.Contains(line, "|") {
		return false
	}
	cells := splitTableCells(line)
	if len(cells) == 0 {
		return false
	}
	for _, cell := range cells {
		c := strings.TrimSpace(cell)
		c = strings.TrimPrefix(c, ":")
		c = strings.TrimSuffix(c, ":")
		if len(c) == 0 {
			return false
		}
		for i := 0; i < len(c); i++ {
			if c[i] != '-' {
				return false
			}
		}
	}
	return true
}

func wrapCodeLine(line string, width int) []string {
	if width <= 0 {
		width = 1
	}
	expanded := strings.ReplaceAll(line, "\t", "    ")
	if expanded == "" {
		return []string{""}
	}
	var out []string
	var cur strings.Builder
	curW := 0
	for _, r := range expanded {
		rw := core.RuneDisplayWidth(r)
		if rw < 0 {
			rw = 0
		}
		if curW+rw > width && curW > 0 {
			out = append(out, cur.String())
			cur.Reset()
			curW = 0
		}
		cur.WriteRune(r)
		curW += rw
	}
	out = append(out, cur.String())
	return out
}

func padCell(s string, width int) string {
	w := Cells(s)
	if w >= width {
		return s
	}
	return s + strings.Repeat(" ", width-w)
}

func renderTable(u *core.UI, header []string, rows [][]string, width int) []string {
	ncols := len(header)
	if ncols == 0 {
		return nil
	}
	if width <= 0 {
		width = 80
	}

	normRow := func(r []string) []string {
		out := make([]string, ncols)
		for c := 0; c < ncols && c < len(r); c++ {
			out[c] = r[c]
		}
		return out
	}

	hdrClean := normRow(header)
	hdrStyled := make([]string, ncols)
	colW := make([]int, ncols)
	for c := 0; c < ncols; c++ {
		hdrStyled[c] = renderInlineStyled(u, hdrClean[c], "highlight", true, false)
		colW[c] = max(1, Cells(hdrStyled[c]))
	}

	bodyStyled := make([][]string, len(rows))
	for rIdx, rawRow := range rows {
		norm := normRow(rawRow)
		styledRow := make([]string, ncols)
		for c := 0; c < ncols; c++ {
			styledRow[c] = renderInlineStyled(u, norm[c], "", false, false)
			if cw := Cells(styledRow[c]); cw > colW[c] {
				colW[c] = cw
			}
		}
		bodyStyled[rIdx] = styledRow
	}

	gap := 2 * (ncols - 1)
	naturalTotal := gap
	for _, w := range colW {
		naturalTotal += w
	}

	if naturalTotal <= width {
		out := make([]string, 0, 2+len(bodyStyled))
		hdrParts := make([]string, ncols)
		for c := 0; c < ncols; c++ {
			if c < ncols-1 {
				hdrParts[c] = padCell(hdrStyled[c], colW[c])
			} else {
				hdrParts[c] = hdrStyled[c]
			}
		}
		out = append(out, strings.Join(hdrParts, "  "))
		out = append(out, u.Paint(strings.Repeat("━", naturalTotal), "rule", false))
		for _, row := range bodyStyled {
			parts := make([]string, ncols)
			for c := 0; c < ncols; c++ {
				if c < ncols-1 {
					parts[c] = padCell(row[c], colW[c])
				} else {
					parts[c] = row[c]
				}
			}
			out = append(out, strings.Join(parts, "  "))
		}
		return out
	}

	// Schrittweises Kürzen der breitesten Spalten bis mindestens NARROW = 12.
	widths := make([]int, ncols)
	copy(widths, colW)
	totalWidth := func() int {
		sum := gap
		for _, w := range widths {
			sum += w
		}
		return sum
	}
	for totalWidth() > width {
		widestIdx := -1
		widestVal := NARROW
		for c, w := range widths {
			if w > widestVal {
				widestVal = w
				widestIdx = c
			}
		}
		if widestIdx < 0 {
			break
		}
		widths[widestIdx]--
	}

	if total := totalWidth(); total <= width {
		emitWrappedRow := func(cells []string) []string {
			wrappedCols := make([][]string, ncols)
			maxLines := 1
			for c := 0; c < ncols; c++ {
				wLines := Wrap(cells[c], widths[c])
				if len(wLines) == 0 {
					wLines = []string{""}
				}
				wrappedCols[c] = wLines
				if len(wLines) > maxLines {
					maxLines = len(wLines)
				}
			}
			rowLines := make([]string, 0, maxLines)
			for li := 0; li < maxLines; li++ {
				parts := make([]string, ncols)
				for c := 0; c < ncols; c++ {
					val := ""
					if li < len(wrappedCols[c]) {
						val = wrappedCols[c][li]
					}
					if c < ncols-1 {
						parts[c] = padCell(val, widths[c])
					} else {
						parts[c] = val
					}
				}
				rowLines = append(rowLines, strings.Join(parts, "  "))
			}
			return rowLines
		}

		var out []string
		out = append(out, emitWrappedRow(hdrStyled)...)
		out = append(out, u.Paint(strings.Repeat("━", total), "rule", false))
		rowSep := u.Paint(strings.Repeat("─", total), "rule", false)
		for rIdx, row := range bodyStyled {
			if rIdx > 0 {
				out = append(out, rowSep)
			}
			out = append(out, emitWrappedRow(row)...)
		}
		return out
	}

	// Record-by-Record-Fallback bei weiterer Überbreite.
	var out []string
	recSep := u.Paint(strings.Repeat("─", width), "rule", false)
	for rIdx, row := range bodyStyled {
		if rIdx > 0 {
			out = append(out, recSep)
		}
		for c := 0; c < ncols; c++ {
			lbl := renderInlineStyled(u, hdrClean[c]+":", "highlight", true, false)
			val := row[c]
			line := lbl
			if val != "" {
				line += " " + val
			}
			if Cells(line) <= width {
				out = append(out, line)
				continue
			}
			lblW := Cells(lbl)
			if lblW+3 <= width {
				wrappedVal := Wrap(val, max(1, width-lblW-1))
				if len(wrappedVal) > 0 {
					out = append(out, lbl+" "+wrappedVal[0])
					pad := strings.Repeat(" ", min(2, max(0, width-1)))
					for _, cont := range wrappedVal[1:] {
						out = append(out, Wrap(pad+cont, width)...)
					}
					continue
				}
			}
			out = append(out, Wrap(line, width)...)
		}
	}
	return out
}

func startsBlockSpecial(lines []string, idx int) bool {
	line := lines[idx]
	if strings.TrimSpace(line) == "" {
		return true
	}
	if _, _, ok := parseFenceOpen(line); ok {
		return true
	}
	if isHorizontalRule(line) {
		return true
	}
	if _, ok := parseHeading(line); ok {
		return true
	}
	if _, ok := parseBlockquoteLine(line); ok {
		return true
	}
	if _, _, _, _, ok := parseListItem(line); ok {
		return true
	}
	if idx+1 < len(lines) && isTableRow(line) && isTableSeparator(lines[idx+1]) {
		return true
	}
	return false
}

func renderMarkdownBlocks(u *core.UI, text string, width int) string {
	if text == "" {
		return ""
	}
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	clean := core.SanitizeTerminalText(normalized)
	if clean == "" {
		return ""
	}
	trailingNL := strings.HasSuffix(clean, "\n")
	trimmed := strings.TrimSuffix(clean, "\n")
	if trimmed == "" {
		if trailingNL {
			return "\n"
		}
		return ""
	}

	lines := strings.Split(trimmed, "\n")
	var outLines []string

	for idx := 0; idx < len(lines); {
		line := lines[idx]
		if strings.TrimSpace(line) == "" {
			if len(outLines) == 0 || outLines[len(outLines)-1] != "" {
				outLines = append(outLines, "")
			}
			idx++
			continue
		}

		// 1. Fenced Code-Block
		if fChar, fLen, ok := parseFenceOpen(line); ok {
			idx++
			barPrefix := u.Paint(" ", "bar", false)
			if width > 2 {
				barPrefix += " "
			}
			codeW := max(1, width-Cells(barPrefix))
			for idx < len(lines) {
				if isFenceClose(lines[idx], fChar, fLen) {
					idx++
					break
				}
				for _, seg := range wrapCodeLine(lines[idx], codeW) {
					outLines = append(outLines, barPrefix+seg)
				}
				idx++
			}
			continue
		}

		// 2. Tabelle (Header + Separator + Zeilen)
		if idx+1 < len(lines) && isTableRow(line) && isTableSeparator(lines[idx+1]) {
			header := splitTableCells(line)
			idx += 2
			var rows [][]string
			for idx < len(lines) && strings.TrimSpace(lines[idx]) != "" && isTableRow(lines[idx]) {
				rows = append(rows, splitTableCells(lines[idx]))
				idx++
			}
			outLines = append(outLines, renderTable(u, header, rows, width)...)
			continue
		}

		// 3. Horizontale Regel
		if isHorizontalRule(line) {
			outLines = append(outLines, u.Paint(strings.Repeat("─", width), "muted", false))
			idx++
			continue
		}

		// 4. Überschrift
		if hText, ok := parseHeading(line); ok {
			styled := renderInlineStyled(u, hText, "highlight", true, false)
			outLines = append(outLines, Wrap(styled, width)...)
			idx++
			continue
		}

		// 5. Zitat (Blockquote)
		if qFirst, ok := parseBlockquoteLine(line); ok {
			var qParas []string
			var cur []string
			for idx < len(lines) {
				qLine, isQ := parseBlockquoteLine(lines[idx])
				if !isQ {
					break
				}
				if strings.TrimSpace(qLine) == "" {
					if len(cur) > 0 {
						qParas = append(qParas, strings.Join(cur, " "))
						cur = nil
					}
					qParas = append(qParas, "")
				} else {
					cur = append(cur, strings.TrimSpace(qLine))
				}
				idx++
			}
			if len(cur) > 0 {
				qParas = append(qParas, strings.Join(cur, " "))
			}
			bar := u.Paint("│", "muted", false)
			if width > 2 {
				bar += " "
			}
			qW := max(1, width-Cells(bar))
			for _, qp := range qParas {
				if qp == "" {
					outLines = append(outLines, bar)
					continue
				}
				for _, wl := range Wrap(renderInlineTop(u, qp), qW) {
					outLines = append(outLines, bar+wl)
				}
			}
			continue
		}

		// 6. Liste (ungeordnet / nummeriert)
		if indentCols, _, marker, itemText, ok := parseListItem(line); ok {
			var parts []string
			parts = append(parts, itemText)
			idx++
			for idx < len(lines) {
				next := lines[idx]
				if strings.TrimSpace(next) == "" || startsBlockSpecial(lines, idx) {
					break
				}
				if len(next)-len(strings.TrimLeft(next, " \t")) == 0 && len(parts) > 0 {
					// Eingerückte oder direkt anschließende Fortsetzungszeile im selben Listenpunkt
					parts = append(parts, strings.TrimSpace(next))
					idx++
					continue
				}
				parts = append(parts, strings.TrimSpace(next))
				idx++
			}
			maxIndent := max(0, width/3)
			if indentCols > maxIndent {
				indentCols = maxIndent
			}
			markerStyled := u.Paint(marker, "highlight", false) + " "
			markerW := Cells(markerStyled)
			if indentCols+markerW >= width {
				indentCols = 0
			}
			textW := max(1, width-indentCols-markerW)
			wrapped := Wrap(renderInlineTop(u, strings.Join(parts, " ")), textW)
			indentStr := strings.Repeat(" ", indentCols)
			contStr := strings.Repeat(" ", indentCols+markerW)
			for wi, wl := range wrapped {
				if wi == 0 {
					outLines = append(outLines, indentStr+markerStyled+wl)
				} else {
					outLines = append(outLines, contStr+wl)
				}
			}
			continue
		}

		// 7. Absatz
		var para []string
		for idx < len(lines) && !startsBlockSpecial(lines, idx) {
			para = append(para, strings.TrimSpace(lines[idx]))
			idx++
		}
		if len(para) > 0 {
			wrapped := Wrap(renderInlineTop(u, strings.Join(para, " ")), width)
			outLines = append(outLines, wrapped...)
		} else {
			idx++
		}
	}

	res := strings.Join(outLines, "\n")
	if trailingNL {
		res += "\n"
	}
	return res
}
