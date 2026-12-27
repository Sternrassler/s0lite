package chat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	for range 20 {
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

func TestClearChecksAgentReadyAndPreventsConcurrentSwitch(t *testing.T) {
	cfg, hooks, cmds, ui, _, _ := setupChatTestEnv(t)
	store := NewStore(cfg, hooks, cmds, ui)
	store.Register(hooks, cmds)

	if err := store.AppendMessage(llm.Message{Role: "user", Content: "läuft"}); err != nil {
		t.Fatal(err)
	}
	origID := store.ID()

	var chatEnded atomic.Bool
	hooks.After("chat.end", 0, func(_ *core.Call) error {
		chatEnded.Store(true)
		return nil
	})
	hooks.Before("agent.ready", 0, func(c *core.Call) error {
		c.SetResult(false)
		return nil
	})

	if code, err := cmds.Run(context.Background(), "/clear"); err == nil || code == 0 {
		t.Fatal("/clear hätte bei beschäftigtem Agent fehlschlagen müssen")
	}
	if code, err := cmds.Run(context.Background(), "/new"); err == nil || code == 0 {
		t.Fatal("/new hätte bei beschäftigtem Agent fehlschlagen müssen")
	}
	if err := store.Clear(); err == nil {
		t.Fatal("Store.Clear() hätte bei beschäftigtem Agent fehlschlagen müssen")
	}
	if store.ID() != origID {
		t.Fatalf("Chat-ID hat sich trotz Busy geändert: %q != %q", store.ID(), origID)
	}
	if chatEnded.Load() {
		t.Fatal("chat.end durfte bei fehlgeschlagenem /clear nicht ausgelöst werden")
	}
}

func TestHardeningResumeSanitizeTruncateDirIDPermissionsAndAge(t *testing.T) {
	cfg, hooks, cmds, ui, stdout, _ := setupChatTestEnv(t)
	t.Setenv("COLUMNS", "80")
	store := NewStore(cfg, hooks, cmds, ui)
	store.Register(hooks, cmds)

	// Age() liefert kurz unter einem Jahr niemals "12mo".
	if got := Age(362 * 24 * time.Hour); got != "11mo 4w" {
		t.Fatalf("Age(362d) = %q, erwartet %q", got, "11mo 4w")
	}
	if got := Age((365 + 362) * 24 * time.Hour); got != "1y 11mo" {
		t.Fatalf("Age(727d) = %q, erwartet %q", got, "1y 11mo")
	}

	// Ordnername ist maßgebliche ID, selbst wenn meta.json eine andere id enthält.
	dirID := "dirid12345"
	chatDir := filepath.Join(ChatsDir(), dirID)
	if err := os.MkdirAll(chatDir, 0o700); err != nil {
		t.Fatal(err)
	}
	maliciousTitle := "\x1b[31mTitel\x1b]0;evil\x07\r\t" + strings.Repeat("x", 120)
	if err := writeMetaFile(filepath.Join(chatDir, "meta.json"), map[string]any{
		"id":    "wrongid999",
		"title": maliciousTitle,
	}); err != nil {
		t.Fatal(err)
	}

	chats, err := store.ListChats()
	if err != nil {
		t.Fatal(err)
	}
	if len(chats) != 1 || chats[0].ID != dirID {
		t.Fatalf("ListChats IDs = %#v, erwartet maßgeblichen Ordnernamen %q", chats, dirID)
	}

	// /resume-Liste: bereinigt ESC/OSC/CR/Tab, kürzt mit Ellipse und zeigt Fortsetzen-Hinweis.
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/resume"); err != nil || code != 0 {
		t.Fatalf("/resume Fehler (%d, %v)", code, err)
	}
	out := stdout.String()
	if !strings.Contains(out, dirID) || strings.Contains(out, "wrongid999") {
		t.Fatalf("/resume zeigte falsche ID:\n%s", out)
	}
	if strings.ContainsAny(out, "\x1b\x07\r\t") {
		t.Fatalf("/resume enthält unbereinigte Steuerzeichen: %q", out)
	}
	if !strings.Contains(out, "…") {
		t.Fatalf("/resume hat überlanges Label nicht gekürzt:\n%s", out)
	}
	if !strings.Contains(out, "/resume <id>") {
		t.Fatalf("/resume fehlt Bedienungshinweis:\n%s", out)
	}

	// Fehlermeldung bei fehlendem Chat enthält keinen rohen Dateisystempfad.
	resumeErr := store.Resume(context.Background(), "notfound12")
	if resumeErr == nil {
		t.Fatal("Resume für fehlenden Chat hätte fehlschlagen müssen")
	}
	if strings.Contains(resumeErr.Error(), ChatsDir()) {
		t.Fatalf("Resume-Fehler gibt Dateisystempfad preis: %v", resumeErr)
	}

	// atomicWriteFile erzwingt 0600 auch bei bestehender Datei mit breiteren Rechten.
	secretFile := filepath.Join(chatDir, "config.json")
	if err := os.WriteFile(secretFile, []byte(`{"old":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(secretFile, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := core.AtomicWriteFileFixedMode(secretFile, []byte(`{"new":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(secretFile)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("Dateirechte nach atomicWriteFile = %o, erwartet 0600", info.Mode().Perm())
	}

	// quoteCommandPath quotiert Pfade mit Leerzeichen und lässt Standardpfade unverändert.
	if got := quoteCommandPath("s0lite"); got != "s0lite" {
		t.Fatalf("quoteCommandPath(s0lite) = %q", got)
	}
	if got := quoteCommandPath("/opt/my apps/s0lite"); got != "'/opt/my apps/s0lite'" {
		t.Fatalf("quoteCommandPath mit Leerzeichen = %q", got)
	}

	// Reopen stellt Chat-Lebenszyklus nach End() wieder her.
	store.End()
	store.Reopen()
	var reopenedRan atomic.Bool
	done := make(chan struct{})
	store.Start(func(ctx context.Context) {
		reopenedRan.Store(ctx.Err() == nil)
		close(done)
	})
	<-done
	if !reopenedRan.Load() {
		t.Fatal("Start nach Reopen erhielt abgebrochenen Kontext")
	}
}

func TestRestartFallbackWithoutHardlinksAndReopenChatStart(t *testing.T) {
	cfg, hooks, cmds, ui, _, _ := setupChatTestEnv(t)
	store := NewStore(cfg, hooks, cmds, ui)

	origLink := linkFileFunc
	t.Cleanup(func() {
		linkFileFunc = origLink
	})
	linkFileFunc = func(_, _ string) error {
		return errors.New("operation not supported")
	}

	if err := store.AppendMessage(llm.Message{Role: "user", Content: "runde 1"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Restart([]llm.Message{{Role: "system", Content: "kompakt 1"}}); err != nil {
		t.Fatalf("Restart im Copy-Fallback fehlgeschlagen: %v", err)
	}
	arch1, err := readJSONLMessages(filepath.Join(store.Dir(), "messages.1.jsonl"))
	if err != nil || len(arch1) != 1 || arch1[0].Text() != "runde 1" {
		t.Fatalf("messages.1.jsonl im Fallback unerwartet: %#v (err=%v)", arch1, err)
	}
	cur1, err := readJSONLMessages(filepath.Join(store.Dir(), "messages.jsonl"))
	if err != nil || len(cur1) != 1 || cur1[0].Text() != "kompakt 1" {
		t.Fatalf("messages.jsonl nach Fallback-Restart unerwartet: %#v (err=%v)", cur1, err)
	}

	// Zweiter Restart im Fallback überspringt existierende messages.1.jsonl und legt messages.2.jsonl an.
	if err := store.Restart([]llm.Message{{Role: "system", Content: "kompakt 2"}}); err != nil {
		t.Fatalf("Zweiter Restart im Copy-Fallback fehlgeschlagen: %v", err)
	}
	arch2, err := readJSONLMessages(filepath.Join(store.Dir(), "messages.2.jsonl"))
	if err != nil || len(arch2) != 1 || arch2[0].Text() != "kompakt 1" {
		t.Fatalf("messages.2.jsonl im Fallback unerwartet: %#v (err=%v)", arch2, err)
	}

	// Reopen löst chat.start genau einmal nach End() aus.
	var chatStartCount atomic.Int32
	hooks.After("chat.start", 0, func(_ *core.Call) error {
		chatStartCount.Add(1)
		return nil
	})
	store.End()
	store.Reopen()
	store.Reopen()
	if chatStartCount.Load() != 1 {
		t.Fatalf("chat.start Aufrufe nach End()+Reopen()+Reopen() = %d, erwartet 1", chatStartCount.Load())
	}
}

func TestCleanupChatOldHookFiltersActiveAndResumeHookAbortsBeforeMutation(t *testing.T) {
	cfg, hooks, cmds, ui, _, _ := setupChatTestEnv(t)

	now := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
	storeA := NewStore(cfg, hooks, cmds, ui)
	storeA.Now = func() time.Time { return now }
	if err := storeA.AppendMessage(llm.Message{Role: "user", Content: "alt-geschuetzt"}); err != nil {
		t.Fatal(err)
	}
	protectedID := storeA.ID()
	protectedDir := storeA.Dir()

	storeB := NewStore(cfg, hooks, cmds, ui)
	storeB.Now = func() time.Time { return now }
	if err := storeB.AppendMessage(llm.Message{Role: "user", Content: "alt-loeschbar"}); err != nil {
		t.Fatal(err)
	}
	deletableID := storeB.ID()
	deletableDir := storeB.Dir()
	storeA.End()
	storeB.End()

	// Beide Chats auf 20 Tage alt zurückdatieren.
	oldTime := now.Add(-20 * 24 * time.Hour)
	for _, dir := range []string{protectedDir, deletableDir} {
		for _, f := range []string{"meta.json", "messages.jsonl", "scrollback.jsonl", "inputs.json"} {
			p := filepath.Join(dir, f)
			if _, err := os.Stat(p); err == nil {
				if err := os.Chtimes(p, oldTime, oldTime); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := os.Chtimes(dir, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}

	// Aktive Session hält einen dritten Chat; After("chat.old") schützt protectedID.
	active := NewStore(cfg, hooks, cmds, ui)
	active.Now = func() time.Time { return now }
	if err := active.AppendMessage(llm.Message{Role: "user", Content: "aktueller-chat"}); err != nil {
		t.Fatal(err)
	}
	activeOrigID := active.ID()

	var sawOldHook atomic.Bool
	hooks.After("chat.old", 0, func(c *core.Call) error {
		sawOldHook.Store(true)
		ids, ok := c.Result.([]string)
		if !ok {
			return nil
		}
		var kept []string
		for _, id := range ids {
			if id == protectedID {
				continue
			}
			kept = append(kept, id)
		}
		c.SetResult(kept)
		return nil
	})

	deleted, err := active.Cleanup(7)
	if err != nil {
		t.Fatalf("Cleanup Fehler: %v", err)
	}
	if !sawOldHook.Load() {
		t.Fatal("chat.old Hook wurde bei Cleanup nicht ausgelöst")
	}
	if deleted != 1 {
		t.Fatalf("Cleanup gelöscht = %d, erwartet 1", deleted)
	}
	if _, err := os.Stat(protectedDir); err != nil {
		t.Fatalf("durch chat.old geschützter Chat %s wurde gelöscht: %v", protectedID, err)
	}
	if _, err := os.Stat(deletableDir); !os.IsNotExist(err) {
		t.Fatalf("nicht geschützter alter Chat %s hätte gelöscht werden müssen: %v", deletableID, err)
	}

	// Abbruch im Before("chat.resume") darf weder Worker beenden noch Store-Zustand verändern.
	workerCtxCanceled := make(chan struct{}, 1)
	workerStarted := make(chan struct{})
	active.Start(func(ctx context.Context) {
		close(workerStarted)
		<-ctx.Done()
		workerCtxCanceled <- struct{}{}
	})
	<-workerStarted
	t.Cleanup(func() {
		active.End()
	})

	var endHookCalled atomic.Bool
	hooks.After("chat.end", 0, func(_ *core.Call) error {
		endHookCalled.Store(true)
		return nil
	})

	blockErr := errors.New("Chat bereits aktiv")
	hooks.Before("chat.resume", -50, func(c *core.Call) error {
		if len(c.Args) > 0 && c.Args[0] == protectedID {
			return blockErr
		}
		return nil
	})

	if err := active.Resume(context.Background(), protectedID); !errors.Is(err, blockErr) {
		t.Fatalf("Resume nach blockierendem Hook = %v, erwartet %v", err, blockErr)
	}
	if active.ID() != activeOrigID {
		t.Fatalf("Store.ID nach abgebrochenem Resume = %q, erwartet %q", active.ID(), activeOrigID)
	}
	if msgs := active.Messages(); len(msgs) != 1 || msgs[0].Text() != "aktueller-chat" {
		t.Fatalf("Store.Messages wurden trotz Resume-Abbruch verändert: %#v", msgs)
	}
	if endHookCalled.Load() {
		t.Fatal("chat.end durfte bei abgebrochenem Resume-Hook nicht ausgelöst werden")
	}
	select {
	case <-workerCtxCanceled:
		t.Fatal("laufender Chat-Worker wurde trotz Resume-Abbruch beendet")
	default:
	}
}

func TestChatChangeHookBlocksClearContextAndResumeBeforeMutation(t *testing.T) {
	cfg, hooks, cmds, ui, _, _ := setupChatTestEnv(t)

	other := NewStore(cfg, hooks, cmds, ui)
	if err := other.AppendMessage(llm.Message{Role: "user", Content: "ziel-chat"}); err != nil {
		t.Fatal(err)
	}
	otherID := other.ID()

	store := NewStore(cfg, hooks, cmds, ui)
	store.Register(hooks, cmds)
	if err := store.AppendMessage(llm.Message{Role: "user", Content: "ursprung"}); err != nil {
		t.Fatal(err)
	}
	origID := store.ID()

	workerCanceled := make(chan struct{}, 1)
	workerStarted := make(chan struct{})
	store.Start(func(ctx context.Context) {
		close(workerStarted)
		<-ctx.Done()
		workerCanceled <- struct{}{}
	})
	<-workerStarted
	t.Cleanup(func() {
		store.End()
	})

	var endHookCalled atomic.Bool
	hooks.After("chat.end", 0, func(_ *core.Call) error {
		endHookCalled.Store(true)
		return nil
	})
	var resumeHookCalled atomic.Bool
	hooks.Before("chat.resume", 0, func(_ *core.Call) error {
		resumeHookCalled.Store(true)
		return nil
	})
	var readyHookCalled atomic.Bool
	hooks.Before("agent.ready", 0, func(_ *core.Call) error {
		readyHookCalled.Store(true)
		return nil
	})

	var seenOps []string
	blockErr := errors.New("chat.change verweigert")
	hooks.Before("chat.change", 0, func(c *core.Call) error {
		if len(c.Args) > 0 {
			if op, ok := c.Args[0].(string); ok {
				seenOps = append(seenOps, op)
			}
		}
		return blockErr
	})

	if err := store.ClearContext(context.Background()); !errors.Is(err, blockErr) {
		t.Fatalf("ClearContext = %v, erwartet %v", err, blockErr)
	}
	if code, err := cmds.Run(context.Background(), "/clear"); code == 0 || !errors.Is(err, blockErr) {
		t.Fatalf("/clear = (%d, %v), erwartet (!=0, %v)", code, err, blockErr)
	}
	if code, err := cmds.Run(context.Background(), "/new"); code == 0 || !errors.Is(err, blockErr) {
		t.Fatalf("/new = (%d, %v), erwartet (!=0, %v)", code, err, blockErr)
	}
	if err := store.Resume(context.Background(), otherID); !errors.Is(err, blockErr) {
		t.Fatalf("Resume = %v, erwartet %v", err, blockErr)
	}
	if code, err := cmds.Run(context.Background(), "/resume "+otherID); code == 0 || !errors.Is(err, blockErr) {
		t.Fatalf("/resume = (%d, %v), erwartet (!=0, %v)", code, err, blockErr)
	}

	if store.ID() != origID || !store.Persisted() {
		t.Fatalf("Store-Identität mutiert: ID=%q Persisted=%v (erwartet %q, true)", store.ID(), store.Persisted(), origID)
	}
	if msgs := store.Messages(); len(msgs) != 1 || msgs[0].Text() != "ursprung" {
		t.Fatalf("Store.Messages mutiert: %#v", msgs)
	}
	if endHookCalled.Load() || resumeHookCalled.Load() || readyHookCalled.Load() {
		t.Fatalf("Hooks nach blockiertem chat.change ausgelöst: end=%v resume=%v ready=%v",
			endHookCalled.Load(), resumeHookCalled.Load(), readyHookCalled.Load())
	}
	select {
	case <-workerCanceled:
		t.Fatal("laufender Chat-Worker wurde trotz blockiertem chat.change beendet")
	default:
	}
	wantOps := []string{"clear", "clear", "clear", "resume", "resume"}
	if !slices.Equal(seenOps, wantOps) {
		t.Fatalf("seenOps = %v, erwartet %v", seenOps, wantOps)
	}
}

func TestStoreRedactsSecretsBeforeDiskPersistence(t *testing.T) {
	cfg, hooks, cmds, ui, _, _ := setupChatTestEnv(t)
	store := NewStore(cfg, hooks, cmds, ui)

	const (
		openAISecret    = "sk-proj-secret1234567890abcdef"
		anthropicSecret = "sk-ant-api03-supersecret987654"
		ghSecret        = "ghp_1234567890abcdef1234567890abcdef"
	)

	if err := store.Update("title", "Debug mit "+openAISecret); err != nil {
		t.Fatal(err)
	}
	if err := store.Update("custom_note", "api_key="+anthropicSecret); err != nil {
		t.Fatal(err)
	}
	if err := store.AddInput("nutze token=" + ghSecret); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendScrollback("out", "Authorization: Bearer "+anthropicSecret); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendMessage(
		llm.Message{
			Role:    "user",
			Content: "Mein Key ist " + openAISecret,
			Extras:  map[string]any{"note": "api_key=" + anthropicSecret},
		},
		llm.Message{
			Role: "assistant",
			ToolCalls: []llm.ToolCall{
				{
					ID:   "call_1",
					Type: "function",
					Function: llm.ToolCallFunction{
						Name:      "terminal",
						Arguments: `{"cmd":"echo ` + ghSecret + `"}`,
					},
				},
			},
		},
	); err != nil {
		t.Fatal(err)
	}

	dir := store.Dir()
	for _, fname := range []string{"meta.json", "messages.jsonl", "scrollback.jsonl", "inputs.json"} {
		raw, err := os.ReadFile(filepath.Join(dir, fname))
		if err != nil {
			t.Fatalf("ReadFile(%s) Fehler: %v", fname, err)
		}
		text := string(raw)
		for _, secret := range []string{openAISecret, anthropicSecret, ghSecret} {
			if strings.Contains(text, secret) {
				t.Fatalf("%s enthält unredigiertes Secret %q:\n%s", fname, secret, text)
			}
		}
		if !strings.Contains(text, "[REDACTED]") {
			t.Fatalf("%s enthält keinen [REDACTED]-Platzhalter:\n%s", fname, text)
		}
	}

	// Auch nach Restart dürfen keine Secrets auf Disk landen.
	if err := store.Restart([]llm.Message{
		{Role: "user", Content: "restart " + openAISecret},
	}); err != nil {
		t.Fatal(err)
	}
	restartedRaw, err := os.ReadFile(filepath.Join(dir, "messages.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(restartedRaw), openAISecret) || !strings.Contains(string(restartedRaw), "[REDACTED]") {
		t.Fatalf("Restart hat Secret nicht redigiert: %s", restartedRaw)
	}

	// Opt-out via chat.redact_secrets=false funktioniert explizit.
	if err := cfg.Save(map[string]any{"chat": map[string]any{"redact_secrets": false}}, false); err != nil {
		t.Fatal(err)
	}
	storeNoRedact := NewStore(cfg, hooks, cmds, ui)
	if err := storeNoRedact.AppendMessage(llm.Message{Role: "user", Content: openAISecret}); err != nil {
		t.Fatal(err)
	}
	rawOptOut, err := os.ReadFile(filepath.Join(storeNoRedact.Dir(), "messages.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawOptOut), openAISecret) {
		t.Fatalf("Opt-out chat.redact_secrets=false wurde nicht respektiert: %s", rawOptOut)
	}
}

func TestStoreApplyRetentionCleansOldChatsOnKernelStart(t *testing.T) {
	cfg, hooks, cmds, ui, _, _ := setupChatTestEnv(t)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	// Alten Chat (15 Tage alt) und frischen Chat (2 Tage alt) anlegen.
	oldStore := NewStore(cfg, hooks, cmds, ui)
	oldStore.Now = func() time.Time { return now.Add(-15 * 24 * time.Hour) }
	if err := oldStore.AppendMessage(llm.Message{Role: "user", Content: "alt"}); err != nil {
		t.Fatal(err)
	}
	oldDir := oldStore.Dir()
	oldTime := now.Add(-15 * 24 * time.Hour)
	for _, fn := range []string{"meta.json", "messages.jsonl", "scrollback.jsonl", "inputs.json"} {
		_ = os.Chtimes(filepath.Join(oldDir, fn), oldTime, oldTime)
	}
	_ = os.Chtimes(oldDir, oldTime, oldTime)

	recentStore := NewStore(cfg, hooks, cmds, ui)
	recentStore.Now = func() time.Time { return now.Add(-2 * 24 * time.Hour) }
	if err := recentStore.AppendMessage(llm.Message{Role: "user", Content: "frisch"}); err != nil {
		t.Fatal(err)
	}
	recentDir := recentStore.Dir()
	recentTime := now.Add(-2 * 24 * time.Hour)
	for _, fn := range []string{"meta.json", "messages.jsonl", "scrollback.jsonl", "inputs.json"} {
		_ = os.Chtimes(filepath.Join(recentDir, fn), recentTime, recentTime)
	}
	_ = os.Chtimes(recentDir, recentTime, recentTime)

	// Retention konfigurieren und über kernel.start auslösen.
	if err := cfg.Save(map[string]any{"chat": map[string]any{"retention_days": 7}}, false); err != nil {
		t.Fatal(err)
	}
	oldStore.End()
	recentStore.End()

	// Unterbrochene Löschung (.deleting-*) ebenfalls bereitstellen.
	deletingDir := filepath.Join(ChatsDir(), ".deleting-leftover")
	if err := os.MkdirAll(deletingDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deletingDir, "messages.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	activeStore := NewStore(cfg, hooks, cmds, ui)
	activeStore.Now = func() time.Time { return now }
	activeStore.Register(hooks, cmds)

	if _, err := hooks.InvokeContext(context.Background(), "kernel.start", nil); err != nil {
		t.Fatalf("kernel.start Hook Fehler: %v", err)
	}

	if _, err := os.Stat(oldDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Alter Chat (%s) hätte per Retention gelöscht werden müssen (stat err=%v)", oldDir, err)
	}
	if _, err := os.Stat(recentDir); err != nil {
		t.Fatalf("Frischer Chat (%s) darf nicht gelöscht werden (stat err=%v)", recentDir, err)
	}
	if _, err := os.Stat(deletingDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Verbliebenes .deleting-Verzeichnis (%s) hätte bereinigt werden müssen (stat err=%v)", deletingDir, err)
	}
}

func TestStoreCleanupContinuesOnPartialErrorAndWarnsOnStart(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root umgeht Verzeichnis-Schreibschutz")
	}
	cfg, hooks, cmds, ui, outBuf, _ := setupChatTestEnv(t)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	oldStore := NewStore(cfg, hooks, cmds, ui)
	oldStore.Now = func() time.Time { return now.Add(-15 * 24 * time.Hour) }
	if err := oldStore.AppendMessage(llm.Message{Role: "user", Content: "alt"}); err != nil {
		t.Fatal(err)
	}
	oldDir := oldStore.Dir()
	oldTime := now.Add(-15 * 24 * time.Hour)
	for _, fn := range []string{"meta.json", "messages.jsonl", "scrollback.jsonl", "inputs.json"} {
		_ = os.Chtimes(filepath.Join(oldDir, fn), oldTime, oldTime)
	}
	_ = os.Chtimes(oldDir, oldTime, oldTime)
	oldStore.End()

	// Nicht löschbares .deleting-Verzeichnis simulieren.
	stuckDir := filepath.Join(ChatsDir(), ".deleting-stuck")
	stuckSub := filepath.Join(stuckDir, "sub")
	if err := os.MkdirAll(stuckSub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stuckSub, "file"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stuckSub, 0o500); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stuckDir, 0o500); err != nil {
		_ = os.Chmod(stuckSub, 0o700)
		t.Fatal(err)
	}
	defer func() {
		_ = os.Chmod(stuckDir, 0o700)
		_ = os.Chmod(stuckSub, 0o700)
		_ = os.RemoveAll(stuckDir)
	}()

	if err := cfg.Save(map[string]any{"chat": map[string]any{"retention_days": 7}}, false); err != nil {
		t.Fatal(err)
	}
	activeStore := NewStore(cfg, hooks, cmds, ui)
	activeStore.Now = func() time.Time { return now }
	activeStore.Register(hooks, cmds)

	if _, err := hooks.InvokeContext(context.Background(), "kernel.start", nil); err != nil {
		t.Fatalf("kernel.start darf bei Retention-Teilfehler nicht fehlschlagen: %v", err)
	}
	if _, err := os.Stat(oldDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Alter Chat (%s) hätte trotz Teilfehler gelöscht werden müssen (stat err=%v)", oldDir, err)
	}
	if !strings.Contains(outBuf.String(), "Warnung: Chat-Retention fehlgeschlagen") {
		t.Fatalf("Erwartete Retention-Warnung im UI-Output, erhalten: %q", outBuf.String())
	}
}

func TestStoreCleanupSkipsMetadataLessUnlockedDir(t *testing.T) {
	cfg, hooks, cmds, ui, _, _ := setupChatTestEnv(t)
	active := NewStore(cfg, hooks, cmds, ui)
	defer active.End()

	emptyID := "20200101-000000-empty000"
	emptyDir := filepath.Join(ChatsDir(), emptyID)
	if err := os.MkdirAll(emptyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(emptyDir, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	deleted, err := active.Cleanup(0)
	if err != nil {
		t.Fatalf("Cleanup Fehler: %v", err)
	}
	if deleted != 0 {
		t.Fatalf("Cleanup gelöscht = %d, erwartet 0", deleted)
	}
	if _, statErr := os.Stat(emptyDir); statErr != nil {
		t.Fatalf("Metadaten-loses Verzeichnis darf nicht ohne Exklusivsperre gelöscht werden: %v", statErr)
	}
	if _, lockErr := os.Stat(filepath.Join(emptyDir, ".active.lock")); !errors.Is(lockErr, os.ErrNotExist) {
		t.Fatalf(".active.lock darf in metadaten-losem Verzeichnis nicht angelegt werden (err=%v)", lockErr)
	}
}

func TestRedrawMarksOutputAsMarkdownWhenMarkedEnabled(t *testing.T) {
	cfg, err := core.DefaultConfig()
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}

	t.Run("marked", func(t *testing.T) {
		var out bytes.Buffer
		ui := core.NewUI(nil, &out, &bytes.Buffer{}, func() bool { return true })
		ui.SetMarked(true)
		store := NewStore(cfg, core.NewHookRegistry(), core.NewCommandRegistry(), ui)
		if err := store.AppendScrollback("out", "**fett**\n"); err != nil {
			t.Fatalf("AppendScrollback: %v", err)
		}
		store.Redraw()
		got := out.String()
		want := "\x1b_md\x1b\\**fett**\n\x1b_\x1b\\"
		if !strings.Contains(got, want) {
			t.Fatalf("Redraw ohne Mark 'md': got %q, want substring %q", got, want)
		}
	})

	t.Run("unmarked", func(t *testing.T) {
		var out bytes.Buffer
		ui := core.NewUI(nil, &out, &bytes.Buffer{}, func() bool { return false })
		ui.SetMarked(false)
		store := NewStore(cfg, core.NewHookRegistry(), core.NewCommandRegistry(), ui)
		if err := store.AppendScrollback("out", "**fett**\n"); err != nil {
			t.Fatalf("AppendScrollback: %v", err)
		}
		store.Redraw()
		got := out.String()
		if strings.Contains(got, "\x1b_md\x1b\\") {
			t.Fatalf("Redraw mit SetMarked(false) darf kein APC-Mark emittieren: %q", got)
		}
		if !strings.Contains(got, "**fett**\n") {
			t.Fatalf("Redraw ohne Text: %q", got)
		}
	})
}

func NewIsolatedStore(cfg *core.Config, hooks *core.HookRegistry, cmds *core.CommandRegistry, ui *core.UI) (*Store, error) {
	s := NewStore(cfg, hooks, cmds, ui)
	if err := s.SetIsolated(true); err != nil {
		return nil, err
	}
	return s, nil
}
