package extensions

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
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
