package review

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/Sternrassler/s0lite/internal/plugins/review/cascade"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/extensions/compact"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/testutil"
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

	rep, err := runPlanReview(context.Background(), cl, planReviewRequest{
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

	rep, err := runPlanReview(context.Background(), cl, planReviewRequest{
		RepoRoot: dir,
		PlanPath: "plan.md",
		Provider: llm.Provider{Name: "mock"},
		Model:    "mock-model",
		Lenses: []planLens{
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
	_, err := runPlanReview(context.Background(), cl, planReviewRequest{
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

	rep, err := runPlanReview(context.Background(), cl, planReviewRequest{
		RepoRoot:     dir,
		PlanPath:     planPath,
		ContextPaths: []string{"a.go", "./a.go"},
		Provider:     llm.Provider{Name: "codex", API: "codex", Reasoning: llm.ReasoningConfig{Field: "reasoning.effort"}},
		Model:        "gpt-6-sol",
		Reasoning:    "high",
		Lenses: []planLens{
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
	rep, err := runPlanReview(context.Background(), cl, planReviewRequest{
		RepoRoot: dir,
		PlanPath: "plan.md",
		Provider: llm.Provider{Name: "mock"},
		Model:    "mock-model",
		Lenses: []planLens{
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
	_, err := runPlanReview(context.Background(), cl, planReviewRequest{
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
	got := firstAllFailedLensError([]planLensResult{
		{ID: "a", Error: httpErr.Error(), callErr: httpErr},
		{ID: "b", Error: "other error"},
	})
	if !errors.Is(got, httpErr) {
		t.Fatalf("expected original HTTPError preserved, got %v", got)
	}
	if ok := firstAllFailedLensError([]planLensResult{
		{ID: "a", Error: httpErr.Error(), callErr: httpErr},
		{ID: "b", Verdict: PlanVerdictPass, Output: "ok"},
	}); ok != nil {
		t.Fatalf("expected nil when at least one lens succeeded, got %v", ok)
	}
	later429 := firstAllFailedLensError([]planLensResult{
		{ID: "a", Error: "generic error", callErr: errors.New("generic error")},
		{ID: "b", Error: httpErr.Error(), callErr: httpErr},
	})
	if !errors.Is(later429, httpErr) {
		t.Fatalf("expected later 429 HTTPError preferred, got %v", later429)
	}
	if rl := firstRateLimitLensError([]planLensResult{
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
		testutil.WriteSSEText(w, "Leak: "+secret+"\nUrteil: pass")
	}))
	defer srv.Close()

	client := llm.NewClient(nil, core.NewHookRegistry(), srv.Client())
	rep, err := runPlanReview(context.Background(), client, planReviewRequest{
		RepoRoot: repo,
		PlanPath: planPath,
		Provider: llm.Provider{Name: "openai", URL: srv.URL, API: "openai-responses"},
		Model:    "gpt-5.4",
		Lenses:   []planLens{{ID: "l1", Title: "L1", Instructions: "check"}},
	})
	if err != nil {
		t.Fatalf("RunPlanReview error: %v", err)
	}
	if strings.Contains(rep.Results[0].Output, secret) {
		t.Fatalf("Secret wurde in Output nicht redigiert: %q", rep.Results[0].Output)
	}
}

type recordedReviewUsage struct {
	provider string
	model    string
	usage    llm.Usage
}

func TestPlanReviewUsageOrderDeterministic(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "plan.md"), []byte("# Plan\nSchritt 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	lens2Done := make(chan struct{})
	lens1Done := make(chan struct{})

	clientHooks := core.NewHookRegistry()
	var clientHookHits atomic.Int32
	clientHooks.After("review.usage", 0, func(call *core.Call) error {
		clientHookHits.Add(1)
		return nil
	})
	clientHooks.Before("llm.api", 0, func(call *core.Call) error {
		req := call.Args[1].(llm.Request)
		prompt := req.Messages[1].Text()
		switch {
		case strings.Contains(prompt, "(lens-c)"):
			defer close(lens2Done)
			call.SetResult(llm.Response{
				Message:  llm.Message{Role: "assistant", Content: "C ok\nUrteil: pass"},
				Provider: "  ",
				Model:    "resp-model-c",
				Usage: llm.Usage{
					PromptTokens:    300,
					ReportedCostUSD: new(0.03),
				},
			})
		case strings.Contains(prompt, "(lens-b)"):
			select {
			case <-lens2Done:
			case <-time.After(2 * time.Second):
				return errors.New("timeout waiting for lens-c")
			}
			defer close(lens1Done)
			call.SetResult(llm.Response{
				Message:  llm.Message{Role: "assistant", Content: "B ok\nUrteil: pass"},
				Provider: "resp-prov-b",
				Model:    "resp-model-b",
				Usage: llm.Usage{
					PromptTokens:     200,
					CompletionTokens: 50,
					TotalTokens:      250,
				},
			})
		case strings.Contains(prompt, "(lens-a)"):
			select {
			case <-lens1Done:
			case <-time.After(2 * time.Second):
				return errors.New("timeout waiting for lens-b")
			}
			call.SetResult(llm.Response{
				Message: llm.Message{Role: "assistant", Content: "A ok\nUrteil: pass"},
				Usage: llm.Usage{
					PromptTokens:     100,
					CompletionTokens: 20,
					TotalTokens:      120,
					CachedTokens:     40,
				},
			})
		}
		return nil
	})

	reqHooks := core.NewHookRegistry()
	var mu sync.Mutex
	var events []recordedReviewUsage
	reqHooks.After("review.usage", 0, func(call *core.Call) error {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, recordedReviewUsage{
			provider: call.Args[0].(string),
			model:    call.Args[1].(string),
			usage:    call.Args[2].(llm.Usage),
		})
		return nil
	})

	client := llm.NewClient(nil, clientHooks, nil)
	rep, err := runPlanReview(context.Background(), client, planReviewRequest{
		RepoRoot: dir,
		PlanPath: "plan.md",
		Provider: llm.Provider{Name: "req-prov"},
		Model:    "req-model",
		Hooks:    reqHooks,
		Lenses: []planLens{
			{ID: "lens-a", Title: "A", Instructions: "check a"},
			{ID: "lens-b", Title: "B", Instructions: "check b"},
			{ID: "lens-c", Title: "C", Instructions: "check c"},
		},
	})
	if err != nil {
		t.Fatalf("RunPlanReview failed: %v", err)
	}
	if rep.HasErrors || rep.Verdict != PlanVerdictPass {
		t.Fatalf("unexpected report: %+v", rep)
	}
	if clientHookHits.Load() != 0 {
		t.Fatalf("expected req.Hooks to override client.Hooks without emitting on clientHooks, got %d hits", clientHookHits.Load())
	}
	if len(events) != 3 {
		t.Fatalf("expected 3 review.usage events, got %d: %+v", len(events), events)
	}
	if events[0].provider != "req-prov" || events[0].model != "req-model" || events[0].usage.PromptTokens != 100 || events[0].usage.CachedTokens != 40 {
		t.Fatalf("unexpected event[0]: %+v", events[0])
	}
	if events[1].provider != "resp-prov-b" || events[1].model != "resp-model-b" || events[1].usage.TotalTokens != 250 {
		t.Fatalf("unexpected event[1]: %+v", events[1])
	}
	if events[2].provider != "req-prov" || events[2].model != "resp-model-c" || events[2].usage.ReportedCostUSD == nil || *events[2].usage.ReportedCostUSD != 0.03 {
		t.Fatalf("unexpected event[2]: %+v", events[2])
	}

	// Fallback auf client.Hooks, wenn req.Hooks nil ist.
	fallbackHooks := core.NewHookRegistry()
	var fallbackEvents []recordedReviewUsage
	fallbackHooks.After("review.usage", 0, func(call *core.Call) error {
		mu.Lock()
		defer mu.Unlock()
		fallbackEvents = append(fallbackEvents, recordedReviewUsage{
			provider: call.Args[0].(string),
			model:    call.Args[1].(string),
			usage:    call.Args[2].(llm.Usage),
		})
		return nil
	})
	fallbackHooks.Before("llm.api", 0, func(call *core.Call) error {
		call.SetResult(llm.Response{
			Message: llm.Message{Role: "assistant", Content: "ok\nUrteil: pass"},
			Usage:   llm.Usage{CacheWriteTokens: 15},
		})
		return nil
	})
	fallbackClient := llm.NewClient(nil, fallbackHooks, nil)
	if _, err := runPlanReview(context.Background(), fallbackClient, planReviewRequest{
		RepoRoot: dir,
		PlanPath: "plan.md",
		Provider: llm.Provider{Name: "fb-prov"},
		Model:    "fb-model",
		Lenses:   []planLens{{ID: "only", Title: "Only", Instructions: "check"}},
	}); err != nil {
		t.Fatalf("fallback RunPlanReview failed: %v", err)
	}
	if len(fallbackEvents) != 1 || fallbackEvents[0].provider != "fb-prov" || fallbackEvents[0].model != "fb-model" || fallbackEvents[0].usage.CacheWriteTokens != 15 {
		t.Fatalf("unexpected fallback events: %+v", fallbackEvents)
	}
}

func TestPlanReviewUsagePartialFailureAndEmptyResponse(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "plan.md"), []byte("# Plan\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	hooks := core.NewHookRegistry()
	hooks.Before("llm.api", 0, func(call *core.Call) error {
		req := call.Args[1].(llm.Request)
		prompt := req.Messages[1].Text()
		switch {
		case strings.Contains(prompt, "(ok-lens)"):
			call.SetResult(llm.Response{
				Message: llm.Message{Role: "assistant", Content: "Passt.\nUrteil: pass"},
				Usage:   llm.Usage{PromptTokens: 110, CompletionTokens: 10},
			})
		case strings.Contains(prompt, "(empty-lens)"):
			call.SetResult(llm.Response{
				Message: llm.Message{Role: "assistant", Content: "   "},
				Usage:   llm.Usage{CacheWriteLongTokens: 25},
			})
		case strings.Contains(prompt, "(err-lens)"):
			return errors.New("upstream error")
		}
		return nil
	})

	var mu sync.Mutex
	var events []recordedReviewUsage
	hooks.After("review.usage", 0, func(call *core.Call) error {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, recordedReviewUsage{
			provider: call.Args[0].(string),
			model:    call.Args[1].(string),
			usage:    call.Args[2].(llm.Usage),
		})
		return nil
	})

	client := llm.NewClient(nil, hooks, nil)
	rep, err := runPlanReview(context.Background(), client, planReviewRequest{
		RepoRoot: dir,
		PlanPath: "plan.md",
		Provider: llm.Provider{Name: "mock"},
		Model:    "mock-model",
		Lenses: []planLens{
			{ID: "ok-lens", Title: "OK", Instructions: "ok"},
			{ID: "empty-lens", Title: "Empty", Instructions: "empty"},
			{ID: "err-lens", Title: "Err", Instructions: "err"},
		},
	})
	if err != nil {
		t.Fatalf("RunPlanReview failed: %v", err)
	}
	if !rep.HasErrors {
		t.Fatal("expected HasErrors=true")
	}
	if len(events) != 2 {
		t.Fatalf("expected 2 review.usage events (ok-lens + empty-lens), got %d: %+v", len(events), events)
	}
	if events[0].usage.PromptTokens != 110 {
		t.Fatalf("expected ok-lens usage first, got %+v", events[0])
	}
	if events[1].usage.CacheWriteLongTokens != 25 {
		t.Fatalf("expected empty-lens usage second, got %+v", events[1])
	}
}

func TestPlanReviewUsageSkipsEmptyUsage(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "plan.md"), []byte("# Plan\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	hooks := core.NewHookRegistry()
	hooks.Before("llm.api", 0, func(call *core.Call) error {
		req := call.Args[1].(llm.Request)
		prompt := req.Messages[1].Text()
		switch {
		case strings.Contains(prompt, "(zero)"):
			call.SetResult(llm.Response{
				Message: llm.Message{Role: "assistant", Content: "ok\nUrteil: pass"},
				Usage:   llm.Usage{},
			})
		case strings.Contains(prompt, "(negative)"):
			call.SetResult(llm.Response{
				Message: llm.Message{Role: "assistant", Content: "ok\nUrteil: pass"},
				Usage:   llm.Usage{PromptTokens: -1, CompletionTokens: -5},
			})
		case strings.Contains(prompt, "(nonzero)"):
			call.SetResult(llm.Response{
				Message: llm.Message{Role: "assistant", Content: "ok\nUrteil: pass"},
				Usage:   llm.Usage{ReportedCostUSD: new(0.0)},
			})
		}
		return nil
	})

	var mu sync.Mutex
	var events []recordedReviewUsage
	hooks.After("review.usage", 0, func(call *core.Call) error {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, recordedReviewUsage{
			provider: call.Args[0].(string),
			model:    call.Args[1].(string),
			usage:    call.Args[2].(llm.Usage),
		})
		return nil
	})

	client := llm.NewClient(nil, hooks, nil)
	if _, err := runPlanReview(context.Background(), client, planReviewRequest{
		RepoRoot: dir,
		PlanPath: "plan.md",
		Provider: llm.Provider{Name: "mock"},
		Model:    "mock-model",
		Lenses: []planLens{
			{ID: "zero", Title: "Zero", Instructions: "z"},
			{ID: "negative", Title: "Negative", Instructions: "n"},
			{ID: "nonzero", Title: "NonZero", Instructions: "nz"},
		},
	}); err != nil {
		t.Fatalf("RunPlanReview failed: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("expected exactly 1 review.usage event (ReportedCostUSD != nil), got %d: %+v", len(events), events)
	}
	if events[0].usage.ReportedCostUSD == nil || *events[0].usage.ReportedCostUSD != 0 {
		t.Fatalf("unexpected usage event: %+v", events[0])
	}
}

func TestPlanReviewUsageViaRunReviewPlanToolE2E(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	repo := filepath.Join(tmp, "repo")
	t.Setenv("HOME", home)
	t.Setenv("S0LITE_HOME", filepath.Join(tmp, "s0lite"))
	t.Setenv("S0LITE_REVIEW_MODE", "assist")

	if err := os.MkdirAll(filepath.Join(repo, ".s0lite"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "plan.md"), []byte("# Plan\nStep 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgJSON := `{
  "providers": {
    "codex-rev": {"url": "https://example.invalid", "key": "k1", "api": "chat", "model": "gpt-6-sol"},
    "anthropic-rev": {"url": "https://example.invalid", "key": "k2", "api": "chat", "model": "claude-custom-review"}
  },
  "review": {
    "mode": "assist",
    "cascade": ["codex-rev", "anthropic-rev"]
  }
}`
	if err := os.WriteFile(filepath.Join(repo, ".s0lite", "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := core.SetTrust(repo, true); err != nil {
		t.Fatal(err)
	}

	hooks := core.NewHookRegistry()
	registerStaticAuthReady(hooks, map[string]llm.AuthReadiness{
		"codex-rev":     {Status: llm.AuthStatusAvailable, AuthContextHash: "h1"},
		"anthropic-rev": {Status: llm.AuthStatusAvailable, AuthContextHash: "h2"},
	})
	cfg, err := core.NewConfigWithHooks(repo, "", hooks)
	if err != nil {
		t.Fatal(err)
	}

	statuslineExt := extensions.NewStatuslineExtension(cfg, hooks, nil)
	testutil.InitPlugin(statuslineExt.Plugin(), hooks, nil)
	usageExt := compact.NewUsageExtension(cfg, hooks, nil)
	testutil.InitPlugin(usageExt.Plugin(), hooks, nil)

	readinessDone := make(chan struct{})
	factsDone := make(chan struct{})

	hooks.Before("llm.api", 0, func(call *core.Call) error {
		req := call.Args[1].(llm.Request)
		prompt := req.Messages[1].Text()
		switch {
		case strings.Contains(prompt, "(readiness)"):
			defer close(readinessDone)
			call.SetResult(llm.Response{
				Message:  llm.Message{Role: "assistant", Content: "Readiness ok.\nUrteil: pass"},
				Provider: "anthropic-rev",
				Model:    "claude-custom-review",
				Usage:    llm.Usage{PromptTokens: 300, ReportedCostUSD: new(0.03)},
			})
		case strings.Contains(prompt, "(facts_risk)"):
			select {
			case <-readinessDone:
			case <-time.After(2 * time.Second):
				return errors.New("timeout waiting for readiness")
			}
			defer close(factsDone)
			call.SetResult(llm.Response{
				Message: llm.Message{Role: "assistant", Content: "Fakten ok.\nUrteil: pass"},
				Usage:   llm.Usage{PromptTokens: 200, ReportedCostUSD: new(0.02)},
			})
		case strings.Contains(prompt, "(comprehension)"):
			select {
			case <-factsDone:
			case <-time.After(2 * time.Second):
				return errors.New("timeout waiting for facts_risk")
			}
			call.SetResult(llm.Response{
				Message: llm.Message{Role: "assistant", Content: "Verstanden.\nUrteil: pass"},
				Usage:   llm.Usage{PromptTokens: 100, ReportedCostUSD: new(0.01)},
			})
		}
		return nil
	})

	var mu sync.Mutex
	var events []recordedReviewUsage
	hooks.After("review.usage", 10, func(call *core.Call) error {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, recordedReviewUsage{
			provider: call.Args[0].(string),
			model:    call.Args[1].(string),
			usage:    call.Args[2].(llm.Usage),
		})
		return nil
	})

	tracker := cascade.NewWriterTracker(cfg, nil)
	tracker.RecordCall("task-usage-e2e", "codex-rev", "gpt-6-sol", false)

	ext := &Extension{
		Config:   cfg,
		Hooks:    hooks,
		Client:   llm.NewClient(cfg, hooks, nil),
		Tracker:  tracker,
		RepoRoot: repo,
		TaskID:   "task-usage-e2e",
	}

	res, err := ext.runReviewPlanTool(context.Background(), map[string]any{
		"plan_path": "plan.md",
	})
	if err != nil {
		t.Fatalf("runReviewPlanTool failed: %v", err)
	}
	if res.OK == nil || !*res.OK {
		t.Fatalf("expected OK=true, got %+v", res)
	}

	var rep planReviewReport
	if err := json.Unmarshal([]byte(res.Text), &rep); err != nil {
		t.Fatalf("unmarshal report failed: %v", err)
	}
	if rep.Reviewer != "anthropic-rev" || len(rep.Results) != 3 {
		t.Fatalf("unexpected report: %+v", rep)
	}

	if len(events) != 3 {
		t.Fatalf("expected exactly 3 review.usage events without duplicates, got %d: %+v", len(events), events)
	}
	wantTokens := []int{100, 200, 300}
	for i, want := range wantTokens {
		if events[i].provider != "anthropic-rev" || events[i].model != "claude-custom-review" || events[i].usage.PromptTokens != want {
			t.Fatalf("event[%d] = %+v, want provider=anthropic-rev model=claude-custom-review promptTokens=%d", i, events[i], want)
		}
	}

	var costItem string
	for _, it := range statuslineExt.Items() {
		if it.Title == "cost" {
			costItem = it.Text
			break
		}
	}
	if !strings.Contains(costItem, "0,00 $/0,06 $") {
		t.Fatalf("expected UsageExtension review cost 0,00 $/0,06 $, got %q", costItem)
	}
}
