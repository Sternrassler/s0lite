package review

import (
	"context"
	"encoding/json"
	"github.com/Sternrassler/s0lite/internal/plugins/review/cascade"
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
	tracker := cascade.NewWriterTracker(cfg, nil)
	tracker.RecordCall("task-e2e", "codex-rev", "gpt-6-sol", false)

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

	var rep planReviewReport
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

func TestRunReviewPlanToolPartial429AndTimeoutFailover(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	repo := filepath.Join(tmp, "repo")
	t.Setenv("HOME", home)
	t.Setenv("S0LITE_HOME", filepath.Join(tmp, "s0lite"))
	t.Setenv("S0LITE_REVIEW_MODE", "assist")

	if err := os.MkdirAll(filepath.Join(repo, ".s0lite"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "plan.md"), []byte("# Plan\nSchritt 1: Umsetzung.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgJSON := `{
  "providers": {
    "kimi-rev": {"url": "https://example.invalid", "key": "k1", "api": "chat", "model": "kimi-k2"},
    "gemini-rev": {"url": "https://example.invalid", "key": "k2", "api": "chat", "model": "gemini-4-neon"}
  },
  "review": {
    "mode": "assist",
    "cascade": ["kimi-rev", "gemini-rev"]
  }
}`
	if err := os.WriteFile(filepath.Join(repo, ".s0lite", "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := core.SetTrust(repo, true); err != nil {
		t.Fatal(err)
	}

	newExt := func(mode string) *Extension {
		hooks := core.NewHookRegistry()
		registerStaticAuthReady(hooks, map[string]llm.AuthReadiness{
			"kimi-rev":   {Status: llm.AuthStatusAvailable, AuthContextHash: "h1"},
			"gemini-rev": {Status: llm.AuthStatusAvailable, AuthContextHash: "h2"},
		})
		cfg, err := core.NewConfigWithHooks(repo, "", hooks)
		if err != nil {
			t.Fatal(err)
		}
		var (
			mu        sync.Mutex
			kimiCalls int
		)
		hooks.Before("llm.api", 0, func(call *core.Call) error {
			req := call.Args[1].(llm.Request)
			switch req.Provider.Name {
			case "kimi-rev":
				mu.Lock()
				kimiCalls++
				callNo := kimiCalls
				mu.Unlock()
				if callNo == 1 {
					call.SetResult(llm.Response{
						Message: llm.Message{Role: "assistant", Content: "Geprüft.\nUrteil: pass"},
					})
					return nil
				}
				if mode == "partialTimeout" {
					return context.DeadlineExceeded
				}
				return &llm.HTTPError{
					StatusCode:    http.StatusTooManyRequests,
					Body:          `{"error":{"message":"You've reached your 5-hour usage limit.","type":"exceeded_current_quota_error"}}`,
					RetryAfter:    120 * time.Second,
					RawRetryAfter: 120 * time.Second,
				}
			case "gemini-rev":
				if mode == "fallbackFails" {
					return &llm.HTTPError{StatusCode: http.StatusServiceUnavailable, Body: "unavailable"}
				}
				call.SetResult(llm.Response{
					Message: llm.Message{Role: "assistant", Content: "Vollständig geprüft.\nUrteil: pass"},
				})
				return nil
			}
			return nil
		})
		now := time.Date(2026, 12, 25, 22, 0, 0, 0, time.UTC)
		ext := &Extension{
			Config:   cfg,
			Hooks:    hooks,
			Client:   llm.NewClient(cfg, hooks, nil),
			RepoRoot: repo,
			TaskID:   "plan-partial-task",
			Now:      func() time.Time { return now },
		}
		ext.Tracker = cascade.NewWriterTracker(cfg, nil)
		ext.Tracker.RecordCall("plan-partial-task", "codex", "gpt-6.2-sol", false)
		return ext
	}

	// Fall 1: 1 Linse pass + 1 Linse 429 -> Failover auf gemini-rev + 120s-Cooldown auf kimi-rev.
	ext1 := newExt("partial429")
	res1, err := ext1.runReviewPlanTool(context.Background(), map[string]any{
		"plan_path": "plan.md",
		"lenses":    []any{"comprehension", "readiness"},
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if res1.OK == nil || !*res1.OK {
		t.Fatalf("erwartete OK=true nach Failover auf zweiten Reviewer, bekam: %+v", res1)
	}
	var rep1 planReviewReport
	if err := json.Unmarshal([]byte(res1.Text), &rep1); err != nil {
		t.Fatalf("unmarshal rep1: %v", err)
	}
	if rep1.Reviewer != "gemini-rev" || rep1.Verdict != PlanVerdictPass || rep1.HasErrors {
		t.Fatalf("erwartete vollständigen Pass von gemini-rev, bekam %+v", rep1)
	}
	if until, cooled := ext1.checkRateLimitCooldown("kimi-rev", ext1.Now()); !cooled || !until.Equal(ext1.Now().Add(120*time.Second)) {
		t.Fatalf("erwartete 120s-Cooldown aus Retry-After auf kimi-rev, bekam cooled=%v until=%v", cooled, until)
	}

	// Fall 2: 1 Linse pass + 1 Linse DeadlineExceeded -> Failover auf gemini-rev.
	ext2 := newExt("partialTimeout")
	res2, err := ext2.runReviewPlanTool(context.Background(), map[string]any{
		"plan_path": "plan.md",
		"lenses":    []any{"comprehension", "readiness"},
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if res2.OK == nil || !*res2.OK {
		t.Fatalf("erwartete OK=true nach Timeout-Failover, bekam: %+v", res2)
	}
	var rep2 planReviewReport
	if err := json.Unmarshal([]byte(res2.Text), &rep2); err != nil {
		t.Fatalf("unmarshal rep2: %v", err)
	}
	if rep2.Reviewer != "gemini-rev" || rep2.Verdict != PlanVerdictPass {
		t.Fatalf("erwartete Pass von gemini-rev nach Timeout-Failover, bekam %+v", rep2)
	}

	// Fall 3: Partial 429 bei erstem Kandidaten + Totalausfall beim zweiten -> bestPartial mit OK=false bleibt erhalten.
	ext3 := newExt("fallbackFails")
	res3, err := ext3.runReviewPlanTool(context.Background(), map[string]any{
		"plan_path": "plan.md",
		"lenses":    []any{"comprehension", "readiness"},
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if res3.OK == nil || *res3.OK {
		t.Fatalf("erwartete OK=false bei Partial-Fallback, bekam: %+v", res3)
	}
	var rep3 planReviewReport
	if err := json.Unmarshal([]byte(res3.Text), &rep3); err != nil {
		t.Fatalf("unmarshal rep3: %v", err)
	}
	if rep3.Reviewer != "kimi-rev" || !rep3.HasErrors || rep3.Verdict != PlanVerdictOpen {
		t.Fatalf("erwartete bestPartial von kimi-rev mit HasErrors=true/Verdict=open, bekam %+v", rep3)
	}
}
