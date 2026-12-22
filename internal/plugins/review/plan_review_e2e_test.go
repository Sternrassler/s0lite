package review

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

func TestRunReviewPlanToolCrossVendorAnd429Fallback(t *testing.T) {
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
    "anthropic-rev": {"url": "https://example.invalid", "key": "k2", "api": "chat", "model": "claude-sonnet-4"},
    "kimi-rev": {"url": "https://example.invalid", "key": "k3", "api": "chat", "model": "kimi-k2"}
  },
  "review": {
    "mode": "assist",
    "cascade": ["codex-rev", "anthropic-rev", "kimi-rev"]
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
		"kimi-rev":      {Status: llm.AuthStatusAvailable, AuthContextHash: "h3"},
	})
	cfg, err := core.NewConfigWithHooks(repo, "", hooks)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var called []string
	hooks.Before("llm.api", 0, func(call *core.Call) error {
		req := call.Args[1].(llm.Request)
		mu.Lock()
		called = append(called, req.Provider.Name+"/"+req.Model)
		mu.Unlock()
		if req.Provider.Name == "anthropic-rev" {
			return &llm.HTTPError{StatusCode: http.StatusTooManyRequests, Body: `{"resets_in_seconds":60}`}
		}
		call.SetResult(llm.Response{
			Message: llm.Message{Role: "assistant", Content: "Geprüft.\nUrteil: pass"},
		})
		return nil
	})

	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	tracker := NewWriterTracker(cfg, nil)
	tracker.recordCall("task-e2e", "codex-rev", "gpt-6-sol", false)

	ext := &Extension{
		Config:   cfg,
		Hooks:    hooks,
		Client:   llm.NewClient(cfg, hooks, nil),
		Tracker:  tracker,
		RepoRoot: repo,
		TaskID:   "task-e2e",
		Now:      func() time.Time { return now },
	}

	res, err := ext.runReviewPlanTool(context.Background(), map[string]any{
		"plan_path": "plan.md",
		"lenses":    []any{"readiness"},
	})
	if err != nil {
		t.Fatalf("runReviewPlanTool failed: %v", err)
	}
	if res.OK == nil || !*res.OK {
		t.Fatalf("expected OK=true, got %+v", res)
	}

	var rep PlanReviewReport
	if err := json.Unmarshal([]byte(res.Text), &rep); err != nil {
		t.Fatalf("unmarshal report failed: %v (text=%q)", err, res.Text)
	}
	if rep.Reviewer != "kimi-rev" || rep.Verdict != PlanVerdictPass {
		t.Fatalf("expected fallback reviewer kimi-rev with verdict=pass, got %+v", rep)
	}
	if _, cooled := ext.checkRateLimitCooldown("anthropic-rev", now); !cooled {
		t.Fatal("expected anthropic-rev to be placed in rate-limit cooldown after 429")
	}
	for _, c := range called {
		if c == "codex-rev/gpt-6-sol" {
			t.Fatalf("writer vendor candidate codex/gpt-6-sol must not be called; called=%v", called)
		}
	}

	// Invalid TaskID must fail closed before calling any LLM.
	called = nil
	ext.TaskID = "../invalid"
	resBad, err := ext.runReviewPlanTool(context.Background(), map[string]any{
		"plan_path": "plan.md",
		"lenses":    []any{"readiness"},
	})
	if err != nil {
		t.Fatalf("unexpected error return: %v", err)
	}
	if resBad.OK == nil || *resBad.OK {
		t.Fatalf("expected OK=false on invalid taskID, got %+v", resBad)
	}
	if len(called) != 0 {
		t.Fatalf("expected no LLM call on invalid taskID, got %v", called)
	}
}
