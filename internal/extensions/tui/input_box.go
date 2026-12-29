package tui

import (
	"context"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/Sternrassler/s0lite/internal/core"
)

// Choice ist ein Abwärtskompatibilitäts-Alias für core.Choice.
type Choice = core.Choice

type undoSnapshot struct {
	text   string
	pos    int
	anchor int
}

// Box kapselt den Zustand und die Editierlogik einer Eingabebox oder eines Dialogs.
type Box struct {
	Label      string
	Text       string
	Pos        int
	Anchor     int
	GoalCol    int
	Secret     bool
	KeysOnly   bool
	AllowEmpty bool
	AnyKey     bool
	FreeInput  bool
	Session    bool
	Choices    []Choice
	Note       string
	OnKey      func(ctx context.Context, box *Box, key KeyEvent) bool
	OnResize   func(cols, rows int)
	Validate   func(value string) string

	mu                sync.Mutex
	coreBox           *core.DialogBox
	bridgeCoreBox     *core.DialogBox
	refreshCh         chan struct{}
	pendingChoiceSync bool
	pendingText       string
	hasPendingText    bool
	validationActive  bool
	savedNote         string
	undo              []undoSnapshot
	redo              []undoSnapshot
	undoKind          string
	menuIdx           int
	menuScroll        int
	histIdx           int
	draft             string
	histLoaded        bool
}

// NewBox erzeugt eine initialisierte Box-Instanz.
func NewBox() *Box {
	return &Box{
		Anchor:    -1,
		GoalCol:   -1,
		histIdx:   -1,
		refreshCh: make(chan struct{}, 1),
	}
}

var _ core.InputBoxPort = (*Box)(nil)

// IsSession meldet, ob die Box eine aktive Chat-Session-Eingabebox ist.
func (b *Box) IsSession() bool {
	return b != nil && b.Session
}

// IsKeysOnly meldet, ob die Box nur Tastenbefehle ohne freien Text akzeptiert.
func (b *Box) IsKeysOnly() bool {
	return b != nil && b.KeysOnly
}

// CurrentText liefert den aktuellen Text der Box threadsicher.
func (b *Box) CurrentText() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	text := b.Text
	b.mu.Unlock()
	return text
}

func sanitizeRuneOffset(raw []rune, idx int) int {
	if idx <= 0 {
		return 0
	}
	if idx > len(raw) {
		idx = len(raw)
	}
	return utf8.RuneCountInString(sanitizeBoxText(string(raw[:idx])))
}

func (b *Box) ensureInit() {
	if b == nil {
		return
	}
	if b.Anchor == 0 && b.Pos == 0 && b.undoKind == "" && !b.histLoaded && b.refreshCh == nil {
		b.Anchor = -1
		b.GoalCol = -1
		b.histIdx = -1
	}
	if b.refreshCh == nil {
		b.refreshCh = make(chan struct{}, 1)
	}
	if norm := sanitizeBoxText(b.Text); norm != b.Text {
		rawRunes := []rune(b.Text)
		if b.Pos > 0 {
			b.Pos = sanitizeRuneOffset(rawRunes, b.Pos)
		}
		if b.Anchor >= 0 {
			b.Anchor = sanitizeRuneOffset(rawRunes, b.Anchor)
		}
		b.Text = norm
	}
	rsLen := utf8.RuneCountInString(b.Text)
	if b.Pos < 0 {
		b.Pos = 0
	} else if b.Pos > rsLen {
		b.Pos = rsLen
	}
	if b.Anchor > rsLen {
		b.Anchor = rsLen
	}
}

// SetText aktualisiert den Eingabetext einer laufenden Box threadsicher und stößt ein Refresh an.
func (b *Box) SetText(text string) {
	if b == nil {
		return
	}
	clean := sanitizeBoxText(text)
	b.mu.Lock()
	b.pendingText = clean
	b.hasPendingText = true
	ch := b.refreshCh
	bridge := b.bridgeCoreBox
	b.mu.Unlock()

	if bridge != nil {
		bridge.SetText(clean)
	}
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (b *Box) syncPendingText() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if !b.hasPendingText {
		b.mu.Unlock()
		return
	}
	b.hasPendingText = false
	text := b.pendingText
	b.pendingText = ""
	b.mu.Unlock()

	b.ensureInit()
	b.pushUndo("prefill")
	b.Text = text
	b.Pos = utf8.RuneCountInString(text)
	b.Anchor = -1
	b.GoalCol = -1
	b.histIdx = -1
}

// SetUpdate aktualisiert Choices und Note einer laufenden Dialog-Box threadsicher und stößt ein Refresh an.
func (b *Box) SetUpdate(choices []Choice, note string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	if choices != nil {
		cp := make([]Choice, len(choices))
		copy(cp, choices)
		b.Choices = cp
		b.pendingChoiceSync = true
	}
	b.Note = note
	b.validationActive = false
	b.savedNote = ""
	ch := b.refreshCh
	bridge := b.bridgeCoreBox
	b.mu.Unlock()

	if bridge != nil {
		bridge.SetUpdate(choices, note)
	}
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (b *Box) setValidationNote(msg string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	if !b.validationActive {
		b.savedNote = b.Note
		b.validationActive = true
	}
	b.Note = msg
	b.mu.Unlock()
}

func (b *Box) clearValidationNote() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.validationActive {
		b.Note = b.savedNote
		b.savedNote = ""
		b.validationActive = false
	}
	b.mu.Unlock()
}

func (b *Box) syncPendingChoices() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if !b.pendingChoiceSync {
		b.mu.Unlock()
		return
	}
	b.pendingChoiceSync = false
	choices := make([]Choice, len(b.Choices))
	copy(choices, b.Choices)
	b.mu.Unlock()

	b.menuIdx = 0
	b.menuScroll = 0
	for idx, ch := range choices {
		if ch.Current {
			b.menuIdx = idx
			break
		}
	}
}

// DialogLabel liefert das bereinigte Label der Box threadsicher.
func (b *Box) DialogLabel() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	label := b.Label
	b.mu.Unlock()
	return sanitizeBoxText(label)
}

// Snapshot liefert eine threadsichere Kopie von Choices und Note.
func (b *Box) Snapshot() ([]Choice, string) {
	if b == nil {
		return nil, ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var choices []Choice
	if len(b.Choices) > 0 {
		choices = make([]Choice, len(b.Choices))
		copy(choices, b.Choices)
	}
	return choices, b.Note
}

func (b *Box) pushUndo(kind string) {
	if b.Secret {
		return
	}
	b.redo = nil
	if kind == "word" && b.undoKind == "word" && len(b.undo) > 0 {
		return
	}
	if kind == "space" && b.undoKind == "space" && len(b.undo) > 0 {
		return
	}
	b.undo = append(b.undo, undoSnapshot{
		text:   b.Text,
		pos:    b.Pos,
		anchor: b.Anchor,
	})
	if len(b.undo) > MaxUndo {
		b.undo = append([]undoSnapshot(nil), b.undo[len(b.undo)-MaxUndo:]...)
	}
	b.undoKind = kind
}

// Undo stellt den vorherigen Zustand aus der Undo-Historie wieder her (max. 100 Schritte, nicht bei Secret).
func (b *Box) applyUndoStep(from, to *[]undoSnapshot) bool {
	if b == nil || b.Secret || len(*from) == 0 {
		return false
	}
	b.ensureInit()
	snap := (*from)[len(*from)-1]
	*from = (*from)[:len(*from)-1]
	*to = append(*to, undoSnapshot{
		text:   b.Text,
		pos:    b.Pos,
		anchor: b.Anchor,
	})
	if len(*to) > MaxUndo {
		*to = append([]undoSnapshot(nil), (*to)[len(*to)-MaxUndo:]...)
	}
	b.Text = snap.text
	b.Pos = snap.pos
	b.Anchor = snap.anchor
	b.GoalCol = -1
	b.undoKind = ""
	return true
}

func (b *Box) Undo() bool {
	return b.applyUndoStep(&b.undo, &b.redo)
}

// Redo stellt einen per Undo verworfenen Zustand wieder her.
func (b *Box) Redo() bool {
	return b.applyUndoStep(&b.redo, &b.undo)
}

// Selection liefert den aktiven Auswahlbereich [start, end) in Runes.
func (b *Box) Selection() (start, end int, ok bool) {
	if b == nil || b.Anchor < 0 || b.Anchor == b.Pos {
		return 0, 0, false
	}
	if b.Anchor < b.Pos {
		return b.Anchor, b.Pos, true
	}
	return b.Pos, b.Anchor, true
}

func (b *Box) clearSelection() {
	b.Anchor = -1
}

func (b *Box) deleteSelectionLocked(undoKind string) bool {
	start, end, ok := b.Selection()
	if !ok {
		return false
	}
	b.pushUndo(undoKind)
	rs := []rune(b.Text)
	out := make([]rune, 0, len(rs)-(end-start))
	out = append(out, rs[:start]...)
	out = append(out, rs[end:]...)
	b.Text = string(out)
	b.Pos = start
	b.Anchor = -1
	b.GoalCol = -1
	return true
}

// Insert fügt Text an der Cursor-Position ein (mit wortweiser Undo-Gruppierung).
func (b *Box) Insert(s string) {
	if b == nil || s == "" {
		return
	}
	s = sanitizeBoxText(s)
	if s == "" {
		return
	}
	b.ensureInit()
	rsInsert := []rune(s)
	kind := "other"
	if len(rsInsert) == 1 {
		if unicode.IsSpace(rsInsert[0]) {
			kind = "space"
		} else {
			kind = "word"
		}
	}
	if _, _, hasSel := b.Selection(); hasSel {
		b.deleteSelectionLocked("other")
	} else {
		b.pushUndo(kind)
	}
	rs := []rune(b.Text)
	out := make([]rune, 0, len(rs)+len(rsInsert))
	out = append(out, rs[:b.Pos]...)
	out = append(out, rsInsert...)
	out = append(out, rs[b.Pos:]...)
	b.Text = string(out)
	b.Pos += len(rsInsert)
	b.Anchor = -1
	b.GoalCol = -1
	b.histIdx = -1
}

// Paste fügt normalisierten Paste-Text als einzelnen Undo-Schritt ein.
func (b *Box) Paste(s string) {
	if b == nil {
		return
	}
	b.ensureInit()
	norm := normalizePasteText(s)
	if norm == "" {
		return
	}
	if _, _, hasSel := b.Selection(); hasSel {
		b.deleteSelectionLocked("paste")
	} else {
		b.pushUndo("paste")
	}
	rs := []rune(b.Text)
	ins := []rune(norm)
	out := make([]rune, 0, len(rs)+len(ins))
	out = append(out, rs[:b.Pos]...)
	out = append(out, ins...)
	out = append(out, rs[b.Pos:]...)
	b.Text = string(out)
	b.Pos += len(ins)
	b.Anchor = -1
	b.GoalCol = -1
	b.histIdx = -1
}

// Backspace löscht die aktive Selektion oder das Zeichen links vom Cursor.
func (b *Box) Backspace() bool {
	if b == nil {
		return false
	}
	b.ensureInit()
	if b.deleteSelectionLocked("delete") {
		b.histIdx = -1
		return true
	}
	if b.Pos <= 0 {
		return false
	}
	b.pushUndo("delete")
	rs := []rune(b.Text)
	out := make([]rune, 0, len(rs)-1)
	out = append(out, rs[:b.Pos-1]...)
	out = append(out, rs[b.Pos:]...)
	b.Text = string(out)
	b.Pos--
	b.GoalCol = -1
	b.histIdx = -1
	return true
}

// Delete löscht die aktive Selektion oder das Zeichen rechts vom Cursor.
func (b *Box) Delete() bool {
	if b == nil {
		return false
	}
	b.ensureInit()
	if b.deleteSelectionLocked("delete") {
		b.histIdx = -1
		return true
	}
	rs := []rune(b.Text)
	if b.Pos >= len(rs) {
		return false
	}
	b.pushUndo("delete")
	out := make([]rune, 0, len(rs)-1)
	out = append(out, rs[:b.Pos]...)
	out = append(out, rs[b.Pos+1:]...)
	b.Text = string(out)
	b.GoalCol = -1
	b.histIdx = -1
	return true
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

func wordLeftPos(rs []rune, pos int) int {
	i := pos
	for i > 0 && !isWordRune(rs[i-1]) {
		i--
	}
	for i > 0 && isWordRune(rs[i-1]) {
		i--
	}
	return i
}

func wordRightPos(rs []rune, pos int) int {
	i := pos
	for i < len(rs) && !isWordRune(rs[i]) {
		i++
	}
	for i < len(rs) && isWordRune(rs[i]) {
		i++
	}
	return i
}

// DeleteWordLeft löscht das Wort links vom Cursor.
func (b *Box) DeleteWordLeft() bool {
	if b == nil {
		return false
	}
	b.ensureInit()
	if b.deleteSelectionLocked("delete") {
		b.histIdx = -1
		return true
	}
	if b.Pos <= 0 {
		return false
	}
	rs := []rune(b.Text)
	target := wordLeftPos(rs, b.Pos)
	if target == b.Pos {
		return false
	}
	b.pushUndo("delete")
	out := make([]rune, 0, len(rs)-(b.Pos-target))
	out = append(out, rs[:target]...)
	out = append(out, rs[b.Pos:]...)
	b.Text = string(out)
	b.Pos = target
	b.GoalCol = -1
	b.histIdx = -1
	return true
}

// DeleteWordRight löscht das Wort rechts vom Cursor.
func (b *Box) DeleteWordRight() bool {
	if b == nil {
		return false
	}
	b.ensureInit()
	if b.deleteSelectionLocked("delete") {
		b.histIdx = -1
		return true
	}
	rs := []rune(b.Text)
	if b.Pos >= len(rs) {
		return false
	}
	target := wordRightPos(rs, b.Pos)
	if target == b.Pos {
		return false
	}
	b.pushUndo("delete")
	out := make([]rune, 0, len(rs)-(target-b.Pos))
	out = append(out, rs[:b.Pos]...)
	out = append(out, rs[target:]...)
	b.Text = string(out)
	b.GoalCol = -1
	b.histIdx = -1
	return true
}

func (b *Box) applyMove(newPos int, sel bool) {
	if sel {
		if b.Anchor < 0 {
			b.Anchor = b.Pos
		}
	} else {
		b.Anchor = -1
	}
	b.Pos = newPos
}

// MoveLeft bewegt den Cursor um ein Zeichen nach links (optional mit Selektion).
func (b *Box) MoveLeft(sel bool) {
	b.ensureInit()
	b.GoalCol = -1
	if !sel {
		if start, _, ok := b.Selection(); ok {
			b.Pos = start
			b.Anchor = -1
			return
		}
	}
	if b.Pos > 0 {
		b.applyMove(b.Pos-1, sel)
	} else if !sel {
		b.clearSelection()
	}
}

// MoveRight bewegt den Cursor um ein Zeichen nach rechts (optional mit Selektion).
func (b *Box) MoveRight(sel bool) {
	b.ensureInit()
	b.GoalCol = -1
	if !sel {
		if _, end, ok := b.Selection(); ok {
			b.Pos = end
			b.Anchor = -1
			return
		}
	}
	rsLen := utf8.RuneCountInString(b.Text)
	if b.Pos < rsLen {
		b.applyMove(b.Pos+1, sel)
	} else if !sel {
		b.clearSelection()
	}
}

// MoveWordLeft springt wortweise nach links.
func (b *Box) MoveWordLeft(sel bool) {
	b.ensureInit()
	b.GoalCol = -1
	rs := []rune(b.Text)
	b.applyMove(wordLeftPos(rs, b.Pos), sel)
}

// MoveWordRight springt wortweise nach rechts.
func (b *Box) MoveWordRight(sel bool) {
	b.ensureInit()
	b.GoalCol = -1
	rs := []rune(b.Text)
	b.applyMove(wordRightPos(rs, b.Pos), sel)
}

// MoveStart springt an den Textanfang.
func (b *Box) MoveStart(sel bool) {
	b.ensureInit()
	b.GoalCol = -1
	b.applyMove(0, sel)
}

// MoveFinish springt an das Textende.
func (b *Box) MoveFinish(sel bool) {
	b.ensureInit()
	b.GoalCol = -1
	b.applyMove(utf8.RuneCountInString(b.Text), sel)
}

func (b *Box) displayText() string {
	if b == nil {
		return ""
	}
	b.ensureInit()
	if b.Secret {
		return strings.Repeat("•", utf8.RuneCountInString(b.Text))
	}
	return b.Text
}

func (b *Box) visualCursor(width int) (row, col int, spans []termtext.Span) {
	disp := b.displayText()
	spans = termtext.WrapSpans(disp, width)
	rs := []rune(disp)
	row = len(spans) - 1
	for idx, sp := range spans {
		if b.Pos >= sp.RuneStart && b.Pos <= sp.RuneEnd {
			row = idx
			col = termtext.Cells(string(rs[sp.RuneStart:b.Pos]))
			return row, col, spans
		}
		if idx+1 < len(spans) && b.Pos > sp.RuneEnd && b.Pos < spans[idx+1].RuneStart {
			row = idx
			col = termtext.Cells(string(rs[sp.RuneStart:sp.RuneEnd]))
			return row, col, spans
		}
	}
	last := spans[row]
	end := max(min(b.Pos, last.RuneEnd), last.RuneStart)
	col = termtext.Cells(string(rs[last.RuneStart:end]))
	return row, col, spans
}

func runeIndexAtCol(rs []rune, sp termtext.Span, targetCol int) int {
	if targetCol <= 0 {
		return sp.RuneStart
	}
	col := 0
	bestIdx := sp.RuneStart
	for idx := sp.RuneStart; idx < sp.RuneEnd && idx < len(rs); idx++ {
		rw := max(termtext.RuneDisplayWidth(rs[idx]), 0)
		if col+rw > targetCol {
			break
		}
		col += rw
		bestIdx = idx + 1
	}
	return bestIdx
}

func (b *Box) moveVisualLineBoundary(width int, sel, end bool) {
	b.ensureInit()
	b.GoalCol = -1
	row, _, spans := b.visualCursor(width)
	pos := spans[row].RuneStart
	if end {
		pos = spans[row].RuneEnd
	}
	b.applyMove(pos, sel)
}

// MoveHome springt an den Anfang der aktuellen visuellen Zeile.
func (b *Box) MoveHome(width int, sel bool) {
	b.moveVisualLineBoundary(width, sel, false)
}

// MoveEnd springt ans Ende der aktuellen visuellen Zeile.
func (b *Box) MoveEnd(width int, sel bool) {
	b.moveVisualLineBoundary(width, sel, true)
}

// MoveUp bewegt den Cursor eine visuelle Zeile nach oben unter Erhalt der Zielspalte.
// Gibt false zurück, wenn der Cursor bereits in der ersten visuellen Zeile steht.
func (b *Box) MoveUp(width int, sel bool) bool {
	b.ensureInit()
	row, col, spans := b.visualCursor(width)
	if row == 0 {
		return false
	}
	if b.GoalCol < 0 {
		b.GoalCol = col
	}
	rs := []rune(b.displayText())
	target := runeIndexAtCol(rs, spans[row-1], b.GoalCol)
	b.applyMove(target, sel)
	return true
}

// MoveDown bewegt den Cursor eine visuelle Zeile nach unten unter Erhalt der Zielspalte.
// Gibt false zurück, wenn der Cursor bereits in der letzten visuellen Zeile steht.
func (b *Box) MoveDown(width int, sel bool) bool {
	b.ensureInit()
	row, col, spans := b.visualCursor(width)
	if row >= len(spans)-1 {
		return false
	}
	if b.GoalCol < 0 {
		b.GoalCol = col
	}
	rs := []rune(b.displayText())
	target := runeIndexAtCol(rs, spans[row+1], b.GoalCol)
	b.applyMove(target, sel)
	return true
}

// filterChoices filtert choices anhand aller Wörter aus query (Groß-/Kleinschreibung ignoriert).
func filterChoices(choices []Choice, query string) []Choice {
	words := strings.Fields(strings.ToLower(query))
	if len(words) == 0 {
		cp := make([]Choice, len(choices))
		copy(cp, choices)
		return cp
	}
	var out []Choice
	for _, ch := range choices {
		hay := strings.ToLower(ch.Label + " " + ch.Value + " " + ch.Description)
		matched := true
		for _, w := range words {
			if !strings.Contains(hay, w) {
				matched = false
				break
			}
		}
		if matched {
			out = append(out, ch)
		}
	}
	return out
}

func sanitizeBoxChoices(choices []Choice) []Choice {
	if len(choices) == 0 {
		return nil
	}
	out := make([]Choice, len(choices))
	for i, ch := range choices {
		ch.Label = sanitizeBoxText(ch.Label)
		ch.Description = sanitizeBoxText(ch.Description)
		out[i] = ch
	}
	return out
}

func boxFromCoreDialog(src *core.DialogBox) *Box {
	if src == nil {
		return nil
	}
	choices, note := src.Snapshot()
	clean := sanitizeBoxText(src.ConsumeInitialText())
	box := NewBox()
	box.Label = sanitizeBoxText(src.DialogLabel())
	box.Text = clean
	box.Pos = utf8.RuneCountInString(clean)
	box.Secret = src.Secret
	box.KeysOnly = src.KeysOnly
	box.AllowEmpty = src.AllowEmpty
	box.AnyKey = src.AnyKey
	box.FreeInput = src.FreeInput
	box.Choices = sanitizeBoxChoices(choices)
	box.Note = sanitizeBoxText(note)
	box.OnResize = src.OnResize
	box.Validate = src.Validate
	box.coreBox = src
	return box
}

func (b *Box) toCoreDialog() *core.DialogBox {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	if b.coreBox != nil {
		dlg := b.coreBox
		b.mu.Unlock()
		return dlg
	}
	if b.bridgeCoreBox != nil {
		dlg := b.bridgeCoreBox
		b.mu.Unlock()
		return dlg
	}
	label := sanitizeBoxText(b.Label)
	text := b.Text
	if b.hasPendingText {
		text = b.pendingText
	}
	choices := sanitizeBoxChoices(b.Choices)
	note := sanitizeBoxText(b.Note)
	dlg := core.NewDialogBox()
	dlg.Label = label
	dlg.Text = sanitizeBoxText(text)
	dlg.Secret = b.Secret
	dlg.KeysOnly = b.KeysOnly
	dlg.AllowEmpty = b.AllowEmpty
	dlg.AnyKey = b.AnyKey
	dlg.FreeInput = b.FreeInput
	dlg.Choices = choices
	dlg.Note = note
	dlg.OnResize = b.OnResize
	dlg.Validate = b.Validate
	b.bridgeCoreBox = dlg
	b.mu.Unlock()
	return dlg
}

func (b *Box) syncCoreBox() {
	if b == nil || b.coreBox == nil {
		return
	}
	if choices, note, ok := b.coreBox.ConsumePendingChoices(); ok {
		cleanChoices := sanitizeBoxChoices(choices)
		cleanNote := sanitizeBoxText(note)
		b.mu.Lock()
		b.Choices = cleanChoices
		b.pendingChoiceSync = true
		b.Note = cleanNote
		b.validationActive = false
		b.savedNote = ""
		b.mu.Unlock()
	} else {
		_, note := b.coreBox.Snapshot()
		cleanNote := sanitizeBoxText(note)
		b.mu.Lock()
		if !b.validationActive && b.Note != cleanNote {
			b.Note = cleanNote
		}
		b.mu.Unlock()
	}
	if text, ok := b.coreBox.ConsumePendingText(); ok {
		clean := sanitizeBoxText(text)
		b.mu.Lock()
		b.pendingText = clean
		b.hasPendingText = true
		b.mu.Unlock()
	}
}

// Screen verwaltet das flickerfreie Scrollback-only-Rendering am unteren Terminalrand
// und puffert abgegebene Slash-Commands via Trace bis zum ersten Output.

// ClearInput leert den Eingabetext der Box und setzt Cursor-, Auswahl- und History-Zustand zurueck.
func (b *Box) ClearInput() {
	if b == nil {
		return
	}
	b.Text = ""
	b.Pos = 0
	b.Anchor = -1
	b.GoalCol = -1
	b.histIdx = -1
}

// RecallLines stellt gespeicherte Nachrichten mit Undo-Punkt vor den aktuellen Box-Inhalt.
func (b *Box) RecallLines(msgs []string) {
	if b == nil || len(msgs) == 0 {
		return
	}
	b.ensureInit()
	b.pushUndo("recall")
	joined := sanitizeBoxText(strings.Join(msgs, "\n"))
	if strings.TrimSpace(b.Text) != "" {
		b.Text = joined + "\n" + b.Text
	} else {
		b.Text = joined
	}
	b.Pos = utf8.RuneCountInString(b.Text)
	b.Anchor = -1
	b.GoalCol = -1
	b.histIdx = -1
}

// DeleteRuneRange loescht den Runen-Bereich [start:end] mit Undo-Punkt und setzt Cursor/History sauber.
func (b *Box) DeleteRuneRange(start, end int) {
	if b == nil {
		return
	}
	rs := []rune(b.Text)
	if start < 0 || end > len(rs) || start >= end {
		return
	}
	b.pushUndo("delete")
	out := make([]rune, 0, len(rs)-(end-start))
	out = append(out, rs[:start]...)
	out = append(out, rs[end:]...)
	b.Text = string(out)
	if b.Pos >= end {
		b.Pos -= (end - start)
	} else if b.Pos > start {
		b.Pos = start
	}
	b.GoalCol = -1
	b.histIdx = -1
}

// SetValidationNote setzt eine temporaere Validierungsmeldung oberhalb der Eingabebox.
func (b *Box) SetValidationNote(msg string) {
	b.setValidationNote(msg)
}

// ClearValidationNote entfernt eine aktive Validierungsmeldung.
func (b *Box) ClearValidationNote() {
	b.clearValidationNote()
}

// SelectedChoice liefert den aktuell im gefilterten Menue markierten Eintrag.
func (b *Box) SelectedChoice() (Choice, bool) {
	if b == nil {
		return Choice{}, false
	}
	choices, _ := b.Snapshot()
	filtered := filterChoices(choices, b.Text)
	if len(filtered) == 0 {
		return Choice{}, false
	}
	idx := max(b.menuIdx, 0)
	if idx >= len(filtered) {
		idx = len(filtered) - 1
	}
	return filtered[idx], true
}

// UpdateMenuState aktualisiert Menue-Eintraege und Hinweis atomar unter dem Box-Mutex.
func (b *Box) UpdateMenuState(choices []Choice, note string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.Choices = choices
	b.Note = note
	b.validationActive = false
	b.savedNote = ""
	b.mu.Unlock()
}
