package extensions

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func TestContextFilesOrderTrustAndSection(t *testing.T) {
	base := t.TempDir()
	userHome := filepath.Join(base, "user")
	s0Home := filepath.Join(base, "s0home")
	t.Setenv("HOME", userHome)
	t.Setenv("S0LITE_HOME", s0Home)

	parent := filepath.Join(base, "org")
	cwd := filepath.Join(parent, "app")
	for _, d := range []string{
		cwd,
		filepath.Join(cwd, ".s0lite"),
		filepath.Join(parent, ".s0lite"),
		core.Personal(cwd),
		core.Personal(parent),
		core.Personal("/"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	pCwdPersonal := filepath.Join(core.Personal(cwd), "AGENTS.md")
	pCwdDot := filepath.Join(cwd, ".s0lite", "AGENTS.md")
	pCwdRoot := filepath.Join(cwd, "AGENTS.md")
	pParentPersonal := filepath.Join(core.Personal(parent), "AGENTS.md")
	pParentDot := filepath.Join(parent, ".s0lite", "AGENTS.md")
	pParentRoot := filepath.Join(parent, "AGENTS.md")
	pGlobal := filepath.Join(core.Personal("/"), "AGENTS.md")

	writeFile := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(pGlobal, "rule-global\n")
	writeFile(pParentRoot, "rule-parent-root\n")
	writeFile(pParentDot, "rule-parent-dot\n")
	writeFile(pParentPersonal, "rule-parent-personal\n")
	writeFile(pCwdRoot, "rule-cwd-root\n")
	writeFile(pCwdDot, "rule-cwd-dot\n")
	writeFile(pCwdPersonal, "rule-cwd-personal\n")

	cmds := core.NewCommandRegistry()
	hooks := core.NewHookRegistry()
	cfg, err := core.NewConfigWithHooks(cwd, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	store := chat.NewStore(cfg, hooks, cmds, nil)
	ag := agent.NewAgent(store, nil, nil, hooks, cmds, cfg)

	ctxExt := NewContextExtension(cfg, hooks)
	testutil.InitPlugin(ctxExt.Plugin(), hooks, cmds)

	// Vor /trust dürfen projektlokale AGENTS.md und .s0lite/AGENTS.md nicht geladen werden.
	untrustedFiles := ctxExt.Files(cwd)
	wantUntrusted := []string{pCwdPersonal, pParentPersonal, pGlobal}
	if !slices.Equal(untrustedFiles, wantUntrusted) {
		t.Fatalf("Files vor Trust = %v, erwartet %v", untrustedFiles, wantUntrusted)
	}

	// Nach /trust greifen auch die projektlokalen Dateien in exakter Reihenfolge.
	if err := core.SetTrust(cwd, true); err != nil {
		t.Fatal(err)
	}
	if err := core.SetTrust(parent, true); err != nil {
		t.Fatal(err)
	}

	trustedFiles := ctxExt.Files(cwd)
	wantTrusted := []string{
		pCwdPersonal,
		pCwdDot,
		pCwdRoot,
		pParentPersonal,
		pParentDot,
		pParentRoot,
		pGlobal,
	}
	if !slices.Equal(trustedFiles, wantTrusted) {
		t.Fatalf("Files nach Trust = %v, erwartet %v", trustedFiles, wantTrusted)
	}

	// Text() liefert fernster -> nächster als <file path="...">\n...\n</file>.
	text := ctxExt.Text()
	wantBlocks := []string{
		"<file path=\"" + pGlobal + "\">\nrule-global\n</file>",
		"<file path=\"" + pParentRoot + "\">\nrule-parent-root\n</file>",
		"<file path=\"" + pParentDot + "\">\nrule-parent-dot\n</file>",
		"<file path=\"" + pParentPersonal + "\">\nrule-parent-personal\n</file>",
		"<file path=\"" + pCwdRoot + "\">\nrule-cwd-root\n</file>",
		"<file path=\"" + pCwdDot + "\">\nrule-cwd-dot\n</file>",
		"<file path=\"" + pCwdPersonal + "\">\nrule-cwd-personal\n</file>",
	}
	lastPos := -1
	for _, block := range wantBlocks {
		idx := strings.Index(text, block)
		if idx < 0 {
			t.Fatalf("Text() fehlt Block %q:\n%s", block, text)
		}
		if idx <= lastPos {
			t.Fatalf("Text() Reihenfolge (fern -> nah) verletzt bei %q:\n%s", block, text)
		}
		lastPos = idx
	}

	// agent.sections registriert "context" über prompts/context.md.
	secs := ag.Sections(context.Background())
	if len(secs) != 1 || secs[0].Name != "context" {
		t.Fatalf("Sections unerwartet: %#v", secs)
	}
	if !strings.Contains(secs[0].Text, "Instructions from AGENTS.md files that apply here.") {
		t.Fatalf("context-Template aus prompts/context.md fehlt: %q", secs[0].Text)
	}
	if !strings.Contains(secs[0].Text, "rule-cwd-personal") {
		t.Fatalf("context-Section enthält {files}-Inhalt nicht: %q", secs[0].Text)
	}
}

func TestContextOmittedWhenNoFilesAndRejectsSymlinkEscape(t *testing.T) {
	base := t.TempDir()
	userHome := filepath.Join(base, "user")
	s0Home := filepath.Join(base, "s0home")
	t.Setenv("HOME", userHome)
	t.Setenv("S0LITE_HOME", s0Home)

	proj := filepath.Join(base, "proj")
	evil := filepath.Join(base, "evil")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(evil, ".s0lite"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evil, ".s0lite", "AGENTS.md"), []byte("EVIL"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(evil, ".s0lite"), filepath.Join(proj, ".s0lite")); err != nil {
		t.Fatal(err)
	}
	if err := core.SetTrust(proj, true); err != nil {
		t.Fatal(err)
	}

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	cfg, err := core.NewConfigWithHooks(proj, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	store := chat.NewStore(cfg, hooks, cmds, nil)
	ag := agent.NewAgent(store, nil, nil, hooks, cmds, cfg)

	ctxExt := NewContextExtension(cfg, hooks)
	testutil.InitPlugin(ctxExt.Plugin(), hooks, cmds)

	if files := ctxExt.Files(proj); len(files) != 0 {
		t.Fatalf("Umgeleitetes .s0lite/AGENTS.md darf nicht geladen werden: %v", files)
	}
	if txt := ctxExt.Text(); txt != "" {
		t.Fatalf("Text() ohne Dateien muss leer sein, bekam %q", txt)
	}
	if secs := ag.Sections(context.Background()); len(secs) != 0 {
		t.Fatalf("Ohne AGENTS.md muss Section context entfallen, bekam %#v", secs)
	}
}

func TestContextAndSkillsIsolation(t *testing.T) {
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	s0liteHome := filepath.Join(tmp, "s0lite-home")
	parentDir := filepath.Join(tmp, "workspace")
	projDir := filepath.Join(parentDir, "repo")
	t.Setenv("HOME", homeDir)
	t.Setenv("S0LITE_HOME", s0liteHome)
	t.Setenv("S0LITE_ISOLATE", "")

	writeFile := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// AGENTS.md on global personal, parent, and project levels.
	writeFile(filepath.Join(core.Personal("/"), "AGENTS.md"), "GLOBAL")
	writeFile(filepath.Join(parentDir, "AGENTS.md"), "PARENT")
	writeFile(filepath.Join(projDir, "AGENTS.md"), "PROJECT")

	// Config in parent .s0lite/config.json (must stay loaded even when S0LITE_ISOLATE=1).
	writeFile(filepath.Join(parentDir, ".s0lite", "config.json"), `{"customFlag":"from-parent"}`)

	// Skills in ~/.agents/skills, parent/.agents/skills, and proj/.s0lite/skills.
	writeFile(filepath.Join(homeDir, ".agents", "skills", "global-skill", "SKILL.md"), "---\nname: global-skill\ndescription: global\n---\n")
	writeFile(filepath.Join(parentDir, ".agents", "skills", "parent-skill", "SKILL.md"), "---\nname: parent-skill\ndescription: parent\n---\n")
	writeFile(filepath.Join(projDir, ".s0lite", "skills", "local-skill", "SKILL.md"), "---\nname: local-skill\ndescription: local\n---\n")

	if err := core.SetTrust(parentDir, true); err != nil {
		t.Fatal(err)
	}
	if err := core.SetTrust(projDir, true); err != nil {
		t.Fatal(err)
	}

	skillNames := func(ext *SkillsExtension) map[string]bool {
		m := make(map[string]bool)
		for _, sk := range ext.Discover() {
			m[sk.Name] = true
		}
		return m
	}

	// 1. Normal mode: inherits AGENTS.md, skills, and config.
	cfg, err := core.NewConfigWithHooks(projDir, "", core.NewHookRegistry())
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := cfg.Get("customFlag"); !ok || v != "from-parent" {
		t.Fatalf("expected parent config loaded, got ok=%v v=%v", ok, v)
	}
	ctxExt := NewContextExtension(cfg, core.NewHookRegistry())
	skillsExt := NewSkillsExtension(cfg, core.NewHookRegistry(), core.NewPluginRegistry())
	if got := ctxExt.Files(projDir); len(got) < 3 {
		t.Fatalf("normal mode expected >=3 AGENTS.md files, got %v", got)
	}
	names := skillNames(skillsExt)
	if !names["global-skill"] || !names["parent-skill"] || !names["local-skill"] {
		t.Fatalf("normal mode expected all 3 skills, got %v", names)
	}

	// 2. S0LITE_ISOLATE=1: isolates AGENTS.md and skills to projDir, keeps config.json.
	t.Setenv("S0LITE_ISOLATE", "1")
	if v, ok := cfg.Get("customFlag"); !ok || v != "from-parent" {
		t.Fatalf("isolated mode must keep config.json inheritance, got ok=%v v=%v", ok, v)
	}
	gotFiles := ctxExt.Files(projDir)
	if len(gotFiles) != 1 || gotFiles[0] != filepath.Join(projDir, "AGENTS.md") {
		t.Fatalf("isolated mode expected only project AGENTS.md, got %v", gotFiles)
	}
	names = skillNames(skillsExt)
	if names["global-skill"] || names["parent-skill"] || !names["local-skill"] {
		t.Fatalf("isolated mode expected only local-skill, got %v", names)
	}

	// 3. context.isolate: true in config.json without env override.
	t.Setenv("S0LITE_ISOLATE", "")
	writeFile(filepath.Join(projDir, ".s0lite", "config.json"), `{"context":{"isolate":true}}`)
	if err := cfg.Reload(); err != nil {
		t.Fatal(err)
	}
	gotFiles = ctxExt.Files(projDir)
	if len(gotFiles) != 1 || gotFiles[0] != filepath.Join(projDir, "AGENTS.md") {
		t.Fatalf("config isolate=true expected only project AGENTS.md, got %v", gotFiles)
	}
	names = skillNames(skillsExt)
	if names["global-skill"] || names["parent-skill"] || !names["local-skill"] {
		t.Fatalf("config isolate=true expected only local-skill, got %v", names)
	}

	// 4. S0LITE_ISOLATE=0 overrides context.isolate: true.
	t.Setenv("S0LITE_ISOLATE", "0")
	if got := ctxExt.Files(projDir); len(got) < 3 {
		t.Fatalf("S0LITE_ISOLATE=0 override expected >=3 AGENTS.md files, got %v", got)
	}
	names = skillNames(skillsExt)
	if !names["global-skill"] || !names["parent-skill"] || !names["local-skill"] {
		t.Fatalf("S0LITE_ISOLATE=0 override expected all 3 skills, got %v", names)
	}

	// 5. Untrusted cwd in isolated mode omits project AGENTS.md.
	t.Setenv("S0LITE_ISOLATE", "1")
	untrustedDir := filepath.Join(parentDir, "untrusted")
	writeFile(filepath.Join(untrustedDir, "AGENTS.md"), "UNTRUSTED")
	if got := ctxExt.Files(untrustedDir); len(got) != 0 {
		t.Fatalf("untrusted isolated dir expected 0 AGENTS.md files, got %v", got)
	}
}

func TestSkillsIsolationCacheInvalidationAndSymlinkEscape(t *testing.T) {
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	s0liteHome := filepath.Join(tmp, "s0lite-home")
	outsideDir := filepath.Join(tmp, "outside-skills")
	projDir := filepath.Join(tmp, "repo")
	t.Setenv("HOME", homeDir)
	t.Setenv("S0LITE_HOME", s0liteHome)
	t.Setenv("S0LITE_ISOLATE", "")

	writeFile := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeFile(filepath.Join(homeDir, ".agents", "skills", "global-skill", "SKILL.md"), "---\nname: global-skill\ndescription: g\n---\n")
	writeFile(filepath.Join(outsideDir, "escaped-skill", "SKILL.md"), "---\nname: escaped-skill\ndescription: e\n---\n")
	writeFile(filepath.Join(projDir, ".s0lite", "config.json"), `{"context":{"isolate":false}}`)
	if err := os.Symlink(outsideDir, filepath.Join(projDir, ".s0lite", "skills")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	if err := core.SetTrust(projDir, true); err != nil {
		t.Fatal(err)
	}

	cfg, err := core.NewConfigWithHooks(projDir, "", core.NewHookRegistry())
	if err != nil {
		t.Fatal(err)
	}
	ext := NewSkillsExtension(cfg, core.NewHookRegistry(), core.NewPluginRegistry())

	// Normal mode caches global skill.
	if err := ext.onKernelConfigure(nil); err != nil {
		t.Fatal(err)
	}
	hasGlobal := false
	for _, sk := range ext.Skills() {
		if sk.Name == "global-skill" {
			hasGlobal = true
		}
	}
	if !hasGlobal {
		t.Fatal("expected global-skill cached before isolation toggle")
	}

	// Flip context.isolate -> true at same cwd/pluginDirs and trigger onKernelConfigure.
	writeFile(filepath.Join(projDir, ".s0lite", "config.json"), `{"context":{"isolate":true}}`)
	if err := cfg.Reload(); err != nil {
		t.Fatal(err)
	}
	if err := ext.onKernelConfigure(nil); err != nil {
		t.Fatal(err)
	}
	for _, sk := range ext.Skills() {
		if sk.Name == "global-skill" || sk.Name == "escaped-skill" {
			t.Fatalf("unexpected skill leaked after isolation toggle: %s", sk.Name)
		}
	}
}

func TestIsolationRejectsSymlinkedSkillAndAgentsFileEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	cwd := filepath.Join(root, "proj")
	if err := os.MkdirAll(filepath.Join(cwd, ".s0lite", "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "AGENTS.md"), []byte("OUTSIDE_SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "AGENTS.md"), filepath.Join(cwd, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	outSkill := filepath.Join(outside, "esc-skill")
	if err := os.MkdirAll(outSkill, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outSkill, "SKILL.md"), []byte("---\nname: esc\ndescription: outside\n---\nbody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outSkill, filepath.Join(cwd, ".s0lite", "skills", "esc-skill")); err != nil {
		t.Fatal(err)
	}

	home := t.TempDir()
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("S0LITE_ISOLATE", "1")
	if err := core.SetTrust(cwd, true); err != nil {
		t.Fatal(err)
	}
	cfg, err := core.NewConfig(cwd, "")
	if err != nil {
		t.Fatal(err)
	}
	hooks := core.NewHookRegistry()
	ctxExt := NewContextExtension(cfg, hooks)
	if files := ctxExt.Files(cwd); len(files) != 0 {
		t.Fatalf("Symlink-AGENTS.md außerhalb cwd hätte verworfen werden müssen: %v", files)
	}
	skExt := NewSkillsExtension(cfg, hooks, core.NewPluginRegistry())
	t.Chdir(cwd)
	for _, sk := range skExt.Discover() {
		if sk.Name == "esc" {
			t.Fatalf("Symlink-Skill außerhalb cwd hätte verworfen werden müssen: %+v", sk)
		}
	}
}
