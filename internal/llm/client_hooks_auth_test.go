package llm

import (
	"context"

	"encoding/json"
	"errors"

	"io"
	"net/http"
	"net/http/httptest"

	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
)

func TestClientHooksAPIModelsFetchCallingAndPluginDisable(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("HOME", filepath.Join(t.TempDir(), "user"))
	t.Setenv("S0LITE_HOME", home)

	var gotFetchHdr string
	var gotModelsPath atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotFetchHdr = r.Header.Get("X-Fetch-Hook")
		switch r.URL.Path {
		case "/models":
			gotModelsPath.Store(true)
			_, _ = io.WriteString(w, `{"data":[{"id":"fallback-model"}]}`)
		case "/custom":
			_, _ = io.WriteString(w, `{"ok":true}`)
		case "/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"ping\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	cfg, err := core.NewConfigWithHooks(t.TempDir(), "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	k := core.NewKernel(cfg, hooks, cmds, plugins, nil)

	var callingNames []string
	hooks.After("llm.calling", 0, func(c *core.Call) error {
		if len(c.Args) > 0 {
			if s, ok := c.Args[0].(string); ok && s != "" {
				callingNames = append(callingNames, s)
			}
		}
		return nil
	})

	plugins.RegisterBundled(core.Plugin{
		Name: "acme/hook-test",
		InitWith: func(reg *core.PluginRegistrar) {
			reg.Before("llm.fetch", 0, func(c *core.Call) error {
				if req, ok := c.Args[0].(*http.Request); ok && req != nil {
					req.Header.Set("X-Fetch-Hook", "active")
				}
				return nil
			})
			reg.Before("llm.models", 0, func(c *core.Call) error {
				if p, ok := c.Args[0].(Provider); ok && p.EffectiveAPI() == "hooked" {
					c.SetResult([]string{"hooked-a", "hooked-b"})
				}
				return nil
			})
			reg.Before("llm.api", 0, func(c *core.Call) error {
				apiName, _ := c.Args[0].(string)
				if apiName != "hooked" {
					return nil
				}
				c.SetResult(APIFunc(func(ctx context.Context, client *Client, req Request) (Response, error) {
					resp, err := client.Fetch(ctx, req.Provider, http.MethodPost, "custom", map[string]any{"hi": 1}, nil)
					if err != nil {
						return Response{}, err
					}
					_ = resp.Body.Close()
					client.Calling(ctx, "demo_tool")
					return Response{
						Message:  Message{Role: "assistant", Content: "from-hooked-api"},
						Model:    req.Model,
						Provider: req.Provider.Name,
					}, nil
				}))
				return nil
			})
		},
	})
	if err := k.Configure(nil); err != nil {
		t.Fatal(err)
	}

	client := NewClient(cfg, hooks, srv.Client())
	prov := Provider{Name: "hookprov", URL: srv.URL, Key: "", HasKey: true, API: "hooked"}

	// 1. Aktives Plugin: llm.models, llm.api, llm.fetch und llm.Calling()/llm.calling greifen.
	models, err := client.Models(context.Background(), prov)
	if err != nil {
		t.Fatalf("Models Fehler: %v", err)
	}
	if !slices.Equal(models, []string{"hooked-a", "hooked-b"}) || gotModelsPath.Load() {
		t.Fatalf("llm.models Hook unerwartet: models=%v gotModelsPath=%v", models, gotModelsPath.Load())
	}

	resp, err := client.Complete(context.Background(), Request{
		Provider: prov,
		Model:    "hooked-a",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Complete(hooked) Fehler: %v", err)
	}
	if resp.Message.Text() != "from-hooked-api" || gotFetchHdr != "active" {
		t.Fatalf("Complete(hooked) unerwartet: text=%q hdr=%q", resp.Message.Text(), gotFetchHdr)
	}
	if !slices.Equal(callingNames, []string{"demo_tool"}) {
		t.Fatalf("llm.calling unerwartet: %v", callingNames)
	}

	// Auch ChatAPI meldet llm.Calling() bei Tool-Call-Deltas.
	callingNames = nil
	if _, err := client.Complete(context.Background(), Request{
		Provider: Provider{Name: "chatprov", URL: srv.URL, Key: "", HasKey: true, API: "chat"},
		Model:    "m",
		Messages: []Message{{Role: "user", Content: "hi"}},
	}); err != nil {
		t.Fatalf("ChatAPI Complete Fehler: %v", err)
	}
	if !slices.Equal(callingNames, []string{"ping"}) {
		t.Fatalf("ChatAPI llm.calling unerwartet: %v", callingNames)
	}

	// 2. Deaktiviertes Plugin: Hooks (llm.api, llm.models, llm.fetch) greifen nicht mehr.
	if err := cfg.Save(map[string]any{"plugins": map[string]any{"acme/hook-test": false}}, true); err != nil {
		t.Fatal(err)
	}
	if err := k.Configure(nil); err != nil {
		t.Fatal(err)
	}

	gotFetchHdr = ""
	if _, err := client.Complete(context.Background(), Request{
		Provider: prov,
		Model:    "hooked-a",
		Messages: []Message{{Role: "user", Content: "hi"}},
	}); err == nil || !strings.Contains(err.Error(), "unbekannte Provider-API") {
		t.Fatalf("Deaktivierte llm.api hätte Fehler liefern müssen, bekam %v", err)
	}

	modelsAfter, err := client.Models(context.Background(), prov)
	if err != nil {
		t.Fatalf("Models nach Deaktivierung Fehler: %v", err)
	}
	if !slices.Equal(modelsAfter, []string{"fallback-model"}) || gotFetchHdr != "" {
		t.Fatalf("Nach Deaktivierung unerwartet: models=%v hdr=%q", modelsAfter, gotFetchHdr)
	}
}

func TestClientCompleteInvokesAfterHookOnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"message":"bad image"}}`, http.StatusBadRequest)
	}))
	defer srv.Close()

	hooks := core.NewHookRegistry()
	var afterCalls int
	var gotErr error
	var gotResp Response
	var gotModel string
	hooks.After("llm.complete", 0, func(call *core.Call) error {
		afterCalls++
		gotErr = call.Err
		if resp, ok := call.Result.(Response); ok {
			gotResp = resp
		}
		if len(call.Args) > 1 {
			if req, ok := call.Args[1].(Request); ok {
				gotModel = req.Model
			}
		}
		return nil
	})

	client := NewClient(nil, hooks, nil)
	_, err := client.Complete(context.Background(), Request{
		Provider: Provider{Name: "errprov", URL: srv.URL, HasKey: true, API: "chat"},
		Model:    "m-err",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if err == nil {
		t.Fatal("Complete hätte HTTP-400-Fehler liefern müssen")
	}
	if afterCalls != 1 {
		t.Fatalf("After(llm.complete) Aufrufe = %d, erwartet 1", afterCalls)
	}
	if gotErr == nil || !strings.Contains(gotErr.Error(), "bad image") {
		t.Fatalf("call.Err im After-Hook = %v, erwartet 'bad image'", gotErr)
	}
	if gotResp.Message.Text() != "" || len(gotResp.Message.ToolCalls) != 0 {
		t.Fatalf("erwartete leere Response im Fehlerfall, bekam %+v", gotResp)
	}
	if gotModel != "m-err" {
		t.Fatalf("erwartete prepared Request mit Model m-err, bekam %q", gotModel)
	}
}

func isSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		isHex := (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')
		if !isHex {
			return false
		}
	}
	return true
}

func TestRateLimitEvidenceCloneAndHelpers(t *testing.T) {
	var nilEv *RateLimitEvidence
	if nilEv.Clone() != nil {
		t.Fatal("nil.Clone() muss nil liefern")
	}

	var nilRL *RateLimits
	if nilRL.RemainingPct() != nil || !nilRL.ResetAt().IsZero() {
		t.Fatal("nil RateLimits muss nil RemainingPct und zero ResetAt liefern")
	}

	observed := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	rl := &RateLimits{
		Provider: "anthropic",
		Model:    "claude-sonnet-4-6",
		FiveHour: &RateLimitWindow{
			UsedPercent:   20,
			WindowMinutes: 300,
			ResetAt:       1792500000,
			Label:         "5h",
		},
		Secondary: &RateLimitWindow{
			UsedPercent:   90,
			WindowMinutes: 7 * 24 * 60,
			ResetAt:       1793000000,
			Label:         "Wk",
		},
		SecondaryLabel: "Wk",
	}
	rl.PopulateEvidence(observed, 0, "anthropic-headers", "https://api.anthropic.com/v1/messages", "hash-1", "")
	if rl.Evidence == nil {
		t.Fatal("PopulateEvidence muss Evidence setzen")
	}
	if rl.Evidence.MaxAgeSeconds != 120 {
		t.Fatalf("MaxAgeSeconds = %d, erwartet 120", rl.Evidence.MaxAgeSeconds)
	}
	if !rl.Evidence.ObservedAt.Equal(observed) {
		t.Fatalf("ObservedAt = %v, erwartet %v", rl.Evidence.ObservedAt, observed)
	}
	if rl.Evidence.RemainingPct == nil || *rl.Evidence.RemainingPct != 10 {
		t.Fatalf("RemainingPct = %v, erwartet 10 (engstes Fenster Secondary 90%% used)", rl.Evidence.RemainingPct)
	}
	wantReset := time.Unix(1793000000, 0).UTC()
	if !rl.Evidence.ResetAt.Equal(wantReset) {
		t.Fatalf("ResetAt = %v, erwartet %v", rl.Evidence.ResetAt, wantReset)
	}
	if rl.Evidence.Model != "claude-sonnet-4-6" {
		t.Fatalf("Evidence.Model = %q, erwartet claude-sonnet-4-6", rl.Evidence.Model)
	}

	// Tiefe Kopie ohne Veränderung von ObservedAt oder Aliasing von RemainingPct.
	cloned := rl.Clone()
	if cloned == nil || cloned.Evidence == nil || cloned.Evidence == rl.Evidence {
		t.Fatal("Clone() muss Evidence tief kopieren")
	}
	if !cloned.Evidence.ObservedAt.Equal(observed) {
		t.Fatalf("Clone() darf ObservedAt nicht verändern: %v != %v", cloned.Evidence.ObservedAt, observed)
	}
	*cloned.Evidence.RemainingPct = 99
	if *rl.Evidence.RemainingPct != 10 {
		t.Fatalf("Mutation von cloned.Evidence.RemainingPct hat Original verändert: %v", *rl.Evidence.RemainingPct)
	}

	// JSON-Roundtrip inklusive evidence-Feld.
	encoded, err := json.Marshal(rl)
	if err != nil {
		t.Fatalf("Marshal(RateLimits) Fehler: %v", err)
	}
	if !strings.Contains(string(encoded), `"evidence":{`) {
		t.Fatalf("JSON-Serialisierung muss evidence enthalten: %s", encoded)
	}
	var decoded RateLimits
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("Unmarshal(RateLimits) Fehler: %v", err)
	}
	if decoded.Evidence == nil || !decoded.Evidence.ObservedAt.Equal(observed) || decoded.Evidence.RemainingPct == nil || *decoded.Evidence.RemainingPct != 10 {
		t.Fatalf("JSON-Roundtrip Evidence unerwartet: %+v", decoded.Evidence)
	}

	// Übernutzung (>100%) wird auf 0% verbleibend geklemmt.
	over := &RateLimits{
		FiveHour: &RateLimitWindow{UsedPercent: 105, ResetAt: 1792500000},
	}
	if rem := over.RemainingPct(); rem == nil || *rem != 0 {
		t.Fatalf("Übernutzung >100%% muss RemainingPct=0 liefern, bekam %v", rem)
	}
}

func TestCheckAuthReadyFallbackAndHook(t *testing.T) {
	hooks := core.NewHookRegistry()
	failHTTP := &http.Client{
		Transport: authReadyTestRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
			t.Fatal("CheckAuthReady darf niemals Netzwerkaufrufe ausführen")
			return nil, errors.New("unexpected network call")
		}),
	}
	client := NewClient(nil, hooks, failHTTP)

	// 1. Explizit leerer Key (ollama) -> available, mode none.
	ollamaRes := client.CheckAuthReady(context.Background(), Provider{
		Name:   "ollama",
		URL:    "http://localhost:11434/v1",
		Key:    "",
		HasKey: true,
	})
	if ollamaRes.Status != AuthStatusAvailable || ollamaRes.Mode != AuthModeNone {
		t.Fatalf("ollama Readiness unerwartet: %+v", ollamaRes)
	}
	if !isSHA256Hex(ollamaRes.AuthContextHash) {
		t.Fatalf("AuthContextHash ist kein SHA-256-Hex-Digest: %q", ollamaRes.AuthContextHash)
	}

	// 2. Fehlende Env-Variable -> excluded, mode api-key.
	t.Setenv("OPENAI_API_KEY", "")
	excludedRes := client.CheckAuthReady(context.Background(), Provider{
		Name: "openai",
		URL:  "https://api.openai.com/v1",
	})
	if excludedRes.Status != AuthStatusExcluded || excludedRes.Mode != AuthModeAPIKey {
		t.Fatalf("Fehlender API-Key Readiness unerwartet: %+v", excludedRes)
	}
	if !isSHA256Hex(excludedRes.AuthContextHash) {
		t.Fatalf("AuthContextHash ist kein SHA-256-Hex-Digest: %q", excludedRes.AuthContextHash)
	}

	// 3. Gesetzte Env-Variable -> available, mode api-key, Hash deterministisch & geheimnisfrei.
	const secretKey = "sk-super-secret-openai-value-123"
	t.Setenv("OPENAI_API_KEY", secretKey)
	availRes1 := client.CheckAuthReady(context.Background(), Provider{
		Name: "openai",
		URL:  "https://api.openai.com/v1",
	})
	availRes2 := client.CheckAuthReady(context.Background(), Provider{
		Name: "openai",
		URL:  "https://api.openai.com/v1",
	})
	if availRes1.Status != AuthStatusAvailable || availRes1.Mode != AuthModeAPIKey {
		t.Fatalf("Gesetzter API-Key Readiness unerwartet: %+v", availRes1)
	}
	if !isSHA256Hex(availRes1.AuthContextHash) || availRes1.AuthContextHash != availRes2.AuthContextHash {
		t.Fatalf("AuthContextHash muss deterministischer SHA-256-Hex-Digest sein: %q vs %q", availRes1.AuthContextHash, availRes2.AuthContextHash)
	}
	if strings.Contains(availRes1.AuthContextHash, secretKey) || strings.Contains(availRes1.Reason, secretKey) {
		t.Fatal("AuthReadiness darf niemals Klartext-Secrets enthalten")
	}
	if availRes1.AuthContextHash == excludedRes.AuthContextHash {
		t.Fatal("AuthContextHash muss sich bei vorhandenem vs. fehlendem Secret unterscheiden")
	}

	// 4. Expliziter nicht-leerer Auth-Header -> available, mode api-key.
	const hdrSecret = "Bearer hdr-secret-token-xyz"
	hdrRes := client.CheckAuthReady(context.Background(), Provider{
		Name:    "custom-hdr",
		URL:     "https://custom.example/v1",
		Key:     "$MISSING_CUSTOM_HDR_KEY",
		Headers: map[string]string{"Authorization": hdrSecret},
	})
	if hdrRes.Status != AuthStatusAvailable || hdrRes.Mode != AuthModeAPIKey {
		t.Fatalf("Expliziter Auth-Header Readiness unerwartet: %+v", hdrRes)
	}
	if !isSHA256Hex(hdrRes.AuthContextHash) || strings.Contains(hdrRes.AuthContextHash, "hdr-secret-token-xyz") || strings.Contains(hdrRes.Reason, "hdr-secret-token-xyz") {
		t.Fatalf("Auth-Header Readiness darf kein Klartext-Secret leaken: %+v", hdrRes)
	}

	// Unaufgelöste $VAR im Header zählt nicht als verfügbar.
	t.Setenv("MISSING_CUSTOM_HDR_KEY", "")
	unsetHdrRes := client.CheckAuthReady(context.Background(), Provider{
		Name:    "custom-hdr",
		URL:     "https://custom.example/v1",
		Key:     "$MISSING_CUSTOM_HDR_KEY",
		Headers: map[string]string{"Authorization": "$MISSING_CUSTOM_HDR_KEY"},
	})
	if unsetHdrRes.Status != AuthStatusExcluded || unsetHdrRes.Mode != AuthModeAPIKey {
		t.Fatalf("Unaufgelöster Auth-Header muss excluded liefern: %+v", unsetHdrRes)
	}

	// 5. Hook llm.auth_ready mit Args (Provider, *bool handled, *AuthReadiness, *Client) und *handled-Respekt.
	var secondHookSawHandled bool
	hooks.Before("llm.auth_ready", 0, func(c *core.Call) error {
		prov, ok := c.Args[0].(Provider)
		if !ok || prov.Name != "hooked" {
			return nil
		}
		handled := c.Args[1].(*bool)
		out := c.Args[2].(*AuthReadiness)
		if gotClient, ok := c.Args[3].(*Client); !ok || gotClient != client {
			t.Fatalf("4. Hook-Arg *Client unerwartet: %#v", c.Args[3])
		}
		*handled = true
		*out = AuthReadiness{
			Status:          AuthStatusUnknown,
			Mode:            AuthModeOAuth,
			Reason:          "custom-hook",
			AuthContextHash: BuildAuthContextHash(prov.Name, prov.EffectiveAPI(), prov.URL, AuthModeOAuth, "custom", "ref"),
		}
		return nil
	})
	hooks.Before("llm.auth_ready", 10, func(c *core.Call) error {
		if handled, ok := c.Args[1].(*bool); ok && handled != nil && *handled {
			secondHookSawHandled = true
			return nil
		}
		return nil
	})

	hookRes := client.CheckAuthReady(context.Background(), Provider{Name: "hooked", URL: "https://hooked.example/v1"})
	if hookRes.Status != AuthStatusUnknown || hookRes.Mode != AuthModeOAuth || hookRes.Reason != "custom-hook" {
		t.Fatalf("llm.auth_ready Hook-Ergebnis unerwartet: %+v", hookRes)
	}
	if !secondHookSawHandled {
		t.Fatal("Nachfolgender Hook hätte *handled == true sehen müssen")
	}

	// 6. DefaultClient Wrapper CheckAuthReady.
	defRes := DefaultClient.CheckAuthReady(context.Background(), Provider{
		Name:   "local-default-check",
		URL:    "http://localhost:11434/v1",
		Key:    "",
		HasKey: true,
	})
	if defRes.Status != AuthStatusAvailable || defRes.Mode != AuthModeNone {
		t.Fatalf("DefaultClient CheckAuthReady unerwartet: %+v", defRes)
	}
}

type authReadyTestRoundTripFunc func(*http.Request) (*http.Response, error)

func (f authReadyTestRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
