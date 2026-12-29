package tui

import (
	"bytes"
	"context"
	"errors"

	"github.com/Sternrassler/s0lite/internal/termtext"
	"io"
	"os"

	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
)

func TestInputRawModeKeyboardProtocolsAndPasteHandling(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("COLUMNS", "60")
	t.Setenv("LINES", "24")

	// 1. Shift+Enter: Raw-Mode aktiviert xterm modifyOtherKeys + kitty keyboard protocol und setzt sie zurück (ID 6264f8b971f1)
	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rPipe.Close() }()
	defer func() { _ = wPipe.Close() }()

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
	if !strings.Contains(fullLines[1], "\x1b[7m \x1b[0m") || termtext.Cells(fullLines[1]) > 10 {
		t.Fatalf("Cursor-Zelle fehlt oder Zeile überschreitet 10 Spalten: %q (Cells=%d)", fullLines[1], termtext.Cells(fullLines[1]))
	}
	t.Setenv("TERM", "dumb")
	dumbFullLines := inp.renderBoxLines(fullBox, 10, false)
	if strings.Contains(dumbFullLines[1], "…") || !strings.HasSuffix(dumbFullLines[1], "|") || termtext.Cells(dumbFullLines[1]) > 10 {
		t.Fatalf("TERM=dumb volle Zeile mit Cursor am Ende fehlerhaft: %q (Cells=%d)", dumbFullLines[1], termtext.Cells(dumbFullLines[1]))
	}
	t.Setenv("TERM", "xterm-256color")

	// 3. Slash-Command-Trace bleibt über bestätigte Dialoge erhalten und wird bei Abbruch verworfen (ID 2d5bcbf5d4e5)
	trPR, trPW := io.Pipe()
	defer func() { _ = trPR.Close() }()
	defer func() { _ = trPW.Close() }()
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
	defer func() { _ = chatPR.Close() }()
	defer func() { _ = chatPW.Close() }()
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
		for range 50 {
			raceUI.Write("parallel\n", core.WriteOptions{})
		}
	}()
	go func() {
		defer wg.Done()
		for range 20 {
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
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }()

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

	if !inp.Asking() || !core.Asking(context.Background(), hooks, ui) {
		t.Fatal("Asking() hätte im TTY-Modus true sein müssen")
	}

	// Kontextbasierte Unterdrückung wirkt selektiv ohne globalen Zustand zu verändern.
	suppressedCtx := core.WithAskingSuppressed(context.Background())
	if core.Asking(suppressedCtx, hooks, ui) {
		t.Fatal("core.Asking(WithAskingSuppressed) hätte false sein müssen")
	}
	if !inp.Asking() {
		t.Fatal("globales Asking() muss bei reiner Kontext-Unterdrückung true bleiben")
	}

	// Referenzgezählte Unterdrückung via SuppressAsking().
	r1 := inp.SuppressAsking()
	r2 := inp.SuppressAsking()
	if inp.Asking() || core.Asking(context.Background(), hooks, ui) {
		t.Fatal("Asking() hätte während SuppressAsking() false sein müssen")
	}
	r1()
	if inp.Asking() {
		t.Fatal("Asking() muss bei verbleibender Referenz weiterhin false bleiben")
	}
	r2()
	// Idempotenter Mehrfachaufruf der Restore-Funktion darf Zähler nicht negativ machen.
	r2()
	if !inp.Asking() || !core.Asking(context.Background(), hooks, ui) {
		t.Fatal("Asking() hätte nach vollständiger Freigabe wieder true sein müssen")
	}
}

func TestInputCutWideTailPrefillAnyKeyAndResize(t *testing.T) {
	// 1. Cut terminiert sicher auch bei avail <= 0 mit breitem Tail nach CutSequence.
	gotCut := cut("a"+CutSequence+"abcdef", 3)
	if gotCut != CutSequence+"ab…" || termtext.Cells(gotCut) > 3 {
		t.Fatalf("Cut mit breitem Tail unerwartet: %q (Cells=%d)", gotCut, termtext.Cells(gotCut))
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }()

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

func TestInputExtensionCoreDialogBoxCompatibility(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }()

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
	res, escCancelled, escErr = RunHookDialog(ctx, hooks, ui, extNoHook)
	if escErr != nil || !escCancelled || res != "" {
		t.Fatalf("extensions.RunHookDialog(hooks!=nil ohne Handler) = (%q, %v, %v), erwartet (\"\", true, nil)", res, escCancelled, escErr)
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
	chosenBridge, bridgeCancelled, bridgeErr := RunHookDialog(ctx, nil, ui, liveExtBox)
	if bridgeErr != nil || bridgeCancelled || chosenBridge != "second" {
		t.Fatalf("extensions.RunHookDialog(hooks=nil, live SetUpdate) = (%q, %v, %v), erwartet (\"second\", false, nil)", chosenBridge, bridgeCancelled, bridgeErr)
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

// HasTrace meldet, ob aktuell ein Trace aussteht.
func (s *Screen) HasTrace() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	has := len(s.trace) > 0
	s.mu.Unlock()
	return has
}
