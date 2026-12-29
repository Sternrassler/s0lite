package review

import (
	"context"
	"encoding/json"
	"github.com/Sternrassler/s0lite/internal/plugins/review/cascade"
	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setupCommitRepoForGate(t *testing.T) (repoDir, baseSHA, headSHA string, cov *gitscope.CommitCoverage) {
	t.Helper()
	repoDir = setupTempGitRepo(t)
	var err error
	baseSHA, err = gitscope.ResolveCommitSHA(context.Background(), repoDir, "HEAD")
	if err != nil {
		t.Fatalf("gitscope.ResolveCommitSHA base: %v", err)
	}
	writeTestFile(t, filepath.Join(repoDir, "internal", "service.go"), []byte("package internal\n\nfunc Run() int { return 42 }\n"), 0o644)
	runTestGit(t, repoDir, "add", "internal/service.go")
	runTestGit(t, repoDir, "commit", "-m", "add service")
	headSHA, err = gitscope.ResolveCommitSHA(context.Background(), repoDir, "HEAD")
	if err != nil {
		t.Fatalf("gitscope.ResolveCommitSHA head: %v", err)
	}
	cov, err = gitscope.CollectCommitCoverage(context.Background(), repoDir, baseSHA, headSHA)
	if err != nil {
		t.Fatalf("gitscope.CollectCommitCoverage: %v", err)
	}
	return repoDir, baseSHA, headSHA, cov
}

func makeValidStage2Record(repoID, taskID, baseSHA, headSHA string, cov *gitscope.CommitCoverage) ReviewRecord {
	return ReviewRecord{
		RepoID:       repoID,
		TaskID:       taskID,
		Round:        1,
		SnapshotMode: gitscope.SnapshotModeCommit,
		BaseRef:      baseSHA,
		HeadRef:      headSHA,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		ReviewedHead: headSHA,
		Stage:        cascade.Stage2,
		Trigger:      cascade.TriggerStage2,
		Manifest:     cov.Manifest,
		Bundles:      cov.Bundles,
		Verdict:      cascade.VerdictErfuellt,
		DiffSHA256:   cov.DiffSHA256,
		Reviewers: []ReviewerResult{
			{
				ReviewerID: "rev-anthropic",
				Transport:  TransportNative,
				Provider:   "anthropic",
				Model:      "claude-sonnet-4",
				Vendor:     cascade.VendorAnthropic,
				Verdict:    cascade.VerdictErfuellt,
				Summary:    "Geprüft und erfüllt",
			},
		},
	}
}

func TestVerifyGateSuccessAndCoreFailClosedChecks(t *testing.T) {
	base := t.TempDir()
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	repoDir, baseSHA, headSHA, cov := setupCommitRepoForGate(t)

	cfg := cascade.DefaultConfig()
	cfg.RecordDir = cascade.RecordDirHome

	// 1. Gültiger Commit-Run bei reviewedHead == HEAD besteht Verify.
	pub, err := PublishRun(PublishRunInput{
		Config:         cfg,
		RepoRoot:       repoDir,
		Record:         makeValidStage2Record("repo-g1", "task-g1", baseSHA, headSHA, cov),
		DiffPatch:      cov.Patch,
		ReviewMarkdown: "# Review\nErfüllt.\n",
	})
	if err != nil {
		t.Fatalf("PublishRun: %v", err)
	}

	vRes, err := Verify(context.Background(), VerifyRequest{
		Config:   cfg,
		RepoRoot: repoDir,
		RepoID:   "repo-g1",
		TaskID:   "task-g1",
		RunID:    pub.Record.RunID,
	})
	if err != nil || !vRes.Passed {
		t.Fatalf("Verify hätte bestehen müssen: passed=%v err=%v violations=%v", vRes.Passed, err, vRes.Violations)
	}
	if vRes.ArtifactFollowUp {
		t.Fatal("ArtifactFollowUp hätte bei reviewedHead==HEAD false sein müssen")
	}

	// 2. coverageDeficit: true blockiert erfuellt strikt.
	deficitRec := makeValidStage2Record("repo-g1", "task-deficit", baseSHA, headSHA, cov)
	deficitRec.CoverageDeficit = true
	deficitRec.CoverageDeficitReasons = []string{"maxDiffBytes überschritten"}
	deficitRec.Verdict = cascade.VerdictErfuellt
	pubDeficit, err := PublishRun(PublishRunInput{
		Config:    cfg,
		RepoRoot:  repoDir,
		Record:    deficitRec,
		DiffPatch: cov.Patch,
	})
	if err != nil {
		t.Fatalf("PublishRun deficit: %v", err)
	}
	if res, err := Verify(context.Background(), VerifyRequest{
		Config:   cfg,
		RepoRoot: repoDir,
		RepoID:   "repo-g1",
		TaskID:   "task-deficit",
		RunID:    pubDeficit.Record.RunID,
	}); err == nil || res.Passed {
		t.Fatalf("coverageDeficit=true hätte erfuellt blockieren müssen: %+v", res)
	}

	// 3. Inkonsistentes Urteil (Reviewer sagte offen, Record sagt erfuellt) scheitert via AggregateVerdicts.
	inconsRec := makeValidStage2Record("repo-g1", "task-incons", baseSHA, headSHA, cov)
	inconsRec.Reviewers[0].Verdict = cascade.VerdictOffen
	inconsRec.Verdict = cascade.VerdictErfuellt
	pubIncons, err := PublishRun(PublishRunInput{
		Config:    cfg,
		RepoRoot:  repoDir,
		Record:    inconsRec,
		DiffPatch: cov.Patch,
	})
	if err != nil {
		t.Fatalf("PublishRun incons: %v", err)
	}
	if res, err := Verify(context.Background(), VerifyRequest{
		Config:   cfg,
		RepoRoot: repoDir,
		RepoID:   "repo-g1",
		TaskID:   "task-incons",
		RunID:    pubIncons.Record.RunID,
	}); err == nil || res.Passed {
		t.Fatalf("inkonsistentes Urteil hätte fehlschlagen müssen: %+v", res)
	}

	// 4. working-tree-Modus wird beim finalen Verify abgelehnt.
	wtRec := makeValidStage2Record("repo-g1", "task-wt", baseSHA, headSHA, cov)
	wtRec.SnapshotMode = gitscope.SnapshotModeWorkingTree
	pubWT, err := PublishRun(PublishRunInput{
		Config:    cfg,
		RepoRoot:  repoDir,
		Record:    wtRec,
		DiffPatch: cov.Patch,
	})
	if err != nil {
		t.Fatalf("PublishRun wt: %v", err)
	}
	if res, err := Verify(context.Background(), VerifyRequest{
		Config:   cfg,
		RepoRoot: repoDir,
		RepoID:   "repo-g1",
		TaskID:   "task-wt",
		RunID:    pubWT.Record.RunID,
	}); err == nil || res.Passed {
		t.Fatalf("working-tree hätte beim finalen Verify abgelehnt werden müssen: %+v", res)
	}
}

func TestVerifyGateArtifactTamperingAndSymlinkDetection(t *testing.T) {
	base := t.TempDir()
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	repoDir, baseSHA, headSHA, cov := setupCommitRepoForGate(t)

	cfg := cascade.DefaultConfig()
	cfg.RecordDir = cascade.RecordDirHome

	// 1. Manipulierte diff.patch wird über Digest erkannt.
	pub1, err := PublishRun(PublishRunInput{
		Config:    cfg,
		RepoRoot:  repoDir,
		Record:    makeValidStage2Record("repo-t", "task-tamper-diff", baseSHA, headSHA, cov),
		DiffPatch: cov.Patch,
	})
	if err != nil {
		t.Fatalf("PublishRun 1: %v", err)
	}
	if err := os.WriteFile(pub1.DiffPatchPath, []byte("manipulated diff\n"), 0o600); err != nil {
		t.Fatalf("WriteFile diff.patch: %v", err)
	}
	if res, err := Verify(context.Background(), VerifyRequest{
		Config:   cfg,
		RepoRoot: repoDir,
		RepoID:   "repo-t",
		TaskID:   "task-tamper-diff",
		RunID:    pub1.Record.RunID,
	}); err == nil || res.Passed {
		t.Fatalf("manipulierte diff.patch hätte erkannt werden müssen: %+v", res)
	}

	// 2. Symlink als review-r1.md wird blockiert.
	pub2, err := PublishRun(PublishRunInput{
		Config:    cfg,
		RepoRoot:  repoDir,
		Record:    makeValidStage2Record("repo-t", "task-symlink", baseSHA, headSHA, cov),
		DiffPatch: cov.Patch,
	})
	if err != nil {
		t.Fatalf("PublishRun 2: %v", err)
	}
	externalCopy := filepath.Join(base, "real-report.md")
	origReport, err := os.ReadFile(pub2.ReportPath)
	if err != nil {
		t.Fatalf("ReadFile report: %v", err)
	}
	if err := os.WriteFile(externalCopy, origReport, 0o600); err != nil {
		t.Fatalf("WriteFile externalCopy: %v", err)
	}
	if err := os.Remove(pub2.ReportPath); err != nil {
		t.Fatalf("Remove report: %v", err)
	}
	if err := os.Symlink(externalCopy, pub2.ReportPath); err != nil {
		t.Fatalf("Symlink report: %v", err)
	}
	if res, err := Verify(context.Background(), VerifyRequest{
		Config:   cfg,
		RepoRoot: repoDir,
		RepoID:   "repo-t",
		TaskID:   "task-symlink",
		RunID:    pub2.Record.RunID,
	}); err == nil || res.Passed {
		t.Fatalf("Symlink auf review-r1.md hätte blockiert werden müssen: %+v", res)
	}
}

func TestVerifyGateStage3UserApprovalBinding(t *testing.T) {
	base := t.TempDir()
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	repoDir, baseSHA, headSHA, cov := setupCommitRepoForGate(t)

	cfg := cascade.DefaultConfig()
	cfg.RecordDir = cascade.RecordDirHome
	cfg.Stage3Globs = []string{"internal/**"}

	rec := makeValidStage2Record("repo-s3", "task-s3", baseSHA, headSHA, cov)
	rec.Stage = cascade.Stage3
	rec.Trigger = cascade.TriggerStage3
	rec.Signals = &cascade.ReviewSignals{
		ContradictionResolved:   new(true),
		ProviderIndependent:     new(true),
		CoreAssumptionsVerified: new(true),
	}

	pub, err := PublishRun(PublishRunInput{
		Config:    cfg,
		RepoRoot:  repoDir,
		Record:    rec,
		DiffPatch: cov.Patch,
	})
	if err != nil {
		t.Fatalf("PublishRun stage3: %v", err)
	}

	// Ohne userApproval muss Stufe 3 fehlschlagen.
	if res, err := Verify(context.Background(), VerifyRequest{
		Config:   cfg,
		RepoRoot: repoDir,
		RepoID:   "repo-s3",
		TaskID:   "task-s3",
		RunID:    pub.Record.RunID,
	}); err == nil || res.Passed {
		t.Fatalf("Stufe 3 ohne userApproval hätte fehlschlagen müssen: %+v", res)
	}

	// Manipulierte userApproval mit falscher recordSha256 direkt in record.json -> muss fehlschlagen.
	badRec := pub.Record.Clone()
	badRec.UserApproval = &cascade.UserApproval{
		Approved:     true,
		ApprovedBy:   "alice",
		ApprovedAt:   time.Now().UTC(),
		RunID:        pub.Record.RunID,
		RecordSHA256: strings.Repeat("f", 64),
	}
	badRaw, _ := json.MarshalIndent(badRec, "", "  ")
	if err := os.WriteFile(pub.RecordPath, badRaw, 0o600); err != nil {
		t.Fatalf("WriteFile badRec: %v", err)
	}
	if res, err := Verify(context.Background(), VerifyRequest{
		Config:   cfg,
		RepoRoot: repoDir,
		RepoID:   "repo-s3",
		TaskID:   "task-s3",
		RunID:    pub.Record.RunID,
	}); err == nil || res.Passed {
		t.Fatalf("Stufe 3 mit falsch gebundener userApproval hätte fehlschlagen müssen: %+v", res)
	}

	// Korrekt gebundene userApproval (runId + recordSha256) via AttachUserApproval -> besteht!
	if _, err := AttachUserApproval(cfg, repoDir, "repo-s3", "task-s3", pub.Record.RunID, cascade.UserApproval{
		Approved:     true,
		ApprovedBy:   "alice",
		ApprovedAt:   time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC),
		RunID:        pub.Record.RunID,
		RecordSHA256: pub.Record.RecordSHA256,
	}); err != nil {
		t.Fatalf("AttachUserApproval: %v", err)
	}
	vRes, err := Verify(context.Background(), VerifyRequest{
		Config:   cfg,
		RepoRoot: repoDir,
		RepoID:   "repo-s3",
		TaskID:   "task-s3",
		RunID:    pub.Record.RunID,
	})
	if err != nil || !vRes.Passed {
		t.Fatalf("Stufe 3 mit gebundener userApproval hätte bestehen müssen: err=%v violations=%v", err, vRes.Violations)
	}
}

func TestVerifyGateArtifactFollowUpCommitExceptionVsCodeExtraAndSymlinkCommits(t *testing.T) {
	t.Run("allowed-artifact-only-followup-commit", func(t *testing.T) {
		repoDir, baseSHA, headSHA, cov := setupCommitRepoForGate(t)
		cfg := cascade.DefaultConfig()
		cfg.RecordDir = cascade.RecordDirRepo

		pub, err := PublishRun(PublishRunInput{
			Config:    cfg,
			RepoRoot:  repoDir,
			Record:    makeValidStage2Record("repo-f1", "task-f1", baseSHA, headSHA, cov),
			DiffPatch: cov.Patch,
		})
		if err != nil {
			t.Fatalf("PublishRun: %v", err)
		}

		// Folgecommit enthält ausschließlich die regulären, integritätsgeprüften Run-Artefakte.
		runTestGit(t, repoDir, "add", "docs/reviews/task-f1/runs/"+pub.Record.RunID)
		runTestGit(t, repoDir, "commit", "-m", "add review artifacts")

		vRes, err := Verify(context.Background(), VerifyRequest{
			Config:   cfg,
			RepoRoot: repoDir,
			RepoID:   "repo-f1",
			TaskID:   "task-f1",
			RunID:    pub.Record.RunID,
		})
		if err != nil || !vRes.Passed || !vRes.ArtifactFollowUp {
			t.Fatalf("reiner Artefakt-Folgecommit hätte bestehen müssen: passed=%v followUp=%v err=%v violations=%v", vRes.Passed, vRes.ArtifactFollowUp, err, vRes.Violations)
		}
	})

	t.Run("rejected-code-followup-commit", func(t *testing.T) {
		repoDir, baseSHA, headSHA, cov := setupCommitRepoForGate(t)
		cfg := cascade.DefaultConfig()
		cfg.RecordDir = cascade.RecordDirRepo

		pub, err := PublishRun(PublishRunInput{
			Config:    cfg,
			RepoRoot:  repoDir,
			Record:    makeValidStage2Record("repo-f2", "task-f2", baseSHA, headSHA, cov),
			DiffPatch: cov.Patch,
		})
		if err != nil {
			t.Fatalf("PublishRun: %v", err)
		}

		// Folgecommit ändert zusätzlich Produktivcode -> muss fail-closed scheitern!
		writeTestFile(t, filepath.Join(repoDir, "internal", "service.go"), []byte("package internal\n\nfunc Run() int { return 99 }\n"), 0o644)
		runTestGit(t, repoDir, "add", "docs/reviews/task-f2/runs/"+pub.Record.RunID, "internal/service.go")
		runTestGit(t, repoDir, "commit", "-m", "artifacts plus code change")

		if res, err := Verify(context.Background(), VerifyRequest{
			Config:   cfg,
			RepoRoot: repoDir,
			RepoID:   "repo-f2",
			TaskID:   "task-f2",
			RunID:    pub.Record.RunID,
		}); err == nil || res.Passed {
			t.Fatalf("Code-Folgecommit hätte fail-closed abgelehnt werden müssen: %+v", res)
		}
	})

	t.Run("rejected-extra-file-in-run-dir-followup-commit", func(t *testing.T) {
		repoDir, baseSHA, headSHA, cov := setupCommitRepoForGate(t)
		cfg := cascade.DefaultConfig()
		cfg.RecordDir = cascade.RecordDirRepo

		pub, err := PublishRun(PublishRunInput{
			Config:    cfg,
			RepoRoot:  repoDir,
			Record:    makeValidStage2Record("repo-f3", "task-f3", baseSHA, headSHA, cov),
			DiffPatch: cov.Patch,
		})
		if err != nil {
			t.Fatalf("PublishRun: %v", err)
		}

		// Extra-Datei im Run-Verzeichnis ist kein verifiziertes Artefakt -> fail-closed!
		writeTestFile(t, filepath.Join(pub.RunDir, "extra.txt"), []byte("sneaky\n"), 0o644)
		runTestGit(t, repoDir, "add", "docs/reviews/task-f3/runs/"+pub.Record.RunID)
		runTestGit(t, repoDir, "commit", "-m", "artifacts plus extra file")

		if res, err := Verify(context.Background(), VerifyRequest{
			Config:   cfg,
			RepoRoot: repoDir,
			RepoID:   "repo-f3",
			TaskID:   "task-f3",
			RunID:    pub.Record.RunID,
		}); err == nil || res.Passed {
			t.Fatalf("Extra-Datei-Folgecommit hätte fail-closed abgelehnt werden müssen: %+v", res)
		}
	})

	t.Run("rejected-symlink-in-followup-commit", func(t *testing.T) {
		repoDir, baseSHA, headSHA, cov := setupCommitRepoForGate(t)
		cfg := cascade.DefaultConfig()
		cfg.RecordDir = cascade.RecordDirRepo

		pub, err := PublishRun(PublishRunInput{
			Config:    cfg,
			RepoRoot:  repoDir,
			Record:    makeValidStage2Record("repo-f4", "task-f4", baseSHA, headSHA, cov),
			DiffPatch: cov.Patch,
		})
		if err != nil {
			t.Fatalf("PublishRun: %v", err)
		}

		// Symlink (120000) im Folgecommit im Run-Ordner -> fail-closed (auch wenn nur im Commit-Tree vorhanden)!
		symlinkPath := filepath.Join(pub.RunDir, "evil-link.md")
		if err := os.Symlink("../../../../README.md", symlinkPath); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
		runTestGit(t, repoDir, "add", "docs/reviews/task-f4/runs/"+pub.Record.RunID)
		runTestGit(t, repoDir, "commit", "-m", "artifacts plus symlink")
		if err := os.Remove(symlinkPath); err != nil {
			t.Fatalf("Remove symlink: %v", err)
		}

		if res, err := Verify(context.Background(), VerifyRequest{
			Config:   cfg,
			RepoRoot: repoDir,
			RepoID:   "repo-f4",
			TaskID:   "task-f4",
			RunID:    pub.Record.RunID,
		}); err == nil || res.Passed {
			t.Fatalf("Symlink-Folgecommit hätte fail-closed abgelehnt werden müssen: %+v", res)
		}
	})

	t.Run("rejected-followup-under-recordDir-home", func(t *testing.T) {
		base := t.TempDir()
		t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
		repoDir, baseSHA, headSHA, cov := setupCommitRepoForGate(t)

		cfg := cascade.DefaultConfig()
		cfg.RecordDir = cascade.RecordDirHome

		pub, err := PublishRun(PublishRunInput{
			Config:    cfg,
			RepoRoot:  repoDir,
			Record:    makeValidStage2Record("repo-f5", "task-f5", baseSHA, headSHA, cov),
			DiffPatch: cov.Patch,
		})
		if err != nil {
			t.Fatalf("PublishRun: %v", err)
		}

		// Nachfolge-Commit verschiebt HEAD bei recordDir=home -> keine Ausnahme zulässig!
		writeTestFile(t, filepath.Join(repoDir, "README.md"), []byte("changed after review\n"), 0o644)
		runTestGit(t, repoDir, "add", "README.md")
		runTestGit(t, repoDir, "commit", "-m", "after review")

		if res, err := Verify(context.Background(), VerifyRequest{
			Config:   cfg,
			RepoRoot: repoDir,
			RepoID:   "repo-f5",
			TaskID:   "task-f5",
			RunID:    pub.Record.RunID,
		}); err == nil || res.Passed {
			t.Fatalf("Folgecommit bei recordDir=home hätte fail-closed abgelehnt werden müssen: %+v", res)
		}
	})
}

func TestDistinctReviewerCountUsesVendors(t *testing.T) {
	sameVendor := []ReviewerResult{
		{ReviewerID: "r1", Provider: "codex", Vendor: "openai", Model: "gpt-a"},
		{ReviewerID: "r2", Provider: "openai", Vendor: "openai", Model: "gpt-b"},
	}
	if got := distinctReviewerCount(sameVendor); got != 1 {
		t.Fatalf("gleicher Vendor muss als 1 zählen, bekam %d", got)
	}
	diffVendor := []ReviewerResult{
		{ReviewerID: "r1", Provider: "codex", Vendor: "openai", Model: "gpt-a"},
		{ReviewerID: "r2", Provider: "anthropic", Vendor: "anthropic", Model: "claude-a"},
	}
	if got := distinctReviewerCount(diffVendor); got != 2 {
		t.Fatalf("verschiedene Vendoren müssen als 2 zählen, bekam %d", got)
	}
	unknownVendor := []ReviewerResult{
		{ReviewerID: "r1", Provider: "custom-a", Vendor: "", Model: "m1"},
		{ReviewerID: "r2", Provider: "custom-b", Vendor: "unknown", Model: "m2"},
	}
	if got := distinctReviewerCount(unknownVendor); got != 0 {
		t.Fatalf("unbekannte Vendoren dürfen nicht als unabhängige Vendoren zählen, bekam %d", got)
	}
}
