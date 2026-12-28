package extensions

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions/tui"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func setupPasteTestEnv(t *testing.T) (*core.HookRegistry, *chat.Store, *agent.Agent, *PasteExtension, *tui.InputExtension) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	cfg, err := core.NewConfigWithHooks(base, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	store := chat.NewStore(cfg, hooks, cmds, ui)
	ag := agent.NewAgent(store, nil, nil, hooks, cmds, cfg)
	pasteExt := NewPasteExtension(cfg, hooks, store, ag, ui)
	testutil.InitPlugin(pasteExt.Plugin(), hooks, cmds)
	inpExt := tui.NewInputExtension(cfg, hooks, cmds, nil, store, ui)
	inpExt.Register(hooks, cmds)
	return hooks, store, ag, pasteExt, inpExt
}

func TestPasteThresholdsAndMarkerDeduplication(t *testing.T) {
	_, _, _, pasteExt, _ := setupPasteTestEnv(t)

	// Unter/auf Schwelle bleibt direkt (kein Marker)
	shortText := strings.Repeat("a", 1000)
	if IsLargePaste(shortText) {
		t.Fatal("1000 Zeichen ohne >10 Zeilenumbrüche darf kein Langtext-Paste sein")
	}
	gotShort, err := pasteExt.HandlePaste(context.Background(), shortText)
	if err != nil || gotShort != shortText {
		t.Fatalf("HandlePaste(short) = (%q, %v), erwartet Direkttext", gotShort, err)
	}

	tenNewlines := strings.Repeat("x\n", 10) + "end"
	if IsLargePaste(tenNewlines) {
		t.Fatal("Genau 10 Zeilenumbrüche darf kein Langtext-Paste sein")
	}

	// > 10 Zeilenumbrüche -> Marker
	elevenNewlines := strings.Repeat("y\n", 11) + "end"
	if !IsLargePaste(elevenNewlines) {
		t.Fatal("11 Zeilenumbrüche muss Langtext-Paste sein")
	}
	mLines, err := pasteExt.HandlePaste(context.Background(), elevenNewlines)
	if err != nil || mLines != "[Pasted 1kb]" {
		t.Fatalf("HandlePaste(11 lines) = (%q, %v), erwartet \"[Pasted 1kb]\"", mLines, err)
	}

	// > 1000 Zeichen -> Marker [Pasted Nkb]; identischer Text -> identischer Marker;
	// unterschiedlicher Text gleicher Größe -> #2
	bigA := strings.Repeat("A", 2048)
	bigB := strings.Repeat("B", 2048)
	mA1, err := pasteExt.HandlePaste(context.Background(), bigA)
	if err != nil || mA1 != "[Pasted 2kb]" {
		t.Fatalf("bigA 1 = (%q, %v), erwartet \"[Pasted 2kb]\"", mA1, err)
	}
	mA2, err := pasteExt.HandlePaste(context.Background(), bigA)
	if err != nil || mA2 != "[Pasted 2kb]" {
		t.Fatalf("bigA wiederholt = (%q, %v), erwartet identischen Marker \"[Pasted 2kb]\"", mA2, err)
	}
	mB, err := pasteExt.HandlePaste(context.Background(), bigB)
	if err != nil || mB != "[Pasted 2kb #2]" {
		t.Fatalf("bigB (unterschiedlicher Text gleicher Größe) = (%q, %v), erwartet \"[Pasted 2kb #2]\"", mB, err)
	}
}

func TestPasteAtomicMarkerDeletionWithBackspaceAndDelete(t *testing.T) {
	_, _, _, pasteExt, inpExt := setupPasteTestEnv(t)

	big := strings.Repeat("Z", 1200)
	marker, err := pasteExt.HandlePaste(context.Background(), big)
	if err != nil {
		t.Fatal(err)
	}

	box := tui.NewBox()
	box.Session = true
	box.Insert("vor ")
	box.Paste(marker)
	box.Insert(" nach")
	wantFull := "vor " + marker + " nach"
	if box.Text != wantFull {
		t.Fatalf("box.Text = %q, erwartet %q", box.Text, wantFull)
	}

	// Backspace direkt hinter Marker löscht den gesamten Marker atomar
	box.Pos = len([]rune("vor " + marker))
	_, _, _ = inpExt.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "backspace"}, 80)
	if box.Text != "vor  nach" || box.Pos != len([]rune("vor ")) {
		t.Fatalf("Nach atomarem Backspace = (%q, %d), erwartet (\"vor  nach\", 4)", box.Text, box.Pos)
	}

	// Undo stellt Marker wieder her, Delete direkt vor Marker löscht ihn erneut atomar
	if !box.Undo() || box.Text != wantFull {
		t.Fatalf("Undo nach Marker-Löschen = %q, erwartet %q", box.Text, wantFull)
	}
	box.Pos = len([]rune("vor "))
	_, _, _ = inpExt.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "delete"}, 80)
	if box.Text != "vor  nach" || box.Pos != len([]rune("vor ")) {
		t.Fatalf("Nach atomarem Delete = (%q, %d), erwartet (\"vor  nach\", 4)", box.Text, box.Pos)
	}
}

func TestPasteClipboardImageMocksAndAgentContentExpansion(t *testing.T) {
	hooks, store, ag, pasteExt, inpExt := setupPasteTestEnv(t)

	fakePNG1 := append(append([]byte(nil), pngMagic...), []byte("png-payload-1")...)
	fakePNG2 := append(append([]byte(nil), pngMagic...), []byte("png-payload-2")...)

	// 1. wl-paste -> xclip Fallback-Kette (Linux)
	pasteExt.OSName = "linux"
	var cmdsRun []string
	pasteExt.ExecCommandFunc = func(_ context.Context, name string, args ...string) ([]byte, error) {
		cmdsRun = append(cmdsRun, name+" "+strings.Join(args, " "))
		if name == "wl-paste" {
			return nil, errors.New("not running wayland")
		}
		if name == "xclip" {
			return fakePNG1, nil
		}
		return nil, errors.New("unexpected")
	}

	// Leerer Bracketed Paste prüft ClipboardImage() und legt <chat>/uploads/1.png + [Image] an
	box := tui.NewBox()
	box.Session = true
	_, _, _ = inpExt.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "paste", Text: ""}, 80)
	if box.Text != "[Image]" {
		t.Fatalf("Nach leerem Paste mit Clipboard-PNG = %q, erwartet \"[Image]\"", box.Text)
	}
	if len(cmdsRun) != 2 || !strings.HasPrefix(cmdsRun[0], "wl-paste") || !strings.HasPrefix(cmdsRun[1], "xclip") {
		t.Fatalf("Clipboard-Kommandokette unerwartet: %v", cmdsRun)
	}
	img1Path := filepath.Join(store.Dir(), "uploads", "1.png")
	if raw, err := os.ReadFile(img1Path); err != nil || !bytes.Equal(raw, fakePNG1) {
		t.Fatalf("1.png nicht korrekt gespeichert: err=%v len=%d", err, len(raw))
	}

	// 2. macOS osascript-Mock + Ctrl+V -> <chat>/uploads/2.png + [Image #2]
	pasteExt.OSName = "darwin"
	cmdsRun = nil
	pasteExt.ExecCommandFunc = func(_ context.Context, name string, _ ...string) ([]byte, error) {
		cmdsRun = append(cmdsRun, name)
		if name == "osascript" {
			return fakePNG2, nil
		}
		return nil, errors.New("unexpected")
	}
	box.Insert(" ")
	_, _, _ = inpExt.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "ctrl+v"}, 80)
	if box.Text != "[Image] [Image #2]" {
		t.Fatalf("Nach Ctrl+V mit 2. Bild = %q, erwartet \"[Image] [Image #2]\"", box.Text)
	}
	if len(cmdsRun) != 1 || cmdsRun[0] != "osascript" {
		t.Fatalf("Darwin hätte osascript aufrufen müssen: %v", cmdsRun)
	}
	img2Path := filepath.Join(store.Dir(), "uploads", "2.png")
	if raw, err := os.ReadFile(img2Path); err != nil || !bytes.Equal(raw, fakePNG2) {
		t.Fatalf("2.png nicht korrekt gespeichert: err=%v len=%d", err, len(raw))
	}

	// 3. Text-Marker mit Inhalt, der selbst einen Marker-String enthält (Single-Pass-Sicherheit)
	bigText := "TEXT_WITH_LITERAL_[Image]_INSIDE_" + strings.Repeat("Q", 1100)
	txtMarker, err := pasteExt.HandlePaste(context.Background(), bigText)
	if err != nil {
		t.Fatal(err)
	}

	// 4. agent.content-Hook expandiert Text + Bilder und ruft Agent.Attach einmalig pro Bild auf
	res1, err := hooks.InvokeContext(context.Background(), "agent.content", func(_ context.Context, _ *core.Call) (any, error) {
		return txtMarker + " siehe [Image] und [Image] sowie [Image #2]", nil
	}, txtMarker+" siehe [Image] und [Image] sowie [Image #2]")
	if err != nil {
		t.Fatalf("agent.content Fehler: %v", err)
	}
	expanded1, _ := res1.(string)
	want1 := bigText + " siehe [Image " + img1Path + "] und [Image " + img1Path + "] sowie [Image " + img2Path + "]"
	if expanded1 != want1 {
		t.Fatalf("Expandierte Nachricht unerwartet:\ngot:  %q\nwant: %q", expanded1, want1)
	}

	attached := ag.AttachmentsSnapshot()
	if len(attached) != 2 {
		t.Fatalf("Erwartete genau 2 image_url Attachments (einmalig je Bild), bekam %d: %#v", len(attached), attached)
	}
	wantURL1 := "data:image/png;base64," + base64.StdEncoding.EncodeToString(fakePNG1)
	wantURL2 := "data:image/png;base64," + base64.StdEncoding.EncodeToString(fakePNG2)
	if attached[0].Type != "image_url" || attached[0].ImageURL == nil || attached[0].ImageURL.URL != wantURL1 {
		t.Fatalf("Attachment 0 unerwartet: %#v", attached[0])
	}
	if attached[1].Type != "image_url" || attached[1].ImageURL == nil || attached[1].ImageURL.URL != wantURL2 {
		t.Fatalf("Attachment 1 unerwartet: %#v", attached[1])
	}

	// Wiederholter Turn mit [Image] darf keine erneute Data-URL anhängen
	// (simuliere geleerte Attachments nach Turn)
	_ = ag.Turn(context.Background(), "") // no-op bei leerem Text; Attachments via Clear testen
	res2, err := hooks.InvokeContext(context.Background(), "agent.content", func(_ context.Context, _ *core.Call) (any, error) {
		return "nochmal [Image]", nil
	}, "nochmal [Image]")
	if err != nil || res2 != "nochmal [Image "+img1Path+"]" {
		t.Fatalf("Zweiter agent.content Aufruf = (%v, %v)", res2, err)
	}
	if got := len(ag.AttachmentsSnapshot()); got != 2 {
		t.Fatalf("Bereits angehängtes Bild durfte nicht erneut angehängt werden: len=%d", got)
	}

	// chat.new setzt Marker zurück
	if _, err := hooks.Invoke("chat.new", nil, store); err != nil {
		t.Fatal(err)
	}
	resAfterClear, err := hooks.InvokeContext(context.Background(), "agent.content", func(_ context.Context, _ *core.Call) (any, error) {
		return "[Image] " + txtMarker, nil
	}, "[Image] "+txtMarker)
	if err != nil || resAfterClear != "[Image] "+txtMarker {
		t.Fatalf("Nach chat.new dürfen alte Marker nicht mehr expandiert werden: (%v, %v)", resAfterClear, err)
	}
}

func TestPasteCtrlVNotesFallbackDirSizeLimitAndSymlinkHardening(t *testing.T) {
	_, _, _, pasteExt, inpExt := setupPasteTestEnv(t)

	// 1. Ctrl+V ohne Bild zeigt klare Note auf der tui.Box (ID 9753b18e2b2d)
	pasteExt.ClipboardImageFunc = func(context.Context) ([]byte, error) {
		return nil, nil
	}
	box := tui.NewBox()
	box.Session = true
	_, _, _ = inpExt.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "ctrl+v"}, 80)
	_, noteNoImg := box.Snapshot()
	if !strings.Contains(noteNoImg, "Kein Bild in der Zwischenablage") {
		t.Fatalf("Ctrl+V ohne Bild hätte Note setzen müssen, bekam %q", noteNoImg)
	}

	// 2. Ctrl+V bei Fehler (z. B. Größe überschritten) zeigt Fehler-Note (ID 9753b18e2b2d / 0f752acc3b1a)
	pasteExt.ClipboardImageFunc = nil
	pasteExt.OSName = "linux"
	pasteExt.ExecCommandFunc = func(context.Context, string, ...string) ([]byte, error) {
		return nil, errClipboardTooLarge
	}
	_, _, _ = inpExt.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "ctrl+v"}, 80)
	_, noteErr := box.Snapshot()
	if !strings.Contains(noteErr, "Maximalgröße") {
		t.Fatalf("Ctrl+V bei Größenlimit-Fehler hätte Note setzen müssen, bekam %q", noteErr)
	}

	// readFileNoFollowLimited lehnt übergroße Dateien ab (ID 0f752acc3b1a)
	bigFile := filepath.Join(t.TempDir(), "big.bin")
	if err := os.WriteFile(bigFile, bytes.Repeat([]byte("A"), 64), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readFileNoFollowLimited(bigFile, 32); !errors.Is(err, errClipboardTooLarge) {
		t.Fatalf("readFileNoFollowLimited über Limit = %v, erwartet errClipboardTooLarge", err)
	}

	// 3. Store == nil nutzt privates MkdirTemp statt vorhersagbarem os.TempDir()/s0lite-uploads,
	//    und überspringt vorangelegte Symlinks via O_EXCL|O_NOFOLLOW (ID 62bd0da5f3ac)
	fakePNG := append(append([]byte(nil), pngMagic...), []byte("safe-png")...)
	noStorePaste := NewPasteExtension(nil, core.NewHookRegistry(), nil, nil, nil)
	noStorePaste.ClipboardImageFunc = func(context.Context) ([]byte, error) {
		return fakePNG, nil
	}
	marker1, path1, err := noStorePaste.SaveClipboardImage(context.Background())
	if err != nil {
		t.Fatalf("SaveClipboardImage ohne Store fehlgeschlagen: %v", err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(filepath.Dir(path1))
	})
	if marker1 != "[Image]" {
		t.Fatalf("marker1 = %q, erwartet \"[Image]\"", marker1)
	}
	predictableDir := filepath.Join(os.TempDir(), "s0lite-uploads")
	if filepath.Dir(path1) == predictableDir {
		t.Fatalf("Fallback-Upload-Dir darf nicht der vorhersagbare Pfad %q sein", predictableDir)
	}

	// Symlink an Position 2.png anlegen -> SaveClipboardImage darf ihn nicht überschreiben, sondern nutzt 3.png
	decoyTarget := filepath.Join(t.TempDir(), "decoy.txt")
	if err := os.WriteFile(decoyTarget, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkPath := filepath.Join(filepath.Dir(path1), "2.png")
	if err := os.Symlink(decoyTarget, symlinkPath); err != nil {
		t.Fatal(err)
	}
	marker2, path2, err := noStorePaste.SaveClipboardImage(context.Background())
	if err != nil {
		t.Fatalf("SaveClipboardImage mit Symlink an 2.png fehlgeschlagen: %v", err)
	}
	if marker2 != "[Image #2]" || filepath.Base(path2) != "3.png" {
		t.Fatalf("Erwartete [Image #2] / 3.png nach Symlink-Skip, bekam (%q, %q)", marker2, path2)
	}
	if gotDecoy, _ := os.ReadFile(decoyTarget); string(gotDecoy) != "original" {
		t.Fatalf("Symlink-Ziel wurde verändert: %q", string(gotDecoy))
	}

	// Expand lehnt nachträglich durch Symlink ersetztes Upload-Bild ab (O_NOFOLLOW)
	if err := os.Remove(path1); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(decoyTarget, path1); err != nil {
		t.Fatal(err)
	}
	if _, err := noStorePaste.Expand(context.Background(), "[Image]"); err == nil {
		t.Fatal("Expand hätte einen Symlink als Upload-Datei ablehnen müssen")
	}
}

func TestProcessKeyNonVoiceHookCompatibilityWithKeyMap(t *testing.T) {
	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	ui := core.NewUI(strings.NewReader(""), io.Discard, io.Discard, func() bool { return false })
	inp := tui.NewInputExtension(nil, hooks, cmds, nil, nil, ui)
	paste := NewPasteExtension(nil, hooks, nil, nil, ui)
	testutil.InitPlugin(paste.Plugin(), hooks, nil)

	var events []string
	// Pass-through-Hook auf f8 (analog s0lite/update) darf keyHandler-Map nicht blockieren.
	hooks.Before("input.key", 0, func(c *core.Call) error {
		if len(c.Args) >= 2 {
			if k, ok := c.Args[1].(tui.KeyEvent); ok && k.Name == "f8" {
				events = append(events, "hook:f8")
			}
		}
		return nil
	})
	inp.On("f8", func(_ context.Context, _ *tui.Box, _ tui.KeyEvent) bool {
		events = append(events, "map:f8")
		return true
	})
	inp.On("f5", func(_ context.Context, _ *tui.Box, _ tui.KeyEvent) bool {
		events = append(events, "map:f5")
		return true
	})

	box := tui.NewBox()
	box.Session = true
	marker := paste.RegisterTextPaste(strings.Repeat("a", PasteCharThreshold+10))
	box.Text = "vor " + marker
	box.Pos = len([]rune(box.Text))

	// Paste-Hook konsumiert Backspace auf Paste-Marker atomar.
	_, _, err := inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "backspace"}, 80)
	if err != nil {
		t.Fatalf("ProcessKey(backspace) Fehler: %v", err)
	}
	if box.Text != "vor " {
		t.Fatalf("Paste-Marker nach Backspace nicht atomar entfernt: %q", box.Text)
	}

	// Nicht von Paste behandelte Taste (f5) fällt an die keyHandler-Map durch.
	_, _, err = inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5"}, 80)
	if err != nil {
		t.Fatalf("ProcessKey(f5) Fehler: %v", err)
	}
	// Pass-through-Hook (f8) läuft vor der keyHandler-Map und reicht durch.
	_, _, err = inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f8"}, 80)
	if err != nil {
		t.Fatalf("ProcessKey(f8) Fehler: %v", err)
	}

	want := []string{"map:f5", "hook:f8", "map:f8"}
	if !slices.Equal(events, want) {
		t.Fatalf("Event-Reihenfolge = %v, erwartet %v", events, want)
	}
}
