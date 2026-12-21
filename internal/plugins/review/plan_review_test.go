package review

import (
	"context"
	"errors"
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
