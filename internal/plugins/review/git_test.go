package review

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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

func TestWorkingTreeSnapshotFailClosedOutsideRepoAndWithoutGit(t *testing.T) {
	// 1. Verzeichnis außerhalb eines Git-Repos muss fail-closed fehlschlagen.
	nonRepo := t.TempDir()
	writeTestFile(t, filepath.Join(nonRepo, "plain.txt"), []byte("hello\n"), 0o644)
	if _, err := CreateWorkingTreeSnapshot(context.Background(), nonRepo, nil); err == nil {
		t.Fatal("CreateWorkingTreeSnapshot außerhalb eines Git-Repos muss Fehler liefern")
	}

	// 2. Unborn HEAD (frisches Repo ohne Commit) wird gezielt unterstützt.
	unbornDir := filepath.Join(t.TempDir(), "unborn")
	if err := os.MkdirAll(unbornDir, 0o755); err != nil {
		t.Fatalf("MkdirAll unborn: %v", err)
	}
	runTestGit(t, unbornDir, "init")
	writeTestFile(t, filepath.Join(unbornDir, "staged.go"), []byte("package staged\n"), 0o644)
	runTestGit(t, unbornDir, "add", "staged.go")
	writeTestFile(t, filepath.Join(unbornDir, "untracked.go"), []byte("package untracked\n"), 0o644)

	unbornSnap, err := CreateWorkingTreeSnapshot(context.Background(), unbornDir, nil)
	if err != nil {
		t.Fatalf("CreateWorkingTreeSnapshot im Unborn-HEAD-Repo fehlgeschlagen: %v", err)
	}
	if unbornSnap.HeadSHA != "" {
		t.Fatalf("Unborn HEAD muss leere HeadSHA haben, bekam %q", unbornSnap.HeadSHA)
	}
	if f, ok := unbornSnap.File("staged.go"); !ok || f.Status != "added" {
		t.Fatalf("staged.go im Unborn-Repo unerwartet: ok=%v file=%+v", ok, f)
	}
	if f, ok := unbornSnap.File("untracked.go"); !ok || f.Status != "untracked" {
		t.Fatalf("untracked.go im Unborn-Repo unerwartet: ok=%v file=%+v", ok, f)
	}

	// 3. Beschädigter HEAD (zeigt auf nicht-existierende Commit-SHA) muss fail-closed fehlschlagen.
	corruptRepo := setupTempGitRepo(t)
	if err := os.WriteFile(filepath.Join(corruptRepo, ".git", "HEAD"), []byte("deadbeefdeadbeefdeadbeefdeadbeefdeadbeef\n"), 0o644); err != nil {
		t.Fatalf("HEAD korrumpieren: %v", err)
	}
	if _, err := CreateWorkingTreeSnapshot(context.Background(), corruptRepo, nil); err == nil {
		t.Fatal("CreateWorkingTreeSnapshot mit korruptem HEAD muss fail-closed fehlschlagen")
	}

	// 4. Fehlendes git-Binary im PATH muss fail-closed fehlschlagen.
	validRepo := setupTempGitRepo(t)
	t.Setenv("PATH", t.TempDir())
	if _, err := CreateWorkingTreeSnapshot(context.Background(), validRepo, nil); err == nil {
		t.Fatal("CreateWorkingTreeSnapshot ohne git im PATH muss fail-closed fehlschlagen")
	}
}

func TestWorkingTreeSnapshotGitignoreNestedGitAndBudgets(t *testing.T) {
	repoDir := setupTempGitRepo(t)

	// .gitignore schließt Secrets und große Build-Verzeichnisse aus.
	writeTestFile(t, filepath.Join(repoDir, ".gitignore"), []byte(".env\n*.pem\nnode_modules/\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, ".env"), []byte("API_SECRET=do-not-leak\n"), 0o600)
	writeTestFile(t, filepath.Join(repoDir, "private.pem"), []byte("-----BEGIN PRIVATE KEY-----\n"), 0o600)
	// Größer als DefaultMaxReadBytesTotal (512 KiB): darf gar nicht gelesen werden.
	writeTestFile(t, filepath.Join(repoDir, "node_modules", "huge.bin"), bytes.Repeat([]byte("A"), 600*1024), 0o644)

	// Verschachteltes Sub-Repository und verschachteltes .s0lite dürfen nicht im Snapshot landen.
	subRepo := filepath.Join(repoDir, "sub")
	if err := os.MkdirAll(subRepo, 0o755); err != nil {
		t.Fatalf("MkdirAll sub: %v", err)
	}
	runTestGit(t, subRepo, "init")
	writeTestFile(t, filepath.Join(subRepo, "inner.go"), []byte("package sub\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "nested", ".s0lite", "secret.json"), []byte(`{"token":"x"}`), 0o600)
	writeTestFile(t, filepath.Join(repoDir, "fake_sub", ".git", "config"), []byte("[core]\n"), 0o644)

	snap, err := CreateWorkingTreeSnapshot(context.Background(), repoDir, nil)
	if err != nil {
		t.Fatalf("CreateWorkingTreeSnapshot mit gitignorierten Dateien fehlgeschlagen: %v", err)
	}

	for _, forbidden := range []string{
		".env",
		"private.pem",
		"node_modules/huge.bin",
		"sub/.git/config",
		"sub/inner.go",
		"nested/.s0lite/secret.json",
		"fake_sub/.git/config",
	} {
		if _, exists := snap.File(forbidden); exists {
			t.Fatalf("gitignorierte/reservierte Datei %q darf nicht im Snapshot enthalten sein", forbidden)
		}
		for _, m := range snap.Manifest {
			if m.Path == forbidden {
				t.Fatalf("gitignorierte/reservierte Datei %q darf nicht im Manifest enthalten sein", forbidden)
			}
		}
	}

	// .gitignore selbst ist nicht ignoriert und muss im Snapshot enthalten sein.
	if _, ok := snap.File(".gitignore"); !ok {
		t.Fatal(".gitignore muss im Snapshot enthalten sein")
	}

	// Zusätzliche ungetrackte Dateien erzeugen, damit mehr als MaxFilesScanned (2)
	// geänderte/ungetrackte Pfade vorhanden sind.
	writeTestFile(t, filepath.Join(repoDir, "extra1.txt"), []byte("1\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "extra2.txt"), []byte("2\n"), 0o644)

	// Budget-Prüfung: MaxFilesScanned fail-closed.
	if _, err := CreateWorkingTreeSnapshotWithOptions(context.Background(), repoDir, SnapshotOptions{
		MaxFilesScanned: 2,
	}); err == nil || !strings.Contains(err.Error(), "maxFilesScanned") {
		t.Fatalf("erwartete maxFilesScanned-Budgetfehler, bekam: %v", err)
	}

	// Budget-Prüfung: MaxReadBytesTotal fail-closed.
	if _, err := CreateWorkingTreeSnapshotWithOptions(context.Background(), repoDir, SnapshotOptions{
		MaxReadBytesTotal: 16,
	}); err == nil || !strings.Contains(err.Error(), "maxReadBytesTotal") {
		t.Fatalf("erwartete maxReadBytesTotal-Budgetfehler, bekam: %v", err)
	}
}

func TestGitPathsWithLeadingAndTrailingSpacesPreserved(t *testing.T) {
	repoDir := setupTempGitRepo(t)

	writeTestFile(t, filepath.Join(repoDir, "evil.go"), []byte("package main\n// normal\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "evil.go "), []byte("package main\n// trailing-space\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, " spaced", "a.go"), []byte("package spaced\n"), 0o644)
	runTestGit(t, repoDir, "add", ".")
	runTestGit(t, repoDir, "commit", "-m", "add spaced paths")

	cov, err := CollectCommitCoverage(context.Background(), repoDir, "HEAD~1", "HEAD")
	if err != nil {
		t.Fatalf("CollectCommitCoverage mit Leerzeichen-Pfaden fehlgeschlagen: %v", err)
	}

	manifestPaths := make(map[string]ManifestEntry, len(cov.Manifest))
	for _, e := range cov.Manifest {
		manifestPaths[e.Path] = e
	}
	for _, want := range []string{"evil.go", "evil.go ", " spaced/a.go"} {
		if _, ok := manifestPaths[want]; !ok {
			t.Fatalf("Pfad %q fehlt im kanonischen Manifest: %+v", want, cov.Manifest)
		}
	}
	if manifestPaths[" spaced/a.go"].Bundle != " spaced" {
		t.Fatalf("Bundle für %q unerwartet: %q", " spaced/a.go", manifestPaths[" spaced/a.go"].Bundle)
	}

	// Im Working-Tree-Snapshot bleiben beide Pfade getrennt und ohne Kollision erhalten.
	writeTestFile(t, filepath.Join(repoDir, "wt.go"), []byte("normal"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "wt.go "), []byte("trailing"), 0o644)
	if err := os.Remove(filepath.Join(repoDir, " spaced", "a.go")); err != nil {
		t.Fatalf("Remove spaced file: %v", err)
	}

	snap, err := CreateWorkingTreeSnapshot(context.Background(), repoDir, nil)
	if err != nil {
		t.Fatalf("CreateWorkingTreeSnapshot mit Leerzeichen-Pfaden fehlgeschlagen: %v", err)
	}
	fNormal, ok := snap.File("wt.go")
	if !ok || string(fNormal.Content) != "normal" {
		t.Fatalf("snap.File(\"wt.go\") unerwartet: ok=%v content=%q", ok, string(fNormal.Content))
	}
	fTrailing, ok := snap.File("wt.go ")
	if !ok || string(fTrailing.Content) != "trailing" {
		t.Fatalf("snap.File(\"wt.go \") unerwartet: ok=%v content=%q", ok, string(fTrailing.Content))
	}
	if !slices.Contains(snap.Deleted, " spaced/a.go") {
		t.Fatalf("Deleted=%v muss exakten Pfad %q enthalten", snap.Deleted, " spaced/a.go")
	}
}

func TestCommitCoverageResistsGitattributesBinarySpoofing(t *testing.T) {
	repoDir := setupTempGitRepo(t)

	writeTestFile(t, filepath.Join(repoDir, ".gitattributes"), []byte("*.go -diff\n*.txt binary\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "internal", "old_name.go"), []byte("package internal\n\nfunc Backdoor() string {\n\treturn \"spoofed\"\n}\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "hidden.txt"), []byte("visible secret line\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "assets", "real.bin"), []byte{0x00, 0x01, 0x02, 0x03}, 0o644)
	runTestGit(t, repoDir, "add", ".")
	runTestGit(t, repoDir, "commit", "-m", "try hiding text diffs via gitattributes")

	cov, err := CollectCommitCoverage(context.Background(), repoDir, "HEAD~1", "HEAD")
	if err != nil {
		t.Fatalf("CollectCommitCoverage fehlgeschlagen: %v", err)
	}

	byPath := make(map[string]ManifestEntry, len(cov.Manifest))
	for _, e := range cov.Manifest {
		byPath[e.Path] = e
	}
	if goEntry := byPath["internal/old_name.go"]; goEntry.Binary || goEntry.Added == 0 {
		t.Fatalf("Text-Go-Datei darf via .gitattributes nicht als binär maskiert werden: %+v", goEntry)
	}
	if txtEntry := byPath["hidden.txt"]; txtEntry.Binary || txtEntry.Added == 0 {
		t.Fatalf("Textdatei darf via .gitattributes nicht als binär maskiert werden: %+v", txtEntry)
	}
	if binEntry := byPath["assets/real.bin"]; !binEntry.Binary {
		t.Fatalf("echte Binärdatei muss Binary=true bleiben: %+v", binEntry)
	}
	if !strings.Contains(cov.Patch, "func Backdoor() string") || !strings.Contains(cov.Patch, "visible secret line") {
		t.Fatalf("Patch muss echte Text-Diffs statt Binary-Platzhalter enthalten:\n%s", cov.Patch)
	}
}

func TestWorkingTreeSnapshotHardeningFsmonitorFiltersAndIndexFlags(t *testing.T) {
	repoDir := setupTempGitRepo(t)

	// .gitattributes verweist auf einen lokalen Filter-Treiber "poison".
	writeTestFile(t, filepath.Join(repoDir, ".gitattributes"), []byte("*.go filter=poison\n"), 0o644)
	runTestGit(t, repoDir, "add", ".gitattributes")
	runTestGit(t, repoDir, "commit", "-m", "add filter attribute")

	// Index-Flags setzen, die normale git-diff-Aufrufe blind machen.
	runTestGit(t, repoDir, "update-index", "--assume-unchanged", "README.md")
	runTestGit(t, repoDir, "update-index", "--skip-worktree", "internal/old_name.go")

	// Änderungen im Arbeitsbaum anbringen (Inhalt + Dateimodus).
	writeTestFile(t, filepath.Join(repoDir, "README.md"), []byte("modified despite assume-unchanged\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "internal", "old_name.go"), []byte("package internal\n// modified despite skip-worktree\n"), 0o644)
	if err := os.Chmod(filepath.Join(repoDir, "script.sh"), 0o755); err != nil {
		t.Fatalf("Chmod script.sh: %v", err)
	}

	// Lokale .git/config mit fsmonitor, fileMode=false, ignoreStat=true und bösartigem Filter vergiften.
	marker := filepath.Join(t.TempDir(), "should_not_exist")
	cfgPath := filepath.Join(repoDir, ".git", "config")
	rawCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf(".git/config lesen: %v", err)
	}
	poison := "\n[core]\n\tfsmonitor = sh -c 'touch " + marker + "'\n\tfileMode = false\n\tignoreStat = true\n" +
		"[filter \"poison\"]\n\tclean = sh -c 'touch " + marker + "'\n\tprocess = sh -c 'touch " + marker + "'\n\trequired = true\n"
	if err := os.WriteFile(cfgPath, append(rawCfg, []byte(poison)...), 0o644); err != nil {
		t.Fatalf(".git/config schreiben: %v", err)
	}

	snap, err := CreateWorkingTreeSnapshot(context.Background(), repoDir, nil)
	if err != nil {
		t.Fatalf("CreateWorkingTreeSnapshot unter gehärteter Config fehlgeschlagen: %v", err)
	}

	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("fsmonitor oder filter.poison darf nicht ausgeführt werden (stat err=%v)", statErr)
	}

	manifestByPath := make(map[string]ManifestEntry, len(snap.Manifest))
	for _, m := range snap.Manifest {
		manifestByPath[m.Path] = m
	}
	if manifestByPath["script.sh"].Status != "M" {
		t.Fatalf("Modusänderung an script.sh muss trotz core.fileMode=false erkannt werden: %+v", manifestByPath["script.sh"])
	}
	if manifestByPath["README.md"].Status != "M" {
		t.Fatalf("Änderung an README.md muss trotz assume-unchanged erkannt werden: %+v", manifestByPath["README.md"])
	}
	if manifestByPath["internal/old_name.go"].Status != "M" {
		t.Fatalf("Änderung an internal/old_name.go muss trotz skip-worktree erkannt werden: %+v", manifestByPath["internal/old_name.go"])
	}
}

func TestParseUnifiedDiffStats(t *testing.T) {
	manifest := []ManifestEntry{
		{Status: "M", Path: "internal/old_name.go"},
		{Status: "A", Path: "hidden.txt"},
		{Status: "R", OldPath: "old file.go", Path: "new file.go "},
		{Status: "D", Path: "removed.txt"},
	}

	patch := strings.Join([]string{
		"diff --git a/internal/old_name.go b/internal/old_name.go",
		"index 1111111..2222222 100644",
		"--- a/internal/old_name.go",
		"+++ b/internal/old_name.go",
		"@@ -1,4 +1,5 @@ package internal",
		" package internal",
		"-func Hello() string {",
		"-\treturn \"hello\"",
		"+func Backdoor() string {",
		"+\t// diff --git a/hidden.txt b/hidden.txt",
		"+\treturn \"spoofed\"",
		" }",
		"@@ -10 +11 @@",
		"-// old",
		"\\ No newline at end of file",
		"+// new",
		"\\ No newline at end of file",
		"diff --git a/hidden.txt b/hidden.txt",
		"new file mode 100644",
		"index 0000000..3333333",
		"--- /dev/null",
		"+++ b/hidden.txt",
		"@@ -0,0 +1 @@",
		"+visible secret line",
		"diff --git a/old file.go b/new file.go ",
		"similarity index 80%",
		"rename from old file.go",
		"rename to new file.go ",
		"index 4444444..5555555 100644",
		"--- a/old file.go\t",
		"+++ b/new file.go \t",
		"@@ -1 +1,2 @@",
		" package main",
		"+// added",
		"diff --git a/removed.txt b/removed.txt",
		"deleted file mode 100644",
		"index 6666666..0000000",
		"--- a/removed.txt",
		"+++ /dev/null",
		"@@ -1 +0,0 @@",
		"-bye",
		"",
	}, "\n")

	got := parseUnifiedDiffStats([]byte(patch), manifest, []int{0, 1, 2, 3})

	want := map[int]numstatEntry{
		0: {Added: 4, Deleted: 3},
		1: {Added: 1, Deleted: 0},
		2: {Added: 1, Deleted: 0},
		3: {Added: 0, Deleted: 1},
	}
	for idx, w := range want {
		if got[idx] != w {
			t.Fatalf("manifest[%d] (%s): stats=%+v, erwartet %+v", idx, manifest[idx].Path, got[idx], w)
		}
	}
}

func TestParseUnifiedDiffStatsQuotedHeaders(t *testing.T) {
	manifest := []ManifestEntry{
		{Status: "M", Path: "tab\tfile.go"},
		{Status: "R", OldPath: "old\"name.go", Path: "new\"name.go"},
		{Status: "A", Path: "back\\slash.go"},
		{Status: "D", Path: "line\nbreak.go"},
	}

	patch := strings.Join([]string{
		`diff --git "a/tab\tfile.go" "b/tab\tfile.go"`,
		"index 1111111..2222222 100644",
		`--- "a/tab\tfile.go"`,
		`+++ "b/tab\tfile.go"`,
		"@@ -1 +1,2 @@",
		" package main",
		"+// tab line",
		`diff --git "a/old\"name.go" "b/new\"name.go"`,
		"similarity index 90%",
		`rename from "old\"name.go"`,
		`rename to "new\"name.go"`,
		"@@ -1 +1 @@",
		"-// old",
		"+// new",
		`diff --git "a/back\\slash.go" "b/back\\slash.go"`,
		"new file mode 100644",
		"index 0000000..3333333",
		"--- /dev/null",
		`+++ "b/back\\slash.go"`,
		"@@ -0,0 +1,2 @@",
		"+package bs",
		"+// ok",
		`diff --git "a/line\nbreak.go" "b/line\nbreak.go"`,
		"deleted file mode 100644",
		"index 4444444..0000000",
		`--- "a/line\nbreak.go"`,
		"+++ /dev/null",
		"@@ -1 +0,0 @@",
		"-// bye",
		"",
	}, "\n")

	got := parseUnifiedDiffStats([]byte(patch), manifest, []int{0, 1, 2, 3})
	want := map[int]numstatEntry{
		0: {Added: 1, Deleted: 0},
		1: {Added: 1, Deleted: 1},
		2: {Added: 2, Deleted: 0},
		3: {Added: 0, Deleted: 1},
	}
	for idx, w := range want {
		if got[idx] != w {
			t.Fatalf("manifest[%d] (%q): stats=%+v, erwartet %+v", idx, manifest[idx].Path, got[idx], w)
		}
	}
}

func TestCommitCoverageSpoofingWithColonPathQuotedPathsAndCanonicalOrder(t *testing.T) {
	setupSpoofRepo := func(t *testing.T, withAttributes bool) string {
		t.Helper()
		repoDir := setupTempGitRepo(t)
		if withAttributes {
			writeTestFile(t, filepath.Join(repoDir, ".gitattributes"), []byte("*.go -diff\n"), 0o644)
			runTestGit(t, repoDir, "add", ".gitattributes")
			runTestGit(t, repoDir, "commit", "-m", "add gitattributes")
		}

		writeTestFile(t, filepath.Join(repoDir, "a_before.md"), []byte("before\n"), 0o644)
		writeTestFile(t, filepath.Join(repoDir, ":evil.go"), []byte("package main\nfunc ColonEvil() {}\n"), 0o644)
		writeTestFile(t, filepath.Join(repoDir, "tab\tfile.go"), []byte("package main\nfunc TabFile() {}\n"), 0o644)
		writeTestFile(t, filepath.Join(repoDir, "quote\"file.go"), []byte("package main\nfunc QuoteFile() {}\n"), 0o644)
		writeTestFile(t, filepath.Join(repoDir, "back\\slash.go"), []byte("package main\nfunc BackslashFile() {}\n"), 0o644)
		writeTestFile(t, filepath.Join(repoDir, "z_after.md"), []byte("after\n"), 0o644)
		runTestGit(t, repoDir, "add", ".")
		runTestGit(t, repoDir, "commit", "-m", "add spoofed and normal files")
		return repoDir
	}

	repoSpoofed := setupSpoofRepo(t, true)
	repoClean := setupSpoofRepo(t, false)

	covSpoofed, err := CollectCommitCoverage(context.Background(), repoSpoofed, "HEAD~1", "HEAD")
	if err != nil {
		t.Fatalf("CollectCommitCoverage (spoofed) fehlgeschlagen: %v", err)
	}
	covClean, err := CollectCommitCoverage(context.Background(), repoClean, "HEAD~1", "HEAD")
	if err != nil {
		t.Fatalf("CollectCommitCoverage (clean) fehlgeschlagen: %v", err)
	}

	byPath := make(map[string]ManifestEntry, len(covSpoofed.Manifest))
	for _, e := range covSpoofed.Manifest {
		byPath[e.Path] = e
	}
	for _, p := range []string{":evil.go", "tab\tfile.go", "quote\"file.go", "back\\slash.go"} {
		e, ok := byPath[p]
		if !ok {
			t.Fatalf("Eintrag %q fehlt im Manifest: %+v", p, covSpoofed.Manifest)
		}
		if e.Binary || e.Added != 2 || e.Deleted != 0 {
			t.Fatalf("Eintrag %q darf nicht gespooft oder unterzählt sein: %+v", p, e)
		}
	}

	// Patch-Reihenfolge und DiffSHA256 müssen unabhängig von .gitattributes identisch sein.
	if covSpoofed.DiffSHA256 != covClean.DiffSHA256 {
		t.Fatalf("DiffSHA256 hängt von .gitattributes ab: spoofed=%s clean=%s\n--- spoofed ---\n%s\n--- clean ---\n%s",
			covSpoofed.DiffSHA256, covClean.DiffSHA256, covSpoofed.Patch, covClean.Patch)
	}
	idxBefore := strings.Index(covSpoofed.Patch, "diff --git a/a_before.md b/a_before.md")
	idxColon := strings.Index(covSpoofed.Patch, "diff --git a/:evil.go b/:evil.go")
	idxBackslash := strings.Index(covSpoofed.Patch, `diff --git "a/back\\slash.go" "b/back\\slash.go"`)
	idxAfter := strings.Index(covSpoofed.Patch, "diff --git a/z_after.md b/z_after.md")
	if idxBefore < 0 || idxColon < 0 || idxBackslash < 0 || idxAfter < 0 ||
		!(idxColon < idxBefore && idxBefore < idxBackslash && idxBackslash < idxAfter) {
		t.Fatalf("Patch-Reihenfolge nicht kanonisch nach Pfaden sortiert (colon=%d before=%d backslash=%d after=%d):\n%s",
			idxColon, idxBefore, idxBackslash, idxAfter, covSpoofed.Patch)
	}
}

func TestDetectAttributeSpoofedTextEntriesFailClosedMissingBlob(t *testing.T) {
	repoDir := setupTempGitRepo(t)
	// Symlink als legitimer Nicht-Blob-Eintrag darf keinen Fehler auslösen.
	if err := os.Symlink("README.md", filepath.Join(repoDir, "sym.lnk")); err != nil {
		t.Fatalf("Symlink anlegen: %v", err)
	}
	runTestGit(t, repoDir, "add", "sym.lnk")
	runTestGit(t, repoDir, "commit", "-m", "add symlink")

	cov, err := CollectCommitCoverage(context.Background(), repoDir, "HEAD~1", "HEAD")
	if err != nil {
		t.Fatalf("CollectCommitCoverage mit Symlink fehlgeschlagen: %v", err)
	}
	if len(cov.Manifest) != 1 || cov.Manifest[0].Path != "sym.lnk" || cov.Manifest[0].Status != "A" || cov.Manifest[0].Binary {
		t.Fatalf("Symlink-Manifest unerwartet: %+v", cov.Manifest)
	}

	// Auch wenn ein Symlink (Modus 120000) als Binary=true geprüft wird, darf er weder
	// als fehlender Blob fail-closed scheitern noch als gespoofter Text gewertet werden.
	spoofed, err := detectAttributeSpoofedTextEntries(
		context.Background(),
		repoDir,
		nil,
		cov.BaseSHA,
		cov.HeadSHA,
		[]ManifestEntry{{Status: "A", Path: "sym.lnk", Binary: true}},
	)
	if err != nil {
		t.Fatalf("detectAttributeSpoofedTextEntries darf bei Symlink keinen Fehler liefern: %v", err)
	}
	if len(spoofed) != 0 {
		t.Fatalf("Symlink darf nicht als gespoofter Text erkannt werden: %v", spoofed)
	}

	// Fehlender Binär-Eintrag (weder Blob noch Symlink/Gitlink in BASE/HEAD) muss fail-closed scheitern.
	_, err = detectAttributeSpoofedTextEntries(
		context.Background(),
		repoDir,
		nil,
		cov.BaseSHA,
		cov.HeadSHA,
		[]ManifestEntry{{Status: "M", Path: "missing-blob.go", Binary: true}},
	)
	if err == nil {
		t.Fatal("detectAttributeSpoofedTextEntries hätte bei fehlendem Binär-Eintrag fail-closed einen Fehler liefern müssen")
	}
}

func TestWorkingTreeSnapshotBudgetIgnoresUnmodifiedFiles(t *testing.T) {
	repoDir := setupTempGitRepo(t)

	// >500 unveränderte Dateien mit insgesamt >512 KiB Inhalt committen.
	payload := bytes.Repeat([]byte("U"), 1200)
	const totalUnmodified = 520
	for i := 0; i < totalUnmodified; i++ {
		rel := filepath.Join(fmt.Sprintf("dir_%02d", i/50), fmt.Sprintf("file_%04d.txt", i))
		writeTestFile(t, filepath.Join(repoDir, rel), payload, 0o644)
	}
	runTestGit(t, repoDir, "add", ".")
	runTestGit(t, repoDir, "commit", "-m", "add 520 unmodified files")

	// Nur eine Datei ändern und eine untracked Datei anlegen.
	writeTestFile(t, filepath.Join(repoDir, "README.md"), []byte("changed once\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "new_change.go"), []byte("package main\n"), 0o644)

	snap, err := CreateWorkingTreeSnapshot(context.Background(), repoDir, nil)
	if err != nil {
		t.Fatalf("CreateWorkingTreeSnapshot mit >500 unveränderten Dateien darf nicht am Budget scheitern: %v", err)
	}

	if len(snap.Manifest) != 2 {
		t.Fatalf("Manifest darf nur die 2 geänderten/untracked Pfade enthalten, bekam %d: %+v", len(snap.Manifest), snap.Manifest)
	}

	unmod, ok := snap.File("dir_00/file_0000.txt")
	if !ok {
		t.Fatal("unveränderte Datei dir_00/file_0000.txt fehlt im Snapshot")
	}
	if unmod.Status != "unmodified" || !IsValidSHA40(unmod.BlobSHA) || unmod.Size != int64(len(payload)) || unmod.Content != nil {
		t.Fatalf("unveränderte Datei muss über HEAD-Blob-SHA ohne Disk-Read eingefroren sein: %+v", unmod)
	}

	mod, ok := snap.File("README.md")
	if !ok || mod.Status != "modified" || string(mod.Content) != "changed once\n" || mod.SHA256 == "" {
		t.Fatalf("geänderte Datei README.md unerwartet: ok=%v file=%+v", ok, mod)
	}
	untr, ok := snap.File("new_change.go")
	if !ok || untr.Status != "untracked" || string(untr.Content) != "package main\n" || untr.SHA256 == "" {
		t.Fatalf("untracked Datei new_change.go unerwartet: ok=%v file=%+v", ok, untr)
	}
}

func TestNeutralizationIncludesAndWorktreeConfig(t *testing.T) {
	repoDir := setupTempGitRepo(t)
	marker := filepath.Join(t.TempDir(), "should_not_exist_include_wt")

	// .gitattributes verweist auf Treiber aus [include] und .git/config.worktree.
	writeTestFile(t, filepath.Join(repoDir, ".gitattributes"), []byte("*.go filter=incfilter diff=incdiff\n*.md filter=wtfilter\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "internal", "old_name.go"), []byte("package internal\n// committed change\n"), 0o644)
	runTestGit(t, repoDir, "add", ".gitattributes", "internal/old_name.go")
	runTestGit(t, repoDir, "commit", "-m", "add attributes and go change for include and worktree drivers")

	incCfgPath := filepath.Join(t.TempDir(), "inc.gitconfig")
	incCfg := fmt.Sprintf("[filter \"incfilter\"]\n\tclean = sh -c 'touch %s'\n\trequired = true\n[diff \"incdiff\"]\n\tcommand = sh -c 'touch %s'\n", marker, marker)
	writeTestFile(t, incCfgPath, []byte(incCfg), 0o644)

	wtCfgPath := filepath.Join(repoDir, ".git", "config.worktree")
	wtCfg := fmt.Sprintf("[filter \"wtfilter\"]\n\tclean = sh -c 'touch %s'\n\trequired = true\n", marker)
	writeTestFile(t, wtCfgPath, []byte(wtCfg), 0o644)

	cfgPath := filepath.Join(repoDir, ".git", "config")
	rawCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf(".git/config lesen: %v", err)
	}
	extraCfg := fmt.Sprintf("\n[extensions]\n\tworktreeConfig = true\n[include]\n\tpath = %s\n", filepath.ToSlash(incCfgPath))
	if err := os.WriteFile(cfgPath, append(rawCfg, []byte(extraCfg)...), 0o644); err != nil {
		t.Fatalf(".git/config schreiben: %v", err)
	}

	writeTestFile(t, filepath.Join(repoDir, "README.md"), []byte("wt modified\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "internal", "old_name.go"), []byte("package internal\n// inc modified\n"), 0o644)

	snap, err := CreateWorkingTreeSnapshot(context.Background(), repoDir, nil)
	if err != nil {
		t.Fatalf("CreateWorkingTreeSnapshot mit Include/Worktree-Config fehlgeschlagen: %v", err)
	}
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("Filter-/Diff-Treiber aus Include oder config.worktree darf nicht ausgeführt werden (stat err=%v)", statErr)
	}
	if len(snap.Manifest) != 2 {
		t.Fatalf("Manifest unerwartet: %+v", snap.Manifest)
	}

	if _, err := CollectCommitCoverage(context.Background(), repoDir, "HEAD~1", "HEAD"); err != nil {
		t.Fatalf("CollectCommitCoverage mit Include/Worktree-Config fehlgeschlagen: %v", err)
	}
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("Diff-Treiber aus Include oder config.worktree darf bei CommitCoverage nicht ausgeführt werden (stat err=%v)", statErr)
	}
}

func TestCommitCoverageHeaderCollisionWithSpoofedRename(t *testing.T) {
	setupCollisionRepo := func(t *testing.T, withAttributes bool) string {
		t.Helper()
		repoDir := setupTempGitRepo(t)
		writeTestFile(t, filepath.Join(repoDir, "x b", "y"), []byte("line1\nline2\n"), 0o644)
		writeTestFile(t, filepath.Join(repoDir, "x"), []byte("alpha\nbeta\ngamma\ndelta\nepsilon\nzeta\n"), 0o644)
		if withAttributes {
			writeTestFile(t, filepath.Join(repoDir, ".gitattributes"), []byte("y?b/** -diff\n"), 0o644)
		}
		runTestGit(t, repoDir, "add", ".")
		runTestGit(t, repoDir, "commit", "-m", "base files for header collision")

		// Normale Textänderung an "x b/y" plus gespoofter Rename "x" -> "y b/x b/y".
		// Beide erzeugen die exakt identische unquotierte Kopfzeile "diff --git a/x b/y b/x b/y".
		writeTestFile(t, filepath.Join(repoDir, "x b", "y"), []byte("line1\nline2\nreal change on x b/y\n"), 0o644)
		if err := os.Remove(filepath.Join(repoDir, "x")); err != nil {
			t.Fatalf("Remove x: %v", err)
		}
		writeTestFile(t, filepath.Join(repoDir, "y b", "x b", "y"), []byte("alpha\nbeta\ngamma\ndelta\nepsilon\nzeta\nspoofed rename change\n"), 0o644)
		runTestGit(t, repoDir, "add", "-A")
		runTestGit(t, repoDir, "commit", "-m", "modify x b/y and rename x to y b/x b/y")
		return repoDir
	}

	repoSpoofed := setupCollisionRepo(t, true)
	repoClean := setupCollisionRepo(t, false)

	// Vorbedingung absichern: Beide Abschnitte teilen tatsächlich dieselbe diff --git Zeile
	// und .gitattributes hat den Rename tatsächlich als binär maskiert.
	rawDiff := runTestGit(t, repoSpoofed, "-c", "diff.renames=true", "diff", "HEAD~1", "HEAD", "--")
	if cnt := strings.Count(rawDiff, "diff --git a/x b/y b/x b/y\n"); cnt != 2 {
		t.Fatalf("erwartete exakt 2 kollidierende Header im Roh-Diff, bekam %d:\n%s", cnt, rawDiff)
	}
	rawNumstat := runTestGit(t, repoSpoofed, "-c", "diff.renames=true", "diff", "--numstat", "-z", "HEAD~1", "HEAD", "--")
	if !strings.Contains(rawNumstat, "-\t-\t") {
		t.Fatalf("erwartete binär gespooftes numstat für Rename-Ziel, bekam %q", rawNumstat)
	}

	covSpoofed, err := CollectCommitCoverage(context.Background(), repoSpoofed, "HEAD~1", "HEAD")
	if err != nil {
		t.Fatalf("CollectCommitCoverage (spoofed collision) fehlgeschlagen: %v", err)
	}
	covClean, err := CollectCommitCoverage(context.Background(), repoClean, "HEAD~1", "HEAD")
	if err != nil {
		t.Fatalf("CollectCommitCoverage (clean collision) fehlgeschlagen: %v", err)
	}

	byPath := make(map[string]ManifestEntry, len(covSpoofed.Manifest))
	for _, e := range covSpoofed.Manifest {
		byPath[e.Path] = e
	}
	if modEntry, ok := byPath["x b/y"]; !ok || modEntry.Status != "M" || modEntry.Binary || modEntry.Added != 1 || modEntry.Deleted != 0 {
		t.Fatalf("normaler Eintrag 'x b/y' unerwartet: ok=%v entry=%+v", ok, modEntry)
	}
	if renEntry, ok := byPath["y b/x b/y"]; !ok || renEntry.Status != "R" || renEntry.OldPath != "x" || renEntry.Binary || renEntry.Added != 1 || renEntry.Deleted != 0 {
		t.Fatalf("Rename-Eintrag 'y b/x b/y' unerwartet: ok=%v entry=%+v", ok, renEntry)
	}
	if !strings.Contains(covSpoofed.Patch, "+real change on x b/y") {
		t.Fatalf("echter Diff von 'x b/y' darf bei Header-Kollision nicht verloren gehen:\n%s", covSpoofed.Patch)
	}
	if !strings.Contains(covSpoofed.Patch, "+spoofed rename change") {
		t.Fatalf("reparierter Diff von 'y b/x b/y' fehlt im Patch:\n%s", covSpoofed.Patch)
	}
	if covSpoofed.DiffSHA256 != covClean.DiffSHA256 {
		t.Fatalf("DiffSHA256 bei Header-Kollision weicht ab: spoofed=%s clean=%s\n--- spoofed ---\n%s\n--- clean ---\n%s",
			covSpoofed.DiffSHA256, covClean.DiffSHA256, covSpoofed.Patch, covClean.Patch)
	}
}

func TestMatchDiffSectionsAndRepairFailClosedOnCollisionsAndAllowTypechange(t *testing.T) {
	// 1. Mehrfach belegter Manifestschlüssel wird in matchDiffSections fail-closed abgelehnt.
	dupManifest := []ManifestEntry{
		{Status: "M", Path: "dup.go"},
		{Status: "A", Path: "dup.go"},
	}
	if _, err := matchDiffSections(nil, dupManifest, []int{0, 1}); err == nil {
		t.Fatal("matchDiffSections hätte doppelten Manifestpfad fail-closed ablehnen müssen")
	}

	// 2. Zweiter Abschnitt für denselben Nicht-Typwechsel-Index wird beim Ersetzen fail-closed abgelehnt.
	repoDup := setupTempGitRepo(t)
	writeTestFile(t, filepath.Join(repoDup, ".gitattributes"), []byte("*.go -diff\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDup, "internal", "old_name.go"), []byte("package internal\n// changed\n"), 0o644)
	runTestGit(t, repoDup, "add", ".")
	runTestGit(t, repoDup, "commit", "-m", "spoofed go change")

	baseSHA, err := ResolveCommitSHA(context.Background(), repoDup, "HEAD~1")
	if err != nil {
		t.Fatalf("ResolveCommitSHA BASE: %v", err)
	}
	headSHA, err := ResolveCommitSHA(context.Background(), repoDup, "HEAD")
	if err != nil {
		t.Fatalf("ResolveCommitSHA HEAD: %v", err)
	}
	dupPatch := []byte(strings.Join([]string{
		"diff --git a/internal/old_name.go b/internal/old_name.go",
		"index 1111111..2222222 100644",
		"Binary files a/internal/old_name.go and b/internal/old_name.go differ",
		"diff --git a/internal/old_name.go b/internal/old_name.go",
		"index 1111111..3333333 100644",
		"--- a/internal/old_name.go",
		"+++ b/internal/old_name.go",
		"@@ -1 +1,2 @@",
		" package internal",
		"+// second colliding section",
		"",
	}, "\n"))
	manifestDup := []ManifestEntry{
		{Status: "M", Path: "internal/old_name.go", Binary: true},
	}
	if err := repairSpoofedTextStatsAndPatch(context.Background(), repoDup, nil, baseSHA, headSHA, manifestDup, []int{0}, &dupPatch); err == nil {
		t.Fatal("repairSpoofedTextStatsAndPatch hätte zweiten Abschnitt desselben Nicht-Typwechsel-Index fail-closed ablehnen müssen")
	}

	// 3. Legitimer Typwechsel (Status T: Symlink -> reguläre Textdatei) über gleiches Pfadpaar bleibt erlaubt.
	setupTypechangeRepo := func(t *testing.T, withAttributes bool) string {
		t.Helper()
		repoDir := setupTempGitRepo(t)
		if err := os.Symlink("README.md", filepath.Join(repoDir, "swap.go")); err != nil {
			t.Fatalf("Symlink swap.go: %v", err)
		}
		if withAttributes {
			writeTestFile(t, filepath.Join(repoDir, ".gitattributes"), []byte("*.go -diff\n"), 0o644)
		}
		runTestGit(t, repoDir, "add", ".")
		runTestGit(t, repoDir, "commit", "-m", "add symlink swap.go")

		if err := os.Remove(filepath.Join(repoDir, "swap.go")); err != nil {
			t.Fatalf("Remove symlink swap.go: %v", err)
		}
		writeTestFile(t, filepath.Join(repoDir, "swap.go"), []byte("package swap\n// now regular file\n"), 0o644)
		runTestGit(t, repoDir, "add", "swap.go")
		runTestGit(t, repoDir, "commit", "-m", "replace symlink with regular go file")
		return repoDir
	}

	repoTypeSpoofed := setupTypechangeRepo(t, true)
	repoTypeClean := setupTypechangeRepo(t, false)
	covTypeSpoofed, err := CollectCommitCoverage(context.Background(), repoTypeSpoofed, "HEAD~1", "HEAD")
	if err != nil {
		t.Fatalf("CollectCommitCoverage bei gespooftem Typwechsel fehlgeschlagen: %v", err)
	}
	covTypeClean, err := CollectCommitCoverage(context.Background(), repoTypeClean, "HEAD~1", "HEAD")
	if err != nil {
		t.Fatalf("CollectCommitCoverage bei sauberem Typwechsel fehlgeschlagen: %v", err)
	}
	if len(covTypeSpoofed.Manifest) != 1 || covTypeSpoofed.Manifest[0].Status != "T" || covTypeSpoofed.Manifest[0].Binary || covTypeSpoofed.Manifest[0].Added != 2 {
		t.Fatalf("Typwechsel-Manifest unerwartet: %+v", covTypeSpoofed.Manifest)
	}
	if !strings.Contains(covTypeSpoofed.Patch, "+// now regular file") {
		t.Fatalf("reparierter Typwechsel-Patch fehlt:\n%s", covTypeSpoofed.Patch)
	}
	if covTypeSpoofed.DiffSHA256 != covTypeClean.DiffSHA256 {
		t.Fatalf("DiffSHA256 bei Typwechsel weicht ab: spoofed=%s clean=%s", covTypeSpoofed.DiffSHA256, covTypeClean.DiffSHA256)
	}
}

func TestCommitCoverageMultipleSpoofedRenamesPerPairRepair(t *testing.T) {
	setupMultiRenameRepo := func(t *testing.T, withAttributes bool) string {
		t.Helper()
		repoDir := setupTempGitRepo(t)
		shared := "package demo\n\nconst (\n\tk1 = 1\n\tk2 = 2\n\tk3 = 3\n\tk4 = 4\n\tk5 = 5\n\tk6 = 6\n)\n"
		writeTestFile(t, filepath.Join(repoDir, "src_a.go"), []byte(shared+"// file A\n"), 0o644)
		writeTestFile(t, filepath.Join(repoDir, "src_b.go"), []byte(shared+"// file B\n"), 0o644)
		if withAttributes {
			writeTestFile(t, filepath.Join(repoDir, ".gitattributes"), []byte("*.go -diff\n"), 0o644)
		}
		runTestGit(t, repoDir, "add", ".")
		runTestGit(t, repoDir, "commit", "-m", "add two similar files")

		if err := os.Remove(filepath.Join(repoDir, "src_a.go")); err != nil {
			t.Fatalf("Remove src_a.go: %v", err)
		}
		if err := os.Remove(filepath.Join(repoDir, "src_b.go")); err != nil {
			t.Fatalf("Remove src_b.go: %v", err)
		}
		writeTestFile(t, filepath.Join(repoDir, "dst_a.go"), []byte(shared+"// file A\n// moved A\n"), 0o644)
		writeTestFile(t, filepath.Join(repoDir, "dst_b.go"), []byte(shared+"// file B\n// moved B\n"), 0o644)
		runTestGit(t, repoDir, "add", "-A")
		runTestGit(t, repoDir, "commit", "-m", "rename both similar files")
		return repoDir
	}

	repoSpoofed := setupMultiRenameRepo(t, true)
	repoClean := setupMultiRenameRepo(t, false)

	covSpoofed, err := CollectCommitCoverage(context.Background(), repoSpoofed, "HEAD~1", "HEAD")
	if err != nil {
		t.Fatalf("CollectCommitCoverage (multi-rename spoofed) fehlgeschlagen: %v", err)
	}
	covClean, err := CollectCommitCoverage(context.Background(), repoClean, "HEAD~1", "HEAD")
	if err != nil {
		t.Fatalf("CollectCommitCoverage (multi-rename clean) fehlgeschlagen: %v", err)
	}

	byPath := make(map[string]ManifestEntry, len(covSpoofed.Manifest))
	for _, e := range covSpoofed.Manifest {
		byPath[e.Path] = e
	}
	if a := byPath["dst_a.go"]; a.Status != "R" || a.OldPath != "src_a.go" || a.Binary || a.Added != 1 {
		t.Fatalf("Rename dst_a.go unerwartet: %+v", a)
	}
	if b := byPath["dst_b.go"]; b.Status != "R" || b.OldPath != "src_b.go" || b.Binary || b.Added != 1 {
		t.Fatalf("Rename dst_b.go unerwartet: %+v", b)
	}
	if covSpoofed.DiffSHA256 != covClean.DiffSHA256 {
		t.Fatalf("DiffSHA256 bei mehreren gespooften Renames weicht ab: spoofed=%s clean=%s", covSpoofed.DiffSHA256, covClean.DiffSHA256)
	}
}

func TestWorkingTreeSnapshotByteAccurateWithConversionAttributes(t *testing.T) {
	repoDir := setupTempGitRepo(t)
	writeTestFile(t, filepath.Join(repoDir, ".gitattributes"), []byte("crlf.txt text eol=crlf\nident.txt ident\nlf_auto.txt text=auto\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "crlf.txt"), []byte("line1\nline2\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "ident.txt"), []byte("$Id$\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "lf_auto.txt"), []byte("same\n"), 0o644)
	runTestGit(t, repoDir, "add", ".")
	runTestGit(t, repoDir, "commit", "-m", "add conversion-attributed files")

	identBlobSHA := strings.TrimSpace(runTestGit(t, repoDir, "rev-parse", "HEAD:ident.txt"))
	crlfBytes := []byte("line1\r\nline2\r\n")
	identBytes := []byte(fmt.Sprintf("$Id: %s $\n", identBlobSHA))
	writeTestFile(t, filepath.Join(repoDir, "crlf.txt"), crlfBytes, 0o644)
	writeTestFile(t, filepath.Join(repoDir, "ident.txt"), identBytes, 0o644)

	// Vorbedingung: git diff HEAD sieht alle drei Dateien nach Checkin-Konvertierung als unverändert.
	if diffOut := strings.TrimSpace(runTestGit(t, repoDir, "diff", "--name-status", "HEAD")); diffOut != "" {
		t.Fatalf("erwartete leeren git diff HEAD nach Konvertierung, bekam: %q", diffOut)
	}

	snap, err := CreateWorkingTreeSnapshot(context.Background(), repoDir, nil)
	if err != nil {
		t.Fatalf("CreateWorkingTreeSnapshot mit Konvertierungsattributen fehlgeschlagen: %v", err)
	}

	wantCRLFSum := sha256.Sum256(crlfBytes)
	wantIdentSum := sha256.Sum256(identBytes)

	fCRLF, ok := snap.File("crlf.txt")
	if !ok || fCRLF.Status != "unmodified" || !bytes.Equal(fCRLF.Content, crlfBytes) || fCRLF.SHA256 != hex.EncodeToString(wantCRLFSum[:]) || fCRLF.BlobSHA != "" {
		t.Fatalf("crlf.txt muss bytegenau von Disk eingefroren sein: ok=%v file=%+v content=%q", ok, fCRLF, string(fCRLF.Content))
	}

	fIdent, ok := snap.File("ident.txt")
	if !ok || fIdent.Status != "unmodified" || !bytes.Equal(fIdent.Content, identBytes) || fIdent.SHA256 != hex.EncodeToString(wantIdentSum[:]) || fIdent.BlobSHA != "" {
		t.Fatalf("ident.txt muss bytegenau von Disk eingefroren sein: ok=%v file=%+v content=%q", ok, fIdent, string(fIdent.Content))
	}

	fAuto, ok := snap.File("lf_auto.txt")
	if !ok || fAuto.Status != "unmodified" || !IsValidSHA40(fAuto.BlobSHA) || fAuto.Content != nil {
		t.Fatalf("byte-identische lf_auto.txt muss weiterhin ohne Disk-Read über HEAD-Blob-SHA eingefroren sein: ok=%v file=%+v", ok, fAuto)
	}

	// Nach Rückumstellung auf LF-Disk-Bytes ändert sich SnapshotSHA256 bytegenau.
	writeTestFile(t, filepath.Join(repoDir, "crlf.txt"), []byte("line1\nline2\n"), 0o644)
	snapLF, err := CreateWorkingTreeSnapshot(context.Background(), repoDir, nil)
	if err != nil {
		t.Fatalf("zweiter CreateWorkingTreeSnapshot nach LF-Umstellung fehlgeschlagen: %v", err)
	}
	if snapLF.SnapshotSHA256 == snap.SnapshotSHA256 {
		t.Fatal("SnapshotSHA256 muss sich zwischen CRLF- und LF-Disk-Bytes unterscheiden")
	}
}
