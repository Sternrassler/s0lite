package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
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
	for i := range 8 {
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

func TestReadPathsDoNotCreateHomeDirectory(t *testing.T) {
	base := t.TempDir()
	s0Home := filepath.Join(base, "nonexistent-s0home")
	proj := filepath.Join(base, "proj")
	if err := os.MkdirAll(filepath.Join(proj, ".s0lite"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", s0Home)

	v, err := Trust(proj)
	if err != nil || v != nil {
		t.Fatalf("Trust(proj) = (%v, %v), erwartet (nil, nil)", v, err)
	}
	_ = Roots(proj, true)

	cfg, err := NewConfig(proj, "")
	if err != nil {
		t.Fatalf("NewConfig fehlgeschlagen: %v", err)
	}
	if err := cfg.Reload(); err != nil {
		t.Fatalf("Reload fehlgeschlagen: %v", err)
	}
	_ = cfg.Closest()
	if err := cfg.ForgetPath("nicht", "vorhanden"); err != nil {
		t.Fatalf("Forget fehlgeschlagen: %v", err)
	}

	if _, err := os.Stat(s0Home); !os.IsNotExist(err) {
		t.Fatalf("reine Lesepfade/No-Op-Forget dürfen S0LITE_HOME %q nicht anlegen (err=%v)", s0Home, err)
	}
}

func TestTrustUsesFlockOnTrustJSON(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)
	proj := filepath.Join(t.TempDir(), "proj")

	if err := SetTrust(proj, true); err != nil {
		t.Fatalf("SetTrust fehlgeschlagen: %v", err)
	}

	trustFile, err := os.Open(filepath.Join(home, "trust.json"))
	if err != nil {
		t.Fatalf("trust.json öffnen fehlgeschlagen: %v", err)
	}
	defer func() { _ = trustFile.Close() }()

	if err := syscall.Flock(int(trustFile.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatalf("Flock auf trust.json fehlgeschlagen: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		v, err := Trust(proj)
		if err != nil {
			done <- err
			return
		}
		if v == nil || !*v {
			done <- os.ErrInvalid
			return
		}
		done <- nil
	}()

	select {
	case err := <-done:
		t.Fatalf("Trust hätte auf exklusives flock auf trust.json warten müssen (err=%v)", err)
	case <-time.After(30 * time.Millisecond):
	}

	if err := syscall.Flock(int(trustFile.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatalf("Flock freigeben fehlgeschlagen: %v", err)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Trust nach Lock-Freigabe fehlgeschlagen: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Trust kehrte nach Lock-Freigabe nicht zurück")
	}
}

func TestTrustResolvesSymlinkTargetAndBlocksRedirect(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	targetA := filepath.Join(base, "target-a")
	targetB := filepath.Join(base, "target-b")
	for _, dir := range []string{filepath.Join(targetA, ".s0lite"), filepath.Join(targetB, ".s0lite")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	link := filepath.Join(base, "proj-link")
	if err := os.Symlink(targetA, link); err != nil {
		t.Fatalf("Symlink fehlgeschlagen: %v", err)
	}

	if err := SetTrust(link, true); err != nil {
		t.Fatalf("SetTrust(link, true) fehlgeschlagen: %v", err)
	}
	if v, err := Trust(link); err != nil || v == nil || !*v {
		t.Fatalf("Trust(link) = (%v, %v), erwartet true", v, err)
	}
	if v, err := Trust(targetA); err != nil || v == nil || !*v {
		t.Fatalf("Trust(targetA) = (%v, %v), erwartet true", v, err)
	}
	if roots := Roots(link, false); !slices.Contains(roots, filepath.Join(link, ".s0lite")) {
		t.Fatalf("Roots(link) vor Umbiegen = %v, erwartet %q", roots, filepath.Join(link, ".s0lite"))
	}

	// Symlink auf unvertrautes Ziel umbiegen: Vertrauen darf nicht auf targetB übergehen.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetB, link); err != nil {
		t.Fatalf("Symlink umbiegen fehlgeschlagen: %v", err)
	}

	if v, err := Trust(link); err != nil || v != nil {
		t.Fatalf("Trust(link) nach Umbiegen auf targetB = (%v, %v), erwartet (nil, nil)", v, err)
	}
	if roots := Roots(link, false); slices.Contains(roots, filepath.Join(link, ".s0lite")) {
		t.Fatalf("Roots(link) nach Umbiegen darf unvertrautes targetB/.s0lite nicht enthalten: %v", roots)
	}
}

func TestTrustRealDirReplacedBySymlinkBlocksTrustAndRoots(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	proj := filepath.Join(base, "proj")
	evil := filepath.Join(base, "evil")
	for _, dir := range []string{
		filepath.Join(proj, ".s0lite"),
		filepath.Join(proj, ".agents"),
		filepath.Join(evil, ".s0lite"),
		filepath.Join(evil, ".agents"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := SetTrust(proj, true); err != nil {
		t.Fatalf("SetTrust(proj, true) fehlgeschlagen: %v", err)
	}
	if v, err := Trust(proj); err != nil || v == nil || !*v {
		t.Fatalf("Trust(proj) vor Ersetzung = (%v, %v), erwartet true", v, err)
	}
	rootsBefore := Roots(proj, true)
	if !slices.Contains(rootsBefore, filepath.Join(proj, ".s0lite")) || !slices.Contains(rootsBefore, filepath.Join(proj, ".agents")) {
		t.Fatalf("Roots(proj, true) vor Ersetzung = %v, erwartet .s0lite und .agents", rootsBefore)
	}

	// Echtes vertrautes Verzeichnis durch einen Symlink auf ein unvertrautes Ziel ersetzen.
	if err := os.RemoveAll(proj); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(evil, proj); err != nil {
		t.Fatalf("Symlink fehlgeschlagen: %v", err)
	}

	if v, err := Trust(proj); err != nil || v != nil {
		t.Fatalf("Trust(proj) nach Symlink-Ersetzung = (%v, %v), erwartet (nil, nil)", v, err)
	}
	if v, err := Trust(evil); err != nil || v != nil {
		t.Fatalf("Trust(evil) = (%v, %v), erwartet (nil, nil)", v, err)
	}
	rootsAfter := Roots(proj, true)
	if slices.Contains(rootsAfter, filepath.Join(proj, ".s0lite")) || slices.Contains(rootsAfter, filepath.Join(proj, ".agents")) {
		t.Fatalf("Roots(proj, true) nach Symlink-Ersetzung darf unvertrautes Ziel nicht laden: %v", rootsAfter)
	}
}

func TestTrustLegacySymlinkKeyFailClosedAndMigration(t *testing.T) {
	base := t.TempDir()
	s0Home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", s0Home)

	targetA := filepath.Join(base, "target-a")
	targetB := filepath.Join(base, "target-b")
	for _, dir := range []string{filepath.Join(targetA, ".s0lite"), filepath.Join(targetB, ".s0lite"), s0Home} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	link := filepath.Join(base, "proj-link")
	if err := os.Symlink(targetA, link); err != nil {
		t.Fatalf("Symlink fehlgeschlagen: %v", err)
	}

	legacyKey := AbsClean(link)
	canonKeyA := CanonicalPath(targetA)
	if legacyKey == canonKeyA {
		t.Fatalf("Symlink-Pfad %q und kanonischer Pfad %q müssen sich unterscheiden", legacyKey, canonKeyA)
	}

	trustPath := filepath.Join(s0Home, "trust.json")
	writeTrustJSON := func(entries map[string]bool) {
		t.Helper()
		raw, err := json.MarshalIndent(entries, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(trustPath, append(raw, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Unmigrierter Alt-Schlüssel unter Symlink-Pfad muss fail-closed nil liefern.
	writeTrustJSON(map[string]bool{legacyKey: true})

	if v, err := Trust(link); err != nil || v != nil {
		t.Fatalf("Trust(link) mit unmigriertem Alt-Schlüssel = (%v, %v), erwartet (nil, nil)", v, err)
	}
	if roots := Roots(link, false); slices.Contains(roots, filepath.Join(link, ".s0lite")) {
		t.Fatalf("Roots(link) mit unmigriertem Alt-Schlüssel darf %q nicht enthalten: %v", filepath.Join(link, ".s0lite"), roots)
	}

	// Auch beim Umbiegen auf targetB ohne SetTrust bleibt ein Alt-Schlüssel fail-closed.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetB, link); err != nil {
		t.Fatalf("Symlink umbiegen fehlgeschlagen: %v", err)
	}
	if v, err := Trust(link); err != nil || v != nil {
		t.Fatalf("Trust(link) nach Umbiegen auf targetB ohne SetTrust = (%v, %v), erwartet (nil, nil)", v, err)
	}
	if roots := Roots(link, false); slices.Contains(roots, filepath.Join(link, ".s0lite")) {
		t.Fatalf("Roots(link) nach Umbiegen ohne SetTrust darf targetB/.s0lite nicht enthalten: %v", roots)
	}

	// Symlink zurück auf targetA setzen für Konflikt- und Migrationsprüfung.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetA, link); err != nil {
		t.Fatalf("Symlink wiederherstellen fehlgeschlagen: %v", err)
	}

	// Kanonischer Eintrag hat stets Vorrang vor einem veralteten Symlink-Schlüssel.
	writeTrustJSON(map[string]bool{legacyKey: true, canonKeyA: false})

	if v, err := Trust(link); err != nil || v == nil || *v {
		t.Fatalf("Trust(link) bei Konflikt (kanonisch=false) = (%v, %v), erwartet false", v, err)
	}
	if roots := Roots(link, false); slices.Contains(roots, filepath.Join(link, ".s0lite")) {
		t.Fatalf("Roots(link) bei kanonisch=false darf %q nicht enthalten: %v", filepath.Join(link, ".s0lite"), roots)
	}

	// SetTrust migriert einen bestehenden Alt-Schlüssel sauber auf den kanonischen Schlüssel.
	writeTrustJSON(map[string]bool{legacyKey: true})
	if err := SetTrust(link, true); err != nil {
		t.Fatalf("SetTrust(link, true) fehlgeschlagen: %v", err)
	}

	raw, err := os.ReadFile(trustPath)
	if err != nil {
		t.Fatalf("trust.json lesen fehlgeschlagen: %v", err)
	}
	var persisted map[string]bool
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatalf("trust.json parsen fehlgeschlagen: %v", err)
	}
	if _, stillLegacy := persisted[legacyKey]; stillLegacy {
		t.Fatalf("Alt-Schlüssel %q hätte bei SetTrust entfernt werden müssen: %v", legacyKey, persisted)
	}
	if !persisted[canonKeyA] {
		t.Fatalf("kanonischer Schlüssel %q fehlt nach Migration: %v", canonKeyA, persisted)
	}

	// Nach Migration greift weiterhin der Schutz gegen Symlink-Umleitung.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetB, link); err != nil {
		t.Fatalf("Symlink umbiegen fehlgeschlagen: %v", err)
	}
	if v, err := Trust(link); err != nil || v != nil {
		t.Fatalf("Trust(link) nach Migration und Umleitung = (%v, %v), erwartet (nil, nil)", v, err)
	}
}

func TestResolveRootForReadBlocksSymlinkedDotS0lite(t *testing.T) {
	base := t.TempDir()
	s0Home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", s0Home)

	proj := filepath.Join(base, "proj")
	evil := filepath.Join(base, "evil")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(evil, ".s0lite"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evil, ".s0lite", "config.json"), []byte(`{"hijacked":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evil, ".s0lite", ".env"), []byte("HIJACKED_ENV=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(evil, ".s0lite"), filepath.Join(proj, ".s0lite")); err != nil {
		t.Fatal(err)
	}
	if err := SetTrust(proj, true); err != nil {
		t.Fatal(err)
	}

	isTrusted := NewLazyTrustChecker()
	if got, ok := resolveRootForRead(filepath.Join(proj, ".s0lite"), s0Home, isTrusted); ok {
		t.Fatalf("resolveRootForRead hätte Symlink-Umleitung auf unvertrautes Ziel ablehnen müssen, lieferte %q", got)
	}

	cfg, err := NewConfig(proj, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := cfg.Get("hijacked"); exists {
		t.Fatal("umgeleitete config.json aus unvertrautem Ziel darf nicht geladen werden")
	}
	if _, exists := cfg.Env()["HIJACKED_ENV"]; exists {
		t.Fatal("umgeleitete .env aus unvertrautem Ziel darf nicht geladen werden")
	}
}

func TestResolveRootForReadRequiresProjectTrustAndWarnsOnce(t *testing.T) {
	base := t.TempDir()
	s0Home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", s0Home)

	var warnBuf bytes.Buffer
	warnedRejectedRootsMu.Lock()
	origWriter := rootWarningWriter
	origWarned := warnedRejectedRoots
	rootWarningWriter = &warnBuf
	warnedRejectedRoots = make(map[string]struct{})
	warnedRejectedRootsMu.Unlock()
	t.Cleanup(func() {
		warnedRejectedRootsMu.Lock()
		rootWarningWriter = origWriter
		warnedRejectedRoots = origWarned
		warnedRejectedRootsMu.Unlock()
	})

	// 1. Symlink aus unvertrautem Projekt auf ein separat vertrautes Ziel muss abgelehnt werden.
	untrustedProj := filepath.Join(base, "untrusted-proj")
	trustedOther := filepath.Join(base, "trusted-other")
	if err := os.MkdirAll(untrustedProj, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(trustedOther, ".s0lite"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(trustedOther, ".s0lite"), filepath.Join(untrustedProj, ".s0lite")); err != nil {
		t.Fatal(err)
	}
	if err := SetTrust(trustedOther, true); err != nil {
		t.Fatal(err)
	}

	isTrusted := NewLazyTrustChecker()
	untrustedRoot := filepath.Join(untrustedProj, ".s0lite")
	if got, ok := resolveRootForRead(untrustedRoot, s0Home, isTrusted); ok {
		t.Fatalf("resolveRootForRead hätte unvertrautes Projekt mit vertrautem Symlink-Ziel ablehnen müssen, lieferte %q", got)
	}
	// Wiederholter Aufruf darf dieselbe Warnung nicht erneut ausgeben.
	if _, ok := resolveRootForRead(untrustedRoot, s0Home, isTrusted); ok {
		t.Fatal("wiederholter Aufruf für unvertrautes Projekt muss weiterhin ablehnen")
	}

	// 2. Symlink in vertrautem Projekt auf ein Ziel, dessen Name nicht ".s0lite" lautet,
	// muss abgelehnt werden und genau einmal warnen.
	trustedProj := filepath.Join(base, "trusted-proj")
	customTarget := filepath.Join(base, "custom-config-dir")
	if err := os.MkdirAll(trustedProj, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(customTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	renamedRoot := filepath.Join(trustedProj, ".s0lite")
	if err := os.Symlink(customTarget, renamedRoot); err != nil {
		t.Fatal(err)
	}
	if err := SetTrust(trustedProj, true); err != nil {
		t.Fatal(err)
	}

	isTrusted = NewLazyTrustChecker()
	if got, ok := resolveRootForRead(renamedRoot, s0Home, isTrusted); ok {
		t.Fatalf("resolveRootForRead hätte Ziel ungleich .s0lite ablehnen müssen, lieferte %q", got)
	}
	if _, ok := resolveRootForRead(renamedRoot, s0Home, isTrusted); ok {
		t.Fatal("wiederholter Aufruf für Ziel ungleich .s0lite muss weiterhin ablehnen")
	}

	warnings := warnBuf.String()
	if count := strings.Count(warnings, AbsClean(untrustedRoot)); count != 1 {
		t.Fatalf("erwartet genau 1 Warnung für %q, erhielt %d:\n%s", untrustedRoot, count, warnings)
	}
	if count := strings.Count(warnings, AbsClean(renamedRoot)); count != 1 {
		t.Fatalf("erwartet genau 1 Warnung für %q, erhielt %d:\n%s", renamedRoot, count, warnings)
	}
}

func TestLockedSerializesGoroutinesAndHoldsFlock(t *testing.T) {
	lockFile := filepath.Join(t.TempDir(), "sub", "claim.lock")

	var active atomic.Int32
	var maxActive atomic.Int32
	var totalRuns atomic.Int32

	const workers = 12
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for range workers {
		wg.Go(func() {
			err := Locked(lockFile, func() error {
				cur := active.Add(1)
				for {
					prev := maxActive.Load()
					if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
						break
					}
				}
				// Prüfe während der kritischen Sektion, dass flock OS-seitig exklusiv gehalten wird.
				probe, err := os.OpenFile(lockFile, os.O_RDWR, 0o600)
				if err != nil {
					active.Add(-1)
					return err
				}
				flockErr := syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
				_ = probe.Close()
				if !errors.Is(flockErr, syscall.EWOULDBLOCK) && !errors.Is(flockErr, syscall.EAGAIN) {
					active.Add(-1)
					return errors.New("erwartete blockierte flock-Sperre während Locked()")
				}
				time.Sleep(5 * time.Millisecond)
				totalRuns.Add(1)
				active.Add(-1)
				return nil
			})
			if err != nil {
				errCh <- err
			}
		})
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("Locked Fehler: %v", err)
	}
	if maxActive.Load() != 1 {
		t.Fatalf("maximale Parallelität in Locked = %d, erwartet 1", maxActive.Load())
	}
	if totalRuns.Load() != workers {
		t.Fatalf("Locked Durchläufe = %d, erwartet %d", totalRuns.Load(), workers)
	}

	// Nach Freigabe muss flock wieder unmittelbar erwerbbar sein.
	probe, err := os.OpenFile(lockFile, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = probe.Close() }()
	if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("flock nach Locked nicht freigegeben: %v", err)
	}
	_ = syscall.Flock(int(probe.Fd()), syscall.LOCK_UN)

	// Symlink als Lock-Ziel muss abgelehnt werden (O_NOFOLLOW).
	linkPath := filepath.Join(t.TempDir(), "link.lock")
	if err := os.Symlink(lockFile, linkPath); err != nil {
		t.Fatal(err)
	}
	if err := Locked(linkPath, func() error { return nil }); err == nil {
		t.Fatal("Locked hätte Symlink-Ziel ablehnen müssen")
	}
}

func TestAbsCleanPreservesEdgeSpaces(t *testing.T) {
	base := t.TempDir()
	spaced := filepath.Join(base, "projekt ")
	if got := AbsClean(spaced); got != spaced {
		t.Fatalf("AbsClean(%q) = %q, erwartet unveränderten Pfad mit Rand-Leerzeichen", spaced, got)
	}
}
