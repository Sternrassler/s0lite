package review

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	baseArgs := append([]string{
		"-c", "user.name=Test Author",
		"-c", "user.email=test@example.com",
		"-c", "commit.gpgsign=false",
	}, args...)
	cmd := exec.Command("git", baseArgs...)
	cmd.Dir = dir
	cmd.Env = GitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s fehlgeschlagen: %v\n%s", strings.Join(args, " "), dir, err, string(out))
	}
	return string(out)
}

func writeTestFile(t *testing.T, path string, data []byte, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", path, err)
	}
	if err := os.WriteFile(path, data, perm); err != nil {
		t.Fatalf("WriteFile %s: %v", path, err)
	}
	if err := os.Chmod(path, perm); err != nil {
		t.Fatalf("Chmod %s: %v", path, err)
	}
}

func setupTempGitRepo(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("MkdirAll repo: %v", err)
	}

	runTestGit(t, repoDir, "init")
	writeTestFile(t, filepath.Join(repoDir, "README.md"), []byte("line1\nline2\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "internal", "old_name.go"), []byte("package internal\n\nfunc Hello() string {\n\treturn \"hello\"\n}\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "script.sh"), []byte("#!/bin/sh\necho hi\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "to_delete.txt"), []byte("bye\n"), 0o644)
	runTestGit(t, repoDir, "add", ".")
	runTestGit(t, repoDir, "commit", "-m", "initial")

	return repoDir
}

func manipulateRepoGitConfig(t *testing.T, repoDir string) {
	t.Helper()
	cfgPath := filepath.Join(repoDir, ".git", "config")
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf(".git/config lesen: %v", err)
	}
	poison := "\n[diff]\n\tnoprefix = true\n\tmnemonicPrefix = true\n\tsrcPrefix = X/\n\tdstPrefix = Y/\n\talgorithm = patience\n\tcontext = 10\n\trenames = false\n[color]\n\tui = always\n\tdiff = always\n"
	if err := os.WriteFile(cfgPath, append(raw, []byte(poison)...), 0o644); err != nil {
		t.Fatalf(".git/config schreiben: %v", err)
	}
}

func setPoisonedGitEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_DIFF_OPTS", "-U15")
	t.Setenv("GIT_EXTERNAL_DIFF", "/bin/false")
	t.Setenv("GIT_CONFIG_PARAMETERS", "'diff.noprefix=true'")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_DIR", "/tmp/nonexistent-git-dir")
	t.Setenv("GIT_WORK_TREE", "/tmp/nonexistent-work-tree")
}

func TestGitEnvWhitelistRemovesInheritedGitVars(t *testing.T) {
	setPoisonedGitEnv(t)
	env := GitEnv()

	allowedKeys := map[string]bool{
		"PATH":                true,
		"HOME":                true,
		"LANG":                true,
		"LC_ALL":              true,
		"GIT_CONFIG_NOSYSTEM": true,
		"GIT_CONFIG_GLOBAL":   true,
		"GIT_TERMINAL_PROMPT": true,
	}

	got := make(map[string]string, len(env))
	for _, item := range env {
		k, v, ok := strings.Cut(item, "=")
		if !ok {
			t.Fatalf("ungültiger Env-Eintrag %q", item)
		}
		if !allowedKeys[k] {
			t.Fatalf("nicht erlaubte Env-Variable %q in GitEnv", k)
		}
		got[k] = v
	}

	if got["LANG"] != "C" || got["LC_ALL"] != "C" ||
		got["GIT_CONFIG_NOSYSTEM"] != "1" ||
		got["GIT_CONFIG_GLOBAL"] != "/dev/null" ||
		got["GIT_TERMINAL_PROMPT"] != "0" {
		t.Fatalf("unerwartete Whitelist-Werte: %+v", got)
	}
	for _, forbidden := range []string{"GIT_DIFF_OPTS", "GIT_EXTERNAL_DIFF", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_DIR", "GIT_WORK_TREE"} {
		if _, exists := got[forbidden]; exists {
			t.Fatalf("verbotene Variable %q darf nicht in GitEnv enthalten sein", forbidden)
		}
	}
}

func TestCommitCoverageAgainstManipulatedConfigAndEnv(t *testing.T) {
	repoDir := setupTempGitRepo(t)

	// Zweiter Commit: Änderung, neue Datei in cmd/, Binärdatei in assets/, Umbenennung in internal/.
	writeTestFile(t, filepath.Join(repoDir, "README.md"), []byte("line1\nline2-changed\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "cmd", "cli.go"), []byte("package main\n\nfunc main() {}\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "assets", "bin.dat"), []byte{0x00, 0x01, 0x02, 0x03, 0xff}, 0o644)
	runTestGit(t, repoDir, "mv", "internal/old_name.go", "internal/new_name.go")
	runTestGit(t, repoDir, "add", ".")
	runTestGit(t, repoDir, "commit", "-m", "second")

	// Manipuliere .git/config und setze schädliche GIT_*-Env-Variablen.
	manipulateRepoGitConfig(t, repoDir)
	setPoisonedGitEnv(t)

	cov, err := CollectCommitCoverage(context.Background(), repoDir, "HEAD~1", "HEAD")
	if err != nil {
		t.Fatalf("CollectCommitCoverage Fehler: %v", err)
	}

	if !IsValidSHA40(cov.BaseSHA) || !IsValidSHA40(cov.HeadSHA) || cov.BaseSHA == cov.HeadSHA {
		t.Fatalf("ungültige SHAs: base=%q head=%q", cov.BaseSHA, cov.HeadSHA)
	}
	if cov.DiffBytes != len(cov.Patch) || len(cov.DiffSHA256) != 64 {
		t.Fatalf("DiffBytes/DiffSHA256 inkonsistent: bytes=%d sha=%q", cov.DiffBytes, cov.DiffSHA256)
	}

	// Keine ANSI-Farbcodes, kanonische a/ und b/ Präfixe, kein X/ oder noprefix.
	if strings.Contains(cov.Patch, "\x1b[") {
		t.Fatalf("Patch darf keine ANSI-Farbsequenzen enthalten")
	}
	if !strings.Contains(cov.Patch, "diff --git a/README.md b/README.md") ||
		!strings.Contains(cov.Patch, "--- a/README.md") ||
		!strings.Contains(cov.Patch, "+++ b/README.md") {
		t.Fatalf("kanonische a/b-Präfixe fehlen im Patch:\n%s", cov.Patch)
	}
	if strings.Contains(cov.Patch, "--- X/") || strings.Contains(cov.Patch, "+++ Y/") {
		t.Fatalf("manipuliertes srcPrefix/dstPrefix darf nicht durchschlagen:\n%s", cov.Patch)
	}

	byPath := make(map[string]ManifestEntry, len(cov.Manifest))
	for _, entry := range cov.Manifest {
		byPath[entry.Path] = entry
	}
	if len(byPath) != 4 {
		t.Fatalf("erwartete 4 Manifesteinträge, bekam %d: %+v", len(byPath), cov.Manifest)
	}
	if binEntry, ok := byPath["assets/bin.dat"]; !ok || !binEntry.Binary || binEntry.Status != "A" {
		t.Fatalf("Binärdatei im Manifest unerwartet: %+v", binEntry)
	}
	if renEntry, ok := byPath["internal/new_name.go"]; !ok || renEntry.Status != "R" || renEntry.OldPath != "internal/old_name.go" || renEntry.Binary {
		t.Fatalf("Rename im Manifest unerwartet: %+v", renEntry)
	}
	if cliEntry, ok := byPath["cmd/cli.go"]; !ok || cliEntry.Status != "A" || cliEntry.Bundle != "cmd" {
		t.Fatalf("cmd/cli.go im Manifest unerwartet: %+v", cliEntry)
	}
	if readmeEntry, ok := byPath["README.md"]; !ok || readmeEntry.Status != "M" || readmeEntry.Bundle != "." {
		t.Fatalf("README.md im Manifest unerwartet: %+v", readmeEntry)
	}

	wantBundles := []string{".", "assets", "cmd", "internal"}
	gotBundles := make([]string, len(cov.Bundles))
	for i, b := range cov.Bundles {
		gotBundles[i] = b.Name
	}
	if !slices.Equal(gotBundles, wantBundles) {
		t.Fatalf("Bundles=%v, erwartet %v", gotBundles, wantBundles)
	}

	// Vorgänger-Pflichtprüfung muss umgekehrte Richtung ablehnen.
	if _, err := CollectCommitCoverage(context.Background(), repoDir, "HEAD", "HEAD~1"); err == nil {
		t.Fatal("CollectCommitCoverage hätte nicht-Vorgänger (HEAD -> HEAD~1) ablehnen müssen")
	}

	// Flag-Injection in Refs muss abgelehnt werden.
	if _, err := CollectCommitCoverage(context.Background(), repoDir, "--output=/tmp/x", "HEAD"); err == nil {
		t.Fatal("Ref mit führendem '-' muss abgelehnt werden")
	}
}

func TestWorkingTreeSnapshotFrozenModesDeletionsAndExclusions(t *testing.T) {
	repoDir := setupTempGitRepo(t)
	outsideTarget := filepath.Join(t.TempDir(), "outside-secret.txt")
	writeTestFile(t, outsideTarget, []byte("SECRET_DATA"), 0o600)
	outsideDir := t.TempDir()

	// Arbeitsbaum-Änderungen vorbereiten:
	// 1. Tracked Datei ändern
	writeTestFile(t, filepath.Join(repoDir, "README.md"), []byte("dirty\n"), 0o644)
	// 2. Dateimodus ändern (0644 -> 0755)
	if err := os.Chmod(filepath.Join(repoDir, "script.sh"), 0o755); err != nil {
		t.Fatalf("Chmod script.sh: %v", err)
	}
	// 3. Tracked Datei löschen
	if err := os.Remove(filepath.Join(repoDir, "to_delete.txt")); err != nil {
		t.Fatalf("Remove to_delete.txt: %v", err)
	}
	// 4. Untracked Text- und Binärdatei anlegen
	writeTestFile(t, filepath.Join(repoDir, "untracked.go"), []byte("package main\n// v1\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "untracked.bin"), []byte{0x00, 0x41, 0x42}, 0o644)
	// 5. Ausgeschlossene Pfade (.s0lite/** und excludeGlobs)
	writeTestFile(t, filepath.Join(repoDir, ".s0lite", "state.json"), []byte(`{"token":"nope"}`), 0o600)
	writeTestFile(t, filepath.Join(repoDir, "logs", "app.log"), []byte("log\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "vendor", "dep", "dep.go"), []byte("package dep\n"), 0o644)
	// 6. Symlinks (Datei und Verzeichnis) dürfen NICHT verfolgt werden
	if err := os.Symlink(outsideTarget, filepath.Join(repoDir, "evil_link.txt")); err != nil {
		t.Fatalf("Symlink Datei: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(repoDir, "evil_dir")); err != nil {
		t.Fatalf("Symlink Dir: %v", err)
	}

	manipulateRepoGitConfig(t, repoDir)
	setPoisonedGitEnv(t)

	snap, err := CreateWorkingTreeSnapshot(context.Background(), repoDir, []string{"**/*.log", "vendor/**"})
	if err != nil {
		t.Fatalf("CreateWorkingTreeSnapshot Fehler: %v", err)
	}

	// Nachträgliche Änderung auf Disk darf eingefrorenen Snapshot nicht verändern!
	writeTestFile(t, filepath.Join(repoDir, "untracked.go"), []byte("package main\n// MUTATED AFTER SNAPSHOT\n"), 0o644)

	if snap.SnapshotMode != SnapshotModeWorkingTree {
		t.Fatalf("SnapshotMode=%q, erwartet %q", snap.SnapshotMode, SnapshotModeWorkingTree)
	}
	if !IsValidSHA40(snap.HeadSHA) || len(snap.SnapshotSHA256) != 64 {
		t.Fatalf("ungültige SHAs im Snapshot: head=%q snap=%q", snap.HeadSHA, snap.SnapshotSHA256)
	}

	frozenUntracked, ok := snap.File("untracked.go")
	if !ok || frozenUntracked.Status != "untracked" || string(frozenUntracked.Content) != "package main\n// v1\n" {
		t.Fatalf("eingefrorene untracked.go unerwartet: ok=%v file=%+v content=%q", ok, frozenUntracked, string(frozenUntracked.Content))
	}

	frozenBin, ok := snap.File("untracked.bin")
	if !ok || !frozenBin.Binary {
		t.Fatalf("untracked.bin muss als binär erkannt werden: ok=%v file=%+v", ok, frozenBin)
	}

	frozenScript, ok := snap.File("script.sh")
	if !ok || frozenScript.Mode != 0o755 {
		t.Fatalf("Dateimodus von script.sh unerwartet: ok=%v mode=%o", ok, frozenScript.Mode)
	}

	if !slices.Equal(snap.Deleted, []string{"to_delete.txt"}) {
		t.Fatalf("Deleted=%v, erwartet [to_delete.txt]", snap.Deleted)
	}

	// Ausgeschlossene Dateien & Symlinks dürfen nicht im Snapshot enthalten sein.
	for _, forbidden := range []string{".git/config", ".s0lite/state.json", "logs/app.log", "vendor/dep/dep.go", "evil_link.txt", "evil_dir"} {
		if _, exists := snap.File(forbidden); exists {
			t.Fatalf("ausgeschlossene/Symlink-Datei %q darf nicht im Snapshot enthalten sein", forbidden)
		}
	}
	if !slices.Contains(snap.SkippedSymlinks, "evil_link.txt") || !slices.Contains(snap.SkippedSymlinks, "evil_dir") {
		t.Fatalf("SkippedSymlinks=%v muss beide Symlinks enthalten", snap.SkippedSymlinks)
	}

	// Prüfe Manifest auf Löschung + untracked + modified.
	manifestByPath := make(map[string]ManifestEntry, len(snap.Manifest))
	for _, m := range snap.Manifest {
		manifestByPath[m.Path] = m
	}
	if manifestByPath["to_delete.txt"].Status != "D" {
		t.Fatalf("Manifest für gelöschte Datei unerwartet: %+v", manifestByPath["to_delete.txt"])
	}
	if manifestByPath["untracked.go"].Status != "?" {
		t.Fatalf("Manifest für untracked.go unerwartet: %+v", manifestByPath["untracked.go"])
	}
	if manifestByPath["README.md"].Status != "M" {
		t.Fatalf("Manifest für README.md unerwartet: %+v", manifestByPath["README.md"])
	}

	// Neuer Snapshot nach Disk-Änderung liefert neuen SnapshotSHA256.
	snap2, err := CreateWorkingTreeSnapshot(context.Background(), repoDir, []string{"**/*.log", "vendor/**"})
	if err != nil {
		t.Fatalf("zweiter CreateWorkingTreeSnapshot Fehler: %v", err)
	}
	if snap2.SnapshotSHA256 == snap.SnapshotSHA256 {
		t.Fatal("SnapshotSHA256 muss sich nach Dateiänderung unterscheiden")
	}

	// Fehlerhaftes excludeGlobs muss fail-closed ablehnen.
	if _, err := CreateWorkingTreeSnapshot(context.Background(), repoDir, []string{"[unclosed"}); err == nil {
		t.Fatal("ungültiges excludeGlobs-Muster muss Fehler liefern")
	}
}
