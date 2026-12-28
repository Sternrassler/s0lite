package extensions

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func TestCwdSectionAndCommand(t *testing.T) {
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(origWd)
	})

	base := t.TempDir()
	if realBase, err := filepath.EvalSymlinks(base); err == nil {
		base = realBase
	}
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	startDir := filepath.Join(base, "start")
	nextDir := filepath.Join(base, "next")
	if err := os.MkdirAll(startDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(nextDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(startDir); err != nil {
		t.Fatal(err)
	}

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	cfg, err := core.NewConfigWithHooks(startDir, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	store := chat.NewStore(cfg, hooks, cmds, ui)
	ag := agent.NewAgent(store, nil, nil, hooks, cmds, cfg)

	cwdExt := NewCwdExtension(cfg, hooks, nil, store, ui)
	var reloadCalls atomic.Int32
	cwdExt.ReloadFunc = func(_ context.Context) error {
		reloadCalls.Add(1)
		return nil
	}
	testutil.InitPlugin(cwdExt.Plugin(), hooks, cmds)

	// Section "cwd" mit Order -1 und prompts/cwd.md prüfen.
	secs := ag.Sections(context.Background())
	if len(secs) != 1 || secs[0].Name != "cwd" || secs[0].Order != -1 {
		t.Fatalf("cwd Section unerwartet: %#v", secs)
	}
	if !strings.Contains(secs[0].Text, startDir) {
		t.Fatalf("cwd Section Text = %q, erwartet %q", secs[0].Text, startDir)
	}

	// /cwd ohne Argument gibt aktuelles Verzeichnis aus.
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/cwd"); err != nil || code != 0 {
		t.Fatalf("/cwd ohne Args Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(stdout.String(), startDir) {
		t.Fatalf("/cwd Ausgabe = %q, erwartet %q", stdout.String(), startDir)
	}

	// /cwd mit ungültigem Pfad schlägt fehl, ohne Chdir oder Reload.
	missingDir := filepath.Join(base, "missing")
	if code, err := cmds.Run(context.Background(), "/cwd "+missingDir); err == nil || code == 0 {
		t.Fatal("/cwd mit fehlendem Pfad hätte fehlschlagen müssen")
	}
	if reloadCalls.Load() != 0 {
		t.Fatalf("Bei Fehler darf kein Reload erfolgen: %d", reloadCalls.Load())
	}

	// /cwd mit gültigem Zielverzeichnis wechselt os.Chdir, Config, Chat-Meta und löst Reload aus.
	var reloadHookHit atomic.Bool
	hooks.After("cwd.reload", 0, func(c *core.Call) error {
		if len(c.Args) > 0 && c.Args[0] == nextDir {
			reloadHookHit.Store(true)
		}
		return nil
	})
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/cwd "+nextDir); err != nil || code != 0 {
		t.Fatalf("/cwd %s Fehler (%d, %v)", nextDir, code, err)
	}

	gotWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if gotWd != nextDir {
		t.Fatalf("os.Getwd() = %q, erwartet %q", gotWd, nextDir)
	}
	if cfg.Cwd != nextDir {
		t.Fatalf("cfg.Cwd = %q, erwartet %q", cfg.Cwd, nextDir)
	}
	if store.Cwd() != nextDir {
		t.Fatalf("store.Cwd() = %q, erwartet %q", store.Cwd(), nextDir)
	}
	if reloadCalls.Load() != 1 || !reloadHookHit.Load() {
		t.Fatalf("Reload wurde nicht ausgelöst: calls=%d hook=%v", reloadCalls.Load(), reloadHookHit.Load())
	}

	// Schlägt Reload nach os.Chdir fehl, werden Arbeitsverzeichnis, Config (inkl. lokaler Config)
	// und Store zurückgerollt, ohne cwd.reload fälschlich für das fehlgeschlagene Ziel auszulösen.
	if err := os.MkdirAll(core.Personal(nextDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(core.Personal(nextDir), "config.json"), []byte(`{"cwd_test":"from-next"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(core.Personal(startDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(core.Personal(startDir), "config.json"), []byte(`{"cwd_test":"from-start"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Reload(); err != nil {
		t.Fatal(err)
	}

	var failedHookTargets []string
	hooks.After("cwd.reload", 10, func(c *core.Call) error {
		if len(c.Args) > 0 {
			if p, ok := c.Args[0].(string); ok {
				failedHookTargets = append(failedHookTargets, p)
			}
		}
		return nil
	})
	cwdExt.ReloadFunc = func(_ context.Context) error {
		// Simuliert teilweise neu geladene Config des neuen Verzeichnisses vor dem Fehler.
		_ = cfg.Reload()
		return errors.New("reload fehlgeschlagen")
	}
	if code, err := cmds.Run(context.Background(), "/cwd "+startDir); err == nil || code == 0 {
		t.Fatal("/cwd hätte bei Reload-Fehler fehlschlagen müssen")
	}
	gotWdAfterFail, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if gotWdAfterFail != nextDir {
		t.Fatalf("os.Getwd() nach Rollback = %q, erwartet %q", gotWdAfterFail, nextDir)
	}
	if cfg.Cwd != nextDir {
		t.Fatalf("cfg.Cwd nach Rollback = %q, erwartet %q", cfg.Cwd, nextDir)
	}
	if store.Cwd() != nextDir {
		t.Fatalf("store.Cwd() nach Rollback = %q, erwartet %q", store.Cwd(), nextDir)
	}
	if val, ok := cfg.Get("cwd_test"); !ok || val != "from-next" {
		t.Fatalf("cfg nach Rollback = (%v, %v), erwartet lokale Config %q des alten Verzeichnisses", val, ok, "from-next")
	}
	if len(failedHookTargets) != 0 {
		t.Fatalf("cwd.reload durfte bei fehlgeschlagenem ReloadFunc nicht ausgelöst werden: %v", failedHookTargets)
	}

	// Schlägt ein cwd.reload-Hook fehl, werden Config und Listener wieder auf das alte Verzeichnis zurückgesetzt.
	cwdExt.ReloadFunc = func(_ context.Context) error {
		return cfg.Reload()
	}
	var failOnce atomic.Bool
	hooks.Before("cwd.reload", 0, func(c *core.Call) error {
		if len(c.Args) > 0 && c.Args[0] == startDir && failOnce.CompareAndSwap(false, true) {
			return errors.New("hook abgelehnt")
		}
		return nil
	})
	if code, err := cmds.Run(context.Background(), "/cwd "+startDir); err == nil || code == 0 {
		t.Fatal("/cwd hätte bei fehlgeschlagenem cwd.reload-Hook fehlschlagen müssen")
	}
	if val, ok := cfg.Get("cwd_test"); !ok || val != "from-next" {
		t.Fatalf("cfg nach Hook-Rollback = (%v, %v), erwartet %q", val, ok, "from-next")
	}
	if len(failedHookTargets) == 0 || failedHookTargets[len(failedHookTargets)-1] != nextDir {
		t.Fatalf("cwd.reload-Rollback hat Listener nicht mit altem Pfad %q benachrichtigt: %v", nextDir, failedHookTargets)
	}
}
