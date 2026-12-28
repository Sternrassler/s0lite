package review

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

func setupTrackerTest(t *testing.T, handler http.HandlerFunc) (*core.Config, *core.HookRegistry, *llm.Client, *chat.Store, *WriterTracker, string) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Setenv(EnvReviewMode, "")

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	cfg, err := core.NewConfigWithHooks(base, "", hooks)
	if err != nil {
		t.Fatalf("NewConfigWithHooks fehlgeschlagen: %v", err)
	}
	client := llm.NewClient(cfg, hooks, srv.Client())
	store := chat.NewStore(cfg, hooks, cmds, nil)
	tracker := NewWriterTracker(cfg, store)
	tracker.RegisterHooks(hooks)

	return cfg, hooks, client, store, tracker, srv.URL
}

func TestWriterTrackerRecordsNonIsolatedAndIgnoresIsolated(t *testing.T) {
	var failNext atomic.Bool
	_, hooks, client, _, tracker, url := setupTrackerTest(t, func(w http.ResponseWriter, _ *http.Request) {
		if failNext.Load() {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	})

	ctx := WithTaskID(context.Background(), "task-1")

	// 1. Nicht-isolierter erfolgreicher Call: openai + claude-sonnet-5 -> anthropic (Stufe 3).
	if _, err := client.Complete(ctx, llm.Request{
		Provider: llm.Provider{Name: "openai", URL: url, Key: "", HasKey: true},
		Model:    "claude-sonnet-5",
		Messages: []llm.Message{{Role: "user", Content: "schreibe code"}},
	}); err != nil {
		t.Fatalf("erster Complete-Aufruf fehlgeschlagen: %v", err)
	}

	// 2. Isolierter Review-Call via CompleteIsolated -> darf NICHT erfasst werden.
	if _, err := client.CompleteIsolated(ctx, llm.Request{
		Provider: llm.Provider{Name: "gemini-oauth", URL: url, Key: "", HasKey: true},
		Model:    "gemini-oauth/gemini-4-neon",
		Messages: []llm.Message{{Role: "user", Content: "review"}},
	}); err != nil {
		t.Fatalf("CompleteIsolated fehlgeschlagen: %v", err)
	}

	// 3. Direkter Hook-Aufruf mit IsIsolatedContext bzw. req.Isolated -> darf NICHT erfasst werden.
	_, _ = hooks.InvokeContext(llm.WithIsolatedContext(ctx), "llm.complete", func(_ context.Context, _ *core.Call) (any, error) {
		return llm.Response{Provider: "codex", Model: "gpt-5.4"}, nil
	}, llm.Response{Provider: "codex", Model: "gpt-5.4"}, llm.Request{
		Provider: llm.Provider{Name: "codex"},
		Model:    "gpt-5.4",
	}, client)
	_, _ = hooks.InvokeContext(ctx, "llm.complete", func(_ context.Context, _ *core.Call) (any, error) {
		return llm.Response{Provider: "deepseek", Model: "deepseek-chat"}, nil
	}, llm.Response{Provider: "deepseek", Model: "deepseek-chat"}, llm.Request{
		Provider: llm.Provider{Name: "deepseek"},
		Model:    "deepseek-chat",
		Isolated: true,
	}, client)

	// 4. Fehlgeschlagener nicht-isolierter Writer-Call (call.Err != nil) -> MUSS erfasst werden!
	failNext.Store(true)
	if _, err := client.Complete(ctx, llm.Request{
		Provider: llm.Provider{Name: "codex", URL: url, Key: "", HasKey: true},
		Model:    "gpt-5.4",
		Messages: []llm.Message{{Role: "user", Content: "nochmal"}},
	}); err == nil {
		t.Fatal("zweiter Complete-Aufruf hätte HTTP 401 liefern müssen")
	}

	snap := tracker.Snapshot("task-1")
	if len(snap.Calls) != 2 {
		t.Fatalf("erwartete exakt 2 Writer-Calls (inkl. Fehlercall, ohne isolierte Calls), bekam %d: %+v", len(snap.Calls), snap.Calls)
	}
	if snap.Calls[0].Provider != "openai" || snap.Calls[0].Model != "claude-sonnet-5" || snap.Calls[0].Vendor != VendorAnthropic || snap.Calls[0].Failed {
		t.Fatalf("erster Writer-Call unerwartet: %+v", snap.Calls[0])
	}
	if snap.Calls[1].Provider != "codex" || snap.Calls[1].Model != "gpt-5.4" || snap.Calls[1].Vendor != VendorOpenAI || !snap.Calls[1].Failed {
		t.Fatalf("fehlgeschlagener Writer-Call unerwartet: %+v", snap.Calls[1])
	}
	if !slices.Equal(snap.WriterVendors, []string{VendorAnthropic, VendorOpenAI}) {
		t.Fatalf("WriterVendors=%v, erwartet [anthropic openai]", snap.WriterVendors)
	}
	if !slices.Equal(snap.WriterModels, []string{"claude-sonnet-5", "gpt-5.4"}) {
		t.Fatalf("WriterModels=%v, erwartet [claude-sonnet-5 gpt-5.4]", snap.WriterModels)
	}
}

func TestWriterTrackerSessionIsolationAndStoreFallback(t *testing.T) {
	_, _, client, store, tracker, url := setupTrackerTest(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	})

	// Ohne WithTaskID wird store.ID() verwendet.
	if _, err := client.Complete(context.Background(), llm.Request{
		Provider: llm.Provider{Name: "anthropic", URL: url, Key: "", HasKey: true},
		Model:    "claude-sonnet-5",
		Messages: []llm.Message{{Role: "user", Content: "a"}},
	}); err != nil {
		t.Fatalf("Complete(store) Fehler: %v", err)
	}

	// Mit expliziter Task-ID bleibt der andere Task getrennt.
	if _, err := client.Complete(WithTaskID(context.Background(), "task-b"), llm.Request{
		Provider: llm.Provider{Name: "gemini", URL: url, Key: "", HasKey: true},
		Model:    "gemini-2.5-pro",
		Messages: []llm.Message{{Role: "user", Content: "b"}},
	}); err != nil {
		t.Fatalf("Complete(task-b) Fehler: %v", err)
	}

	snapStore := tracker.Snapshot(store.ID())
	if !slices.Equal(snapStore.WriterVendors, []string{VendorAnthropic}) {
		t.Fatalf("Store-Task WriterVendors=%v, erwartet [anthropic]", snapStore.WriterVendors)
	}
	snapB := tracker.Snapshot("task-b")
	if !slices.Equal(snapB.WriterVendors, []string{VendorGoogle}) {
		t.Fatalf("task-b WriterVendors=%v, erwartet [google]", snapB.WriterVendors)
	}
}

func TestWriterTrackerIndependenceFailLoud(t *testing.T) {
	_, _, client, _, tracker, url := setupTrackerTest(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	})

	// 1. Leeres writerVendors -> Unabhängigkeit bleibt fail-loud offen.
	emptySnap := tracker.Snapshot("empty-task")
	resEmpty := CheckVendorIndependence(emptySnap.WriterVendors, VendorGoogle)
	if resEmpty.Independent || !resEmpty.Open {
		t.Fatalf("leeres writerVendors muss fail-loud offen bleiben: %+v", resEmpty)
	}

	// 2. writerVendors mit "unknown" -> Unabhängigkeit bleibt fail-loud offen.
	unknownCtx := WithTaskID(context.Background(), "unknown-task")
	if _, err := client.Complete(unknownCtx, llm.Request{
		Provider: llm.Provider{Name: "openrouter", URL: url, Key: "", HasKey: true},
		Model:    "mystery/unbekannt",
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
	}); err != nil {
		t.Fatalf("Complete(unknown) Fehler: %v", err)
	}
	unknownSnap := tracker.Snapshot("unknown-task")
	if !slices.Equal(unknownSnap.WriterVendors, []string{VendorUnknown}) {
		t.Fatalf("WriterVendors=%v, erwartet [unknown]", unknownSnap.WriterVendors)
	}
	resUnknown := CheckVendorIndependence(unknownSnap.WriterVendors, VendorGoogle)
	if resUnknown.Independent || !resUnknown.Open {
		t.Fatalf("unknown writerVendors muss fail-loud offen bleiben: %+v", resUnknown)
	}

	// 3. Bekannter Writer-Vendor vs. unbekannter Reviewer-Vendor -> fail-loud offen.
	knownCtx := WithTaskID(context.Background(), "known-task")
	if _, err := client.Complete(knownCtx, llm.Request{
		Provider: llm.Provider{Name: "anthropic", URL: url, Key: "", HasKey: true},
		Model:    "claude-sonnet-5",
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
	}); err != nil {
		t.Fatalf("Complete(known) Fehler: %v", err)
	}
	knownSnap := tracker.Snapshot("known-task")
	if resRevUnk := CheckVendorIndependence(knownSnap.WriterVendors, VendorUnknown); resRevUnk.Independent || !resRevUnk.Open {
		t.Fatalf("unbekannter Reviewer-Vendor muss fail-loud offen bleiben: %+v", resRevUnk)
	}

	// 4. Gleicher Vendor -> nicht unabhängig, nicht offen.
	if resSame := CheckVendorIndependence(knownSnap.WriterVendors, VendorAnthropic); resSame.Independent || resSame.Open {
		t.Fatalf("gleicher Vendor muss Independent=false, Open=false sein: %+v", resSame)
	}

	// 5. Unterschiedlicher bekannter Vendor -> unabhängig!
	if resDiff := CheckVendorIndependence(knownSnap.WriterVendors, VendorGoogle); !resDiff.Independent || resDiff.Open {
		t.Fatalf("unterschiedlicher Vendor muss Independent=true, Open=false sein: %+v", resDiff)
	}
}

func TestWriterTrackerConcurrentSafety(t *testing.T) {
	_, hooks, client, _, tracker, _ := setupTrackerTest(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			ctx := WithTaskID(context.Background(), "concurrent-task")
			_, _ = hooks.InvokeContext(ctx, "llm.complete", func(_ context.Context, _ *core.Call) (any, error) {
				return llm.Response{Provider: "codex", Model: "gpt-5.4"}, nil
			}, llm.Response{Provider: "codex", Model: "gpt-5.4"}, llm.Request{
				Provider: llm.Provider{Name: "codex"},
				Model:    "gpt-5.4",
			}, client)
			_ = tracker.Snapshot("concurrent-task")
			_ = tracker.Calls("concurrent-task")
		})
	}
	wg.Wait()

	snap := tracker.Snapshot("concurrent-task")
	if len(snap.Calls) != 16 {
		t.Fatalf("erwartete 16 Calls, bekam %d", len(snap.Calls))
	}
	if !slices.Equal(snap.WriterVendors, []string{VendorOpenAI}) {
		t.Fatalf("WriterVendors=%v, erwartet [openai]", snap.WriterVendors)
	}
}

func TestWriterTrackerInvalidConfigFailClosedAndCached(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Setenv(EnvReviewMode, "bogus-mode")

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	cfg, err := core.NewConfigWithHooks(base, "", hooks)
	if err != nil {
		t.Fatalf("NewConfigWithHooks fehlgeschlagen: %v", err)
	}
	if err := cfg.Save(map[string]any{
		"review": map[string]any{
			"modelVendors": map[string]any{
				"gpt-5.4": "custom-vendor",
			},
		},
	}, false); err != nil {
		t.Fatalf("cfg.Save fehlgeschlagen: %v", err)
	}
	store := chat.NewStore(cfg, hooks, cmds, nil)
	tracker := NewWriterTracker(cfg, store)
	tracker.RegisterHooks(hooks)

	if cfgErr := tracker.ConfigError(); cfgErr == nil || !strings.Contains(cfgErr.Error(), EnvReviewMode) {
		t.Fatalf("erwartete sichtbaren ConfigError zu %s, bekam: %v", EnvReviewMode, cfgErr)
	}

	ctx := WithTaskID(context.Background(), "broken-cfg-task")
	_, _ = hooks.InvokeContext(ctx, "llm.complete", func(_ context.Context, _ *core.Call) (any, error) {
		return llm.Response{Provider: "openai", Model: "gpt-5.4"}, nil
	}, llm.Response{Provider: "openai", Model: "gpt-5.4"}, llm.Request{
		Provider: llm.Provider{Name: "openai"},
		Model:    "gpt-5.4",
	})

	snap := tracker.Snapshot("broken-cfg-task")
	if snap.ConfigError == "" {
		t.Fatal("Snapshot.ConfigError muss bei fehlerhafter Konfiguration gesetzt sein")
	}
	if !slices.Equal(snap.WriterVendors, []string{VendorUnknown}) {
		t.Fatalf("bei fehlerhafter Config darf kein Default-Fallback greifen: WriterVendors=%v, erwartet [unknown]", snap.WriterVendors)
	}
	if res := CheckVendorIndependence(snap.WriterVendors, VendorGoogle); res.Independent || !res.Open {
		t.Fatalf("Unabhängigkeit muss bei fehlerhafter Config fail-loud offen bleiben: %+v", res)
	}

	// Gültige Konfiguration wird einmalig geladen/gecacht und nicht bei jedem Hook neu geparst.
	t.Setenv(EnvReviewMode, "")
	if err := tracker.ReloadConfig(); err != nil {
		t.Fatalf("ReloadConfig mit gültiger Konfiguration fehlgeschlagen: %v", err)
	}
	if tracker.ConfigError() != nil {
		t.Fatalf("unerwarteter ConfigError nach gültigem ReloadConfig: %v", tracker.ConfigError())
	}

	// Nachträgliche Änderung von S0LITE_REVIEW_MODE beeinflusst laufende Calls nicht vor ReloadConfig.
	t.Setenv(EnvReviewMode, "broken-after-load")
	ctxCached := WithTaskID(context.Background(), "cached-cfg-task")
	_, _ = hooks.InvokeContext(ctxCached, "llm.complete", func(_ context.Context, _ *core.Call) (any, error) {
		return llm.Response{Provider: "openai", Model: "gpt-5.4"}, nil
	}, llm.Response{Provider: "openai", Model: "gpt-5.4"}, llm.Request{
		Provider: llm.Provider{Name: "openai"},
		Model:    "gpt-5.4",
	})

	cachedSnap := tracker.Snapshot("cached-cfg-task")
	if !slices.Equal(cachedSnap.WriterVendors, []string{"custom-vendor"}) {
		t.Fatalf("gecachte Overrides müssen greifen: WriterVendors=%v, erwartet [custom-vendor]", cachedSnap.WriterVendors)
	}
	if err := tracker.ReloadConfig(); err == nil {
		t.Fatal("ReloadConfig hätte ungültige Env-Änderung fail-closed melden müssen")
	}
}

func TestWriterTracker_SnapshotFallsBackToSessionID(t *testing.T) {
	tr := NewWriterTracker(nil, nil)
	tr.SetActiveTaskID("session-123")
	tr.recordCall("session-123", "gemini-oauth", "gemini-4-neon", false)

	snap := tr.Snapshot("custom-task-id")
	if len(snap.WriterVendors) != 1 || snap.WriterVendors[0] != "google" {
		t.Fatalf("expected fallback writerVendors=[google], got %#v", snap.WriterVendors)
	}
}

// WithTaskID bindet eine Session-/Task-ID an ctx für das Writer-Tracking.
func WithTaskID(ctx context.Context, taskID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(taskID)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, taskIDContextKey{}, trimmed)
}
