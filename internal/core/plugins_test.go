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
	reg.Bind(hooks, cmds)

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
	reg.Bind(nil, cmds)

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

func TestPluginsConcurrentRegistrationNotMisattributed(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	reg := NewPluginRegistry()
	hooks := NewHookRegistry()
	cmds := NewCommandRegistry()
	foreignHooks := NewHookRegistry()
	reg.Bind(hooks, cmds)

	initEntered := make(chan struct{})
	releaseInit := make(chan struct{})
	var pluginHookCalls atomic.Int32
	var unrelatedHookCalls atomic.Int32
	var foreignHookCalls atomic.Int32
	var unrelatedCmdCalls atomic.Int32

	reg.RegisterBundled(Plugin{
		Name: "acme/slow-attr",
		Init: func() {
			hooks.Before("kernel.message", 1, func(_ *Call) error {
				pluginHookCalls.Add(1)
				return nil
			})
			close(initEntered)
			<-releaseInit
		},
	})

	cfg, err := NewConfig(base, "")
	if err != nil {
		t.Fatal(err)
	}

	loadDone := make(chan struct{})
	go func() {
		reg.Load(base, cfg)
		close(loadDone)
	}()

	<-initEntered

	// Eine andere Goroutine registriert gleichzeitig Hooks und Commands.
	regDone := make(chan struct{})
	go func() {
		hooks.Before("kernel.message", 2, func(_ *Call) error {
			unrelatedHookCalls.Add(1)
			return nil
		})
		foreignHooks.Before("kernel.message", 1, func(_ *Call) error {
			foreignHookCalls.Add(1)
			return nil
		})
		cmds.Register(Command{
			Name: "core-concurrent",
			Run: func(_ context.Context, _ string) (int, error) {
				unrelatedCmdCalls.Add(1)
				return 0, nil
			},
		})
		close(regDone)
	}()
	<-regDone

	close(releaseInit)
	<-loadDone

	// Plugin deaktivieren: nur der Plugin-Hook darf verstummen, fremde Registrierungen bleiben aktiv.
	if err := cfg.Save(map[string]any{"plugins": map[string]any{"acme/slow-attr": false}}, false); err != nil {
		t.Fatal(err)
	}
	reg.Load(base, cfg)

	if _, err := hooks.Invoke("kernel.message", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := foreignHooks.Invoke("kernel.message", nil); err != nil {
		t.Fatal(err)
	}
	if code, err := cmds.Run(context.Background(), "core-concurrent"); err != nil || code != 0 {
		t.Fatalf("core-concurrent nach Plugin-Deaktivierung = (%d, %v), erwartet (0, nil)", code, err)
	}

	if pluginHookCalls.Load() != 0 {
		t.Fatalf("deaktivierter Plugin-Hook lief: %d", pluginHookCalls.Load())
	}
	if unrelatedHookCalls.Load() != 1 {
		t.Fatalf("paralleler Nicht-Plugin-Hook wurde fälschlich deaktiviert: %d", unrelatedHookCalls.Load())
	}
	if foreignHookCalls.Load() != 1 {
		t.Fatalf("fremde HookRegistry wurde fälschlich gebunden/deaktiviert: %d", foreignHookCalls.Load())
	}
	if unrelatedCmdCalls.Load() != 1 {
		t.Fatalf("paralleler Nicht-Plugin-Command wurde fälschlich deaktiviert: %d", unrelatedCmdCalls.Load())
	}

	// Auch erneutes RegisterBundled darf fremde Hooks/Commands nicht purgen.
	reg.RegisterBundled(Plugin{Name: "acme/slow-attr"})
	if _, err := hooks.Invoke("kernel.message", nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := cmds.Find("core-concurrent"); !ok {
		t.Fatal("paralleler Nicht-Plugin-Command wurde durch RegisterBundled gelöscht")
	}
	if unrelatedHookCalls.Load() != 2 {
		t.Fatalf("paralleler Nicht-Plugin-Hook wurde durch RegisterBundled gelöscht: %d", unrelatedHookCalls.Load())
	}
}

func TestPluginsDiskOverrideReplacesBundledAndDisablesPriorHooks(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	proj := filepath.Join(base, "proj")
	diskPlug := filepath.Join(proj, ".s0lite", "plugins", "acme", "override")
	if err := os.MkdirAll(diskPlug, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(diskPlug, "plugin.json"), []byte(`{"version":"2.0.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	reg := NewPluginRegistry()
	hooks := NewHookRegistry()
	reg.Bind(hooks, nil)

	var initCalls atomic.Int32
	var hookCalls atomic.Int32
	reg.RegisterBundled(Plugin{
		Name: "acme/override",
		Init: func() {
			initCalls.Add(1)
			hooks.Before("kernel.message", 1, func(_ *Call) error {
				hookCalls.Add(1)
				return nil
			})
		},
	})

	cfg, err := NewConfig(proj, "")
	if err != nil {
		t.Fatal(err)
	}

	// Solange das Projekt unvertraut ist, greift das gebündelte Plugin.
	loaded := reg.Load(proj, cfg)
	if len(loaded) != 1 || !loaded[0].Bundled || initCalls.Load() != 1 {
		t.Fatalf("erwartet gebündeltes Plugin vor Trust: loaded=%+v init=%d", loaded, initCalls.Load())
	}
	if _, err := hooks.Invoke("kernel.message", nil); err != nil {
		t.Fatal(err)
	}
	if hookCalls.Load() != 1 {
		t.Fatalf("Bundled-Hook lief nicht: %d", hookCalls.Load())
	}

	// Nach Trust überdeckt das Disk-Plugin das gebündelte Plugin vollständig; dessen Hooks werden deaktiviert.
	if err := SetTrust(proj, true); err != nil {
		t.Fatal(err)
	}
	loaded = reg.Load(proj, cfg)
	if len(loaded) != 1 || loaded[0].Bundled || loaded[0].Path != diskPlug || loaded[0].Init != nil {
		t.Fatalf("erwartet Disk-Override nach Trust: %+v", loaded)
	}
	if _, err := hooks.Invoke("kernel.message", nil); err != nil {
		t.Fatal(err)
	}
	if hookCalls.Load() != 1 {
		t.Fatalf("verdrängter Bundled-Hook lief trotz Disk-Override weiter: %d", hookCalls.Load())
	}
}

func TestPluginsSynchronousInitAttributionAndChildGoroutineContract(t *testing.T) {
	if id, ok := currentGoroutineID(); !ok || id == 0 {
		t.Fatalf("currentGoroutineID() = (%d, %v), erwartet gültige ID > 0", id, ok)
	}

	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	reg := NewPluginRegistry()
	hooks := NewHookRegistry()
	cmds := NewCommandRegistry()
	reg.Bind(hooks, cmds)

	var syncHookCalls atomic.Int32
	var childHookCalls atomic.Int32
	var syncCmdCalls atomic.Int32
	var childCmdCalls atomic.Int32

	reg.RegisterBundled(Plugin{
		Name: "acme/sync-contract",
		Init: func() {
			hooks.Before("kernel.message", 1, func(_ *Call) error {
				syncHookCalls.Add(1)
				return nil
			})
			cmds.Register(Command{
				Name: "sync-cmd",
				Run: func(_ context.Context, _ string) (int, error) {
					syncCmdCalls.Add(1)
					return 0, nil
				},
			})

			// Kind-Goroutine wird gemäß dokumentiertem Init-Vertrag keinem Plugin zugeordnet.
			done := make(chan struct{})
			go func() {
				hooks.Before("kernel.message", 2, func(_ *Call) error {
					childHookCalls.Add(1)
					return nil
				})
				cmds.Register(Command{
					Name: "child-cmd",
					Run: func(_ context.Context, _ string) (int, error) {
						childCmdCalls.Add(1)
						return 0, nil
					},
				})
				close(done)
			}()
			<-done
		},
	})

	cfg, err := NewConfig(base, "")
	if err != nil {
		t.Fatal(err)
	}
	reg.Load(base, cfg)

	if err := cfg.Save(map[string]any{"plugins": map[string]any{"acme/sync-contract": false}}, false); err != nil {
		t.Fatal(err)
	}
	reg.Load(base, cfg)

	if _, err := hooks.Invoke("kernel.message", nil); err != nil {
		t.Fatal(err)
	}
	if syncHookCalls.Load() != 0 {
		t.Fatalf("synchron registrierter Hook hätte deaktiviert sein müssen: %d", syncHookCalls.Load())
	}
	if childHookCalls.Load() != 1 {
		t.Fatalf("Kind-Goroutine-Hook bleibt unzugeordnet und aktiv: %d", childHookCalls.Load())
	}

	if _, err := cmds.Run(context.Background(), "sync-cmd"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("synchron registrierter Command hätte deaktiviert sein müssen: %v", err)
	}
	if code, err := cmds.Run(context.Background(), "child-cmd"); err != nil || code != 0 || childCmdCalls.Load() != 1 {
		t.Fatalf("Kind-Goroutine-Command bleibt unzugeordnet: code=%d err=%v calls=%d", code, err, childCmdCalls.Load())
	}
}

func TestPluginsInitWithExplicitRegistrar(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	reg := NewPluginRegistry()
	hooks := NewHookRegistry()
	cmds := NewCommandRegistry()
	reg.Bind(hooks, cmds)

	var hookCalls atomic.Int32
	var cmdCalls atomic.Int32

	reg.RegisterBundled(Plugin{
		Name: "acme/explicit-reg",
		InitWith: func(r *PluginRegistrar) {
			if r.PluginName() != "acme/explicit-reg" {
				t.Errorf("PluginName = %q, erwartet acme/explicit-reg", r.PluginName())
			}
			// Auch Registrierungen aus Kind-Goroutines werden über den Registrar sauber zugeordnet.
			done := make(chan struct{})
			go func() {
				r.Before("kernel.message", 1, func(_ *Call) error {
					hookCalls.Add(1)
					return nil
				})
				r.RegisterCommand(Command{
					Name: "reg-cmd",
					Run: func(_ context.Context, _ string) (int, error) {
						cmdCalls.Add(1)
						return 0, nil
					},
				})
				close(done)
			}()
			<-done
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
	if hookCalls.Load() != 1 {
		t.Fatalf("hookCalls = %d, erwartet 1", hookCalls.Load())
	}
	if code, err := cmds.Run(context.Background(), "reg-cmd"); err != nil || code != 0 || cmdCalls.Load() != 1 {
		t.Fatalf("cmds.Run(reg-cmd) = (%d, %v), calls=%d", code, err, cmdCalls.Load())
	}

	// Deaktivieren schaltet auch aus Kind-Goroutines über den Registrar registrierte Hooks/Commands ab.
	if err := cfg.Save(map[string]any{"plugins": map[string]any{"acme/explicit-reg": false}}, false); err != nil {
		t.Fatal(err)
	}
	reg.Load(base, cfg)

	if _, err := hooks.Invoke("kernel.message", nil); err != nil {
		t.Fatal(err)
	}
	if hookCalls.Load() != 1 {
		t.Fatalf("deaktivierter Registrar-Hook lief weiter: %d", hookCalls.Load())
	}
	if _, err := cmds.Run(context.Background(), "reg-cmd"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("deaktivierter Registrar-Command lief weiter: %v", err)
	}
}

func TestPluginsUnboundIsolatedRegistrarDoesNotLeakToGlobals(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	reg := NewPluginRegistry()
	var leakedHookCalls atomic.Int32
	const hookName = "test.unbound.registrar.leak"
	const cmdName = "unbound-registrar-leak-cmd"

	reg.RegisterBundled(Plugin{
		Name: "acme/unbound-isolated",
		InitWith: func(r *PluginRegistrar) {
			r.Before(hookName, 1, func(_ *Call) error {
				leakedHookCalls.Add(1)
				return nil
			})
			r.RegisterCommand(Command{
				Name: cmdName,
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
	reg.Load(base, cfg)

	if _, err := Hooks.Invoke(hookName, nil); err != nil {
		t.Fatal(err)
	}
	if leakedHookCalls.Load() != 0 {
		t.Fatalf("ungebundene isolierte PluginRegistry darf nicht in globale Hooks leaken: %d", leakedHookCalls.Load())
	}
	if _, ok := Commands.Find(cmdName); ok {
		t.Fatalf("ungebundene isolierte PluginRegistry darf Befehl %q nicht in globale Commands leaken", cmdName)
	}
}

func TestPluginMetaExtendedFieldsAndConfigForgetPathAndPluginConfigLayer(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	cwd := filepath.Join(base, "proj")
	plugDir := filepath.Join(Personal("/"), "plugins", "acme", "meta.v1")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(plugDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{
  "name": "acme/meta.v1",
  "title": "Meta Plugin",
  "description": "Extended metadata",
  "version": "1.2.0",
  "s0lite": ">=0.1.0",
  "a0lite": ">=0.2.0",
  "dependencies": {
    "acme/helper": ">=0.5.0"
  }
}`
	if err := os.WriteFile(filepath.Join(plugDir, "plugin.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugDir, "config.json"), []byte(`{
  "providers": {
    "acme_llm": {
      "title": "Plugin Title",
      "url": "https://plugin.example/v1"
    }
  }
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(Personal("/"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(Personal("/"), "config.json"), []byte(`{
  "providers": {
    "acme_llm": {
      "title": "User Override Title"
    }
  }
}`), 0o600); err != nil {
		t.Fatal(err)
	}

	reg := NewPluginRegistry()
	found := reg.Found(cwd)
	if len(found) != 1 {
		t.Fatalf("Found = %d, erwartet 1", len(found))
	}
	meta := found[0].Meta
	if meta.Title != "Meta Plugin" || meta.S0lite != ">=0.1.0" || meta.A0lite != ">=0.2.0" || meta.Dependencies["acme/helper"] != ">=0.5.0" {
		t.Fatalf("PluginMeta unerwartet: %+v", meta)
	}

	cfg, err := NewConfig(cwd, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetPluginRegistry(reg)
	reg.Load(cwd, cfg)
	if err := cfg.Reload(); err != nil {
		t.Fatal(err)
	}

	prov, ok := cfg.Provider("acme_llm")
	if !ok {
		t.Fatal("Provider acme_llm aus Plugin-config.json fehlt")
	}
	if prov["url"] != "https://plugin.example/v1" || prov["title"] != "User Override Title" {
		t.Fatalf("Plugin-config.json Basis-Layer / User-Override unerwartet: %#v", prov)
	}

	// ForgetPath entfernt punktbehaftete Plugin-Namen sauber ohne Split-Fehler.
	if err := cfg.Save(map[string]any{
		"plugins": map[string]any{
			"acme/meta.v1": false,
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	if reg.Enabled(found[0], cfg) {
		t.Fatal("acme/meta.v1 sollte deaktiviert sein")
	}
	if err := cfg.ForgetPath("plugins", "acme/meta.v1"); err != nil {
		t.Fatal(err)
	}
	if !reg.Enabled(found[0], cfg) {
		t.Fatal("acme/meta.v1 sollte nach ForgetPath wieder Standard (on) sein")
	}
	if _, exists := cfg.Get("plugins", "acme/meta.v1"); exists {
		t.Fatal("plugins.acme/meta.v1 hätte per ForgetPath gelöscht werden müssen")
	}
}

func TestPluginRegistryIsLoadedAndIsPluginActive(t *testing.T) {
	reg := NewPluginRegistry()
	reg.RegisterBundled(Plugin{Name: "demo"})
	cfg, err := DefaultConfig()
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	if reg.IsLoaded("demo") {
		t.Fatal("demo darf vor Load noch nicht geladen sein")
	}
	if !IsPluginActive(false, reg, "demo") {
		t.Fatal("unregistriertes Modul muss aktiv sein")
	}
	if IsPluginActive(true, reg, "demo") {
		t.Fatal("registriertes, nicht geladenes Plugin darf nicht aktiv sein")
	}
	reg.Load(t.TempDir(), cfg)
	if !reg.IsLoaded("demo") || !IsPluginActive(true, reg, "demo") {
		t.Fatal("demo muss nach Load aktiv sein")
	}
}
