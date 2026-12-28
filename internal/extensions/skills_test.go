package extensions

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func writeSkillMD(t *testing.T, root, dirName, content string) string {
	t.Helper()
	skillDir := filepath.Join(root, "skills", dirName)
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSkillsDiscoverPriorityTrustAndFirstLevelOnly(t *testing.T) {
	base := testutil.CanonicalTempDir(t)
	userHome := filepath.Join(base, "user")
	s0Home := filepath.Join(base, "s0home")
	t.Setenv("HOME", userHome)
	t.Setenv("S0LITE_HOME", s0Home)

	parent := filepath.Join(base, "org")
	cwd := filepath.Join(parent, "app")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}

	// Aktiviertes und deaktiviertes Disk-Plugin im globalen Root anlegen.
	globalRoot := core.Personal("/")
	enabledPlugin := filepath.Join(globalRoot, "plugins", "acme", "tools")
	disabledPlugin := filepath.Join(globalRoot, "plugins", "acme", "off")
	for _, dir := range []string{enabledPlugin, disabledPlugin} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(enabledPlugin, "plugin.json"), []byte(`{"name":"acme/tools"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(disabledPlugin, "plugin.json"), []byte(`{"name":"acme/off","disabled":true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	userAgents := filepath.Join(userHome, ".agents")
	cwdAgents := filepath.Join(cwd, ".agents")
	cwdDotS0 := filepath.Join(cwd, ".s0lite")
	cwdPersonal := core.Personal(cwd)

	// Skill "overlap": auf jeder Ebene vorhanden -> Personal(cwd) muss gewinnen.
	writeSkillMD(t, enabledPlugin, "overlap", "---\nname: overlap\ndescription: from-plugin\n---\n")
	writeSkillMD(t, userAgents, "overlap", "---\nname: overlap\ndescription: from-user-agents\n---\n")
	writeSkillMD(t, globalRoot, "overlap", "---\nname: overlap\ndescription: from-global\n---\n")
	writeSkillMD(t, cwdAgents, "overlap", "---\nname: overlap\ndescription: from-cwd-agents\n---\n")
	writeSkillMD(t, cwdDotS0, "overlap", "---\nname: overlap\ndescription: from-cwd-s0lite\n---\n")
	winOverlap := writeSkillMD(t, cwdPersonal, "overlap", "---\nname: overlap\ndescription: from-cwd-personal\n---\n")

	// Skill "proj-dot-wins": in Plugin, .agents, .s0lite -> .s0lite gewinnt vor .agents und Plugin.
	writeSkillMD(t, enabledPlugin, "proj-dot-wins", "---\nname: proj-dot-wins\ndescription: from-plugin\n---\n")
	writeSkillMD(t, cwdAgents, "proj-dot-wins", "---\nname: proj-dot-wins\ndescription: from-cwd-agents\n---\n")
	winDotS0 := writeSkillMD(t, cwdDotS0, "proj-dot-wins", "---\nname: proj-dot-wins\ndescription: from-cwd-s0lite\n---\n")

	// Skill "agents-wins": in Plugin und .agents -> .agents gewinnt vor Plugin.
	writeSkillMD(t, enabledPlugin, "agents-wins", "---\nname: agents-wins\ndescription: from-plugin\n---\n")
	winAgents := writeSkillMD(t, cwdAgents, "agents-wins", "---\nname: agents-wins\ndescription: from-cwd-agents\n---\n")

	// Skill "plugin-only" und "disabled-only"
	winPlugin := writeSkillMD(t, enabledPlugin, "plugin-only", "---\nname: plugin-only\ndescription: only-plugin\n---\n")
	writeSkillMD(t, disabledPlugin, "disabled-only", "---\nname: disabled-only\ndescription: should-not-load\n---\n")

	// Skill nur in unvertrautem Projekt (.agents/skills)
	writeSkillMD(t, cwdAgents, "untrusted-skill", "---\nname: untrusted-skill\ndescription: secret\n---\n")

	// Verschachtelter Skill (zweite Ebene skills/a/sub/SKILL.md) darf NICHT geladen werden.
	nestedDir := filepath.Join(cwdPersonal, "skills", "outer", "nested")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nestedDir, "SKILL.md"), []byte("---\nname: nested\ndescription: ignore\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	hooks := core.NewHookRegistry()
	plugins := core.NewPluginRegistry()
	cfg, err := core.NewConfigWithHooks(cwd, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	plugins.Load(cwd, cfg)

	skillsExt := NewSkillsExtension(cfg, hooks, plugins)
	beforeTrust := skillsExt.Discover()

	byName := make(map[string]Skill)
	for _, sk := range beforeTrust {
		byName[sk.Name] = sk
	}
	if _, exists := byName["untrusted-skill"]; exists {
		t.Fatal("Unvertrauter Projekt-Skill durfte vor /trust nicht geladen werden")
	}
	if _, exists := byName["disabled-only"]; exists {
		t.Fatal("Skill aus deaktiviertem Plugin durfte nicht geladen werden")
	}
	if _, exists := byName["nested"]; exists {
		t.Fatal("Verschachtelter Skill (zweite Ebene) durfte nicht geladen werden")
	}
	if byName["plugin-only"].Custom {
		t.Fatal("Plugin-Skill muss Custom=false (built-in) sein")
	}
	if !byName["overlap"].Custom {
		t.Fatal("Personal-Skill muss Custom=true sein")
	}

	// Nach Trust greifen .s0lite und .agents erst nach erneutem Discover().
	if err := core.SetTrust(cwd, true); err != nil {
		t.Fatal(err)
	}
	if cachedListing := skillsExt.Listing(); strings.Contains(cachedListing, "untrusted-skill") {
		t.Fatal("SkillsExtension darf ohne erneutes Discover() nicht implizit neu scannen")
	}

	afterTrust := skillsExt.Discover()
	byName = make(map[string]Skill)
	for _, sk := range afterTrust {
		byName[sk.Name] = sk
	}
	if byName["overlap"].Path != winOverlap {
		t.Fatalf("overlap Pfad = %q, erwartet Personal %q", byName["overlap"].Path, winOverlap)
	}
	if byName["proj-dot-wins"].Path != winDotS0 {
		t.Fatalf("proj-dot-wins Pfad = %q, erwartet .s0lite %q", byName["proj-dot-wins"].Path, winDotS0)
	}
	if byName["agents-wins"].Path != winAgents {
		t.Fatalf("agents-wins Pfad = %q, erwartet .agents %q", byName["agents-wins"].Path, winAgents)
	}
	if byName["plugin-only"].Path != winPlugin {
		t.Fatalf("plugin-only Pfad = %q, erwartet %q", byName["plugin-only"].Path, winPlugin)
	}
	if _, exists := byName["untrusted-skill"]; !exists {
		t.Fatal("Nach Trust + Discover() fehlt cwd/.agents/skills/untrusted-skill")
	}

	builtin, custom := skillsExt.Counts()
	if builtin != 1 || custom != 4 {
		t.Fatalf("Counts() = (%d built-in, %d custom), erwartet (1, 4)", builtin, custom)
	}
}

func TestSkillsFrontmatterParserListingAndSection(t *testing.T) {
	base := t.TempDir()
	userHome := filepath.Join(base, "user")
	s0Home := filepath.Join(base, "s0home")
	t.Setenv("HOME", userHome)
	t.Setenv("S0LITE_HOME", s0Home)

	proj := filepath.Join(base, "proj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Ohne Skills entfällt Section "skills".
	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	cfg, err := core.NewConfigWithHooks(proj, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	store := chat.NewStore(cfg, hooks, cmds, nil)
	ag := agent.NewAgent(store, nil, nil, hooks, cmds, cfg)

	skillsExt := NewSkillsExtension(cfg, hooks, plugins)
	testutil.InitPlugin(skillsExt.Plugin(), hooks, cmds)

	if listing := skillsExt.Listing(); listing != "" {
		t.Fatalf("Listing() ohne Skills = %q, erwartet leer", listing)
	}
	if secs := ag.Sections(context.Background()); len(secs) != 0 {
		t.Fatalf("Ohne Skills muss Section skills entfallen: %#v", secs)
	}

	// 2. Mehrzeilige Fortsetzungszeilen, Fallback auf Ordnername und 160-Runen-Limit prüfen.
	personal := core.Personal(proj)
	longDesc := strings.Repeat("ä", 520)
	pMulti := writeSkillMD(t, personal, "multi-skill", "---\ndescription: First line\n  second line\n  third line\nother: ignored\n---\nBody\n")
	pLong := writeSkillMD(t, personal, "long-skill", "---\nname: \"long-name\"\ndescription: >\n  "+longDesc+"\n---\n")
	pNoFM := writeSkillMD(t, personal, "plain-folder", "# Just markdown\n")

	skillsExt.Discover()
	skills := skillsExt.Skills()
	if len(skills) != 3 {
		t.Fatalf("Skills Anzahl = %d, erwartet 3: %#v", len(skills), skills)
	}
	byDir := make(map[string]Skill)
	for _, sk := range skills {
		byDir[sk.DirName] = sk
	}

	if byDir["multi-skill"].Name != "multi-skill" {
		t.Fatalf("Fallback auf Ordnername fehlgeschlagen: %q", byDir["multi-skill"].Name)
	}
	if byDir["multi-skill"].Description != "First line second line third line" {
		t.Fatalf("Mehrzeilige Description unerwartet: %q", byDir["multi-skill"].Description)
	}

	longSk := byDir["long-skill"]
	if longSk.Name != "long-name" {
		t.Fatalf("Quoted name = %q, erwartet \"long-name\"", longSk.Name)
	}
	if !utf8.ValidString(longSk.Description) {
		t.Fatal("Abgeschnittene Description ist kein gültiges UTF-8")
	}
	if gotRunes := len([]rune(longSk.Description)); gotRunes != 160 {
		t.Fatalf("Description Runenlänge = %d, erwartet 160", gotRunes)
	}
	if byDir["plain-folder"].Name != "plain-folder" || byDir["plain-folder"].Description != "" {
		t.Fatalf("Skill ohne Frontmatter unerwartet: %#v", byDir["plain-folder"])
	}

	if err := cfg.Save(map[string]any{"skills": map[string]any{"mode": "full"}}, true); err != nil {
		t.Fatalf("cfg.Save: %v", err)
	}
	listing := skillsExt.Listing()
	for _, wantLine := range []string{
		pMulti + " | multi-skill | First line second line third line",
		pLong + " | long-name | " + strings.Repeat("ä", 160),
		pNoFM + " | plain-folder | ",
	} {
		if !strings.Contains(listing, wantLine) {
			t.Fatalf("Listing() fehlt Zeile %q:\n%s", wantLine, listing)
		}
	}

	secs := ag.Sections(context.Background())
	if len(secs) != 1 || secs[0].Name != "skills" {
		t.Fatalf("skills Section unerwartet: %#v", secs)
	}
	if !strings.Contains(secs[0].Text, "Read and follow only relevant skills, once each") || !strings.Contains(secs[0].Text, pMulti) {
		t.Fatalf("skills Section Inhalt unerwartet: %q", secs[0].Text)
	}
}

func TestSkillsFrontmatterSanitizesControlSequences(t *testing.T) {
	name, desc := parseSkillFrontmatter(
		"---\nname: \"\x1b[31mevil\x1b[0m\x07-skill\"\ndescription: \"safe\x1b]0;title\x07\x00 text\u0085more\"\n---\n",
		"fallback-dir",
	)
	if name != "evil-skill" {
		t.Fatalf("bereinigter Name = %q, erwartet %q", name, "evil-skill")
	}
	if desc != "safe textmore" {
		t.Fatalf("bereinigte Description = %q, erwartet %q", desc, "safe textmore")
	}
	if strings.ContainsAny(name+desc, "\x1b\x00\x07\x7f") {
		t.Fatalf("Steuerzeichen im Frontmatter nicht entfernt: name=%q desc=%q", name, desc)
	}

	// Wenn name nur aus Steuersequenzen besteht, greift der bereinigte Ordnername als Fallback.
	onlyCtrlName, _ := parseSkillFrontmatter(
		"---\nname: \"\x1b[31m\x1b[0m\"\n---\n",
		"\x1b[32mclean-dir\x1b[0m",
	)
	if onlyCtrlName != "clean-dir" {
		t.Fatalf("Fallback-Name nach Bereinigung = %q, erwartet %q", onlyCtrlName, "clean-dir")
	}
}
