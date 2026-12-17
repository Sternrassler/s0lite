package extensions

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
)

func setupPasteTestEnv(t *testing.T) (*core.HookRegistry, *chat.Store, *agent.Agent, *PasteExtension, *InputExtension) {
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
	pasteExt.Register(hooks, cmds)
	inpExt := NewInputExtension(cfg, hooks, cmds, nil, store, ui)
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

	box := NewBox()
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
	_, _, _ = inpExt.ProcessKey(context.Background(), box, KeyEvent{Name: "backspace"}, 80)
	if box.Text != "vor  nach" || box.Pos != len([]rune("vor ")) {
		t.Fatalf("Nach atomarem Backspace = (%q, %d), erwartet (\"vor  nach\", 4)", box.Text, box.Pos)
	}

	// Undo stellt Marker wieder her, Delete direkt vor Marker löscht ihn erneut atomar
	if !box.Undo() || box.Text != wantFull {
		t.Fatalf("Undo nach Marker-Löschen = %q, erwartet %q", box.Text, wantFull)
	}
	box.Pos = len([]rune("vor "))
	_, _, _ = inpExt.ProcessKey(context.Background(), box, KeyEvent{Name: "delete"}, 80)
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
	box := NewBox()
	box.Session = true
	_, _, _ = inpExt.ProcessKey(context.Background(), box, KeyEvent{Name: "paste", Text: ""}, 80)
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
	_, _, _ = inpExt.ProcessKey(context.Background(), box, KeyEvent{Name: "ctrl+v"}, 80)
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
