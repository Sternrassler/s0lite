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

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	cfg, err := core.NewConfigWithHooks(cwd, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	store := chat.NewStore(cfg, hooks, cmds, nil)
	ag := agent.NewAgent(store, nil, nil, hooks, cmds, cfg)

	ctxExt := NewContextExtension(cfg, hooks)
	ctxExt.Register(hooks, cmds)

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
	ctxExt.Register(hooks, cmds)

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
