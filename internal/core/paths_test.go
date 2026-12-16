package core

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

func TestHomeAndPersonal(t *testing.T) {
	fakeUserHome := filepath.Join(t.TempDir(), "userhome")
	t.Setenv("HOME", fakeUserHome)
	t.Setenv("S0LITE_HOME", "")

	wantDefault := filepath.Join(fakeUserHome, ".s0lite")
	if got := Home(); got != wantDefault {
		t.Fatalf("Home() ohne S0LITE_HOME = %q, erwartet %q", got, wantDefault)
	}

	customHome := filepath.Join(t.TempDir(), "custom-s0lite")
	t.Setenv("S0LITE_HOME", customHome)
	if got := Home(); got != customHome {
		t.Fatalf("Home() mit S0LITE_HOME = %q, erwartet %q", got, customHome)
	}

	if got, want := Personal(""), filepath.Join(customHome, "config", ".s0lite"); got != want {
		t.Fatalf("Personal(\"\") = %q, erwartet %q", got, want)
	}
	if got, want := Personal("/"), filepath.Join(customHome, "config", ".s0lite"); got != want {
		t.Fatalf("Personal(\"/\") = %q, erwartet %q", got, want)
	}
	if got, want := Personal("/var/work/proj"), filepath.Join(customHome, "config", "var", "work", "proj", ".s0lite"); got != want {
		t.Fatalf("Personal(\"/var/work/proj\") = %q, erwartet %q", got, want)
	}
}

func TestProjectsExcludesHomeAndUserAgentsSkills(t *testing.T) {
	base := t.TempDir()
	fakeUserHome := filepath.Join(base, "user")
	t.Setenv("HOME", fakeUserHome)
	t.Setenv("S0LITE_HOME", "")

	// ~/.s0lite und ~/.agents/skills dürfen fakeUserHome nicht als Projekt markieren.
	if err := os.MkdirAll(filepath.Join(fakeUserHome, ".s0lite"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(fakeUserHome, ".agents", "skills"), 0o755); err != nil {
		t.Fatal(err)
	}

	projAgents := filepath.Join(fakeUserHome, "workspace", "parent")
	projS0 := filepath.Join(projAgents, "child-s0")
	projSkills := filepath.Join(projS0, "leaf-skills")

	if err := os.MkdirAll(projAgents, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projAgents, "AGENTS.md"), []byte("# rules\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projS0, ".s0lite"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projSkills, ".agents", "skills"), 0o755); err != nil {
		t.Fatal(err)
	}

	got := Projects(projSkills)
	if slices.Contains(got, fakeUserHome) {
		t.Fatalf("Projects(%q) darf Benutzer-Home %q nicht enthalten: %v", projSkills, fakeUserHome, got)
	}

	idxLeaf := slices.Index(got, projSkills)
	idxS0 := slices.Index(got, projS0)
	idxParent := slices.Index(got, projAgents)
	if idxLeaf == -1 || idxS0 == -1 || idxParent == -1 {
		t.Fatalf("erwartete Projekte fehlen in %v", got)
	}
	if !(idxLeaf < idxS0 && idxS0 < idxParent) {
		t.Fatalf("falsche Reihenfolge (nächstgelegener zuerst erwartet): %v", got)
	}
}

func TestTrustAndSetTrustConcurrentFlock(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)

	projA := filepath.Join(t.TempDir(), "projA")
	projB := filepath.Join(t.TempDir(), "projB")

	initial, err := Trust(projA)
	if err != nil {
		t.Fatalf("Trust(projA) Fehler: %v", err)
	}
	if initial != nil {
		t.Fatalf("initiales Trust(projA) = %v, erwartet nil", *initial)
	}

	if err := SetTrust(projA, true); err != nil {
		t.Fatalf("SetTrust(projA, true) Fehler: %v", err)
	}
	if err := SetTrust(projB, false); err != nil {
		t.Fatalf("SetTrust(projB, false) Fehler: %v", err)
	}

	vA, err := Trust(projA)
	if err != nil || vA == nil || !*vA {
		t.Fatalf("Trust(projA) = (%v, %v), erwartet true", vA, err)
	}
	vB, err := Trust(projB)
	if err != nil || vB == nil || *vB {
		t.Fatalf("Trust(projB) = (%v, %v), erwartet false", vB, err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			p := filepath.Join(home, "p", string(rune('a'+idx)))
			if err := SetTrust(p, idx%2 == 0); err != nil {
				t.Errorf("SetTrust parallel Fehler: %v", err)
			}
			if _, err := Trust(p); err != nil {
				t.Errorf("Trust parallel Fehler: %v", err)
			}
		}(i)
	}
	wg.Wait()
}

func TestRootsOrderAndSkills(t *testing.T) {
	base := t.TempDir()
	fakeUserHome := filepath.Join(base, "user")
	s0Home := filepath.Join(base, "s0home")
	t.Setenv("HOME", fakeUserHome)
	t.Setenv("S0LITE_HOME", s0Home)

	userAgents := filepath.Join(fakeUserHome, ".agents")
	if err := os.MkdirAll(userAgents, 0o755); err != nil {
		t.Fatal(err)
	}

	parent := filepath.Join(base, "work")
	cwd := filepath.Join(parent, "app")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}

	// Existierende Ordner anlegen
	personalCwd := Personal(cwd)
	personalParent := Personal(parent)
	personalGlobal := Personal("/")
	dotS0Cwd := filepath.Join(cwd, ".s0lite")
	dotAgentsCwd := filepath.Join(cwd, ".agents")
	dotS0Parent := filepath.Join(parent, ".s0lite") // bleibt unvertraut

	for _, dir := range []string{personalCwd, personalParent, personalGlobal, dotS0Cwd, dotAgentsCwd, dotS0Parent} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := SetTrust(cwd, true); err != nil {
		t.Fatal(err)
	}
	if err := SetTrust(parent, false); err != nil {
		t.Fatal(err)
	}

	rootsNoSkills := Roots(cwd, false)
	wantNoSkills := []string{personalCwd, dotS0Cwd, personalParent, personalGlobal}
	if !slices.Equal(rootsNoSkills, wantNoSkills) {
		t.Fatalf("Roots(cwd, false) = %v, erwartet %v", rootsNoSkills, wantNoSkills)
	}

	rootsWithSkills := Roots(cwd, true)
	wantWithSkills := []string{personalCwd, dotS0Cwd, dotAgentsCwd, personalParent, personalGlobal, userAgents}
	if !slices.Equal(rootsWithSkills, wantWithSkills) {
		t.Fatalf("Roots(cwd, true) = %v, erwartet %v", rootsWithSkills, wantWithSkills)
	}
}

func TestCommandPathResolution(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable() Fehler: %v", err)
	}

	emptyBin := t.TempDir()
	t.Setenv("PATH", emptyBin)
	if got := CommandPath(); got != exe {
		t.Fatalf("CommandPath() ohne PATH-Treffer = %q, erwartet %q", got, exe)
	}

	linkBin := t.TempDir()
	if err := os.Symlink(exe, filepath.Join(linkBin, "s0")); err != nil {
		t.Fatalf("Symlink fehlgeschlagen: %v", err)
	}
	t.Setenv("PATH", linkBin)
	if got := CommandPath(); got != "s0" {
		t.Fatalf("CommandPath() mit s0-Symlink = %q, erwartet \"s0\"", got)
	}
}

func TestTrustNullJSONReturnsError(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)

	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "trust.json"), []byte("null\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	proj := filepath.Join(t.TempDir(), "proj")
	if _, err := Trust(proj); err == nil {
		t.Fatal("Trust mit null in trust.json muss einen Fehler liefern")
	}
	if err := SetTrust(proj, true); err == nil {
		t.Fatal("SetTrust mit null in trust.json muss einen Fehler liefern statt zu paniken")
	}
}
