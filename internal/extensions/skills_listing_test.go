package extensions

import (
	"strings"
	"testing"

	"github.com/Sternrassler/s0lite/internal/core"
)

func TestSkillsListingModesMaxDescAndFilters(t *testing.T) {
	dir := t.TempDir()
	cfg, err := core.NewConfig(dir, dir)
	if err != nil {
		t.Fatalf("NewConfig: %v", err)
	}
	ext := NewSkillsExtension(cfg, nil, nil)
	longDesc := "Use this skill when auditing code architecture, security boundaries, and long-running workflows across repositories."
	ext.discovered = true
	ext.skills = []Skill{
		{Name: "alpha", Path: "/skills/alpha/SKILL.md", Description: longDesc},
		{Name: "beta-review", Path: "/skills/beta/SKILL.md", Description: "Short beta description."},
		{Name: "gamma", Path: "/skills/gamma/SKILL.md", Description: "Gamma description."},
	}

	// Default mode is compact with 80 runes max description.
	out := ext.Listing()
	lines := strings.Split(out, "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 lines, got %d: %q", len(lines), out)
	}
	if !strings.HasSuffix(lines[0], "…") {
		t.Fatalf("expected compact truncation ellipsis on alpha: %q", lines[0])
	}
	if strings.Contains(lines[0], "across repositories.") {
		t.Fatalf("expected alpha description to be truncated: %q", lines[0])
	}

	// Explicit max_description_chars: 0 renders as "path | name" without trailing pipe or ellipsis.
	if err := cfg.Save(map[string]any{
		"skills": map[string]any{"mode": "compact", "max_description_chars": 0},
	}, true); err != nil {
		t.Fatalf("cfg.Save: %v", err)
	}
	out = ext.Listing()
	if got, _, _ := strings.Cut(out, "\n"); got != "/skills/alpha/SKILL.md | alpha" {
		t.Fatalf("expected names-like output for max_description_chars=0, got %q", got)
	}

	// Mode "full" keeps full description.
	if err := cfg.Save(map[string]any{
		"skills": map[string]any{"mode": "full"},
	}, true); err != nil {
		t.Fatalf("cfg.Save: %v", err)
	}
	if !strings.Contains(ext.Listing(), "across repositories.") {
		t.Fatalf("expected full description in full mode")
	}

	// Mode "names" omits descriptions.
	if err := cfg.Save(map[string]any{
		"skills": map[string]any{"mode": "names"},
	}, true); err != nil {
		t.Fatalf("cfg.Save: %v", err)
	}
	if strings.Contains(ext.Listing(), "Short beta description.") {
		t.Fatalf("expected no descriptions in names mode")
	}

	// Include + exclude: exclude wins on overlap.
	if err := cfg.Save(map[string]any{
		"skills": map[string]any{
			"mode":    "names",
			"include": []string{"alpha", "beta-*"},
			"exclude": []string{"beta-review"},
		},
	}, true); err != nil {
		t.Fatalf("cfg.Save: %v", err)
	}
	out = ext.Listing()
	if out != "/skills/alpha/SKILL.md | alpha" {
		t.Fatalf("expected only alpha after include+exclude, got %q", out)
	}
}
