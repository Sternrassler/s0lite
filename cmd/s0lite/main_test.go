package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
)

func TestExecuteLoadsConfigEnvPluginsHooks(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("S0LITE_TEST_CLI_ENV", "")

	globalRoot := filepath.Join(home, "config", ".s0lite")
	if err := os.MkdirAll(globalRoot, 0o700); err != nil {
		t.Fatalf("MkdirAll fehlgeschlagen: %v", err)
	}
	if err := os.WriteFile(filepath.Join(globalRoot, ".env"), []byte("S0LITE_TEST_CLI_KEY=aus-dotenv\n"), 0o600); err != nil {
		t.Fatalf(".env schreiben fehlgeschlagen: %v", err)
	}
	if err := os.WriteFile(filepath.Join(globalRoot, "config.json"), []byte(`{"cli":{"ok":true}}`), 0o600); err != nil {
		t.Fatalf("config.json schreiben fehlgeschlagen: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Unsetenv("S0LITE_TEST_CLI_KEY")
	})

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()

	pluginInited := false
	hookCalled := false
	configureHookCalled := false
	plugins.RegisterBundled(core.Plugin{
		Name: "acme/cli-plugin",
		Init: func() {
			pluginInited = true
			hooks.Before("kernel.run", 1, func(_ *core.Call) error {
				hookCalled = true
				return nil
			})
			hooks.After("kernel.configure", 1, func(_ *core.Call) error {
				configureHookCalled = true
				return nil
			})
		},
	})

	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		[]string{"--version"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		hooks,
		cmds,
		plugins,
	)

	if code != 0 {
		t.Fatalf("unerwarteter Exit-Code %d, stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), core.Version) {
		t.Fatalf("Ausgabe %q enthält nicht Version %q", stdout.String(), core.Version)
	}
	if !pluginInited {
		t.Fatal("gebündeltes Plugin wurde beim Start nicht initialisiert")
	}
	if !hookCalled {
		t.Fatal("kernel.run Hook aus Plugin.Init wurde nicht ausgelöst")
	}
	if !configureHookCalled {
		t.Fatal("kernel.configure Hook aus Plugin.Init wurde nicht ausgelöst")
	}
	if got := os.Getenv("S0LITE_TEST_CLI_KEY"); got != "aus-dotenv" {
		t.Fatalf("S0LITE_TEST_CLI_KEY = %q, erwartet %q", got, "aus-dotenv")
	}
}

func TestExecuteSIGINTExit130(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)

	pr, pw := io.Pipe()
	defer pw.Close()

	sigCh := make(chan os.Signal, 1)
	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()

	started := make(chan struct{})
	hooks.After("kernel.start", 1, func(_ *core.Call) error {
		close(started)
		return nil
	})

	done := make(chan int, 1)
	var stdout, stderr bytes.Buffer
	go func() {
		done <- executeWithRegistries(
			context.Background(),
			nil,
			pr,
			&stdout,
			&stderr,
			sigCh,
			hooks,
			cmds,
			plugins,
		)
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("Kernel-Start hat nicht rechtzeitig ausgelöst")
	}

	sigCh <- syscall.SIGINT

	select {
	case code := <-done:
		if code != 130 {
			t.Fatalf("Exit-Code = %d, erwartet 130", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("execute hat auf SIGINT nicht rechtzeitig reagiert")
	}
}

func TestExecuteUnknownCLICommandFails(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()

	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		[]string{"--versoin"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		hooks,
		cmds,
		plugins,
	)

	if code == 0 {
		t.Fatalf("unbekannter CLI-Befehl lieferte Exit-Code 0, erwartet != 0")
	}
	if !strings.Contains(stderr.String(), core.ErrCommandNotFound.Error()) {
		t.Fatalf("stderr = %q, erwartet Fehlermeldung mit %q", stderr.String(), core.ErrCommandNotFound.Error())
	}
}
