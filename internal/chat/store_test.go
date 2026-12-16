package chat

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

func setupChatTestEnv(t *testing.T) (*core.Config, *core.HookRegistry, *core.CommandRegistry, *core.UI, *bytes.Buffer, *bytes.Buffer) {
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
	return cfg, hooks, cmds, ui, &stdout, &stderr
}

func TestGenerateIDFormatAndUniqueness(t *testing.T) {
	seen := make(map[string]struct{})
	for i := 0; i < 20; i++ {
		id, err := GenerateID()
		if err != nil {
			t.Fatalf("GenerateID Fehler: %v", err)
		}
		if len(id) != 10 {
			t.Fatalf("ID-Länge = %d, erwartet 10 (%q)", len(id), id)
		}
		for _, r := range id {
			if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')) {
				t.Fatalf("Ungültiges Zeichen %q in ID %q", r, id)
			}
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("Doppelte ID generiert: %q", id)
		}
		seen[id] = struct{}{}
	}
}

func TestStoreDelayedPersistenceVsIsolatedAndFiles(t *testing.T) {
	cfg, hooks, cmds, ui, _, _ := setupChatTestEnv(t)
	store := NewStore(cfg, hooks, cmds, ui)

	if store.Persisted() {
		t.Fatal("Normaler Chat darf initial nicht persistiert sein")
	}
	if _, err := os.Stat(store.Dir()); !os.IsNotExist(err) {
		t.Fatalf("Chat-Ordner darf vor der ersten Nachricht nicht existieren: %v", err)
	}

	// Metadaten, Inputs und Scrollback vor erster Nachricht bleiben zunächst nur im Speicher.
	if err := store.Update("title", "Vorabtitel"); err != nil {
		t.Fatal(err)
	}
	if err := store.Update("temp", "weg"); err != nil {
		t.Fatal(err)
	}
	if err := store.Update("temp", nil); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendScrollback("in", "erste eingabe"); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendScrollback("out", "erste antwort\n"); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 12; i++ {
		if err := store.AddInput(string(rune('a' + i - 1))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(store.Dir()); !os.IsNotExist(err) {
		t.Fatalf("Chat-Ordner darf erst nach erster valider Nachricht angelegt werden")
	}

	// Leere Nachricht persistiert noch nicht.
	if err := store.AppendMessage(llm.Message{Role: "user", Content: "   "}); err != nil {
		t.Fatal(err)
	}
	if store.Persisted() {
		t.Fatal("Leere Nachricht darf keine Persistierung auslösen")
	}

	// Erste valide Nachricht persistiert alle Dateien.
	if err := store.AppendMessage(llm.Message{Role: "user", Content: "Hallo"}); err != nil {
		t.Fatal(err)
	}
	if !store.Persisted() {
		t.Fatal("Chat sollte nach erster valider Nachricht persistiert sein")
	}

	metaRaw, err := os.ReadFile(filepath.Join(store.Dir(), "meta.json"))
	if err != nil {
		t.Fatalf("meta.json lesen fehlgeschlagen: %v", err)
	}
	var metaMap map[string]any
	if err := json.Unmarshal(metaRaw, &metaMap); err != nil {
		t.Fatal(err)
	}
	if metaMap["title"] != "Vorabtitel" {
		t.Fatalf("meta.title = %#v, erwartet %q", metaMap["title"], "Vorabtitel")
	}
	if _, exists := metaMap["temp"]; exists {
		t.Fatalf("temp hätte durch nil-Update entfernt werden müssen: %#v", metaMap)
	}

	// inputs.json enthält maximal die letzten 10 Eingaben ('c'..'l').
	wantInputs := []string{"c", "d", "e", "f", "g", "h", "i", "j", "k", "l"}
	if got := store.Inputs(); !slices.Equal(got, wantInputs) {
		t.Fatalf("Inputs = %v, erwartet %v", got, wantInputs)
	}
	inputsRaw, err := os.ReadFile(filepath.Join(store.Dir(), "inputs.json"))
	if err != nil {
		t.Fatal(err)
	}
	var diskInputs []string
	if err := json.Unmarshal(inputsRaw, &diskInputs); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(diskInputs, wantInputs) {
		t.Fatalf("inputs.json = %v, erwartet %v", diskInputs, wantInputs)
	}

	// Scrollback-Reihenfolge prüfen.
	sb, err := readJSONLScrollback(filepath.Join(store.Dir(), "scrollback.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(sb) != 2 || sb[0].Kind != "in" || sb[1].Kind != "out" {
		t.Fatalf("scrollback.jsonl unerwartet: %#v", sb)
	}

	// Restart archiviert messages.jsonl als messages.1.jsonl und ersetzt atomar.
	if err := store.AppendMessage(llm.Message{Role: "assistant", Content: "Hi!"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Restart([]llm.Message{{Role: "system", Content: "Komprimiert"}}); err != nil {
		t.Fatalf("Restart Fehler: %v", err)
	}
	archived, err := readJSONLMessages(filepath.Join(store.Dir(), "messages.1.jsonl"))
	if err != nil {
		t.Fatalf("messages.1.jsonl lesen fehlgeschlagen: %v", err)
	}
	if len(archived) != 3 {
		t.Fatalf("Archivierte Nachrichten = %d, erwartet 3", len(archived))
	}
	current, err := readJSONLMessages(filepath.Join(store.Dir(), "messages.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(current) != 1 || current[0].Text() != "Komprimiert" {
		t.Fatalf("Aktuelle messages.jsonl nach Restart unerwartet: %#v", current)
	}

	// Zweiter Restart legt messages.2.jsonl an.
	if err := store.Restart([]llm.Message{{Role: "system", Content: "Neu"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(store.Dir(), "messages.2.jsonl")); err != nil {
		t.Fatalf("messages.2.jsonl fehlt nach zweitem Restart: %v", err)
	}

	// Isolierter Chat speichert sofort inklusive config.json (isolated:true) und .env.
	isoStore, err := NewIsolatedStore(cfg, hooks, cmds, ui)
	if err != nil {
		t.Fatalf("NewIsolatedStore Fehler: %v", err)
	}
	if !isoStore.Persisted() || !isoStore.Isolated() {
		t.Fatalf("Isolierter Store muss sofort persistiert und als isoliert markiert sein")
	}
	isoCfgRaw, err := os.ReadFile(filepath.Join(isoStore.Dir(), "config.json"))
	if err != nil {
		t.Fatalf("isolierte config.json fehlt: %v", err)
	}
	if !strings.Contains(string(isoCfgRaw), `"isolated": true`) {
		t.Fatalf("isolierte config.json enthält keinen isolated-Marker: %s", string(isoCfgRaw))
	}
	if _, err := os.Stat(filepath.Join(isoStore.Dir(), ".env")); err != nil {
		t.Fatalf("isolierte .env fehlt: %v", err)
	}
}

func TestAgeFormattingAllUnitTiers(t *testing.T) {
	cases := []struct {
		dur  time.Duration
		want string
	}{
		{0, "0s"},
		{45 * time.Second, "45s"},
		{3*time.Minute + 12*time.Second, "3m 12s"},
		{2*time.Hour + 5*time.Minute, "2h 5m"},
		{4*24*time.Hour + 7*time.Hour, "4d 7h"},
		{2*7*24*time.Hour + 3*24*time.Hour, "2w 3d"},
		{3*30*24*time.Hour + 2*7*24*time.Hour, "3mo 2w"},
		{1*365*24*time.Hour + 2*30*24*time.Hour, "1y 2mo"},
	}
	for _, tc := range cases {
		if got := Age(tc.dur); got != tc.want {
			t.Errorf("Age(%v) = %q, erwartet %q", tc.dur, got, tc.want)
		}
	}
}

func TestCommandsClearNewRedrawResumeLifecycleAndCleanup(t *testing.T) {
	cfg, hooks, cmds, ui, stdout, stderr := setupChatTestEnv(t)
	store := NewStore(cfg, hooks, cmds, ui)
	store.Register(hooks, cmds)

	// /resume ohne gespeicherte Chats meldet "No saved chats".
	if code, err := cmds.Run(context.Background(), "/resume"); err != nil || code != 0 {
		t.Fatalf("/resume leer Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(stdout.String(), "No saved chats") {
		t.Fatalf("/resume Ausgabe = %q, erwartet \"No saved chats\"", stdout.String())
	}

	// Start/End Lebenszyklus und chat.end-Hook.
	var taskEnded atomic.Bool
	var chatEndCount atomic.Int32
	hooks.After("chat.end", 0, func(_ *core.Call) error {
		chatEndCount.Add(1)
		return nil
	})
	store.Start(func(ctx context.Context) {
		<-ctx.Done()
		taskEnded.Store(true)
	})

	// Chat 1 persistieren und Farewell prüfen.
	if err := store.AppendMessage(llm.Message{Role: "user", Content: "Chat Eins"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Update("title", "Erster Chat"); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendScrollback("in", "Chat Eins"); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendScrollback("out", "Antwort Eins\n"); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendScrollback("err", "Warnung Eins"); err != nil {
		t.Fatal(err)
	}

	chat1ID := store.ID()
	stdout.Reset()
	farewell := store.Farewell()
	wantCmd := core.CommandPath() + " resume " + chat1ID
	if farewell != wantCmd || !strings.Contains(stdout.String(), wantCmd) {
		t.Fatalf("Farewell = (%q, %q), erwartet %q", farewell, stdout.String(), wantCmd)
	}

	// /redraw gibt Scrollback in Reihenfolge aus.
	stdout.Reset()
	stderr.Reset()
	if code, err := cmds.Run(context.Background(), "/redraw"); err != nil || code != 0 {
		t.Fatalf("/redraw Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(stdout.String(), "Chat Eins") || !strings.Contains(stdout.String(), "Antwort Eins") {
		t.Fatalf("/redraw stdout unerwartet: %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "Warnung Eins") {
		t.Fatalf("/redraw stderr unerwartet: %q", stderr.String())
	}

	// /new (Alias von /clear) beendet Hintergrund-Task und löst chat.end aus.
	if code, err := cmds.Run(context.Background(), "/new"); err != nil || code != 0 {
		t.Fatalf("/new Fehler (%d, %v)", code, err)
	}
	if !taskEnded.Load() || chatEndCount.Load() != 1 {
		t.Fatalf("End() wurde bei /new nicht korrekt ausgeführt: taskEnded=%v chatEnd=%d", taskEnded.Load(), chatEndCount.Load())
	}
	if store.ID() == chat1ID || store.Persisted() {
		t.Fatalf("Nach /new muss ein neuer unpersistierter Chat aktiv sein")
	}
	if store.Farewell() != "" {
		t.Fatal("Unpersistierter Chat darf bei Farewell keinen Resume-Befehl ausgeben")
	}

	// Zweiten Chat anlegen (etwas neuer als Chat 1) und Liste prüfen.
	if err := store.AppendMessage(llm.Message{Role: "user", Content: "Chat Zwei"}); err != nil {
		t.Fatal(err)
	}
	chat2ID := store.ID()

	// Zeitstempel von Chat 1 älter setzen (10 Tage alt), Chat 2 bleibt aktuell.
	oldTime := time.Now().Add(-10 * 24 * time.Hour)
	for _, f := range []string{"meta.json", "messages.jsonl", "scrollback.jsonl", "inputs.json"} {
		_ = os.Chtimes(filepath.Join(ChatsDir(), chat1ID, f), oldTime, oldTime)
	}
	_ = os.Chtimes(filepath.Join(ChatsDir(), chat1ID), oldTime, oldTime)

	// /resume ohne ID listet Chat 2 vor Chat 1.
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/resume"); err != nil || code != 0 {
		t.Fatalf("/resume Liste Fehler (%d, %v)", code, err)
	}
	listOut := stdout.String()
	idx2 := strings.Index(listOut, chat2ID)
	idx1 := strings.Index(listOut, chat1ID)
	if idx2 < 0 || idx1 < 0 || idx2 > idx1 {
		t.Fatalf("/resume Sortierung unerwartet:\n%s", listOut)
	}

	// Subcommand-Test für /resume <id> <command>.
	var subRan atomic.Bool
	cmds.Register(core.Command{
		Name: "pingcmd",
		Run: func(_ context.Context, a string) (int, error) {
			if a == "hello" {
				subRan.Store(true)
			}
			return 0, nil
		},
	})
	if code, err := cmds.Run(context.Background(), "/resume "+chat1ID+" pingcmd hello"); err != nil || code != 0 {
		t.Fatalf("/resume mit Subcommand Fehler (%d, %v)", code, err)
	}
	if store.ID() != chat1ID || !subRan.Load() {
		t.Fatalf("Nach /resume mit Subcommand: ID=%q subRan=%v", store.ID(), subRan.Load())
	}

	// commands.cleanup(7) darf den aktuell offenen Chat (chat1ID, 10 Tage alt!) NICHT löschen,
	// und behält den neueren Chat (chat2ID); erst ein weiterer alter, nicht aktiver Chat wird gelöscht.
	staleID := "stale12345"
	staleDir := filepath.Join(ChatsDir(), staleID)
	if err := os.MkdirAll(staleDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeMetaFile(filepath.Join(staleDir, "meta.json"), map[string]any{"id": staleID}); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(filepath.Join(staleDir, "meta.json"), oldTime, oldTime)
	_ = os.Chtimes(staleDir, oldTime, oldTime)

	stdout.Reset()
	if _, err := hooks.Invoke("commands.cleanup", nil, 7); err != nil {
		t.Fatalf("commands.cleanup Fehler: %v", err)
	}
	if !strings.Contains(stdout.String(), "Chats deleted: 1") {
		t.Fatalf("cleanup Ausgabe = %q, erwartet \"Chats deleted: 1\"", stdout.String())
	}
	if _, err := os.Stat(staleDir); !os.IsNotExist(err) {
		t.Fatalf("Alter inaktiver Chat %q hätte gelöscht werden müssen", staleID)
	}
	if _, err := os.Stat(filepath.Join(ChatsDir(), chat1ID)); err != nil {
		t.Fatalf("Aktuell offener Chat %q darf niemals gelöscht werden: %v", chat1ID, err)
	}
	if _, err := os.Stat(filepath.Join(ChatsDir(), chat2ID)); err != nil {
		t.Fatalf("Neuer Chat %q darf nicht gelöscht werden: %v", chat2ID, err)
	}
}
