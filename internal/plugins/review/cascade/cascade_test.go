package cascade

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

type fakeNetErr struct {
	msg     string
	timeout bool
}

func (e fakeNetErr) Error() string   { return e.msg }
func (e fakeNetErr) Timeout() bool   { return e.timeout }
func (e fakeNetErr) Temporary() bool { return true }

var _ net.Error = fakeNetErr{}

func newCascadeTestSelector(t *testing.T, cfg Config, now time.Time) (*CascadeSelector, *core.HookRegistry) {
	t.Helper()
	hooks := core.NewHookRegistry()
	coreCfg, err := core.NewConfigWithHooks(t.TempDir(), "", hooks)
	if err != nil {
		t.Fatalf("NewConfigWithHooks Fehler: %v", err)
	}
	client := llm.NewClient(coreCfg, hooks, nil)
	sel := &CascadeSelector{
		Config:     cfg,
		CoreConfig: coreCfg,
		Client:     client,
		Hooks:      hooks,
		Now:        func() time.Time { return now },
	}
	return sel, hooks
}

func registerStaticAuthReady(hooks *core.HookRegistry, statuses map[string]llm.AuthReadiness) {
	hooks.Before(core.HookLLMAuthReady, 0, func(call *core.Call) error {
		return llm.HandleAuthReadyHook(
			call,
			func(p llm.Provider) bool { _, ok := statuses[p.Name]; return ok },
			func(p llm.Provider, _ *llm.Client) llm.AuthReadiness { return statuses[p.Name] },
		)
	})
}

func TestCascadeAuthReadyAndVendorIndependenceOpenAIClaude(t *testing.T) {
	now := time.Date(2026, 12, 18, 2, 0, 0, 0, time.UTC)
	cfg := DefaultConfig()
	cfg.Cascade = []string{"anthropic-direct", "gemini-oauth", "openai-gpt"}

	sel, hooks := newCascadeTestSelector(t, cfg, now)
	registerStaticAuthReady(hooks, map[string]llm.AuthReadiness{
		"anthropic-direct": {
			Status:          llm.AuthStatusAvailable,
			Mode:            llm.AuthModeAPIKey,
			AuthContextHash: "hash-anth",
		},
		"gemini-oauth": {
			Status:          llm.AuthStatusExcluded,
			Mode:            llm.AuthModeOAuth,
			Reason:          "keine OAuth-Credentials",
			AuthContextHash: "hash-gem",
		},
		"openai-gpt": {
			Status:          llm.AuthStatusUnknown,
			Mode:            llm.AuthModeOAuth,
			Reason:          "Access-Token abgelaufen, Refresh-Token vorhanden",
			AuthContextHash: "hash-oai",
		},
	})

	// Writer lief mit openai + claude-sonnet-5 -> effektiver Writer-Vendor ist "anthropic" (Stufe 3)!
	writerRes := ResolveVendor(cfg, "openai", "claude-sonnet-5")
	if writerRes.Vendor != VendorAnthropic {
		t.Fatalf("erwartete anthropic für openai+claude-sonnet-5, bekam %+v", writerRes)
	}

	candidates := []CascadeCandidate{
		{
			Name:     "anthropic-direct",
			Provider: llm.Provider{Name: "anthropic-direct", URL: "https://api.anthropic.com/v1", API: "anthropic"},
			Model:    "claude-opus-4",
		},
		{
			Name:     "gemini-oauth",
			Provider: llm.Provider{Name: "gemini-oauth", URL: "https://generativelanguage.googleapis.com/v1beta", API: "gemini"},
			Model:    "gemini-2.5-pro",
		},
		{
			Name:     "openai-gpt",
			Provider: llm.Provider{Name: "openai-gpt", URL: "https://api.openai.com/v1", API: "chat"},
			Model:    "gpt-5.4",
		},
	}

	var invoked []string
	sel.Invoke = func(_ context.Context, cand CascadeCandidate) (CascadeInvokeResult, error) {
		invoked = append(invoked, cand.Name)
		return CascadeInvokeResult{
			Response: llm.Response{Provider: cand.Provider.Name, Model: cand.Model},
			Verdict:  VerdictErfuellt,
		}, nil
	}

	res, err := sel.SelectAndRun(context.Background(), CascadeRequest{
		Stage:         Stage2,
		WriterVendors: []string{writerRes.Vendor},
		WriterModels:  []string{"claude-sonnet-5"},
		Candidates:    candidates,
	})
	if err != nil {
		t.Fatalf("SelectAndRun unerwarteter Fehler: %v", err)
	}
	if res.Selected == nil || res.Selected.Candidate != "openai-gpt" {
		t.Fatalf("erwartete Auswahl openai-gpt (auth=unknown wird versucht), bekam %+v", res.Selected)
	}
	if !slices.Equal(invoked, []string{"openai-gpt"}) {
		t.Fatalf("erwartete genau 1 Invoke auf openai-gpt, bekam %v", invoked)
	}
	if len(res.CandidatesTried) != 3 {
		t.Fatalf("erwartete 3 Einträge in CandidatesTried, bekam %d: %+v", len(res.CandidatesTried), res.CandidatesTried)
	}
	if res.CandidatesTried[0].Outcome != CandidateNotIndependent {
		t.Fatalf("anthropic-direct muss wegen anthropic-Writer als not_independent ausscheiden: %+v", res.CandidatesTried[0])
	}
	if res.CandidatesTried[1].Outcome != CandidateExcludedAuth {
		t.Fatalf("gemini-oauth muss als excluded_auth ausscheiden: %+v", res.CandidatesTried[1])
	}
	if res.CandidatesTried[2].Outcome != CandidateSucceeded {
		t.Fatalf("openai-gpt muss succeeded sein: %+v", res.CandidatesTried[2])
	}
}

func TestEvaluateRateLimitEvidenceAllBranches(t *testing.T) {
	now := time.Date(2026, 12, 18, 3, 0, 0, 0, time.UTC)
	target := RateLimitTarget{
		Endpoint:        "https://api.anthropic.com/v1/messages",
		AuthContextHash: "hash-abc",
		Model:           "claude-sonnet-5",
	}

	validEv := func() *llm.RateLimitEvidence {
		return &llm.RateLimitEvidence{
			ObservedAt:      now.Add(-30 * time.Second),
			MaxAgeSeconds:   120,
			Source:          "anthropic-headers",
			Endpoint:        "https://api.anthropic.com/v1/messages",
			AuthContextHash: "hash-abc",
			Model:           "claude-sonnet-5",
			ResetAt:         now.Add(5 * time.Minute),
			RemainingPct:    new(0.0),
		}
	}

	// 1. Frische, passende Evidenz mit RemainingPct == 0 -> limit (Ausschluss).
	ass := EvaluateRateLimitEvidence(validEv(), target, now, 120)
	if ass.Status != RateLimitStatusLimit || !ass.Excluded {
		t.Fatalf("frische erschöpfte Evidenz muss limit/excluded liefern, bekam %+v", ass)
	}

	// 2. Frische, passende Evidenz mit RemainingPct > 0 -> available.
	availEv := validEv()
	availEv.RemainingPct = new(42.5)
	assAvail := EvaluateRateLimitEvidence(availEv, target, now, 120)
	if assAvail.Status != RateLimitStatusAvailable || assAvail.Excluded {
		t.Fatalf("Evidenz mit Restkapazität muss available sein, bekam %+v", assAvail)
	}

	// 3. Genau auf MaxAgeSeconds (120s) ist noch gültig; 121s -> unknown!
	edgeAgeEv := validEv()
	edgeAgeEv.ObservedAt = now.Add(-120 * time.Second)
	if got := EvaluateRateLimitEvidence(edgeAgeEv, target, now, 120); got.Status != RateLimitStatusLimit {
		t.Fatalf("exakt MaxAgeSeconds (120s) muss noch gelten, bekam %+v", got)
	}
	expiredAgeEv := validEv()
	expiredAgeEv.ObservedAt = now.Add(-121 * time.Second)
	if got := EvaluateRateLimitEvidence(expiredAgeEv, target, now, 120); got.Status != RateLimitStatusUnknown || got.Excluded {
		t.Fatalf("abgelaufenes MaxAgeSeconds muss unknown ohne Ausschluss liefern, bekam %+v", got)
	}

	// 4. Überschrittenes bzw. erreichtes ResetAt (now >= ResetAt) -> unknown!
	atResetEv := validEv()
	atResetEv.ResetAt = now
	if got := EvaluateRateLimitEvidence(atResetEv, target, now, 120); got.Status != RateLimitStatusUnknown || got.Excluded {
		t.Fatalf("now == ResetAt muss unknown liefern, bekam %+v", got)
	}
	pastResetEv := validEv()
	pastResetEv.ResetAt = now.Add(-time.Second)
	if got := EvaluateRateLimitEvidence(pastResetEv, target, now, 120); got.Status != RateLimitStatusUnknown || got.Excluded {
		t.Fatalf("now > ResetAt muss unknown liefern, bekam %+v", got)
	}

	// 5. Mismatch bei Endpoint, AuthContextHash, Model -> unknown!
	mismatchCases := []struct {
		name   string
		mutate func(*llm.RateLimitEvidence)
	}{
		{name: "endpoint-mismatch", mutate: func(e *llm.RateLimitEvidence) { e.Endpoint = "https://other.example.com/v1/messages" }},
		{name: "auth-hash-mismatch", mutate: func(e *llm.RateLimitEvidence) { e.AuthContextHash = "hash-other" }},
		{name: "model-mismatch", mutate: func(e *llm.RateLimitEvidence) { e.Model = "claude-opus-4" }},
		{name: "missing-observed-at", mutate: func(e *llm.RateLimitEvidence) { e.ObservedAt = time.Time{} }},
		{name: "missing-auth-hash", mutate: func(e *llm.RateLimitEvidence) { e.AuthContextHash = "" }},
		{name: "missing-endpoint", mutate: func(e *llm.RateLimitEvidence) { e.Endpoint = "" }},
		{name: "missing-model", mutate: func(e *llm.RateLimitEvidence) { e.Model = "" }},
		{name: "missing-remaining-pct", mutate: func(e *llm.RateLimitEvidence) { e.RemainingPct = nil }},
	}
	for _, tc := range mismatchCases {
		t.Run(tc.name, func(t *testing.T) {
			ev := validEv()
			tc.mutate(ev)
			got := EvaluateRateLimitEvidence(ev, target, now, 120)
			if got.Status != RateLimitStatusUnknown || got.Excluded {
				t.Fatalf("%s: muss unknown ohne stillen Ausschluss liefern, bekam %+v", tc.name, got)
			}
		})
	}

	// 6. Expliziter gemeinsamer Limitbereich (SharedLimitScopes) erlaubt Abgleich über Modelle/Endpoints hinweg.
	sharedTarget := RateLimitTarget{
		Endpoint:        "https://api.kimi.com/coding/v1/chat/completions",
		AuthContextHash: "hash-kimi",
		Model:           "kimi-k2.5",
		SharedLimitScopes: []SharedLimitScope{
			{
				Name:      "kimi-coding-pool",
				Models:    []string{"kimi-for-coding", "kimi-k2.5"},
				Endpoints: []string{"https://api.kimi.com/coding/v1/usages", "https://api.kimi.com/coding/v1/chat/completions"},
			},
		},
	}
	sharedEv := &llm.RateLimitEvidence{
		ObservedAt:      now.Add(-15 * time.Second),
		MaxAgeSeconds:   120,
		Source:          "kimi-usages",
		Endpoint:        "https://api.kimi.com/coding/v1/usages",
		AuthContextHash: "hash-kimi",
		Model:           "kimi-for-coding",
		ResetAt:         now.Add(10 * time.Minute),
		RemainingPct:    new(0.0),
	}
	if got := EvaluateRateLimitEvidence(sharedEv, sharedTarget, now, 120); got.Status != RateLimitStatusLimit || !got.Excluded {
		t.Fatalf("gemeinsamer Limitbereich muss erschöpftes Limit erkennen, bekam %+v", got)
	}
}

func TestCascadeHookDoesNotRefreshObservedAtAndDoesNotSilentlyExclude(t *testing.T) {
	now := time.Date(2026, 12, 18, 4, 0, 0, 0, time.UTC)
	cfg := DefaultConfig()
	sel, hooks := newCascadeTestSelector(t, cfg, now)
	registerStaticAuthReady(hooks, map[string]llm.AuthReadiness{
		"codex": {
			Status:          llm.AuthStatusAvailable,
			Mode:            llm.AuthModeOAuth,
			AuthContextHash: "hash-codex",
		},
	})

	// Abgelaufene Evidence (180s alt > 120s MaxAgeSeconds) darf durch den Hook-Abruf nicht erneuert werden.
	staleObservedAt := now.Add(-180 * time.Second)
	cachedLimits := &llm.RateLimits{
		Provider: "codex",
		Model:    "gpt-5.4",
		Evidence: &llm.RateLimitEvidence{
			ObservedAt:      staleObservedAt,
			MaxAgeSeconds:   120,
			Source:          "codex-headers",
			Endpoint:        "https://chatgpt.com/backend-api/codex/responses",
			AuthContextHash: "hash-codex",
			Model:           "gpt-5.4",
			RemainingPct:    new(0.0),
		},
	}

	hooks.Before("llm.rate_limits", 0, func(call *core.Call) error {
		if len(call.Args) > 2 {
			if handled, ok := call.Args[2].(*bool); ok && handled != nil {
				*handled = true
			}
		}
		call.SetResult(cachedLimits)
		return nil
	})

	var invoked atomic.Int32
	sel.Invoke = func(_ context.Context, cand CascadeCandidate) (CascadeInvokeResult, error) {
		invoked.Add(1)
		return CascadeInvokeResult{
			Response: llm.Response{Provider: cand.Provider.Name, Model: cand.Model},
			Verdict:  VerdictErfuellt,
		}, nil
	}

	res, err := sel.SelectAndRun(context.Background(), CascadeRequest{
		Stage:         Stage2,
		WriterVendors: []string{VendorAnthropic},
		Candidates: []CascadeCandidate{
			{
				Name:     "codex",
				Provider: llm.Provider{Name: "codex", URL: "https://chatgpt.com/backend-api/codex", API: "codex"},
				Model:    "gpt-5.4",
			},
		},
	})
	if err != nil {
		t.Fatalf("SelectAndRun Fehler: %v", err)
	}
	if !cachedLimits.Evidence.ObservedAt.Equal(staleObservedAt) {
		t.Fatalf("ObservedAt wurde durch Hook-Abruf mutiert: got %v, want %v", cachedLimits.Evidence.ObservedAt, staleObservedAt)
	}
	if res.Selected == nil || invoked.Load() != 1 {
		t.Fatalf("abgelaufene Evidenz muss status=unknown liefern und darf Kandidaten nicht still ausschließen: %+v", res)
	}
	if res.CandidatesTried[0].RateLimitStatus != RateLimitStatusUnknown {
		t.Fatalf("RateLimitStatus=%q, erwartet unknown", res.CandidatesTried[0].RateLimitStatus)
	}
}

func TestCascadeSeparateCandidateAndTotalTimeouts(t *testing.T) {
	now := time.Date(2026, 12, 18, 5, 0, 0, 0, time.UTC)
	cfg := DefaultConfig() // CandidateTimeoutSeconds=120, TotalTimeoutSeconds=300
	sel, hooks := newCascadeTestSelector(t, cfg, now)
	registerStaticAuthReady(hooks, map[string]llm.AuthReadiness{
		"codex":     {Status: llm.AuthStatusAvailable, AuthContextHash: "h1"},
		"anthropic": {Status: llm.AuthStatusAvailable, AuthContextHash: "h2"},
		"gemini":    {Status: llm.AuthStatusAvailable, AuthContextHash: "h3"},
	})

	candidates := []CascadeCandidate{
		{Name: "codex", Provider: llm.Provider{Name: "codex", URL: "https://chatgpt.com/backend-api/codex", API: "codex"}, Model: "gpt-5.4"},
		{Name: "anthropic", Provider: llm.Provider{Name: "anthropic", URL: "https://api.anthropic.com/v1", API: "anthropic"}, Model: "claude-sonnet-5"},
		{Name: "gemini", Provider: llm.Provider{Name: "gemini", URL: "https://generativelanguage.googleapis.com/v1beta", API: "gemini"}, Model: "gemini-2.5-pro"},
	}

	// 1. Verifikation der getrennten Budgets (300s gesamt, 120s je Kandidat):
	//    Kandidat 1 (codex) läuft in sein 120s-Kandidaten-Timeout, totalCtx bleibt aktiv -> Kandidat 2 (anthropic) gewinnt!
	var recordedTimeouts []time.Duration

	sel.WithTimeout = func(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
		recordedTimeouts = append(recordedTimeouts, d)
		return context.WithCancel(parent)
	}

	sel.Invoke = func(_ context.Context, cand CascadeCandidate) (CascadeInvokeResult, error) {
		if cand.Name == "codex" {
			return CascadeInvokeResult{}, context.DeadlineExceeded
		}
		return CascadeInvokeResult{
			Response: llm.Response{Provider: cand.Provider.Name, Model: cand.Model},
			Verdict:  VerdictErfuellt,
		}, nil
	}

	res, err := sel.SelectAndRun(context.Background(), CascadeRequest{
		Stage:         Stage2,
		WriterVendors: []string{VendorMoonshot},
		Candidates:    candidates,
	})
	if err != nil {
		t.Fatalf("SelectAndRun Fehler: %v", err)
	}
	if len(recordedTimeouts) != 3 {
		t.Fatalf("erwartete 1 Total-Timeout + 2 Kandidaten-Timeouts, bekam %v", recordedTimeouts)
	}
	if recordedTimeouts[0] != 300*time.Second || recordedTimeouts[1] != 120*time.Second || recordedTimeouts[2] != 120*time.Second {
		t.Fatalf("unerwartete Timeout-Budgets: %v (erwartet [300s 120s 120s])", recordedTimeouts)
	}
	if res.Selected == nil || res.Selected.Candidate != "anthropic" {
		t.Fatalf("nach Kandidaten-Timeout von codex muss anthropic gewählt werden, bekam %+v", res.Selected)
	}
	if res.CandidatesTried[0].Outcome != CandidateTimeout {
		t.Fatalf("codex muss Outcome timeout haben, bekam %+v", res.CandidatesTried[0])
	}

	// 2. Ablauf von totalTimeoutSeconds während Kandidat 2 lässt Kandidat 3 ungeprüft (untried)
	//    und schließt limitSelfReview strikt aus.
	sel.WithTimeout = func(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
		if d == 300*time.Second {
			return context.WithTimeout(parent, 150*time.Millisecond)
		}
		return context.WithTimeout(parent, d)
	}
	sel.Invoke = func(ctx context.Context, cand CascadeCandidate) (CascadeInvokeResult, error) {
		if cand.Name == "codex" {
			return CascadeInvokeResult{}, &llm.HTTPError{StatusCode: http.StatusTooManyRequests, Body: "429"}
		}
		<-ctx.Done()
		return CascadeInvokeResult{}, ctx.Err()
	}

	resTotal, err := sel.SelectAndRun(context.Background(), CascadeRequest{
		Stage:         Stage2,
		WriterVendors: []string{VendorMoonshot},
		Candidates:    candidates,
	})
	if err != nil {
		t.Fatalf("SelectAndRun(TotalTimeout) Fehler: %v", err)
	}
	if resTotal.Selected != nil {
		t.Fatalf("bei TotalTimeout darf kein Kandidat gewählt werden, bekam %+v", resTotal.Selected)
	}
	if len(resTotal.CandidatesTried) != 3 {
		t.Fatalf("erwartete 3 Einträge (limit, timeout, untried), bekam %+v", resTotal.CandidatesTried)
	}
	if resTotal.CandidatesTried[0].Outcome != CandidateLimit ||
		resTotal.CandidatesTried[1].Outcome != CandidateTimeout ||
		resTotal.CandidatesTried[2].Outcome != CandidateUntried ||
		resTotal.CandidatesTried[2].Checked {
		t.Fatalf("unerwartete CandidatesTried nach TotalTimeout: %+v", resTotal.CandidatesTried)
	}
	if resTotal.LimitSelfReview.Allowed {
		t.Fatalf("limitSelfReview muss bei timeout/untried strikt ausgeschlossen sein: %+v", resTotal.LimitSelfReview)
	}
}

func TestCascadeLimitSelfReviewRules(t *testing.T) {
	now := time.Date(2026, 12, 18, 6, 0, 0, 0, time.UTC)
	cfg := DefaultConfig()

	candidates := []CascadeCandidate{
		{Name: "writer-codex", Provider: llm.Provider{Name: "codex", URL: "https://chatgpt.com/backend-api/codex", API: "codex"}, Model: "gpt-5.4"},
		{Name: "anthropic", Provider: llm.Provider{Name: "anthropic", URL: "https://api.anthropic.com/v1", API: "anthropic"}, Model: "claude-sonnet-5"},
		{Name: "gemini", Provider: llm.Provider{Name: "gemini", URL: "https://generativelanguage.googleapis.com/v1beta", API: "gemini"}, Model: "gemini-2.5-pro"},
		{Name: "kimi", Provider: llm.Provider{Name: "kimi", URL: "https://api.kimi.com/coding/v1", API: "chat"}, Model: "kimi-for-coding"},
		{Name: "deepseek-off", Provider: llm.Provider{Name: "deepseek", URL: "https://api.deepseek.com/v1", API: "chat"}, Model: "deepseek-chat", Inactive: true},
	}

	// Positivfall in Stufe 2:
	// - writer-codex: gleicher Vendor (not_independent)
	// - anthropic: frische RateLimitEvidence -> limit
	// - gemini: excluded_auth via CheckAuthReady
	// - kimi: unsupported_trigger (ErrUnsupportedTrigger)
	// - deepseek-off: inaktiv
	sel, hooks := newCascadeTestSelector(t, cfg, now)
	registerStaticAuthReady(hooks, map[string]llm.AuthReadiness{
		"codex":     {Status: llm.AuthStatusAvailable, AuthContextHash: "h-codex"},
		"anthropic": {Status: llm.AuthStatusAvailable, AuthContextHash: "h-anth"},
		"gemini":    {Status: llm.AuthStatusExcluded, Reason: "kein Login", AuthContextHash: "h-gem"},
		"kimi":      {Status: llm.AuthStatusAvailable, AuthContextHash: "h-kimi"},
	})
	sel.Invoke = func(_ context.Context, cand CascadeCandidate) (CascadeInvokeResult, error) {
		if cand.Name == "kimi" {
			return CascadeInvokeResult{}, ErrUnsupportedTrigger
		}
		return CascadeInvokeResult{}, errors.New("unerwarteter Aufruf")
	}

	freshLimit := &llm.RateLimitEvidence{
		ObservedAt:      now.Add(-10 * time.Second),
		MaxAgeSeconds:   120,
		Source:          "anthropic-headers",
		Endpoint:        "https://api.anthropic.com/v1/messages",
		AuthContextHash: "h-anth",
		Model:           "claude-sonnet-5",
		ResetAt:         now.Add(5 * time.Minute),
		RemainingPct:    new(0.0),
	}

	resOK, err := sel.SelectAndRun(context.Background(), CascadeRequest{
		Stage:              Stage2,
		WriterVendors:      []string{VendorOpenAI},
		Candidates:         candidates,
		RateLimitEvidences: []*llm.RateLimitEvidence{freshLimit},
	})
	if err != nil {
		t.Fatalf("SelectAndRun(limitSelfReview OK) Fehler: %v", err)
	}
	if !resOK.LimitSelfReview.Allowed || resOK.LimitSelfReview.LimitCount != 1 {
		t.Fatalf("limitSelfReview muss in Stufe 2 erlaubt sein: %+v (tried=%+v)", resOK.LimitSelfReview, resOK.CandidatesTried)
	}

	// Negativfall 1: In Stufe 3 strikt verboten, auch wenn alle anderen Kandidaten per 429 ausscheiden!
	selStage3, hooks3 := newCascadeTestSelector(t, cfg, now)
	registerStaticAuthReady(hooks3, map[string]llm.AuthReadiness{
		"anthropic": {Status: llm.AuthStatusAvailable, AuthContextHash: "h-anth"},
		"gemini":    {Status: llm.AuthStatusAvailable, AuthContextHash: "h-gem"},
	})
	selStage3.Invoke = func(_ context.Context, _ CascadeCandidate) (CascadeInvokeResult, error) {
		return CascadeInvokeResult{}, &llm.HTTPError{StatusCode: http.StatusTooManyRequests, Body: "rate limit"}
	}
	resStage3, err := selStage3.SelectAndRun(context.Background(), CascadeRequest{
		Stage:         Stage3,
		WriterVendors: []string{VendorOpenAI},
		Candidates:    candidates[1:3],
	})
	if err != nil {
		t.Fatalf("SelectAndRun(Stage3) Fehler: %v", err)
	}
	if resStage3.LimitSelfReview.Allowed {
		t.Fatalf("limitSelfReview darf in Stufe 3 niemals zulässig sein: %+v", resStage3.LimitSelfReview)
	}

	// Negativfall 2: Netzwerkfehler (einer mit limit, einer mit network_error) -> verweigert!
	selNet, hooksNet := newCascadeTestSelector(t, cfg, now)
	registerStaticAuthReady(hooksNet, map[string]llm.AuthReadiness{
		"anthropic": {Status: llm.AuthStatusAvailable, AuthContextHash: "h-anth"},
		"gemini":    {Status: llm.AuthStatusAvailable, AuthContextHash: "h-gem"},
	})
	selNet.Invoke = func(_ context.Context, cand CascadeCandidate) (CascadeInvokeResult, error) {
		if cand.Name == "anthropic" {
			return CascadeInvokeResult{}, &llm.HTTPError{StatusCode: http.StatusTooManyRequests, Body: "429"}
		}
		return CascadeInvokeResult{}, fakeNetErr{msg: "connection reset", timeout: false}
	}
	resNet, err := selNet.SelectAndRun(context.Background(), CascadeRequest{
		Stage:         Stage2,
		WriterVendors: []string{VendorOpenAI},
		Candidates:    candidates[1:3],
	})
	if err != nil {
		t.Fatalf("SelectAndRun(network_error) Fehler: %v", err)
	}
	if resNet.LimitSelfReview.Allowed || resNet.CandidatesTried[1].Outcome != CandidateNetworkError {
		t.Fatalf("Netzwerkfehler muss limitSelfReview ausschließen: %+v / %+v", resNet.LimitSelfReview, resNet.CandidatesTried)
	}

	// Negativfall 3: Direkte Prüfung der Ausschließungsgründe in EvaluateLimitSelfReview.
	baseTried := []CandidateAttempt{
		{Candidate: "anthropic", Provider: "anthropic", Model: "claude-sonnet-5", Active: true, Checked: true, Independent: true, Outcome: CandidateLimit},
		{Candidate: "gemini", Provider: "gemini", Model: "gemini-2.5-pro", Active: true, Checked: true, Independent: true, Outcome: CandidateExcludedAuth},
	}

	denyCases := []struct {
		name          string
		stage         Stage
		writerVendors []string
		candidates    []CascadeCandidate
		tried         []CandidateAttempt
	}{
		{
			name:          "stage-1",
			stage:         Stage1,
			writerVendors: []string{VendorOpenAI},
			tried:         baseTried,
		},
		{
			name:          "empty-writer-vendors",
			stage:         Stage2,
			writerVendors: nil,
			tried:         baseTried,
		},
		{
			name:          "unknown-writer-vendor",
			stage:         Stage2,
			writerVendors: []string{VendorUnknown},
			tried:         baseTried,
		},
		{
			name:          "timeout-in-tried",
			stage:         Stage2,
			writerVendors: []string{VendorOpenAI},
			tried: append(slices.Clone(baseTried), CandidateAttempt{
				Candidate: "kimi", Provider: "kimi", Model: "kimi-k2.5", Active: true, Checked: true, Independent: true, Outcome: CandidateTimeout,
			}),
		},
		{
			name:          "generic-error-in-tried",
			stage:         Stage2,
			writerVendors: []string{VendorOpenAI},
			tried: append(slices.Clone(baseTried), CandidateAttempt{
				Candidate: "kimi", Provider: "kimi", Model: "kimi-k2.5", Active: true, Checked: true, Independent: true, Outcome: CandidateError, ErrorCode: "http_5xx",
			}),
		},
		{
			name:          "eof-network-error-in-tried",
			stage:         Stage2,
			writerVendors: []string{VendorOpenAI},
			tried: append(slices.Clone(baseTried), CandidateAttempt{
				Candidate: "kimi", Provider: "kimi", Model: "kimi-k2.5", Active: true, Checked: true, Independent: true, Outcome: CandidateNetworkError,
			}),
		},
		{
			name:          "untried-in-tried",
			stage:         Stage2,
			writerVendors: []string{VendorOpenAI},
			tried: append(slices.Clone(baseTried), CandidateAttempt{
				Candidate: "kimi", Provider: "kimi", Model: "kimi-k2.5", Active: true, Checked: false, Independent: true, Outcome: CandidateUntried,
			}),
		},
		{
			name:          "missing-active-candidate",
			stage:         Stage2,
			writerVendors: []string{VendorOpenAI},
			candidates:    candidates[1:4],
			tried:         baseTried,
		},
		{
			name:          "zero-limit-failures",
			stage:         Stage2,
			writerVendors: []string{VendorOpenAI},
			tried: []CandidateAttempt{
				{Candidate: "anthropic", Provider: "anthropic", Model: "claude-sonnet-5", Active: true, Checked: true, Independent: true, Outcome: CandidateExcludedAuth},
				{Candidate: "gemini", Provider: "gemini", Model: "gemini-2.5-pro", Active: true, Checked: true, Independent: true, Outcome: CandidateUnsupportedTrigger},
			},
		},
	}

	for _, tc := range denyCases {
		t.Run(tc.name, func(t *testing.T) {
			dec := EvaluateLimitSelfReview(tc.stage, tc.writerVendors, tc.candidates, tc.tried, cfg)
			if dec.Allowed {
				t.Fatalf("%s: limitSelfReview hätte verweigert werden müssen: %+v", tc.name, dec)
			}
		})
	}
}

func TestCascadeSameVendorDifferentModelFallbackAndErrorClassification(t *testing.T) {
	now := time.Date(2026, 12, 18, 7, 0, 0, 0, time.UTC)
	cfg := DefaultConfig()
	sel, hooks := newCascadeTestSelector(t, cfg, now)
	registerStaticAuthReady(hooks, map[string]llm.AuthReadiness{
		"codex":     {Status: llm.AuthStatusAvailable, AuthContextHash: "h-codex"},
		"anthropic": {Status: llm.AuthStatusAvailable, AuthContextHash: "h-anth"},
	})

	sel.Invoke = func(_ context.Context, cand CascadeCandidate) (CascadeInvokeResult, error) {
		if cand.Name == "anthropic" {
			return CascadeInvokeResult{}, &llm.HTTPError{StatusCode: http.StatusTooManyRequests, Body: "limit"}
		}
		return CascadeInvokeResult{
			Response: llm.Response{Provider: cand.Provider.Name, Model: cand.Model},
			Verdict:  VerdictErfuellt,
		}, nil
	}

	// In Stufe 2 darf codex mit anderem Modell (o3 != gpt-5.4) einspringen, nachdem anthropic per 429 ausfiel.
	res, err := sel.SelectAndRun(context.Background(), CascadeRequest{
		Stage:                         Stage2,
		WriterVendors:                 []string{VendorOpenAI},
		WriterModels:                  []string{"gpt-5.4"},
		AllowSameVendorDifferentModel: true,
		Candidates: []CascadeCandidate{
			{Name: "codex", Provider: llm.Provider{Name: "codex", URL: "https://chatgpt.com/backend-api/codex", API: "codex"}, Model: "o3"},
			{Name: "anthropic", Provider: llm.Provider{Name: "anthropic", URL: "https://api.anthropic.com/v1", API: "anthropic"}, Model: "claude-sonnet-5"},
		},
	})
	if err != nil {
		t.Fatalf("SelectAndRun(SameVendorDifferentModel) Fehler: %v", err)
	}
	if res.Selected == nil || res.Selected.Candidate != "codex" || !res.UsedSameVendorDifferentModel {
		t.Fatalf("erwartete Fallback-Auswahl codex (o3) mit UsedSameVendorDifferentModel=true, bekam %+v", res)
	}

	// Fehlerklassifikation direkt prüfen:
	if out, _ := ClassifyCandidateError(io.EOF, nil, nil); out != CandidateNetworkError {
		t.Fatalf("io.EOF muss network_error sein, bekam %q", out)
	}
	if out, _ := ClassifyCandidateError(&llm.HTTPError{StatusCode: http.StatusTooManyRequests}, nil, nil); out != CandidateLimit {
		t.Fatalf("HTTP 429 muss limit sein, bekam %q", out)
	}
	if out, _ := ClassifyCandidateError(&llm.HTTPError{StatusCode: http.StatusInternalServerError}, nil, nil); out != CandidateError {
		t.Fatalf("HTTP 500 muss error sein, bekam %q", out)
	}
	if out, _ := ClassifyCandidateError(fakeNetErr{msg: "i/o timeout", timeout: true}, nil, nil); out != CandidateTimeout {
		t.Fatalf("Timeout-net.Error muss timeout sein, bekam %q", out)
	}
}

func TestEvaluateRateLimitEvidenceMaxAgeCap(t *testing.T) {
	now := time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC)
	target := RateLimitTarget{
		Endpoint:        "https://api.anthropic.com/v1/messages",
		AuthContextHash: "hash-cap",
		Model:           "claude-sonnet-5",
	}

	// Große ev.MaxAgeSeconds (3600s) darf konfiguriertes RateLimitMaxAgeSeconds (120s) nicht aushebeln.
	oversizedEv := &llm.RateLimitEvidence{
		ObservedAt:      now.Add(-180 * time.Second),
		MaxAgeSeconds:   3600,
		Source:          "anthropic-headers",
		Endpoint:        target.Endpoint,
		AuthContextHash: target.AuthContextHash,
		Model:           target.Model,
		ResetAt:         now.Add(10 * time.Minute),
		RemainingPct:    new(0.0),
	}
	if got := EvaluateRateLimitEvidence(oversizedEv, target, now, 120); got.Status != RateLimitStatusUnknown || got.Excluded {
		t.Fatalf("ev.MaxAgeSeconds=3600 darf Konfigurationslimit 120s nicht überschreiben, bekam %+v", got)
	}

	// Strengeres ev.MaxAgeSeconds (60s < 120s) bleibt wirksam.
	stricterEv := oversizedEv.Clone()
	stricterEv.ObservedAt = now.Add(-90 * time.Second)
	stricterEv.MaxAgeSeconds = 60
	if got := EvaluateRateLimitEvidence(stricterEv, target, now, 120); got.Status != RateLimitStatusUnknown || got.Excluded {
		t.Fatalf("strengeres ev.MaxAgeSeconds=60 muss greifen, bekam %+v", got)
	}

	// Fehlende ev.MaxAgeSeconds (0) fällt auf defaultMaxAgeSeconds (90s) zurück.
	fallbackEv := oversizedEv.Clone()
	fallbackEv.ObservedAt = now.Add(-90 * time.Second)
	fallbackEv.MaxAgeSeconds = 0
	if got := EvaluateRateLimitEvidence(fallbackEv, target, now, 90); got.Status != RateLimitStatusLimit || !got.Excluded {
		t.Fatalf("exakt auf defaultMaxAgeSeconds=90 muss Limit greifen, bekam %+v", got)
	}
	fallbackEv.ObservedAt = now.Add(-91 * time.Second)
	if got := EvaluateRateLimitEvidence(fallbackEv, target, now, 90); got.Status != RateLimitStatusUnknown || got.Excluded {
		t.Fatalf("jenseits defaultMaxAgeSeconds=90 muss unknown gelten, bekam %+v", got)
	}
}

func TestCascadeLimitSelfReviewIgnoresSameVendorFallback(t *testing.T) {
	now := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	cfg := DefaultConfig()

	candidates := []CascadeCandidate{
		{Name: "codex-o3", Provider: llm.Provider{Name: "codex", URL: "https://chatgpt.com/backend-api/codex", API: "codex"}, Model: "o3"},
		{Name: "anthropic", Provider: llm.Provider{Name: "anthropic", URL: "https://api.anthropic.com/v1", API: "anthropic"}, Model: "claude-sonnet-5"},
	}

	// Fall 1: anthropic scheidet mit excluded_auth aus, danach fällt Same-Vendor-Fallback codex/o3 in Pass 2 mit 429 aus.
	// Kein Kandidat eines anderen Vendors schied mit limit aus -> limitSelfReview MUSS verweigert werden.
	sel, hooks := newCascadeTestSelector(t, cfg, now)
	registerStaticAuthReady(hooks, map[string]llm.AuthReadiness{
		"codex":     {Status: llm.AuthStatusAvailable, AuthContextHash: "h-codex"},
		"anthropic": {Status: llm.AuthStatusExcluded, Reason: "kein API-Key", AuthContextHash: "h-anth"},
	})
	sel.Invoke = func(_ context.Context, cand CascadeCandidate) (CascadeInvokeResult, error) {
		if cand.Name == "codex-o3" {
			return CascadeInvokeResult{}, &llm.HTTPError{StatusCode: http.StatusTooManyRequests, Body: "429"}
		}
		return CascadeInvokeResult{}, errors.New("unerwarteter Aufruf")
	}

	res, err := sel.SelectAndRun(context.Background(), CascadeRequest{
		Stage:                         Stage2,
		WriterVendors:                 []string{VendorOpenAI},
		WriterModels:                  []string{"gpt-5.4"},
		AllowSameVendorDifferentModel: true,
		Candidates:                    candidates,
	})
	if err != nil {
		t.Fatalf("SelectAndRun(SameVendorFallback 429) Fehler: %v", err)
	}
	if res.Selected != nil {
		t.Fatalf("erwartete keine Auswahl, bekam %+v", res.Selected)
	}
	if res.LimitSelfReview.Allowed || res.LimitSelfReview.LimitCount != 0 {
		t.Fatalf("Same-Vendor-Fallback mit 429 darf limitSelfReview nicht zulassen: %+v (tried=%+v)", res.LimitSelfReview, res.CandidatesTried)
	}

	// Fall 2: anthropic (anderer Vendor) fällt mit 429 aus, Same-Vendor-Fallback codex/o3 ebenfalls mit 429.
	// limitSelfReview ist zulässig, aber limitCount darf nur den unabhängigen Vendor zählen (1, nicht 2).
	selBoth, hooksBoth := newCascadeTestSelector(t, cfg, now)
	registerStaticAuthReady(hooksBoth, map[string]llm.AuthReadiness{
		"codex":     {Status: llm.AuthStatusAvailable, AuthContextHash: "h-codex"},
		"anthropic": {Status: llm.AuthStatusAvailable, AuthContextHash: "h-anth"},
	})
	selBoth.Invoke = func(_ context.Context, _ CascadeCandidate) (CascadeInvokeResult, error) {
		return CascadeInvokeResult{}, &llm.HTTPError{StatusCode: http.StatusTooManyRequests, Body: "429"}
	}

	resBoth, err := selBoth.SelectAndRun(context.Background(), CascadeRequest{
		Stage:                         Stage2,
		WriterVendors:                 []string{VendorOpenAI},
		WriterModels:                  []string{"gpt-5.4"},
		AllowSameVendorDifferentModel: true,
		Candidates:                    candidates,
	})
	if err != nil {
		t.Fatalf("SelectAndRun(Independent+SameVendor 429) Fehler: %v", err)
	}
	if !resBoth.LimitSelfReview.Allowed || resBoth.LimitSelfReview.LimitCount != 1 {
		t.Fatalf("erwartete Allowed=true mit LimitCount=1 (nur unabhängiger Vendor), bekam %+v", resBoth.LimitSelfReview)
	}
}

func TestCascadeLimitSelfReviewOpenIndependenceReason(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	cfg := DefaultConfig()

	candidates := []CascadeCandidate{
		{Name: "anthropic", Provider: llm.Provider{Name: "anthropic", URL: "https://api.anthropic.com/v1", API: "anthropic"}, Model: "claude-sonnet-5"},
		{Name: "unknown-agg", Provider: llm.Provider{Name: "openrouter", URL: "https://openrouter.ai/api/v1", API: "chat"}, Model: "acme/proprietary-model"},
	}

	sel, hooks := newCascadeTestSelector(t, cfg, now)
	registerStaticAuthReady(hooks, map[string]llm.AuthReadiness{
		"anthropic": {Status: llm.AuthStatusAvailable, AuthContextHash: "h-anth"},
	})
	sel.Invoke = func(_ context.Context, _ CascadeCandidate) (CascadeInvokeResult, error) {
		return CascadeInvokeResult{}, &llm.HTTPError{StatusCode: http.StatusTooManyRequests, Body: "429"}
	}

	res, err := sel.SelectAndRun(context.Background(), CascadeRequest{
		Stage:         Stage2,
		WriterVendors: []string{VendorOpenAI},
		Candidates:    candidates,
	})
	if err != nil {
		t.Fatalf("SelectAndRun(OpenIndependence) Fehler: %v", err)
	}
	if res.LimitSelfReview.Allowed {
		t.Fatalf("offene Unabhängigkeit muss limitSelfReview fail-closed verweigern: %+v", res.LimitSelfReview)
	}
	if !strings.Contains(res.LimitSelfReview.Reason, "Unabhängigkeit") || !strings.Contains(res.LimitSelfReview.Reason, "offen") {
		t.Fatalf("Begründung muss offene Unabhängigkeit benennen, bekam %q", res.LimitSelfReview.Reason)
	}
	if strings.Contains(res.LimitSelfReview.Reason, "wurde nicht geprüft") {
		t.Fatalf("Begründung darf nicht irreführend 'wurde nicht geprüft' melden, bekam %q", res.LimitSelfReview.Reason)
	}

	// Direktaufruf von EvaluateLimitSelfReview ohne Eintrag des unbekannten Kandidaten in candidatesTried:
	decDirect := EvaluateLimitSelfReview(
		Stage2,
		[]string{VendorOpenAI},
		candidates,
		[]CandidateAttempt{
			{Candidate: "anthropic", Provider: "anthropic", Model: "claude-sonnet-5", Vendor: VendorAnthropic, Active: true, Checked: true, Independent: true, Outcome: CandidateLimit},
		},
		cfg,
	)
	if decDirect.Allowed {
		t.Fatalf("direkte Prüfung mit unbekanntem Vendor muss fail-closed verweigern: %+v", decDirect)
	}
	if !strings.Contains(decDirect.Reason, "Unabhängigkeit") || !strings.Contains(decDirect.Reason, "offen") || strings.Contains(decDirect.Reason, "wurde nicht geprüft") {
		t.Fatalf("direkte Prüfung muss offene Unabhängigkeit klar begründen, bekam %q", decDirect.Reason)
	}
}

func TestCascadeAuthReadyTimeoutDeniesLimitSelfReview(t *testing.T) {
	now := time.Date(2026, 12, 18, 11, 0, 0, 0, time.UTC)
	cfg := DefaultConfig()

	candidates := []CascadeCandidate{
		{Name: "anthropic", Provider: llm.Provider{Name: "anthropic", URL: "https://api.anthropic.com/v1", API: "anthropic"}, Model: "claude-sonnet-5"},
		{Name: "gemini", Provider: llm.Provider{Name: "gemini", URL: "https://generativelanguage.googleapis.com/v1beta", API: "gemini"}, Model: "gemini-2.5-pro"},
	}

	// Fall 1: Gesamt-Timeout läuft während CheckAuthReady des letzten Kandidaten ab ->
	// Kandidat muss als timeout (nicht excluded_auth) erfasst werden und limitSelfReview ausschließen.
	selTotal, hooksTotal := newCascadeTestSelector(t, cfg, now)
	hooksTotal.Before("llm.auth_ready", 0, func(call *core.Call) error {
		prov, ok := call.Args[0].(llm.Provider)
		if !ok {
			return nil
		}
		if prov.Name == "gemini" {
			<-call.Context.Done()
			return call.Context.Err()
		}
		ar := llm.AuthReadiness{Status: llm.AuthStatusAvailable, AuthContextHash: "h-anth"}
		if handled, ok := call.Args[1].(*bool); ok && handled != nil {
			*handled = true
		}
		if out, ok := call.Args[2].(*llm.AuthReadiness); ok && out != nil {
			*out = ar
		}
		call.SetResult(ar)
		return nil
	})
	selTotal.WithTimeout = func(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
		if d == 300*time.Second {
			return context.WithTimeout(parent, 60*time.Millisecond)
		}
		return context.WithTimeout(parent, d)
	}
	selTotal.Invoke = func(_ context.Context, _ CascadeCandidate) (CascadeInvokeResult, error) {
		return CascadeInvokeResult{}, &llm.HTTPError{StatusCode: http.StatusTooManyRequests, Body: "429"}
	}

	resTotal, err := selTotal.SelectAndRun(context.Background(), CascadeRequest{
		Stage:         Stage2,
		WriterVendors: []string{VendorOpenAI},
		Candidates:    candidates,
	})
	if err != nil {
		t.Fatalf("SelectAndRun(AuthReady TotalTimeout) Fehler: %v", err)
	}
	if len(resTotal.CandidatesTried) != 2 {
		t.Fatalf("erwartete 2 Einträge in CandidatesTried, bekam %+v", resTotal.CandidatesTried)
	}
	if resTotal.CandidatesTried[0].Outcome != CandidateLimit {
		t.Fatalf("anthropic muss limit sein, bekam %+v", resTotal.CandidatesTried[0])
	}
	if resTotal.CandidatesTried[1].Outcome != CandidateTimeout {
		t.Fatalf("gemini muss bei TotalTimeout während CheckAuthReady als timeout (nicht excluded_auth) gelten, bekam %+v", resTotal.CandidatesTried[1])
	}
	if resTotal.LimitSelfReview.Allowed {
		t.Fatalf("limitSelfReview darf bei AuthReady-Timeout nicht zulässig sein: %+v", resTotal.LimitSelfReview)
	}

	// Fall 2: Kandidaten-Timeout läuft während CheckAuthReady des ersten Kandidaten ab,
	// Gesamt-Timeout bleibt aktiv -> Kaskade wechselt zum nächsten Kandidaten.
	selCand, hooksCand := newCascadeTestSelector(t, cfg, now)
	hooksCand.Before("llm.auth_ready", 0, func(call *core.Call) error {
		prov, ok := call.Args[0].(llm.Provider)
		if !ok {
			return nil
		}
		if prov.Name == "anthropic" {
			<-call.Context.Done()
			return call.Context.Err()
		}
		ar := llm.AuthReadiness{Status: llm.AuthStatusAvailable, AuthContextHash: "h-gem"}
		if handled, ok := call.Args[1].(*bool); ok && handled != nil {
			*handled = true
		}
		if out, ok := call.Args[2].(*llm.AuthReadiness); ok && out != nil {
			*out = ar
		}
		call.SetResult(ar)
		return nil
	})
	selCand.WithTimeout = func(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
		if d == 120*time.Second {
			return context.WithTimeout(parent, 60*time.Millisecond)
		}
		return context.WithTimeout(parent, d)
	}
	selCand.Invoke = func(_ context.Context, cand CascadeCandidate) (CascadeInvokeResult, error) {
		return CascadeInvokeResult{
			Response: llm.Response{Provider: cand.Provider.Name, Model: cand.Model},
			Verdict:  VerdictErfuellt,
		}, nil
	}

	resCand, err := selCand.SelectAndRun(context.Background(), CascadeRequest{
		Stage:         Stage2,
		WriterVendors: []string{VendorOpenAI},
		Candidates:    candidates,
	})
	if err != nil {
		t.Fatalf("SelectAndRun(AuthReady CandidateTimeout) Fehler: %v", err)
	}
	if resCand.Selected == nil || resCand.Selected.Candidate != "gemini" {
		t.Fatalf("nach Kandidaten-Timeout in CheckAuthReady muss gemini gewählt werden, bekam %+v", resCand.Selected)
	}
	if len(resCand.CandidatesTried) != 2 || resCand.CandidatesTried[0].Outcome != CandidateTimeout {
		t.Fatalf("anthropic muss als timeout erfasst werden, bekam %+v", resCand.CandidatesTried)
	}
}

func TestApplyTieredReasoning(t *testing.T) {
	mk := func(r string) []CascadeCandidate {
		return []CascadeCandidate{{Name: "c1", Reasoning: r}}
	}

	// Re-Review Stage 2 ohne criticalGlobs: high/xhigh -> medium
	c := mk("high")
	ApplyTieredReasoning(c, 2, 2, false)
	if c[0].Reasoning != "medium" {
		t.Fatalf("expected medium for round=2 stage=2 critical=false, got %q", c[0].Reasoning)
	}
	c = mk("xhigh")
	ApplyTieredReasoning(c, 3, 2, false)
	if c[0].Reasoning != "medium" {
		t.Fatalf("expected medium for xhigh round=3 stage=2 critical=false, got %q", c[0].Reasoning)
	}

	// Erstlauf, Stage 3 oder criticalGlobs: unverändert high
	for _, tc := range []struct {
		round    int
		stage    int
		critical bool
	}{
		{1, 2, false},
		{2, 2, true},
		{2, 3, false},
	} {
		c := mk("high")
		ApplyTieredReasoning(c, tc.round, tc.stage, tc.critical)
		if c[0].Reasoning != "high" {
			t.Fatalf("expected high for %+v, got %q", tc, c[0].Reasoning)
		}
	}

	// Niedrigere/leere Werte bleiben unverändert
	for _, r := range []string{"", "low", "medium"} {
		c := mk(r)
		ApplyTieredReasoning(c, 2, 2, false)
		if c[0].Reasoning != r {
			t.Fatalf("expected %q to stay unchanged, got %q", r, c[0].Reasoning)
		}
	}
}

// ClassifyCandidateError klassifiziert einen Ausführungsfehler deterministisch für candidatesTried.
func ClassifyCandidateError(err error, candCtx, totalCtx context.Context) (CandidateOutcome, string) {
	var candErr, totalErr error
	if candCtx != nil {
		candErr = candCtx.Err()
	}
	if totalCtx != nil {
		totalErr = totalCtx.Err()
	}
	return classifyCandidateFailure(err, candErr, totalErr)
}

func TestEffectiveCandidateEndpoint(t *testing.T) {
	base := "https://generativelanguage.googleapis.com/v1beta"
	cases := []struct {
		name  string
		prov  llm.Provider
		model string
		want  string
	}{
		{
			name:  "anthropic",
			prov:  llm.Provider{URL: "https://api.anthropic.com/v1", API: "anthropic"},
			model: "claude-opus-4",
			want:  "https://api.anthropic.com/v1/messages",
		},
		{
			name:  "responses",
			prov:  llm.Provider{URL: "https://api.openai.com/v1", API: "responses"},
			model: "gpt-5.4",
			want:  "https://api.openai.com/v1/responses",
		},
		{
			name:  "gemini",
			prov:  llm.Provider{URL: base, API: "gemini"},
			model: "models/gemini-2.5-pro",
			want:  base + "/models/gemini-2.5-pro:streamGenerateContent?alt=sse",
		},
		{
			name:  "google-interactions",
			prov:  llm.Provider{URL: base, API: "google-interactions"},
			model: "gemini-2.5-pro",
			want:  base + "/interactions:createPerUserQuota",
		},
		{
			name:  "default-chat-completions",
			prov:  llm.Provider{URL: "https://api.openai.com/v1", API: "chat"},
			model: "gpt-5.4",
			want:  "https://api.openai.com/v1/chat/completions",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := EffectiveCandidateEndpoint(tc.prov, tc.model); got != tc.want {
				t.Fatalf("EffectiveCandidateEndpoint(%q, %q) = %q, erwartet %q", tc.prov.EffectiveAPI(), tc.model, got, tc.want)
			}
		})
	}
}
