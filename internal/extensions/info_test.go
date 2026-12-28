package extensions

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func TestInfoCommandFullDiagnosticsAndHook(t *testing.T) {
	base := t.TempDir()
	userHome := filepath.Join(base, "user")
	s0Home := filepath.Join(userHome, ".s0lite")
	t.Setenv("HOME", userHome)
	t.Setenv("S0LITE_HOME", s0Home)

	cwd := filepath.Join(userHome, "workspace", "demo")
	untrustedSub := filepath.Join(userHome, "workspace")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(untrustedSub, "AGENTS.md"), []byte("untrusted\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(core.Personal(cwd), 0o755); err != nil {
		t.Fatal(err)
	}
	personalCtx := filepath.Join(core.Personal(cwd), "AGENTS.md")
	if err := os.WriteFile(personalCtx, []byte("personal context\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	globalRoot := core.Personal("/")
	enabledPlugin := filepath.Join(globalRoot, "plugins", "acme", "onplug")
	disabledPlugin := filepath.Join(globalRoot, "plugins", "acme", "offplug")
	for _, d := range []string{enabledPlugin, disabledPlugin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(enabledPlugin, "plugin.json"), []byte(`{"name":"acme/onplug"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(disabledPlugin, "plugin.json"), []byte(`{"name":"acme/offplug","disabled":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	skillPath := writeSkillMD(t, core.Personal(cwd), "helper", "---\nname: helper\ndescription: helps\n---\n")

	if err := os.WriteFile(filepath.Join(core.Personal(cwd), "config.json"), []byte(`{"provider":"openai","model":"gpt-4o"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	plugins.RegisterBundled(core.Plugin{Name: "bundled-demo"})

	cfg, err := core.NewConfigWithHooks(cwd, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	plugins.Load(cwd, cfg)

	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	store := chat.NewStore(cfg, hooks, cmds, ui)
	modelExt := NewModelExtension(cfg, hooks, nil, ui)
	testutil.InitPlugin(modelExt.Plugin(), hooks, cmds)
	ctxExt := NewContextExtension(cfg, hooks)
	skillsExt := NewSkillsExtension(cfg, hooks, plugins)
	headerExt := NewHeaderExtension(cfg, hooks, plugins, ui, ctxExt, skillsExt)
	infoExt := NewInfoExtension(cfg, hooks, plugins, store, nil, ui, headerExt, ctxExt, skillsExt, modelExt)
	infoExt.ExecutableFunc = func() (string, error) { return "/usr/local/bin/s0lite", nil }
	infoExt.CommandPathFunc = func() string { return "s0" }
	testutil.InitPlugin(infoExt.Plugin(), hooks, cmds)

	hooks.After("extensions.info.info", 0, func(c *core.Call) error {
		if len(c.Args) > 1 {
			if extras, ok := c.Args[1].(map[string]any); ok {
				extras["session_socket"] = "/tmp/s0lite-test.sock"
			}
		}
		if len(c.Args) > 0 {
			if secs, ok := c.Args[0].(*[]InfoSection); ok && secs != nil {
				*secs = append(*secs,
					InfoSection{Title: "CustomHook", Lines: []string{"hook-line-1"}},
					InfoSection{Title: "EmptyHookSection", Lines: []string{"   "}},
				)
			}
		}
		return nil
	})

	code, err := cmds.Run(context.Background(), "/info")
	if err != nil || code != 0 {
		t.Fatalf("/info Fehler (%d, %v)", code, err)
	}

	wantPersonalCwd := filepath.Join("~", ".s0lite", "config", strings.TrimPrefix(cwd, string(filepath.Separator)), ".s0lite")

	out := stdout.String()
	for _, want := range []string{
		"s0lite " + core.Version,
		runtime.Version(),
		"/usr/local/bin/s0lite",
		"Command: s0",
		"CWD: " + cwd,
		"Chat ID: " + store.ID(),
		"Session socket: /tmp/s0lite-test.sock",
		"Provider: openai",
		"Model: gpt-4o",
		"Config roots:",
		wantPersonalCwd + " (read-write)",
		"~/.s0lite/config/.s0lite (read)",
		"Untrusted:",
		untrustedSub,
		"Context:",
		personalCtx,
		"Plugins:",
		"bundled-demo (on)",
		"acme/onplug (on)",
		"acme/offplug (off)",
		"Skills:",
		"helper — " + skillPath,
		"CustomHook:",
		"hook-line-1",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("/info fehlt %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "EmptyHookSection") {
		t.Fatalf("Leerer Abschnitt EmptyHookSection hätte entfallen müssen:\n%s", out)
	}
}

func TestInfoCommandOmitsEmptySections(t *testing.T) {
	base := t.TempDir()
	userHome := filepath.Join(base, "user")
	s0Home := filepath.Join(userHome, ".s0lite")
	t.Setenv("HOME", userHome)
	t.Setenv("S0LITE_HOME", s0Home)

	cleanDir := filepath.Join(base, "clean")
	if err := os.MkdirAll(cleanDir, 0o755); err != nil {
		t.Fatal(err)
	}

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	cfg, err := core.NewConfigWithHooks(cleanDir, "", hooks)
	if err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	ctxExt := NewContextExtension(cfg, hooks)
	skillsExt := NewSkillsExtension(cfg, hooks, plugins)
	headerExt := NewHeaderExtension(cfg, hooks, plugins, ui, ctxExt, skillsExt)
	infoExt := NewInfoExtension(cfg, hooks, plugins, nil, nil, ui, headerExt, ctxExt, skillsExt, nil)
	testutil.InitPlugin(infoExt.Plugin(), hooks, cmds)

	code, err := cmds.Run(context.Background(), "/info")
	if err != nil || code != 0 {
		t.Fatalf("/info Fehler (%d, %v)", code, err)
	}

	out := stdout.String()
	for _, absent := range []string{
		"Session:",
		"Session socket:",
		"Model:",
		"Untrusted:",
		"Context:",
		"Plugins:",
		"Skills:",
	} {
		if strings.Contains(out, absent) {
			t.Fatalf("Leerer Abschnitt %q darf in /info nicht erscheinen:\n%s", absent, out)
		}
	}
	if !strings.Contains(out, "System:") || !strings.Contains(out, "Config roots:") {
		t.Fatalf("System/Config roots fehlen in /info:\n%s", out)
	}
}

func TestInfoCollectAndCommandSanitizeTerminalSequences(t *testing.T) {
	base := t.TempDir()
	userHome := filepath.Join(base, "user")
	s0Home := filepath.Join(userHome, ".s0lite")
	t.Setenv("HOME", userHome)
	t.Setenv("S0LITE_HOME", s0Home)

	evilParent := filepath.Join(userHome, "repo-\x1b[31mred\x1b[0m")
	cwd := filepath.Join(evilParent, "app")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evilParent, "AGENTS.md"), []byte("untrusted\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeSkillMD(t, core.Personal(cwd), "ansi-skill", "---\nname: \"\x1b[31mbad-skill\x1b[0m\"\ndescription: desc\n---\n")

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	plugins.RegisterBundled(core.Plugin{Name: "plug-\x1b[32mgreen\x1b[0m"})

	cfg, err := core.NewConfigWithHooks(cwd, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	plugins.Load(cwd, cfg)

	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	ctxExt := NewContextExtension(cfg, hooks)
	skillsExt := NewSkillsExtension(cfg, hooks, plugins)
	headerExt := NewHeaderExtension(cfg, hooks, plugins, ui, ctxExt, skillsExt)
	infoExt := NewInfoExtension(cfg, hooks, plugins, nil, nil, ui, headerExt, ctxExt, skillsExt, nil)
	testutil.InitPlugin(infoExt.Plugin(), hooks, cmds)

	hooks.After("extensions.info.info", 0, func(c *core.Call) error {
		if len(c.Args) > 0 {
			if secs, ok := c.Args[0].(*[]InfoSection); ok && secs != nil {
				*secs = append(*secs,
					InfoSection{Title: "Hook\x1b[33mTitle\x1b[0m", Lines: []string{"val-\x1b]0;evil\x07ok"}},
					InfoSection{Title: "OnlyANSI", Lines: []string{"\x1b[31m\x1b[0m"}},
				)
			}
		}
		return nil
	})

	sections, err := infoExt.Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect Fehler: %v", err)
	}
	for _, sec := range sections {
		if strings.Contains(sec.Title, "\x1b") {
			t.Fatalf("Section-Titel enthält ESC: %q", sec.Title)
		}
		if sec.Title == "OnlyANSI" {
			t.Fatalf("Abschnitt mit ausschließlich ANSI-Sequenzen hätte entfallen müssen: %#v", sec)
		}
		for _, line := range sec.Lines {
			if strings.Contains(line, "\x1b") || strings.Contains(line, "\x07") {
				t.Fatalf("Section %q enthält Steuerzeichen: %q", sec.Title, line)
			}
		}
	}

	code, err := cmds.Run(context.Background(), "/info")
	if err != nil || code != 0 {
		t.Fatalf("/info Fehler (%d, %v)", code, err)
	}
	out := stdout.String()
	if strings.Contains(out, "\x1b") || strings.Contains(out, "\x07") {
		t.Fatalf("/info-Ausgabe enthält unerwartete Steuerzeichen: %q", out)
	}
	for _, want := range []string{"repo-red", "bad-skill", "plug-green (on)", "HookTitle:", "val-ok"} {
		if !strings.Contains(out, want) {
			t.Fatalf("/info-Ausgabe fehlt bereinigter Wert %q:\n%s", want, out)
		}
	}
}
