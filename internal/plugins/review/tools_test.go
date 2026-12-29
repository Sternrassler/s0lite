package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/plugins/review/cascade"
	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestReviewToolsAllowlistAndHardBlocksCommitAndWorkingTree(t *testing.T) {
	repoDir := setupTempGitRepo(t)
	baseSHA, err := gitscope.ResolveCommitSHA(context.Background(), repoDir, "HEAD")
	if err != nil {
		t.Fatalf("gitscope.ResolveCommitSHA base: %v", err)
	}

	// Commit 2: Rename old_name.go -> new_name.go, neue Datei allowed/ok.go,
	// nicht-manifestierte Datei docs/guide.md, gesperrte Dateien + Symlink (120000).
	if err := os.Rename(
		filepath.Join(repoDir, "internal", "old_name.go"),
		filepath.Join(repoDir, "internal", "new_name.go"),
	); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	writeTestFile(t, filepath.Join(repoDir, "internal", "new_name.go"), []byte("package internal\n\nfunc Hello() string {\n\treturn \"hello\"\n}\n// hello-head\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "docs", "guide.md"), []byte("Guide content\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "secret.env"), []byte("API_KEY=supersecret12345\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "sub", ".s0lite", "state.json"), []byte(`{"token":"abc123456"}`), 0o644)
	if err := os.Symlink("README.md", filepath.Join(repoDir, "link.txt")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	runTestGit(t, repoDir, "add", "-A")
	runTestGit(t, repoDir, "commit", "-m", "second")

	headSHA, err := gitscope.ResolveCommitSHA(context.Background(), repoDir, "HEAD")
	if err != nil {
		t.Fatalf("gitscope.ResolveCommitSHA head: %v", err)
	}

	cov, err := gitscope.CollectCommitCoverage(context.Background(), repoDir, baseSHA, headSHA)
	if err != nil {
		t.Fatalf("gitscope.CollectCommitCoverage: %v", err)
	}

	cfg := cascade.DefaultConfig()
	cfg.AllowedReadGlobs = []string{"docs/**"}
	cfg.ExcludeGlobs = []string{"*.env", "secret.env"}

	policy, err := NewReadPolicy(cfg, cov.Manifest, nil)
	if err != nil {
		t.Fatalf("NewReadPolicy: %v", err)
	}

	// Default-Policy erlaubt: Manifest-Pfade (inkl. OldPath) + AllowedReadGlobs.
	if _, err := policy.CheckPath("internal/new_name.go"); err != nil {
		t.Fatalf("Manifest-Path hätte erlaubt sein müssen: %v", err)
	}
	if _, err := policy.CheckPath("internal/old_name.go"); err != nil {
		t.Fatalf("Manifest-OldPath hätte erlaubt sein müssen: %v", err)
	}
	if _, err := policy.CheckPath("docs/guide.md"); err != nil {
		t.Fatalf("AllowedReadGlobs-Pfad hätte erlaubt sein müssen: %v", err)
	}

	// Harte Sperren auf ReadPolicy.
	for _, blocked := range []string{
		"README.md",                // weder im Manifest noch in AllowedReadGlobs
		"secret.env",               // excludeGlobs
		".git/config",              // .git/**
		"sub/.git/HEAD",            // verschachteltes .git/**
		".s0lite/config.json",      // .s0lite/**
		"sub/.s0lite/state.json",   // verschachteltes .s0lite/**
		"../outside.txt",           // Traversal
		"internal/../../escape.go", // Traversal
		"/etc/passwd",              // absoluter Pfad
	} {
		if _, err := policy.CheckPath(blocked); !errors.Is(err, ErrPathNotAllowed) {
			t.Fatalf("CheckPath(%q) hätte ErrPathNotAllowed liefern müssen, bekam: %v", blocked, err)
		}
	}

	exec, err := NewReviewToolExecutor(ReviewToolExecutorConfig{
		Config:       cfg,
		Policy:       policy,
		SnapshotMode: gitscope.SnapshotModeCommit,
		RepoDir:      repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
	})
	if err != nil {
		t.Fatalf("NewReviewToolExecutor: %v", err)
	}

	// Unbekannte Tools werden fail-closed abgelehnt.
	for _, badTool := range []string{"terminal", "write_file", "bash", ""} {
		if _, err := exec.Execute(context.Background(), badTool, `{}`); !errors.Is(err, ErrDisallowedTool) {
			t.Fatalf("Execute(%q) hätte ErrDisallowedTool liefern müssen, bekam: %v", badTool, err)
		}
	}

	// review_read_file: Symlink (120000) im Commit wird blockiert, auch wenn er im Manifest war!
	if _, err := exec.Execute(context.Background(), ToolReviewReadFile, `{"path":"link.txt","ref":"head"}`); !errors.Is(err, ErrPathNotAllowed) {
		t.Fatalf("Symlink link.txt (120000) hätte blockiert werden müssen, bekam: %v", err)
	}
	// Nicht freigegebene Datei README.md blockiert.
	if _, err := exec.Execute(context.Background(), ToolReviewReadFile, `{"path":"README.md","ref":"head"}`); !errors.Is(err, ErrPathNotAllowed) {
		t.Fatalf("README.md hätte blockiert werden müssen, bekam: %v", err)
	}
	// Verschachteltes .s0lite blockiert.
	if _, err := exec.Execute(context.Background(), ToolReviewReadFile, `{"path":"sub/.s0lite/state.json","ref":"head"}`); !errors.Is(err, ErrPathNotAllowed) {
		t.Fatalf("sub/.s0lite/state.json hätte blockiert werden müssen, bekam: %v", err)
	}

	// review_list_files: darf weder Symlink, noch secret.env, noch .s0lite, noch README.md auflisten.
	listed, err := exec.Execute(context.Background(), ToolReviewListFiles, `{"ref":"head"}`)
	if err != nil {
		t.Fatalf("review_list_files fehlgeschlagen: %v", err)
	}
	for _, forbidden := range []string{"link.txt", "secret.env", ".s0lite", "README.md", ".git"} {
		if strings.Contains(listed, forbidden) {
			t.Fatalf("review_list_files enthält verbotenen Pfad %q:\n%s", forbidden, listed)
		}
	}
	if !strings.Contains(listed, "internal/new_name.go") || !strings.Contains(listed, "docs/guide.md") {
		t.Fatalf("review_list_files fehlen freigegebene Pfade:\n%s", listed)
	}

	// review_grep: darf nur in freigegebenen regulären Dateien suchen.
	grepOut, err := exec.Execute(context.Background(), ToolReviewGrep, `{"pattern":"supersecret|hello-head|Guide","ref":"head"}`)
	if err != nil {
		t.Fatalf("review_grep fehlgeschlagen: %v", err)
	}
	if strings.Contains(grepOut, "supersecret") || strings.Contains(grepOut, "secret.env") {
		t.Fatalf("review_grep hat ausgeschlossene Datei geleakt:\n%s", grepOut)
	}
	if !strings.Contains(grepOut, "internal/new_name.go") || !strings.Contains(grepOut, "docs/guide.md") {
		t.Fatalf("review_grep fand erwartete Treffer nicht:\n%s", grepOut)
	}
	if _, err := exec.Execute(context.Background(), ToolReviewGrep, `{"pattern":"x","path":"../escape"}`); !errors.Is(err, ErrPathNotAllowed) {
		t.Fatalf("review_grep mit Traversal-Pfad hätte blockiert werden müssen, bekam: %v", err)
	}
}

func TestPrepareDiffForReviewBlocksDisallowedSymlinkAndRealFIFOWithoutBlocking(t *testing.T) {
	repoDir := setupTempGitRepo(t)
	writeTestFile(t, filepath.Join(repoDir, "allowed.go"), []byte("package main\nvar x = 1\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "secret.env"), []byte("TOKEN=abcdefgh1234\n"), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "sub", ".s0lite", "cred.json"), []byte("x\n"), 0o644)
	if err := os.Symlink("README.md", filepath.Join(repoDir, "disk_link.go")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	fifoPath := filepath.Join(repoDir, "named.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o644); err != nil {
		t.Fatalf("syscall.Mkfifo: %v", err)
	}

	cfg := cascade.DefaultConfig()
	cfg.ExcludeGlobs = []string{"*.env"}
	cfg.AllowedReadGlobs = []string{"**"} // Selbst bei breitem Glob müssen harte Sperren (Symlink, FIFO, .git, .s0lite, excludeGlobs, Traversal) greifen!

	snap, err := gitscope.CreateWorkingTreeSnapshotWithOptions(context.Background(), repoDir, cfg.SnapshotOptions())
	if err != nil {
		t.Fatalf("gitscope.CreateWorkingTreeSnapshotWithOptions: %v", err)
	}

	policy, err := NewReadPolicy(cfg, snap.Manifest, nil)
	if err != nil {
		t.Fatalf("NewReadPolicy: %v", err)
	}

	// Direkt übergebener Arbeitsbaum-Diff mit erlaubtem + verbotenen Abschnitten (inkl. echtem FIFO!).
	rawDiff := strings.Join([]string{
		"diff --git a/allowed.go b/allowed.go",
		"--- a/allowed.go",
		"+++ b/allowed.go",
		"@@ -1 +1 @@",
		"-var x = 1",
		"+var x = 2",
		"diff --git a/.git/config b/.git/config",
		"--- a/.git/config",
		"+++ b/.git/config",
		"@@ -1 +1 @@",
		"+[core]",
		"diff --git a/sub/.s0lite/cred.json b/sub/.s0lite/cred.json",
		"--- a/sub/.s0lite/cred.json",
		"+++ b/sub/.s0lite/cred.json",
		"@@ -1 +1 @@",
		"+secret",
		"diff --git a/secret.env b/secret.env",
		"--- a/secret.env",
		"+++ b/secret.env",
		"@@ -1 +1 @@",
		"+SECRET_KEY=1234567890",
		"diff --git a/../escape.txt b/../escape.txt",
		"--- a/../escape.txt",
		"+++ b/../escape.txt",
		"@@ -1 +1 @@",
		"+bad",
		"diff --git a/disk_link.go b/disk_link.go",
		"--- a/disk_link.go",
		"+++ b/disk_link.go",
		"@@ -1 +1 @@",
		"+symlink",
		"diff --git a/named.fifo b/named.fifo",
		"--- a/named.fifo",
		"+++ b/named.fifo",
		"@@ -1 +1 @@",
		"+fifo-data",
		"",
	}, "\n")

	done := make(chan struct{})
	var (
		prepared PreparedDiff
		prepErr  error
	)
	go func() {
		defer close(done)
		prepared, prepErr = PrepareDiffForReview(context.Background(), DiffPrepareInput{
			Config:           cfg,
			Policy:           policy,
			SnapshotMode:     gitscope.SnapshotModeWorkingTree,
			RepoDir:          repoDir,
			Snapshot:         snap,
			Manifest:         snap.Manifest,
			Patch:            rawDiff,
			FailOnDisallowed: false,
		})
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("PrepareDiffForReview hat beim echten FIFO blockiert")
	}
	if prepErr != nil {
		t.Fatalf("PrepareDiffForReview unerwarteter Fehler: %v", prepErr)
	}
	if !prepared.CoverageDeficit || len(prepared.CoverageDeficitReasons) == 0 {
		t.Fatalf("erwartete coverageDeficit=true mit Gründen, bekam: %+v", prepared)
	}
	if !strings.Contains(prepared.Patch, "allowed.go") {
		t.Fatalf("erlaubter Abschnitt allowed.go fehlt:\n%s", prepared.Patch)
	}
	for _, forbidden := range []string{".git/config", ".s0lite", "secret.env", "../escape.txt", "disk_link.go", "named.fifo"} {
		if strings.Contains(prepared.Patch, forbidden) {
			t.Fatalf("gesperrter Pfad %q wurde nicht aus Diff entfernt:\n%s", forbidden, prepared.Patch)
		}
	}

	// Bei FailOnDisallowed: true muss derselbe Diff fail-loud abbrechen.
	_, err = PrepareDiffForReview(context.Background(), DiffPrepareInput{
		Config:           cfg,
		Policy:           policy,
		SnapshotMode:     gitscope.SnapshotModeWorkingTree,
		RepoDir:          repoDir,
		Snapshot:         snap,
		Manifest:         snap.Manifest,
		Patch:            rawDiff,
		FailOnDisallowed: true,
	})
	if !errors.Is(err, ErrPathNotAllowed) {
		t.Fatalf("erwartete ErrPathNotAllowed bei FailOnDisallowed=true, bekam: %v", err)
	}

	// Auch im Working-Tree-Tool-Executor blockiert ein echter FIFO niemals.
	exec, err := NewReviewToolExecutor(ReviewToolExecutorConfig{
		Config:       cfg,
		Policy:       policy,
		SnapshotMode: gitscope.SnapshotModeWorkingTree,
		RepoDir:      repoDir,
		Snapshot:     snap,
	})
	if err != nil {
		t.Fatalf("NewReviewToolExecutor: %v", err)
	}
	toolDone := make(chan error, 1)
	go func() {
		_, err := exec.Execute(context.Background(), ToolReviewReadFile, `{"path":"named.fifo"}`)
		toolDone <- err
	}()
	select {
	case err := <-toolDone:
		if err == nil {
			t.Fatal("review_read_file auf named.fifo hätte fehlschlagen müssen")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("review_read_file hat auf FIFO blockiert")
	}
}

func TestCommitAndWorkingTreeSourceConsistencyAgainstLiveDiskMutations(t *testing.T) {
	setPoisonedGitEnv(t)
	repoDir := setupTempGitRepo(t)
	manipulateRepoGitConfig(t, repoDir)

	baseSHA, err := gitscope.ResolveCommitSHA(context.Background(), repoDir, "HEAD")
	if err != nil {
		t.Fatalf("gitscope.ResolveCommitSHA base: %v", err)
	}

	// Commit 2 ändert README.md, lässt script.sh unverändert (wird im WorkingTreeSnapshot via BlobSHA eingefroren).
	writeTestFile(t, filepath.Join(repoDir, "README.md"), []byte("head-line1\nhead-line2\n"), 0o644)
	runTestGit(t, repoDir, "add", "README.md")
	runTestGit(t, repoDir, "commit", "-m", "update readme")
	headSHA, err := gitscope.ResolveCommitSHA(context.Background(), repoDir, "HEAD")
	if err != nil {
		t.Fatalf("gitscope.ResolveCommitSHA head: %v", err)
	}

	// 1. Commit-Modus: mutiere Live-Disk nach Commit und prüfe base vs. head.
	writeTestFile(t, filepath.Join(repoDir, "README.md"), []byte("MUTATED-LIVE-DISK\n"), 0o644)

	cfg := cascade.DefaultConfig()
	cfg.AllowedReadGlobs = []string{"README.md", "script.sh"}
	policy, err := NewReadPolicy(cfg, nil, []string{"README.md", "script.sh"})
	if err != nil {
		t.Fatalf("NewReadPolicy: %v", err)
	}

	commitExec, err := NewReviewToolExecutor(ReviewToolExecutorConfig{
		Config:       cfg,
		Policy:       policy,
		SnapshotMode: gitscope.SnapshotModeCommit,
		RepoDir:      repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
	})
	if err != nil {
		t.Fatalf("NewReviewToolExecutor commit: %v", err)
	}

	baseContent, err := commitExec.Execute(context.Background(), ToolReviewReadFile, `{"path":"README.md","ref":"base"}`)
	if err != nil {
		t.Fatalf("review_read_file base: %v", err)
	}
	if baseContent != "line1\nline2\n" {
		t.Fatalf("base-Inhalt verfälscht: %q", baseContent)
	}

	headContent, err := commitExec.Execute(context.Background(), ToolReviewReadFile, `{"path":"README.md","ref":"head"}`)
	if err != nil {
		t.Fatalf("review_read_file head: %v", err)
	}
	if headContent != "head-line1\nhead-line2\n" {
		t.Fatalf("head-Inhalt verfälscht: %q", headContent)
	}

	// 2. Arbeitsbaum-Modus: Snapshot einfrieren (README.md geändert, script.sh unverändert via BlobSHA),
	// danach beide Dateien auf Disk mutieren/löschen und prüfen, dass Snapshot unverändert gelesen wird.
	snap, err := gitscope.CreateWorkingTreeSnapshotWithOptions(context.Background(), repoDir, cfg.SnapshotOptions())
	if err != nil {
		t.Fatalf("gitscope.CreateWorkingTreeSnapshotWithOptions: %v", err)
	}
	scriptSF, ok := snap.File("script.sh")
	if !ok || scriptSF.BlobSHA == "" {
		t.Fatalf("erwartete unveränderte Datei script.sh mit BlobSHA im Snapshot, bekam: %+v (ok=%v)", scriptSF, ok)
	}

	// Nachträgliche Live-Disk-Mutation und Löschung!
	writeTestFile(t, filepath.Join(repoDir, "README.md"), []byte("AFTER-SNAPSHOT-MUTATION\n"), 0o644)
	if err := os.Remove(filepath.Join(repoDir, "script.sh")); err != nil {
		t.Fatalf("Remove script.sh: %v", err)
	}

	wtExec, err := NewReviewToolExecutor(ReviewToolExecutorConfig{
		Config:       cfg,
		Policy:       policy,
		SnapshotMode: gitscope.SnapshotModeWorkingTree,
		RepoDir:      repoDir,
		Snapshot:     snap,
	})
	if err != nil {
		t.Fatalf("NewReviewToolExecutor working-tree: %v", err)
	}

	snapReadme, err := wtExec.Execute(context.Background(), ToolReviewReadFile, `{"path":"README.md"}`)
	if err != nil {
		t.Fatalf("review_read_file snapshot README.md: %v", err)
	}
	if snapReadme != "MUTATED-LIVE-DISK\n" {
		t.Fatalf("Snapshot-Inhalt wurde durch Live-Disk-Mutation beeinflusst: %q", snapReadme)
	}

	snapScript, err := wtExec.Execute(context.Background(), ToolReviewReadFile, `{"path":"script.sh"}`)
	if err != nil {
		t.Fatalf("review_read_file snapshot script.sh (BlobSHA): %v", err)
	}
	if snapScript != "#!/bin/sh\necho hi\n" {
		t.Fatalf("BlobSHA-Inhalt stimmt nicht: %q", snapScript)
	}

	// ref="base" im Working-Tree-Modus wird abgelehnt.
	if _, err := wtExec.Execute(context.Background(), ToolReviewReadFile, `{"path":"README.md","ref":"base"}`); err == nil {
		t.Fatal("ref=base hätte im Arbeitsbaum-Modus abgelehnt werden müssen")
	}
}

func TestToolBudgetsAndOutputSanitizationTriggerCoverageDeficit(t *testing.T) {
	repoDir := setupTempGitRepo(t)
	writeTestFile(t, filepath.Join(repoDir, "a.txt"), []byte("line1 sk-proj-SecretInToolOut1234567890\n"+strings.Repeat("A", 200)), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "b.txt"), []byte(strings.Repeat("B", 200)), 0o644)
	writeTestFile(t, filepath.Join(repoDir, "c.txt"), []byte(strings.Repeat("C", 200)), 0o644)

	snapCfg := cascade.DefaultConfig()
	snap, err := gitscope.CreateWorkingTreeSnapshotWithOptions(context.Background(), repoDir, snapCfg.SnapshotOptions())
	if err != nil {
		t.Fatalf("gitscope.CreateWorkingTreeSnapshotWithOptions: %v", err)
	}

	// 1. maxToolOutputBytes + SanitizeAndScan.
	t.Run("maxToolOutputBytes-and-sanitize", func(t *testing.T) {
		cfg := cascade.DefaultConfig()
		cfg.MaxToolOutputBytes = 64
		policy, err := NewReadPolicy(cfg, nil, []string{"a.txt"})
		if err != nil {
			t.Fatalf("NewReadPolicy: %v", err)
		}
		exec, err := NewReviewToolExecutor(ReviewToolExecutorConfig{
			Config:       cfg,
			Policy:       policy,
			SnapshotMode: gitscope.SnapshotModeWorkingTree,
			RepoDir:      repoDir,
			Snapshot:     snap,
		})
		if err != nil {
			t.Fatalf("NewReviewToolExecutor: %v", err)
		}
		out, err := exec.Execute(context.Background(), ToolReviewReadFile, `{"path":"a.txt"}`)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if len(out) > cfg.MaxToolOutputBytes {
			t.Fatalf("Tool-Ausgabe (%d Bytes) überschreitet maxToolOutputBytes (%d)", len(out), cfg.MaxToolOutputBytes)
		}
		if strings.Contains(out, "sk-proj-SecretInToolOut1234567890") {
			t.Fatalf("Tool-Ausgabe wurde nicht sanitisiert: %q", out)
		}
		if !exec.budget.CoverageDeficit() {
			t.Fatal("erwartete coverageDeficit=true bei maxToolOutputBytes-Überschreitung")
		}
	})

	// 2. maxReadBytesTotal.
	t.Run("maxReadBytesTotal", func(t *testing.T) {
		cfg := cascade.DefaultConfig()
		cfg.MaxReadBytesTotal = 100
		policy, err := NewReadPolicy(cfg, nil, []string{"a.txt"})
		if err != nil {
			t.Fatalf("NewReadPolicy: %v", err)
		}
		exec, err := NewReviewToolExecutor(ReviewToolExecutorConfig{
			Config:       cfg,
			Policy:       policy,
			SnapshotMode: gitscope.SnapshotModeWorkingTree,
			RepoDir:      repoDir,
			Snapshot:     snap,
		})
		if err != nil {
			t.Fatalf("NewReviewToolExecutor: %v", err)
		}
		if _, err := exec.Execute(context.Background(), ToolReviewReadFile, `{"path":"a.txt"}`); !errors.Is(err, ErrBudgetExceeded) {
			t.Fatalf("erwartete ErrBudgetExceeded bei maxReadBytesTotal, bekam: %v", err)
		}
		if !exec.budget.CoverageDeficit() {
			t.Fatal("erwartete coverageDeficit=true bei maxReadBytesTotal")
		}
	})

	// 3. maxFilesScanned.
	t.Run("maxFilesScanned", func(t *testing.T) {
		cfg := cascade.DefaultConfig()
		cfg.MaxFilesScanned = 2
		policy, err := NewReadPolicy(cfg, nil, []string{"a.txt", "b.txt", "c.txt"})
		if err != nil {
			t.Fatalf("NewReadPolicy: %v", err)
		}
		exec, err := NewReviewToolExecutor(ReviewToolExecutorConfig{
			Config:       cfg,
			Policy:       policy,
			SnapshotMode: gitscope.SnapshotModeWorkingTree,
			RepoDir:      repoDir,
			Snapshot:     snap,
		})
		if err != nil {
			t.Fatalf("NewReviewToolExecutor: %v", err)
		}
		out, err := exec.Execute(context.Background(), ToolReviewListFiles, `{}`)
		if err != nil {
			t.Fatalf("review_list_files: %v", err)
		}
		if !strings.Contains(out, "[truncated: maxFilesScanned]") || !exec.budget.CoverageDeficit() {
			t.Fatalf("erwartete maxFilesScanned-Truncation + coverageDeficit=true, bekam out=%q deficit=%v", out, exec.budget.CoverageDeficit())
		}
	})

	// 4. maxDiffBytes.
	t.Run("maxDiffBytes", func(t *testing.T) {
		cfg := cascade.DefaultConfig()
		cfg.MaxDiffBytes = 80
		policy, err := NewReadPolicy(cfg, nil, []string{"a.txt"})
		if err != nil {
			t.Fatalf("NewReadPolicy: %v", err)
		}
		largeDiff := "diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -1 +1 @@\n+" + strings.Repeat("Z", 300) + "\n"
		prepared, err := PrepareDiffForReview(context.Background(), DiffPrepareInput{
			Config:       cfg,
			Policy:       policy,
			SnapshotMode: gitscope.SnapshotModeWorkingTree,
			RepoDir:      repoDir,
			Snapshot:     snap,
			Patch:        largeDiff,
		})
		if err != nil {
			t.Fatalf("PrepareDiffForReview: %v", err)
		}
		if !prepared.Truncated || !prepared.CoverageDeficit || len(prepared.Patch) > cfg.MaxDiffBytes {
			b, _ := json.Marshal(prepared)
			t.Fatalf("erwartete maxDiffBytes-Kürzung mit coverageDeficit=true: %s", string(b))
		}
	})
}

func TestReviewReadFileDefaultCapAndDeduplication(t *testing.T) {
	repoDir := t.TempDir()
	if _, err := gitscope.RunGit(context.Background(), repoDir, "init"); err != nil {
		t.Fatalf("git init: %v", err)
	}
	var lines []string
	for i := 1; i <= 250; i++ {
		lines = append(lines, fmt.Sprintf("zeile-%d", i))
	}
	if err := os.WriteFile(filepath.Join(repoDir, "big.txt"), []byte(strings.Join(lines, "\n")), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	snap, err := gitscope.CreateWorkingTreeSnapshotWithOptions(context.Background(), repoDir, gitscope.SnapshotOptions{})
	if err != nil {
		t.Fatalf("CreateWorkingTreeSnapshot: %v", err)
	}
	cfg := cascade.DefaultConfig()
	policy, err := NewReadPolicy(cfg, snap.Manifest, nil)
	if err != nil {
		t.Fatalf("NewReadPolicy: %v", err)
	}
	exec, err := NewReviewToolExecutor(ReviewToolExecutorConfig{
		Config:       cfg,
		Policy:       policy,
		Budget:       newBudgetTracker(cfg),
		SnapshotMode: gitscope.SnapshotModeWorkingTree,
		RepoDir:      repoDir,
		Snapshot:     snap,
	})
	if err != nil {
		t.Fatalf("NewReviewToolExecutor: %v", err)
	}

	out1, err := exec.Execute(context.Background(), "review_read_file", `{"path":"big.txt"}`)
	if err != nil {
		t.Fatalf("Execute 1: %v", err)
	}
	if !strings.Contains(out1, "zeile-200") || strings.Contains(out1, "zeile-201") {
		t.Fatalf("erwartete Default-Cap bei 200 Zeilen, bekam:\n%s", out1)
	}
	if !strings.Contains(out1, "Ausgabe auf Zeilen 1-200 von 250 gekürzt") {
		t.Fatalf("erwartete Kürzungshinweis, bekam:\n%s", out1)
	}

	// Identischer Read muss dedupliziert werden.
	out2, err := exec.Execute(context.Background(), "review_read_file", `{"path":"big.txt"}`)
	if err != nil {
		t.Fatalf("Execute 2: %v", err)
	}
	if !strings.Contains(out2, "Bereits in diesem Review gelesen: big.txt") {
		t.Fatalf("erwartete Deduplizierungshinweis, bekam:\n%s", out2)
	}

	// Expliziter Bereich darf über Zeile 200 hinaus lesen.
	out3, err := exec.Execute(context.Background(), "review_read_file", `{"path":"big.txt","start_line":201,"end_line":250}`)
	if err != nil {
		t.Fatalf("Execute 3: %v", err)
	}
	if !strings.Contains(out3, "zeile-250") || strings.Contains(out3, "zeile-200") {
		t.Fatalf("erwartete Zeilen 201-250, bekam:\n%s", out3)
	}
}
