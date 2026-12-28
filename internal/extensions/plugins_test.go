package extensions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions/tui"
	"github.com/Sternrassler/s0lite/internal/llm"
)

func setupPluginsTestEnv(t *testing.T) (*core.Config, *core.HookRegistry, *core.CommandRegistry, *core.PluginRegistry, *core.Kernel, *agent.Agent, *core.UI, *SkillsExtension, *PluginsExtension, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	base := t.TempDir()
	userHome := filepath.Join(base, "user")
	s0Home := filepath.Join(base, "s0home")
	cwd := filepath.Join(base, "proj")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", userHome)
	t.Setenv("S0LITE_HOME", s0Home)
	t.Setenv("NO_COLOR", "1")
	t.Setenv("COLUMNS", "80")

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	cfg, err := core.NewConfigWithHooks(cwd, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetPluginRegistry(plugins)

	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	store := chat.NewStore(cfg, hooks, cmds, ui)
	ag := agent.NewAgent(store, nil, nil, hooks, cmds, cfg)
	kernel := core.NewKernel(cfg, hooks, cmds, plugins, ui)
	skillsExt := NewSkillsExtension(cfg, hooks, plugins)
	pluginsExt := NewPluginsExtension(cfg, hooks, cmds, plugins, kernel, ag, ui, skillsExt)

	hooks.After("kernel.configure", -50, func(_ *core.Call) error {
		if kernel.Config != nil {
			store.Config = kernel.Config
			ag.Config = kernel.Config
			skillsExt.Config = kernel.Config
			pluginsExt.Config = kernel.Config
		}
		return nil
	})

	plugins.RegisterBundled(skillsExt.Plugin())
	plugins.RegisterBundled(pluginsExt.Plugin())
	return cfg, hooks, cmds, plugins, kernel, ag, ui, skillsExt, pluginsExt, &stdout, &stderr
}

func writeDiskPluginManifest(t *testing.T, root, author, repo string, meta map[string]any) string {
	t.Helper()
	dir := filepath.Join(root, "plugins", author, repo)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	raw, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plugin.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestSatisfiesSemVer(t *testing.T) {
	cases := []struct {
		have   string
		wanted string
		want   bool
	}{
		{"0.1.0", "", true},
		{"", "", true},
		{"0.1.0", "*", true},
		{"", "*", true},
		{"0.1.0", "0.1", true},
		{"0.1", "0.1.0", true},
		{"1.0.0", "==1", true},
		{"1.2.0", "==1.2", true},
		{"1.2.0", "!=1.2", false},
		{"1.2.1", "!=1.2", true},
		{"0.2.0", "0.1.0", true},
		{"0.1.0", "0.2.0", false},
		{"0.1.0", ">=0.1.0", true},
		{"0.1.0", ">0.1.0", false},
		{"0.1.1", ">0.1.0", true},
		{"0.1.0", "<=0.1", true},
		{"0.1.0", "<0.1", false},
		{"0.1.5", ">=0.1.0, <0.2.0", true},
		{"0.2.0", ">=0.1.0, <0.2.0", false},
		{"0.1.5", ">=0.1.0, !=0.1.5, <0.2.0", false},
		{"v1.2.0", ">=1.2", true},
		{"0.10.0", ">=0.2.0", true},
		{"", ">=0.1.0", false},
		{"invalid", ">=0.1.0", false},
		{"0.1.0", ">=invalid", false},
	}

	for _, tc := range cases {
		if got := Satisfies(tc.have, tc.wanted); got != tc.want {
			t.Errorf("Satisfies(%q, %q) = %v, erwartet %v", tc.have, tc.wanted, got, tc.want)
		}
	}
}

func TestProblemsChecksHostAndDependencies(t *testing.T) {
	cfg, _, _, plugins, kernel, _, _, _, pluginsExt, _, _ := setupPluginsTestEnv(t)
	pluginsExt.Version = "0.1.0"

	globalRoot := core.Personal("/")
	writeDiskPluginManifest(t, globalRoot, "acme", "dep_ok", map[string]any{"version": "1.2.0"})
	writeDiskPluginManifest(t, globalRoot, "acme", "dep_off", map[string]any{"version": "1.0.0", "disabled": true})
	writeDiskPluginManifest(t, globalRoot, "acme", "dep_old", map[string]any{"version": "0.5.0"})
	mainDir := writeDiskPluginManifest(t, globalRoot, "acme", "app", map[string]any{
		"version": "1.0.0",
		"s0lite":  ">=0.2.0",
		"a0lite":  ">=0.3.0",
		"dependencies": map[string]any{
			"acme/dep_ok":      ">=1.0.0",
			"acme/dep_off":     ">=1.0.0",
			"acme/dep_old":     ">=1.0.0",
			"acme/dep_missing": ">=1.0.0",
		},
	})

	if err := kernel.Configure(nil); err != nil {
		t.Fatal(err)
	}

	var appPlugin core.Plugin
	for _, pl := range plugins.Found(cfg.Cwd) {
		if pl.Name == "acme/app" {
			appPlugin = pl
			break
		}
	}
	if appPlugin.Path != mainDir {
		t.Fatalf("acme/app nicht gefunden: %+v", appPlugin)
	}

	probs := pluginsExt.Problems(appPlugin)
	joined := strings.Join(probs, "\n")
	for _, want := range []string{
		"requires s0lite >=0.2.0",
		"requires a0lite >=0.3.0",
		"missing dependency acme/dep_missing",
		"dependency acme/dep_off is off",
		"dependency acme/dep_old requires >=1.0.0",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("Problems fehlt %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "dep_ok") {
		t.Errorf("Erfüllte Dependency dep_ok darf keine Warnung auslösen:\n%s", joined)
	}
}

func TestPluginsOnOffMinimalDiffPersistence(t *testing.T) {
	cfg, _, cmds, plugins, kernel, _, _, _, _, _, _ := setupPluginsTestEnv(t)

	parent := filepath.Dir(cfg.Cwd)
	globalRoot := core.Personal("/")
	writeDiskPluginManifest(t, globalRoot, "acme", "on_by_default", map[string]any{"version": "1.0.0"})
	writeDiskPluginManifest(t, globalRoot, "acme", "off_by_default", map[string]any{"version": "1.0.0", "disabled": true})
	writeDiskPluginManifest(t, globalRoot, "acme", "dot.name", map[string]any{"version": "1.0.0"})

	// Übergeordneter Root schaltet on_by_default aus.
	if err := os.MkdirAll(core.Personal(parent), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(core.Personal(parent), "config.json"), []byte(`{"plugins":{"acme/on_by_default":false}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Lokaler Root (Personal(cwd)) als Closest() anlegen.
	localPersonal := core.Personal(cfg.Cwd)
	if err := os.MkdirAll(localPersonal, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := kernel.Configure(nil); err != nil {
		t.Fatal(err)
	}

	// 1. In Closest() abweichend von Parent (false -> true) wird in Closest()/config.json gespeichert.
	if code, err := cmds.Run(context.Background(), "/plugins on acme/on_by_default"); err != nil || code != 0 {
		t.Fatalf("/plugins on acme/on_by_default = (%d, %v)", code, err)
	}
	closestCfgPath := filepath.Join(localPersonal, "config.json")
	raw1, err := os.ReadFile(closestCfgPath)
	if err != nil || !strings.Contains(string(raw1), `"acme/on_by_default": true`) {
		t.Fatalf("Erwartete Override in Closest config.json, bekam (%q, %v)", string(raw1), err)
	}

	// 2. Zurück auf Parent-Stand (off) entfernt Override via ForgetPath statt Save(false).
	if code, err := cmds.Run(context.Background(), "/plugins off acme/on_by_default"); err != nil || code != 0 {
		t.Fatalf("/plugins off acme/on_by_default = (%d, %v)", code, err)
	}
	raw2, err := os.ReadFile(closestCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw2), "acme/on_by_default") {
		t.Fatalf("Minimal-Diff verletzt: Override hätte per ForgetPath gelöscht werden müssen: %s", string(raw2))
	}

	// 3. Default disabled=true -> on -> off bereinigt Closest ebenfalls.
	if code, err := cmds.Run(context.Background(), "/plugins on acme/off_by_default"); err != nil || code != 0 {
		t.Fatalf("/plugins on acme/off_by_default = (%d, %v)", code, err)
	}
	if code, err := cmds.Run(context.Background(), "/plugins off acme/off_by_default"); err != nil || code != 0 {
		t.Fatalf("/plugins off acme/off_by_default = (%d, %v)", code, err)
	}
	raw3, err := os.ReadFile(closestCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw3), "acme/off_by_default") {
		t.Fatalf("Minimal-Diff für disabled=true verletzt: %s", string(raw3))
	}

	// 4. Plugin-Name mit Punkt ("acme/dot.name") funktioniert dank ForgetPath sauber.
	if code, err := cmds.Run(context.Background(), "/plugins off acme/dot.name"); err != nil || code != 0 {
		t.Fatalf("/plugins off acme/dot.name = (%d, %v)", code, err)
	}
	if code, err := cmds.Run(context.Background(), "/plugins on acme/dot.name"); err != nil || code != 0 {
		t.Fatalf("/plugins on acme/dot.name = (%d, %v)", code, err)
	}
	raw4, err := os.ReadFile(closestCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw4), "dot.name") {
		t.Fatalf("ForgetPath hat punktbehafteten Plugin-Namen nicht entfernt: %s", string(raw4))
	}
	_ = plugins
}

func TestPluginsListCutMissingAndSessionStartHint(t *testing.T) {
	cfg, _, cmds, _, kernel, _, _, _, _, stdout, _ := setupPluginsTestEnv(t)

	globalRoot := core.Personal("/")
	writeDiskPluginManifest(t, globalRoot, "acme", "alpha", map[string]any{
		"title":       "Alpha Title",
		"version":     "1.2.3",
		"description": strings.Repeat("LongDescription ", 10),
		"s0lite":      ">=99.0.0",
	})
	if err := cfg.Save(map[string]any{
		"plugins": map[string]any{
			"acme/ghost": true,
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := kernel.Configure(nil); err != nil {
		t.Fatal(err)
	}

	t.Setenv("COLUMNS", "65")
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/plugins"); err != nil || code != 0 {
		t.Fatalf("Non-TTY /plugins = (%d, %v)", code, err)
	}
	out := stdout.String()
	for _, want := range []string{"acme/alpha", "on", "1.2.3", "Alpha Title", " ! ", " · ", "acme/ghost", "not installed"} {
		if !strings.Contains(out, want) {
			t.Errorf("/plugins list Ausgabe fehlt %q:\n%s", want, out)
		}
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(out, "\n"), "\n") {
		if core.Cells(line) > 65 {
			t.Errorf("Zeile überschreitet ui.Cut-Breite 65 (%d): %q", core.Cells(line), line)
		}
	}

	// Session-Start meldet fehlendes konfiguriertes Plugin als Hinweis.
	stdout.Reset()
	if err := kernel.Start(context.Background()); err != nil {
		t.Fatalf("kernel.Start Fehler: %v", err)
	}
	if !strings.Contains(stdout.String(), "acme/ghost") || !strings.Contains(stdout.String(), "not installed") {
		t.Fatalf("Session-Start fehlt Hinweis auf fehlendes Plugin: %q", stdout.String())
	}
}

func TestPluginsTTYToggleDialogAndChangedSkillRediscovery(t *testing.T) {
	cfg, hooks, cmds, plugins, kernel, ag, ui, skillsExt, _, _, _ := setupPluginsTestEnv(t)

	globalRoot := core.Personal("/")
	plugDir := writeDiskPluginManifest(t, globalRoot, "acme", "skillplug", map[string]any{
		"version":     "1.0.0",
		"description": "Provides test skill",
		"disabled":    true,
	})
	writeSkillMD(t, plugDir, "plug-skill", "---\nname: plug-skill\ndescription: skill from plugin\n---\n")

	if err := kernel.Configure(nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(skillsExt.Listing(), "plug-skill") {
		t.Fatal("Deaktiviertes Plugin darf Skill vor Toggle nicht laden")
	}

	var noteCalls atomic.Int32
	hooks.After("agent.note", 0, func(_ *core.Call) error {
		noteCalls.Add(1)
		return nil
	})

	// Test 1: Real tui.InputExtension + Pipe -> Enter schaltet acme/skillplug sofort um, Esc schließt und löst Changed aus.
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()
	var ttyOut bytes.Buffer
	ttyUI := core.NewUI(pr, &ttyOut, io.Discard, func() bool { return true })
	ttyUI.IsStdinTTY = func() bool { return true }
	inpExt := tui.NewInputExtension(cfg, hooks, cmds, kernel, nil, ttyUI)
	inpExt.AskingFunc = func() bool { return true }
	inpExt.Register(hooks, cmds)

	// Erst ohne Änderung schließen (Esc) -> kein Changed.
	go func() {
		_, _ = io.WriteString(pw, "\x1b")
	}()
	if code, err := cmds.Run(context.Background(), "/plugins"); err != nil || code != 0 {
		t.Fatalf("/plugins Esc ohne Änderung = (%d, %v)", code, err)
	}
	if noteCalls.Load() != 0 {
		t.Fatalf("Esc ohne Änderung darf Changed/agent.Note nicht auslösen (%d)", noteCalls.Load())
	}

	// Jetzt Filter auf "skillplug" + Enter (toggled on) + Esc (schließt & lädt neu).
	go func() {
		_, _ = io.WriteString(pw, "skillplug\r\x1b")
	}()
	if code, err := cmds.Run(context.Background(), "/plugins"); err != nil || code != 0 {
		t.Fatalf("/plugins Toggle Dialog = (%d, %v)", code, err)
	}
	if noteCalls.Load() != 1 {
		t.Fatalf("Nach Toggle + Esc erwartet 1 agent.Note-Aufruf, bekam %d", noteCalls.Load())
	}
	if !strings.Contains(skillsExt.Listing(), "plug-skill") {
		t.Fatalf("Skill-Rediscovery nach Plugin-Toggle fehlgeschlagen: %q", skillsExt.Listing())
	}
	_ = ui
	_ = ag
	_ = plugins
}

func TestPluginsCheckScanTreeCycleAndNameValidation(t *testing.T) {
	_, hooks, cmds, _, kernel, _, _, _, pluginsExt, stdout, _ := setupPluginsTestEnv(t)

	if err := kernel.Configure(nil); err != nil {
		t.Fatal(err)
	}

	manifests := map[string]core.PluginMeta{
		"acme/root": {
			Title:       "Root Plugin",
			Description: "Main",
			Version:     "1.0.0",
			Dependencies: map[string]string{
				"acme/child": ">=0.2.0",
			},
		},
		"acme/child": {
			Title:   "Child Plugin",
			Version: "0.2.5",
			Dependencies: map[string]string{
				"acme/root": "*", // Zyklus zurück auf acme/root
			},
		},
	}

	hooks.Before("plugins.manifest", 0, func(c *core.Call) error {
		src := c.Args[0].(PluginSource)
		if src.Kind != "github" {
			return errors.New("unsupported kind")
		}
		if m, ok := manifests[src.Name]; ok {
			c.SetResult(m)
			return nil
		}
		return errors.New("not found")
	})

	// Ungültiger Name wird abgewiesen.
	if code, err := cmds.Run(context.Background(), "/plugins check Bad-Name"); err == nil || code == 0 {
		t.Fatalf("/plugins check Bad-Name hätte fehlschlagen müssen: (%d, %v)", code, err)
	}
	if _, err := ParsePluginSource("acme/bad-repo"); err == nil {
		t.Fatal("Bindestrich in repo muss durch ^[a-z0-9_]+/[a-z0-9_]+$ abgewiesen werden")
	}

	nodes, err := pluginsExt.Scan(context.Background(), "acme/root@v1")
	if err != nil {
		t.Fatalf("Scan Fehler: %v", err)
	}
	if len(nodes) != 3 {
		t.Fatalf("Erwartete 3 Knoten (root, child, cycle-root), bekam %d: %+v", len(nodes), nodes)
	}
	if nodes[0].Depth != 0 || nodes[1].Depth != 1 || nodes[2].Depth != 2 || !nodes[2].Cycle {
		t.Fatalf("Scan-Tiefe oder Zyklenschutz unerwartet: %+v", nodes)
	}

	stdout.Reset()
	// /plugins check auf Baum ohne Zyklusfehler
	manifests["acme/child"] = core.PluginMeta{Title: "Child Plugin", Version: "0.2.5"}
	if code, err := cmds.Run(context.Background(), "/plugins check github:acme/root@v1"); err != nil || code != 0 {
		t.Fatalf("/plugins check Fehler (%d, %v)", code, err)
	}
	out := stdout.String()
	if !strings.Contains(out, "acme/root@v1") || !strings.Contains(out, "\n  acme/child") {
		t.Fatalf("Eingerückter Report-Baum unerwartet:\n%s", out)
	}
}

func TestPluginsInstallUpdateRemoveAndDiskAssets(t *testing.T) {
	cfg, hooks, cmds, plugins, kernel, ag, _, skillsExt, pluginsExt, stdout, _ := setupPluginsTestEnv(t)

	// Lokalen Provider in User-Config setzen, um Override über Plugin-config.json zu testen.
	if err := cfg.Save(map[string]any{
		"providers": map[string]any{
			"plugprov": map[string]any{
				"title": "User Title Wins",
			},
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := kernel.Configure(nil); err != nil {
		t.Fatal(err)
	}

	rev := "rev1111"
	hooks.Before("plugins.manifest", 0, func(c *core.Call) error {
		src := c.Args[0].(PluginSource)
		if src.Name == "acme/full" {
			c.SetResult(core.PluginMeta{
				Title:       "Full Plugin",
				Version:     "1.0.0",
				Description: "With assets",
				Dependencies: map[string]string{
					"acme/helper": ">=1.0.0",
				},
			})
			return nil
		}
		if src.Name == "acme/helper" {
			c.SetResult(core.PluginMeta{
				Version: "1.0.0",
			})
			return nil
		}
		return errors.New("not found")
	})

	hooks.Before("plugins.download", 0, func(c *core.Call) error {
		src := c.Args[0].(PluginSource)
		dest := c.Args[1].(string)
		if err := os.MkdirAll(filepath.Join(dest, "prompts"), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dest, "plugin.json"), []byte(`{"name":"`+src.Name+`","version":"1.0.0"}`), 0o600); err != nil {
			return err
		}
		if src.Name == "acme/full" {
			if err := os.WriteFile(filepath.Join(dest, "prompts", "plugprompt.md"), []byte("Plugin prompt "+rev), 0o600); err != nil {
				return err
			}
			writeSkillMD(t, dest, "asset-skill", "---\nname: asset-skill\ndescription: "+rev+"\n---\n")
			if err := os.WriteFile(filepath.Join(dest, "tips.txt"), []byte("\nTip one\nTip two\n"), 0o600); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(dest, "config.json"), []byte(`{
  "providers": {
    "plugprov": {
      "title": "Plugin Base Title",
      "url": "https://plugprov.example/v1"
    }
  }
}`), 0o600); err != nil {
				return err
			}
		}
		c.SetResult(rev)
		return nil
	})

	// 1. Non-TTY ohne -y bricht mit Exit 1 ab und zeigt CAUTION.
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/plugins install acme/full"); err == nil || code != 1 {
		t.Fatalf("Non-TTY /plugins install ohne -y = (%d, %v), erwartet (1, err)", code, err)
	}
	if !strings.Contains(stdout.String(), "CAUTION") {
		t.Fatalf("Fehlende CAUTION-Warnung vor Bestätigung:\n%s", stdout.String())
	}

	// 2. TTY Bestätigungsdialog (Abbruch zuerst, dann Bestätigung).
	var askOn atomic.Bool
	askOn.Store(true)
	hooks.After("input.asking", 0, func(c *core.Call) error {
		c.Result = askOn.Load()
		return nil
	})
	hooks.Before("input.run", 0, func(c *core.Call) error {
		c.SetResult("cancel")
		return nil
	})
	if code, err := cmds.Run(context.Background(), "/plugins install acme/full"); err != nil || code != 0 {
		t.Fatalf("/plugins install Dialog Abbruch = (%d, %v)", code, err)
	}
	fullDir := filepath.Join(core.Personal("/"), "plugins", "acme", "full")
	if isExistingDir(fullDir) {
		t.Fatal("Abgebrochene Installation darf Plugin nicht anlegen")
	}

	// 3. Installation mit -y (Non-TTY) lädt acme/full + acme/helper, schreibt .install.json und lädt Assets.
	askOn.Store(false)
	hooks.Clear("input.asking")
	hooks.Clear("input.run")
	if code, err := cmds.Run(context.Background(), "/plugins install -y acme/full"); err != nil || code != 0 {
		t.Fatalf("/plugins install -y = (%d, %v)", code, err)
	}

	info, ok, err := readInstallInfo(fullDir)
	if err != nil || !ok || info.Revision != "rev1111" || info.Source != "github:acme/full" {
		t.Fatalf(".install.json unerwartet: info=%+v ok=%v err=%v", info, ok, err)
	}
	if !isExistingDir(filepath.Join(core.Personal("/"), "plugins", "acme", "helper")) {
		t.Fatal("Abhängigkeit acme/helper wurde nicht installiert")
	}

	// Assets prüfen: prompts/, skills/, tips.txt, config.json (Basis-Layer unter User-Override).
	promptText, err := pluginsExt.config().Prompt("plugprompt")
	if err != nil || promptText != "Plugin prompt rev1111" {
		t.Fatalf("Plugin-Prompt unerwartet: (%q, %v)", promptText, err)
	}
	if !strings.Contains(skillsExt.Listing(), "asset-skill") {
		t.Fatalf("Plugin-Skill nicht erkannt: %q", skillsExt.Listing())
	}
	var gotTips []string
	for _, dir := range pluginsExt.plugins().Folders("") {
		if raw, err := os.ReadFile(filepath.Join(dir, "tips.txt")); err == nil {
			for line := range strings.SplitSeq(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
				if trimmed := strings.TrimSpace(line); trimmed != "" {
					gotTips = append(gotTips, trimmed)
				}
			}
		}
	}
	if !slices.Equal(gotTips, []string{"Tip one", "Tip two"}) {
		t.Fatalf("Plugin tips.txt = %v, erwartet [Tip one Tip two]", gotTips)
	}
	prov, ok := llm.ProviderFromConfig(pluginsExt.config(), "plugprov")
	if !ok || prov.URL != "https://plugprov.example/v1" || prov.Title != "User Title Wins" {
		t.Fatalf("Plugin Provider Preset / Override unerwartet: (%+v, %v)", prov, ok)
	}

	// 4. Update bei gleicher Revision -> keine Änderung; bei neuer Revision -> atomares Update inkl. .install.json + Skill-Reload.
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/plugins update acme/full"); err != nil || code != 0 {
		t.Fatalf("/plugins update (gleiche Revision) = (%d, %v)", code, err)
	}
	if !strings.Contains(stdout.String(), "aktuell") {
		t.Fatalf("Update bei gleicher Revision erwartet 'aktuell', bekam %q", stdout.String())
	}

	rev = "rev2222"
	if code, err := cmds.Run(context.Background(), "/plugins update acme/full"); err != nil || code != 0 {
		t.Fatalf("/plugins update (neue Revision) = (%d, %v)", code, err)
	}
	info2, ok, err := readInstallInfo(fullDir)
	if err != nil || !ok || info2.Revision != "rev2222" {
		t.Fatalf(".install.json nach Update unerwartet: %+v (%v, %v)", info2, ok, err)
	}
	promptText2, err := pluginsExt.config().Prompt("plugprompt")
	if err != nil || promptText2 != "Plugin prompt rev2222" {
		t.Fatalf("Plugin-Prompt nach Update unerwartet: (%q, %v)", promptText2, err)
	}
	if !strings.Contains(skillsExt.Listing(), "rev2222") {
		t.Fatalf("Skills nach Update nicht aktualisiert: %q", skillsExt.Listing())
	}

	// 5. Remove: Bundled-Plugin geschützt (Exit 1); Disk-Plugin entfernt Verzeichnis + gespeicherten Toggle.
	if code, err := cmds.Run(context.Background(), "/plugins remove skills"); err == nil || code != 1 {
		t.Fatalf("/plugins remove auf Bundled-Plugin hätte Exit 1 liefern müssen: (%d, %v)", code, err)
	}
	if code, err := cmds.Run(context.Background(), "/plugins off acme/full"); err != nil || code != 0 {
		t.Fatalf("/plugins off acme/full = (%d, %v)", code, err)
	}
	if code, err := cmds.Run(context.Background(), "/plugins remove acme/full"); err != nil || code != 0 {
		t.Fatalf("/plugins remove acme/full = (%d, %v)", code, err)
	}
	if isExistingDir(fullDir) {
		t.Fatal("acme/full Verzeichnis wurde durch remove nicht gelöscht")
	}
	if _, exists := pluginsExt.config().Get("plugins", "acme/full"); exists {
		t.Fatal("Gespeicherter Toggle für acme/full wurde durch remove nicht gelöscht")
	}
	for _, dir := range pluginsExt.plugins().Folders("") {
		if _, err := os.Stat(filepath.Join(dir, "tips.txt")); err == nil {
			t.Fatalf("tips.txt nach remove hätte entfernt sein müssen: %s", dir)
		}
	}
	_ = ag
	_ = plugins
}
