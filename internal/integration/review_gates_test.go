package integration

import (
	"context"
	"encoding/json"

	"github.com/Sternrassler/s0lite/internal/plugins/review/cascade"
	"io"
	"net/http"
	"net/http/httptest"
	"os"

	"path/filepath"
	"slices"
	"strings"

	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"

	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/plugins/review"
	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

// AK4: coverageDeficit-Gate (maxDiffBytes & maxToolCallsTotal).
func TestReviewCoverageDeficitGate(t *testing.T) {
	t.Run("maxDiffBytes-exceeded", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			testutil.WriteSSEText(w, `{"verdict":"erfuellt","summary":"Alles OK","findings":[],"gaps":[]}`)
		}))
		defer srv.Close()

		h := newReviewE2EHarness(t, map[string]any{
			"provider": "openai",
			"model":    "gpt-5.4",
			"providers": map[string]any{
				"anthropic-rev": map[string]any{
					"url":   srv.URL,
					"key":   "sk-ant-mock-1234567890",
					"api":   "chat",
					"model": "claude-sonnet-4",
				},
			},
			"review": map[string]any{
				"mode":         "assist",
				"recordDir":    "home",
				"cascade":      []string{"anthropic-rev"},
				"maxDiffBytes": 64,
			},
		}, srv.Client(), false)

		_, _ = h.hooks.Invoke("llm.complete", nil, llm.Request{
			Provider: llm.Provider{Name: "openai"},
			Model:    "gpt-5.4",
		}, llm.Response{Provider: "openai", Model: "gpt-5.4"})

		baseSHA, err := gitscope.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		largeBody := "package pkg\n\nfunc Big() string {\n\treturn \"" + strings.Repeat("abcdefghij", 20) + "\"\n}\n"
		testutil.WriteFile(t, filepath.Join(h.repoDir, "pkg", "big.go"), []byte(largeBody), 0o644)
		runReviewGit(t, h.repoDir, "add", "pkg/big.go")
		runReviewGit(t, h.repoDir, "commit", "-m", "large diff")
		headSHA, err := gitscope.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
		if err != nil {
			t.Fatal(err)
		}

		runRes := invokeReviewTool(t, h.toolsReg, review.ToolReviewRun, map[string]any{
			"trigger": "stage2",
			"range":   baseSHA + ".." + headSHA,
		})
		if runRes.OK == nil || !*runRes.OK {
			t.Fatalf("review_run fehlgeschlagen: %+v", runRes)
		}
		var runRep review.RunReport
		if err := json.Unmarshal([]byte(runRes.Text), &runRep); err != nil {
			t.Fatal(err)
		}
		if !runRep.CoverageDeficit || runRep.Verdict == cascade.VerdictErfuellt || runRep.Verdict != cascade.VerdictOffen {
			t.Fatalf("maxDiffBytes-Überschreitung muss coverageDeficit=true setzen und erfuellt verbieten: %+v", runRep)
		}

		rc, err := cascade.LoadConfig(h.cfg)
		if err != nil {
			t.Fatal(err)
		}
		rec, err := review.LoadPreviousRecord(rc, h.repoDir, runRep.RepoID, runRep.TaskID, runRep.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if !rec.CoverageDeficit || rec.Verdict == cascade.VerdictErfuellt {
			t.Fatalf("ReviewRecord muss coverageDeficit=true und != erfuellt speichern: %+v", rec)
		}

		verifyRes := invokeReviewTool(t, h.toolsReg, review.ToolReviewVerify, map[string]any{
			"task_id": runRep.TaskID,
			"run_id":  runRep.RunID,
		})
		if verifyRes.OK == nil || *verifyRes.OK {
			t.Fatalf("review_verify muss bei coverageDeficit=true ablehnen: %+v", verifyRes)
		}
		var vRep review.VerifyReport
		if err := json.Unmarshal([]byte(verifyRes.Text), &vRep); err != nil {
			t.Fatal(err)
		}
		if vRep.Passed {
			t.Fatalf("VerifyReport.Passed muss false sein: %+v", vRep)
		}

		if code, cmdErr := h.cmds.Run(context.Background(), "/review verify "+runRep.TaskID); cmdErr == nil || code != 1 {
			t.Fatalf("/review verify muss bei coverageDeficit=true Exit-Code 1 liefern: (%d, %v)", code, cmdErr)
		}

		if directRes, directErr := review.Verify(context.Background(), review.VerifyRequest{
			Config:   rc,
			RepoRoot: h.repoDir,
			RepoID:   runRep.RepoID,
			TaskID:   runRep.TaskID,
			RunID:    runRep.RunID,
		}); directErr == nil || directRes.Passed {
			t.Fatalf("review.Verify muss bei coverageDeficit=true ablehnen: %+v", directRes)
		}
	})

	t.Run("maxToolCallsTotal-exceeded", func(t *testing.T) {
		var step atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			switch step.Add(1) {
			case 1:
				writeReviewSSEToolCalls(w, llm.ToolCall{
					ID:       "tc1",
					Type:     "function",
					Function: llm.ToolCallFunction{Name: review.ToolReviewListFiles, Arguments: `{}`},
				})
			case 2:
				writeReviewSSEToolCalls(w, llm.ToolCall{
					ID:       "tc2",
					Type:     "function",
					Function: llm.ToolCallFunction{Name: review.ToolReviewReadFile, Arguments: `{"path":"pkg/small.go","ref":"head"}`},
				})
			default:
				testutil.WriteSSEText(w, `{"verdict":"erfuellt","summary":"OK","findings":[],"gaps":[]}`)
			}
		}))
		defer srv.Close()

		h := newReviewE2EHarness(t, map[string]any{
			"provider": "openai",
			"model":    "gpt-5.4",
			"providers": map[string]any{
				"anthropic-rev": map[string]any{
					"url":   srv.URL,
					"key":   "sk-ant-mock-1234567890",
					"api":   "chat",
					"model": "claude-sonnet-4",
				},
			},
			"review": map[string]any{
				"mode":              "assist",
				"recordDir":         "home",
				"cascade":           []string{"anthropic-rev"},
				"maxToolCallsTotal": 1,
			},
		}, srv.Client(), false)

		_, _ = h.hooks.Invoke("llm.complete", nil, llm.Request{
			Provider: llm.Provider{Name: "openai"},
			Model:    "gpt-5.4",
		}, llm.Response{Provider: "openai", Model: "gpt-5.4"})

		baseSHA, err := gitscope.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		testutil.WriteFile(t, filepath.Join(h.repoDir, "pkg", "small.go"), []byte("package pkg\nfunc Small() int { return 1 }\n"), 0o644)
		runReviewGit(t, h.repoDir, "add", "pkg/small.go")
		runReviewGit(t, h.repoDir, "commit", "-m", "small file")
		headSHA, err := gitscope.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
		if err != nil {
			t.Fatal(err)
		}

		runRes := invokeReviewTool(t, h.toolsReg, review.ToolReviewRun, map[string]any{
			"trigger": "stage2",
			"range":   baseSHA + ".." + headSHA,
		})
		if runRes.OK == nil || !*runRes.OK {
			t.Fatalf("review_run fehlgeschlagen: %+v", runRes)
		}
		var runRep review.RunReport
		if err := json.Unmarshal([]byte(runRes.Text), &runRep); err != nil {
			t.Fatal(err)
		}
		if !runRep.CoverageDeficit || runRep.Verdict != cascade.VerdictOffen {
			t.Fatalf("maxToolCallsTotal-Überschreitung muss coverageDeficit=true und verdict=offen liefern: %+v", runRep)
		}

		rc, err := cascade.LoadConfig(h.cfg)
		if err != nil {
			t.Fatal(err)
		}
		rec, err := review.LoadPreviousRecord(rc, h.repoDir, runRep.RepoID, runRep.TaskID, runRep.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if !rec.CoverageDeficit || rec.Verdict == cascade.VerdictErfuellt {
			t.Fatalf("ReviewRecord muss coverageDeficit=true und != erfuellt speichern: %+v", rec)
		}

		verifyRes := invokeReviewTool(t, h.toolsReg, review.ToolReviewVerify, map[string]any{
			"task_id": runRep.TaskID,
			"run_id":  runRep.RunID,
		})
		if verifyRes.OK == nil || *verifyRes.OK {
			t.Fatalf("review_verify muss bei maxToolCallsTotal-Defizit ablehnen: %+v", verifyRes)
		}
		if code, cmdErr := h.cmds.Run(context.Background(), "/review verify "+runRep.TaskID); cmdErr == nil || code != 1 {
			t.Fatalf("/review verify muss bei maxToolCallsTotal-Defizit Exit-Code 1 liefern: (%d, %v)", code, cmdErr)
		}
		if directRes, directErr := review.Verify(context.Background(), review.VerifyRequest{
			Config:   rc,
			RepoRoot: h.repoDir,
			RepoID:   runRep.RepoID,
			TaskID:   runRep.TaskID,
			RunID:    runRep.RunID,
		}); directErr == nil || directRes.Passed {
			t.Fatalf("review.Verify muss bei maxToolCallsTotal-Defizit ablehnen: %+v", directRes)
		}
	})
}

// AK5: Git-Config- & Env-Neutralisierung.
func TestReviewGitConfigAndEnvNeutralization(t *testing.T) {
	t.Setenv("GIT_DIFF_OPTS", "-U15")
	t.Setenv("GIT_EXTERNAL_DIFF", "/bin/false")
	t.Setenv("GIT_CONFIG_PARAMETERS", "'diff.noprefix=true'")
	t.Setenv("GIT_CONFIG_COUNT", "1")

	env := gitscope.GitEnv()
	for _, entry := range env {
		k, _, _ := strings.Cut(entry, "=")
		if k == "GIT_DIFF_OPTS" || k == "GIT_EXTERNAL_DIFF" || k == "GIT_CONFIG_PARAMETERS" || k == "GIT_CONFIG_COUNT" {
			t.Fatalf("GitEnv() darf geerbte Variable %q nicht übernehmen", k)
		}
	}
	for _, want := range []string{"LANG=C", "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0"} {
		if !slices.Contains(env, want) {
			t.Fatalf("GitEnv() fehlt Pflichteintrag %q: %v", want, env)
		}
	}

	cfgArgs := strings.Join(gitscope.CanonicalGitConfigArgs(), " ")
	for _, want := range []string{"color.diff=false", "diff.noprefix=false", "diff.srcPrefix=a/", "diff.dstPrefix=b/", "diff.external="} {
		if !strings.Contains(cfgArgs, want) {
			t.Fatalf("CanonicalGitConfigArgs() fehlt %q: %s", want, cfgArgs)
		}
	}
	diffArgs := gitscope.CanonicalDiffArgs()
	for _, want := range []string{"--no-color", "--no-ext-diff", "--no-textconv"} {
		if !slices.Contains(diffArgs, want) {
			t.Fatalf("CanonicalDiffArgs() fehlt %q: %v", want, diffArgs)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		testutil.WriteSSEText(w, `{"verdict":"erfuellt","summary":"OK","findings":[],"gaps":[]}`)
	}))
	defer srv.Close()

	h := newReviewE2EHarness(t, map[string]any{
		"provider": "openai",
		"model":    "gpt-5.4",
		"providers": map[string]any{
			"anthropic-rev": map[string]any{
				"url":   srv.URL,
				"key":   "sk-ant-mock-1234567890",
				"api":   "chat",
				"model": "claude-sonnet-4",
			},
		},
		"review": map[string]any{
			"mode":    "assist",
			"cascade": []string{"anthropic-rev"},
		},
	}, srv.Client(), false)

	_, _ = h.hooks.Invoke("llm.complete", nil, llm.Request{
		Provider: llm.Provider{Name: "openai"},
		Model:    "gpt-5.4",
	}, llm.Response{Provider: "openai", Model: "gpt-5.4"})

	// Commit-Änderung erzeugen.
	baseSHA, err := gitscope.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	testutil.WriteFile(t, filepath.Join(h.repoDir, "pkg", "app.go"), []byte("package pkg\n\nfunc Value() int {\n\treturn 99\n}\n"), 0o644)
	testutil.WriteFile(t, filepath.Join(h.repoDir, ".gitattributes"), []byte("*.go diff=evil\n"), 0o644)
	runReviewGit(t, h.repoDir, "add", "pkg/app.go", ".gitattributes")
	runReviewGit(t, h.repoDir, "commit", "-m", "update app and gitattributes")
	headSHA, err := gitscope.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	// Manipuliere .git/config mit diff.noprefix, color.diff, diff.srcPrefix=foo/ und externem Diff-Treiber.
	gitCfgPath := filepath.Join(h.repoDir, ".git", "config")
	rawCfg, err := os.ReadFile(gitCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	poison := "\n[diff]\n\tnoprefix = true\n\tsrcPrefix = foo/\n\tdstPrefix = bar/\n\texternal = /bin/false\n[diff \"evil\"]\n\tcommand = /bin/false\n\ttextconv = /bin/false\n[color]\n\tui = always\n\tdiff = always\n"
	if err := os.WriteFile(gitCfgPath, append(rawCfg, []byte(poison)...), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. CollectCommitCoverage liefert kanonische a/-/b/-Diffs ohne ANSI-Farben und ohne externen Diff-Treiber.
	cov, err := gitscope.CollectCommitCoverage(context.Background(), h.repoDir, baseSHA, headSHA)
	if err != nil {
		t.Fatalf("CollectCommitCoverage trotz manipulierter .git/config fehlgeschlagen: %v", err)
	}
	if strings.Contains(cov.Patch, "\x1b[") || strings.Contains(cov.Patch, "--- foo/") || strings.Contains(cov.Patch, "+++ bar/") {
		t.Fatalf("Commit-Patch nicht neutralisiert:\n%s", cov.Patch)
	}
	if !strings.Contains(cov.Patch, "diff --git a/pkg/app.go b/pkg/app.go") ||
		!strings.Contains(cov.Patch, "--- a/pkg/app.go") ||
		!strings.Contains(cov.Patch, "+++ b/pkg/app.go") {
		t.Fatalf("Commit-Patch fehlen kanonische a/b-Präfixe:\n%s", cov.Patch)
	}

	// 2. Working-Tree-Review (buildWorkingTreePatch + collectLocalConfigNeutralizationArgs via review_run).
	testutil.WriteFile(t, filepath.Join(h.repoDir, "pkg", "app.go"), []byte("package pkg\n\nfunc Value() int {\n\treturn 123\n}\n"), 0o644)
	testutil.WriteFile(t, filepath.Join(h.repoDir, "pkg", "new_wt.go"), []byte("package pkg\n\nfunc Extra() int { return 7 }\n"), 0o644)

	runRes := invokeReviewTool(t, h.toolsReg, review.ToolReviewRun, map[string]any{
		"trigger": "stage2",
	})
	if runRes.OK == nil || !*runRes.OK {
		t.Fatalf("Working-Tree review_run mit manipulierter Config/Env fehlgeschlagen: %+v", runRes)
	}
	var runRep review.RunReport
	if err := json.Unmarshal([]byte(runRes.Text), &runRep); err != nil {
		t.Fatal(err)
	}
	patchBytes, err := os.ReadFile(runRep.DiffPatchPath)
	if err != nil {
		t.Fatal(err)
	}
	wtPatch := string(patchBytes)
	if strings.Contains(wtPatch, "\x1b[") || strings.Contains(wtPatch, "--- foo/") || strings.Contains(wtPatch, "+++ bar/") {
		t.Fatalf("Working-Tree diff.patch nicht neutralisiert:\n%s", wtPatch)
	}
	for _, want := range []string{
		"diff --git a/pkg/app.go b/pkg/app.go",
		"--- a/pkg/app.go",
		"+++ b/pkg/app.go",
		"diff --git a/pkg/new_wt.go b/pkg/new_wt.go",
		"+++ b/pkg/new_wt.go",
	} {
		if !strings.Contains(wtPatch, want) {
			t.Fatalf("Working-Tree diff.patch fehlt %q:\n%s", want, wtPatch)
		}
	}
}

// AK6: Stufe-3-Zweitreviewer & Urteilsaggregation.
func TestReviewStage3SecondReviewerApprovalAndVerdictAggregation(t *testing.T) {
	// 1. AggregateVerdicts erzwingt gestoppt > offen > erfuellt (fail-closed bei ungültigen Werten).
	aggCases := []struct {
		in   []string
		want string
	}{
		{[]string{cascade.VerdictErfuellt, cascade.VerdictErfuellt}, cascade.VerdictErfuellt},
		{[]string{cascade.VerdictErfuellt, cascade.VerdictOffen}, cascade.VerdictOffen},
		{[]string{cascade.VerdictOffen, cascade.VerdictGestoppt}, cascade.VerdictGestoppt},
		{[]string{cascade.VerdictErfuellt, cascade.VerdictGestoppt}, cascade.VerdictGestoppt},
	}
	for _, tc := range aggCases {
		got, err := cascade.AggregateVerdicts(tc.in...)
		if err != nil || got != tc.want {
			t.Fatalf("AggregateVerdicts(%v) = (%q, %v), erwartet (%q, nil)", tc.in, got, err, tc.want)
		}
	}
	if got, err := cascade.AggregateVerdicts(cascade.VerdictErfuellt, "invalid"); err == nil || got != cascade.VerdictGestoppt {
		t.Fatalf("AggregateVerdicts mit ungültigem Wert muss gestoppt+Fehler liefern: (%q, %v)", got, err)
	}

	// 2. E2E-Stufe-3-Eskalation über stage3Globs + userApproval-Bindung.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		testutil.WriteSSEText(w, `{"verdict":"erfuellt","summary":"Stufe 3 geprüft","findings":[],"gaps":[],"signals":{"contradictionResolved":true,"providerIndependent":true,"coreAssumptionsVerified":true}}`)
	}))
	defer srv.Close()

	h := newReviewE2EHarness(t, map[string]any{
		"provider": "openai",
		"model":    "gpt-5.4",
		"providers": map[string]any{
			"anthropic-rev": map[string]any{
				"url":   srv.URL,
				"key":   "sk-ant-mock-1234567890",
				"api":   "chat",
				"model": "claude-sonnet-4",
			},
		},
		"review": map[string]any{
			"mode":        "assist",
			"recordDir":   "home",
			"cascade":     []string{"anthropic-rev"},
			"stage3Globs": []string{"critical/**"},
		},
	}, srv.Client(), false)

	_, _ = h.hooks.Invoke("llm.complete", nil, llm.Request{
		Provider: llm.Provider{Name: "openai"},
		Model:    "gpt-5.4",
	}, llm.Response{Provider: "openai", Model: "gpt-5.4"})

	baseSHA, err := gitscope.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	testutil.WriteFile(t, filepath.Join(h.repoDir, "critical", "auth.go"), []byte("package critical\n\nfunc Check() bool { return true }\n"), 0o644)
	runReviewGit(t, h.repoDir, "add", "critical/auth.go")
	runReviewGit(t, h.repoDir, "commit", "-m", "add critical auth")
	headSHA, err := gitscope.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	h.reviewExt.RepoID = "repo-ak6"

	// Ohne expliziten Trigger eskaliert stage3Globs in Stufe 3.
	if code, runErr := h.cmds.Run(context.Background(), "/review run "+baseSHA+".."+headSHA); runErr != nil || code != 0 {
		t.Fatalf("/review run fehlgeschlagen: (%d, %v)", code, runErr)
	}
	taskID := h.store.ID()

	// Ohne userApproval lehnt /review verify ab.
	if code, verErr := h.cmds.Run(context.Background(), "/review verify "+taskID); verErr == nil || code != 1 {
		t.Fatalf("/review verify ohne userApproval hätte fehlschlagen müssen: (%d, %v)", code, verErr)
	}

	rc, err := cascade.LoadConfig(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if repRes := invokeReviewTool(t, h.toolsReg, review.ToolReviewVerify, map[string]any{"task_id": taskID}); repRes.OK == nil || *repRes.OK {
		t.Fatalf("review_verify ohne userApproval hätte OK=false liefern müssen: %+v", repRes)
	} else {
		var vRep review.VerifyReport
		if err := json.Unmarshal([]byte(repRes.Text), &vRep); err != nil {
			t.Fatal(err)
		}
		if vRep.Stage != cascade.Stage3 || vRep.Passed {
			t.Fatalf("erwartete Stage3 mit Passed=false, bekam %+v", vRep)
		}
		if _, err := review.AttachUserApproval(rc, h.repoDir, "repo-ak6", taskID, vRep.RunID, cascade.UserApproval{
			Approved:     true,
			RunID:        vRep.RunID,
			RecordSHA256: strings.Repeat("0", 64),
		}); err == nil || !strings.Contains(err.Error(), "recordSha256") {
			t.Fatalf("AttachUserApproval mit falschem recordSha256 hätte wegen recordSha256 fehlschlagen müssen, bekam: %v", err)
		}

		// /review approve bindet an runId + recordSha256 und /review verify besteht.
		if code, appErr := h.cmds.Run(context.Background(), "/review approve "+taskID+" "+vRep.RunID); appErr != nil || code != 0 {
			t.Fatalf("/review approve fehlgeschlagen: (%d, %v)", code, appErr)
		}
		if code, verErr := h.cmds.Run(context.Background(), "/review verify "+taskID); verErr != nil || code != 0 {
			t.Fatalf("/review verify nach /review approve fehlgeschlagen: (%d, %v)", code, verErr)
		}
	}

	verifyOKRes := invokeReviewTool(t, h.toolsReg, review.ToolReviewVerify, map[string]any{"task_id": taskID})
	if verifyOKRes.OK == nil || !*verifyOKRes.OK {
		t.Fatalf("review_verify nach /review approve hätte OK=true liefern müssen: %+v", verifyOKRes)
	}

	// 3. Fehlendes/negatives Signal erzwingt zwei unabhängige Reviewer (distinctReviewerCount >= 2 && SecondReviewerVerified == true).
	cov, err := gitscope.CollectCommitCoverage(context.Background(), h.repoDir, baseSHA, headSHA)
	if err != nil {
		t.Fatal(err)
	}
	makeStage3Record := func(task string, secondVerified bool, reviewers []review.ReviewerResult, recVerdict string) review.PublishRunResult {
		rec := review.ReviewRecord{
			RepoID:                 "repo-stage3-sig",
			TaskID:                 task,
			Round:                  1,
			SnapshotMode:           gitscope.SnapshotModeCommit,
			BaseRef:                baseSHA,
			HeadRef:                headSHA,
			BaseSHA:                baseSHA,
			HeadSHA:                headSHA,
			ReviewedHead:           headSHA,
			Stage:                  cascade.Stage3,
			Trigger:                cascade.TriggerStage3,
			Manifest:               cov.Manifest,
			Bundles:                cov.Bundles,
			Verdict:                recVerdict,
			DiffSHA256:             cov.DiffSHA256,
			SecondReviewerVerified: secondVerified,
			Signals: &cascade.ReviewSignals{
				ContradictionResolved:   new(true),
				ProviderIndependent:     new(true),
				CoreAssumptionsVerified: new(false), // negatives Signal -> Zweitreviewer Pflicht!
			},
			Reviewers: reviewers,
		}
		pub, pubErr := review.PublishRun(review.PublishRunInput{
			Config:    rc,
			RepoRoot:  h.repoDir,
			Record:    rec,
			DiffPatch: cov.Patch,
		})
		if pubErr != nil {
			t.Fatalf("PublishRun(%s): %v", task, pubErr)
		}
		if _, appErr := review.AttachUserApproval(rc, h.repoDir, "repo-stage3-sig", task, pub.Record.RunID, cascade.UserApproval{
			Approved:     true,
			ApprovedBy:   "reviewer-lead",
			ApprovedAt:   time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC),
			RunID:        pub.Record.RunID,
			RecordSHA256: pub.Record.RecordSHA256,
		}); appErr != nil {
			t.Fatalf("AttachUserApproval(%s): %v", task, appErr)
		}
		return pub
	}

	rev1 := review.ReviewerResult{
		ReviewerID: "rev-anthropic",
		Transport:  review.TransportNative,
		Provider:   "anthropic",
		Model:      "claude-sonnet-4",
		Vendor:     cascade.VendorAnthropic,
		Verdict:    cascade.VerdictErfuellt,
	}
	rev2 := review.ReviewerResult{
		ReviewerID: "rev-google",
		Transport:  review.TransportNative,
		Provider:   "google",
		Model:      "gemini-2.5-pro",
		Vendor:     cascade.VendorGoogle,
		Verdict:    cascade.VerdictErfuellt,
	}
	rev2Offen := rev2
	rev2Offen.Verdict = cascade.VerdictOffen

	// Nur 1 Reviewer trotz SecondReviewerVerified=true -> abgelehnt (distinctReviewerCount < 2).
	pubSingle := makeStage3Record("task-s3-single", true, []review.ReviewerResult{rev1}, cascade.VerdictErfuellt)
	if vRes, vErr := review.Verify(context.Background(), review.VerifyRequest{
		Config:   rc,
		RepoRoot: h.repoDir,
		RepoID:   "repo-stage3-sig",
		TaskID:   "task-s3-single",
		RunID:    pubSingle.Record.RunID,
	}); vErr == nil || vRes.Passed {
		t.Fatalf("Stufe 3 mit negativem Signal und nur 1 Reviewer hätte abgelehnt werden müssen: %+v", vRes)
	}

	// 2 Reviewer ohne SecondReviewerVerified=true -> abgelehnt.
	pubUnverified2 := makeStage3Record("task-s3-unver2", false, []review.ReviewerResult{rev1, rev2}, cascade.VerdictErfuellt)
	if vRes, vErr := review.Verify(context.Background(), review.VerifyRequest{
		Config:   rc,
		RepoRoot: h.repoDir,
		RepoID:   "repo-stage3-sig",
		TaskID:   "task-s3-unver2",
		RunID:    pubUnverified2.Record.RunID,
	}); vErr == nil || vRes.Passed {
		t.Fatalf("Stufe 3 ohne SecondReviewerVerified=true hätte abgelehnt werden müssen: %+v", vRes)
	}

	// 2 unabhängige Reviewer mit unterschiedlichem Urteil (erfuellt + offen) bei Record-Verdict erfuellt -> AggregateVerdicts lehnt ab.
	pubInconsistent := makeStage3Record("task-s3-agg", true, []review.ReviewerResult{rev1, rev2Offen}, cascade.VerdictErfuellt)
	if vRes, vErr := review.Verify(context.Background(), review.VerifyRequest{
		Config:   rc,
		RepoRoot: h.repoDir,
		RepoID:   "repo-stage3-sig",
		TaskID:   "task-s3-agg",
		RunID:    pubInconsistent.Record.RunID,
	}); vErr == nil || vRes.Passed {
		t.Fatalf("AggregateVerdicts-Verstoß hätte im Verify-Gate abgelehnt werden müssen: %+v", vRes)
	}

	// 2 unabhängige Reviewer (erfuellt) + SecondReviewerVerified=true + gebundene userApproval -> besteht!
	pubValid2 := makeStage3Record("task-s3-valid2", true, []review.ReviewerResult{rev1, rev2}, cascade.VerdictErfuellt)
	vResOK, vErrOK := review.Verify(context.Background(), review.VerifyRequest{
		Config:   rc,
		RepoRoot: h.repoDir,
		RepoID:   "repo-stage3-sig",
		TaskID:   "task-s3-valid2",
		RunID:    pubValid2.Record.RunID,
	})
	if vErrOK != nil || !vResOK.Passed {
		t.Fatalf("Stufe 3 mit 2 unabhängigen Reviewern und gebundener userApproval hätte bestehen müssen: err=%v violations=%v", vErrOK, vResOK.Violations)
	}
}

// AK7: limitSelfReview.
func TestReviewLimitSelfReview(t *testing.T) {
	srv429 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		http.Error(w, "rate limit", http.StatusTooManyRequests)
	}))
	defer srv429.Close()

	srv500 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		http.Error(w, "server error", http.StatusInternalServerError)
	}))
	defer srv500.Close()

	srvClosed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	closedURL := srvClosed.URL
	srvClosed.Close()

	repoDir := setupReviewTempGitRepo(t)
	baseSHA, err := gitscope.ResolveCommitSHA(context.Background(), repoDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	testutil.WriteFile(t, filepath.Join(repoDir, "pkg", "app.go"), []byte("package pkg\nfunc Value() int { return 5 }\n"), 0o644)
	runReviewGit(t, repoDir, "add", "pkg/app.go")
	runReviewGit(t, repoDir, "commit", "-m", "change value")
	headSHA, err := gitscope.ResolveCommitSHA(context.Background(), repoDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	cov, err := gitscope.CollectCommitCoverage(context.Background(), repoDir, baseSHA, headSHA)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 18, 13, 0, 0, 0, time.UTC)
	cfg := cascade.DefaultConfig()

	newSel := func(statuses map[string]llm.AuthReadiness) *cascade.CascadeSelector {
		hooks := core.NewHookRegistry()
		coreCfg, cfgErr := core.NewConfigWithHooks(repoDir, "", hooks)
		if cfgErr != nil {
			t.Fatal(cfgErr)
		}
		registerReviewStaticAuthReady(hooks, statuses)
		client := llm.NewClient(coreCfg, hooks, srv429.Client())
		transport := review.NewNativeTransport(client)
		return &cascade.CascadeSelector{
			Config:     cfg,
			CoreConfig: coreCfg,
			Client:     client,
			Hooks:      hooks,
			Now:        func() time.Time { return now },
			Invoke: func(candCtx context.Context, cand cascade.CascadeCandidate) (cascade.CascadeInvokeResult, error) {
				if cand.UnsupportedTrigger {
					return cascade.CascadeInvokeResult{}, cascade.ErrUnsupportedTrigger
				}
				revRes, runErr := transport.RunReview(candCtx, review.ReviewerRequest{
					Config:         cfg,
					ReviewerID:     cand.Name,
					Candidate:      cand,
					MaxRetries:     -1,
					Stage:          cascade.Stage2,
					Trigger:        cascade.TriggerStage2,
					Round:          1,
					TaskID:         "task-ak7",
					RepoID:         "repo-ak7",
					RepoRoot:       repoDir,
					SnapshotMode:   gitscope.SnapshotModeCommit,
					CommitCoverage: cov,
				})
				if runErr != nil {
					return cascade.CascadeInvokeResult{}, runErr
				}
				return cascade.CascadeInvokeResult{Verdict: revRes.Verdict, Payload: revRes}, nil
			},
		}
	}

	authAll := map[string]llm.AuthReadiness{
		"openai":     {Status: llm.AuthStatusAvailable, AuthContextHash: "h-oai"},
		"anthropic":  {Status: llm.AuthStatusAvailable, AuthContextHash: "h-anth"},
		"google":     {Status: llm.AuthStatusExcluded, Reason: "kein Key", AuthContextHash: "h-gem"},
		"kimi":       {Status: llm.AuthStatusAvailable, AuthContextHash: "h-kimi"},
		"deepseek":   {Status: llm.AuthStatusAvailable, AuthContextHash: "h-ds"},
		"openrouter": {Status: llm.AuthStatusAvailable, AuthContextHash: "h-or"},
	}
	authAvailable := map[string]llm.AuthReadiness{
		"openai":     {Status: llm.AuthStatusAvailable, AuthContextHash: "h-oai"},
		"anthropic":  {Status: llm.AuthStatusAvailable, AuthContextHash: "h-anth"},
		"google":     {Status: llm.AuthStatusAvailable, AuthContextHash: "h-gem"},
		"kimi":       {Status: llm.AuthStatusAvailable, AuthContextHash: "h-kimi"},
		"deepseek":   {Status: llm.AuthStatusAvailable, AuthContextHash: "h-ds"},
		"openrouter": {Status: llm.AuthStatusAvailable, AuthContextHash: "h-or"},
	}

	baseCandidates := []cascade.CascadeCandidate{
		{Name: "writer-openai", Provider: llm.Provider{Name: "openai", URL: srv429.URL, HasKey: true, API: "chat"}, Model: "gpt-5.4"},
		{Name: "anth-limit", Provider: llm.Provider{Name: "anthropic", URL: srv429.URL, HasKey: true, API: "chat"}, Model: "claude-sonnet-4"},
		{Name: "google-auth", Provider: llm.Provider{Name: "google", URL: srv429.URL, HasKey: true, API: "chat"}, Model: "gemini-2.5-pro"},
		{Name: "kimi-unsup", Provider: llm.Provider{Name: "kimi", URL: srv429.URL, HasKey: true, API: "chat"}, Model: "kimi-for-coding", UnsupportedTrigger: true},
		{Name: "ds-inactive", Provider: llm.Provider{Name: "deepseek", URL: srv429.URL, HasKey: true, API: "chat"}, Model: "deepseek-chat", Inactive: true},
	}

	// 1. Positivfall in Stufe 2: alle aktiven Konkurrenten anderer Vendoren geprüft, mindestens einer per limit (429).
	selOK := newSel(authAll)
	resOK, err := selOK.SelectAndRun(context.Background(), cascade.CascadeRequest{
		Stage:         cascade.Stage2,
		WriterVendors: []string{cascade.VendorOpenAI},
		Candidates:    baseCandidates,
	})
	if err != nil {
		t.Fatalf("SelectAndRun(limitSelfReview OK): %v", err)
	}
	if !resOK.LimitSelfReview.Allowed || resOK.LimitSelfReview.LimitCount != 1 {
		t.Fatalf("erwartete LimitSelfReview Allowed=true, LimitCount=1, bekam %+v", resOK.LimitSelfReview)
	}

	// 2. Außerhalb von Stufe 2 (z. B. Stufe 3) strikt blockiert.
	resStage3, err := selOK.SelectAndRun(context.Background(), cascade.CascadeRequest{
		Stage:         cascade.Stage3,
		WriterVendors: []string{cascade.VendorOpenAI},
		Candidates:    baseCandidates,
	})
	if err != nil || resStage3.LimitSelfReview.Allowed {
		t.Fatalf("limitSelfReview muss außerhalb Stufe 2 blockiert bleiben: res=%+v err=%v", resStage3.LimitSelfReview, err)
	}

	// 3. Netzwerkfehler (geschlossener HTTP-Server -> network_error) blockiert limitSelfReview.
	netCands := []cascade.CascadeCandidate{
		baseCandidates[1], // anth-limit (429)
		{Name: "google-neterr", Provider: llm.Provider{Name: "google", URL: closedURL, HasKey: true, API: "chat"}, Model: "gemini-2.5-pro"},
	}
	resNet, err := newSel(authAvailable).SelectAndRun(context.Background(), cascade.CascadeRequest{
		Stage:         cascade.Stage2,
		WriterVendors: []string{cascade.VendorOpenAI},
		Candidates:    netCands,
	})
	if err != nil || resNet.LimitSelfReview.Allowed {
		t.Fatalf("limitSelfReview muss bei network_error blockiert bleiben: %+v err=%v", resNet.LimitSelfReview, err)
	}
	if len(resNet.CandidatesTried) != 2 || resNet.CandidatesTried[1].Outcome != cascade.CandidateNetworkError {
		t.Fatalf("erwartete CandidateNetworkError für google-neterr, bekam %+v", resNet.CandidatesTried)
	}

	// 4. API-Fehler (HTTP 500 -> error) blockiert limitSelfReview.
	errCands := []cascade.CascadeCandidate{
		baseCandidates[1], // anth-limit (429)
		{Name: "google-500", Provider: llm.Provider{Name: "google", URL: srv500.URL, HasKey: true, API: "chat"}, Model: "gemini-2.5-pro"},
	}
	resErr, err := newSel(authAvailable).SelectAndRun(context.Background(), cascade.CascadeRequest{
		Stage:         cascade.Stage2,
		WriterVendors: []string{cascade.VendorOpenAI},
		Candidates:    errCands,
	})
	if err != nil || resErr.LimitSelfReview.Allowed {
		t.Fatalf("limitSelfReview muss bei error blockiert bleiben: %+v err=%v", resErr.LimitSelfReview, err)
	}
	if len(resErr.CandidatesTried) != 2 || resErr.CandidatesTried[1].Outcome != cascade.CandidateError {
		t.Fatalf("erwartete CandidateError für google-500, bekam %+v", resErr.CandidatesTried)
	}

	// 5. Timeout blockiert limitSelfReview.
	selTimeout := newSel(authAvailable)
	selTimeout.Invoke = func(_ context.Context, cand cascade.CascadeCandidate) (cascade.CascadeInvokeResult, error) {
		if cand.Name == "anth-limit" {
			return cascade.CascadeInvokeResult{}, &llm.HTTPError{StatusCode: http.StatusTooManyRequests, Body: "429"}
		}
		return cascade.CascadeInvokeResult{}, context.DeadlineExceeded
	}
	resTimeout, err := selTimeout.SelectAndRun(context.Background(), cascade.CascadeRequest{
		Stage:         cascade.Stage2,
		WriterVendors: []string{cascade.VendorOpenAI},
		Candidates: []cascade.CascadeCandidate{
			baseCandidates[1],
			{Name: "google-timeout", Provider: llm.Provider{Name: "google", URL: srv429.URL, HasKey: true, API: "chat"}, Model: "gemini-2.5-pro"},
		},
	})
	if err != nil || resTimeout.LimitSelfReview.Allowed {
		t.Fatalf("limitSelfReview muss bei timeout blockiert bleiben: %+v err=%v", resTimeout.LimitSelfReview, err)
	}
	if len(resTimeout.CandidatesTried) != 2 || resTimeout.CandidatesTried[1].Outcome != cascade.CandidateTimeout {
		t.Fatalf("erwartete CandidateTimeout für google-timeout, bekam %+v", resTimeout.CandidatesTried)
	}

	// 6. Offener/unbekannter Vendor (openrouter mit unbekanntem Modell) blockiert limitSelfReview.
	openVendorCands := []cascade.CascadeCandidate{
		baseCandidates[1],
		{Name: "or-unknown", Provider: llm.Provider{Name: "openrouter", URL: srv429.URL, HasKey: true, API: "chat"}, Model: "acme/mystery-model"},
	}
	resOpenVendor, err := newSel(authAvailable).SelectAndRun(context.Background(), cascade.CascadeRequest{
		Stage:         cascade.Stage2,
		WriterVendors: []string{cascade.VendorOpenAI},
		Candidates:    openVendorCands,
	})
	if err != nil || resOpenVendor.LimitSelfReview.Allowed {
		t.Fatalf("limitSelfReview muss bei offenem Vendor blockiert bleiben: %+v err=%v", resOpenVendor.LimitSelfReview, err)
	}
	if len(resOpenVendor.CandidatesTried) != 2 || !resOpenVendor.CandidatesTried[1].IndependenceOpen {
		t.Fatalf("erwartete IndependenceOpen=true für or-unknown, bekam %+v", resOpenVendor.CandidatesTried)
	}

	// 7. Ungeprüfter aktiver Kandidat blockiert EvaluateLimitSelfReview.
	decUntried := cascade.EvaluateLimitSelfReview(
		cascade.Stage2,
		[]string{cascade.VendorOpenAI},
		[]cascade.CascadeCandidate{
			baseCandidates[1],
			{Name: "google-missing", Provider: llm.Provider{Name: "google", URL: srv429.URL, HasKey: true, API: "chat"}, Model: "gemini-2.5-pro"},
		},
		[]cascade.CandidateAttempt{
			{
				Candidate:   "anth-limit",
				Provider:    "anthropic",
				Model:       "claude-sonnet-4",
				Vendor:      cascade.VendorAnthropic,
				Active:      true,
				Checked:     true,
				Independent: true,
				Outcome:     cascade.CandidateLimit,
			},
		},
		cfg,
	)
	if decUntried.Allowed {
		t.Fatalf("EvaluateLimitSelfReview muss ungeprüften aktiven Kandidaten blockieren: %+v", decUntried)
	}
}

// AK8: Delivery-Guard enforce mit lokalem Bare-Remote und Artefakt-Folgecommit.
func TestReviewDeliveryGuardEnforceWithLocalBareRemote(t *testing.T) {
	t.Run("recordDir-home-block-unreviewed-allow-verified-and-block-code-followup", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			testutil.WriteSSEText(w, `{"verdict":"erfuellt","summary":"Delivery OK","findings":[],"gaps":[]}`)
		}))
		defer srv.Close()

		h := newReviewE2EHarness(t, map[string]any{
			"provider": "openai",
			"model":    "gpt-5.4",
			"providers": map[string]any{
				"anthropic-rev": map[string]any{
					"url":   srv.URL,
					"key":   "sk-ant-mock-1234567890",
					"api":   "chat",
					"model": "claude-sonnet-4",
				},
			},
			"review": map[string]any{
				"mode":      "enforce",
				"recordDir": "home",
				"cascade":   []string{"anthropic-rev"},
			},
		}, srv.Client(), true)

		_, _ = h.hooks.Invoke("llm.complete", nil, llm.Request{
			Provider: llm.Provider{Name: "openai"},
			Model:    "gpt-5.4",
		}, llm.Response{Provider: "openai", Model: "gpt-5.4"})

		bareDir := filepath.Join(t.TempDir(), "remote.git")
		if err := os.MkdirAll(bareDir, 0o755); err != nil {
			t.Fatal(err)
		}
		runReviewGit(t, bareDir, "init", "--bare")
		runReviewGit(t, h.repoDir, "remote", "add", "origin", bareDir)

		curBranch := strings.TrimSpace(runReviewGit(t, h.repoDir, "rev-parse", "--abbrev-ref", "HEAD"))
		initSHA, err := gitscope.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		runReviewGit(t, h.repoDir, "push", "-u", "origin", curBranch)

		// Neuer Code-Commit ohne Review.
		testutil.WriteFile(t, filepath.Join(h.repoDir, "pkg", "feature.go"), []byte("package pkg\n\nfunc Feature() int { return 10 }\n"), 0o644)
		runReviewGit(t, h.repoDir, "add", "pkg/feature.go")
		runReviewGit(t, h.repoDir, "commit", "-m", "add feature")
		featSHA, err := gitscope.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
		if err != nil {
			t.Fatal(err)
		}

		// 1. git push ohne Review wird im enforce-Modus fail-closed blockiert.
		resBlocked := invokeReviewTool(t, h.toolsReg, "terminal", map[string]any{"command": "git push origin " + curBranch})
		if resBlocked.OK == nil || *resBlocked.OK {
			t.Fatalf("git push ohne Review-Verify muss im Modus enforce blockiert werden: %+v", resBlocked)
		}
		if remoteSHA := strings.TrimSpace(runReviewGit(t, bareDir, "rev-parse", "refs/heads/"+curBranch)); remoteSHA != initSHA {
			t.Fatalf("Bare-Remote darf nach blockiertem Push nicht aktualisiert sein (got=%s want=%s)", remoteSHA, initSHA)
		}

		// 2. Review durchführen -> git push gegen lokales Bare-Remote besteht und pusht featSHA.
		if code, runErr := h.cmds.Run(context.Background(), "/review run stage2 "+initSHA+".."+featSHA); runErr != nil || code != 0 {
			t.Fatalf("/review run fehlgeschlagen: (%d, %v)", code, runErr)
		}
		resAllowed := invokeReviewTool(t, h.toolsReg, "terminal", map[string]any{"command": "git push origin " + curBranch})
		if resAllowed.OK == nil || !*resAllowed.OK {
			t.Fatalf("git push nach bestandenem Verify gegen Bare-Remote hätte bestehen müssen: %+v", resAllowed)
		}
		if remoteSHA := strings.TrimSpace(runReviewGit(t, bareDir, "rev-parse", "refs/heads/"+curBranch)); remoteSHA != featSHA {
			t.Fatalf("Bare-Remote muss auf featSHA (%s) stehen, bekam %s", featSHA, remoteSHA)
		}

		// 3. Nachfolgender Code-Commit nach bereits erfolgtem Review -> git push wieder fail-closed blockiert.
		testutil.WriteFile(t, filepath.Join(h.repoDir, "pkg", "followup.go"), []byte("package pkg\n\nfunc FollowUp() int { return 20 }\n"), 0o644)
		runReviewGit(t, h.repoDir, "add", "pkg/followup.go")
		runReviewGit(t, h.repoDir, "commit", "-m", "unreviewed followup code")

		resFollowBlocked := invokeReviewTool(t, h.toolsReg, "terminal", map[string]any{"command": "git push origin " + curBranch})
		if resFollowBlocked.OK == nil || *resFollowBlocked.OK {
			t.Fatalf("git push nach unreviewtem Code-Folgecommit muss blockiert werden: %+v", resFollowBlocked)
		}
		if remoteSHA := strings.TrimSpace(runReviewGit(t, bareDir, "rev-parse", "refs/heads/"+curBranch)); remoteSHA != featSHA {
			t.Fatalf("Bare-Remote darf nach blockiertem Folgecommit-Push nicht verändert werden: got=%s want=%s", remoteSHA, featSHA)
		}
	})

	t.Run("recordDir-repo-allows-integrity-checked-artifact-followup-commit", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			testutil.WriteSSEText(w, `{"verdict":"erfuellt","summary":"Repo-Artefakte OK","findings":[],"gaps":[]}`)
		}))
		defer srv.Close()

		h := newReviewE2EHarness(t, map[string]any{
			"provider": "openai",
			"model":    "gpt-5.4",
			"providers": map[string]any{
				"anthropic-rev": map[string]any{
					"url":   srv.URL,
					"key":   "sk-ant-mock-1234567890",
					"api":   "chat",
					"model": "claude-sonnet-4",
				},
			},
			"review": map[string]any{
				"mode":      "enforce",
				"recordDir": "repo",
				"cascade":   []string{"anthropic-rev"},
			},
		}, srv.Client(), true)

		_, _ = h.hooks.Invoke("llm.complete", nil, llm.Request{
			Provider: llm.Provider{Name: "openai"},
			Model:    "gpt-5.4",
		}, llm.Response{Provider: "openai", Model: "gpt-5.4"})

		bareDir := filepath.Join(t.TempDir(), "remote-repo.git")
		if err := os.MkdirAll(bareDir, 0o755); err != nil {
			t.Fatal(err)
		}
		runReviewGit(t, bareDir, "init", "--bare")
		runReviewGit(t, h.repoDir, "remote", "add", "origin", bareDir)
		curBranch := strings.TrimSpace(runReviewGit(t, h.repoDir, "rev-parse", "--abbrev-ref", "HEAD"))

		baseSHA, err := gitscope.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		testutil.WriteFile(t, filepath.Join(h.repoDir, "pkg", "repo_feat.go"), []byte("package pkg\n\nfunc RepoFeat() int { return 33 }\n"), 0o644)
		runReviewGit(t, h.repoDir, "add", "pkg/repo_feat.go")
		runReviewGit(t, h.repoDir, "commit", "-m", "add repo feature")
		codeSHA, err := gitscope.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
		if err != nil {
			t.Fatal(err)
		}

		runRes := invokeReviewTool(t, h.toolsReg, review.ToolReviewRun, map[string]any{
			"trigger": "stage2",
			"range":   baseSHA + ".." + codeSHA,
		})
		if runRes.OK == nil || !*runRes.OK {
			t.Fatalf("review_run(recordDir=repo) fehlgeschlagen: %+v", runRes)
		}
		var runRep review.RunReport
		if err := json.Unmarshal([]byte(runRes.Text), &runRep); err != nil {
			t.Fatal(err)
		}

		// Reinen Artefakt-Folgecommit unter docs/reviews/<task-id>/runs/<runId>/ committen.
		relArtifactDir := filepath.Join("docs", "reviews", runRep.TaskID, "runs", runRep.RunID)
		runReviewGit(t, h.repoDir, "add", relArtifactDir)
		runReviewGit(t, h.repoDir, "commit", "-m", "commit review artifacts")
		artifactHeadSHA, err := gitscope.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
		if err != nil {
			t.Fatal(err)
		}

		resPushArtifact := invokeReviewTool(t, h.toolsReg, "terminal", map[string]any{"command": "git push origin " + curBranch})
		if resPushArtifact.OK == nil || !*resPushArtifact.OK {
			t.Fatalf("git push mit reinem Artefakt-Folgecommit hätte bestehen müssen: %+v", resPushArtifact)
		}
		if remoteSHA := strings.TrimSpace(runReviewGit(t, bareDir, "rev-parse", "refs/heads/"+curBranch)); remoteSHA != artifactHeadSHA {
			t.Fatalf("Bare-Remote muss auf artifactHeadSHA (%s) stehen, bekam %s", artifactHeadSHA, remoteSHA)
		}

		// Zusätzlicher Code-Commit nach dem Artefakt-Folgecommit wird wieder blockiert.
		testutil.WriteFile(t, filepath.Join(h.repoDir, "pkg", "extra_after.go"), []byte("package pkg\nfunc ExtraAfter() {}\n"), 0o644)
		runReviewGit(t, h.repoDir, "add", "pkg/extra_after.go")
		runReviewGit(t, h.repoDir, "commit", "-m", "extra code after artifact commit")
		resPushExtra := invokeReviewTool(t, h.toolsReg, "terminal", map[string]any{"command": "git push origin " + curBranch})
		if resPushExtra.OK == nil || *resPushExtra.OK {
			t.Fatalf("git push nach Code-Commit auf Artefakt-Commit muss blockiert werden: %+v", resPushExtra)
		}
	})
}
