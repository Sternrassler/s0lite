package extensions

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

func TestTrustBeforeRunNonInteractiveWarnsWithoutImplicitTrust(t *testing.T) {
	base := t.TempDir()
	userHome := filepath.Join(base, "user")
	s0Home := filepath.Join(base, "s0home")
	proj := filepath.Join(base, "proj")
	if err := os.MkdirAll(filepath.Join(proj, ".s0lite"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, ".s0lite", "config.json"), []byte(`{"untrusted_secret":"blocked"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", userHome)
	t.Setenv("S0LITE_HOME", s0Home)

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })

	cfg, err := core.NewConfigWithHooks(proj, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	kernel := core.NewKernel(cfg, hooks, cmds, plugins, ui)

	trustExt := NewTrustExtension(cfg, hooks, cmds, kernel, nil, nil, ui)
	trustExt.CommandPathFunc = func() string { return "s0" }
	trustExt.Register(hooks, cmds)

	code, err := kernel.Run(context.Background(), []string{"--version"})
	if err != nil || code != 0 {
		t.Fatalf("kernel.Run(--version) = (%d, %v), stderr=%q", code, err, stderr.String())
	}

	warn := stderr.String()
	if !strings.Contains(warn, "▲") || !strings.Contains(warn, proj) || !strings.Contains(warn, "s0 trust") {
		t.Fatalf("Stderr-Warnung unerwartet: %q", warn)
	}

	status, err := core.Trust(proj)
	if err != nil || status != nil {
		t.Fatalf("Nicht-interaktiver Start darf Trust nicht setzen: (%v, %v)", status, err)
	}
	if _, exists := kernel.Config.Get("untrusted_secret"); exists {
		t.Fatal("Unvertraute Projekt-Config darf nicht geladen werden")
	}
}

func TestTrustBeforeRunAllowsTrustCommandAndInteractiveChoice(t *testing.T) {
	base := t.TempDir()
	userHome := filepath.Join(base, "user")
	s0Home := filepath.Join(base, "s0home")
	proj := filepath.Join(base, "proj")
	if err := os.MkdirAll(filepath.Join(proj, ".s0lite"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", userHome)
	t.Setenv("S0LITE_HOME", s0Home)

	// 1. Befehl "trust" selbst wird nicht vom Before-Hook blockiert (auch im TTY-Modus).
	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return true })
	cfg, err := core.NewConfigWithHooks(proj, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	kernel := core.NewKernel(cfg, hooks, cmds, plugins, ui)
	trustExt := NewTrustExtension(cfg, hooks, cmds, kernel, nil, nil, ui)
	chooseCalled := false
	trustExt.ChooseFunc = func(_ context.Context, _ []string) (string, error) {
		chooseCalled = true
		return "skip", nil
	}
	trustExt.Register(hooks, cmds)

	code, err := kernel.Run(context.Background(), []string{"trust"})
	if err != nil || code != 0 {
		t.Fatalf("kernel.Run(trust) = (%d, %v)", code, err)
	}
	if chooseCalled {
		t.Fatal("trust-Befehl selbst darf trust.choose nicht blockierend auslösen")
	}
	if status, err := core.Trust(proj); err != nil || status == nil || !*status {
		t.Fatalf("CLI trust hätte Projekt vertrauen müssen: (%v, %v)", status, err)
	}

	// 2. Neues Projekt im TTY-Modus: "skip" über trust.choose-Hook schreibt kein trust=true.
	projSkip := filepath.Join(base, "proj-skip")
	if err := os.MkdirAll(projSkip, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projSkip, "AGENTS.md"), []byte("# skip\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	hooksSkip := core.NewHookRegistry()
	cmdsSkip := core.NewCommandRegistry()
	pluginsSkip := core.NewPluginRegistry()
	stdout.Reset()
	stderr.Reset()
	uiSkip := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return true })
	cfgSkip, err := core.NewConfigWithHooks(projSkip, "", hooksSkip)
	if err != nil {
		t.Fatal(err)
	}
	kernelSkip := core.NewKernel(cfgSkip, hooksSkip, cmdsSkip, pluginsSkip, uiSkip)
	trustSkip := NewTrustExtension(cfgSkip, hooksSkip, cmdsSkip, kernelSkip, nil, nil, uiSkip)
	trustSkip.Register(hooksSkip, cmdsSkip)
	hooksSkip.Before("trust.choose", 0, func(c *core.Call) error {
		c.SetResult("skip")
		return nil
	})

	if code, err := kernelSkip.Run(context.Background(), []string{"--version"}); err != nil || code != 0 {
		t.Fatalf("kernel.Run mit skip = (%d, %v)", code, err)
	}
	if status, err := core.Trust(projSkip); err != nil || status != nil {
		t.Fatalf("Nach skip muss Trust nil bleiben: (%v, %v)", status, err)
	}

	// 3. Stdin-Bestätigung via UI.Read ("trust\n") setzt SetTrust(true) und startet mit Original-Args + StartedEnv neu.
	stdout.Reset()
	stderr.Reset()
	uiStdin := core.NewUI(strings.NewReader("trust\n"), &stdout, &stderr, func() bool { return true })
	hooksExec := core.NewHookRegistry()
	cmdsExec := core.NewCommandRegistry()
	pluginsExec := core.NewPluginRegistry()
	cfgExec, err := core.NewConfigWithHooks(projSkip, "", hooksExec)
	if err != nil {
		t.Fatal(err)
	}
	cfgExec.StartedEnv = map[string]string{
		"PATH":      "/usr/bin",
		"S0_ORIGIN": "1",
	}
	kernelExec := core.NewKernel(cfgExec, hooksExec, cmdsExec, pluginsExec, uiStdin)
	trustExec := NewTrustExtension(cfgExec, hooksExec, cmdsExec, kernelExec, nil, nil, uiStdin)
	trustExec.ExecutableFunc = func() (string, error) { return "/usr/local/bin/s0lite", nil }
	var execExe string
	var execArgv, execEnvv []string
	trustExec.ExecFunc = func(argv0 string, argv []string, envv []string) error {
		execExe = argv0
		execArgv = append([]string(nil), argv...)
		execEnvv = append([]string(nil), envv...)
		return nil
	}
	trustExec.Register(hooksExec, cmdsExec)

	if code, err := kernelExec.Run(context.Background(), []string{"--isolated", "hello"}); err != nil || code != 0 {
		t.Fatalf("kernel.Run mit Stdin-trust = (%d, %v)", code, err)
	}
	if status, err := core.Trust(projSkip); err != nil || status == nil || !*status {
		t.Fatalf("Nach Stdin-trust muss Trust true sein: (%v, %v)", status, err)
	}
	if execExe != "/usr/local/bin/s0lite" {
		t.Fatalf("Exec Exe = %q", execExe)
	}
	if !slices.Equal(execArgv, []string{"/usr/local/bin/s0lite", "--isolated", "hello"}) {
		t.Fatalf("Neustart-Argumente unerwartet: %v", execArgv)
	}
	if !slices.Equal(execEnvv, []string{"PATH=/usr/bin", "S0_ORIGIN=1"}) {
		t.Fatalf("Neustart-Env unerwartet: %v", execEnvv)
	}
}

func TestTrustCommandAndOffWithSessionReload(t *testing.T) {
	base := t.TempDir()
	userHome := filepath.Join(base, "user")
	s0Home := filepath.Join(base, "s0home")
	parent := filepath.Join(base, "org")
	child := filepath.Join(parent, "app")
	if err := os.MkdirAll(filepath.Join(parent, ".s0lite"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(child, ".agents", "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", userHome)
	t.Setenv("S0LITE_HOME", s0Home)

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	cfg, err := core.NewConfigWithHooks(child, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	cfg.StartedEnv = map[string]string{"PATH": "/bin"}

	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	store := chat.NewStore(cfg, hooks, cmds, ui)
	if err := store.AppendMessage(llm.Message{Role: "user", Content: "hi"}); err != nil {
		t.Fatal(err)
	}
	ag := agent.NewAgent(store, nil, nil, hooks, cmds, cfg)

	trustExt := NewTrustExtension(cfg, hooks, cmds, nil, store, ag, ui)
	trustExt.ExecutableFunc = func() (string, error) { return "/usr/local/bin/s0lite", nil }
	var execArgs []string
	var execCalls int
	trustExt.ExecFunc = func(_ string, argv []string, _ []string) error {
		execCalls++
		execArgs = append([]string(nil), argv...)
		return nil
	}
	trustExt.Register(hooks, cmds)

	// Option "off" prüfen.
	cmd, ok := cmds.Find("trust")
	if !ok || cmd.Options["off"] != "Take the trust back" {
		t.Fatalf("trust-Befehl oder Option off unerwartet: %#v", cmd)
	}

	// /trust in Session setzt Trust=true für parent & child und löst Reload aus.
	if code, err := cmds.Run(context.Background(), "/trust"); err != nil || code != 0 {
		t.Fatalf("/trust Fehler (%d, %v)", code, err)
	}
	if execCalls != 1 {
		t.Fatalf("Reload nach /trust nicht ausgelöst: execCalls=%d", execCalls)
	}
	if !slices.Equal(execArgs, []string{"/usr/local/bin/s0lite", "resume", store.ID()}) {
		t.Fatalf("Reload-Args unerwartet: %v", execArgs)
	}
	for _, dir := range []string{child, parent} {
		v, err := core.Trust(dir)
		if err != nil || v == nil || !*v {
			t.Fatalf("Trust(%q) nach /trust = (%v, %v), erwartet true", dir, v, err)
		}
	}

	// /trust off entzieht Vertrauen und löst erneut Reload aus.
	store.Reopen()
	if code, err := cmds.Run(context.Background(), "/trust off"); err != nil || code != 0 {
		t.Fatalf("/trust off Fehler (%d, %v)", code, err)
	}
	if execCalls != 2 {
		t.Fatalf("Reload nach /trust off nicht ausgelöst: execCalls=%d", execCalls)
	}
	for _, dir := range []string{child, parent} {
		v, err := core.Trust(dir)
		if err != nil || v == nil || *v {
			t.Fatalf("Trust(%q) nach /trust off = (%v, %v), erwartet false", dir, v, err)
		}
	}

	// Nach /trust off (false != nil) blockiert Before("kernel.run", 1) nicht mehr mit Warnung/Prompt.
	stderr.Reset()
	kernel := core.NewKernel(cfg, hooks, cmds, nil, ui)
	trustExt.Kernel = kernel
	if code, err := kernel.Run(context.Background(), []string{"--version"}); err != nil || code != 0 {
		t.Fatalf("kernel.Run nach /trust off = (%d, %v)", code, err)
	}
	if stderr.Len() != 0 {
		t.Fatalf("Nach explizitem /trust off (false) darf keine ungefragt-Warnung erscheinen: %q", stderr.String())
	}

	// Ungültiges Argument schlägt fehl.
	if code, err := cmds.Run(context.Background(), "/trust unknown"); err == nil || code == 0 {
		t.Fatal("/trust mit ungültiger Option hätte fehlschlagen müssen")
	}

	// Exec-Fehler gibt Fehler zurück.
	store.Reopen()
	trustExt.ExecFunc = func(_ string, _ []string, _ []string) error {
		return errors.New("exec error")
	}
	if code, err := cmds.Run(context.Background(), "/trust"); err == nil || code == 0 {
		t.Fatal("/trust bei Exec-Fehler hätte fehlschlagen müssen")
	}
}
