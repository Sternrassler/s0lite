package extensions

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func TestHeaderHierarchyClosestLocalDirAndTildeShortening(t *testing.T) {
	base := t.TempDir()
	userHome := filepath.Join(base, "user")
	s0Home := filepath.Join(userHome, ".s0lite")
	t.Setenv("HOME", userHome)
	t.Setenv("S0LITE_HOME", s0Home)

	parent := filepath.Join(userHome, "org")
	cwd := filepath.Join(parent, "app")
	localDir := filepath.Join(s0Home, "chats", "chat123")
	for _, d := range []string{
		cwd,
		localDir,
		core.Personal(cwd),
		filepath.Join(parent, ".s0lite"),
		core.Personal("/"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := core.SetTrust(parent, true); err != nil {
		t.Fatal(err)
	}
	// Global und LocalDir haben config.json; parent/.s0lite hat nur ein Verzeichnis (keine config.json).
	if err := os.WriteFile(filepath.Join(core.Personal("/"), "config.json"), []byte(`{"a":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "config.json"), []byte(`{"isolated":true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	hooks := core.NewHookRegistry()
	cfg, err := core.NewConfigWithHooks(cwd, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	headerExt := NewHeaderExtension(cfg, hooks, nil, nil, nil, nil)

	wantPersonalCwd := filepath.Join("~", ".s0lite", "config", strings.TrimPrefix(cwd, string(filepath.Separator)), ".s0lite")

	// Ohne LocalDir ist Personal(cwd) Closest() -> (read-write).
	shortList := headerExt.Hierarchy(false)
	wantShort := []string{
		wantPersonalCwd + " (read-write)",
		"~/.s0lite/config/.s0lite (read)",
	}
	if !slices.Equal(shortList, wantShort) {
		t.Fatalf("Hierarchy(false) = %v, erwartet %v", shortList, wantShort)
	}

	fullList := headerExt.Hierarchy(true)
	wantFull := []string{
		wantPersonalCwd + " (read-write)",
		"~/org/.s0lite (read)",
		"~/.s0lite/config/.s0lite (read)",
	}
	if !slices.Equal(fullList, wantFull) {
		t.Fatalf("Hierarchy(true) = %v, erwartet %v", fullList, wantFull)
	}

	// Mit LocalDir hat LocalDir Vorrang als (read-write), Personal(cwd) wird (read).
	cfgLocal, err := core.NewConfigWithHooks(cwd, localDir, hooks)
	if err != nil {
		t.Fatal(err)
	}
	headerLocal := NewHeaderExtension(cfgLocal, hooks, nil, nil, nil, nil)
	localShort := headerLocal.Hierarchy(false)
	wantLocalShort := []string{
		"~/.s0lite/chats/chat123 (read-write)",
		"~/.s0lite/config/.s0lite (read)",
	}
	if !slices.Equal(localShort, wantLocalShort) {
		t.Fatalf("Hierarchy(false) mit LocalDir = %v, erwartet %v", localShort, wantLocalShort)
	}
	localFull := headerLocal.Hierarchy(true)
	wantLocalFull := []string{
		"~/.s0lite/chats/chat123 (read-write)",
		wantPersonalCwd + " (read)",
		"~/org/.s0lite (read)",
		"~/.s0lite/config/.s0lite (read)",
	}
	if !slices.Equal(localFull, wantLocalFull) {
		t.Fatalf("Hierarchy(true) mit LocalDir = %v, erwartet %v", localFull, wantLocalFull)
	}
}

func TestHeaderKernelStartOutputWarningInitHintContextAndSkills(t *testing.T) {
	base := t.TempDir()
	userHome := filepath.Join(base, "user")
	s0Home := filepath.Join(userHome, ".s0lite")
	t.Setenv("HOME", userHome)
	t.Setenv("S0LITE_HOME", s0Home)
	t.Setenv("NO_COLOR", "1")

	parent := filepath.Join(userHome, "org")
	cwd := filepath.Join(parent, "proj")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	// Unvertrautes Projekt + globaler Root + Personal(parent)
	if err := os.WriteFile(filepath.Join(cwd, "AGENTS.md"), []byte("local-rule\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(core.Personal("/"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(core.Personal("/"), "config.json"), []byte(`{"global":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(core.Personal("/"), "AGENTS.md"), []byte("global-rule\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(core.Personal(parent), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(core.Personal(parent), "AGENTS.md"), []byte("parent-rule\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1 built-in Plugin-Skill + 2 custom Root-Skills anlegen.
	pluginDir := filepath.Join(core.Personal("/"), "plugins", "acme", "builtin")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.json"), []byte(`{"name":"acme/builtin"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	writeSkillMD(t, pluginDir, "builtin-one", "---\nname: builtin-one\ndescription: b1\n---\n")
	writeSkillMD(t, core.Personal("/"), "custom-one", "---\nname: custom-one\ndescription: c1\n---\n")
	writeSkillMD(t, core.Personal(parent), "custom-two", "---\nname: custom-two\ndescription: c2\n---\n")

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })

	cfg, err := core.NewConfigWithHooks(cwd, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	plugins.Load(cwd, cfg)
	kernel := core.NewKernel(cfg, hooks, cmds, plugins, ui)

	ctxExt := NewContextExtension(cfg, hooks)
	skillsExt := NewSkillsExtension(cfg, hooks, plugins)
	headerExt := NewHeaderExtension(cfg, hooks, plugins, ui, ctxExt, skillsExt)
	testutil.InitPlugin(headerExt.Plugin(), hooks, cmds)

	if err := kernel.Start(context.Background()); err != nil {
		t.Fatalf("kernel.Start Fehler: %v", err)
	}

	out := stdout.String()
	for _, want := range []string{
		"s0lite " + core.Version,
		"CWD: ~/org/proj",
		"▲ ",
		"/trust",
		"Configs:",
		"~/.s0lite/config/.s0lite",
		"(read-write)",
		"/init",
		"Context:",
		"Skills: 1 built-in, 2 custom",
		"/info",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("Header fehlt %q:\n%s", want, out)
		}
	}

	// Context-Reihenfolge: fernster (global) vor nächstem (Personal(parent)).
	wantParentCtx := filepath.Join("~", ".s0lite", "config", strings.TrimPrefix(parent, string(filepath.Separator)), ".s0lite", "AGENTS.md")
	idxGlobal := strings.Index(out, "~/.s0lite/config/.s0lite/AGENTS.md")
	idxParent := strings.Index(out, wantParentCtx)
	if idxGlobal < 0 || idxParent < 0 || idxGlobal > idxParent {
		t.Fatalf("Context-Reihenfolge (fern -> nah) unerwartet:\n%s", out)
	}

	// Sobald cwd einen eigenen Root hat und vertraut ist, entfallen ▲ /trust und /init-Hinweis.
	if err := core.SetTrust(cwd, true); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(core.Personal(cwd), 0o755); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if err := kernel.Start(context.Background()); err != nil {
		t.Fatalf("kernel.Start #2 Fehler: %v", err)
	}
	out2 := stdout.String()
	if strings.Contains(out2, "▲") {
		t.Fatalf("Nach Trust darf keine ▲-Warnung mehr erscheinen:\n%s", out2)
	}
	if strings.Contains(out2, "/init") {
		t.Fatalf("Mit eigenem Root darf kein /init-Hinweis mehr erscheinen:\n%s", out2)
	}
}

func TestHeaderSanitizesTerminalSequencesInPaths(t *testing.T) {
	base := t.TempDir()
	userHome := filepath.Join(base, "user")
	s0Home := filepath.Join(userHome, ".s0lite")
	t.Setenv("HOME", userHome)
	t.Setenv("S0LITE_HOME", s0Home)
	t.Setenv("NO_COLOR", "1")

	evilParent := filepath.Join(userHome, "org-\x1b[31mevil\x1b[0m")
	cwd := filepath.Join(evilParent, "proj-\x1b]0;title\x07app")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evilParent, "AGENTS.md"), []byte("untrusted\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(core.Personal(cwd), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(core.Personal(cwd), "AGENTS.md"), []byte("personal\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })

	cfg, err := core.NewConfigWithHooks(cwd, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	kernel := core.NewKernel(cfg, hooks, cmds, plugins, ui)
	ctxExt := NewContextExtension(cfg, hooks)
	skillsExt := NewSkillsExtension(cfg, hooks, plugins)
	headerExt := NewHeaderExtension(cfg, hooks, plugins, ui, ctxExt, skillsExt)
	testutil.InitPlugin(headerExt.Plugin(), hooks, cmds)

	for _, line := range headerExt.Hierarchy(true) {
		if strings.Contains(line, "\x1b") || strings.Contains(line, "\x07") {
			t.Fatalf("Hierarchy enthält Steuerzeichen: %q", line)
		}
	}

	if err := kernel.Start(context.Background()); err != nil {
		t.Fatalf("kernel.Start Fehler: %v", err)
	}
	out := stdout.String()
	if strings.Contains(out, "\x1b") || strings.Contains(out, "\x07") {
		t.Fatalf("Header-Ausgabe enthält unerwartete Steuerzeichen: %q", out)
	}
	for _, want := range []string{
		"CWD: ~/org-evil/proj-app",
		"▲ Untrusted: ~/org-evil — run /trust",
		"Context:",
		"org-evil/proj-app/.s0lite/AGENTS.md",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("Header fehlt bereinigte Ausgabe %q:\n%s", want, out)
		}
	}
}
