package review

import (
	"encoding/json"
	"errors"
	"github.com/Sternrassler/s0lite/internal/plugins/review/cascade"
	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGenerateRunIDFormatUniquenessAndValidation(t *testing.T) {
	now := time.Date(2026, 12, 18, 6, 30, 15, 0, time.UTC)
	seen := make(map[string]struct{}, 64)
	for i := range 64 {
		id, err := generateRunID(now)
		if err != nil {
			t.Fatalf("GenerateRunID[%d] fehlgeschlagen: %v", i, err)
		}
		if !strings.HasPrefix(id, "20261218T063015Z-") {
			t.Fatalf("unerwartetes Zeitstempelpräfix in %q", id)
		}
		if err := cascade.ValidatePathSegment("runId", id); err != nil {
			t.Fatalf("ValidatePathSegment(%q) fehlgeschlagen: %v", id, err)
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("doppelte runId erzeugt: %q", id)
		}
		seen[id] = struct{}{}
	}
}

func TestPublishRunHomeAndRepoAtomicAndDigestVerification(t *testing.T) {
	base := t.TempDir()
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	repoRoot := filepath.Join(base, "repo")
	if err := os.MkdirAll(repoRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	for _, dirKind := range []string{cascade.RecordDirHome, cascade.RecordDirRepo} {
		t.Run("recordDir-"+dirKind, func(t *testing.T) {
			cfg := cascade.DefaultConfig()
			cfg.RecordDir = dirKind

			res, err := PublishRun(PublishRunInput{
				Config:   cfg,
				RepoRoot: repoRoot,
				Record: ReviewRecord{
					RepoID:       "repo-46",
					TaskID:       "issue-46",
					Round:        2,
					SnapshotMode: gitscope.SnapshotModeCommit,
					BaseSHA:      strings.Repeat("a", 40),
					HeadSHA:      strings.Repeat("b", 40),
					ReviewedHead: strings.Repeat("b", 40),
					Stage:        cascade.Stage2,
					Verdict:      cascade.VerdictErfuellt,
					Objective:    "Prüfe Diff mit sk-proj-SecretValue1234567890ab",
					Reviewers: []ReviewerResult{
						{
							ReviewerID: "rev-1",
							Transport:  TransportNative,
							Provider:   "anthropic",
							Model:      "claude-sonnet-4",
							Verdict:    cascade.VerdictErfuellt,
							Summary:    "Alles sauber",
						},
					},
				},
				DiffPatch:      "diff --git a/app.go b/app.go\n+const k = \"AKIAIOSFODNN7EXAMPLE\"\n",
				ReviewMarkdown: "# Review Runde 2\nKeine Befunde.\n",
				Now:            time.Date(2026, 12, 18, 7, 0, 0, 0, time.UTC),
			})
			if err != nil {
				t.Fatalf("PublishRun(%s) fehlgeschlagen: %v", dirKind, err)
			}

			expectedDir, err := cfg.ResolveRunDir(repoRoot, "repo-46", "issue-46", res.Record.RunID)
			if err != nil {
				t.Fatalf("ResolveRunDir: %v", err)
			}
			if res.RunDir != expectedDir {
				t.Fatalf("RunDir=%q, erwartet %q", res.RunDir, expectedDir)
			}

			// Alle 3 Pflichtartefakte müssen regulär existieren.
			for _, p := range []string{
				res.RecordPath,
				res.DiffPatchPath,
				filepath.Join(res.RunDir, "review-r2.md"),
			} {
				info, statErr := os.Lstat(p)
				if statErr != nil {
					t.Fatalf("Artefakt %q fehlt: %v", p, statErr)
				}
				if !info.Mode().IsRegular() {
					t.Fatalf("Artefakt %q ist keine reguläre Datei", p)
				}
			}

			// Secrets müssen vor Persistierung entfernt worden sein.
			diffDisk, err := os.ReadFile(res.DiffPatchPath)
			if err != nil {
				t.Fatalf("diff.patch lesen: %v", err)
			}
			if strings.Contains(string(diffDisk), "AKIAIOSFODNN7EXAMPLE") {
				t.Fatalf("diff.patch enthält unredigiertes Secret: %s", string(diffDisk))
			}

			recDisk, err := os.ReadFile(res.RecordPath)
			if err != nil {
				t.Fatalf("record.json lesen: %v", err)
			}
			if strings.Contains(string(recDisk), "sk-proj-SecretValue1234567890ab") {
				t.Fatalf("record.json enthält unredigiertes Secret: %s", string(recDisk))
			}

			// Round-Trip Digest-Verifikation inkl. diffSha256 und Artefakt-Digests.
			var reloaded ReviewRecord
			if err := json.Unmarshal(recDisk, &reloaded); err != nil {
				t.Fatalf("record.json parsen: %v", err)
			}
			if err := verifyRecordDigest(&reloaded); err != nil {
				t.Fatalf("VerifyRecordDigest fehlgeschlagen: %v", err)
			}
			if reloaded.DiffPatchSHA256 != sha256HexBytes(diffDisk) {
				t.Fatalf("DiffPatchSHA256 stimmt nicht: %s != %s", reloaded.DiffPatchSHA256, sha256HexBytes(diffDisk))
			}
			if reloaded.DiffSHA256 == "" || len(reloaded.Artifacts) != 2 {
				t.Fatalf("unerwartete Artefakt-Digests: diffSha256=%q artifacts=%+v", reloaded.DiffSHA256, reloaded.Artifacts)
			}

			// Kein Staging-Temp-Rest im runs-Verzeichnis.
			entries, err := os.ReadDir(filepath.Dir(res.RunDir))
			if err != nil {
				t.Fatalf("ReadDir runs: %v", err)
			}
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".tmp-run-") {
					t.Fatalf("Staging-Temp-Rest gefunden: %s", e.Name())
				}
			}
		})
	}
}

func TestPublishRunCollisionAbortsFailLoudWithoutModifyingExistingOrLeavingTemp(t *testing.T) {
	base := t.TempDir()
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	cfg := cascade.DefaultConfig()
	cfg.RecordDir = cascade.RecordDirHome
	fixedRunID := "20261218T071500Z-deadbeefcafebabe"

	first, err := PublishRun(PublishRunInput{
		Config: cfg,
		Record: ReviewRecord{
			RunID:        fixedRunID,
			RepoID:       "repo-col",
			TaskID:       "task-col",
			Round:        1,
			SnapshotMode: gitscope.SnapshotModeCommit,
			Stage:        cascade.Stage2,
			Verdict:      cascade.VerdictOffen,
		},
		DiffPatch:      "first diff\n",
		ReviewMarkdown: "first report\n",
	})
	if err != nil {
		t.Fatalf("erster PublishRun fehlgeschlagen: %v", err)
	}
	origRecordBytes, err := os.ReadFile(first.RecordPath)
	if err != nil {
		t.Fatalf("ReadFile orig: %v", err)
	}

	// Zweiter Publish mit derselben runId muss fail-loud mit ErrRunAlreadyExists abbrechen.
	_, err = PublishRun(PublishRunInput{
		Config: cfg,
		Record: ReviewRecord{
			RunID:        fixedRunID,
			RepoID:       "repo-col",
			TaskID:       "task-col",
			Round:        1,
			SnapshotMode: gitscope.SnapshotModeCommit,
			Stage:        cascade.Stage2,
			Verdict:      cascade.VerdictErfuellt,
		},
		DiffPatch:      "second diff\n",
		ReviewMarkdown: "second report\n",
	})
	if !errors.Is(err, ErrRunAlreadyExists) {
		t.Fatalf("erwartete ErrRunAlreadyExists, bekam: %v", err)
	}

	// Bestand muss exakt unverändert sein.
	afterBytes, err := os.ReadFile(first.RecordPath)
	if err != nil {
		t.Fatalf("ReadFile after: %v", err)
	}
	if string(afterBytes) != string(origRecordBytes) {
		t.Fatal("bestehende record.json wurde bei Kollision verändert")
	}

	// Auch ein bereits existierendes leeres Zielverzeichnis muss fail-loud kollidieren.
	emptyRunID := "20261218T071501Z-0123456789abcdef"
	emptyTarget, err := cfg.ResolveRunDir("", "repo-col", "task-col", emptyRunID)
	if err != nil {
		t.Fatalf("ResolveRunDir: %v", err)
	}
	if err := os.MkdirAll(emptyTarget, 0o700); err != nil {
		t.Fatalf("MkdirAll emptyTarget: %v", err)
	}
	_, err = PublishRun(PublishRunInput{
		Config: cfg,
		Record: ReviewRecord{
			RunID:        emptyRunID,
			RepoID:       "repo-col",
			TaskID:       "task-col",
			Round:        1,
			SnapshotMode: gitscope.SnapshotModeCommit,
			Stage:        cascade.Stage2,
			Verdict:      cascade.VerdictErfuellt,
		},
		DiffPatch: "diff\n",
	})
	if !errors.Is(err, ErrRunAlreadyExists) {
		t.Fatalf("erwartete ErrRunAlreadyExists bei leerem Zielordner, bekam: %v", err)
	}

	// Keine Temp-Verzeichnisse übrig.
	runsEntries, err := os.ReadDir(filepath.Dir(first.RunDir))
	if err != nil {
		t.Fatalf("ReadDir runs: %v", err)
	}
	for _, e := range runsEntries {
		if strings.HasPrefix(e.Name(), ".tmp-run-") {
			t.Fatalf("Temp-Verzeichnis nach Kollisionsabbruch verblieben: %s", e.Name())
		}
	}
}

func TestAttachUserApprovalPreservesCanonicalRecordDigest(t *testing.T) {
	base := t.TempDir()
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	cfg := cascade.DefaultConfig()
	cfg.RecordDir = cascade.RecordDirHome

	pub, err := PublishRun(PublishRunInput{
		Config: cfg,
		Record: ReviewRecord{
			RepoID:       "repo-ua",
			TaskID:       "task-ua",
			Round:        1,
			SnapshotMode: gitscope.SnapshotModeCommit,
			Stage:        cascade.Stage3,
			Verdict:      cascade.VerdictErfuellt,
		},
		DiffPatch:      "diff --git a/a.go b/a.go\n",
		ReviewMarkdown: "# Review\n",
	})
	if err != nil {
		t.Fatalf("PublishRun: %v", err)
	}

	// Falsche recordSha256 wird fail-closed abgelehnt.
	if _, err := AttachUserApproval(cfg, "", "repo-ua", "task-ua", pub.Record.RunID, cascade.UserApproval{
		Approved:     true,
		ApprovedBy:   "alice",
		ApprovedAt:   time.Now().UTC(),
		RunID:        pub.Record.RunID,
		RecordSHA256: strings.Repeat("0", 64),
	}); err == nil {
		t.Fatal("AttachUserApproval hätte bei falscher recordSha256 fehlschlagen müssen")
	}

	// Gültige Bindung an runId + recordSha256 erhält den kanonischen Digest.
	updated, err := AttachUserApproval(cfg, "", "repo-ua", "task-ua", pub.Record.RunID, cascade.UserApproval{
		Approved:       true,
		ApprovedBy:     "alice",
		ApprovedAt:     time.Date(2026, 12, 18, 7, 30, 0, 0, time.UTC),
		RunID:          pub.Record.RunID,
		RecordSHA256:   pub.Record.RecordSHA256,
		OverrideReason: "Geprüft",
	})
	if err != nil {
		t.Fatalf("AttachUserApproval fehlgeschlagen: %v", err)
	}
	if updated.RecordSHA256 != pub.Record.RecordSHA256 {
		t.Fatalf("recordSha256 hat sich durch userApproval verändert: %s != %s", updated.RecordSHA256, pub.Record.RecordSHA256)
	}
	if err := verifyRecordDigest(updated); err != nil {
		t.Fatalf("VerifyRecordDigest nach AttachUserApproval fehlgeschlagen: %v", err)
	}
	if err := validateUserApprovalBinding(updated.UserApproval, updated.RunID, updated.RecordSHA256); err != nil {
		t.Fatalf("ValidateUserApprovalBinding fehlgeschlagen: %v", err)
	}
}
