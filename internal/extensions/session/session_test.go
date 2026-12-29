package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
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
	"github.com/Sternrassler/s0lite/internal/extensions/tui"
	"github.com/Sternrassler/s0lite/internal/llm"
)

func TestSessionSocketPathSecurityAndPermissions(t *testing.T) {
	base := t.TempDir()
	s0Home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", s0Home)
	t.Setenv("S0LITE_SESSION", "")
	t.Setenv("S0LITE", "")

	// 1. Socket-Pfad entspricht /tmp/s0lite-<euid>-<sha256(resolvedHome)[:12]>/<id>.sock.
	resolved, err := filepath.EvalSymlinks(filepath.Dir(s0Home))
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	resolved = filepath.Join(resolved, filepath.Base(s0Home))
	sum := sha256.Sum256([]byte(resolved))
	wantDir := filepath.Join("/tmp", fmt.Sprintf("s0lite-%d-%s", os.Geteuid(), hex.EncodeToString(sum[:])[:12]))
	if got := core.SessionSocketDir(); got != wantDir {
		t.Fatalf("core.SessionSocketDir() = %q, erwartet %q", got, wantDir)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(wantDir)
	})

	// 2. Ungültige Chat-IDs werden strikt abgelehnt.
	for _, badID := range []string{"", ".", "..", "../evil", "a/b", "a\\b", "a:b", "bad id", "bad\x00id", strings.Repeat("a", 65)} {
		if _, err := core.SessionSocketPath(badID); err == nil {
			t.Fatalf("core.SessionSocketPath(%q) hätte fehlschlagen müssen", badID)
		}
		sess := NewSessionExtension(nil, core.NewHookRegistry(), core.NewCommandRegistry(), nil, nil, nil, nil)
		if err := sess.Claim(badID); err == nil {
			t.Fatalf("Claim(%q) hätte fehlschlagen müssen", badID)
		}
		if code, err := ForwardSessionCommand(context.Background(), badID, []string{"/version"}, nil); err == nil || code == 0 {
			t.Fatalf("ForwardSessionCommand(%q) hätte fehlschlagen müssen", badID)
		}
	}

	// 3. Ordner Mode 0700, Socket Mode 0600, Environment S0LITE_SESSION & S0LITE gesetzt und bei Close aufgeräumt.
	sess := NewSessionExtension(nil, core.NewHookRegistry(), core.NewCommandRegistry(), nil, nil, nil, nil)
	if err := sess.Claim("chatsec01"); err != nil {
		t.Fatalf("Claim(chatsec01) Fehler: %v", err)
	}

	dirInfo, err := os.Lstat(wantDir)
	if err != nil {
		t.Fatalf("Lstat Socket-Ordner: %v", err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("Socket-Ordner Mode = %04o, erwartet 0700", dirInfo.Mode().Perm())
	}
	sockPath := filepath.Join(wantDir, "chatsec01.sock")
	sockInfo, err := os.Lstat(sockPath)
	if err != nil {
		t.Fatalf("Lstat Socket-Datei: %v", err)
	}
	if sockInfo.Mode().Perm() != 0o600 {
		t.Fatalf("Socket-Datei Mode = %04o, erwartet 0600", sockInfo.Mode().Perm())
	}
	if got := os.Getenv("S0LITE_SESSION"); got != "chatsec01" {
		t.Fatalf("S0LITE_SESSION = %q, erwartet \"chatsec01\"", got)
	}
	if got := os.Getenv("S0LITE"); got == "" {
		t.Fatal("S0LITE Environment wurde nicht gesetzt")
	}

	// Zu offene Socket-Rechte (0644) werden beim Connect fail-closed abgelehnt.
	if err := os.Chmod(sockPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ForwardSessionCommand(context.Background(), "chatsec01", []string{"/version"}, nil); err == nil {
		t.Fatal("ForwardSessionCommand hätte 0644-Socket ablehnen müssen")
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		t.Fatal(err)
	}

	sess.Close()
	if _, err := os.Lstat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("Close() hat Socket nicht entfernt: %v", err)
	}
	if got := os.Getenv("S0LITE_SESSION"); got != "" {
		t.Fatalf("Close() hat S0LITE_SESSION nicht zurückgesetzt: %q", got)
	}

	// 4. Symlink an Socket-Position wird bei Claim/Connect/Scan fail-closed abgelehnt und nicht gelöscht.
	victim := filepath.Join(base, "victim.txt")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkSock := filepath.Join(wantDir, "symlink01.sock")
	if err := os.Symlink(victim, symlinkSock); err != nil {
		t.Fatal(err)
	}
	if err := sess.Claim("symlink01"); err == nil {
		t.Fatal("Claim hätte Symlink-Socket ablehnen müssen")
	}
	if _, err := ForwardSessionCommand(context.Background(), "symlink01", []string{"/version"}, nil); err == nil {
		t.Fatal("ForwardSessionCommand hätte Symlink-Socket ablehnen müssen")
	}
	if _, err := os.Lstat(symlinkSock); err != nil {
		t.Fatalf("Symlink durfte nicht still entfernt werden: %v", err)
	}
	_ = os.Remove(symlinkSock)

	// 5. Zu offener Socket-Ordner (0755) wird fail-closed abgelehnt.
	if err := os.Chmod(wantDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := sess.Claim("chatsec02"); err == nil {
		t.Fatal("Claim hätte 0755-Ordner ablehnen müssen")
	}
	if _, err := sess.ActiveSessions(); err == nil {
		t.Fatal("ActiveSessions hätte 0755-Ordner ablehnen müssen")
	}
	_ = os.Chmod(wantDir, 0o700)

	// 6. Symlink als Socket-Ordner wird fail-closed abgelehnt.
	realTarget := filepath.Join(base, "realdir")
	if err := os.MkdirAll(realTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.RemoveAll(wantDir)
	if err := os.Symlink(realTarget, wantDir); err != nil {
		t.Fatal(err)
	}
	if err := sess.Claim("chatsec03"); err == nil {
		t.Fatal("Claim hätte Symlink-Socket-Ordner ablehnen müssen")
	}
	_ = os.Remove(wantDir)
}

func TestSessionJSONLineIPCReceiveHookAskingFalseAndLocalFalse(t *testing.T) {
	base := t.TempDir()
	s0Home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", s0Home)
	t.Setenv("S0LITE_SESSION", "")
	t.Setenv("NO_COLOR", "1")

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return true })
	ui.IsStdinTTY = func() bool { return true }
	ui.Hooks = hooks

	inp := tui.NewInputExtension(nil, hooks, cmds, nil, nil, ui)
	inp.RegisterHooks(hooks)

	sess := NewSessionExtension(nil, hooks, cmds, nil, nil, inp, ui)
	sess.Register(hooks, cmds)
	t.Cleanup(func() {
		sess.Close()
		_ = os.RemoveAll(core.SessionSocketDir())
	})

	var sawLocal, sawAskingDirect, sawAskingHook bool
	cmds.Register(core.Command{
		Name:        "probe",
		Description: "Prüft Remote-Kontext",
		Run: func(ctx context.Context, args string) (int, error) {
			sawLocal = sess.Local()
			sawAskingDirect = inp.Asking()
			sawAskingHook = core.Asking(ctx, hooks, ui)
			rawArgs, _ := core.CommandArgsFromContext(ctx)
			ui.Write("remote-out:"+strings.Join(rawArgs, "|")+"\n", core.WriteOptions{})
			return 0, nil
		},
	})
	cmds.Register(core.Command{
		Name:        "failcmd",
		Description: "Schlägt fehl",
		Run: func(_ context.Context, _ string) (int, error) {
			return 42, fmt.Errorf("boom")
		},
	})

	// Erweiterungs-Hook "session.receive" (z. B. für ACP in #13) kann eigene Typen abfangen.
	var receiveHookCalls atomic.Int32
	hooks.Before("session.receive", 0, func(c *core.Call) error {
		receiveHookCalls.Add(1)
		if len(c.Args) > 0 {
			if msg, ok := c.Args[0].(map[string]any); ok && msg["type"] == "acp.ping" {
				c.SetResult(sessionResponse{OK: true, Output: "pong", Code: 0})
			}
		}
		return nil
	})

	if err := sess.Claim("ipcchat01"); err != nil {
		t.Fatalf("Claim Fehler: %v", err)
	}
	if !sess.Local() || !inp.Asking() {
		t.Fatal("Vor IPC müssen Local() und Asking() true sein")
	}

	// 1. Standard Command-Weiterleitung liefert Output + Exit-Code mit !Local() und !Asking().
	var clientOut, clientErr bytes.Buffer
	clientUI := core.NewUI(strings.NewReader(""), &clientOut, &clientErr, func() bool { return false })
	code, err := ForwardSessionCommand(context.Background(), "ipcchat01", []string{"probe", "a b", "c"}, clientUI)
	if err != nil || code != 0 {
		t.Fatalf("Forward(probe) = (%d, %v)", code, err)
	}
	if clientOut.String() != "remote-out:a b|c\n" {
		t.Fatalf("Forward Output = %q, erwartet %q", clientOut.String(), "remote-out:a b|c\n")
	}
	if sawLocal {
		t.Fatal("session.Local() war während IPC-Command true, erwartet false")
	}
	if sawAskingDirect || sawAskingHook {
		t.Fatalf("input.Asking() war während IPC-Command nicht false (direct=%v hook=%v)", sawAskingDirect, sawAskingHook)
	}
	if !sess.Local() || !inp.Asking() {
		t.Fatal("Nach IPC müssen Local() und Asking() wieder true sein")
	}

	// 2. Fehler-Command liefert Exit-Code und Fehlermeldung zurück.
	code, err = ForwardSessionCommand(context.Background(), "ipcchat01", []string{"failcmd"}, clientUI)
	if err == nil || code != 42 || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("Forward(failcmd) = (%d, %v), erwartet (42, boom)", code, err)
	}

	// 3. Benutzerdefinierter Nachrichtentyp über Hook "session.receive".
	conn, err := net.DialTimeout("unix", sess.SocketPath(), time.Second)
	if err != nil {
		t.Fatalf("Dial für acp.ping Fehler: %v", err)
	}
	_, _ = conn.Write([]byte(`{"type":"acp.ping"}` + "\n"))
	line, err := readLimitedLine(conn)
	_ = conn.Close()
	if err != nil {
		t.Fatalf("Antwort lesen fehlgeschlagen: %v", err)
	}
	var resp sessionResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		t.Fatalf("JSON-Antwort ungültig: %v", err)
	}
	if !resp.OK || resp.Output != "pong" || resp.Code != 0 {
		t.Fatalf("acp.ping Antwort = %#v, erwartet OK/pong/0", resp)
	}
	if receiveHookCalls.Load() < 3 {
		t.Fatalf("session.receive Hook-Aufrufe = %d, erwartet >= 3", receiveHookCalls.Load())
	}

	// 4. Übergroße JSON-Line wird vom Server abgelehnt.
	conn2, err := net.DialTimeout("unix", sess.SocketPath(), time.Second)
	if err != nil {
		t.Fatalf("Dial für Größenlimit Fehler: %v", err)
	}
	oversize := bytes.Repeat([]byte("a"), MaxIPCMessageBytes+64)
	oversize = append(oversize, '\n')
	_, _ = conn2.Write(oversize)
	errLine, readErr := readLimitedLine(conn2)
	_ = conn2.Close()
	if readErr != nil {
		t.Fatalf("Fehlerantwort bei Übergröße nicht erhalten: %v", readErr)
	}
	var overResp sessionResponse
	if err := json.Unmarshal(errLine, &overResp); err != nil || overResp.OK || overResp.Code == 0 {
		t.Fatalf("Übergröße hätte Fehlerantwort liefern müssen, bekam %q (%v)", string(errLine), err)
	}
}

func TestSessionConcurrentResumeClaimStaleCleanupAndChatOldProtection(t *testing.T) {
	base := t.TempDir()
	s0Home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", s0Home)
	t.Setenv("S0LITE_SESSION", "")
	t.Setenv("S0LITE", "")
	t.Setenv("NO_COLOR", "1")
	t.Cleanup(func() {
		_ = os.RemoveAll(core.SessionSocketDir())
	})

	// Ziel-Chat auf Disk persistieren.
	seedHooks := core.NewHookRegistry()
	seedCmds := core.NewCommandRegistry()
	seedCfg, err := core.NewConfigWithHooks(base, "", seedHooks)
	if err != nil {
		t.Fatal(err)
	}
	seedStore := chat.NewStore(seedCfg, seedHooks, seedCmds, nil)
	if err := seedStore.AppendMessage(llm.Message{Role: "user", Content: "gespeicherter-chat"}); err != nil {
		t.Fatal(err)
	}
	targetID := seedStore.ID()

	// Verwaisten Socket für targetID anlegen (Bind + Close ohne Unlink).
	sockDir := core.SessionSocketDir()
	if err := ensureSafeSocketDir(sockDir); err != nil {
		t.Fatal(err)
	}
	staleTargetSock := filepath.Join(sockDir, targetID+".sock")
	staleLn, err := net.Listen("unix", staleTargetSock)
	if err != nil {
		t.Fatal(err)
	}
	if ul, ok := staleLn.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	if err := os.Chmod(staleTargetSock, 0o600); err != nil {
		t.Fatal(err)
	}
	_ = staleLn.Close()

	// 1. Parallele Resume-Aufrufe in 6 Goroutines: genau EINE gewinnt, alle anderen scheitern
	// ohne ihren bestehenden Store-Zustand zu zerstören.
	const workers = 6
	type workerRes struct {
		store  *chat.Store
		sess   *SessionExtension
		origID string
		err    error
	}
	results := make([]workerRes, workers)
	startGate := make(chan struct{})
	var wg sync.WaitGroup

	for i := range workers {
		h := core.NewHookRegistry()
		c := core.NewCommandRegistry()
		cfg, err := core.NewConfigWithHooks(base, "", h)
		if err != nil {
			t.Fatal(err)
		}
		st := chat.NewStore(cfg, h, c, nil)
		if err := st.AppendMessage(llm.Message{Role: "user", Content: fmt.Sprintf("eigen-%d", i)}); err != nil {
			t.Fatal(err)
		}
		se := NewSessionExtension(cfg, h, c, nil, st, nil, nil)
		se.Register(h, c)
		if err := se.Claim(st.ID()); err != nil {
			t.Fatalf("initial Claim worker %d: %v", i, err)
		}
		results[i] = workerRes{store: st, sess: se, origID: st.ID()}
	}
	t.Cleanup(func() {
		for _, r := range results {
			if r.store != nil {
				r.store.End()
			}
			if r.sess != nil {
				r.sess.Close()
			}
		}
	})

	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startGate
			results[idx].err = results[idx].store.Resume(context.Background(), targetID)
		}(i)
	}
	close(startGate)
	wg.Wait()

	winners := 0
	var winnerIdx int
	for i, r := range results {
		if r.err == nil {
			winners++
			winnerIdx = i
			if r.store.ID() != targetID {
				t.Fatalf("Gewinner %d hat ID %q, erwartet %q", i, r.store.ID(), targetID)
			}
		} else {
			if r.store.ID() != r.origID {
				t.Fatalf("Verlierer %d verlor Store-ID: bekam %q, erwartet %q", i, r.store.ID(), r.origID)
			}
			msgs := r.store.Messages()
			if len(msgs) != 1 || msgs[0].Text() != fmt.Sprintf("eigen-%d", i) {
				t.Fatalf("Verlierer %d Store-Zustand wurde verändert: %#v", i, msgs)
			}
		}
	}
	if winners != 1 {
		t.Fatalf("parallele Resume-Gewinner = %d, erwartet exakt 1", winners)
	}

	// 2. Zusätzlichen verwaisten Socket anlegen -> /sessions listet nur aktive Sessions und räumt Stale-Socket auf.
	staleOrphan := filepath.Join(sockDir, "orphan0001.sock")
	orphanLn, err := net.Listen("unix", staleOrphan)
	if err != nil {
		t.Fatal(err)
	}
	if ul, ok := orphanLn.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	if err := os.Chmod(staleOrphan, 0o600); err != nil {
		t.Fatal(err)
	}
	_ = orphanLn.Close()

	var sessOut bytes.Buffer
	listUI := core.NewUI(strings.NewReader(""), &sessOut, &sessOut, func() bool { return false })
	listCmds := core.NewCommandRegistry()
	listHooks := core.NewHookRegistry()
	lister := NewSessionExtension(nil, listHooks, listCmds, nil, nil, nil, listUI)
	lister.Register(listHooks, listCmds)

	if code, err := listCmds.Run(context.Background(), "/sessions"); err != nil || code != 0 {
		t.Fatalf("/sessions Fehler (%d, %v)", code, err)
	}
	listed := strings.Fields(sessOut.String())
	if !slices.Contains(listed, targetID) {
		t.Fatalf("/sessions fehlt aktive Session %q: %v", targetID, listed)
	}
	if slices.Contains(listed, "orphan0001") {
		t.Fatalf("/sessions darf verwaiste Session nicht listen: %v", listed)
	}
	if _, err := os.Lstat(staleOrphan); !os.IsNotExist(err) {
		t.Fatalf("/sessions hat verwaisten Socket nicht entfernt: %v", err)
	}

	// 3. Cleanup-Schutz über chat.old: alter laufender Chat (targetID) bleibt erhalten, alter inaktiver Chat wird gelöscht.
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-30 * 24 * time.Hour)

	inactiveStore := chat.NewStore(seedCfg, core.NewHookRegistry(), core.NewCommandRegistry(), nil)
	inactiveStore.Now = func() time.Time { return now }
	if err := inactiveStore.AppendMessage(llm.Message{Role: "user", Content: "inaktiv-alt"}); err != nil {
		t.Fatal(err)
	}
	inactiveDir := inactiveStore.Dir()
	activeDir := results[winnerIdx].store.Dir()

	for _, dir := range []string{activeDir, inactiveDir} {
		for _, f := range []string{"meta.json", "messages.jsonl", "scrollback.jsonl", "inputs.json"} {
			p := filepath.Join(dir, f)
			if _, err := os.Stat(p); err == nil {
				_ = os.Chtimes(p, oldTime, oldTime)
			}
		}
		_ = os.Chtimes(dir, oldTime, oldTime)
	}

	cleanHooks := core.NewHookRegistry()
	cleanCmds := core.NewCommandRegistry()
	cleanCfg, err := core.NewConfigWithHooks(base, "", cleanHooks)
	if err != nil {
		t.Fatal(err)
	}
	cleanStore := chat.NewStore(cleanCfg, cleanHooks, cleanCmds, nil)
	cleanStore.Now = func() time.Time { return now }
	cleanSess := NewSessionExtension(cleanCfg, cleanHooks, cleanCmds, nil, cleanStore, nil, nil)
	cleanSess.Register(cleanHooks, cleanCmds)

	inactiveStore.End()
	deleted, err := cleanStore.Cleanup(7)
	if err != nil {
		t.Fatalf("Cleanup Fehler: %v", err)
	}
	if deleted < 1 {
		t.Fatalf("Cleanup hätte mindestens den inaktiven Chat löschen müssen (deleted=%d)", deleted)
	}
	if _, err := os.Stat(activeDir); err != nil {
		t.Fatalf("Laufende Session %s wurde trotz chat.old-Schutz gelöscht: %v", targetID, err)
	}
	if _, err := os.Stat(inactiveDir); !os.IsNotExist(err) {
		t.Fatalf("Inaktiver alter Chat %s hätte gelöscht werden müssen: %v", inactiveStore.ID(), err)
	}
}

func TestSessionBeforeKernelRunHandlesMaxStepsLaunchOption(t *testing.T) {
	base := t.TempDir()
	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	cfg, err := core.NewConfigWithHooks(base, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	store := chat.NewStore(cfg, hooks, cmds, nil)
	sess := NewSessionExtension(cfg, hooks, cmds, nil, store, nil, nil)
	t.Setenv("S0LITE_SESSION", "")

	t.Run("strips valid leading --max-steps=<n>", func(t *testing.T) {
		call := &core.Call{
			Context: context.Background(),
			Args:    []any{[]string{"--max-steps=50", "hello"}},
		}
		if err := sess.onBeforeKernelRun(call); err != nil {
			t.Fatalf("unerwarteter Fehler: %v", err)
		}
		got, _ := call.Args[0].([]string)
		if !slices.Equal(got, []string{"hello"}) {
			t.Fatalf("rest = %v, erwartet [hello]", got)
		}
	})

	t.Run("rejects bare --max-steps", func(t *testing.T) {
		call := &core.Call{
			Context: context.Background(),
			Args:    []any{[]string{"--max-steps", "50"}},
		}
		err := sess.onBeforeKernelRun(call)
		if err == nil || !strings.Contains(err.Error(), "--max-steps=<n>") {
			t.Fatalf("erwartet Format-Fehler, bekam %v", err)
		}
	})

	t.Run("rejects non-integer --max-steps", func(t *testing.T) {
		call := &core.Call{
			Context: context.Background(),
			Args:    []any{[]string{"--max-steps=abc"}},
		}
		err := sess.onBeforeKernelRun(call)
		if err == nil || !strings.Contains(err.Error(), "ganze Zahl") {
			t.Fatalf("erwartet Integer-Fehler, bekam %v", err)
		}
	})

	t.Run("rejects trailing --max-steps", func(t *testing.T) {
		call := &core.Call{
			Context: context.Background(),
			Args:    []any{[]string{"hello", "--max-steps=10"}},
		}
		err := sess.onBeforeKernelRun(call)
		if err == nil || !strings.Contains(err.Error(), "muss vor Befehlen angegeben werden") {
			t.Fatalf("erwartet Reihenfolge-Fehler, bekam %v", err)
		}
	})

	t.Run("rejects combination with --session=<id>", func(t *testing.T) {
		call := &core.Call{
			Context: context.Background(),
			Args:    []any{[]string{"--max-steps=10", "--session=abc", "hello"}},
		}
		err := sess.onBeforeKernelRun(call)
		if err == nil || !strings.Contains(err.Error(), "nicht kombiniert werden") {
			t.Fatalf("erwartet Kombinations-Fehler, bekam %v", err)
		}
	})
}

// SocketPath liefert den Pfad des aktuell gebundenen Session-Sockets.
func (s *SessionExtension) SocketPath() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sockPath
}
