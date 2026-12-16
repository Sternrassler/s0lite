package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func TestPluginsFoundEnabledLoadedAndFolders(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	parent := filepath.Join(base, "org")
	cwd := filepath.Join(parent, "proj")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}

	// Disk-Plugins in fernem (global) und nahem (Personal(cwd)) Root
	globalPlug := filepath.Join(Personal("/"), "plugins", "acme", "shared")
	localPlug := filepath.Join(Personal(cwd), "plugins", "acme", "shared")
	disabledPlug := filepath.Join(Personal(cwd), "plugins", "beta", "off")

	for _, d := range []string{
		filepath.Join(globalPlug, "prompts"),
		filepath.Join(localPlug, "prompts"),
		disabledPlug,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(globalPlug, "plugin.json"), []byte(`{"version":"0.1.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localPlug, "plugin.json"), []byte(`{"version":"0.2.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(disabledPlug, "plugin.json"), []byte(`{"disabled":true}`), 0o644); err != nil {
		t.Fatal(err)
	}

	reg := NewPluginRegistry()
	bundledInited := false
	reg.RegisterBundled(Plugin{
		Name: "alpha/bundled",
		Init: func() {
			bundledInited = true
		},
	})
	// Wird durch Disk-Plugin acme/shared überdeckt
	reg.RegisterBundled(Plugin{
		Name: "acme/shared",
	})

	found := reg.Found(cwd)
	if len(found) != 3 {
		t.Fatalf("Found Anzahl = %d, erwartet 3 (%v)", len(found), found)
	}

	// Alphabetisch sortiert: acme/shared, alpha/bundled, beta/off
	gotNames := []string{found[0].Name, found[1].Name, found[2].Name}
	wantNames := []string{"acme/shared", "alpha/bundled", "beta/off"}
	if !slices.Equal(gotNames, wantNames) {
		t.Fatalf("Found Sortierung = %v, erwartet %v", gotNames, wantNames)
	}

	// Nächster Root gewinnt für acme/shared
	if found[0].Bundled || found[0].Path != localPlug || found[0].Meta.Version != "0.2.0" {
		t.Fatalf("acme/shared sollte aus nächstem Root stammen: %+v", found[0])
	}

	cfg, err := NewConfig(cwd, "")
	if err != nil {
		t.Fatal(err)
	}
	// beta/off via config explizit aktivieren? Erst Standardprüfung ohne Config-Override:
	if reg.Enabled(found[2], cfg) {
		t.Fatal("beta/off sollte wegen meta.Disabled=true deaktiviert sein")
	}

	// Config-Override aktiviert beta/off und deaktiviert alpha/bundled
	if err := cfg.Save(map[string]any{
		"plugins": map[string]any{
			"beta/off":      true,
			"alpha/bundled": false,
		},
	}, false); err != nil {
		t.Fatal(err)
	}

	if !reg.Enabled(found[2], cfg) {
		t.Fatal("beta/off sollte per config.plugins.beta/off=true aktiviert sein")
	}
	if reg.Enabled(found[1], cfg) {
		t.Fatal("alpha/bundled sollte per config.plugins.alpha/bundled=false deaktiviert sein")
	}

	// Gegenprobe mit aktiviertem Bundled-Plugin
	if err := cfg.Save(map[string]any{
		"plugins": map[string]any{
			"alpha/bundled": true,
			"beta/off":      false,
		},
	}, false); err != nil {
		t.Fatal(err)
	}

	loaded := reg.Load(cwd, cfg)
	if !bundledInited {
		t.Fatal("bundled Init wurde nicht aufgerufen")
	}
	if len(loaded) != 2 || len(reg.Loaded()) != 2 {
		t.Fatalf("Loaded Anzahl = %d, erwartet 2", len(loaded))
	}

	promptFolders := reg.Folders("prompts")
	if !slices.Equal(promptFolders, []string{filepath.Join(localPlug, "prompts")}) {
		t.Fatalf("Folders(\"prompts\") = %v", promptFolders)
	}
}

func TestPluginsDisableAndReenableDisablesHooksAndCommands(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	reg := NewPluginRegistry()
	hooks := NewHookRegistry()
	cmds := NewCommandRegistry()
	reg.bindHookRegistry(hooks)
	reg.bindCommandRegistry(cmds)

	var initCount atomic.Int32
	var hookCount atomic.Int32
	var cmdCount atomic.Int32

	reg.RegisterBundled(Plugin{
		Name: "acme/toggle",
		Init: func() {
			initCount.Add(1)
			hooks.Before("kernel.message", 1, func(_ *Call) error {
				hookCount.Add(1)
				return nil
			})
			cmds.Register(Command{
				Name:    "toggle-cmd",
				Aliases: []string{"tc"},
				Run: func(_ context.Context, _ string) (int, error) {
					cmdCount.Add(1)
					return 0, nil
				},
			})
		},
	})

	cfg, err := NewConfig(base, "")
	if err != nil {
		t.Fatal(err)
	}
	reg.Load(base, cfg)

	if _, err := hooks.Invoke("kernel.message", nil); err != nil {
		t.Fatal(err)
	}
	if hookCount.Load() != 1 {
		t.Fatalf("hookCount = %d, erwartet 1", hookCount.Load())
	}
	if code, err := cmds.Run(context.Background(), "toggle-cmd"); err != nil || code != 0 {
		t.Fatalf("cmds.Run(toggle-cmd) = (%d, %v), erwartet (0, nil)", code, err)
	}
	if cmdCount.Load() != 1 {
		t.Fatalf("cmdCount = %d, erwartet 1", cmdCount.Load())
	}

	// Deaktivieren über persistente Konfiguration
	if err := cfg.Save(map[string]any{"plugins": map[string]any{"acme/toggle": false}}, true); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Reload(); err != nil {
		t.Fatal(err)
	}
	reg.Load(base, cfg)

	if _, err := hooks.Invoke("kernel.message", nil); err != nil {
		t.Fatal(err)
	}
	if hookCount.Load() != 1 {
		t.Fatalf("deaktivierter Hook wurde ausgeführt: hookCount = %d, erwartet 1", hookCount.Load())
	}
	if _, ok := cmds.Find("toggle-cmd"); ok {
		t.Fatal("deaktivierter Command toggle-cmd darf nicht gefunden werden")
	}
	if _, ok := cmds.Find("tc"); ok {
		t.Fatal("Alias tc eines deaktivierten Commands darf nicht gefunden werden")
	}
	if _, err := cmds.Run(context.Background(), "toggle-cmd"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("cmds.Run deaktivierter Command = %v, erwartet ErrCommandNotFound", err)
	}
	if len(cmds.ListCommands()) != 0 {
		t.Fatalf("ListCommands = %v, erwartet leer", cmds.ListCommands())
	}

	// Erneut aktivieren ohne doppelte Initialisierung
	if err := cfg.Save(map[string]any{"plugins": map[string]any{"acme/toggle": true}}, true); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Reload(); err != nil {
		t.Fatal(err)
	}
	reg.Load(base, cfg)

	if initCount.Load() != 1 {
		t.Fatalf("Init darf bei Reaktivierung nicht erneut laufen: %d", initCount.Load())
	}
	if _, err := hooks.Invoke("kernel.message", nil); err != nil {
		t.Fatal(err)
	}
	if hookCount.Load() != 2 {
		t.Fatalf("reaktivierter Hook lief nicht: hookCount = %d, erwartet 2", hookCount.Load())
	}
	if code, err := cmds.Run(context.Background(), "/tc"); err != nil || code != 0 {
		t.Fatalf("cmds.Run(/tc) nach Reaktivierung = (%d, %v), erwartet (0, nil)", code, err)
	}
	if cmdCount.Load() != 2 {
		t.Fatalf("cmdCount nach Reaktivierung = %d, erwartet 2", cmdCount.Load())
	}
}

func TestPluginsLoadWaitsForConcurrentInit(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	reg := NewPluginRegistry()
	cmds := NewCommandRegistry()
	reg.bindCommandRegistry(cmds)

	initStarted := make(chan struct{})
	releaseInit := make(chan struct{})
	var initCount atomic.Int32

	reg.RegisterBundled(Plugin{
		Name: "acme/slow",
		Init: func() {
			initCount.Add(1)
			close(initStarted)
			<-releaseInit
			cmds.Register(Command{
				Name: "slow-ready",
				Run: func(_ context.Context, _ string) (int, error) {
					return 0, nil
				},
			})
		},
	})

	cfg, err := NewConfig(base, "")
	if err != nil {
		t.Fatal(err)
	}

	done1 := make(chan []Plugin, 1)
	go func() {
		done1 <- reg.Load(base, cfg)
	}()

	<-initStarted

	done2 := make(chan []Plugin, 1)
	go func() {
		done2 <- reg.Load(base, cfg)
	}()

	select {
	case <-done2:
		t.Fatal("zweites PluginRegistry.Load kehrte vor Abschluss von Init zurück")
	case <-time.After(30 * time.Millisecond):
	}

	close(releaseInit)

	<-done1
	<-done2

	if initCount.Load() != 1 {
		t.Fatalf("Init Aufrufe = %d, erwartet 1", initCount.Load())
	}
	if _, ok := cmds.Find("slow-ready"); !ok {
		t.Fatal("Command slow-ready fehlt nach parallelem Load")
	}
}
