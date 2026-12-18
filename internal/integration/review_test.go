package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/plugins/review"
	"github.com/Sternrassler/s0lite/internal/terminal"
	"github.com/Sternrassler/s0lite/internal/tools"
)

type reviewE2EHarness struct {
	home       string
	userHome   string
	repoDir    string
	cfgPath    string
	hooks      *core.HookRegistry
	cmds       *core.CommandRegistry
	plugins    *core.PluginRegistry
	cfg        *core.Config
	ui         *core.UI
	stdout     *bytes.Buffer
	stderr     *bytes.Buffer
	store      *chat.Store
	kernel     *core.Kernel
	client     *llm.Client
	mgr        *terminal.Manager
	toolsReg   *tools.Registry
	ag         *agent.Agent
	statusExt  *extensions.StatuslineExtension
	inputExt   *extensions.InputExtension
	pluginsExt *extensions.PluginsExtension
	reviewExt  *review.Extension
}

func reviewFloatPtr(v float64) *float64 {
	return &v
}

func reviewBoolPtr(v bool) *bool {
	return &v
}

func runReviewGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	baseArgs := append([]string{
		"-c", "user.name=Review Tester",
		"-c", "user.email=review-test@example.com",
		"-c", "commit.gpgsign=false",
	}, args...)
	cmd := exec.Command("git", baseArgs...)
	cmd.Dir = dir
	cmd.Env = review.GitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s fehlgeschlagen: %v\n%s", strings.Join(args, " "), dir, err, string(out))
	}
	return string(out)
}

func writeReviewFile(t *testing.T, path string, data []byte, perm os.FileMode) {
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

func setupReviewTempGitRepo(t *testing.T) string {
	t.Helper()
	repoDir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("MkdirAll repo: %v", err)
	}
	runReviewGit(t, repoDir, "init")
	writeReviewFile(t, filepath.Join(repoDir, "README.md"), []byte("# Demo\n"), 0o644)
	writeReviewFile(t, filepath.Join(repoDir, "pkg", "app.go"), []byte("package pkg\n\nfunc Value() int {\n\treturn 1\n}\n"), 0o644)
	runReviewGit(t, repoDir, "add", ".")
	runReviewGit(t, repoDir, "commit", "-m", "initial")
	return repoDir
}

func writeReviewSSEText(w http.ResponseWriter, content string) {
	w.Header().Set("Content-Type", "text/event-stream")
	chunk := map[string]any{
		"choices": []map[string]any{
			{
				"delta":         map[string]any{"content": content},
				"finish_reason": "stop",
			},
		},
		"usage": map[string]any{
			"prompt_tokens":     16,
			"completion_tokens": 12,
			"total_tokens":      28,
		},
	}
	raw, _ := json.Marshal(chunk)
	_, _ = io.WriteString(w, "data: "+string(raw)+"\n\ndata: [DONE]\n\n")
}

func writeReviewSSEToolCalls(w http.ResponseWriter, calls ...llm.ToolCall) {
	w.Header().Set("Content-Type", "text/event-stream")
	wireCalls := make([]map[string]any, len(calls))
	for i, c := range calls {
		wireCalls[i] = map[string]any{
			"index": i,
			"id":    c.ID,
			"type":  "function",
			"function": map[string]any{
				"name":      c.Function.Name,
				"arguments": c.Function.Arguments,
			},
		}
	}
	chunk := map[string]any{
		"choices": []map[string]any{
			{
				"delta":         map[string]any{"tool_calls": wireCalls},
				"finish_reason": "tool_calls",
			},
		},
	}
	raw, _ := json.Marshal(chunk)
	_, _ = io.WriteString(w, "data: "+string(raw)+"\n\ndata: [DONE]\n\n")
}

func registerReviewStaticAuthReady(hooks *core.HookRegistry, statuses map[string]llm.AuthReadiness) {
	hooks.Before("llm.auth_ready", 0, func(call *core.Call) error {
		if call == nil || len(call.Args) == 0 {
			return nil
		}
		prov, ok := call.Args[0].(llm.Provider)
		if !ok {
			return nil
		}
		ar, exists := statuses[prov.Name]
		if !exists {
			return nil
		}
		if len(call.Args) > 1 {
			if handled, ok := call.Args[1].(*bool); ok && handled != nil {
				*handled = true
			}
		}
		if len(call.Args) > 2 {
			if out, ok := call.Args[2].(*llm.AuthReadiness); ok && out != nil {
				*out = ar
			}
		}
		call.SetResult(ar)
		return nil
	})
}

func invokeReviewTool(t *testing.T, reg *tools.Registry, name string, args map[string]any) tools.Result {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("Marshal tool args für %s: %v", name, err)
	}
	return reg.Run(context.Background(), llm.ToolCall{
		ID:   "tc_" + name,
		Type: "function",
		Function: llm.ToolCallFunction{
			Name:      name,
			Arguments: string(raw),
		},
	})
}

func newReviewE2EHarness(t *testing.T, initialCfg map[string]any, httpClient *http.Client, withRealTerminal bool) *reviewE2EHarness {
	t.Helper()

	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	userHome := filepath.Join(base, "user")
	if err := os.MkdirAll(userHome, 0o755); err != nil {
		t.Fatal(err)
	}
	repoDir := setupReviewTempGitRepo(t)

	t.Setenv("HOME", userHome)
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")
	t.Setenv(review.EnvReviewMode, "")

	globalRoot := core.Personal("/")
	if err := os.MkdirAll(globalRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(globalRoot, "config.json")
	if initialCfg != nil {
		raw, err := json.MarshalIndent(initialCfg, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	llm.Presets.RegisterHooks(hooks)

	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	ui.IsStdinTTY = func() bool { return false }
	ui.Hooks = hooks

	cfg, err := core.NewConfigWithHooks(repoDir, "", hooks)
	if err != nil {
		t.Fatal(err)
	}

	store := chat.NewStore(cfg, hooks, cmds, ui)
	kernel := core.NewKernel(cfg, hooks, cmds, plugins, ui)
	client := llm.NewClient(cfg, hooks, httpClient)
	toolsReg := tools.NewRegistry(hooks)
	mgr := terminal.NewManager(hooks, ui)
	mgr.SetDir(repoDir)
	if withRealTerminal {
		toolsReg.Register(tools.Tool{
			Name:        "terminal",
			Description: "persistent bash per session",
			Run: func(ctx context.Context, args map[string]any) (tools.Result, error) {
				res := mgr.Call(ctx, args)
				return tools.Result{Text: res.Output, OK: res.OK}, nil
			},
		})
	}

	ag := agent.NewAgent(store, client, toolsReg, hooks, cmds, cfg)
	statusExt := extensions.NewStatuslineExtension(cfg, hooks, ui)
	inputExt := extensions.NewInputExtension(cfg, hooks, cmds, kernel, store, ui)
	pluginsExt := extensions.NewPluginsExtension(cfg, hooks, cmds, plugins, kernel, ag, ui, nil)
	reviewExt := review.NewExtension(cfg, hooks, kernel, store, ag, client, toolsReg, inputExt, ui)
	if withRealTerminal {
		reviewExt.TerminalCwdFunc = mgr.SessionCwd
		reviewExt.TerminalBusyFunc = func() bool { return mgr.RunningCount() > 0 }
	}

	hooks.After("kernel.configure", -50, func(_ *core.Call) error {
		if kernel.Config != nil {
			client.Config = kernel.Config
			store.Config = kernel.Config
			ag.Config = kernel.Config
			statusExt.Config = kernel.Config
			inputExt.Config = kernel.Config
			pluginsExt.Config = kernel.Config
			reviewExt.Config = kernel.Config
			reviewExt.Sync()
			mgr.SetDir(kernel.Config.Cwd)
		}
		return nil
	})

	if withRealTerminal {
		plugins.RegisterBundled(terminal.Plugin(mgr, ui))
	}
	plugins.RegisterBundled(statusExt.Plugin())
	plugins.RegisterBundled(inputExt.Plugin())
	plugins.RegisterBundled(pluginsExt.Plugin())
	plugins.RegisterBundled(store.Plugin())
	plugins.RegisterBundled(ag.Plugin())
	plugins.RegisterBundled(reviewExt.Plugin())

	if err := kernel.Configure(nil); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		store.End()
		mgr.CloseAll()
	})

	return &reviewE2EHarness{
		home:       home,
		userHome:   userHome,
		repoDir:    repoDir,
		cfgPath:    cfgPath,
		hooks:      hooks,
		cmds:       cmds,
		plugins:    plugins,
		cfg:        kernel.Config,
		ui:         ui,
		stdout:     &stdout,
		stderr:     &stderr,
		store:      store,
		kernel:     kernel,
		client:     client,
		mgr:        mgr,
		toolsReg:   toolsReg,
		ag:         ag,
		statusExt:  statusExt,
		inputExt:   inputExt,
		pluginsExt: pluginsExt,
		reviewExt:  reviewExt,
	}
}

// AK1: 429-Fallback & RateLimitEvidence.
func TestReview429FallbackAndRateLimitEvidence(t *testing.T) {
	var primaryHits atomic.Int32
	var primaryOK atomic.Bool
	srvPrimary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		_, _ = io.ReadAll(r.Body)
		if !primaryOK.Load() {
			w.Header().Set("Retry-After", "60")
			http.Error(w, `{"error":{"message":"rate limit exceeded"}}`, http.StatusTooManyRequests)
			return
		}
		writeReviewSSEText(w, `{"verdict":"erfuellt","summary":"Primär wieder frei","findings":[],"gaps":[]}`)
	}))
	defer srvPrimary.Close()

	var secondaryHits atomic.Int32
	srvSecondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondaryHits.Add(1)
		_, _ = io.ReadAll(r.Body)
		writeReviewSSEText(w, `{"verdict":"erfuellt","summary":"Zweitkandidat OK","findings":[],"gaps":[]}`)
	}))
	defer srvSecondary.Close()

	repoDir := setupReviewTempGitRepo(t)
	baseSHA, err := review.ResolveCommitSHA(context.Background(), repoDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	writeReviewFile(t, filepath.Join(repoDir, "pkg", "app.go"), []byte("package pkg\n\nfunc Value() int {\n\treturn 2\n}\n"), 0o644)
	runReviewGit(t, repoDir, "add", "pkg/app.go")
	runReviewGit(t, repoDir, "commit", "-m", "update app")
	headSHA, err := review.ResolveCommitSHA(context.Background(), repoDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	cov, err := review.CollectCommitCoverage(context.Background(), repoDir, baseSHA, headSHA)
	if err != nil {
		t.Fatal(err)
	}

	hooks := core.NewHookRegistry()
	coreCfg, err := core.NewConfigWithHooks(repoDir, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	client := llm.NewClient(coreCfg, hooks, srvPrimary.Client())
	primaryProv := llm.Provider{Name: "anthropic-primary", URL: srvPrimary.URL, HasKey: true, API: "chat"}
	secondaryProv := llm.Provider{Name: "google-secondary", URL: srvSecondary.URL, HasKey: true, API: "chat"}

	// 1. CompleteIsolated bricht bei HTTP 429 nach exakt 1 Request ohne Retry ab (auch bei MaxRetries=3).
	_, isoErr := client.CompleteIsolated(context.Background(), llm.Request{
		Provider:   primaryProv,
		Model:      "claude-sonnet-4",
		Messages:   []llm.Message{{Role: "user", Content: "review"}},
		MaxRetries: 3,
	})
	var httpErr *llm.HTTPError
	if !errors.As(isoErr, &httpErr) || httpErr.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("CompleteIsolated erwartete HTTPError 429, bekam: %v", isoErr)
	}
	if primaryHits.Load() != 1 {
		t.Fatalf("CompleteIsolated darf bei 429 keinen Retry ausführen (hits=%d, erwartet 1)", primaryHits.Load())
	}

	// 2. CascadeSelector.SelectAndRun mit NativeTransport schaltet nach 429 auf unabhängigen Zweitkandidaten um.
	primaryHits.Store(0)
	secondaryHits.Store(0)

	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	cfg := review.DefaultConfig()
	cfg.RateLimitMaxAgeSeconds = 120
	registerReviewStaticAuthReady(hooks, map[string]llm.AuthReadiness{
		"anthropic-primary": {
			Status:          llm.AuthStatusAvailable,
			Mode:            llm.AuthModeAPIKey,
			AuthContextHash: "hash-primary",
		},
		"google-secondary": {
			Status:          llm.AuthStatusAvailable,
			Mode:            llm.AuthModeAPIKey,
			AuthContextHash: "hash-secondary",
		},
	})

	candidates := []review.CascadeCandidate{
		{Name: "anthropic-primary", Provider: primaryProv, Model: "claude-sonnet-4"},
		{Name: "google-secondary", Provider: secondaryProv, Model: "gemini-2.5-pro"},
	}
	transport := review.NewNativeTransport(client)
	sel := &review.CascadeSelector{
		Config:     cfg,
		CoreConfig: coreCfg,
		Client:     client,
		Hooks:      hooks,
		Now:        func() time.Time { return now },
		Invoke: func(candCtx context.Context, cand review.CascadeCandidate) (review.CascadeInvokeResult, error) {
			revRes, runErr := transport.RunReview(candCtx, review.ReviewerRequest{
				Config:         cfg,
				ReviewerID:     cand.Name,
				Candidate:      cand,
				Stage:          review.Stage2,
				Trigger:        review.TriggerStage2,
				Round:          1,
				TaskID:         "task-ak1",
				RepoID:         "repo-ak1",
				RepoRoot:       repoDir,
				SnapshotMode:   review.SnapshotModeCommit,
				CommitCoverage: cov,
			})
			if runErr != nil {
				return review.CascadeInvokeResult{}, runErr
			}
			return review.CascadeInvokeResult{
				Verdict: revRes.Verdict,
				Payload: revRes,
			}, nil
		},
	}

	res, err := sel.SelectAndRun(context.Background(), review.CascadeRequest{
		Stage:         review.Stage2,
		WriterVendors: []string{review.VendorOpenAI},
		Candidates:    candidates,
	})
	if err != nil {
		t.Fatalf("SelectAndRun fehlgeschlagen: %v", err)
	}
	if primaryHits.Load() != 1 || secondaryHits.Load() != 1 {
		t.Fatalf("erwartete primaryHits=1 und secondaryHits=1, bekam primary=%d secondary=%d", primaryHits.Load(), secondaryHits.Load())
	}
	if res.Selected == nil || res.Selected.Candidate != "google-secondary" || res.Selected.Outcome != review.CandidateSucceeded {
		t.Fatalf("erwartete Auswahl google-secondary (CandidateSucceeded), bekam %+v", res.Selected)
	}
	if len(res.CandidatesTried) != 2 || res.CandidatesTried[0].Outcome != review.CandidateLimit {
		t.Fatalf("erwartete Primärkandidat mit Outcome limit, bekam %+v", res.CandidatesTried)
	}

	// 3. Frische RateLimitEvidence (RemainingPct <= 0) blockiert erneutes Anlaufen bis ResetAt oder MaxAgeSeconds.
	primaryEndpoint := review.EffectiveCandidateEndpoint(primaryProv, "claude-sonnet-4")
	evWithReset := &llm.RateLimitEvidence{
		ObservedAt:      now.Add(-10 * time.Second),
		MaxAgeSeconds:   120,
		Source:          "http_429",
		Endpoint:        primaryEndpoint,
		AuthContextHash: "hash-primary",
		Model:           "claude-sonnet-4",
		ResetAt:         now.Add(60 * time.Second),
		RemainingPct:    reviewFloatPtr(0),
	}
	target := review.RateLimitTarget{
		Endpoint:        primaryEndpoint,
		AuthContextHash: "hash-primary",
		Model:           "claude-sonnet-4",
	}
	assActive := review.EvaluateRateLimitEvidence(evWithReset, target, now, cfg.RateLimitMaxAgeSeconds)
	if assActive.Status != review.RateLimitStatusLimit || !assActive.Excluded {
		t.Fatalf("frische RateLimitEvidence muss limit/excluded liefern, bekam %+v", assActive)
	}

	primaryHits.Store(0)
	secondaryHits.Store(0)
	resBlocked, err := sel.SelectAndRun(context.Background(), review.CascadeRequest{
		Stage:              review.Stage2,
		WriterVendors:      []string{review.VendorOpenAI},
		Candidates:         candidates,
		RateLimitEvidences: []*llm.RateLimitEvidence{evWithReset},
	})
	if err != nil {
		t.Fatalf("SelectAndRun mit RateLimitEvidence fehlgeschlagen: %v", err)
	}
	if primaryHits.Load() != 0 {
		t.Fatalf("frische RateLimitEvidence hätte HTTP-Aufruf auf Primärkandidat verhindern müssen (hits=%d)", primaryHits.Load())
	}
	if resBlocked.Selected == nil || resBlocked.Selected.Candidate != "google-secondary" {
		t.Fatalf("erwartete Zweitkandidat bei aktiver RateLimitEvidence, bekam %+v", resBlocked.Selected)
	}
	if resBlocked.CandidatesTried[0].Outcome != review.CandidateLimit || resBlocked.CandidatesTried[0].RateLimitStatus != review.RateLimitStatusLimit {
		t.Fatalf("Primärkandidat musste über RateLimitEvidence als limit ausgeschlossen werden: %+v", resBlocked.CandidatesTried[0])
	}

	// ResetAt erreicht -> EvaluateRateLimitEvidence gibt frei, Primärkandidat läuft wieder an.
	primaryOK.Store(true)
	atReset := now.Add(60 * time.Second)
	assReset := review.EvaluateRateLimitEvidence(evWithReset, target, atReset, cfg.RateLimitMaxAgeSeconds)
	if assReset.Status != review.RateLimitStatusUnknown || assReset.Excluded {
		t.Fatalf("nach Erreichen von ResetAt muss Evidenz unknown/nicht-excluded sein, bekam %+v", assReset)
	}
	sel.Now = func() time.Time { return atReset }
	primaryHits.Store(0)
	secondaryHits.Store(0)
	resAfterReset, err := sel.SelectAndRun(context.Background(), review.CascadeRequest{
		Stage:              review.Stage2,
		WriterVendors:      []string{review.VendorOpenAI},
		Candidates:         candidates,
		RateLimitEvidences: []*llm.RateLimitEvidence{evWithReset},
	})
	if err != nil {
		t.Fatalf("SelectAndRun nach ResetAt fehlgeschlagen: %v", err)
	}
	if primaryHits.Load() != 1 || secondaryHits.Load() != 0 || resAfterReset.Selected == nil || resAfterReset.Selected.Candidate != "anthropic-primary" {
		t.Fatalf("nach ResetAt muss Primärkandidat wieder gewinnen: selected=%+v primary=%d secondary=%d", resAfterReset.Selected, primaryHits.Load(), secondaryHits.Load())
	}

	// MaxAgeSeconds abgelaufen (ohne ResetAt) -> Evidenz verfällt und Primärkandidat läuft wieder an.
	evAgeOnly := &llm.RateLimitEvidence{
		ObservedAt:      now,
		MaxAgeSeconds:   120,
		Source:          "http_429",
		Endpoint:        primaryEndpoint,
		AuthContextHash: "hash-primary",
		Model:           "claude-sonnet-4",
		RemainingPct:    reviewFloatPtr(0),
	}
	if assStillFresh := review.EvaluateRateLimitEvidence(evAgeOnly, target, now.Add(120*time.Second), cfg.RateLimitMaxAgeSeconds); assStillFresh.Status != review.RateLimitStatusLimit || !assStillFresh.Excluded {
		t.Fatalf("exakt bei MaxAgeSeconds=120s muss Evidenz noch blockieren, bekam %+v", assStillFresh)
	}
	expiredAt := now.Add(121 * time.Second)
	if assExpired := review.EvaluateRateLimitEvidence(evAgeOnly, target, expiredAt, cfg.RateLimitMaxAgeSeconds); assExpired.Status != review.RateLimitStatusUnknown || assExpired.Excluded {
		t.Fatalf("nach Ablauf von MaxAgeSeconds muss Evidenz verfallen, bekam %+v", assExpired)
	}
	sel.Now = func() time.Time { return expiredAt }
	primaryHits.Store(0)
	resAfterAge, err := sel.SelectAndRun(context.Background(), review.CascadeRequest{
		Stage:              review.Stage2,
		WriterVendors:      []string{review.VendorOpenAI},
		Candidates:         candidates,
		RateLimitEvidences: []*llm.RateLimitEvidence{evAgeOnly},
	})
	if err != nil {
		t.Fatalf("SelectAndRun nach MaxAgeSeconds fehlgeschlagen: %v", err)
	}
	if primaryHits.Load() != 1 || resAfterAge.Selected == nil || resAfterAge.Selected.Candidate != "anthropic-primary" {
		t.Fatalf("nach Ablauf von MaxAgeSeconds muss Primärkandidat wieder anlaufen: selected=%+v primary=%d", resAfterAge.Selected, primaryHits.Load())
	}
}

// AK2: Vendor-Trennung & Aggregator-Auflösung.
func TestReviewVendorSeparationAndAggregatorResolution(t *testing.T) {
	var writerHits, anthHits, orHits, googleHits atomic.Int32

	srvWriter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writerHits.Add(1)
		_, _ = io.ReadAll(r.Body)
		writeReviewSSEText(w, "Implementierung abgeschlossen.")
	}))
	defer srvWriter.Close()

	srvAnth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		anthHits.Add(1)
		_, _ = io.ReadAll(r.Body)
		writeReviewSSEText(w, `{"verdict":"erfuellt","summary":"darf nicht gewählt werden","findings":[],"gaps":[]}`)
	}))
	defer srvAnth.Close()

	srvOpenRouter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		orHits.Add(1)
		_, _ = io.ReadAll(r.Body)
		writeReviewSSEText(w, `{"verdict":"erfuellt","summary":"darf nicht gewählt werden","findings":[],"gaps":[]}`)
	}))
	defer srvOpenRouter.Close()

	srvGoogle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		googleHits.Add(1)
		_, _ = io.ReadAll(r.Body)
		writeReviewSSEText(w, `{"verdict":"erfuellt","summary":"Unabhängiger Google-Reviewer OK","findings":[],"gaps":[]}`)
	}))
	defer srvGoogle.Close()

	h := newReviewE2EHarness(t, map[string]any{
		"provider": "openai",
		"model":    "claude-sonnet-4",
		"providers": map[string]any{
			"openai": map[string]any{
				"url":   srvWriter.URL,
				"key":   "sk-proj-writer-mock-123456",
				"api":   "chat",
				"model": "claude-sonnet-4",
			},
			"anthropic-rev": map[string]any{
				"url":   srvAnth.URL,
				"key":   "sk-ant-mock-1234567890",
				"api":   "chat",
				"model": "claude-opus-4",
			},
			"openrouter": map[string]any{
				"url": srvOpenRouter.URL,
				"key": "sk-or-mock-1234567890",
				"api": "chat",
			},
			"google-rev": map[string]any{
				"url":   srvGoogle.URL,
				"key":   "AIzaSyMockGoogleKey123456",
				"api":   "chat",
				"model": "gemini-2.5-pro",
			},
		},
		"review": map[string]any{
			"mode":    "assist",
			"cascade": []string{"anthropic-rev", "or-claude", "google-rev"},
			"models": map[string]any{
				"or-claude": map[string]any{
					"provider": "openrouter",
					"model":    "anthropic/claude-sonnet-4",
				},
			},
			"vendors": map[string]any{
				// Aggregator-Schutz: dieser Override darf bei openrouter nicht greifen.
				"openrouter": "google",
			},
		},
	}, srvWriter.Client(), false)

	// Nicht-isolierter Writer-Call über Provider "openai" mit Modell "claude-sonnet-4".
	_, err := h.client.Complete(context.Background(), llm.Request{
		Provider: llm.Provider{Name: "openai", URL: srvWriter.URL, HasKey: true, API: "chat"},
		Model:    "claude-sonnet-4",
		Messages: []llm.Message{{Role: "user", Content: "Schreibe Funktion"}},
	})
	if err != nil {
		t.Fatalf("Writer Complete fehlgeschlagen: %v", err)
	}
	if writerHits.Load() != 1 {
		t.Fatalf("erwartete 1 Writer-HTTP-Call, bekam %d", writerHits.Load())
	}

	taskID := h.store.ID()
	snap := h.reviewExt.Tracker.Snapshot(taskID)
	if !slices.Equal(snap.WriterVendors, []string{review.VendorAnthropic}) {
		t.Fatalf("WriterTracker erwartete effektiven Vendor [anthropic] (Modell-ID vor Provider-Default), bekam %v", snap.WriterVendors)
	}

	// Isolierter Call darf WriterTracker nicht verunreinigen.
	_, err = h.client.CompleteIsolated(context.Background(), llm.Request{
		Provider: llm.Provider{Name: "google-rev", URL: srvGoogle.URL, HasKey: true, API: "chat"},
		Model:    "gemini-2.5-pro",
		Messages: []llm.Message{{Role: "user", Content: "isolated"}},
	})
	if err != nil {
		t.Fatalf("CompleteIsolated fehlgeschlagen: %v", err)
	}
	googleHits.Store(0)
	if snapAfterIso := h.reviewExt.Tracker.Snapshot(taskID); !slices.Equal(snapAfterIso.WriterVendors, []string{review.VendorAnthropic}) {
		t.Fatalf("isolierter Call darf WriterVendors nicht verändern: %v", snapAfterIso.WriterVendors)
	}

	baseSHA, err := review.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	writeReviewFile(t, filepath.Join(h.repoDir, "pkg", "app.go"), []byte("package pkg\n\nfunc Value() int {\n\treturn 42\n}\n"), 0o644)
	runReviewGit(t, h.repoDir, "add", "pkg/app.go")
	runReviewGit(t, h.repoDir, "commit", "-m", "feat: return 42")
	headSHA, err := review.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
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
		t.Fatalf("RunReport JSON ungültig: %v (%s)", err, runRes.Text)
	}

	if anthHits.Load() != 0 || orHits.Load() != 0 {
		t.Fatalf("nicht-unabhängige Kandidaten dürfen keinen HTTP-Call erhalten (anth=%d, openrouter=%d)", anthHits.Load(), orHits.Load())
	}
	if googleHits.Load() != 1 {
		t.Fatalf("erwartete genau 1 Aufruf auf unabhängigen google-rev, bekam %d", googleHits.Load())
	}
	if runRep.Verdict != review.VerdictErfuellt {
		t.Fatalf("erwartete Verdict erfuellt, bekam %q", runRep.Verdict)
	}
	if len(runRep.CandidatesTried) != 3 {
		t.Fatalf("erwartete 3 geprüfte Kandidaten, bekam %d: %+v", len(runRep.CandidatesTried), runRep.CandidatesTried)
	}
	if runRep.CandidatesTried[0].Outcome != review.CandidateNotIndependent || runRep.CandidatesTried[0].Vendor != review.VendorAnthropic {
		t.Fatalf("Kandidat 0 (anthropic-rev) musste als CandidateNotIndependent/anthropic ausscheiden: %+v", runRep.CandidatesTried[0])
	}
	if runRep.CandidatesTried[1].Outcome != review.CandidateNotIndependent || runRep.CandidatesTried[1].Vendor != review.VendorAnthropic {
		t.Fatalf("Kandidat 1 (openrouter + anthropic/claude-sonnet-4) musste als CandidateNotIndependent/anthropic ausscheiden: %+v", runRep.CandidatesTried[1])
	}
	if runRep.CandidatesTried[2].Outcome != review.CandidateSucceeded || runRep.CandidatesTried[2].Vendor != review.VendorGoogle {
		t.Fatalf("Kandidat 2 (google-rev) musste als CandidateSucceeded/google gewinnen: %+v", runRep.CandidatesTried[2])
	}
}

// AK3: Symlink-/.s0lite-Blockade & allowedReads[].
func TestReviewSymlinkDotS0liteAndAllowedReads(t *testing.T) {
	t.Run("commit-mode-tools-diff-and-transport", func(t *testing.T) {
		repoDir := setupReviewTempGitRepo(t)
		baseSHA, err := review.ResolveCommitSHA(context.Background(), repoDir, "HEAD")
		if err != nil {
			t.Fatal(err)
		}

		writeReviewFile(t, filepath.Join(repoDir, "allowed.go"), []byte("package main\n// ALLOWED_MARKER\n"), 0o644)
		writeReviewFile(t, filepath.Join(repoDir, "unallowed.go"), []byte("package main\n// UNALLOWED_SECRET_MARKER\n"), 0o644)
		writeReviewFile(t, filepath.Join(repoDir, ".s0lite", "secret.json"), []byte(`{"marker":"TOP_SECRET_S0LITE_MARKER"}`), 0o644)
		writeReviewFile(t, filepath.Join(repoDir, "sub", ".s0lite", "nested.json"), []byte(`{"marker":"NESTED_S0LITE_MARKER"}`), 0o644)
		if err := os.Symlink("unallowed.go", filepath.Join(repoDir, "link.txt")); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
		runReviewGit(t, repoDir, "add", "-A")
		runReviewGit(t, repoDir, "commit", "-m", "commit with symlink and .s0lite")
		headSHA, err := review.ResolveCommitSHA(context.Background(), repoDir, "HEAD")
		if err != nil {
			t.Fatal(err)
		}

		cov, err := review.CollectCommitCoverage(context.Background(), repoDir, baseSHA, headSHA)
		if err != nil {
			t.Fatalf("CollectCommitCoverage: %v", err)
		}

		cfg := review.DefaultConfig()
		policy, err := review.NewReadPolicy(cfg, cov.Manifest, []string{"allowed.go"})
		if err != nil {
			t.Fatalf("NewReadPolicy: %v", err)
		}

		exec, err := review.NewReviewToolExecutor(review.ReviewToolExecutorConfig{
			Config:       cfg,
			Policy:       policy,
			SnapshotMode: review.SnapshotModeCommit,
			RepoDir:      repoDir,
			BaseSHA:      baseSHA,
			HeadSHA:      headSHA,
		})
		if err != nil {
			t.Fatalf("NewReviewToolExecutor: %v", err)
		}

		// Erlaubte Datei lesbar.
		outAllowed, err := exec.Execute(context.Background(), review.ToolReviewReadFile, `{"path":"allowed.go","ref":"head"}`)
		if err != nil || !strings.Contains(outAllowed, "ALLOWED_MARKER") {
			t.Fatalf("allowed.go hätte lesbar sein müssen: out=%q err=%v", outAllowed, err)
		}

		// Symlink (Git-Mode 120000), .git/**, .s0lite/**, Path-Traversal und unallowed.go blockiert.
		blockedPaths := []string{
			"link.txt",
			".git/config",
			".s0lite/secret.json",
			"sub/.s0lite/nested.json",
			"../outside.txt",
			"sub/../../escape.txt",
			"unallowed.go",
		}
		for _, bp := range blockedPaths {
			argsJSON, _ := json.Marshal(map[string]any{"path": bp, "ref": "head"})
			gotOut, gotErr := exec.Execute(context.Background(), review.ToolReviewReadFile, string(argsJSON))
			if !errors.Is(gotErr, review.ErrPathNotAllowed) {
				t.Fatalf("review_read_file(%q) hätte ErrPathNotAllowed liefern müssen, bekam err=%v out=%q", bp, gotErr, gotOut)
			}
			for _, secret := range []string{"TOP_SECRET_S0LITE_MARKER", "NESTED_S0LITE_MARKER", "UNALLOWED_SECRET_MARKER"} {
				if strings.Contains(gotOut, secret) || strings.Contains(gotErr.Error(), secret) {
					t.Fatalf("review_read_file(%q) hat geschützten Inhalt %q geleakt", bp, secret)
				}
			}

			grepArgsJSON, _ := json.Marshal(map[string]any{"pattern": ".*", "path": bp, "ref": "head"})
			grepOut, grepErr := exec.Execute(context.Background(), review.ToolReviewGrep, string(grepArgsJSON))
			if !errors.Is(grepErr, review.ErrPathNotAllowed) {
				t.Fatalf("review_grep(%q) hätte ErrPathNotAllowed liefern müssen, bekam err=%v out=%q", bp, grepErr, grepOut)
			}
		}

		// review_list_files und review_grep ohne path dürfen nur allowed.go zeigen.
		listed, err := exec.Execute(context.Background(), review.ToolReviewListFiles, `{"ref":"head"}`)
		if err != nil {
			t.Fatalf("review_list_files: %v", err)
		}
		if strings.TrimSpace(listed) != "allowed.go" {
			t.Fatalf("review_list_files darf nur allowed.go liefern, bekam %q", listed)
		}

		grepAll, err := exec.Execute(context.Background(), review.ToolReviewGrep, `{"pattern":"MARKER","ref":"head"}`)
		if err != nil {
			t.Fatalf("review_grep: %v", err)
		}
		if !strings.Contains(grepAll, "ALLOWED_MARKER") {
			t.Fatalf("review_grep fehlt ALLOWED_MARKER: %q", grepAll)
		}
		for _, forbidden := range []string{"TOP_SECRET_S0LITE_MARKER", "NESTED_S0LITE_MARKER", "UNALLOWED_SECRET_MARKER", ".s0lite", "link.txt", "unallowed.go"} {
			if strings.Contains(grepAll, forbidden) {
				t.Fatalf("review_grep leakt geschützten Inhalt/Pfad %q:\n%s", forbidden, grepAll)
			}
		}

		// PrepareDiffForReview: FailOnDisallowed=true bricht fail-closed ab; FailOnDisallowed=false entfernt gesperrte Abschnitte.
		if _, err := review.PrepareDiffForReview(context.Background(), review.DiffPrepareInput{
			Config:           cfg,
			Policy:           policy,
			SnapshotMode:     review.SnapshotModeCommit,
			RepoDir:          repoDir,
			BaseSHA:          baseSHA,
			HeadSHA:          headSHA,
			Manifest:         cov.Manifest,
			Patch:            cov.Patch,
			FailOnDisallowed: true,
		}); !errors.Is(err, review.ErrPathNotAllowed) {
			t.Fatalf("PrepareDiffForReview(FailOnDisallowed=true) erwartete ErrPathNotAllowed, bekam %v", err)
		}

		// Auch explizit mit allowedReads: ["link.txt"] muss Git-Mode 120000 im Tool und Diff blockiert werden.
		symPolicy, err := review.NewReadPolicy(cfg, cov.Manifest, []string{"allowed.go", "link.txt"})
		if err != nil {
			t.Fatal(err)
		}
		symExec, err := review.NewReviewToolExecutor(review.ReviewToolExecutorConfig{
			Config:       cfg,
			Policy:       symPolicy,
			SnapshotMode: review.SnapshotModeCommit,
			RepoDir:      repoDir,
			BaseSHA:      baseSHA,
			HeadSHA:      headSHA,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := symExec.Execute(context.Background(), review.ToolReviewReadFile, `{"path":"link.txt","ref":"head"}`); !errors.Is(err, review.ErrPathNotAllowed) {
			t.Fatalf("review_read_file muss Git-Mode 120000 trotz allowedReads[] blockieren, bekam %v", err)
		}
		if _, err := review.PrepareDiffForReview(context.Background(), review.DiffPrepareInput{
			Config:           cfg,
			Policy:           symPolicy,
			SnapshotMode:     review.SnapshotModeCommit,
			RepoDir:          repoDir,
			BaseSHA:          baseSHA,
			HeadSHA:          headSHA,
			Manifest:         cov.Manifest,
			Patch:            cov.Patch,
			FailOnDisallowed: true,
		}); !errors.Is(err, review.ErrPathNotAllowed) {
			t.Fatalf("PrepareDiffForReview muss Git-Mode 120000 trotz allowedReads[] blockieren, bekam %v", err)
		}

		// E2E über NativeTransport: LLM fordert .s0lite/secret.json und link.txt an -> geschützte Inhalte dürfen nie gesendet werden.
		var (
			mu          sync.Mutex
			reqPayloads []string
			step        atomic.Int32
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			reqPayloads = append(reqPayloads, string(body))
			mu.Unlock()
			switch step.Add(1) {
			case 1:
				writeReviewSSEToolCalls(w,
					llm.ToolCall{
						ID:       "c1",
						Type:     "function",
						Function: llm.ToolCallFunction{Name: review.ToolReviewReadFile, Arguments: `{"path":".s0lite/secret.json","ref":"head"}`},
					},
					llm.ToolCall{
						ID:       "c2",
						Type:     "function",
						Function: llm.ToolCallFunction{Name: review.ToolReviewReadFile, Arguments: `{"path":"link.txt","ref":"head"}`},
					},
				)
			default:
				writeReviewSSEText(w, `{"verdict":"offen","summary":"Diff unvollständig","gaps":["Gesperrte Pfade ausgelassen"]}`)
			}
		}))
		defer srv.Close()

		client := llm.NewClient(nil, core.NewHookRegistry(), srv.Client())
		transport := review.NewNativeTransport(client)
		revRes, err := transport.RunReview(context.Background(), review.ReviewerRequest{
			Config:         cfg,
			ReviewerID:     "rev-sec",
			Candidate:      review.CascadeCandidate{Name: "rev-sec", Provider: llm.Provider{Name: "openai", URL: srv.URL, HasKey: true, API: "chat"}, Model: "gpt-5.4"},
			Stage:          review.Stage2,
			SnapshotMode:   review.SnapshotModeCommit,
			CommitCoverage: cov,
			AllowedReads:   []string{"allowed.go"},
			RepoRoot:       repoDir,
		})
		if err != nil {
			t.Fatalf("NativeTransport.RunReview: %v", err)
		}
		if !revRes.CoverageDeficit {
			t.Fatalf("erwartete CoverageDeficit=true wegen herausgefilterter gesperrter Diff-Pfade: %+v", revRes)
		}

		mu.Lock()
		allPayloads := strings.Join(reqPayloads, "\n")
		mu.Unlock()
		for _, secret := range []string{"TOP_SECRET_S0LITE_MARKER", "NESTED_S0LITE_MARKER", "UNALLOWED_SECRET_MARKER"} {
			if strings.Contains(allPayloads, secret) {
				t.Fatalf("NativeTransport hat geschützten Inhalt %q an das Reviewer-LLM geleakt", secret)
			}
		}
	})

	t.Run("working-tree-mode-symlinks-dot-s0lite-and-allowedReads", func(t *testing.T) {
		repoDir := setupReviewTempGitRepo(t)
		writeReviewFile(t, filepath.Join(repoDir, "wt_allowed.go"), []byte("package main\n// WT_ALLOWED\n"), 0o644)
		writeReviewFile(t, filepath.Join(repoDir, "wt_unallowed.go"), []byte("package main\n// WT_UNALLOWED_SECRET\n"), 0o644)
		writeReviewFile(t, filepath.Join(repoDir, ".s0lite", "wt_secret.json"), []byte(`{"token":"WT_S0LITE_SECRET"}`), 0o644)
		if err := os.Symlink("wt_unallowed.go", filepath.Join(repoDir, "wt_link.go")); err != nil {
			t.Fatalf("Symlink: %v", err)
		}

		cfg := review.DefaultConfig()
		snap, err := review.CreateWorkingTreeSnapshotWithOptions(context.Background(), repoDir, cfg.SnapshotOptions())
		if err != nil {
			t.Fatalf("CreateWorkingTreeSnapshotWithOptions: %v", err)
		}
		if !slices.Contains(snap.SkippedSymlinks, "wt_link.go") {
			t.Fatalf("Working-Tree-Snapshot muss wt_link.go in SkippedSymlinks führen: %+v", snap.SkippedSymlinks)
		}
		for _, sf := range snap.Files {
			if strings.Contains(sf.Path, ".s0lite") || strings.Contains(sf.Path, ".git") || sf.Path == "wt_link.go" {
				t.Fatalf("Snapshot darf weder .s0lite, .git noch Symlinks enthalten: %q", sf.Path)
			}
		}

		policy, err := review.NewReadPolicy(cfg, snap.Manifest, []string{"wt_allowed.go"})
		if err != nil {
			t.Fatal(err)
		}
		exec, err := review.NewReviewToolExecutor(review.ReviewToolExecutorConfig{
			Config:       cfg,
			Policy:       policy,
			SnapshotMode: review.SnapshotModeWorkingTree,
			RepoDir:      repoDir,
			Snapshot:     snap,
		})
		if err != nil {
			t.Fatal(err)
		}

		if out, err := exec.Execute(context.Background(), review.ToolReviewReadFile, `{"path":"wt_allowed.go"}`); err != nil || !strings.Contains(out, "WT_ALLOWED") {
			t.Fatalf("wt_allowed.go hätte lesbar sein müssen: out=%q err=%v", out, err)
		}
		for _, bp := range []string{"wt_link.go", ".git/HEAD", ".s0lite/wt_secret.json", "../escape", "wt_unallowed.go"} {
			argsJSON, _ := json.Marshal(map[string]any{"path": bp})
			if _, err := exec.Execute(context.Background(), review.ToolReviewReadFile, string(argsJSON)); !errors.Is(err, review.ErrPathNotAllowed) {
				t.Fatalf("Working-Tree review_read_file(%q) erwartete ErrPathNotAllowed, bekam %v", bp, err)
			}
			grepArgsJSON, _ := json.Marshal(map[string]any{"pattern": ".*", "path": bp})
			if _, err := exec.Execute(context.Background(), review.ToolReviewGrep, string(grepArgsJSON)); !errors.Is(err, review.ErrPathNotAllowed) {
				t.Fatalf("Working-Tree review_grep(%q) erwartete ErrPathNotAllowed, bekam %v", bp, err)
			}
		}
		wtListed, err := exec.Execute(context.Background(), review.ToolReviewListFiles, `{}`)
		if err != nil {
			t.Fatalf("Working-Tree review_list_files: %v", err)
		}
		if strings.TrimSpace(wtListed) != "wt_allowed.go" {
			t.Fatalf("Working-Tree review_list_files darf nur wt_allowed.go liefern, bekam %q", wtListed)
		}
		wtGrep, err := exec.Execute(context.Background(), review.ToolReviewGrep, `{"pattern":"WT_"}`)
		if err != nil {
			t.Fatalf("Working-Tree review_grep: %v", err)
		}
		if !strings.Contains(wtGrep, "WT_ALLOWED") || strings.Contains(wtGrep, "WT_UNALLOWED_SECRET") || strings.Contains(wtGrep, "WT_S0LITE_SECRET") {
			t.Fatalf("Working-Tree review_grep unerwartet/unsicher: %q", wtGrep)
		}

		rawDiff := strings.Join([]string{
			"diff --git a/wt_allowed.go b/wt_allowed.go",
			"--- /dev/null",
			"+++ b/wt_allowed.go",
			"@@ -0,0 +1,2 @@",
			"+package main",
			"+// WT_ALLOWED",
			"diff --git a/wt_unallowed.go b/wt_unallowed.go",
			"--- /dev/null",
			"+++ b/wt_unallowed.go",
			"@@ -0,0 +1 @@",
			"+WT_UNALLOWED_SECRET",
			"diff --git a/wt_link.go b/wt_link.go",
			"--- /dev/null",
			"+++ b/wt_link.go",
			"@@ -0,0 +1 @@",
			"+WT_UNALLOWED_SECRET",
			"diff --git a/.s0lite/wt_secret.json b/.s0lite/wt_secret.json",
			"--- /dev/null",
			"+++ b/.s0lite/wt_secret.json",
			"@@ -0,0 +1 @@",
			"+WT_S0LITE_SECRET",
			"",
		}, "\n")

		if _, err := review.PrepareDiffForReview(context.Background(), review.DiffPrepareInput{
			Config:           cfg,
			Policy:           policy,
			SnapshotMode:     review.SnapshotModeWorkingTree,
			RepoDir:          repoDir,
			Snapshot:         snap,
			Manifest:         snap.Manifest,
			Patch:            rawDiff,
			FailOnDisallowed: true,
		}); !errors.Is(err, review.ErrPathNotAllowed) {
			t.Fatalf("Working-Tree PrepareDiffForReview(FailOnDisallowed=true) erwartete ErrPathNotAllowed, bekam %v", err)
		}

		prep, err := review.PrepareDiffForReview(context.Background(), review.DiffPrepareInput{
			Config:           cfg,
			Policy:           policy,
			SnapshotMode:     review.SnapshotModeWorkingTree,
			RepoDir:          repoDir,
			Snapshot:         snap,
			Manifest:         snap.Manifest,
			Patch:            rawDiff,
			FailOnDisallowed: false,
		})
		if err != nil {
			t.Fatalf("Working-Tree PrepareDiffForReview: %v", err)
		}
		if !prep.CoverageDeficit || strings.Contains(prep.Patch, "WT_S0LITE_SECRET") || strings.Contains(prep.Patch, "WT_UNALLOWED_SECRET") || strings.Contains(prep.Patch, "wt_link.go") {
			t.Fatalf("gesperrte Inhalte dürfen nicht im gefilterten Patch landen: %+v", prep)
		}
	})
}

// AK4: coverageDeficit-Gate (maxDiffBytes & maxToolCallsTotal).
func TestReviewCoverageDeficitGate(t *testing.T) {
	t.Run("maxDiffBytes-exceeded", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			writeReviewSSEText(w, `{"verdict":"erfuellt","summary":"Alles OK","findings":[],"gaps":[]}`)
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

		baseSHA, err := review.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		largeBody := "package pkg\n\nfunc Big() string {\n\treturn \"" + strings.Repeat("abcdefghij", 20) + "\"\n}\n"
		writeReviewFile(t, filepath.Join(h.repoDir, "pkg", "big.go"), []byte(largeBody), 0o644)
		runReviewGit(t, h.repoDir, "add", "pkg/big.go")
		runReviewGit(t, h.repoDir, "commit", "-m", "large diff")
		headSHA, err := review.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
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
		if !runRep.CoverageDeficit || runRep.Verdict == review.VerdictErfuellt || runRep.Verdict != review.VerdictOffen {
			t.Fatalf("maxDiffBytes-Überschreitung muss coverageDeficit=true setzen und erfuellt verbieten: %+v", runRep)
		}

		rc, err := review.LoadConfig(h.cfg)
		if err != nil {
			t.Fatal(err)
		}
		rec, err := review.LoadPreviousRecord(rc, h.repoDir, runRep.RepoID, runRep.TaskID, runRep.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if !rec.CoverageDeficit || rec.Verdict == review.VerdictErfuellt {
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
				writeReviewSSEText(w, `{"verdict":"erfuellt","summary":"OK","findings":[],"gaps":[]}`)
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

		baseSHA, err := review.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		writeReviewFile(t, filepath.Join(h.repoDir, "pkg", "small.go"), []byte("package pkg\nfunc Small() int { return 1 }\n"), 0o644)
		runReviewGit(t, h.repoDir, "add", "pkg/small.go")
		runReviewGit(t, h.repoDir, "commit", "-m", "small file")
		headSHA, err := review.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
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
		if !runRep.CoverageDeficit || runRep.Verdict != review.VerdictOffen {
			t.Fatalf("maxToolCallsTotal-Überschreitung muss coverageDeficit=true und verdict=offen liefern: %+v", runRep)
		}

		rc, err := review.LoadConfig(h.cfg)
		if err != nil {
			t.Fatal(err)
		}
		rec, err := review.LoadPreviousRecord(rc, h.repoDir, runRep.RepoID, runRep.TaskID, runRep.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if !rec.CoverageDeficit || rec.Verdict == review.VerdictErfuellt {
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

	env := review.GitEnv()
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

	cfgArgs := strings.Join(review.CanonicalGitConfigArgs(), " ")
	for _, want := range []string{"color.diff=false", "diff.noprefix=false", "diff.srcPrefix=a/", "diff.dstPrefix=b/", "diff.external="} {
		if !strings.Contains(cfgArgs, want) {
			t.Fatalf("CanonicalGitConfigArgs() fehlt %q: %s", want, cfgArgs)
		}
	}
	diffArgs := review.CanonicalDiffArgs()
	for _, want := range []string{"--no-color", "--no-ext-diff", "--no-textconv"} {
		if !slices.Contains(diffArgs, want) {
			t.Fatalf("CanonicalDiffArgs() fehlt %q: %v", want, diffArgs)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		writeReviewSSEText(w, `{"verdict":"erfuellt","summary":"OK","findings":[],"gaps":[]}`)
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
	baseSHA, err := review.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	writeReviewFile(t, filepath.Join(h.repoDir, "pkg", "app.go"), []byte("package pkg\n\nfunc Value() int {\n\treturn 99\n}\n"), 0o644)
	writeReviewFile(t, filepath.Join(h.repoDir, ".gitattributes"), []byte("*.go diff=evil\n"), 0o644)
	runReviewGit(t, h.repoDir, "add", "pkg/app.go", ".gitattributes")
	runReviewGit(t, h.repoDir, "commit", "-m", "update app and gitattributes")
	headSHA, err := review.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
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
	cov, err := review.CollectCommitCoverage(context.Background(), h.repoDir, baseSHA, headSHA)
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
	writeReviewFile(t, filepath.Join(h.repoDir, "pkg", "app.go"), []byte("package pkg\n\nfunc Value() int {\n\treturn 123\n}\n"), 0o644)
	writeReviewFile(t, filepath.Join(h.repoDir, "pkg", "new_wt.go"), []byte("package pkg\n\nfunc Extra() int { return 7 }\n"), 0o644)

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
		{[]string{review.VerdictErfuellt, review.VerdictErfuellt}, review.VerdictErfuellt},
		{[]string{review.VerdictErfuellt, review.VerdictOffen}, review.VerdictOffen},
		{[]string{review.VerdictOffen, review.VerdictGestoppt}, review.VerdictGestoppt},
		{[]string{review.VerdictErfuellt, review.VerdictGestoppt}, review.VerdictGestoppt},
	}
	for _, tc := range aggCases {
		got, err := review.AggregateVerdicts(tc.in...)
		if err != nil || got != tc.want {
			t.Fatalf("AggregateVerdicts(%v) = (%q, %v), erwartet (%q, nil)", tc.in, got, err, tc.want)
		}
	}
	if got, err := review.AggregateVerdicts(review.VerdictErfuellt, "invalid"); err == nil || got != review.VerdictGestoppt {
		t.Fatalf("AggregateVerdicts mit ungültigem Wert muss gestoppt+Fehler liefern: (%q, %v)", got, err)
	}

	// 2. E2E-Stufe-3-Eskalation über stage3Globs + userApproval-Bindung.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		writeReviewSSEText(w, `{"verdict":"erfuellt","summary":"Stufe 3 geprüft","findings":[],"gaps":[],"signals":{"contradictionResolved":true,"providerIndependent":true,"coreAssumptionsVerified":true}}`)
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

	baseSHA, err := review.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	writeReviewFile(t, filepath.Join(h.repoDir, "critical", "auth.go"), []byte("package critical\n\nfunc Check() bool { return true }\n"), 0o644)
	runReviewGit(t, h.repoDir, "add", "critical/auth.go")
	runReviewGit(t, h.repoDir, "commit", "-m", "add critical auth")
	headSHA, err := review.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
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

	rc, err := review.LoadConfig(h.cfg)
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
		if vRep.Stage != review.Stage3 || vRep.Passed {
			t.Fatalf("erwartete Stage3 mit Passed=false, bekam %+v", vRep)
		}
		if _, err := review.AttachUserApproval(rc, h.repoDir, "repo-ak6", taskID, vRep.RunID, review.UserApproval{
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
	cov, err := review.CollectCommitCoverage(context.Background(), h.repoDir, baseSHA, headSHA)
	if err != nil {
		t.Fatal(err)
	}
	makeStage3Record := func(task string, secondVerified bool, reviewers []review.ReviewerResult, recVerdict string) review.PublishRunResult {
		rec := review.ReviewRecord{
			RepoID:                 "repo-stage3-sig",
			TaskID:                 task,
			Round:                  1,
			SnapshotMode:           review.SnapshotModeCommit,
			BaseRef:                baseSHA,
			HeadRef:                headSHA,
			BaseSHA:                baseSHA,
			HeadSHA:                headSHA,
			ReviewedHead:           headSHA,
			Stage:                  review.Stage3,
			Trigger:                review.TriggerStage3,
			Manifest:               cov.Manifest,
			Bundles:                cov.Bundles,
			Verdict:                recVerdict,
			DiffSHA256:             cov.DiffSHA256,
			SecondReviewerVerified: secondVerified,
			Signals: &review.ReviewSignals{
				ContradictionResolved:   reviewBoolPtr(true),
				ProviderIndependent:     reviewBoolPtr(true),
				CoreAssumptionsVerified: reviewBoolPtr(false), // negatives Signal -> Zweitreviewer Pflicht!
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
		if _, appErr := review.AttachUserApproval(rc, h.repoDir, "repo-stage3-sig", task, pub.Record.RunID, review.UserApproval{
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
		Vendor:     review.VendorAnthropic,
		Verdict:    review.VerdictErfuellt,
	}
	rev2 := review.ReviewerResult{
		ReviewerID: "rev-google",
		Transport:  review.TransportNative,
		Provider:   "google",
		Model:      "gemini-2.5-pro",
		Vendor:     review.VendorGoogle,
		Verdict:    review.VerdictErfuellt,
	}
	rev2Offen := rev2
	rev2Offen.Verdict = review.VerdictOffen

	// Nur 1 Reviewer trotz SecondReviewerVerified=true -> abgelehnt (distinctReviewerCount < 2).
	pubSingle := makeStage3Record("task-s3-single", true, []review.ReviewerResult{rev1}, review.VerdictErfuellt)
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
	pubUnverified2 := makeStage3Record("task-s3-unver2", false, []review.ReviewerResult{rev1, rev2}, review.VerdictErfuellt)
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
	pubInconsistent := makeStage3Record("task-s3-agg", true, []review.ReviewerResult{rev1, rev2Offen}, review.VerdictErfuellt)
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
	pubValid2 := makeStage3Record("task-s3-valid2", true, []review.ReviewerResult{rev1, rev2}, review.VerdictErfuellt)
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
	baseSHA, err := review.ResolveCommitSHA(context.Background(), repoDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	writeReviewFile(t, filepath.Join(repoDir, "pkg", "app.go"), []byte("package pkg\nfunc Value() int { return 5 }\n"), 0o644)
	runReviewGit(t, repoDir, "add", "pkg/app.go")
	runReviewGit(t, repoDir, "commit", "-m", "change value")
	headSHA, err := review.ResolveCommitSHA(context.Background(), repoDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	cov, err := review.CollectCommitCoverage(context.Background(), repoDir, baseSHA, headSHA)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 18, 13, 0, 0, 0, time.UTC)
	cfg := review.DefaultConfig()

	newSel := func(statuses map[string]llm.AuthReadiness) *review.CascadeSelector {
		hooks := core.NewHookRegistry()
		coreCfg, cfgErr := core.NewConfigWithHooks(repoDir, "", hooks)
		if cfgErr != nil {
			t.Fatal(cfgErr)
		}
		registerReviewStaticAuthReady(hooks, statuses)
		client := llm.NewClient(coreCfg, hooks, srv429.Client())
		transport := review.NewNativeTransport(client)
		return &review.CascadeSelector{
			Config:     cfg,
			CoreConfig: coreCfg,
			Client:     client,
			Hooks:      hooks,
			Now:        func() time.Time { return now },
			Invoke: func(candCtx context.Context, cand review.CascadeCandidate) (review.CascadeInvokeResult, error) {
				if cand.UnsupportedTrigger {
					return review.CascadeInvokeResult{}, review.ErrUnsupportedTrigger
				}
				revRes, runErr := transport.RunReview(candCtx, review.ReviewerRequest{
					Config:         cfg,
					ReviewerID:     cand.Name,
					Candidate:      cand,
					MaxRetries:     -1,
					Stage:          review.Stage2,
					Trigger:        review.TriggerStage2,
					Round:          1,
					TaskID:         "task-ak7",
					RepoID:         "repo-ak7",
					RepoRoot:       repoDir,
					SnapshotMode:   review.SnapshotModeCommit,
					CommitCoverage: cov,
				})
				if runErr != nil {
					return review.CascadeInvokeResult{}, runErr
				}
				return review.CascadeInvokeResult{Verdict: revRes.Verdict, Payload: revRes}, nil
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

	baseCandidates := []review.CascadeCandidate{
		{Name: "writer-openai", Provider: llm.Provider{Name: "openai", URL: srv429.URL, HasKey: true, API: "chat"}, Model: "gpt-5.4"},
		{Name: "anth-limit", Provider: llm.Provider{Name: "anthropic", URL: srv429.URL, HasKey: true, API: "chat"}, Model: "claude-sonnet-4"},
		{Name: "google-auth", Provider: llm.Provider{Name: "google", URL: srv429.URL, HasKey: true, API: "chat"}, Model: "gemini-2.5-pro"},
		{Name: "kimi-unsup", Provider: llm.Provider{Name: "kimi", URL: srv429.URL, HasKey: true, API: "chat"}, Model: "kimi-for-coding", UnsupportedTrigger: true},
		{Name: "ds-inactive", Provider: llm.Provider{Name: "deepseek", URL: srv429.URL, HasKey: true, API: "chat"}, Model: "deepseek-chat", Inactive: true},
	}

	// 1. Positivfall in Stufe 2: alle aktiven Konkurrenten anderer Vendoren geprüft, mindestens einer per limit (429).
	selOK := newSel(authAll)
	resOK, err := selOK.SelectAndRun(context.Background(), review.CascadeRequest{
		Stage:         review.Stage2,
		WriterVendors: []string{review.VendorOpenAI},
		Candidates:    baseCandidates,
	})
	if err != nil {
		t.Fatalf("SelectAndRun(limitSelfReview OK): %v", err)
	}
	if !resOK.LimitSelfReview.Allowed || resOK.LimitSelfReview.LimitCount != 1 {
		t.Fatalf("erwartete LimitSelfReview Allowed=true, LimitCount=1, bekam %+v", resOK.LimitSelfReview)
	}

	// 2. Außerhalb von Stufe 2 (z. B. Stufe 3) strikt blockiert.
	resStage3, err := selOK.SelectAndRun(context.Background(), review.CascadeRequest{
		Stage:         review.Stage3,
		WriterVendors: []string{review.VendorOpenAI},
		Candidates:    baseCandidates,
	})
	if err != nil || resStage3.LimitSelfReview.Allowed {
		t.Fatalf("limitSelfReview muss außerhalb Stufe 2 blockiert bleiben: res=%+v err=%v", resStage3.LimitSelfReview, err)
	}

	// 3. Netzwerkfehler (geschlossener HTTP-Server -> network_error) blockiert limitSelfReview.
	netCands := []review.CascadeCandidate{
		baseCandidates[1], // anth-limit (429)
		{Name: "google-neterr", Provider: llm.Provider{Name: "google", URL: closedURL, HasKey: true, API: "chat"}, Model: "gemini-2.5-pro"},
	}
	resNet, err := newSel(authAvailable).SelectAndRun(context.Background(), review.CascadeRequest{
		Stage:         review.Stage2,
		WriterVendors: []string{review.VendorOpenAI},
		Candidates:    netCands,
	})
	if err != nil || resNet.LimitSelfReview.Allowed {
		t.Fatalf("limitSelfReview muss bei network_error blockiert bleiben: %+v err=%v", resNet.LimitSelfReview, err)
	}
	if len(resNet.CandidatesTried) != 2 || resNet.CandidatesTried[1].Outcome != review.CandidateNetworkError {
		t.Fatalf("erwartete CandidateNetworkError für google-neterr, bekam %+v", resNet.CandidatesTried)
	}

	// 4. API-Fehler (HTTP 500 -> error) blockiert limitSelfReview.
	errCands := []review.CascadeCandidate{
		baseCandidates[1], // anth-limit (429)
		{Name: "google-500", Provider: llm.Provider{Name: "google", URL: srv500.URL, HasKey: true, API: "chat"}, Model: "gemini-2.5-pro"},
	}
	resErr, err := newSel(authAvailable).SelectAndRun(context.Background(), review.CascadeRequest{
		Stage:         review.Stage2,
		WriterVendors: []string{review.VendorOpenAI},
		Candidates:    errCands,
	})
	if err != nil || resErr.LimitSelfReview.Allowed {
		t.Fatalf("limitSelfReview muss bei error blockiert bleiben: %+v err=%v", resErr.LimitSelfReview, err)
	}
	if len(resErr.CandidatesTried) != 2 || resErr.CandidatesTried[1].Outcome != review.CandidateError {
		t.Fatalf("erwartete CandidateError für google-500, bekam %+v", resErr.CandidatesTried)
	}

	// 5. Timeout blockiert limitSelfReview.
	selTimeout := newSel(authAvailable)
	selTimeout.Invoke = func(_ context.Context, cand review.CascadeCandidate) (review.CascadeInvokeResult, error) {
		if cand.Name == "anth-limit" {
			return review.CascadeInvokeResult{}, &llm.HTTPError{StatusCode: http.StatusTooManyRequests, Body: "429"}
		}
		return review.CascadeInvokeResult{}, context.DeadlineExceeded
	}
	resTimeout, err := selTimeout.SelectAndRun(context.Background(), review.CascadeRequest{
		Stage:         review.Stage2,
		WriterVendors: []string{review.VendorOpenAI},
		Candidates: []review.CascadeCandidate{
			baseCandidates[1],
			{Name: "google-timeout", Provider: llm.Provider{Name: "google", URL: srv429.URL, HasKey: true, API: "chat"}, Model: "gemini-2.5-pro"},
		},
	})
	if err != nil || resTimeout.LimitSelfReview.Allowed {
		t.Fatalf("limitSelfReview muss bei timeout blockiert bleiben: %+v err=%v", resTimeout.LimitSelfReview, err)
	}
	if len(resTimeout.CandidatesTried) != 2 || resTimeout.CandidatesTried[1].Outcome != review.CandidateTimeout {
		t.Fatalf("erwartete CandidateTimeout für google-timeout, bekam %+v", resTimeout.CandidatesTried)
	}

	// 6. Offener/unbekannter Vendor (openrouter mit unbekanntem Modell) blockiert limitSelfReview.
	openVendorCands := []review.CascadeCandidate{
		baseCandidates[1],
		{Name: "or-unknown", Provider: llm.Provider{Name: "openrouter", URL: srv429.URL, HasKey: true, API: "chat"}, Model: "acme/mystery-model"},
	}
	resOpenVendor, err := newSel(authAvailable).SelectAndRun(context.Background(), review.CascadeRequest{
		Stage:         review.Stage2,
		WriterVendors: []string{review.VendorOpenAI},
		Candidates:    openVendorCands,
	})
	if err != nil || resOpenVendor.LimitSelfReview.Allowed {
		t.Fatalf("limitSelfReview muss bei offenem Vendor blockiert bleiben: %+v err=%v", resOpenVendor.LimitSelfReview, err)
	}
	if len(resOpenVendor.CandidatesTried) != 2 || !resOpenVendor.CandidatesTried[1].IndependenceOpen {
		t.Fatalf("erwartete IndependenceOpen=true für or-unknown, bekam %+v", resOpenVendor.CandidatesTried)
	}

	// 7. Ungeprüfter aktiver Kandidat blockiert EvaluateLimitSelfReview.
	decUntried := review.EvaluateLimitSelfReview(
		review.Stage2,
		[]string{review.VendorOpenAI},
		[]review.CascadeCandidate{
			baseCandidates[1],
			{Name: "google-missing", Provider: llm.Provider{Name: "google", URL: srv429.URL, HasKey: true, API: "chat"}, Model: "gemini-2.5-pro"},
		},
		[]review.CandidateAttempt{
			{
				Candidate:   "anth-limit",
				Provider:    "anthropic",
				Model:       "claude-sonnet-4",
				Vendor:      review.VendorAnthropic,
				Active:      true,
				Checked:     true,
				Independent: true,
				Outcome:     review.CandidateLimit,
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
			writeReviewSSEText(w, `{"verdict":"erfuellt","summary":"Delivery OK","findings":[],"gaps":[]}`)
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
		initSHA, err := review.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		runReviewGit(t, h.repoDir, "push", "-u", "origin", curBranch)

		// Neuer Code-Commit ohne Review.
		writeReviewFile(t, filepath.Join(h.repoDir, "pkg", "feature.go"), []byte("package pkg\n\nfunc Feature() int { return 10 }\n"), 0o644)
		runReviewGit(t, h.repoDir, "add", "pkg/feature.go")
		runReviewGit(t, h.repoDir, "commit", "-m", "add feature")
		featSHA, err := review.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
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
		writeReviewFile(t, filepath.Join(h.repoDir, "pkg", "followup.go"), []byte("package pkg\n\nfunc FollowUp() int { return 20 }\n"), 0o644)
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
			writeReviewSSEText(w, `{"verdict":"erfuellt","summary":"Repo-Artefakte OK","findings":[],"gaps":[]}`)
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

		baseSHA, err := review.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		writeReviewFile(t, filepath.Join(h.repoDir, "pkg", "repo_feat.go"), []byte("package pkg\n\nfunc RepoFeat() int { return 33 }\n"), 0o644)
		runReviewGit(t, h.repoDir, "add", "pkg/repo_feat.go")
		runReviewGit(t, h.repoDir, "commit", "-m", "add repo feature")
		codeSHA, err := review.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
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
		artifactHeadSHA, err := review.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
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
		writeReviewFile(t, filepath.Join(h.repoDir, "pkg", "extra_after.go"), []byte("package pkg\nfunc ExtraAfter() {}\n"), 0o644)
		runReviewGit(t, h.repoDir, "add", "pkg/extra_after.go")
		runReviewGit(t, h.repoDir, "commit", "-m", "extra code after artifact commit")
		resPushExtra := invokeReviewTool(t, h.toolsReg, "terminal", map[string]any{"command": "git push origin " + curBranch})
		if resPushExtra.OK == nil || *resPushExtra.OK {
			t.Fatalf("git push nach Code-Commit auf Artefakt-Commit muss blockiert werden: %+v", resPushExtra)
		}
	})
}
