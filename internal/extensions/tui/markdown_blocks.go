package tui

import (
	"github.com/Sternrassler/s0lite/internal/termtext"
	"strings"

	"github.com/Sternrassler/s0lite/internal/core"
)

// NARROW ist die minimale Spaltenbreite beim schrittweisen Tabellen-Reflow vor dem Record-Fallback.

// MarkdownExtension rendert Markdown-Ausgaben (Mark "md" vor "input.layout")
// mit Breiten-Cache und Invalidierung über "core.ui.clear".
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

func parseListItem(line string) (indentCols int, marker string, text string, ok bool) {
	leading := 0
	for leading < len(line) && line[leading] == ' ' {
		leading++
	}
	rest := line[leading:]
	if len(rest) >= 2 && (rest[0] == '-' || rest[0] == '*' || rest[0] == '+') && (rest[1] == ' ' || rest[1] == '\t') {
		return leading, "•", strings.TrimSpace(rest[2:]), true
	}
	digits := 0
	for digits < len(rest) && rest[digits] >= '0' && rest[digits] <= '9' {
		digits++
	}
	if digits > 0 && digits <= 9 && digits+1 < len(rest) && (rest[digits] == '.' || rest[digits] == ')') && (rest[digits+1] == ' ' || rest[digits+1] == '\t') {
		return leading, rest[:digits] + ".", strings.TrimSpace(rest[digits+2:]), true
	}
	return 0, "", "", false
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
		for i := range len(c) {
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
		rw := max(termtext.RuneDisplayWidth(r), 0)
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
	w := termtext.Cells(s)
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

	hdrClean, hdrStyled, bodyStyled, colW := prepareStyledTable(u, header, rows, ncols)
	gap := 2 * (ncols - 1)
	naturalTotal := tableTotalWidth(colW, gap)
	if naturalTotal <= width {
		return renderFlatTable(u, hdrStyled, bodyStyled, colW, naturalTotal)
	}

	widths := shrinkTableColumnWidths(colW, gap, width)
	if total := tableTotalWidth(widths, gap); total <= width {
		return renderWrappedTable(u, hdrStyled, bodyStyled, widths, total)
	}

	return renderStackedTable(u, hdrClean, bodyStyled, width)
}

func normalizeTableRow(r []string, ncols int) []string {
	out := make([]string, ncols)
	copy(out, r[:min(len(r), ncols)])
	return out
}

func tableTotalWidth(widths []int, gap int) int {
	sum := gap
	for _, w := range widths {
		sum += w
	}
	return sum
}

func prepareStyledTable(u *core.UI, header []string, rows [][]string, ncols int) ([]string, []string, [][]string, []int) {
	hdrClean := normalizeTableRow(header, ncols)
	hdrStyled := make([]string, ncols)
	colW := make([]int, ncols)
	for c := range ncols {
		hdrStyled[c] = renderInlineStyled(u, hdrClean[c], "highlight", true, false)
		colW[c] = max(1, termtext.Cells(hdrStyled[c]))
	}

	bodyStyled := make([][]string, len(rows))
	for rIdx, rawRow := range rows {
		norm := normalizeTableRow(rawRow, ncols)
		styledRow := make([]string, ncols)
		for c := range ncols {
			styledRow[c] = renderInlineStyled(u, norm[c], "", false, false)
			if cw := termtext.Cells(styledRow[c]); cw > colW[c] {
				colW[c] = cw
			}
		}
		bodyStyled[rIdx] = styledRow
	}
	return hdrClean, hdrStyled, bodyStyled, colW
}

func joinPaddedRow(cells []string, widths []int) string {
	ncols := len(cells)
	parts := make([]string, ncols)
	for c := range ncols {
		if c < ncols-1 {
			parts[c] = padCell(cells[c], widths[c])
		} else {
			parts[c] = cells[c]
		}
	}
	return strings.Join(parts, "  ")
}

func renderFlatTable(u *core.UI, hdrStyled []string, bodyStyled [][]string, colW []int, naturalTotal int) []string {
	out := make([]string, 0, 2+len(bodyStyled))
	out = append(out, joinPaddedRow(hdrStyled, colW))
	out = append(out, u.Paint(strings.Repeat("━", naturalTotal), "rule", false))
	for _, row := range bodyStyled {
		out = append(out, joinPaddedRow(row, colW))
	}
	return out
}

// shrinkTableColumnWidths kürzt schrittweise die breitesten Spalten bis mindestens NARROW = 12.
func shrinkTableColumnWidths(colW []int, gap, width int) []int {
	widths := make([]int, len(colW))
	copy(widths, colW)
	for tableTotalWidth(widths, gap) > width {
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
	return widths
}

func emitWrappedTableRow(cells []string, widths []int) []string {
	ncols := len(cells)
	wrappedCols := make([][]string, ncols)
	maxLines := 1
	for c := range ncols {
		wLines := termtext.WrapText(cells[c], widths[c])
		if len(wLines) == 0 {
			wLines = []string{""}
		}
		wrappedCols[c] = wLines
		if len(wLines) > maxLines {
			maxLines = len(wLines)
		}
	}
	rowLines := make([]string, 0, maxLines)
	for li := range maxLines {
		rowVals := make([]string, ncols)
		for c := range ncols {
			if li < len(wrappedCols[c]) {
				rowVals[c] = wrappedCols[c][li]
			}
		}
		rowLines = append(rowLines, joinPaddedRow(rowVals, widths))
	}
	return rowLines
}

func renderWrappedTable(u *core.UI, hdrStyled []string, bodyStyled [][]string, widths []int, total int) []string {
	var out []string
	out = append(out, emitWrappedTableRow(hdrStyled, widths)...)
	out = append(out, u.Paint(strings.Repeat("━", total), "rule", false))
	rowSep := u.Paint(strings.Repeat("─", total), "rule", false)
	for rIdx, row := range bodyStyled {
		if rIdx > 0 {
			out = append(out, rowSep)
		}
		out = append(out, emitWrappedTableRow(row, widths)...)
	}
	return out
}

// renderStackedTable rendert Datensätze zeilenweise als Record-by-Record-Fallback bei Überbreite.
func renderStackedTable(u *core.UI, hdrClean []string, bodyStyled [][]string, width int) []string {
	var out []string
	recSep := u.Paint(strings.Repeat("─", width), "rule", false)
	for rIdx, row := range bodyStyled {
		if rIdx > 0 {
			out = append(out, recSep)
		}
		for c := range hdrClean {
			out = append(out, renderStackedTableCell(u, hdrClean[c], row[c], width)...)
		}
	}
	return out
}

func renderStackedTableCell(u *core.UI, header, val string, width int) []string {
	lbl := renderInlineStyled(u, header+":", "highlight", true, false)
	line := lbl
	if val != "" {
		line += " " + val
	}
	if termtext.Cells(line) <= width {
		return []string{line}
	}
	lblW := termtext.Cells(lbl)
	if lblW+3 <= width {
		wrappedVal := termtext.WrapText(val, max(1, width-lblW-1))
		if len(wrappedVal) > 0 {
			lines := []string{lbl + " " + wrappedVal[0]}
			pad := strings.Repeat(" ", min(2, max(0, width-1)))
			for _, cont := range wrappedVal[1:] {
				lines = append(lines, termtext.WrapText(pad+cont, width)...)
			}
			return lines
		}
	}
	return termtext.WrapText(line, width)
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
	if _, _, _, ok := parseListItem(line); ok {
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
	clean := termtext.SanitizeTerminalText(normalized)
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
			var blockLines []string
			blockLines, idx = renderFencedCodeBlock(u, lines, idx+1, fChar, fLen, width)
			outLines = append(outLines, blockLines...)
			continue
		}

		// 2. Tabelle (Header + Separator + Zeilen)
		if idx+1 < len(lines) && isTableRow(line) && isTableSeparator(lines[idx+1]) {
			var blockLines []string
			blockLines, idx = renderMarkdownTableBlock(u, lines, idx, width)
			outLines = append(outLines, blockLines...)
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
			outLines = append(outLines, termtext.WrapText(styled, width)...)
			idx++
			continue
		}

		// 5. Zitat (Blockquote)
		if _, ok := parseBlockquoteLine(line); ok {
			var blockLines []string
			blockLines, idx = renderMarkdownBlockquote(u, lines, idx, width)
			outLines = append(outLines, blockLines...)
			continue
		}

		// 6. Liste (ungeordnet / nummeriert)
		if indentCols, marker, itemText, ok := parseListItem(line); ok {
			var blockLines []string
			blockLines, idx = renderMarkdownListItem(u, lines, idx+1, indentCols, marker, itemText, width)
			outLines = append(outLines, blockLines...)
			continue
		}

		// 7. Absatz
		var para []string
		for idx < len(lines) && !startsBlockSpecial(lines, idx) {
			para = append(para, strings.TrimSpace(lines[idx]))
			idx++
		}
		if len(para) > 0 {
			wrapped := termtext.WrapText(renderInlineTop(u, strings.Join(para, " ")), width)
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

func renderMarkdownListItem(u *core.UI, lines []string, idx, indentCols int, marker, itemText string, width int) ([]string, int) {
	parts := []string{itemText}
	for idx < len(lines) {
		next := lines[idx]
		if strings.TrimSpace(next) == "" || startsBlockSpecial(lines, idx) {
			break
		}
		parts = append(parts, strings.TrimSpace(next))
		idx++
	}
	indentCols = min(indentCols, max(0, width/3))
	markerStyled := u.Paint(marker, "highlight", false) + " "
	markerW := termtext.Cells(markerStyled)
	if indentCols+markerW >= width {
		indentCols = 0
	}
	textW := max(1, width-indentCols-markerW)
	wrapped := termtext.WrapText(renderInlineTop(u, strings.Join(parts, " ")), textW)
	indentStr := strings.Repeat(" ", indentCols)
	contStr := strings.Repeat(" ", indentCols+markerW)
	out := make([]string, 0, len(wrapped))
	for wi, wl := range wrapped {
		if wi == 0 {
			out = append(out, indentStr+markerStyled+wl)
		} else {
			out = append(out, contStr+wl)
		}
	}
	return out, idx
}

func renderFencedCodeBlock(u *core.UI, lines []string, idx int, fChar byte, fLen, width int) ([]string, int) {
	barPrefix := u.Paint(" ", "bar", false)
	if width > 2 {
		barPrefix += " "
	}
	codeW := max(1, width-termtext.Cells(barPrefix))
	var out []string
	for idx < len(lines) {
		if isFenceClose(lines[idx], fChar, fLen) {
			idx++
			break
		}
		for _, seg := range wrapCodeLine(lines[idx], codeW) {
			out = append(out, barPrefix+seg)
		}
		idx++
	}
	return out, idx
}

func renderMarkdownTableBlock(u *core.UI, lines []string, idx, width int) ([]string, int) {
	header := splitTableCells(lines[idx])
	idx += 2
	var rows [][]string
	for idx < len(lines) && strings.TrimSpace(lines[idx]) != "" && isTableRow(lines[idx]) {
		rows = append(rows, splitTableCells(lines[idx]))
		idx++
	}
	return renderTable(u, header, rows, width), idx
}

func renderMarkdownBlockquote(u *core.UI, lines []string, idx, width int) ([]string, int) {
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
	innerW := max(1, width-termtext.Cells(bar))
	var out []string
	for _, qp := range qParas {
		if qp == "" {
			out = append(out, bar)
			continue
		}
		styled := renderInlineStyled(u, qp, "muted", false, true)
		for _, wrapped := range termtext.WrapText(styled, innerW) {
			out = append(out, bar+wrapped)
		}
	}
	return out, idx
}
