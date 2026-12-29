package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/Sternrassler/s0lite/internal/plugins/review/cascade"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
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
	"github.com/Sternrassler/s0lite/internal/extensions/tui"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/plugins/review"
	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
	"github.com/Sternrassler/s0lite/internal/terminal"
	"github.com/Sternrassler/s0lite/internal/testutil"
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
	inputExt   *tui.InputExtension
	pluginsExt *extensions.PluginsExtension
	reviewExt  *review.Extension
}

func runReviewGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return testutil.RunGit(t, dir, gitscope.GitEnv(), args...)
}

func setupReviewTempGitRepo(t *testing.T) string {
	t.Helper()
	repoDir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("MkdirAll repo: %v", err)
	}
	runReviewGit(t, repoDir, "init")
	testutil.WriteFile(t, filepath.Join(repoDir, "README.md"), []byte("# Demo\n"), 0o644)
	testutil.WriteFile(t, filepath.Join(repoDir, "pkg", "app.go"), []byte("package pkg\n\nfunc Value() int {\n\treturn 1\n}\n"), 0o644)
	runReviewGit(t, repoDir, "add", ".")
	runReviewGit(t, repoDir, "commit", "-m", "initial")
	return repoDir
}

func writeReviewSSEToolCalls(w http.ResponseWriter, calls ...llm.ToolCall) {
	wire := make([]testutil.SSEToolCall, len(calls))
	for i, c := range calls {
		wire[i] = testutil.SSEToolCall{ID: c.ID, Name: c.Function.Name, Arguments: c.Function.Arguments}
	}
	testutil.WriteSSEToolCalls(w, wire...)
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
	t.Setenv(cascade.EnvReviewMode, "")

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
	inputExt := tui.NewInputExtension(cfg, hooks, cmds, kernel, store, ui)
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
		testutil.WriteSSEText(w, `{"verdict":"erfuellt","summary":"Primär wieder frei","findings":[],"gaps":[]}`)
	}))
	defer srvPrimary.Close()

	var secondaryHits atomic.Int32
	srvSecondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondaryHits.Add(1)
		_, _ = io.ReadAll(r.Body)
		testutil.WriteSSEText(w, `{"verdict":"erfuellt","summary":"Zweitkandidat OK","findings":[],"gaps":[]}`)
	}))
	defer srvSecondary.Close()

	repoDir := setupReviewTempGitRepo(t)
	baseSHA, err := gitscope.ResolveCommitSHA(context.Background(), repoDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	testutil.WriteFile(t, filepath.Join(repoDir, "pkg", "app.go"), []byte("package pkg\n\nfunc Value() int {\n\treturn 2\n}\n"), 0o644)
	runReviewGit(t, repoDir, "add", "pkg/app.go")
	runReviewGit(t, repoDir, "commit", "-m", "update app")
	headSHA, err := gitscope.ResolveCommitSHA(context.Background(), repoDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	cov, err := gitscope.CollectCommitCoverage(context.Background(), repoDir, baseSHA, headSHA)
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
	cfg := cascade.DefaultConfig()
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

	candidates := []cascade.CascadeCandidate{
		{Name: "anthropic-primary", Provider: primaryProv, Model: "claude-sonnet-4"},
		{Name: "google-secondary", Provider: secondaryProv, Model: "gemini-2.5-pro"},
	}
	transport := review.NewNativeTransport(client)
	sel := &cascade.CascadeSelector{
		Config:     cfg,
		CoreConfig: coreCfg,
		Client:     client,
		Hooks:      hooks,
		Now:        func() time.Time { return now },
		Invoke: func(candCtx context.Context, cand cascade.CascadeCandidate) (cascade.CascadeInvokeResult, error) {
			revRes, runErr := transport.RunReview(candCtx, review.ReviewerRequest{
				Config:         cfg,
				ReviewerID:     cand.Name,
				Candidate:      cand,
				Stage:          cascade.Stage2,
				Trigger:        cascade.TriggerStage2,
				Round:          1,
				TaskID:         "task-ak1",
				RepoID:         "repo-ak1",
				RepoRoot:       repoDir,
				SnapshotMode:   gitscope.SnapshotModeCommit,
				CommitCoverage: cov,
			})
			if runErr != nil {
				return cascade.CascadeInvokeResult{}, runErr
			}
			return cascade.CascadeInvokeResult{
				Verdict: revRes.Verdict,
				Payload: revRes,
			}, nil
		},
	}

	res, err := sel.SelectAndRun(context.Background(), cascade.CascadeRequest{
		Stage:         cascade.Stage2,
		WriterVendors: []string{cascade.VendorOpenAI},
		Candidates:    candidates,
	})
	if err != nil {
		t.Fatalf("SelectAndRun fehlgeschlagen: %v", err)
	}
	if primaryHits.Load() != 1 || secondaryHits.Load() != 1 {
		t.Fatalf("erwartete primaryHits=1 und secondaryHits=1, bekam primary=%d secondary=%d", primaryHits.Load(), secondaryHits.Load())
	}
	if res.Selected == nil || res.Selected.Candidate != "google-secondary" || res.Selected.Outcome != cascade.CandidateSucceeded {
		t.Fatalf("erwartete Auswahl google-secondary (CandidateSucceeded), bekam %+v", res.Selected)
	}
	if len(res.CandidatesTried) != 2 || res.CandidatesTried[0].Outcome != cascade.CandidateLimit {
		t.Fatalf("erwartete Primärkandidat mit Outcome limit, bekam %+v", res.CandidatesTried)
	}

	// 3. Frische RateLimitEvidence (RemainingPct <= 0) blockiert erneutes Anlaufen bis ResetAt oder MaxAgeSeconds.
	primaryEndpoint := cascade.EffectiveCandidateEndpoint(primaryProv, "claude-sonnet-4")
	evWithReset := &llm.RateLimitEvidence{
		ObservedAt:      now.Add(-10 * time.Second),
		MaxAgeSeconds:   120,
		Source:          "http_429",
		Endpoint:        primaryEndpoint,
		AuthContextHash: "hash-primary",
		Model:           "claude-sonnet-4",
		ResetAt:         now.Add(60 * time.Second),
		RemainingPct:    new(float64(0)),
	}
	target := cascade.RateLimitTarget{
		Endpoint:        primaryEndpoint,
		AuthContextHash: "hash-primary",
		Model:           "claude-sonnet-4",
	}
	assActive := cascade.EvaluateRateLimitEvidence(evWithReset, target, now, cfg.RateLimitMaxAgeSeconds)
	if assActive.Status != cascade.RateLimitStatusLimit || !assActive.Excluded {
		t.Fatalf("frische RateLimitEvidence muss limit/excluded liefern, bekam %+v", assActive)
	}

	primaryHits.Store(0)
	secondaryHits.Store(0)
	resBlocked, err := sel.SelectAndRun(context.Background(), cascade.CascadeRequest{
		Stage:              cascade.Stage2,
		WriterVendors:      []string{cascade.VendorOpenAI},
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
	if resBlocked.CandidatesTried[0].Outcome != cascade.CandidateLimit || resBlocked.CandidatesTried[0].RateLimitStatus != cascade.RateLimitStatusLimit {
		t.Fatalf("Primärkandidat musste über RateLimitEvidence als limit ausgeschlossen werden: %+v", resBlocked.CandidatesTried[0])
	}

	// ResetAt erreicht -> EvaluateRateLimitEvidence gibt frei, Primärkandidat läuft wieder an.
	primaryOK.Store(true)
	atReset := now.Add(60 * time.Second)
	assReset := cascade.EvaluateRateLimitEvidence(evWithReset, target, atReset, cfg.RateLimitMaxAgeSeconds)
	if assReset.Status != cascade.RateLimitStatusUnknown || assReset.Excluded {
		t.Fatalf("nach Erreichen von ResetAt muss Evidenz unknown/nicht-excluded sein, bekam %+v", assReset)
	}
	sel.Now = func() time.Time { return atReset }
	primaryHits.Store(0)
	secondaryHits.Store(0)
	resAfterReset, err := sel.SelectAndRun(context.Background(), cascade.CascadeRequest{
		Stage:              cascade.Stage2,
		WriterVendors:      []string{cascade.VendorOpenAI},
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
		RemainingPct:    new(float64(0)),
	}
	if assStillFresh := cascade.EvaluateRateLimitEvidence(evAgeOnly, target, now.Add(120*time.Second), cfg.RateLimitMaxAgeSeconds); assStillFresh.Status != cascade.RateLimitStatusLimit || !assStillFresh.Excluded {
		t.Fatalf("exakt bei MaxAgeSeconds=120s muss Evidenz noch blockieren, bekam %+v", assStillFresh)
	}
	expiredAt := now.Add(121 * time.Second)
	if assExpired := cascade.EvaluateRateLimitEvidence(evAgeOnly, target, expiredAt, cfg.RateLimitMaxAgeSeconds); assExpired.Status != cascade.RateLimitStatusUnknown || assExpired.Excluded {
		t.Fatalf("nach Ablauf von MaxAgeSeconds muss Evidenz verfallen, bekam %+v", assExpired)
	}
	sel.Now = func() time.Time { return expiredAt }
	primaryHits.Store(0)
	resAfterAge, err := sel.SelectAndRun(context.Background(), cascade.CascadeRequest{
		Stage:              cascade.Stage2,
		WriterVendors:      []string{cascade.VendorOpenAI},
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
		testutil.WriteSSEText(w, "Implementierung abgeschlossen.")
	}))
	defer srvWriter.Close()

	srvAnth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		anthHits.Add(1)
		_, _ = io.ReadAll(r.Body)
		testutil.WriteSSEText(w, `{"verdict":"erfuellt","summary":"darf nicht gewählt werden","findings":[],"gaps":[]}`)
	}))
	defer srvAnth.Close()

	srvOpenRouter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		orHits.Add(1)
		_, _ = io.ReadAll(r.Body)
		testutil.WriteSSEText(w, `{"verdict":"erfuellt","summary":"darf nicht gewählt werden","findings":[],"gaps":[]}`)
	}))
	defer srvOpenRouter.Close()

	srvGoogle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		googleHits.Add(1)
		_, _ = io.ReadAll(r.Body)
		testutil.WriteSSEText(w, `{"verdict":"erfuellt","summary":"Unabhängiger Google-Reviewer OK","findings":[],"gaps":[]}`)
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
	if !slices.Equal(snap.WriterVendors, []string{cascade.VendorAnthropic}) {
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
	if snapAfterIso := h.reviewExt.Tracker.Snapshot(taskID); !slices.Equal(snapAfterIso.WriterVendors, []string{cascade.VendorAnthropic}) {
		t.Fatalf("isolierter Call darf WriterVendors nicht verändern: %v", snapAfterIso.WriterVendors)
	}

	baseSHA, err := gitscope.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	testutil.WriteFile(t, filepath.Join(h.repoDir, "pkg", "app.go"), []byte("package pkg\n\nfunc Value() int {\n\treturn 42\n}\n"), 0o644)
	runReviewGit(t, h.repoDir, "add", "pkg/app.go")
	runReviewGit(t, h.repoDir, "commit", "-m", "feat: return 42")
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
		t.Fatalf("RunReport JSON ungültig: %v (%s)", err, runRes.Text)
	}

	if anthHits.Load() != 0 || orHits.Load() != 0 {
		t.Fatalf("nicht-unabhängige Kandidaten dürfen keinen HTTP-Call erhalten (anth=%d, openrouter=%d)", anthHits.Load(), orHits.Load())
	}
	if googleHits.Load() != 1 {
		t.Fatalf("erwartete genau 1 Aufruf auf unabhängigen google-rev, bekam %d", googleHits.Load())
	}
	if runRep.Verdict != cascade.VerdictErfuellt {
		t.Fatalf("erwartete Verdict erfuellt, bekam %q", runRep.Verdict)
	}
	if len(runRep.CandidatesTried) != 3 {
		t.Fatalf("erwartete 3 geprüfte Kandidaten, bekam %d: %+v", len(runRep.CandidatesTried), runRep.CandidatesTried)
	}
	if runRep.CandidatesTried[0].Outcome != cascade.CandidateNotIndependent || runRep.CandidatesTried[0].Vendor != cascade.VendorAnthropic {
		t.Fatalf("Kandidat 0 (anthropic-rev) musste als CandidateNotIndependent/anthropic ausscheiden: %+v", runRep.CandidatesTried[0])
	}
	if runRep.CandidatesTried[1].Outcome != cascade.CandidateNotIndependent || runRep.CandidatesTried[1].Vendor != cascade.VendorAnthropic {
		t.Fatalf("Kandidat 1 (openrouter + anthropic/claude-sonnet-4) musste als CandidateNotIndependent/anthropic ausscheiden: %+v", runRep.CandidatesTried[1])
	}
	if runRep.CandidatesTried[2].Outcome != cascade.CandidateSucceeded || runRep.CandidatesTried[2].Vendor != cascade.VendorGoogle {
		t.Fatalf("Kandidat 2 (google-rev) musste als CandidateSucceeded/google gewinnen: %+v", runRep.CandidatesTried[2])
	}
}

// AK3: Symlink-/.s0lite-Blockade & allowedReads[].
func TestReviewSymlinkDotS0liteAndAllowedReads(t *testing.T) {
	t.Run("commit-mode-tools-diff-and-transport", func(t *testing.T) {
		repoDir := setupReviewTempGitRepo(t)
		baseSHA, err := gitscope.ResolveCommitSHA(context.Background(), repoDir, "HEAD")
		if err != nil {
			t.Fatal(err)
		}

		testutil.WriteFile(t, filepath.Join(repoDir, "allowed.go"), []byte("package main\n// ALLOWED_MARKER\n"), 0o644)
		testutil.WriteFile(t, filepath.Join(repoDir, "unallowed.go"), []byte("package main\n// UNALLOWED_SECRET_MARKER\n"), 0o644)
		testutil.WriteFile(t, filepath.Join(repoDir, ".s0lite", "secret.json"), []byte(`{"marker":"TOP_SECRET_S0LITE_MARKER"}`), 0o644)
		testutil.WriteFile(t, filepath.Join(repoDir, "sub", ".s0lite", "nested.json"), []byte(`{"marker":"NESTED_S0LITE_MARKER"}`), 0o644)
		if err := os.Symlink("unallowed.go", filepath.Join(repoDir, "link.txt")); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
		runReviewGit(t, repoDir, "add", "-A")
		runReviewGit(t, repoDir, "commit", "-m", "commit with symlink and .s0lite")
		headSHA, err := gitscope.ResolveCommitSHA(context.Background(), repoDir, "HEAD")
		if err != nil {
			t.Fatal(err)
		}

		cov, err := gitscope.CollectCommitCoverage(context.Background(), repoDir, baseSHA, headSHA)
		if err != nil {
			t.Fatalf("CollectCommitCoverage: %v", err)
		}

		cfg := cascade.DefaultConfig()
		policy, err := review.NewReadPolicy(cfg, cov.Manifest, []string{"allowed.go"})
		if err != nil {
			t.Fatalf("NewReadPolicy: %v", err)
		}

		exec, err := review.NewReviewToolExecutor(review.ReviewToolExecutorConfig{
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
			SnapshotMode:     gitscope.SnapshotModeCommit,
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
			SnapshotMode: gitscope.SnapshotModeCommit,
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
			SnapshotMode:     gitscope.SnapshotModeCommit,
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
				testutil.WriteSSEText(w, `{"verdict":"offen","summary":"Diff unvollständig","gaps":["Gesperrte Pfade ausgelassen"]}`)
			}
		}))
		defer srv.Close()

		client := llm.NewClient(nil, core.NewHookRegistry(), srv.Client())
		transport := review.NewNativeTransport(client)
		revRes, err := transport.RunReview(context.Background(), review.ReviewerRequest{
			Config:         cfg,
			ReviewerID:     "rev-sec",
			Candidate:      cascade.CascadeCandidate{Name: "rev-sec", Provider: llm.Provider{Name: "openai", URL: srv.URL, HasKey: true, API: "chat"}, Model: "gpt-5.4"},
			Stage:          cascade.Stage2,
			SnapshotMode:   gitscope.SnapshotModeCommit,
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
		testutil.WriteFile(t, filepath.Join(repoDir, "wt_allowed.go"), []byte("package main\n// WT_ALLOWED\n"), 0o644)
		testutil.WriteFile(t, filepath.Join(repoDir, "wt_unallowed.go"), []byte("package main\n// WT_UNALLOWED_SECRET\n"), 0o644)
		testutil.WriteFile(t, filepath.Join(repoDir, ".s0lite", "wt_secret.json"), []byte(`{"token":"WT_S0LITE_SECRET"}`), 0o644)
		if err := os.Symlink("wt_unallowed.go", filepath.Join(repoDir, "wt_link.go")); err != nil {
			t.Fatalf("Symlink: %v", err)
		}

		cfg := cascade.DefaultConfig()
		snap, err := gitscope.CreateWorkingTreeSnapshotWithOptions(context.Background(), repoDir, cfg.SnapshotOptions())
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
			SnapshotMode: gitscope.SnapshotModeWorkingTree,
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
			SnapshotMode:     gitscope.SnapshotModeWorkingTree,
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
			SnapshotMode:     gitscope.SnapshotModeWorkingTree,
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
