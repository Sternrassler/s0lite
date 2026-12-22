package review

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

func newPlanTestClient(t *testing.T, fn func(ctx context.Context, req llm.Request) (llm.Response, error)) *llm.Client {
	t.Helper()
	hooks := core.NewHookRegistry()
	hooks.Before("llm.api", 0, func(call *core.Call) error {
		req := call.Args[1].(llm.Request)
		if !req.Isolated {
			return errors.New("expected Isolated=true for plan review")
		}
		resp, err := fn(context.Background(), req)
		if err != nil {
			return err
		}
		call.SetResult(resp)
		return nil
	})
	return llm.NewClient(nil, hooks, nil)
}

func TestRunPlanReviewParallelDefaultLenses(t *testing.T) {
	dir := t.TempDir()
	planPath := "docs/plan.md"
	if err := os.MkdirAll(filepath.Join(dir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, planPath), []byte("# Test Plan\nStep 1: do X\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var active, maxActive atomic.Int32
	cl := newPlanTestClient(t, func(ctx context.Context, req llm.Request) (llm.Response, error) {
		cur := active.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
		active.Add(-1)
		return llm.Response{Message: llm.Message{Role: "assistant", Content: "ok: " + req.Messages[1].Text()[:25]}}, nil
	})

	rep, err := RunPlanReview(context.Background(), cl, PlanReviewRequest{
		RepoRoot:     dir,
		PlanPath:     planPath,
		ContextPaths: []string{"main.go"},
		Provider:     llm.Provider{Name: "mock"},
		Model:        "mock-model",
	})
	if err != nil {
		t.Fatalf("RunPlanReview failed: %v", err)
	}
	if rep.HasErrors {
		t.Fatalf("unexpected HasErrors=true: %+v", rep.Results)
	}
	if len(rep.Results) != 3 {
		t.Fatalf("expected 3 results, got %d", len(rep.Results))
	}
	if rep.Results[0].ID != "comprehension" || rep.Results[1].ID != "facts_risk" || rep.Results[2].ID != "readiness" {
		t.Fatalf("unexpected lens order: %+v", rep.Results)
	}
	if maxActive.Load() < 2 {
		t.Fatalf("expected parallel execution (maxActive >= 2), got %d", maxActive.Load())
	}
}

func TestRunPlanReviewCustomLensAndPartialFailure(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "plan.md"), []byte("# Plan\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cl := newPlanTestClient(t, func(ctx context.Context, req llm.Request) (llm.Response, error) {
		if strings.Contains(req.Messages[1].Text(), "(security)") {
			return llm.Response{}, errors.New("boom")
		}
		return llm.Response{Message: llm.Message{Role: "assistant", Content: "looks good"}}, nil
	})

	rep, err := RunPlanReview(context.Background(), cl, PlanReviewRequest{
		RepoRoot: dir,
		PlanPath: "plan.md",
		Provider: llm.Provider{Name: "mock"},
		Model:    "mock-model",
		Lenses: []PlanLens{
			{ID: "security", Title: "Security", Instructions: "Check auth."},
			{ID: "cost", Title: "Cost", Instructions: "Check cost."},
		},
	})
	if err != nil {
		t.Fatalf("RunPlanReview failed: %v", err)
	}
	if !rep.HasErrors {
		t.Fatal("expected HasErrors=true on partial failure")
	}
	if rep.Results[0].Error == "" || rep.Results[1].Output != "looks good" {
		t.Fatalf("unexpected partial failure results: %+v", rep.Results)
	}
}

func TestRunPlanReviewRejectsPathTraversal(t *testing.T) {
	dir := t.TempDir()
	cl := newPlanTestClient(t, func(ctx context.Context, req llm.Request) (llm.Response, error) {
		return llm.Response{Message: llm.Message{Role: "assistant", Content: "should not run"}}, nil
	})
	_, err := RunPlanReview(context.Background(), cl, PlanReviewRequest{
		RepoRoot: dir,
		PlanPath: "../secret.md",
		Provider: llm.Provider{Name: "mock"},
		Model:    "mock-model",
	})
	if err == nil {
		t.Fatal("expected error for path traversal")
	}
}

func TestReadRepoScopedFileRejectsSymlinkEscape(t *testing.T) {
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.md")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	repoRoot := t.TempDir()
	linkPath := filepath.Join(repoRoot, "escape.md")
	if err := os.Symlink(outsideFile, linkPath); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	if _, _, err := readRepoScopedFile(repoRoot, "escape.md", 1024); err == nil {
		t.Fatal("expected symlink escape to be rejected")
	}

	insideFile := filepath.Join(repoRoot, "plan.md")
	if err := os.WriteFile(insideFile, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, rel, err := readRepoScopedFile(repoRoot, "plan.md", 1024)
	if err != nil {
		t.Fatalf("unexpected error for valid file: %v", err)
	}
	if got != "ok" || rel != "plan.md" {
		t.Fatalf("unexpected result: got=%q rel=%q", got, rel)
	}
	if _, _, err := readRepoScopedFile(repoRoot, "plan.md", 1); err == nil {
		t.Fatal("expected oversized file to be rejected")
	}
}

func TestRunPlanReviewVerdictReasoningRedactionAndDedup(t *testing.T) {
	dir := t.TempDir()
	planPath := "plan.md"
	secret := "sk-" + "1234567890abcdef1234567890abcdef"
	if err := os.WriteFile(filepath.Join(dir, planPath), []byte("# Plan\ntoken="+secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package main\nfunc main() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var seenBody map[string]any
	var seenPrompt string
	var callCount atomic.Int32
	cl := newPlanTestClient(t, func(ctx context.Context, req llm.Request) (llm.Response, error) {
		callCount.Add(1)
		seenBody = req.Body
		seenPrompt = req.Messages[1].Text()
		return llm.Response{Message: llm.Message{Role: "assistant", Content: "Alles klar.\nUrteil: pass"}}, nil
	})

	rep, err := RunPlanReview(context.Background(), cl, PlanReviewRequest{
		RepoRoot:     dir,
		PlanPath:     planPath,
		ContextPaths: []string{"a.go", "./a.go"},
		Provider:     llm.Provider{Name: "codex", API: "codex", Reasoning: llm.ReasoningConfig{Field: "reasoning.effort"}},
		Model:        "gpt-6-sol",
		Reasoning:    "high",
		Lenses: []PlanLens{
			{ID: "facts_risk", Title: "Fakten", Instructions: "Prüfe."},
			{ID: "FACTS_RISK", Title: "Dup", Instructions: "Dup."},
		},
	})
	if err != nil {
		t.Fatalf("RunPlanReview failed: %v", err)
	}
	if callCount.Load() != 1 {
		t.Fatalf("expected deduplicated lens callCount=1, got %d", callCount.Load())
	}
	if len(rep.ContextPaths) != 1 {
		t.Fatalf("expected deduplicated contextPaths=1, got %v", rep.ContextPaths)
	}
	if !rep.RedactedInputs {
		t.Fatal("expected RedactedInputs=true when secret is present")
	}
	if strings.Contains(seenPrompt, secret) {
		t.Fatal("secret must not leak into reviewer prompt")
	}
	if !strings.Contains(seenPrompt, "   1: # Plan") {
		t.Fatalf("expected line numbers in prompt, got:\n%s", seenPrompt)
	}
	if seenBody["reasoning.effort"] != "high" {
		t.Fatalf("expected reasoning.effort=high forwarded via ReviewRequestBuilder, got %#v", seenBody)
	}
	if seenBody["store"] != false {
		t.Fatalf("expected store=false from ReviewRequestBuilder isolation, got %#v", seenBody)
	}
	if rep.Verdict != PlanVerdictPass || rep.HasErrors {
		t.Fatalf("expected Verdict=pass and HasErrors=false, got %+v", rep)
	}
}

func TestRunPlanReviewEmptyOutputAndBlockerVerdict(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "plan.md"), []byte("# Plan\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cl := newPlanTestClient(t, func(ctx context.Context, req llm.Request) (llm.Response, error) {
		if strings.Contains(req.Messages[1].Text(), "(empty)") {
			return llm.Response{Message: llm.Message{Role: "assistant", Content: "   "}}, nil
		}
		return llm.Response{Message: llm.Message{Role: "assistant", Content: "Kritische Lücke.\nUrteil: blocker"}}, nil
	})
	rep, err := RunPlanReview(context.Background(), cl, PlanReviewRequest{
		RepoRoot: dir,
		PlanPath: "plan.md",
		Provider: llm.Provider{Name: "mock"},
		Model:    "mock-model",
		Lenses: []PlanLens{
			{ID: "empty", Title: "Empty", Instructions: "x"},
			{ID: "block", Title: "Block", Instructions: "y"},
		},
	})
	if err != nil {
		t.Fatalf("RunPlanReview failed: %v", err)
	}
	if !rep.HasErrors || rep.Results[0].Error == "" {
		t.Fatalf("expected empty response error, got %+v", rep.Results[0])
	}
	if rep.Verdict != PlanVerdictBlocker || rep.Results[1].Verdict != PlanVerdictBlocker {
		t.Fatalf("expected blocker verdict, got %+v", rep)
	}
}

func TestParsePlanLensVerdict(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"ok\nUrteil: pass", PlanVerdictPass},
		{"bad\n**Urteil: blocker**", PlanVerdictBlocker},
		{"unclear\nVerdict: open", PlanVerdictOpen},
		{"no verdict line", PlanVerdictOpen},
		{"Urteil: passwort", PlanVerdictOpen},
		{"Urteil: pass\nnoch ein Nachtrag", PlanVerdictOpen},
		{"ok\nUrteil: pass\n\n", PlanVerdictPass},
	}
	for _, tc := range cases {
		if got := parsePlanLensVerdict(tc.in); got != tc.want {
			t.Errorf("parsePlanLensVerdict(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRunPlanReviewTotalPromptBudget(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "plan.md"), []byte("# Plan\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bigObjective := strings.Repeat("x", maxTotalPlanReviewBytes)
	cl := newPlanTestClient(t, func(ctx context.Context, req llm.Request) (llm.Response, error) {
		return llm.Response{Message: llm.Message{Role: "assistant", Content: "Urteil: pass"}}, nil
	})
	_, err := RunPlanReview(context.Background(), cl, PlanReviewRequest{
		RepoRoot:  dir,
		PlanPath:  "plan.md",
		Objective: bigObjective,
		Provider:  llm.Provider{Name: "mock"},
		Model:     "mock-model",
	})
	if err == nil {
		t.Fatal("expected total prompt budget error for oversized objective")
	}
}

func TestFirstAllFailedLensErrorPreservesHTTPError(t *testing.T) {
	httpErr := &llm.HTTPError{StatusCode: 429, Body: `{"resets_in_seconds":30}`}
	got := firstAllFailedLensError([]PlanLensResult{
		{ID: "a", Error: httpErr.Error(), callErr: httpErr},
		{ID: "b", Error: "other error"},
	})
	if !errors.Is(got, httpErr) {
		t.Fatalf("expected original HTTPError preserved, got %v", got)
	}
	if ok := firstAllFailedLensError([]PlanLensResult{
		{ID: "a", Error: httpErr.Error(), callErr: httpErr},
		{ID: "b", Verdict: PlanVerdictPass, Output: "ok"},
	}); ok != nil {
		t.Fatalf("expected nil when at least one lens succeeded, got %v", ok)
	}
	later429 := firstAllFailedLensError([]PlanLensResult{
		{ID: "a", Error: "generic error", callErr: errors.New("generic error")},
		{ID: "b", Error: httpErr.Error(), callErr: httpErr},
	})
	if !errors.Is(later429, httpErr) {
		t.Fatalf("expected later 429 HTTPError preferred, got %v", later429)
	}
	if rl := firstRateLimitLensError([]PlanLensResult{
		{ID: "a", Verdict: PlanVerdictPass, Output: "ok"},
		{ID: "b", Error: httpErr.Error(), callErr: httpErr},
	}); !errors.Is(rl, httpErr) {
		t.Fatalf("expected 429 detected on partial failure, got %v", rl)
	}
}

func TestRunPlanReviewRedactsLensOutputAndError(t *testing.T) {
	repo := t.TempDir()
	planPath := "plan.md"
	if err := os.WriteFile(filepath.Join(repo, planPath), []byte("# Plan\nEinfacher Plan."), 0o600); err != nil {
		t.Fatal(err)
	}
	secret := "sk-" + "abcdefghijklmnopqrstuvwxyz1234567890"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeSSETextResponse(w, "Leak: "+secret+"\nUrteil: pass")
	}))
	defer srv.Close()

	client := llm.NewClient(nil, core.NewHookRegistry(), srv.Client())
	rep, err := RunPlanReview(context.Background(), client, PlanReviewRequest{
		RepoRoot: repo,
		PlanPath: planPath,
		Provider: llm.Provider{Name: "openai", URL: srv.URL, API: "openai-responses"},
		Model:    "gpt-5.4",
		Lenses:   []PlanLens{{ID: "l1", Title: "L1", Instructions: "check"}},
	})
	if err != nil {
		t.Fatalf("RunPlanReview error: %v", err)
	}
	if strings.Contains(rep.Results[0].Output, secret) {
		t.Fatalf("Secret wurde in Output nicht redigiert: %q", rep.Results[0].Output)
	}
}
