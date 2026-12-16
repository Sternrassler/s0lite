package core

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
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
