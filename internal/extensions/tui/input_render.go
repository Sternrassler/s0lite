package tui

import (
	"cmp"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"os"
	"slices"
	"strings"

	"github.com/Sternrassler/s0lite/internal/core"
)

type menuItem struct {
	key         string
	label       string
	description string
	insertText  string
	submitText  string
	current     bool
}

func (i *InputExtension) menuItemsForBox(box *Box) (items []menuItem, isChoiceMenu bool) {
	if box == nil {
		return nil, false
	}
	if choices, _ := box.Snapshot(); len(choices) > 0 {
		return buildChoiceMenuItems(choices, box.Text, box.FreeInput), true
	}
	if !box.Session || !strings.HasPrefix(box.Text, "/") || strings.Contains(box.Text, "\n") {
		return nil, false
	}
	cmds := core.ResolveCommands(i.Commands, i.Kernel)
	if cmds == nil {
		return nil, false
	}
	rest := box.Text[1:]
	if spaceIdx := strings.IndexAny(rest, " \t"); spaceIdx >= 0 {
		optQuery := strings.ToLower(strings.TrimLeft(rest[spaceIdx+1:], " \t"))
		return buildCommandOptionMenuItems(cmds, rest[:spaceIdx], optQuery), false
	}
	return buildCommandNameMenuItems(cmds, strings.ToLower(rest)), false
}

func buildChoiceMenuItems(choices []core.Choice, text string, freeInput bool) []menuItem {
	filtered := filterChoices(choices, text)
	var items []menuItem
	if freeInput {
		if trimmed := strings.TrimSpace(text); trimmed != "" {
			exactIdx := slices.IndexFunc(filtered, func(ch core.Choice) bool { return ch.Value == trimmed })
			if exactIdx > 0 {
				exact := filtered[exactIdx]
				copy(filtered[1:exactIdx+1], filtered[0:exactIdx])
				filtered[0] = exact
			} else if exactIdx < 0 {
				items = append(items, menuItem{
					key:         trimmed,
					label:       fmt.Sprintf("Use %q", trimmed),
					description: "Freie Eingabe übernehmen",
					insertText:  trimmed,
					submitText:  trimmed,
				})
			}
		}
	}
	for _, ch := range filtered {
		lbl := ch.Label
		if lbl == "" {
			lbl = ch.Value
		}
		items = append(items, menuItem{
			key:         ch.Value,
			label:       lbl,
			description: ch.Description,
			insertText:  ch.Value,
			submitText:  ch.Value,
			current:     ch.Current,
		})
	}
	return items
}

func buildCommandOptionMenuItems(cmds *core.CommandRegistry, cmdToken, optQuery string) []menuItem {
	cmd, ok := cmds.Find("/" + cmdToken)
	if !ok || len(cmd.Options) == 0 {
		return nil
	}
	optNames := make([]string, 0, len(cmd.Options))
	for opt := range cmd.Options {
		if optQuery == "" || strings.Contains(strings.ToLower(opt), optQuery) || strings.Contains(strings.ToLower(cmd.Options[opt]), optQuery) {
			optNames = append(optNames, opt)
		}
	}
	slices.Sort(optNames)
	if optQuery != "" {
		slices.SortStableFunc(optNames, func(a, b string) int {
			ra, rb := 1, 1
			if strings.EqualFold(a, optQuery) {
				ra = 0
			}
			if strings.EqualFold(b, optQuery) {
				rb = 0
			}
			return cmp.Compare(ra, rb)
		})
	}
	items := make([]menuItem, 0, len(optNames))
	for _, opt := range optNames {
		full := "/" + cmd.Name + " " + opt
		items = append(items, menuItem{
			key:         opt,
			label:       opt,
			description: cmd.Options[opt],
			insertText:  full,
			submitText:  full,
		})
	}
	return items
}

func matchCommandRank(cmd *core.Command, query string) (int, bool) {
	nameLower := strings.ToLower(cmd.Name)
	matched := false
	rank := 2
	switch {
	case query == "":
		matched = true
	case nameLower == query:
		matched = true
		rank = 0
	case strings.Contains(nameLower, query):
		matched = true
	}
	for _, a := range cmd.Aliases {
		aliasLower := strings.ToLower(a)
		if query != "" && aliasLower == query {
			matched = true
			if rank > 1 {
				rank = 1
			}
		} else if !matched && strings.Contains(aliasLower, query) {
			matched = true
		}
	}
	return rank, matched
}

func buildCommandNameMenuItems(cmds *core.CommandRegistry, query string) []menuItem {
	type rankedMenuItem struct {
		item menuItem
		rank int
	}
	var ranked []rankedMenuItem
	for _, cmd := range cmds.ListCommands() {
		rank, matched := matchCommandRank(cmd, query)
		if !matched {
			continue
		}
		lbl := "/" + cmd.Name
		if len(cmd.Aliases) > 0 {
			lbl += " (" + strings.Join(cmd.Aliases, ", ") + ")"
		}
		ranked = append(ranked, rankedMenuItem{
			item: menuItem{
				key:         cmd.Name,
				label:       lbl,
				description: cmd.Description,
				insertText:  "/" + cmd.Name + " ",
				submitText:  "/" + cmd.Name,
			},
			rank: rank,
		})
	}
	if query != "" {
		slices.SortStableFunc(ranked, func(a, b rankedMenuItem) int {
			return cmp.Compare(a.rank, b.rank)
		})
	}
	items := make([]menuItem, len(ranked))
	for idx, r := range ranked {
		items[idx] = r.item
	}
	return items
}

func boxContentWidth(cols int) int {
	if cols < 10 {
		cols = 10
	}
	// 2 Spalten für den Präfix ("> " bzw. "  ") und 1 Spalte Reserve für die Cursor-Zelle am Zeilenende.
	return max(1, cols-3)
}

func (i *InputExtension) renderBoxLines(box *Box, cols int, final bool) []string {
	u := core.ResolveUI(i.UI)
	if cols < 10 {
		cols = 10
	}
	ruleText := strings.Repeat("─", cols)
	topRule := ruleText
	if box.Label != "" {
		prefix := "─ " + termtext.SanitizeSingleLine(box.Label) + " "
		rem := cols - termtext.Cells(prefix)
		if rem > 0 {
			topRule = prefix + strings.Repeat("─", rem)
		} else {
			topRule = cut(prefix, cols)
		}
	}
	topRule = u.Paint(topRule, "rule", false)
	bottomRule := u.Paint(ruleText, "rule", false)

	contentWidth := boxContentWidth(cols)

	disp := box.displayText()
	rs := []rune(disp)
	spans := termtext.WrapSpans(disp, contentWidth)
	selStart, selEnd, hasSel := box.Selection()
	cursorRow, _, _ := box.visualCursor(contentWidth)
	dumbMode := !final && !box.KeysOnly && u != nil && u.TTY() && isDumbTerm()
	selOpened := false
	selClosed := false

	var bodyLines []string
	for rowIdx, sp := range spans {
		var lineBuf strings.Builder
		if rowIdx == 0 {
			lineBuf.WriteString(u.Paint("> ", "highlight", false))
		} else {
			lineBuf.WriteString("  ")
		}
		for rIdx := sp.RuneStart; rIdx < sp.RuneEnd && rIdx < len(rs); rIdx++ {
			chStr := string(rs[rIdx])
			if dumbMode {
				if rIdx == box.Pos {
					lineBuf.WriteByte('|')
				}
				if hasSel && !selOpened && rIdx >= selStart {
					lineBuf.WriteByte('[')
					selOpened = true
				}
				lineBuf.WriteString(chStr)
				if hasSel && selOpened && !selClosed && rIdx >= selEnd-1 {
					lineBuf.WriteByte(']')
					selClosed = true
				}
				continue
			}
			isCur := !final && !box.KeysOnly && rIdx == box.Pos
			inSel := !final && hasSel && rIdx >= selStart && rIdx < selEnd
			switch {
			case isCur:
				lineBuf.WriteString(renderCursorCell(u, chStr))
			case inSel:
				lineBuf.WriteString(renderSelectionCell(u, chStr))
			default:
				lineBuf.WriteString(chStr)
			}
		}
		if dumbMode && hasSel && selOpened && !selClosed && rowIdx == len(spans)-1 {
			lineBuf.WriteByte(']')
			selClosed = true
		}
		if !final && !box.KeysOnly && rowIdx == cursorRow && box.Pos >= sp.RuneEnd {
			if dumbMode {
				lineBuf.WriteByte('|')
			} else {
				lineBuf.WriteString(renderCursorCell(u, " "))
			}
		}
		bodyLines = append(bodyLines, cut(lineBuf.String(), cols))
	}

	lines := make([]string, 0, len(bodyLines)+2)
	lines = append(lines, topRule)
	lines = append(lines, bodyLines...)
	lines = append(lines, bottomRule)
	return lines
}

func renderCursorCell(u *core.UI, cell string) string {
	if u == nil || !u.TTY() || isDumbTerm() {
		return cell
	}
	if os.Getenv("NO_COLOR") == "" {
		return "\x1b[7;" + core.ColorSGR("highlight") + "m" + cell + "\x1b[0m"
	}
	return "\x1b[7m" + cell + "\x1b[0m"
}

func renderSelectionCell(u *core.UI, cell string) string {
	if u == nil || !u.TTY() || isDumbTerm() {
		return cell
	}
	return "\x1b[7m" + cell + "\x1b[0m"
}

// renderMenuLines formatiert Menüeinträge mit max. MENU_ROWS (bzw. rows-10), umbrochener
// Beschreibung für den ausgewählten Eintrag und Scrollbar in der letzten Spalte.
func renderMenuLines(u *core.UI, items []menuItem, selectedIdx int, scroll *int, cols, rows int) []string {
	if len(items) == 0 {
		return nil
	}
	if cols < 10 {
		cols = 10
	}
	maxRows := MENU_ROWS
	if rows > 0 && rows-10 < maxRows {
		maxRows = max(1, rows-10)
	}
	if selectedIdx < 0 {
		selectedIdx = 0
	}
	if selectedIdx >= len(items) {
		selectedIdx = len(items) - 1
	}

	cleanLabels := make([]string, len(items))
	cleanDescs := make([]string, len(items))
	labelWidth := 0
	for idx, it := range items {
		cleanLabels[idx] = termtext.SanitizeSingleLine(it.label)
		cleanDescs[idx] = termtext.SanitizeSingleLine(it.description)
		if w := termtext.Cells(cleanLabels[idx]); w > labelWidth {
			labelWidth = w
		}
	}
	if labelWidth > cols/2 {
		labelWidth = cols / 2
	}

	// Bestimme sichtbares Fenster [start, end)
	start := 0
	if scroll != nil {
		start = *scroll
	}
	if start > selectedIdx {
		start = selectedIdx
	}
	if start < 0 {
		start = 0
	}

	needScrollbar := len(items) > maxRows
	availCols := cols
	if needScrollbar {
		availCols = cols - 1
	}
	descWidth := max(availCols-2-labelWidth-2, 8)

	// Stelle sicher, dass selectedIdx im sichtbaren Zeilenbudget liegt
	var rendered [][]string
	for {
		rendered = rendered[:0]
		usedRows := 0
		fitsSelected := false
		for idx := start; idx < len(items); idx++ {
			itemLines := formatMenuItemLines(u, cleanLabels[idx], cleanDescs[idx], idx == selectedIdx, labelWidth, descWidth, availCols)
			if usedRows+len(itemLines) > maxRows && len(rendered) > 0 {
				break
			}
			if len(itemLines) > maxRows {
				itemLines = itemLines[:maxRows]
			}
			rendered = append(rendered, itemLines)
			usedRows += len(itemLines)
			if idx == selectedIdx {
				fitsSelected = true
			}
		}
		if fitsSelected || start >= selectedIdx {
			break
		}
		start++
	}
	if scroll != nil {
		*scroll = start
	}

	var flat []string
	for _, group := range rendered {
		flat = append(flat, group...)
	}

	if len(items) > len(rendered) {
		needScrollbar = true
	}
	if !needScrollbar || len(flat) == 0 {
		return flat
	}
	return appendMenuScrollbar(u, flat, availCols, start, len(rendered), len(items))
}

func formatMenuItemLines(u *core.UI, rawLabel, desc string, selected bool, labelWidth, descWidth, availCols int) []string {
	lbl := cut(rawLabel, labelWidth)
	pad := strings.Repeat(" ", max(0, labelWidth-termtext.Cells(lbl)))
	prefix := "  "
	lblOut := lbl
	if selected {
		prefix = u.Paint("▸ ", "highlight", true)
		lblOut = u.Paint(lbl, "highlight", true)
	}
	if selected && desc != "" {
		wrappedDesc := termtext.WrapText(desc, descWidth)
		out := make([]string, len(wrappedDesc))
		out[0] = cut(prefix+lblOut+pad+"  "+wrappedDesc[0], availCols)
		contPrefix := strings.Repeat(" ", 2+labelWidth+2)
		for wi := 1; wi < len(wrappedDesc); wi++ {
			out[wi] = cut(contPrefix+wrappedDesc[wi], availCols)
		}
		return out
	}
	line := prefix + lblOut + pad
	if desc != "" {
		line += "  " + u.Paint(desc, "muted", false)
	}
	return []string{cut(line, availCols)}
}

func appendMenuScrollbar(u *core.UI, flat []string, availCols, start, vis, total int) []string {
	barH := len(flat)
	thumbLen := min(max(1, (vis*barH)/total), barH)
	thumbStart := 0
	if total > vis {
		thumbStart = (start * (barH - thumbLen)) / (total - vis)
	}
	for r := range barH {
		w := termtext.Cells(flat[r])
		pad := strings.Repeat(" ", max(0, availCols-w))
		barChar := u.Paint("│", "rule", false)
		if r >= thumbStart && r < thumbStart+thumbLen {
			barChar = u.Paint("┃", "highlight", false)
		}
		flat[r] = flat[r] + pad + barChar
	}
	return flat
}

func (i *InputExtension) RenderAllLines(box *Box, cols, rows int) []string {
	box.syncPendingChoices()
	box.syncPendingText()
	u := core.ResolveUI(i.UI)
	var lines []string

	// Slots Above, Notes und Live bewahren bewusst SGR-/Cut-Formatierung (z. B. Statusline/Progress);
	// die Bereinigung nicht vertrauenswürdiger Inhalte liegt in der Verantwortung der jeweiligen Hook-Geber.
	for _, l := range i.Above(box) {
		lines = append(lines, cut(l, cols))
	}
	for _, l := range i.Notes() {
		lines = append(lines, cut(l, cols))
	}
	i.mu.Lock()
	live := append([]string(nil), i.Live...)
	i.mu.Unlock()
	for _, l := range live {
		lines = append(lines, cut(l, cols))
	}

	_, note := box.Snapshot()
	if cleanNote := termtext.SanitizeSingleLine(note); strings.TrimSpace(cleanNote) != "" {
		lines = append(lines, cut(u.Paint(cleanNote, "warning", false), cols))
	}

	lines = append(lines, i.renderBoxLines(box, cols, false)...)

	items, _ := i.menuItemsForBox(box)
	if len(items) > 0 {
		menuLines := renderMenuLines(u, items, box.menuIdx, &box.menuScroll, cols, rows)
		lines = append(lines, menuLines...)
	} else {
		for _, h := range i.Hints(box) {
			lines = append(lines, cut(u.Paint(termtext.SanitizeSingleLine(h), "muted", false), cols))
		}
	}
	return lines
}
