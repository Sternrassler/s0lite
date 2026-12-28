package extensions

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func TestCommandsHelpInitCleanupReloadAndExit(t *testing.T) {
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(origWd)
	})

	base := t.TempDir()
	userHome := filepath.Join(base, "user")
	s0Home := filepath.Join(base, "s0home")
	projDir := filepath.Join(base, "proj")
	if err := os.MkdirAll(userHome, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", userHome)
	t.Setenv("S0LITE_HOME", s0Home)

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	cfg, err := core.NewConfigWithHooks(projDir, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	cfg.StartedEnv = map[string]string{
		"PATH": "/usr/bin",
		"FOO":  "bar",
	}

	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	store := chat.NewStore(cfg, hooks, cmds, ui)
	store.Register(hooks, cmds)
	ag := agent.NewAgent(store, nil, nil, hooks, cmds, cfg)
	ag.Register(hooks, cmds)

	cmdsExt := NewCommandsExtension(cfg, hooks, cmds, nil, store, ag, ui)
	testutil.InitPlugin(cmdsExt.Plugin(), hooks, cmds)

	// 1. /help und Alias /? zeigen Launch-Optionen + alphabetisch sortierte Commands inkl. Aliase und Optionen.
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/?"); err != nil || code != 0 {
		t.Fatalf("/? Fehler (%d, %v)", code, err)
	}
	helpOut := stdout.String()
	for _, want := range []string{"Startoptionen:", "Befehle:", "--isolated", "--max-steps=<n>", "resume <id>", "cleanup", "unwiderruflich", "exit", "quit", "help", "init", "shared", "reload", "restart"} {
		if !strings.Contains(helpOut, want) {
			t.Fatalf("/? Hilfe fehlt %q:\n%s", want, helpOut)
		}
	}
	idxCleanup := strings.Index(helpOut, "  cleanup")
	idxExit := strings.Index(helpOut, "  exit")
	idxHelp := strings.Index(helpOut, "  help")
	idxInit := strings.Index(helpOut, "  init")
	idxReload := strings.Index(helpOut, "  reload")
	if !(idxCleanup < idxExit && idxExit < idxHelp && idxHelp < idxInit && idxInit < idxReload) {
		t.Fatalf("Commands nicht alphabetisch sortiert:\n%s", helpOut)
	}

	// 2. /init ohne Argumente legt extensions/ und skills/ im persönlichen Root an.
	if code, err := cmds.Run(context.Background(), "/init"); err != nil || code != 0 {
		t.Fatalf("/init Fehler (%d, %v)", code, err)
	}
	personalRoot := core.Personal(projDir)
	for _, sub := range []string{"extensions", "skills"} {
		if info, err := os.Stat(filepath.Join(personalRoot, sub)); err != nil || !info.IsDir() {
			t.Fatalf("%s im persönlichen Root fehlt: %v", sub, err)
		}
	}

	// 3. /init shared im Projektordner legt .s0lite/{extensions,skills} an und setzt Trust.
	if code, err := cmds.Run(context.Background(), "/init shared"); err != nil || code != 0 {
		t.Fatalf("/init shared Fehler (%d, %v)", code, err)
	}
	for _, sub := range []string{"extensions", "skills"} {
		if info, err := os.Stat(filepath.Join(projDir, ".s0lite", sub)); err != nil || !info.IsDir() {
			t.Fatalf("%s in .s0lite/ fehlt: %v", sub, err)
		}
	}
	trusted, err := core.Trust(projDir)
	if err != nil || trusted == nil || !*trusted {
		t.Fatalf("Trust nach /init shared = (%v, %v), erwartet true", trusted, err)
	}

	// 4. /init shared im Home-Verzeichnis wird verweigert.
	cfg.Cwd = userHome
	if code, err := cmds.Run(context.Background(), "/init shared"); err == nil || code == 0 {
		t.Fatal("/init shared im Home-Verzeichnis hätte verweigert werden müssen")
	}
	cfg.Cwd = projDir

	// 5. /cleanup [<days>] ruft commands.cleanup(days) auf (Default 7).
	var gotDays []int
	hooks.After("commands.cleanup", 10, func(c *core.Call) error {
		if len(c.Args) > 0 {
			if d, ok := c.Args[0].(int); ok {
				gotDays = append(gotDays, d)
			}
		}
		return nil
	})
	if code, err := cmds.Run(context.Background(), "/cleanup"); err != nil || code != 0 {
		t.Fatalf("/cleanup Fehler (%d, %v)", code, err)
	}
	if code, err := cmds.Run(context.Background(), "/cleanup 14"); err != nil || code != 0 {
		t.Fatalf("/cleanup 14 Fehler (%d, %v)", code, err)
	}
	if !slices.Equal(gotDays, []int{7, 14}) {
		t.Fatalf("commands.cleanup Tage = %v, erwartet [7, 14]", gotDays)
	}

	// 6. /reload (Alias /restart) ohne destruktives Exec: prüft Args, StartedEnv und agent.note bei aktivem Turn.
	if err := store.AppendMessage(llm.Message{Role: "user", Content: "aktiv"}); err != nil {
		t.Fatal(err)
	}

	var execExe string
	var execArgs []string
	var execEnv []string
	cmdsExt.ExecutableFunc = func() (string, error) {
		return "/usr/local/bin/s0lite", nil
	}
	cmdsExt.ExecFunc = func(argv0 string, argv []string, envv []string) error {
		execExe = argv0
		execArgs = append([]string(nil), argv...)
		execEnv = append([]string(nil), envv...)
		return nil
	}

	// Inaktiver Turn -> resume <id>
	if code, err := cmds.Run(context.Background(), "/restart"); err != nil || code != 0 {
		t.Fatalf("/restart Fehler (%d, %v)", code, err)
	}
	if execExe != "/usr/local/bin/s0lite" {
		t.Fatalf("Exec Exe = %q", execExe)
	}
	if !slices.Equal(execArgs, []string{"/usr/local/bin/s0lite", "resume", store.ID()}) {
		t.Fatalf("Exec Args (idle) = %v", execArgs)
	}
	if !slices.Equal(execEnv, []string{"FOO=bar", "PATH=/usr/bin"}) {
		t.Fatalf("Exec Env = %v", execEnv)
	}

	// Aktiver Turn -> resume <id> continue reloaded + agent.note.
	var noteCalled atomic.Bool
	hooks.After("agent.note", 0, func(c *core.Call) error {
		if len(c.Args) > 0 && c.Args[0] == "reload" {
			noteCalled.Store(true)
		}
		return nil
	})
	cmdsExt.IsTurnActive = func() bool { return true }
	if code, err := cmds.Run(context.Background(), "/reload"); err != nil || code != 0 {
		t.Fatalf("/reload (aktiver Turn) Fehler (%d, %v)", code, err)
	}
	if !noteCalled.Load() {
		t.Fatal("agent.note wurde bei /reload während aktivem Turn nicht aufgerufen")
	}
	if !slices.Equal(execArgs, []string{"/usr/local/bin/s0lite", "resume", store.ID(), "continue", "reloaded"}) {
		t.Fatalf("Exec Args (active turn) = %v", execArgs)
	}

	// 7. /exit (Alias /quit) löst commands.shutdown(false) und ExitFunc aus.
	var shutdownArg any
	var exited atomic.Bool
	hooks.After("commands.shutdown", 0, func(c *core.Call) error {
		if len(c.Args) > 0 {
			shutdownArg = c.Args[0]
		}
		return nil
	})
	cmdsExt.ExitFunc = func() { exited.Store(true) }

	if code, err := cmds.Run(context.Background(), "/quit"); err != nil || code != 0 {
		t.Fatalf("/quit Fehler (%d, %v)", code, err)
	}
	if shutdownArg != false || !exited.Load() {
		t.Fatalf("shutdownArg=%v exited=%v, erwartet false und true", shutdownArg, exited.Load())
	}

	// 8. Fehlgeschlagenes /reload stellt den Chat-Lebenszyklus über Store.Reopen inkl. chat.start wieder her.
	store.Reopen()
	var endAfterReopen atomic.Int32
	var startAfterReopen atomic.Int32
	hooks.After("chat.end", 0, func(_ *core.Call) error {
		endAfterReopen.Add(1)
		return nil
	})
	hooks.After("chat.start", 0, func(_ *core.Call) error {
		startAfterReopen.Add(1)
		return nil
	})
	cmdsExt.IsTurnActive = func() bool { return false }
	cmdsExt.ExecFunc = func(_ string, _ []string, _ []string) error {
		return errors.New("exec verweigert")
	}
	code, err := cmds.Run(context.Background(), "/reload")
	if err == nil || code == 0 {
		t.Fatal("fehlgeschlagenes /reload hätte einen Fehler liefern müssen")
	}
	if !strings.Contains(err.Error(), "Sitzung wurde wiederhergestellt") || strings.Contains(err.Error(), "chat.start") {
		t.Fatalf("unerwartete /reload-Fehlermeldung: %v", err)
	}
	if endAfterReopen.Load() != 1 {
		t.Fatalf("chat.end Aufrufe vor fehlgeschlagenem Exec = %d, erwartet 1", endAfterReopen.Load())
	}
	if startAfterReopen.Load() != 1 {
		t.Fatalf("chat.start Aufrufe nach fehlgeschlagenem /reload = %d, erwartet 1", startAfterReopen.Load())
	}
	store.End()
	if endAfterReopen.Load() != 2 {
		t.Fatalf("Nach Reopen muss ein weiteres Store.End() erneut chat.end auslösen (bekam %d)", endAfterReopen.Load())
	}
}
