package extensions

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
)

func TestCellsWrapCutAndLayout(t *testing.T) {
	// Cells: ANSI=0, CJK/Emoji=2, Combining=0, Backspace=-1
	if got := Cells("abc"); got != 3 {
		t.Fatalf("Cells(abc) = %d, erwartet 3", got)
	}
	if got := Cells("\x1b[31mrot\x1b[0m\x1b]8;;https://example.org\x1b\\x\x1b]8;;\x1b\\"); got != 4 {
		t.Fatalf("Cells mit ANSI/OSC = %d, erwartet 4", got)
	}
	if got := Cells("\x1b_mark\x1b\\hi\x1b_\x1b\\"); got != 2 {
		t.Fatalf("Cells mit APC = %d, erwartet 2", got)
	}
	if got := Cells("日本🚀"); got != 6 {
		t.Fatalf("Cells(日本🚀) = %d, erwartet 6", got)
	}
	if got := Cells("e\u0301"); got != 1 {
		t.Fatalf("Cells(e\\u0301) = %d, erwartet 1", got)
	}
	if got := Cells("abc\b"); got != 2 {
		t.Fatalf("Cells(abc\\b) = %d, erwartet 2", got)
	}
	if got := Cells("\b"); got != -1 {
		t.Fatalf("Cells(\\b) = %d, erwartet -1", got)
	}

	// Wrap: Wortumbruch, Überlange Wörter, Leerzeilen und breite Zeichen
	if got := Wrap("hello world foo", 7); !slices.Equal(got, []string{"hello", "world", "foo"}) {
		t.Fatalf("Wrap(hello world foo, 7) = %#v", got)
	}
	if got := Wrap("abcdefgh", 5); !slices.Equal(got, []string{"abcde", "fgh"}) {
		t.Fatalf("Wrap(abcdefgh, 5) = %#v", got)
	}
	if got := Wrap("a\n\nb", 10); !slices.Equal(got, []string{"a", "", "b"}) {
		t.Fatalf("Wrap(a\\n\\nb, 10) = %#v", got)
	}
	if got := Wrap("日本語test", 5); !slices.Equal(got, []string{"日本", "語tes", "t"}) {
		t.Fatalf("Wrap(日本語test, 5) = %#v", got)
	}

	// Cut: ANSI erhalten, mit … kürzen, Text nach CutSequence (ui.Cut) erhalten
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	colored := "\x1b[31mhello world\x1b[0m"
	if got := Cut(colored, 6); got != "\x1b[31mhello…\x1b[0m" {
		t.Fatalf("Cut mit ANSI = %q, erwartet %q", got, "\x1b[31mhello…\x1b[0m")
	}
	withTail := "very long left part" + CutSequence + " [tag]"
	gotTail := Cut(withTail, 12)
	if !strings.HasSuffix(gotTail, CutSequence+" [tag]") || Cells(gotTail) != 12 {
		t.Fatalf("Cut mit Text nach ui.Cut = %q (Cells=%d)", gotTail, Cells(gotTail))
	}

	// Layout: Wortumbruch + Mark-Framing
	laid := Layout("hello world", 7, "sec")
	if len(laid) != 2 {
		t.Fatalf("Layout len = %d, erwartet 2 (%#v)", len(laid), laid)
	}
	for _, l := range laid {
		if !strings.HasPrefix(l, "\x1b_sec\x1b\\") || !strings.HasSuffix(l, CutSequence) {
			t.Fatalf("Layout-Zeile fehlt Mark/Cut-Framing: %q", l)
		}
	}
}

func TestParseKeysANSIXtermKittyAndBracketedPaste(t *testing.T) {
	// Standard ANSI + SS3 + Alt/Ctrl
	seq := []byte("\r\n\t\x03\x04\x7f\x1b[A\x1b[1;2B\x1b[1;5C\x1b[1;5D\x1b[H\x1b[F\x1b[3~\x1b[3;5~\x1b\x7f\x1b\r\x1bOA\x1b[Z")
	evs, n := ParseKeys(seq, true)
	if n != len(seq) {
		t.Fatalf("ParseKeys consumed = %d, erwartet %d", n, len(seq))
	}
	wantNames := []string{
		"enter", "ctrl+j", "tab", "ctrl+c", "ctrl+d", "backspace",
		"up", "shift+down", "ctrl+right", "ctrl+left", "home", "end",
		"delete", "ctrl+delete", "alt+backspace", "alt+enter", "up", "shift+tab",
	}
	if len(evs) != len(wantNames) {
		t.Fatalf("Event-Anzahl = %d, erwartet %d (%#v)", len(evs), len(wantNames), evs)
	}
	for i, w := range wantNames {
		if evs[i].Name != w {
			t.Errorf("evs[%d].Name = %q, erwartet %q", i, evs[i].Name, w)
		}
	}

	// xterm modifyOtherKeys + kitty CSI u (inkl. Shift+Enter, Ctrl+Shift+Z, Release-Ignore)
	extSeq := []byte("\x1b[27;2;13~\x1b[13;2u\x1b[122;6u\x1b[122;5:3u\x1b[121;5u")
	extEvs, _ := ParseKeys(extSeq, true)
	wantExt := []string{"shift+enter", "shift+enter", "ctrl+shift+z", "ctrl+y"}
	if len(extEvs) != len(wantExt) {
		t.Fatalf("xterm/kitty Events = %#v, erwartet %v", extEvs, wantExt)
	}
	for i, w := range wantExt {
		if extEvs[i].Name != w {
			t.Errorf("extEvs[%d].Name = %q, erwartet %q", i, extEvs[i].Name, w)
		}
	}

	// Bracketed Paste: Tabs -> 4 Spaces, Steuerzeichen entfernt, leerer Paste bleibt erhalten
	pasteSeq := []byte("\x1b[200~a\tb\r\nc\x07d\x1b[201~\x1b[200~\x1b[201~")
	pEvs, _ := ParseKeys(pasteSeq, true)
	if len(pEvs) != 2 || pEvs[0].Name != "paste" || pEvs[0].Text != "a    b\ncd" {
		t.Fatalf("Bracketed Paste Events = %#v", pEvs)
	}
	if pEvs[1].Name != "paste" || pEvs[1].Text != "" {
		t.Fatalf("Leerer Bracketed Paste nicht emittiert: %#v", pEvs[1])
	}

	// Unvollständige ESC-Sequenz ohne flushESC vs mit flushESC
	evsPartial, consumed := ParseKeys([]byte("\x1b"), false)
	if len(evsPartial) != 0 || consumed != 0 {
		t.Fatalf("Unvollständiges ESC hätte warten müssen: evs=%#v consumed=%d", evsPartial, consumed)
	}
	evsFlush, consumedFlush := ParseKeys([]byte("\x1b"), true)
	if len(evsFlush) != 1 || evsFlush[0].Name != "esc" || consumedFlush != 1 {
		t.Fatalf("flushESC hätte esc liefern müssen: evs=%#v consumed=%d", evsFlush, consumedFlush)
	}
}

func TestBoxEditingSelectionGoalColUndoRedoAndSecret(t *testing.T) {
	b := NewBox()
	b.Insert("hello")
	b.Insert(" ")
	b.Insert("world")
	if b.Text != "hello world" || b.Pos != 11 {
		t.Fatalf("Text/Pos = (%q, %d)", b.Text, b.Pos)
	}

	// Wortweise gruppiertes Undo/Redo: "world" als ein Schritt, " " als ein Schritt, "hello" als ein Schritt
	if !b.Undo() || b.Text != "hello " {
		t.Fatalf("Undo 1 = %q, erwartet \"hello \"", b.Text)
	}
	if !b.Undo() || b.Text != "hello" {
		t.Fatalf("Undo 2 = %q, erwartet \"hello\"", b.Text)
	}
	if !b.Redo() || b.Text != "hello " {
		t.Fatalf("Redo 1 = %q, erwartet \"hello \"", b.Text)
	}
	if !b.Redo() || b.Text != "hello world" {
		t.Fatalf("Redo 2 = %q, erwartet \"hello world\"", b.Text)
	}

	// Undo-Limit von MaxUndo = 100
	bLimit := NewBox()
	for i := 0; i < 120; i++ {
		bLimit.Insert(fmt.Sprintf("%d", i%10))
		bLimit.Insert(" ")
	}
	undoCount := 0
	for bLimit.Undo() {
		undoCount++
	}
	if undoCount != MaxUndo {
		t.Fatalf("Undo-Schritte = %d, erwartet %d", undoCount, MaxUndo)
	}

	// Secret deaktiviert Undo/Redo
	bSec := NewBox()
	bSec.Secret = true
	bSec.Insert("secret123")
	if bSec.Undo() {
		t.Fatal("Undo darf im Secret-Modus nicht aktiv sein")
	}
	if bSec.displayText() != "•••••••••" {
		t.Fatalf("Secret displayText = %q", bSec.displayText())
	}

	// Shift-Selektion und Ersetzen/Löschen
	bSel := NewBox()
	bSel.Insert("abcdef")
	bSel.MoveLeft(true)
	bSel.MoveLeft(true)
	bSel.MoveLeft(true)
	s, e, ok := bSel.Selection()
	if !ok || s != 3 || e != 6 {
		t.Fatalf("Selection = (%d, %d, %v), erwartet (3, 6, true)", s, e, ok)
	}
	bSel.Insert("XY")
	if bSel.Text != "abcXY" || bSel.Pos != 5 {
		t.Fatalf("Insert auf Selektion = (%q, %d), erwartet (\"abcXY\", 5)", bSel.Text, bSel.Pos)
	}

	// Wortlöschen links/rechts
	bWord := NewBox()
	bWord.Insert("one two three")
	bWord.MoveWordLeft(false)
	bWord.DeleteWordLeft()
	if bWord.Text != "one three" {
		t.Fatalf("Nach DeleteWordLeft = %q, erwartet \"one three\"", bWord.Text)
	}
	bWord.MoveStart(false)
	bWord.DeleteWordRight()
	if bWord.Text != " three" {
		t.Fatalf("Nach DeleteWordRight = %q, erwartet \" three\"", bWord.Text)
	}

	// Visuelle Pfeilnavigation mit Spaltenerhalt (GoalCol) über kurze Zeile hinweg
	bNav := NewBox()
	bNav.Text = "abcdef\nhi\n123456"
	bNav.Pos = 4 // Spalte 4 in Zeile 0 ("abcd|ef")
	if !bNav.MoveDown(20, false) || bNav.Pos != 9 {
		t.Fatalf("MoveDown zu kurzer Zeile = Pos %d, erwartet 9 (Ende von \"hi\")", bNav.Pos)
	}
	if !bNav.MoveDown(20, false) || bNav.Pos != 14 {
		t.Fatalf("MoveDown mit GoalCol = Pos %d, erwartet 14 (Spalte 4 in \"123456\")", bNav.Pos)
	}
	if !bNav.MoveUp(20, false) || !bNav.MoveUp(20, false) || bNav.Pos != 4 {
		t.Fatalf("MoveUp zurück zu Zeile 0 = Pos %d, erwartet 4", bNav.Pos)
	}
}

func TestInputExtensionHistoryMenuScrollbarAndHandlers(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Setenv("NO_COLOR", "1")

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	cfg, err := core.NewConfigWithHooks(base, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	store := chat.NewStore(cfg, hooks, cmds, ui)
	if err := store.AddInput("erste frage"); err != nil {
		t.Fatal(err)
	}
	if err := store.AddInput("zweite frage"); err != nil {
		t.Fatal(err)
	}

	cmds.Register(core.Command{
		Name:        "alpha",
		Description: "Alpha Befehl",
		Aliases:     []string{"al"},
		Options: map[string]string{
			"fast": "Schnelle Variante mit sehr langer Beschreibung die bei schmaler Breite sauber umbrochen werden soll",
			"slow": "Langsame Variante",
		},
	})
	cmds.Register(core.Command{
		Name:        "beta",
		Description: "Beta Befehl",
	})

	inp := NewInputExtension(cfg, hooks, cmds, nil, store, ui)

	// History-Navigation am Textanfang/-ende
	box := NewBox()
	box.Session = true
	box.Insert("entwurf")
	box.MoveStart(false)
	_, _, _ = inp.ProcessKey(context.Background(), box, KeyEvent{Name: "up"}, 80)
	if box.Text != "zweite frage" {
		t.Fatalf("History Up 1 = %q, erwartet \"zweite frage\"", box.Text)
	}
	box.MoveStart(false)
	_, _, _ = inp.ProcessKey(context.Background(), box, KeyEvent{Name: "up"}, 80)
	if box.Text != "erste frage" {
		t.Fatalf("History Up 2 = %q, erwartet \"erste frage\"", box.Text)
	}
	_, _, _ = inp.ProcessKey(context.Background(), box, KeyEvent{Name: "down"}, 80)
	_, _, _ = inp.ProcessKey(context.Background(), box, KeyEvent{Name: "down"}, 80)
	if box.Text != "entwurf" {
		t.Fatalf("History Down zurück zu Entwurf = %q, erwartet \"entwurf\"", box.Text)
	}

	// Ctrl+C leert nicht-leeren Entwurf; auf leerer Session-Box liefert es io.EOF
	_, _, err = inp.ProcessKey(context.Background(), box, KeyEvent{Name: "ctrl+c"}, 80)
	if err != nil || box.Text != "" {
		t.Fatalf("Ctrl+C auf Entwurf = (%q, %v), erwartet (\"\", nil)", box.Text, err)
	}
	done, _, err := inp.ProcessKey(context.Background(), box, KeyEvent{Name: "ctrl+c"}, 80)
	if !done || !errors.Is(err, io.EOF) {
		t.Fatalf("Ctrl+C auf leerer Box = (%v, %v), erwartet (true, io.EOF)", done, err)
	}

	// Slash-Menü filtert nach Name/Alias, Tab komplettiert, Options-Menü bietet Command.Options, Enter führt aus
	slashBox := NewBox()
	slashBox.Session = true
	slashBox.Insert("/al")
	items, _ := inp.menuItemsForBox(slashBox)
	if len(items) != 1 || items[0].key != "alpha" {
		t.Fatalf("Slash-Filter /al = %#v, erwartet [alpha]", items)
	}
	_, _, _ = inp.ProcessKey(context.Background(), slashBox, KeyEvent{Name: "tab"}, 80)
	if slashBox.Text != "/alpha " {
		t.Fatalf("Nach Tab auf /al = %q, erwartet \"/alpha \"", slashBox.Text)
	}
	optItems, _ := inp.menuItemsForBox(slashBox)
	if len(optItems) != 2 || optItems[0].key != "fast" || optItems[1].key != "slow" {
		t.Fatalf("Options-Menü für /alpha  = %#v", optItems)
	}
	done, submitted, err := inp.ProcessKey(context.Background(), slashBox, KeyEvent{Name: "enter"}, 80)
	if err != nil || !done || submitted != "/alpha fast" {
		t.Fatalf("Enter auf Option = (%v, %q, %v), erwartet (true, \"/alpha fast\", nil)", done, submitted, err)
	}

	// Volltext-Filter über alle Wörter in Choices + Scrollbar + MENU_ROWS=20 / height-10 + umbrochene Beschreibung
	var many []Choice
	for idx := 0; idx < 30; idx++ {
		many = append(many, Choice{
			Value:       fmt.Sprintf("item-%02d", idx),
			Label:       fmt.Sprintf("Eintrag %02d", idx),
			Description: "Sehr lange Beschreibung fuer Eintrag zum Testen des Umbruchs und der Scrollbar in der letzten Spalte",
		})
	}
	filtered := FilterChoices(many, "eintrag 15")
	if len(filtered) != 1 || filtered[0].Value != "item-15" {
		t.Fatalf("FilterChoices Volltext über mehrere Wörter = %#v", filtered)
	}

	menuBox := NewBox()
	menuBox.Choices = many
	menuItems, _ := inp.menuItemsForBox(menuBox)
	scroll := 0
	lines := RenderMenuLines(ui, menuItems, 0, &scroll, 50, 22) // rows-10 = 12 <= MENU_ROWS
	if len(lines) > 12 {
		t.Fatalf("Menüzeilen = %d, erwartet <= 12 (rows-10)", len(lines))
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "┃") || !strings.Contains(joined, "│") {
		t.Fatalf("Scrollbar-Zeichen ┃/│ fehlen:\n%s", joined)
	}
	// Umbrochene Beschreibung erzeugt >1 Zeile für das ausgewählte Element 0
	if !strings.Contains(joined, "Scrollbar") {
		t.Fatalf("Umgebrochene Beschreibung fehlt in Menü:\n%s", joined)
	}

	// Erweiterbarer Key-Handler via On() und global KEYS
	var customHandled atomic.Bool
	inp.On("f9", func(_ context.Context, b *Box, _ KeyEvent) bool {
		customHandled.Store(true)
		b.Insert("F9!")
		return true
	})
	_, _, _ = inp.ProcessKey(context.Background(), NewBox(), KeyEvent{Name: "f9"}, 80)
	if !customHandled.Load() {
		t.Fatal("On('f9', ...) Handler wurde nicht aufgerufen")
	}

	var corePortHandled atomic.Bool
	inp.OnKey("f11", func(_ context.Context, key core.KeyEvent) bool {
		if key.Name == "f11" {
			corePortHandled.Store(true)
		}
		return true
	})
	_, _, _ = inp.ProcessKey(context.Background(), NewBox(), KeyEvent{Name: "f11"}, 80)
	if !corePortHandled.Load() {
		t.Fatal("OnKey('f11', ...) Handler wurde nicht aufgerufen")
	}

	var globalHandled atomic.Bool
	On("f10", func(_ context.Context, _ *Box, _ KeyEvent) bool {
		globalHandled.Store(true)
		return true
	})
	t.Cleanup(func() {
		keysMu.Lock()
		delete(KEYS, "f10")
		keysMu.Unlock()
	})
	_, _, _ = inp.ProcessKey(context.Background(), NewBox(), KeyEvent{Name: "f10"}, 80)
	if !globalHandled.Load() {
		t.Fatal("Globales On('f10', ...) in KEYS wurde nicht aufgerufen")
	}
}

func TestScreenScrollbackELTraceSlotsRunDialogResizeAndNonTTYFallback(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("COLUMNS", "60")
	t.Setenv("LINES", "24")

	// 1. Screen: jede Zeile endet mit \x1b[K, echter Cursor versteckt in Spalte 1 der letzten Zeile,
	//    sichtbarer Cursor als invertierte highlight-Zelle; Trace verzögert Slash-Echo bis zum ersten Output.
	var out bytes.Buffer
	scr := NewScreen(&out)
	scr.Draw([]string{"zeile1", "zeile2"}, false)
	drawn := out.String()
	if !strings.Contains(drawn, "zeile1\x1b[K\r\nzeile2\x1b[K\r\x1b[?25l") {
		t.Fatalf("Screen.Draw Ausgabe unerwartet: %q", drawn)
	}
	if strings.Contains(drawn, "\x1b[?1049h") {
		t.Fatal("Screen darf keinen Alternate-Screen aktivieren")
	}

	// Trace: beim Schreiben des ersten Outputs wird Trace vorangestellt
	out.Reset()
	scr.Clear()
	out.Reset()
	scr.SetTrace([]string{"> /version"})
	_, _ = scr.Write([]byte("s0lite 0.1.0\n"))
	tracedOut := out.String()
	if !strings.HasPrefix(tracedOut, "> /version\x1b[K\r\n") || !strings.HasSuffix(tracedOut, "s0lite 0.1.0\n") {
		t.Fatalf("Trace-Ausgabe unerwartet: %q", tracedOut)
	}

	// Trace bei /clear (\x1b[2J) hinterlässt keine Spur
	out.Reset()
	scr.SetTrace([]string{"> /clear"})
	_, _ = scr.Write([]byte("\x1b[2J\x1b[H"))
	if strings.Contains(out.String(), "/clear") {
		t.Fatalf("Trace nach ClearScreen darf nicht erscheinen: %q", out.String())
	}

	// 2. Run(Box) mit Pipe-TTY-Simulation, Above/Notes/Live/Hints-Slots, KeysOnly/OnKey, Esc-Abbruch & sichtbarer Cursorzelle
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()

	var termOut, termErr bytes.Buffer
	ttyUI := core.NewUI(pr, &termOut, &termErr, func() bool { return true })
	ttyUI.IsStdinTTY = func() bool { return true }

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	inp := NewInputExtension(nil, hooks, cmds, nil, nil, ttyUI)
	inp.Live = []string{"live-line"}
	hooks.After("input.above", 0, func(c *core.Call) error {
		if ptr, ok := c.Args[1].(*[]string); ok && ptr != nil {
			*ptr = append(*ptr, "above-status")
		}
		return nil
	})
	hooks.After("input.notes", 0, func(c *core.Call) error {
		if ptr, ok := c.Args[0].(*[]string); ok && ptr != nil {
			*ptr = append(*ptr, "note-line")
		}
		return nil
	})
	hooks.After("input.hints", 0, func(c *core.Call) error {
		c.Result = []string{"custom-hint"}
		return nil
	})
	inp.install()

	// Test A: Text-Dialog eingeben + Enter
	go func() {
		_, _ = io.WriteString(pw, "abc\r")
	}()
	dlgBox := NewBox()
	dlgBox.Label = "TestLabel"
	dlgBox.Note = "Bitte eingeben"
	res, err := inp.Run(context.Background(), dlgBox)
	if err != nil || res != "abc" {
		t.Fatalf("Run(dlgBox) = (%q, %v), erwartet (\"abc\", nil)", res, err)
	}
	rendered := termOut.String()
	for _, want := range []string{"above-status", "note-line", "live-line", "Bitte eingeben", "TestLabel", "custom-hint", "\x1b[7;" + core.Colors["highlight"] + "m"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("Run(Box) Rendering fehlt %q:\n%q", want, rendered)
		}
	}

	// Test B: KeysOnly + OnKey + Esc-Abbruch
	var onKeySeen string
	koBox := NewBox()
	koBox.KeysOnly = true
	koBox.Label = "KeysOnly"
	koBox.OnKey = func(_ context.Context, _ *Box, key KeyEvent) bool {
		if key.Name == "char" && key.Rune == 'y' {
			onKeySeen = "yes"
			return true
		}
		return false
	}
	go func() {
		_, _ = io.WriteString(pw, "y\x1b")
	}()
	_, err = inp.Run(context.Background(), koBox)
	if !errors.Is(err, ErrDialogCancelled) || onKeySeen != "yes" {
		t.Fatalf("KeysOnly Dialog = (err=%v, onKeySeen=%q), erwartet (ErrDialogCancelled, \"yes\")", err, onKeySeen)
	}

	// 3. Resize-Klassifizierung + 100ms SETTLE
	if SETTLE != 100*time.Millisecond {
		t.Fatalf("SETTLE = %v, erwartet 100ms", SETTLE)
	}
	baseDir := t.TempDir()
	t.Setenv("HOME", filepath.Join(baseDir, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(baseDir, "s0home"))
	storeCfg, _ := core.NewConfigWithHooks(baseDir, "", hooks)
	var resizeOut, resizeErr bytes.Buffer
	resizeUI := core.NewUI(strings.NewReader(""), &resizeOut, &resizeErr, func() bool { return false })
	resizeStore := chat.NewStore(storeCfg, hooks, cmds, resizeUI)
	_ = resizeStore.AppendScrollback("out", "history-line\n")
	resizeInp := NewInputExtension(storeCfg, hooks, cmds, nil, resizeStore, resizeUI)
	resizeInp.HandleResize(80, 24, 4) // initial
	resizeOut.Reset()
	if redrawn := resizeInp.HandleResize(80, 30, 4); redrawn {
		t.Fatal("Reine Höhenänderung (Box passt) darf kein Redraw auslösen")
	}
	if resizeOut.Len() != 0 {
		t.Fatalf("Reine Höhenänderung darf Store.Redraw nicht auslösen: %q", resizeOut.String())
	}
	if redrawn := resizeInp.HandleResize(100, 30, 4); !redrawn {
		t.Fatal("Breitenänderung muss Resized() + Store.Redraw auslösen")
	}
	if !strings.Contains(resizeOut.String(), "history-line") {
		t.Fatalf("Resized() hat Store.Redraw() nicht aufgerufen: %q", resizeOut.String())
	}
	resizeOut.Reset()
	if redrawn := resizeInp.HandleResize(100, 3, 5); !redrawn {
		t.Fatal("Box höher als Fenster muss Resized() auslösen")
	}

	// 4. Non-TTY-Fallback für UI.Read
	nonTTYUI := core.NewUI(strings.NewReader("plain-input\n"), io.Discard, io.Discard, func() bool { return false })
	nonTTYInp := NewInputExtension(nil, core.NewHookRegistry(), core.NewCommandRegistry(), nil, nil, nonTTYUI)
	nonTTYInp.install()
	gotPlain, err := nonTTYUI.Read(context.Background())
	if err != nil || gotPlain != "plain-input" {
		t.Fatalf("Non-TTY UI.Read Fallback = (%q, %v), erwartet (\"plain-input\", nil)", gotPlain, err)
	}
}

func TestInputExtensionRegistersPlugin(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader("/version\n"), &stdout, &stderr, func() bool { return false })
	k := core.NewKernel(nil, hooks, cmds, plugins, ui)
	inp := NewInputExtension(nil, hooks, cmds, k, nil, ui)
	plugins.RegisterBundled(inp.Plugin())

	code, err := k.Run(context.Background(), nil)
	if err != nil || code != 0 {
		t.Fatalf("Kernel.Run mit input-Plugin = (%d, %v)", code, err)
	}
	if !ui.Marked || !ui.HasReadFunc() {
		t.Fatalf("input-Plugin hat UI.Marked (%v) / UI.ReadFunc (%v) auf kernel.start nicht gesetzt", ui.Marked, ui.HasReadFunc())
	}
	if !strings.Contains(stdout.String(), core.Version) {
		t.Fatalf("Session mit input-Plugin im Non-TTY-Fallback fehlgeschlagen: %q", stdout.String())
	}
}

func TestInputSanitizationCursorAccessibilityAndScreenEdgeCases(t *testing.T) {
	// 1. C1-/Steuerzeichen-Filter in ParseKeys, Box.Insert und Box.displayText (ID 19c41ee629e3)
	c1Seq := []byte("a\u0085\u009bb\x1b[155uc")
	evs, n := ParseKeys(c1Seq, true)
	if n != len(c1Seq) {
		t.Fatalf("ParseKeys(c1) consumed = %d, erwartet %d", n, len(c1Seq))
	}
	var chars []rune
	for _, ev := range evs {
		if ev.Name == "char" {
			chars = append(chars, ev.Rune)
		}
	}
	if string(chars) != "abc" {
		t.Fatalf("C1-Runen dürfen keine char-Events erzeugen: got %q (%#v)", string(chars), evs)
	}

	bSan := NewBox()
	bSan.Insert("ok\u0085\u009b2J\x1b[31m\nnext")
	if bSan.Text != "ok\nnext" {
		t.Fatalf("Box.Insert muss Steuer-/C1-Sequenzen filtern: got %q", bSan.Text)
	}
	bSan.Text = "raw\x1b]52;c;YWJj\x07\u009b31mtxt"
	if got := bSan.displayText(); got != "rawtxt" {
		t.Fatalf("Box.displayText muss direkte Steuersequenzen bereinigen: got %q", got)
	}

	// 2. NO_COLOR vs. TERM=dumb für Cursor/Selektion und echten Cursor (ID 2941a8fded7b)
	ttyUI := core.NewUI(strings.NewReader(""), io.Discard, io.Discard, func() bool { return true })
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("NO_COLOR", "1")
	if got := renderCursorCell(ttyUI, " "); got != "\x1b[7m \x1b[0m" {
		t.Fatalf("renderCursorCell mit NO_COLOR=1 = %q, erwartet %q", got, "\x1b[7m \x1b[0m")
	}
	if got := renderSelectionCell(ttyUI, "x"); got != "\x1b[7mx\x1b[0m" {
		t.Fatalf("renderSelectionCell mit NO_COLOR=1 = %q, erwartet %q", got, "\x1b[7mx\x1b[0m")
	}
	t.Setenv("NO_COLOR", "")
	wantColorCur := "\x1b[7;" + core.Colors["highlight"] + "ma\x1b[0m"
	if got := renderCursorCell(ttyUI, "a"); got != wantColorCur {
		t.Fatalf("renderCursorCell ohne NO_COLOR = %q, erwartet %q", got, wantColorCur)
	}

	t.Setenv("TERM", "dumb")
	if got := renderCursorCell(ttyUI, "a"); got != "a" {
		t.Fatalf("renderCursorCell bei TERM=dumb = %q, erwartet \"a\"", got)
	}
	if got := renderSelectionCell(ttyUI, "a"); got != "a" {
		t.Fatalf("renderSelectionCell bei TERM=dumb = %q, erwartet \"a\"", got)
	}
	var dumbOut bytes.Buffer
	dumbScr := NewScreen(&dumbOut)
	dumbScr.Draw([]string{"zeile"}, false)
	if strings.Contains(dumbOut.String(), "\x1b[?25l") {
		t.Fatalf("Screen.Draw darf bei TERM=dumb den echten Cursor nicht verstecken: %q", dumbOut.String())
	}

	// 3. Screen.Draw(final=true) nutzt \x1b[J statt Leerzeilen bei kürzerer finaler Box (ID a56b6a115883)
	t.Setenv("TERM", "xterm-256color")
	var finalOut bytes.Buffer
	finalScr := NewScreen(&finalOut)
	finalScr.Draw([]string{"above", "top", "body", "bottom", "hint1", "hint2"}, false)
	finalOut.Reset()
	finalScr.Draw([]string{"top", "body", "bottom"}, true)
	gotFinal := finalOut.String()
	wantFinal := "\r\x1b[5Atop\x1b[K\r\nbody\x1b[K\r\nbottom\x1b[K\x1b[J\r\n\x1b[?25h"
	if gotFinal != wantFinal {
		t.Fatalf("Screen.Draw(final=true) nach höherer Ansicht =\n%q\nerwartet:\n%q", gotFinal, wantFinal)
	}

	// 4. Screen.Write mit Teilzeile (ohne \n) während gezeichneter Box trennt Box per \r\n (ID 71d4ab2c5b48)
	var partOut bytes.Buffer
	partScr := NewScreen(&partOut)
	partScr.onRedraw = func() {
		partScr.Draw([]string{"box1", "box2"}, false)
	}
	partScr.Draw([]string{"box1", "box2"}, false)
	partOut.Reset()
	if _, err := partScr.Write([]byte("teilzeile")); err != nil {
		t.Fatal(err)
	}
	gotPart := partOut.String()
	if !strings.Contains(gotPart, "teilzeile\r\nbox1\x1b[K\r\nbox2\x1b[K") {
		t.Fatalf("Teilzeile während aktiver Box muss vor Redraw per \\r\\n abgeschlossen werden: %q", gotPart)
	}

	// 5. Escaping-Schutz für Box.Note, Menu-Labels, Menu-Beschreibungen und Hints (ID cd33fefee82c)
	t.Setenv("NO_COLOR", "1")
	escUI := core.NewUI(strings.NewReader(""), io.Discard, io.Discard, func() bool { return true })
	escInp := NewInputExtension(nil, core.NewHookRegistry(), core.NewCommandRegistry(), nil, nil, escUI)
	escBox := NewBox()
	escBox.Label = "Titel\x1b]52;c;YWJj\x07"
	escBox.Note = "Hinweis\x1b[2J\x1b]0;pwn\x07"
	escBox.Choices = []Choice{
		{
			Value:       "m1",
			Label:       "model\x1b]52;c;YWJj\x07-1",
			Description: "desc\x1b[2J\x1b]8;;https://bad\x07ok",
		},
		{
			Value:       "m2",
			Label:       "model-2\x1b[31m",
			Description: "other\x1b]0;evil\x07desc",
		},
	}
	renderedLines := escInp.renderAllLines(escBox, 80, 24)
	allRendered := strings.Join(renderedLines, "\n")
	for _, forbidden := range []string{"\x1b]52", "\x1b]0;", "\x1b]8;", "\x1b[2J", "YWJj", "pwn", "evil"} {
		if strings.Contains(allRendered, forbidden) {
			t.Fatalf("renderAllLines enthält unsanitisierte Escape-Sequenz %q:\n%q", forbidden, allRendered)
		}
	}
	if !strings.Contains(allRendered, "Hinweis") || !strings.Contains(allRendered, "model-1") || !strings.Contains(allRendered, "descok") {
		t.Fatalf("Bereinigter Nutztext fehlt in renderAllLines:\n%q", allRendered)
	}

	// 6. Validierungsfehler in Dialog zeigt Hinweis-Note und löscht sie beim Tippen (ID 5b2c2f52f11c / 55670611edc3)
	reqBox := NewBox()
	reqBox.Secret = true
	reqBox.Label = "API Key"
	reqBox.Validate = func(v string) string {
		if strings.TrimSpace(v) == "" {
			return "Eingabe erforderlich (Esc zum Abbrechen)"
		}
		return ""
	}
	done, _, err := escInp.ProcessKey(context.Background(), reqBox, KeyEvent{Name: "enter"}, 80)
	if done || err != nil {
		t.Fatalf("Leeres Enter im Pflicht-Dialog = (%v, %v), erwartet (false, nil)", done, err)
	}
	_, noteAfterEnter := reqBox.Snapshot()
	if !strings.Contains(noteAfterEnter, "Eingabe erforderlich") {
		t.Fatalf("Hinweis nach leerem Enter fehlt: %q", noteAfterEnter)
	}
	_, _, _ = escInp.ProcessKey(context.Background(), reqBox, KeyEvent{Name: "char", Rune: 'x'}, 80)
	_, noteAfterType := reqBox.Snapshot()
	if noteAfterType != "" {
		t.Fatalf("Validierungshinweis muss beim Tippen verschwinden, got %q", noteAfterType)
	}

	// Standard-Dialog ohne Choices und ohne Validate erlaubt leeres Enter gemäß Spezifikation (ID 55670611edc3)
	emptyDialogBox := NewBox()
	emptyDialogBox.Label = "Optional"
	doneEmpty, valEmpty, errEmpty := escInp.ProcessKey(context.Background(), emptyDialogBox, KeyEvent{Name: "enter"}, 80)
	if !doneEmpty || valEmpty != "" || errEmpty != nil {
		t.Fatalf("Leeres Enter in Dialog ohne Choices = (%v, %q, %v), erwartet (true, \"\", nil)", doneEmpty, valEmpty, errEmpty)
	}

	// 7. Read-Fallback bei Stdin=TTY, Stdout=Non-TTY (ID 58e28be6d1a2)
	var pipeStdout bytes.Buffer
	mixedOutUI := core.NewUI(strings.NewReader("piped-stdout-line\n"), &pipeStdout, io.Discard, func() bool { return false })
	mixedOutUI.IsStdinTTY = func() bool { return true }
	mixedInp := NewInputExtension(nil, core.NewHookRegistry(), core.NewCommandRegistry(), nil, nil, mixedOutUI)
	mixedInp.install()
	gotLine, err := mixedOutUI.Read(context.Background())
	if err != nil || gotLine != "piped-stdout-line" {
		t.Fatalf("Read bei Stdin=TTY/Stdout=Non-TTY = (%q, %v), erwartet (\"piped-stdout-line\", nil)", gotLine, err)
	}
	if pipeStdout.Len() != 0 {
		t.Fatalf("Umgeleitetes Stdout darf keine Box-/Escape-Sequenzen erhalten: %q", pipeStdout.String())
	}

	// 8. Kernel.Session mit InputExtension bei Stdout=TTY, Stdin=Non-TTY zeigt Banner/Prompt (ID 7d4b974d9663)
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	var sessOut, sessErr bytes.Buffer
	sessUI := core.NewUI(strings.NewReader("/version\n"), &sessOut, &sessErr, func() bool { return true })
	k := core.NewKernel(nil, hooks, cmds, plugins, sessUI)
	sessInp := NewInputExtension(nil, hooks, cmds, k, nil, sessUI)
	plugins.RegisterBundled(sessInp.Plugin())

	code, err := k.Run(context.Background(), nil)
	if err != nil || code != 0 {
		t.Fatalf("Kernel.Run (Stdout=TTY, Stdin=Non-TTY) = (%d, %v), erwartet (0, nil)", code, err)
	}
	if !strings.Contains(sessOut.String(), "> ") || !strings.Contains(sessOut.String(), "Strg+D oder Strg+C") {
		t.Fatalf("Bei Stdout=TTY und Non-TTY-Stdin muss Kernel.Session im Fallback Banner und '> '-Prompt anzeigen: %q", sessOut.String())
	}
}

func TestInputTabNormalizationColDirtyChunkedWritesAndDumbMarker(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Setenv("NO_COLOR", "1")
	t.Setenv("TERM", "xterm-256color")

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	cfg, err := core.NewConfigWithHooks(base, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	var outBuf, errBuf bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &outBuf, &errBuf, func() bool { return true })
	store := chat.NewStore(cfg, hooks, cmds, ui)
	if err := store.AddInput("a\tb\x1b[31m\n123456"); err != nil {
		t.Fatal(err)
	}
	inp := NewInputExtension(cfg, hooks, cmds, nil, store, ui)

	// 1. History-Eintrag und direkter Box.Text mit Tab/Escape werden einheitlich normalisiert (ID 5c988e06655c / ae046820fe90)
	histBox := NewBox()
	histBox.Session = true
	_, _, _ = inp.ProcessKey(context.Background(), histBox, KeyEvent{Name: "up"}, 40)
	if histBox.Text != "a    b\n123456" || histBox.Pos != 13 {
		t.Fatalf("History Up mit Tab = (%q, %d), erwartet (\"a    b\\n123456\", 13)", histBox.Text, histBox.Pos)
	}
	if !histBox.MoveUp(20, false) || histBox.Pos != 6 {
		t.Fatalf("MoveUp mit normalisiertem Tab-Text = Pos %d, erwartet 6", histBox.Pos)
	}
	histBox.MoveLeft(false) // Pos 5 (auf 'b')
	if !histBox.MoveDown(20, false) || histBox.Pos != 12 {
		t.Fatalf("MoveDown nach MoveLeft = Pos %d, erwartet 12", histBox.Pos)
	}
	histBox.Insert("X")
	if histBox.Text != "a    b\n12345X6" || histBox.Pos != 13 {
		t.Fatalf("Insert nach Tab-Navigation = (%q, %d), erwartet (\"a    b\\n12345X6\", 13)", histBox.Text, histBox.Pos)
	}

	tabBox := NewBox()
	tabBox.Text = "a\tb\n123456"
	tabBox.Pos = 2 // vor 'b' in Roh-Indizes
	if !tabBox.MoveDown(20, false) || tabBox.Text != "a    b\n123456" || tabBox.Pos != 12 {
		t.Fatalf("Direkt gesetzter Tab-Text nach MoveDown = (%q, %d), erwartet (\"a    b\\n123456\", 12)", tabBox.Text, tabBox.Pos)
	}
	if !tabBox.MoveUp(20, false) || tabBox.Pos != 5 {
		t.Fatalf("MoveUp zurück in Tab-Zeile = Pos %d, erwartet 5", tabBox.Pos)
	}
	tabLines := inp.renderBoxLines(tabBox, 40, false)
	if tabLines[1] != "> a    \x1b[7mb\x1b[0m" {
		t.Fatalf("Gerenderte Cursor-Zelle bei Tab-Text = %q, erwartet %q", tabLines[1], "> a    \x1b[7mb\x1b[0m")
	}

	// 2. Screen.Write ignoriert abschließende ANSI-/APC-Sequenzen bei colDirty (ID 925725e69f3e)
	var ansiOut bytes.Buffer
	ansiScr := NewScreen(&ansiOut)
	if _, err := ansiScr.Write([]byte("\x1b_warn\x1b\\\x1b[33mwarnung\n\x1b[0m\x1b_\x1b\\")); err != nil {
		t.Fatal(err)
	}
	ansiOut.Reset()
	ansiScr.Draw([]string{"box1"}, false)
	if strings.HasPrefix(ansiOut.String(), "\r\n") {
		t.Fatalf("Nach Newline + SGR/APC darf Draw keine Leerzeile (\\r\\n) voranstellen: %q", ansiOut.String())
	}
	if !strings.HasPrefix(ansiOut.String(), "box1\x1b[K") {
		t.Fatalf("Draw nach Newline + SGR/APC unerwartet: %q", ansiOut.String())
	}
	ansiScr.Clear()
	ansiOut.Reset()
	if _, err := ansiScr.Write([]byte("\x1b[33mteil\x1b[0m")); err != nil {
		t.Fatal(err)
	}
	ansiOut.Reset()
	ansiScr.Draw([]string{"box1"}, false)
	if !strings.HasPrefix(ansiOut.String(), "\r\nbox1\x1b[K") {
		t.Fatalf("Teilzeile mit SGR-Reset muss vor Draw per \\r\\n getrennt werden: %q", ansiOut.String())
	}

	// 3. Stückweise Ausgabe während aktiver Box bleibt auf derselben Scrollback-Zeile (ID 4ab570263693)
	var chunkOut bytes.Buffer
	chunkScr := NewScreen(&chunkOut)
	chunkScr.onRedraw = func() {
		chunkScr.Draw([]string{"box1", "box2"}, false)
	}
	chunkScr.Draw([]string{"box1", "box2"}, false)
	chunkOut.Reset()
	if _, err := chunkScr.Write([]byte("Hel")); err != nil {
		t.Fatal(err)
	}
	if _, err := chunkScr.Write([]byte("lo\n")); err != nil {
		t.Fatal(err)
	}
	gotChunk := chunkOut.String()
	if !strings.Contains(gotChunk, "\x1b[1A\r\x1b[JHello\nbox1\x1b[K\r\nbox2\x1b[K") {
		t.Fatalf("Stückweise Ausgabe \"Hel\" + \"lo\\n\" während aktiver Box unerwartet: %q", gotChunk)
	}

	// 4. TERM=dumb zeigt textuelle Cursor-/Selektionsmarkierung in renderBoxLines (ID 55e2f1c2e0c3)
	t.Setenv("TERM", "dumb")
	dumbBox := NewBox()
	dumbBox.Text = "hello"
	dumbBox.Pos = 2
	dumbLines := inp.renderBoxLines(dumbBox, 40, false)
	if dumbLines[1] != "> he|llo" {
		t.Fatalf("TERM=dumb Cursor-Markierung = %q, erwartet \"> he|llo\"", dumbLines[1])
	}
	dumbBox.Anchor = 1
	dumbBox.Pos = 4
	dumbSelLines := inp.renderBoxLines(dumbBox, 40, false)
	if dumbSelLines[1] != "> h[ell]|o" {
		t.Fatalf("TERM=dumb Selektions-Markierung = %q, erwartet \"> h[ell]|o\"", dumbSelLines[1])
	}
	dumbFinalLines := inp.renderBoxLines(dumbBox, 40, true)
	if dumbFinalLines[1] != "> hello" {
		t.Fatalf("TERM=dumb final=true darf keine Marker enthalten: %q", dumbFinalLines[1])
	}
}

func TestInputReviewRound2Fixes(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("COLUMNS", "60")
	t.Setenv("LINES", "24")

	// 1. Shift+Enter: Raw-Mode aktiviert xterm modifyOtherKeys + kitty keyboard protocol und setzt sie zurück (ID 6264f8b971f1)
	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer rPipe.Close()
	defer wPipe.Close()

	var rawOut, rawErr bytes.Buffer
	rawUI := core.NewUI(rPipe, &rawOut, &rawErr, func() bool { return true })
	rawUI.IsStdinTTY = func() bool { return true }
	rawInp := NewInputExtension(nil, core.NewHookRegistry(), core.NewCommandRegistry(), nil, nil, rawUI)
	var rawEnabled, rawRestored atomic.Bool
	rawInp.rawModeEnable = func(uintptr) (*termiosState, error) {
		rawEnabled.Store(true)
		return &termiosState{}, nil
	}
	rawInp.rawModeRestore = func(uintptr, *termiosState) error {
		rawRestored.Store(true)
		return nil
	}
	rawInp.install()

	go func() {
		_, _ = io.WriteString(wPipe, "a\x1b[27;2;13~b\x1b[13;2u\x1b[65;2u\r")
	}()
	sessBox := NewBox()
	sessBox.Session = true
	gotShift, err := rawInp.Run(context.Background(), sessBox)
	if err != nil || gotShift != "a\nb\nA" {
		t.Fatalf("Run mit xterm/kitty Shift+Enter = (%q, %v), erwartet (\"a\\nb\\nA\", nil)", gotShift, err)
	}
	if !rawEnabled.Load() || !rawRestored.Load() {
		t.Fatalf("Raw-Mode Hooks nicht aufgerufen: enabled=%v restored=%v", rawEnabled.Load(), rawRestored.Load())
	}
	rawSeqs := rawOut.String()
	for _, want := range []string{"\x1b[?2004h", "\x1b[>4;1m", "\x1b[>1u", "\x1b[<u", "\x1b[>4;0m", "\x1b[?2004l", "\x1b[?25h"} {
		if !strings.Contains(rawSeqs, want) {
			t.Fatalf("Raw-Mode Terminal-Sequenz %q fehlt in Ausgabe: %q", want, rawSeqs)
		}
	}
	rawInp.uninstall()

	// 2. Cursor am Ende einer vollen Zeile wird nicht durch "…" abgeschnitten (ID 1451fe7aaa6b)
	ttyUI := core.NewUI(strings.NewReader(""), io.Discard, io.Discard, func() bool { return true })
	inp := NewInputExtension(nil, core.NewHookRegistry(), core.NewCommandRegistry(), nil, nil, ttyUI)
	fullBox := NewBox()
	fullBox.Text = strings.Repeat("a", boxContentWidth(10))
	fullBox.Pos = len(fullBox.Text)
	fullLines := inp.renderBoxLines(fullBox, 10, false)
	if strings.Contains(fullLines[1], "…") {
		t.Fatalf("Volle Zeile mit Cursor am Ende darf nicht gekürzt werden: %q", fullLines[1])
	}
	if !strings.Contains(fullLines[1], "\x1b[7m \x1b[0m") || Cells(fullLines[1]) > 10 {
		t.Fatalf("Cursor-Zelle fehlt oder Zeile überschreitet 10 Spalten: %q (Cells=%d)", fullLines[1], Cells(fullLines[1]))
	}
	t.Setenv("TERM", "dumb")
	dumbFullLines := inp.renderBoxLines(fullBox, 10, false)
	if strings.Contains(dumbFullLines[1], "…") || !strings.HasSuffix(dumbFullLines[1], "|") || Cells(dumbFullLines[1]) > 10 {
		t.Fatalf("TERM=dumb volle Zeile mit Cursor am Ende fehlerhaft: %q (Cells=%d)", dumbFullLines[1], Cells(dumbFullLines[1]))
	}
	t.Setenv("TERM", "xterm-256color")

	// 3. Slash-Command-Trace bleibt über bestätigte Dialoge erhalten und wird bei Abbruch verworfen (ID 2d5bcbf5d4e5)
	trPR, trPW := io.Pipe()
	defer trPR.Close()
	defer trPW.Close()
	var trOut bytes.Buffer
	trUI := core.NewUI(trPR, &trOut, io.Discard, func() bool { return true })
	trUI.IsStdinTTY = func() bool { return true }
	trInp := NewInputExtension(nil, core.NewHookRegistry(), core.NewCommandRegistry(), nil, nil, trUI)
	trInp.install()

	trInp.Screen().SetTrace([]string{"> /model"})
	go func() {
		_, _ = io.WriteString(trPW, "gpt-4o\r")
	}()
	confirmDlg := NewBox()
	confirmDlg.Label = "Model"
	if got, err := trInp.Run(context.Background(), confirmDlg); err != nil || got != "gpt-4o" {
		t.Fatalf("Bestätigter Dialog = (%q, %v)", got, err)
	}
	if !trInp.Screen().HasTrace() {
		t.Fatal("Slash-Command-Trace muss nach bestätigtem Dialog bis zum ersten Output erhalten bleiben")
	}
	trOut.Reset()
	trUI.Write("Model: gpt-4o\n", core.WriteOptions{})
	if !strings.Contains(trOut.String(), "> /model") || !strings.Contains(trOut.String(), "Model: gpt-4o\n") {
		t.Fatalf("Trace wurde beim ersten Output nach Dialog nicht ausgegeben: %q", trOut.String())
	}

	trInp.Screen().SetTrace([]string{"> /model"})
	go func() {
		_, _ = io.WriteString(trPW, "\x1b")
	}()
	cancelDlg := NewBox()
	cancelDlg.Label = "Model"
	if _, err := trInp.Run(context.Background(), cancelDlg); !errors.Is(err, ErrDialogCancelled) {
		t.Fatalf("Abgebrochener Dialog err = %v, erwartet ErrDialogCancelled", err)
	}
	if trInp.Screen().HasTrace() {
		t.Fatal("Abgebrochener Dialog muss den ausstehenden Trace verwerfen")
	}
	trInp.uninstall()

	// 4. Choice-Dialog ohne FreeInput zeigt bei 0 Treffern Validierungsnotiz und löscht sie beim Editieren (ID 2eb6aca3879f)
	noMatchBox := NewBox()
	noMatchBox.Choices = []Choice{
		{Value: "openai", Label: "openai"},
		{Value: "ollama", Label: "ollama"},
	}
	noMatchBox.Insert("zzz")
	doneNM, _, errNM := inp.ProcessKey(context.Background(), noMatchBox, KeyEvent{Name: "enter"}, 80)
	if doneNM || errNM != nil {
		t.Fatalf("Enter bei 0 Treffern = (%v, %v), erwartet (false, nil)", doneNM, errNM)
	}
	_, nmNote := noMatchBox.Snapshot()
	if !strings.Contains(nmNote, "Keine Treffer") {
		t.Fatalf("Note bei 0 Treffern fehlt: %q", nmNote)
	}
	_, _, _ = inp.ProcessKey(context.Background(), noMatchBox, KeyEvent{Name: "backspace"}, 80)
	_, nmNoteAfter := noMatchBox.Snapshot()
	if nmNoteAfter != "" {
		t.Fatalf("Note nach Backspace muss geleert sein, bekam %q", nmNoteAfter)
	}

	// 5. FreeInput mit Teilstring-Treffer bietet freie Eingabe oben an; Enter übernimmt Rohtext, Down+Enter gelisteten Eintrag (ID b3f07806d6d9)
	freeBox := NewBox()
	freeBox.FreeInput = true
	freeBox.Choices = []Choice{
		{Value: "gpt-4o", Label: "gpt-4o"},
		{Value: "gpt-4o-mini", Label: "gpt-4o-mini"},
	}
	for _, r := range "gpt-4" {
		_, _, _ = inp.ProcessKey(context.Background(), freeBox, KeyEvent{Name: "char", Rune: r}, 80)
	}
	freeItems, _ := inp.menuItemsForBox(freeBox)
	if len(freeItems) != 3 || freeItems[0].submitText != "gpt-4" || freeItems[1].submitText != "gpt-4o" {
		t.Fatalf("FreeInput Menü-Items für 'gpt-4' unerwartet: %#v", freeItems)
	}
	doneFree, gotFree, errFree := inp.ProcessKey(context.Background(), freeBox, KeyEvent{Name: "enter"}, 80)
	if errFree != nil || !doneFree || gotFree != "gpt-4" {
		t.Fatalf("FreeInput Enter für 'gpt-4' = (%v, %q, %v), erwartet (true, \"gpt-4\", nil)", doneFree, gotFree, errFree)
	}
	_, _, _ = inp.ProcessKey(context.Background(), freeBox, KeyEvent{Name: "down"}, 80)
	doneListed, gotListed, errListed := inp.ProcessKey(context.Background(), freeBox, KeyEvent{Name: "enter"}, 80)
	if errListed != nil || !doneListed || gotListed != "gpt-4o" {
		t.Fatalf("FreeInput Down+Enter = (%v, %q, %v), erwartet (true, \"gpt-4o\", nil)", doneListed, gotListed, errListed)
	}
	// Exakte Übereinstimmung erzeugt keinen doppelten "Use"-Eintrag
	freeBox.Insert("o")
	exactItems, _ := inp.menuItemsForBox(freeBox)
	if len(exactItems) != 2 || exactItems[0].submitText != "gpt-4o" || exactItems[0].label != "gpt-4o" {
		t.Fatalf("FreeInput Exakt-Treffer 'gpt-4o' unerwartet: %#v", exactItems)
	}

	// FreeInput-Hints nennen freie Eingabe (ID 73e483851c7f)
	if hints := strings.Join(inp.Hints(freeBox), " "); !strings.Contains(hints, "Type") {
		t.Fatalf("FreeInput Hints fehlen Eingabehinweis: %q", hints)
	}

	// 6. Slash-Menü priorisiert exakte Befehlsnamen und Aliase vor alphabetisch früheren Teilstring-Treffern (ID 6f30ed5bd279)
	slashCmds := core.NewCommandRegistry()
	slashCmds.Register(core.Command{Name: "aaa-help", Description: "Alphabetisch früher"})
	slashCmds.Register(core.Command{Name: "ah", Description: "Enthält h"})
	slashCmds.Register(core.Command{Name: "help", Aliases: []string{"h"}, Description: "Exakter Befehl"})
	slashCmds.Register(core.Command{Name: "helper", Description: "Präfix-Treffer"})
	slashInp := NewInputExtension(nil, core.NewHookRegistry(), slashCmds, nil, nil, ttyUI)

	exactNameBox := NewBox()
	exactNameBox.Session = true
	exactNameBox.Insert("/help")
	doneExact, resExact, errExact := slashInp.ProcessKey(context.Background(), exactNameBox, KeyEvent{Name: "enter"}, 80)
	if errExact != nil || !doneExact || resExact != "/help" {
		t.Fatalf("/help + Enter = (%v, %q, %v), erwartet (true, \"/help\", nil)", doneExact, resExact, errExact)
	}

	exactAliasBox := NewBox()
	exactAliasBox.Session = true
	exactAliasBox.Insert("/h")
	doneAlias, resAlias, errAlias := slashInp.ProcessKey(context.Background(), exactAliasBox, KeyEvent{Name: "enter"}, 80)
	if errAlias != nil || !doneAlias || resAlias != "/help" {
		t.Fatalf("/h + Enter = (%v, %q, %v), erwartet (true, \"/help\", nil)", doneAlias, resAlias, errAlias)
	}

	// 7. onChatChoose sanitisiert auch Choice.Label (ID 8b531a469108)
	var sawResumeLabel string
	chatPR, chatPW := io.Pipe()
	defer chatPR.Close()
	defer chatPW.Close()
	var chatOut bytes.Buffer
	chatUI := core.NewUI(chatPR, &chatOut, io.Discard, func() bool { return true })
	chatUI.IsStdinTTY = func() bool { return true }
	chatInp := NewInputExtension(nil, core.NewHookRegistry(), core.NewCommandRegistry(), nil, nil, chatUI)
	chatInp.AskingFunc = func() bool { return true }
	go func() {
		_, _ = io.WriteString(chatPW, "\x1b")
	}()
	call := &core.Call{
		Context: context.Background(),
		Args: []any{[]chat.ChatSummary{
			{ID: "chat\x1b]52;c;YWJj\x07-1", Title: "Demo", Updated: time.Now()},
		}},
	}
	if err := chatInp.onChatChoose(call); err != nil {
		t.Fatalf("onChatChoose Fehler: %v", err)
	}
	sawResumeLabel = chatOut.String()
	if strings.Contains(sawResumeLabel, "\x1b]52") || strings.Contains(sawResumeLabel, "YWJj") || !strings.Contains(sawResumeLabel, "chat-1") {
		t.Fatalf("onChatChoose Choice.Label enthält unsanitisierte Escape-Sequenz oder fehlt bereinigte ID: %q", sawResumeLabel)
	}

	// 8. Parallele UI.Write-Aufrufe während install()/uninstall() sind race- und deadlockfrei (ID bb78096d5b49)
	raceUI := core.NewUI(strings.NewReader(""), io.Discard, io.Discard, func() bool { return true })
	raceUI.IsStdinTTY = func() bool { return true }
	raceInp := NewInputExtension(nil, core.NewHookRegistry(), core.NewCommandRegistry(), nil, nil, raceUI)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for n := 0; n < 50; n++ {
			raceUI.Write("parallel\n", core.WriteOptions{})
		}
	}()
	go func() {
		defer wg.Done()
		for n := 0; n < 20; n++ {
			raceInp.install()
			raceInp.uninstall()
		}
	}()
	wg.Wait()
}

func TestParseKeysFunctionKeysF2ToF7AndHasMenu(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"\x1bOQ", "f2"},
		{"\x1bOR", "f3"},
		{"\x1bOS", "f4"},
		{"\x1b[12~", "f2"},
		{"\x1b[13~", "f3"},
		{"\x1b[14~", "f4"},
		{"\x1b[15~", "f5"},
		{"\x1b[17~", "f6"},
		{"\x1b[18~", "f7"},
		{"\x1b[1;2Q", "shift+f2"},
		{"\x1b[17;5~", "ctrl+f6"},
	}
	for _, tc := range cases {
		events, n := ParseKeys([]byte(tc.raw), false)
		if n != len(tc.raw) || len(events) != 1 || events[0].Name != tc.want {
			t.Fatalf("ParseKeys(%q) = (%#v, %d), erwartet [%q] mit n=%d", tc.raw, events, n, tc.want, len(tc.raw))
		}
	}

	// Menü-Check für Tab: Command-Menü und Choice-Menü werden erkannt, Freitext nicht.
	cmds := core.NewCommandRegistry()
	cmds.Register(core.Command{Name: "pause", Description: "Pausiert"})
	ui := core.NewUI(strings.NewReader(""), io.Discard, io.Discard, func() bool { return false })
	inp := NewInputExtension(nil, core.NewHookRegistry(), cmds, nil, nil, ui)

	sessBox := NewBox()
	sessBox.Session = true
	sessBox.Text = "normale nachricht"
	if inp.HasMenu(sessBox) {
		t.Fatal("HasMenu(Freitext) = true, erwartet false")
	}
	sessBox.Text = "/pau"
	if !inp.HasMenu(sessBox) {
		t.Fatal("HasMenu(/pau) = false, erwartet true")
	}
	choiceBox := NewBox()
	choiceBox.Choices = []Choice{{Value: "stop", Label: "Stop"}}
	if !inp.HasMenu(choiceBox) {
		t.Fatal("HasMenu(Choices) = false, erwartet true")
	}
}

func TestNestedInputRunRestoresActiveBoxAndRefcountsRawMode(t *testing.T) {
	// Nutze eine echte Datei/Pipe als StdinFile, damit rawModeEnable/Restore greifen.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	var out bytes.Buffer
	ui := core.NewUI(r, &out, io.Discard, func() bool { return true })
	ui.IsStdinTTY = func() bool { return true }
	hooks := core.NewHookRegistry()
	inp := NewInputExtension(nil, hooks, core.NewCommandRegistry(), nil, nil, ui)
	inp.RegisterHooks(hooks)

	var enableCalls, restoreCalls atomic.Int32
	inp.rawModeEnable = func(_ uintptr) (*termiosState, error) {
		enableCalls.Add(1)
		return &termiosState{}, nil
	}
	inp.rawModeRestore = func(_ uintptr, _ *termiosState) error {
		restoreCalls.Add(1)
		return nil
	}

	outerBox := NewBox()
	outerBox.Session = true
	var innerActiveBox *Box
	var afterInnerActiveBox *Box
	var innerResult string
	var restoreDuringInner int32

	inp.On("esc", func(ctx context.Context, _ *Box, _ KeyEvent) bool {
		dlg := NewBox()
		dlg.Label = "Nested"
		dlg.KeysOnly = true
		dlg.Choices = []Choice{
			{Value: "stop", Label: "Stop"},
			{Value: "pause", Label: "Pause"},
		}
		dlg.OnKey = func(_ context.Context, _ *Box, _ KeyEvent) bool {
			innerActiveBox = inp.ActiveBox()
			restoreDuringInner = restoreCalls.Load()
			return false
		}
		res, runErr := inp.Run(ctx, dlg)
		if runErr == nil {
			innerResult = res
		}
		afterInnerActiveBox = inp.ActiveBox()
		return true
	})

	// Sende kitty-ESC (\x1b[27u) -> Down (\x1b[B) -> Enter (\r) für Dialog, dann "ok\r" für äußere Box.
	go func() {
		_, _ = io.WriteString(w, "\x1b[27u\x1b[B\rok\r")
	}()

	got, runErr := inp.Run(context.Background(), outerBox)
	if runErr != nil {
		t.Fatalf("äußeres InputExtension.Run Fehler: %v", runErr)
	}
	if innerResult != "pause" {
		t.Fatalf("innerer Dialog lieferte %q, erwartet \"pause\"", innerResult)
	}
	if got != "ok" {
		t.Fatalf("äußere Session-Box lieferte %q, erwartet \"ok\"", got)
	}
	if innerActiveBox == nil || innerActiveBox == outerBox {
		t.Fatalf("während innerem Dialog war activeBox nicht die Dialog-Box: %v", innerActiveBox)
	}
	if afterInnerActiveBox != outerBox {
		t.Fatalf("nach innerem Dialog wurde activeBox nicht auf outerBox zurückgesetzt: %v", afterInnerActiveBox)
	}
	if inp.ActiveBox() != nil {
		t.Fatalf("nach äußerem Run muss activeBox nil sein, bekam %v", inp.ActiveBox())
	}
	if enableCalls.Load() != 1 {
		t.Fatalf("rawModeEnable Aufrufe = %d, erwartet 1", enableCalls.Load())
	}
	if restoreDuringInner != 0 {
		t.Fatalf("rawModeRestore wurde bereits während innerem Dialog aufgerufen (%d)", restoreDuringInner)
	}
	if restoreCalls.Load() != 1 {
		t.Fatalf("rawModeRestore Aufrufe nach äußerem Run = %d, erwartet 1", restoreCalls.Load())
	}
}

func TestInputAskingSuppression(t *testing.T) {
	ui := core.NewUI(strings.NewReader(""), io.Discard, io.Discard, func() bool { return true })
	ui.IsStdinTTY = func() bool { return true }
	hooks := core.NewHookRegistry()
	inp := NewInputExtension(nil, hooks, core.NewCommandRegistry(), nil, nil, ui)
	inp.RegisterHooks(hooks)

	if !inp.Asking() || !asking(context.Background(), hooks, ui) {
		t.Fatal("Asking() hätte im TTY-Modus true sein müssen")
	}

	// Kontextbasierte Unterdrückung wirkt selektiv ohne globalen Zustand zu verändern.
	suppressedCtx := WithAskingSuppressed(context.Background())
	if asking(suppressedCtx, hooks, ui) {
		t.Fatal("asking(WithAskingSuppressed) hätte false sein müssen")
	}
	if !inp.Asking() {
		t.Fatal("globales Asking() muss bei reiner Kontext-Unterdrückung true bleiben")
	}

	// Referenzgezählte Unterdrückung via SuppressAsking().
	r1 := inp.SuppressAsking()
	r2 := inp.SuppressAsking()
	if inp.Asking() || asking(context.Background(), hooks, ui) {
		t.Fatal("Asking() hätte während SuppressAsking() false sein müssen")
	}
	r1()
	if inp.Asking() {
		t.Fatal("Asking() muss bei verbleibender Referenz weiterhin false bleiben")
	}
	r2()
	// Idempotenter Mehrfachaufruf der Restore-Funktion darf Zähler nicht negativ machen.
	r2()
	if !inp.Asking() || !asking(context.Background(), hooks, ui) {
		t.Fatal("Asking() hätte nach vollständiger Freigabe wieder true sein müssen")
	}
}

func TestInputCutWideTailPrefillAnyKeyAndResize(t *testing.T) {
	// 1. Cut terminiert sicher auch bei avail <= 0 mit breitem Tail nach CutSequence.
	gotCut := Cut("a"+CutSequence+"abcdef", 3)
	if gotCut != CutSequence+"ab…" || Cells(gotCut) > 3 {
		t.Fatalf("Cut mit breitem Tail unerwartet: %q (Cells=%d)", gotCut, Cells(gotCut))
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	var out bytes.Buffer
	ui := core.NewUI(r, &out, io.Discard, func() bool { return true })
	ui.IsStdinTTY = func() bool { return true }
	hooks := core.NewHookRegistry()
	inp := NewInputExtension(nil, hooks, core.NewCommandRegistry(), nil, nil, ui)
	inp.RegisterHooks(hooks)
	inp.rawModeEnable = func(_ uintptr) (*termiosState, error) { return &termiosState{}, nil }
	inp.rawModeRestore = func(_ uintptr, _ *termiosState) error { return nil }

	// 2. AnyKey-Hints und Schließen bei beliebiger Taste + OnResize-Callback.
	anyBox := NewBox()
	anyBox.KeysOnly = true
	anyBox.AnyKey = true
	hints := inp.Hints(anyBox)
	if !slices.Contains(hints, "Press any key to exit") {
		t.Fatalf("Hints für AnyKey unerwartet: %v", hints)
	}

	var resizedCols, resizedRows int
	anyBox.OnResize = func(cols, rows int) {
		resizedCols = cols
		resizedRows = rows
	}
	inp.mu.Lock()
	inp.lastCols = 80
	inp.lastRows = 24
	inp.activeBox = anyBox
	inp.mu.Unlock()
	if !inp.HandleResize(120, 40, 2) {
		t.Fatal("HandleResize hätte Breitenänderung mit true melden müssen")
	}
	if resizedCols != 120 || resizedRows != 40 {
		t.Fatalf("OnResize unerwartet: (%d, %d), erwartet (120, 40)", resizedCols, resizedRows)
	}
	inp.mu.Lock()
	inp.activeBox = nil
	inp.mu.Unlock()

	go func() {
		_, _ = io.WriteString(w, "x\r")
	}()
	keyRes, err := inp.Run(context.Background(), anyBox)
	if err != nil {
		t.Fatalf("AnyKey Run Fehler: %v", err)
	}
	if keyRes != "char" {
		t.Fatalf("AnyKey Run Ergebnis = %q, erwartet %q", keyRes, "char")
	}

	// 3. Prefill vorbelegt die nächste Session-Eingabebox bei Read().
	inp.Prefill("/goal weiter")
	readRes, err := inp.Read(context.Background())
	if err != nil {
		t.Fatalf("Prefill Read Fehler: %v", err)
	}
	if readRes != "/goal weiter" {
		t.Fatalf("Prefill Read Ergebnis = %q, erwartet %q", readRes, "/goal weiter")
	}
}

func TestParseKeysKittyRepeatAndReleaseAndHookPriority(t *testing.T) {
	// 1. Kitty :2 (Repeat) und :3 (Release -> verworfen) auf F5, Enter und F1.
	seq := []byte("\x1b[15~\x1b[15;1:2~\x1b[15;1:3~\x1b[15;:2~\x1b[15;5:2~\x1b[13;1:2u\x1b[1;1:2P\x1b[1;1:3P")
	evs, consumed := ParseKeys(seq, true)
	if consumed != len(seq) {
		t.Fatalf("ParseKeys consumed = %d, erwartet %d", consumed, len(seq))
	}
	type wantEv struct {
		name   string
		repeat bool
	}
	wants := []wantEv{
		{name: "f5", repeat: false},
		{name: "f5", repeat: true},
		{name: "f5", repeat: true},
		{name: "ctrl+f5", repeat: true},
		{name: "enter", repeat: true},
		{name: "f1", repeat: true},
	}
	if len(evs) != len(wants) {
		t.Fatalf("Event-Anzahl = %d, erwartet %d (%#v)", len(evs), len(wants), evs)
	}
	for i, w := range wants {
		if evs[i].Name != w.name || evs[i].Repeat != w.repeat {
			t.Errorf("evs[%d] = (Name=%q, Repeat=%v), erwartet (Name=%q, Repeat=%v)", i, evs[i].Name, evs[i].Repeat, w.name, w.repeat)
		}
	}

	// 2. Hook input.key hat Vorrang vor keyHandler-Map (z. B. SteerExtension), aber box.OnKey bleibt zuerst.
	hooks := core.NewHookRegistry()
	inp := NewInputExtension(nil, hooks, core.NewCommandRegistry(), nil, nil, core.NewUI(strings.NewReader(""), io.Discard, io.Discard, func() bool { return false }))

	var order []string
	var consumeOnKey bool
	var consumeHook bool

	inp.On("f5", func(_ context.Context, _ *Box, _ KeyEvent) bool {
		order = append(order, "map")
		return true
	})
	hooks.Before("input.key", 0, func(c *core.Call) error {
		order = append(order, "hook")
		if consumeHook {
			c.SetResult(true)
		}
		return nil
	})

	box := NewBox()
	box.Session = true
	box.OnKey = func(_ context.Context, _ *Box, _ KeyEvent) bool {
		order = append(order, "box")
		return consumeOnKey
	}

	// Wenn box.OnKey true liefert, laufen weder hook noch map.
	consumeOnKey = true
	consumeHook = true
	order = nil
	_, _, _ = inp.ProcessKey(context.Background(), box, KeyEvent{Name: "f5"}, 80)
	if !slices.Equal(order, []string{"box"}) {
		t.Fatalf("Reihenfolge bei box.OnKey=true = %v, erwartet [box]", order)
	}

	// Wenn box.OnKey false und input.key true liefert, wird map übersprungen.
	consumeOnKey = false
	consumeHook = true
	order = nil
	_, _, _ = inp.ProcessKey(context.Background(), box, KeyEvent{Name: "f5"}, 80)
	if !slices.Equal(order, []string{"box", "hook"}) {
		t.Fatalf("Reihenfolge bei input.key=true = %v, erwartet [box hook]", order)
	}

	// Wenn input.key nicht konsumiert, greift anschließend die keyHandler-Map.
	consumeHook = false
	order = nil
	_, _, _ = inp.ProcessKey(context.Background(), box, KeyEvent{Name: "f5"}, 80)
	if !slices.Equal(order, []string{"box", "hook", "map"}) {
		t.Fatalf("Reihenfolge bei input.key=false = %v, erwartet [box hook map]", order)
	}
}

func TestProcessKeyNonVoiceHookCompatibilityWithKeyMap(t *testing.T) {
	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	ui := core.NewUI(strings.NewReader(""), io.Discard, io.Discard, func() bool { return false })
	inp := NewInputExtension(nil, hooks, cmds, nil, nil, ui)
	paste := NewPasteExtension(nil, hooks, nil, nil, ui)
	core.InitPlugin(paste.Plugin(), hooks, nil)

	var events []string
	// Pass-through-Hook auf f8 (analog s0lite/update) darf keyHandler-Map nicht blockieren.
	hooks.Before("input.key", 0, func(c *core.Call) error {
		if len(c.Args) >= 2 {
			if k, ok := c.Args[1].(KeyEvent); ok && k.Name == "f8" {
				events = append(events, "hook:f8")
			}
		}
		return nil
	})
	inp.On("f8", func(_ context.Context, _ *Box, _ KeyEvent) bool {
		events = append(events, "map:f8")
		return true
	})
	inp.On("f5", func(_ context.Context, _ *Box, _ KeyEvent) bool {
		events = append(events, "map:f5")
		return true
	})

	box := NewBox()
	box.Session = true
	marker := paste.RegisterTextPaste(strings.Repeat("a", PasteCharThreshold+10))
	box.Text = "vor " + marker
	box.Pos = len([]rune(box.Text))

	// Paste-Hook konsumiert Backspace auf Paste-Marker atomar.
	_, _, err := inp.ProcessKey(context.Background(), box, KeyEvent{Name: "backspace"}, 80)
	if err != nil {
		t.Fatalf("ProcessKey(backspace) Fehler: %v", err)
	}
	if box.Text != "vor " {
		t.Fatalf("Paste-Marker nach Backspace nicht atomar entfernt: %q", box.Text)
	}

	// Nicht von Paste behandelte Taste (f5) fällt an die keyHandler-Map durch.
	_, _, err = inp.ProcessKey(context.Background(), box, KeyEvent{Name: "f5"}, 80)
	if err != nil {
		t.Fatalf("ProcessKey(f5) Fehler: %v", err)
	}
	// Pass-through-Hook (f8) läuft vor der keyHandler-Map und reicht durch.
	_, _, err = inp.ProcessKey(context.Background(), box, KeyEvent{Name: "f8"}, 80)
	if err != nil {
		t.Fatalf("ProcessKey(f8) Fehler: %v", err)
	}

	want := []string{"map:f5", "hook:f8", "map:f8"}
	if !slices.Equal(events, want) {
		t.Fatalf("Event-Reihenfolge = %v, erwartet %v", events, want)
	}
}

func TestInputExtensionCoreDialogBoxCompatibility(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	var out bytes.Buffer
	ui := core.NewUI(r, &out, io.Discard, func() bool { return true })
	ui.IsStdinTTY = func() bool { return true }
	hooks := core.NewHookRegistry()
	inp := NewInputExtension(nil, hooks, core.NewCommandRegistry(), nil, nil, ui)
	inp.RegisterHooks(hooks)

	// 1. Auswahl per core.RunDialog -> InputExtension.onRun führt *core.DialogBox aus.
	dlg := core.NewBox()
	dlg.Label = "Auth"
	dlg.Note = "Loading..."
	dlg.Choices = []core.Choice{
		{Value: "keep", Label: "keep"},
		{Value: "new", Label: "new", Current: true},
	}
	go func() {
		time.Sleep(25 * time.Millisecond)
		dlg.SetUpdate([]core.Choice{
			{Value: "keep", Label: "keep"},
			{Value: "new", Label: "new", Current: true},
		}, "Ready")
		time.Sleep(25 * time.Millisecond)
		_, _ = w.Write([]byte("\r"))
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	chosen, cancelled, dlgErr := core.RunDialog(ctx, hooks, ui, dlg)
	if dlgErr != nil || cancelled || chosen != "new" {
		t.Fatalf("core.RunDialog(*core.DialogBox) = (%q, %v, %v), erwartet (\"new\", false, nil)", chosen, cancelled, dlgErr)
	}

	// 2. Esc-Abbruch auf *core.DialogBox via UI.RunDialogFunc (hooks == nil) -> cancelled=true.
	ui.SetRunDialogFunc(inp.RunDialog)
	go func() {
		time.Sleep(25 * time.Millisecond)
		_, _ = w.Write([]byte{0x1b})
	}()
	escBox := core.NewBox()
	escBox.Label = "EscTest"
	escBox.KeysOnly = true
	res, escCancelled, escErr := core.RunDialog(ctx, nil, ui, escBox)
	if escErr != nil || !escCancelled || res != "" {
		t.Fatalf("core.RunDialog(Esc, hooks=nil) = (%q, %v, %v), erwartet (\"\", true, nil)", res, escCancelled, escErr)
	}

	// 3. Bei hooks != nil ohne input.run-Hook darf UI.RunDialogFunc nicht umgangen werden.
	hooks.Clear("input.run")
	res, escCancelled, escErr = core.RunDialog(ctx, hooks, ui, escBox)
	if escErr != nil || !escCancelled || res != "" {
		t.Fatalf("core.RunDialog(hooks!=nil ohne Handler) = (%q, %v, %v), erwartet (\"\", true, nil)", res, escCancelled, escErr)
	}
	extNoHook := NewBox()
	extNoHook.Label = "ExtNoHook"
	res, escCancelled, escErr = RunDialog(ctx, hooks, ui, extNoHook)
	if escErr != nil || !escCancelled || res != "" {
		t.Fatalf("extensions.RunDialog(hooks!=nil ohne Handler) = (%q, %v, %v), erwartet (\"\", true, nil)", res, escCancelled, escErr)
	}

	// 4. toCoreDialog koppelt spätere SetUpdate/SetText-Aufrufe live an den laufenden Dialog (hooks == nil).
	liveExtBox := NewBox()
	liveExtBox.Label = "LiveBridge\x1b[31m"
	liveExtBox.Note = "Loading\x07..."
	go func() {
		time.Sleep(25 * time.Millisecond)
		liveExtBox.SetUpdate([]Choice{
			{Value: "first", Label: "First\x1b[32m"},
			{Value: "second", Label: "Second", Current: true},
		}, "Ready\x1b[33m")
		time.Sleep(25 * time.Millisecond)
		_, _ = w.Write([]byte("\r"))
	}()
	chosenBridge, bridgeCancelled, bridgeErr := RunDialog(ctx, nil, ui, liveExtBox)
	if bridgeErr != nil || bridgeCancelled || chosenBridge != "second" {
		t.Fatalf("extensions.RunDialog(hooks=nil, live SetUpdate) = (%q, %v, %v), erwartet (\"second\", false, nil)", chosenBridge, bridgeCancelled, bridgeErr)
	}

	// 5. Abwärtskompatibilität & Sanitizing in boxFromCoreDialog / DialogLabel / InputBoxPort / OnResize.
	dirtyCore := core.NewBox()
	dirtyCore.Label = "Dirty\x1b[31mLabel"
	dirtyCore.Note = "Note\x1b]0;evil\x07Text"
	dirtyCore.Text = "Init\x1b[31m\tText"
	dirtyCore.Choices = []core.Choice{{Value: "v1", Label: "L\x1b[31m1", Description: "D\x071"}}
	var resizedFromCore [2]int
	dirtyCore.OnResize = func(cols, rows int) {
		resizedFromCore = [2]int{cols, rows}
	}
	converted := boxFromCoreDialog(dirtyCore)
	if converted.Label != "DirtyLabel" || converted.Note != "NoteText" || converted.Text != "Init    Text" ||
		len(converted.Choices) != 1 || converted.Choices[0].Label != "L1" || converted.Choices[0].Description != "D1" {
		t.Fatalf("boxFromCoreDialog Sanitizing unerwartet: %+v", converted)
	}
	if converted.OnResize == nil {
		t.Fatal("boxFromCoreDialog hat OnResize nicht übertragen")
	}
	converted.OnResize(90, 25)
	if resizedFromCore != [2]int{90, 25} {
		t.Fatalf("boxFromCoreDialog OnResize unerwartet: %v", resizedFromCore)
	}

	extBox := NewBox()
	extBox.Label = "Compat\x1b[31m"
	extBox.Session = true
	extBox.KeysOnly = true
	extBox.Text = "hallo"
	var resizedToCore [2]int
	extBox.OnResize = func(cols, rows int) {
		resizedToCore = [2]int{cols, rows}
	}
	if lbl, ok := any(extBox).(core.DialogLabeler); !ok || lbl.DialogLabel() != "Compat" {
		t.Fatalf("*extensions.Box erfüllt core.DialogLabeler nicht korrekt: ok=%v label=%q", ok, extBox.DialogLabel())
	}
	if port, ok := any(extBox).(core.InputBoxPort); !ok || !port.IsSession() || !port.IsKeysOnly() || port.CurrentText() != "hallo" {
		t.Fatalf("*extensions.Box erfüllt core.InputBoxPort nicht korrekt: ok=%v", ok)
	}
	bridgedCore := extBox.toCoreDialog()
	if bridgedCore.OnResize == nil {
		t.Fatal("toCoreDialog hat OnResize nicht übertragen")
	}
	bridgedCore.OnResize(110, 35)
	if resizedToCore != [2]int{110, 35} {
		t.Fatalf("toCoreDialog OnResize unerwartet: %v", resizedToCore)
	}
}
