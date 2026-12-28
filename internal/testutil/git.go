package testutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// RunGit führt git im Testverzeichnis aus und bricht den Test bei Fehlern ab.
func RunGit(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	baseArgs := append([]string{
		"-c", "user.name=Test Author",
		"-c", "user.email=test@example.com",
		"-c", "commit.gpgsign=false",
	}, args...)
	cmd := exec.CommandContext(t.Context(), "git", baseArgs...)
	cmd.Dir = dir
	if len(env) > 0 {
		cmd.Env = env
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s fehlgeschlagen: %v\n%s", strings.Join(args, " "), dir, err, string(out))
	}
	return string(out)
}

// WriteFile legt Elternverzeichnisse an, schreibt Daten und setzt die Berechtigung.
func WriteFile(t *testing.T, path string, data []byte, perm os.FileMode) {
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

// SetupTempGitRepo erstellt ein temporäres Test-Git-Repository mit initialem Commit.
func SetupTempGitRepo(t *testing.T, env []string) string {
	t.Helper()
	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("MkdirAll repo: %v", err)
	}
	RunGit(t, repoDir, env, "init")
	WriteFile(t, filepath.Join(repoDir, "README.md"), []byte("line1\nline2\n"), 0o644)
	WriteFile(t, filepath.Join(repoDir, "internal", "old_name.go"), []byte("package internal\n\nfunc Hello() string {\n\treturn \"hello\"\n}\n"), 0o644)
	WriteFile(t, filepath.Join(repoDir, "script.sh"), []byte("#!/bin/sh\necho hi\n"), 0o644)
	WriteFile(t, filepath.Join(repoDir, "to_delete.txt"), []byte("bye\n"), 0o644)
	RunGit(t, repoDir, env, "add", ".")
	RunGit(t, repoDir, env, "commit", "-m", "initial")
	return repoDir
}

// ManipulateRepoGitConfig vergiftet .git/config mit abweichenden Diff-/Color-Einstellungen.
func ManipulateRepoGitConfig(t *testing.T, repoDir string) {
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

// SetPoisonedGitEnv setzt vergiftete GIT_*-Umgebungsvariablen für Kanonisierungstests.
func SetPoisonedGitEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_DIFF_OPTS", "-U15")
	t.Setenv("GIT_EXTERNAL_DIFF", "/bin/false")
	t.Setenv("GIT_CONFIG_PARAMETERS", "'diff.noprefix=true'")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_DIR", "/tmp/nonexistent-git-dir")
	t.Setenv("GIT_WORK_TREE", "/tmp/nonexistent-work-tree")
}
