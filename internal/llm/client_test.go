package llm

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
)

func TestMessagePlainAndContentParts(t *testing.T) {
	orig := []Message{
		{
			Role:    "user",
			Content: "Hallo",
			Extras:  map[string]any{"trace": "abc"},
		},
		{
			Role: "user",
			Content: []ContentPart{
				{Type: "text", Text: "Siehe Bild"},
				{Type: "image_url", ImageURL: &ImageURL{URL: "https://example.com/a.png", Detail: "high"}},
			},
			Extras: map[string]any{"llm.reasoning": "secret"},
		},
		{
			Role: "assistant",
			ToolCalls: []ToolCall{
				{ID: "call_1", Type: "function", Function: ToolCallFunction{Name: "terminal", Arguments: `{"command":"ls"}`}},
			},
			Extras: map[string]any{"llm.reasoning": "denkprozess"},
		},
	}

	plain := Plain(orig)
	if len(plain) != len(orig) {
		t.Fatalf("Plain Länge = %d, erwartet %d", len(plain), len(orig))
	}
	for i := range plain {
		if plain[i].Extras != nil {
			t.Fatalf("plain[%d].Extras = %#v, erwartet nil", i, plain[i].Extras)
		}
		if orig[i].Extras == nil {
			t.Fatalf("orig[%d].Extras wurde mutiert", i)
		}
	}

	// Mutation der Kopie darf Original nicht verändern.
	plain[2].ToolCalls[0].Function.Name = "changed"
	if orig[2].ToolCalls[0].Function.Name != "terminal" {
		t.Fatalf("Original-ToolCall wurde durch Plain-Kopie mutiert")
	}
	parts := plain[1].Parts()
	if len(parts) != 2 || parts[1].ImageURL == nil || parts[1].ImageURL.Detail != "high" {
		t.Fatalf("ContentParts unerwartet: %#v", parts)
	}

	encoded, err := json.Marshal(plain)
	if err != nil {
		t.Fatalf("Marshal(plain) Fehler: %v", err)
	}
	if strings.Contains(string(encoded), "_extras") {
		t.Fatalf("Plain-JSON darf kein _extras enthalten: %s", encoded)
	}

	var roundTrip []Message
	if err := json.Unmarshal(encoded, &roundTrip); err != nil {
		t.Fatalf("Unmarshal Fehler: %v", err)
	}
	if _, ok := roundTrip[1].Content.([]ContentPart); !ok {
		t.Fatalf("roundTrip[1].Content Typ = %T, erwartet []ContentPart", roundTrip[1].Content)
	}
}

func TestProviderKeyDefaultsAndPresetsMerge(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("HOME", filepath.Join(t.TempDir(), "user"))
	t.Setenv("S0LITE_HOME", home)

	globalRoot := filepath.Join(home, "config", ".s0lite")
	if err := os.MkdirAll(globalRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalRoot, "config.json"), []byte(`{
		"providers": {
			"custom-plugin": {
				"url": "https://override.example/v1",
				"body": {"temperature": 0.2}
			}
		}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	hooks := core.NewHookRegistry()
	presets := NewPresetRegistry()
	presets.Register(Provider{
		Name:        "custom-plugin",
		Title:       "Custom Plugin",
		Description: "Plugin-Provider",
		URL:         "https://default.example/v1",
		API:         "chat",
		Placement:   "first",
		Body:        map[string]any{"temperature": 0.9, "top_p": 0.8},
		Headers:     map[string]string{"X-Plugin": "yes"},
		Reasoning:   ReasoningConfig{Field: "reasoning/effort", Levels: []string{"low", "high"}},
	})
	presets.RegisterHooks(hooks)

	cfg, err := core.NewConfig(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetHookRegistry(hooks)
	if err := cfg.Reload(); err != nil {
		t.Fatal(err)
	}

	cp, ok := ProviderFromConfig(cfg, "custom-plugin")
	if !ok {
		t.Fatal("Preset-Provider custom-plugin fehlt nach core.config.load")
	}
	if cp.URL != "https://override.example/v1" {
		t.Fatalf("URL = %q, config.json muss Preset überschreiben", cp.URL)
	}
	if cp.Title != "Custom Plugin" || cp.Placement != "first" || cp.EffectiveAPI() != "chat" {
		t.Fatalf("Preset-Felder unerwartet: %#v", cp)
	}
	if cp.Body["temperature"] != 0.2 || cp.Body["top_p"] != 0.8 {
		t.Fatalf("Body-DeepMerge unerwartet: %#v", cp.Body)
	}
	if cp.EffectiveKey() != "$CUSTOM_PLUGIN_API_KEY" {
		t.Fatalf("EffectiveKey() = %q, erwartet $CUSTOM_PLUGIN_API_KEY", cp.EffectiveKey())
	}

	ollama, ok := ProviderFromConfig(cfg, "ollama")
	if !ok {
		t.Fatal("ollama Provider fehlt")
	}
	if ollama.EffectiveKey() != "" || !ollama.HasKey {
		t.Fatalf("ollama mit key=\"\" muss leeren Key liefern, bekam %q (HasKey=%v)", ollama.EffectiveKey(), ollama.HasKey)
	}

	openai, ok := ProviderFromConfig(cfg, "openai")
	if !ok {
		t.Fatal("openai Provider fehlt")
	}
	if openai.EffectiveKey() != "$OPENAI_API_KEY" {
		t.Fatalf("openai EffectiveKey() = %q, erwartet $OPENAI_API_KEY", openai.EffectiveKey())
	}

	sorted := ListProviders(cfg)
	if len(sorted) == 0 || sorted[0].Name != "custom-plugin" {
		t.Fatalf("Placement first erwartet custom-plugin zuerst, bekam %#v", sorted[0].Name)
	}
	if sorted[len(sorted)-1].Name != "custom" {
		t.Fatalf("Placement last erwartet custom zuletzt, bekam %#v", sorted[len(sorted)-1].Name)
	}
}

func TestChatAPISSEToolCallsReasoningUsageAndLeadingWhitespace(t *testing.T) {
	var capturedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" || r.Method != http.MethodPost {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &capturedBody)

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		chunks := []string{
			`: keep-alive`,
			`data: {"model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant","content":"  \n\t"}}]}`,
			`data: {"choices":[{"index":0,"delta":{"reasoning_content":"step 1; "}}]}`,
			`data: {"choices":[{"index":0,"delta":{"reasoning":"step 2"}}]}`,
			`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"type":"function","function":{"name":"term","arguments":"{\"comm"}}]}}]}`,
			`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"inal","arguments":"and\":\"ls\"}"}}]}}]}`,
			`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_custom","function":{"name":"read","arguments":"{}"}}]}}]}`,
			`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":120,"completion_tokens":30,"total_tokens":150,"prompt_tokens_details":{"cached_tokens":96}}}`,
			`data: [DONE]`,
		}
		for _, c := range chunks {
			_, _ = fmt.Fprintf(w, "%s\n\n", c)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	hooks := core.NewHookRegistry()
	client := NewClient(nil, hooks, srv.Client())

	var streamedText strings.Builder
	var streamedThink strings.Builder
	var streamedCalls []ToolCall

	resp, err := client.Complete(context.Background(), Request{
		Provider: Provider{Name: "test", URL: srv.URL, Key: "", HasKey: true},
		Model:    "gpt-test",
		Messages: []Message{
			{Role: "user", Content: "hi", Extras: map[string]any{"internal": 1}},
		},
		Tools: []ToolDef{
			{Type: "function", Function: ToolDefFunction{Name: "terminal"}},
		},
		OnText:  func(s string) { streamedText.WriteString(s) },
		OnThink: func(s string) { streamedThink.WriteString(s) },
		OnCall:  func(tc ToolCall) { streamedCalls = append(streamedCalls, tc) },
	})
	if err != nil {
		t.Fatalf("Complete Fehler: %v", err)
	}

	if capturedBody["stream"] != true {
		t.Fatalf("stream = %v, erwartet true", capturedBody["stream"])
	}
	so, _ := capturedBody["stream_options"].(map[string]any)
	if so["include_usage"] != true {
		t.Fatalf("stream_options = %#v, erwartet include_usage:true", so)
	}
	msgsJSON, _ := json.Marshal(capturedBody["messages"])
	if strings.Contains(string(msgsJSON), "_extras") {
		t.Fatalf("Gesendete Messages dürfen kein _extras enthalten: %s", msgsJSON)
	}

	if streamedText.Len() != 0 {
		t.Fatalf("Führende Whitespaces vor Tool-Calls dürfen nicht gestreamt werden, bekam %q", streamedText.String())
	}
	if resp.Message.Text() != "" {
		t.Fatalf("resp.Message.Text() = %q, erwartet \"\"", resp.Message.Text())
	}
	if streamedThink.String() != "step 1; step 2" {
		t.Fatalf("streamedThink = %q, erwartet \"step 1; step 2\"", streamedThink.String())
	}
	if got := resp.Message.Extras["llm.reasoning"]; got != "step 1; step 2" {
		t.Fatalf("Extras[\"llm.reasoning\"] = %#v, erwartet \"step 1; step 2\"", got)
	}

	if len(resp.Message.ToolCalls) != 2 {
		t.Fatalf("ToolCalls Länge = %d, erwartet 2", len(resp.Message.ToolCalls))
	}
	tc0 := resp.Message.ToolCalls[0]
	if tc0.ID == "" || tc0.Function.Name != "terminal" || tc0.Function.Arguments != `{"command":"ls"}` {
		t.Fatalf("ToolCall[0] unerwartet: %#v", tc0)
	}
	tc1 := resp.Message.ToolCalls[1]
	if tc1.ID != "call_custom" || tc1.Function.Name != "read" {
		t.Fatalf("ToolCall[1] unerwartet: %#v", tc1)
	}
	if len(streamedCalls) != 2 {
		t.Fatalf("OnCall Aufrufe = %d, erwartet 2", len(streamedCalls))
	}

	if resp.Usage.PromptTokens != 120 || resp.Usage.CompletionTokens != 30 || resp.Usage.TotalTokens != 150 || resp.Usage.CachedTokens != 96 {
		t.Fatalf("Usage unerwartet: %#v", resp.Usage)
	}
}

func TestChatAPIPromptCacheHitTokensFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":50,\"completion_tokens\":5,\"total_tokens\":55,\"prompt_cache_hit_tokens\":40}}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	client := NewClient(nil, core.NewHookRegistry(), srv.Client())
	resp, err := client.Complete(context.Background(), Request{
		Provider: Provider{Name: "deepseek", URL: srv.URL, Key: "", HasKey: true},
		Model:    "deepseek-chat",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Complete Fehler: %v", err)
	}
	if resp.Usage.CachedTokens != 40 {
		t.Fatalf("CachedTokens = %d, erwartet 40", resp.Usage.CachedTokens)
	}
}

func TestFetchEnvResolutionAuthHookAndModels(t *testing.T) {
	t.Setenv("TEST_FETCH_KEY", "secret-123")
	t.Setenv("TEST_HDR_VAL", "hdr-xyz")

	var gotAuth string
	var gotCustomHdr string
	var gotAltAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotCustomHdr = r.Header.Get("X-Session")
		gotAltAuth = r.Header.Get("X-Custom-Auth")
		if r.URL.Path == "/models" && r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"data":[{"id":"z-model"},{"id":"a-model"},{"id":"m-model"}]}`)
			return
		}
		http.Error(w, "unexpected", http.StatusNotFound)
	}))
	defer srv.Close()

	hooks := core.NewHookRegistry()
	hooks.After("llm.auth", 0, func(c *core.Call) error {
		if req, ok := c.Result.(*http.Request); ok && req != nil {
			req.Header.Set("X-Custom-Auth", "hooked")
		}
		return nil
	})
	client := NewClient(nil, hooks, srv.Client())

	prov := Provider{
		Name:    "test_fetch",
		URL:     srv.URL,
		Key:     "$TEST_FETCH_KEY",
		Headers: map[string]string{"X-Session": "$TEST_HDR_VAL"},
	}
	ids, err := client.Models(context.Background(), prov)
	if err != nil {
		t.Fatalf("Models Fehler: %v", err)
	}
	want := []string{"a-model", "m-model", "z-model"}
	if !slices.Equal(ids, want) {
		t.Fatalf("Models = %v, erwartet %v", ids, want)
	}
	if gotAuth != "Bearer secret-123" {
		t.Fatalf("Authorization = %q, erwartet Bearer secret-123", gotAuth)
	}
	if gotCustomHdr != "hdr-xyz" {
		t.Fatalf("X-Session = %q, erwartet hdr-xyz", gotCustomHdr)
	}
	if gotAltAuth != "hooked" {
		t.Fatalf("X-Custom-Auth = %q, erwartet hooked", gotAltAuth)
	}
}

func TestPatientRetryWaitsScheduleAndErrors(t *testing.T) {
	hooks := core.NewHookRegistry()
	client := NewClient(nil, hooks, nil)
	client.RetryJitter = -1
	client.MaxRetryDuration = 6 * time.Hour

	fakeNow := time.Unix(1_700_000_000, 0)
	var slept []time.Duration
	client.Now = func() time.Time { return fakeNow }
	client.Sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		fakeNow = fakeNow.Add(d)
		return nil
	}

	var waitingCalls []time.Duration
	hooks.After("llm.waiting", 0, func(c *core.Call) error {
		if len(c.Args) > 0 {
			if d, ok := c.Args[0].(time.Duration); ok {
				waitingCalls = append(waitingCalls, d)
			}
		}
		return nil
	})

	// Test 1: Stufenplan 0s -> 60s -> (bei >=15m) 300s -> (bei >=2h) 900s -> Erfolg
	attempts := 0
	res, err := client.Patient(context.Background(), func(_ context.Context) (Response, error) {
		attempts++
		switch attempts {
		case 1:
			return Response{}, &HTTPError{StatusCode: 503, Body: "busy"}
		case 2:
			return Response{}, &HTTPError{StatusCode: 429, Body: "rate limit"}
		case 3:
			fakeNow = fakeNow.Add(15 * time.Minute)
			return Response{}, &HTTPError{StatusCode: 408, Body: "timeout"}
		case 4:
			fakeNow = fakeNow.Add(2 * time.Hour)
			return Response{}, fmt.Errorf("%w: conn reset", ErrUnavailable)
		default:
			return Response{Message: Message{Role: "assistant", Content: "ok"}}, nil
		}
	})
	if err != nil {
		t.Fatalf("Patient unerwarteter Fehler: %v", err)
	}
	if res.Message.Text() != "ok" {
		t.Fatalf("Patient Ergebnis = %q, erwartet \"ok\"", res.Message.Text())
	}
	wantSleeps := []time.Duration{60 * time.Second, 300 * time.Second, 900 * time.Second}
	if !slices.Equal(slept, wantSleeps) {
		t.Fatalf("Schlafzeiten = %v, erwartet %v (1. Retry muss 0s sein)", slept, wantSleeps)
	}
	if !slices.Equal(waitingCalls, wantSleeps) {
		t.Fatalf("llm.waiting Aufrufe = %v, erwartet %v (ab 2. Fehler)", waitingCalls, wantSleeps)
	}

	// Test 2: Sofortige Fehler bei 400, 401, 404 und ErrStreamLost
	for _, tc := range []error{
		&HTTPError{StatusCode: 400, Body: "bad request"},
		&HTTPError{StatusCode: 401, Body: "unauthorized"},
		&HTTPError{StatusCode: 404, Body: "not found"},
		ErrStreamLost,
	} {
		calls := 0
		_, err := client.Patient(context.Background(), func(_ context.Context) (Response, error) {
			calls++
			return Response{}, tc
		})
		if err == nil || calls != 1 {
			t.Fatalf("Fehler %v hätte sofort nach 1 Versuch abbrechen müssen (calls=%d, err=%v)", tc, calls, err)
		}
	}

	// Test 3: Abbruch via llm.pace
	hooks.Clear("llm.pace")
	hooks.Before("llm.pace", 0, func(c *core.Call) error {
		c.SetResult(false)
		return nil
	})
	paceCalls := 0
	_, err = client.Patient(context.Background(), func(_ context.Context) (Response, error) {
		paceCalls++
		return Response{}, &HTTPError{StatusCode: 500}
	})
	if err == nil || paceCalls != 1 {
		t.Fatalf("llm.pace=false hätte nach 1 Versuch abbrechen müssen (calls=%d, err=%v)", paceCalls, err)
	}

	// Test 4: Abbruch via ctx.Cancel
	hooks.Clear("llm.pace")
	ctx, cancel := context.WithCancel(context.Background())
	client.Sleep = func(sleepCtx context.Context, _ time.Duration) error {
		cancel()
		return sleepCtx.Err()
	}
	_, err = client.Patient(ctx, func(_ context.Context) (Response, error) {
		return Response{}, &HTTPError{StatusCode: 502}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ctx.Cancel sollte context.Canceled liefern, bekam %v", err)
	}
}

func TestChatAPIStreamLostVsUnavailableBeforeFirstChunk(t *testing.T) {
	// Abbruch nach erstem Chunk -> ErrStreamLost
	lostSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"teil\"}}]}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		// Verbindung ohne finish_reason / [DONE] beenden.
	}))
	defer lostSrv.Close()

	client := NewClient(nil, core.NewHookRegistry(), lostSrv.Client())
	_, err := ChatAPI(context.Background(), client, Request{
		Provider: Provider{Name: "lost", URL: lostSrv.URL, Key: "", HasKey: true},
		Model:    "m",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if !errors.Is(err, ErrStreamLost) {
		t.Fatalf("Erwartete ErrStreamLost nach Teil-Stream, bekam %v", err)
	}

	// Leerer Stream vor erstem Token -> ErrUnavailable
	emptySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
	}))
	defer emptySrv.Close()

	_, err = ChatAPI(context.Background(), client, Request{
		Provider: Provider{Name: "empty", URL: emptySrv.URL, Key: "", HasKey: true},
		Model:    "m",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Erwartete ErrUnavailable vor erstem Token, bekam %v", err)
	}
}

func TestTextToolFallbackWithoutToolsAndConfigToolsText(t *testing.T) {
	var requestPayloads []map[string]any
	var hitCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)
		requestPayloads = append(requestPayloads, payload)

		n := hitCount.Add(1)
		if n == 1 {
			http.Error(w, `{"error":"This model does not support tools"}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		reply := "Ich starte das Tool.\n<tool_call>\n{\"name\":\"terminal\",\"arguments\":{\"command\":\"pwd\"}}\n</tool_call>"
		chunk, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{
				{"delta": map[string]any{"content": reply}, "finish_reason": "stop"},
			},
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
	}))
	defer srv.Close()

	hooks := core.NewHookRegistry()
	client := NewClient(nil, hooks, srv.Client())
	prov := Provider{Name: "no-tools-prov", URL: srv.URL, Key: "", HasKey: true}
	toolDefs := []ToolDef{
		{Type: "function", Function: ToolDefFunction{Name: "terminal", Description: "Bash"}},
	}

	var streamed strings.Builder
	var called []ToolCall
	resp, err := client.Complete(context.Background(), Request{
		Provider: prov,
		Model:    "plain-model",
		Messages: []Message{{Role: "user", Content: "wo bin ich?"}},
		Tools:    toolDefs,
		OnText:   func(s string) { streamed.WriteString(s) },
		OnCall:   func(tc ToolCall) { called = append(called, tc) },
	})
	if err != nil {
		t.Fatalf("Fallback Complete Fehler: %v", err)
	}
	if !client.WithoutTools(prov) {
		t.Fatal("Session muss Provider nach Tool-Fehler in withoutTools merken")
	}
	if len(requestPayloads) != 2 {
		t.Fatalf("Erwartete 2 HTTP-Requests (nativ + fallback), bekam %d", len(requestPayloads))
	}
	if _, hasTools := requestPayloads[0]["tools"]; !hasTools {
		t.Fatal("Erster Request hätte natives tools-Feld senden müssen")
	}
	if _, hasTools := requestPayloads[1]["tools"]; hasTools {
		t.Fatal("Fallback-Request darf kein natives tools-Feld senden")
	}
	if len(called) != 1 || called[0].Function.Name != "terminal" {
		t.Fatalf("Fallback OnCall unerwartet: %#v", called)
	}
	if len(resp.Message.ToolCalls) != 1 || resp.Message.ToolCalls[0].Function.Arguments != `{"command":"pwd"}` {
		t.Fatalf("Fallback ToolCalls unerwartet: %#v", resp.Message.ToolCalls)
	}
	if called[0].ID == "" || called[0].ID != resp.Message.ToolCalls[0].ID {
		t.Fatalf("OnCall ID (%q) stimmt nicht mit resp.Message.ToolCalls[0].ID (%q) überein", called[0].ID, resp.Message.ToolCalls[0].ID)
	}
	if strings.Contains(streamed.String(), "<tool_call>") {
		t.Fatalf("StreamFilter hätte <tool_call> unterdrücken müssen: %q", streamed.String())
	}

	// Zweiter Aufruf für denselben Provider nutzt direkt tooltext ohne nativen Fehlversuch.
	_, err = client.Complete(context.Background(), Request{
		Provider: prov,
		Model:    "plain-model",
		Messages: []Message{{Role: "user", Content: "nochmal"}},
		Tools:    toolDefs,
	})
	if err != nil {
		t.Fatalf("Zweiter Aufruf mit withoutTools Fehler: %v", err)
	}
	if len(requestPayloads) != 3 {
		t.Fatalf("Zweiter Aufruf sollte nur 1 Request senden (gesamt 3), bekam %d", len(requestPayloads))
	}
	if _, hasTools := requestPayloads[2]["tools"]; hasTools {
		t.Fatal("Request mit gemerktem withoutTools darf kein natives tools-Feld senden")
	}

	// config.tools == "text" erzwingt ebenfalls tooltext für neue Provider.
	t.Setenv("S0LITE_HOME", t.TempDir())
	cfg, err := core.NewConfig(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Save(map[string]any{"tools": "text"}, false); err != nil {
		t.Fatal(err)
	}
	var cfgPayloads []bytes.Buffer
	textOnlySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var buf bytes.Buffer
		buf.Write(raw)
		cfgPayloads = append(cfgPayloads, buf)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"fertig\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer textOnlySrv.Close()

	cfgClient := NewClient(cfg, hooks, textOnlySrv.Client())
	_, err = cfgClient.Complete(context.Background(), Request{
		Provider: Provider{Name: "text-cfg-prov", URL: textOnlySrv.URL, Key: "", HasKey: true},
		Model:    "m",
		Messages: []Message{{Role: "user", Content: "hallo"}},
		Tools:    toolDefs,
	})
	if err != nil {
		t.Fatalf("config.tools=text Complete Fehler: %v", err)
	}
	if len(cfgPayloads) != 1 || strings.Contains(cfgPayloads[0].String(), `"tools":`) {
		t.Fatalf("config.tools=text darf kein natives tools-Feld senden: %v", cfgPayloads)
	}
}

func TestHTTP501TriggersToolTextFallbackImmediately(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			http.Error(w, `{"error":"tools not supported on this endpoint"}`, http.StatusNotImplemented)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		reply := `<tool_call>{"name":"ping","arguments":{"a":1}}</tool_call><tool_call>{"name":"pong","arguments":{"b":2}}</tool_call>`
		chunk, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{
				{"delta": map[string]any{"content": reply}, "finish_reason": "stop"},
			},
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
	}))
	defer srv.Close()

	client := NewClient(nil, core.NewHookRegistry(), srv.Client())
	client.Sleep = func(_ context.Context, _ time.Duration) error {
		t.Fatal("HTTP 501 darf keinen Retry-Sleep auslösen")
		return nil
	}

	var streamedCalls []ToolCall
	prov := Provider{Name: "p501", URL: srv.URL, Key: "", HasKey: true}
	resp, err := client.Complete(context.Background(), Request{
		Provider: prov,
		Model:    "m",
		Messages: []Message{{Role: "user", Content: "test"}},
		Tools:    []ToolDef{{Type: "function", Function: ToolDefFunction{Name: "ping"}}},
		OnCall:   func(tc ToolCall) { streamedCalls = append(streamedCalls, tc) },
	})
	if err != nil {
		t.Fatalf("501 Fallback fehlgeschlagen: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("HTTP-Anfragen = %d, erwartet 2 (1x 501 + 1x tooltext)", hits.Load())
	}
	if !client.WithoutTools(prov) {
		t.Fatal("Provider muss nach 501-Tool-Fehler in withoutTools gespeichert sein")
	}
	if len(streamedCalls) != 2 || len(resp.Message.ToolCalls) != 2 {
		t.Fatalf("ToolCalls Anzahl unerwartet: onCall=%d resp=%d", len(streamedCalls), len(resp.Message.ToolCalls))
	}
	for i := range streamedCalls {
		if streamedCalls[i].ID == "" || streamedCalls[i].ID != resp.Message.ToolCalls[i].ID {
			t.Fatalf("ToolCall[%d] ID-Mismatch: onCall=%q resp=%q", i, streamedCalls[i].ID, resp.Message.ToolCalls[i].ID)
		}
	}

	// HTTP 501 ohne Tool-Bezug muss sofort fehlschlagen (nicht Unavailable).
	if IsUnavailable(&HTTPError{StatusCode: http.StatusNotImplemented, Body: "not implemented"}) {
		t.Fatal("HTTP 501 darf nicht als Unavailable eingestuft werden")
	}
}

func TestFetchBlocksCrossHostRedirectAndLeaksNoHeaders(t *testing.T) {
	var targetHits atomic.Int32
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/same" {
			http.Redirect(w, r, "/final", http.StatusFound)
			return
		}
		if r.URL.Path == "/final" {
			_, _ = io.WriteString(w, `{"data":[{"id":"ok-model"}]}`)
			return
		}
		http.Redirect(w, r, targetSrv.URL+"/steal", http.StatusFound)
	}))
	defer redirectSrv.Close()

	client := NewClient(nil, core.NewHookRegistry(), redirectSrv.Client())
	prov := Provider{
		Name:    "redir",
		URL:     redirectSrv.URL,
		Key:     "",
		HasKey:  true,
		Headers: map[string]string{"x-api-key": "super-secret"},
	}

	_, err := client.Fetch(context.Background(), prov, http.MethodGet, "models", nil, nil)
	if err == nil {
		t.Fatal("Cross-Host-Redirect hätte blockiert werden müssen")
	}
	if !errors.Is(err, ErrCrossHostRedirect) {
		t.Fatalf("Erwartete ErrCrossHostRedirect, bekam %v", err)
	}
	if IsUnavailable(err) {
		t.Fatalf("Blockierter Cross-Host-Redirect darf nicht retryable sein: %v", err)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("Ziel-Host erhielt %d Requests, erwartet 0", targetHits.Load())
	}

	// Same-Host-Redirect bleibt erlaubt.
	resp, err := client.Fetch(context.Background(), prov, http.MethodGet, "same", nil, nil)
	if err != nil {
		t.Fatalf("Same-Host-Redirect hätte funktionieren müssen: %v", err)
	}
	_ = resp.Body.Close()
}

func TestPermanentTransportErrorsNotRetryable(t *testing.T) {
	client := NewClient(nil, core.NewHookRegistry(), &http.Client{})

	// 1. Ungültiges Protokollschema -> sofortiger Fehler ohne Retry.
	_, err := client.Fetch(context.Background(), Provider{
		Name:   "typo",
		URL:    "htp://example.invalid/v1",
		Key:    "",
		HasKey: true,
	}, http.MethodGet, "models", nil, nil)
	if err == nil {
		t.Fatal("Ungültiges Protokollschema hätte fehlschlagen müssen")
	}
	if IsUnavailable(err) {
		t.Fatalf("Ungültiges Protokollschema darf nicht als Unavailable gelten: %v", err)
	}

	// 2. TLS-Zertifikatsfehler gegen selbstsignierten httptest.NewTLSServer -> nicht retryable.
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer tlsSrv.Close()

	_, err = client.Fetch(context.Background(), Provider{
		Name:   "badtls",
		URL:    tlsSrv.URL,
		Key:    "",
		HasKey: true,
	}, http.MethodGet, "models", nil, nil)
	if err == nil {
		t.Fatal("Nicht vertrauenswürdiges TLS-Zertifikat hätte fehlschlagen müssen")
	}
	if IsUnavailable(err) {
		t.Fatalf("TLS-Zertifikatsfehler darf nicht als Unavailable gelten: %v", err)
	}

	// 3. Direkte Prüfung von URL-Parse- und x509-Fehlern in IsUnavailable.
	_, parseErr := url.Parse("://bad")
	if IsUnavailable(parseErr) {
		t.Fatalf("URL-Parse-Fehler darf nicht retryable sein: %v", parseErr)
	}
	if IsUnavailable(&url.Error{Op: "Get", URL: "https://example.invalid", Err: x509.UnknownAuthorityError{}}) {
		t.Fatal("x509.UnknownAuthorityError darf nicht retryable sein")
	}
}

func TestPatientCapsRetryAfterAtMaxWait(t *testing.T) {
	hooks := core.NewHookRegistry()
	client := NewClient(nil, hooks, nil)
	client.MaxRetryDuration = -1

	fakeNow := time.Unix(1_700_000_000, 0)
	var slept []time.Duration
	client.Now = func() time.Time { return fakeNow }
	client.Sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		fakeNow = fakeNow.Add(d)
		return nil
	}

	attempts := 0
	_, err := client.Patient(context.Background(), func(_ context.Context) (Response, error) {
		attempts++
		switch attempts {
		case 1:
			return Response{}, &HTTPError{StatusCode: 429, RetryAfter: 999999 * time.Second}
		case 2:
			return Response{}, &HTTPError{StatusCode: 429, RetryAfter: 999999 * time.Second}
		default:
			return Response{Message: Message{Role: "assistant", Content: "ok"}}, nil
		}
	})
	if err != nil {
		t.Fatalf("Patient Fehler: %v", err)
	}
	want := []time.Duration{900 * time.Second}
	if !slices.Equal(slept, want) {
		t.Fatalf("Retry-After wurde nicht auf max WAITS (900s) gedeckelt: %v", slept)
	}

	// Auch HTTP-Header Retry-After: 999999999 wird in readHTTPError gedeckelt.
	hdrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "999999999")
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}))
	defer hdrSrv.Close()

	httpClient := NewClient(nil, core.NewHookRegistry(), hdrSrv.Client())
	_, err = ChatAPI(context.Background(), httpClient, Request{
		Provider: Provider{Name: "ra", URL: hdrSrv.URL, Key: "", HasKey: true},
		Model:    "m",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("Erwartete HTTPError, bekam %v", err)
	}
	if httpErr.RetryAfter != 900*time.Second {
		t.Fatalf("HTTPError.RetryAfter = %v, erwartet 900s", httpErr.RetryAfter)
	}
}

func TestChatAPISSEErrorClassificationAndToolFallback(t *testing.T) {
	// 1. Permanenter SSE-Fehler (400 / invalid_request_error) -> sofortiger Fehler ohne Retry.
	permSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"error\":{\"code\":400,\"type\":\"invalid_request_error\",\"message\":\"context_length_exceeded\"}}\n\n")
	}))
	defer permSrv.Close()

	client := NewClient(nil, core.NewHookRegistry(), permSrv.Client())
	client.Sleep = func(_ context.Context, _ time.Duration) error {
		t.Fatal("Permanenter SSE-400-Fehler darf keinen Retry auslösen")
		return nil
	}
	_, err := client.Complete(context.Background(), Request{
		Provider: Provider{Name: "sse400", URL: permSrv.URL, Key: "", HasKey: true},
		Model:    "m",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if err == nil {
		t.Fatal("Erwartete Fehler bei SSE-400")
	}
	if IsUnavailable(err) {
		t.Fatalf("SSE-400 darf nicht Unavailable sein: %v", err)
	}
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("Erwartete HTTPError 400, bekam %v", err)
	}

	// 2. SSE-Fehler "tools not supported" (code 400) -> löst tooltext-Fallback aus.
	var sseHits atomic.Int32
	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if sseHits.Add(1) == 1 {
			_, _ = io.WriteString(w, "data: {\"error\":{\"code\":400,\"message\":\"This model does not support tools\"}}\n\n")
			return
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer fallbackSrv.Close()

	fbClient := NewClient(nil, core.NewHookRegistry(), fallbackSrv.Client())
	fbProv := Provider{Name: "sse-fb", URL: fallbackSrv.URL, Key: "", HasKey: true}
	resp, err := fbClient.Complete(context.Background(), Request{
		Provider: fbProv,
		Model:    "m",
		Messages: []Message{{Role: "user", Content: "hi"}},
		Tools:    []ToolDef{{Type: "function", Function: ToolDefFunction{Name: "ping"}}},
	})
	if err != nil {
		t.Fatalf("SSE tooltext-Fallback fehlgeschlagen: %v", err)
	}
	if resp.Message.Text() != "ok" || !fbClient.WithoutTools(fbProv) {
		t.Fatalf("SSE tooltext-Fallback unerwartet: resp=%#v withoutTools=%v", resp, fbClient.WithoutTools(fbProv))
	}

	// 3. Vorübergehender SSE-Fehler (429) vor erstem Token -> Unavailable + Retry.
	var retryHits atomic.Int32
	retrySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if retryHits.Add(1) == 1 {
			_, _ = io.WriteString(w, "data: {\"error\":{\"code\":429,\"message\":\"Rate limit exceeded\"}}\n\n")
			return
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"recovered\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer retrySrv.Close()

	retryClient := NewClient(nil, core.NewHookRegistry(), retrySrv.Client())
	retryClient.Sleep = func(_ context.Context, _ time.Duration) error { return nil }
	resp, err = retryClient.Complete(context.Background(), Request{
		Provider: Provider{Name: "sse429", URL: retrySrv.URL, Key: "", HasKey: true},
		Model:    "m",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if err != nil || resp.Message.Text() != "recovered" || retryHits.Load() != 2 {
		t.Fatalf("SSE-429 Retry unerwartet: err=%v text=%q hits=%d", err, resp.Message.Text(), retryHits.Load())
	}
}

func TestChatAPIDropAfterRoleWhitespaceOrUsageIsUnavailable(t *testing.T) {
	cases := []struct {
		name string
		body string
		want error
	}{
		{
			name: "role-only",
			body: "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n",
			want: ErrUnavailable,
		},
		{
			name: "whitespace-only",
			body: "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"  \\n\\t\"}}]}\n\n",
			want: ErrUnavailable,
		},
		{
			name: "usage-only",
			body: "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10}}\n\n",
			want: ErrUnavailable,
		},
		{
			name: "after-reasoning-token",
			body: "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"hmm\"}}]}\n\n",
			want: ErrStreamLost,
		},
		{
			name: "after-tool-call-delta",
			body: "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"ping\"}}]}}]}\n\n",
			want: ErrStreamLost,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			client := NewClient(nil, core.NewHookRegistry(), srv.Client())
			_, err := ChatAPI(context.Background(), client, Request{
				Provider: Provider{Name: tc.name, URL: srv.URL, Key: "", HasKey: true},
				Model:    "m",
				Messages: []Message{{Role: "user", Content: "hi"}},
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("%s: Fehler = %v, erwartet %v", tc.name, err, tc.want)
			}
		})
	}
}

func TestChatAPISSELineStreamAndBufferLimits(t *testing.T) {
	origLine := maxSSELineBytes
	origStream := maxSSEStreamBytes
	origBuf := maxResponseBufferBytes
	t.Cleanup(func() {
		maxSSELineBytes = origLine
		maxSSEStreamBytes = origStream
		maxResponseBufferBytes = origBuf
	})

	// 1. Übergroße SSE-Zeile -> ErrResponseTooLarge (nicht Unavailable).
	maxSSELineBytes = 128
	maxSSEStreamBytes = 1024 * 1024
	maxResponseBufferBytes = 1024 * 1024

	bigLineSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", strings.Repeat("x", 512))
	}))
	defer bigLineSrv.Close()

	client := NewClient(nil, core.NewHookRegistry(), bigLineSrv.Client())
	_, err := ChatAPI(context.Background(), client, Request{
		Provider: Provider{Name: "bigline", URL: bigLineSrv.URL, Key: "", HasKey: true},
		Model:    "m",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if !errors.Is(err, ErrResponseTooLarge) || IsUnavailable(err) {
		t.Fatalf("Übergroße SSE-Zeile: err=%v, erwartet nicht-retryables ErrResponseTooLarge", err)
	}

	// 2. Übergroßer Antwortpuffer über viele kleine Chunks -> ErrResponseTooLarge.
	maxSSELineBytes = 4096
	maxSSEStreamBytes = 1024 * 1024
	maxResponseBufferBytes = 64

	bigBufSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for range 10 {
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"1234567890\"}}]}\n\n")
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer bigBufSrv.Close()

	_, err = ChatAPI(context.Background(), client, Request{
		Provider: Provider{Name: "bigbuf", URL: bigBufSrv.URL, Key: "", HasKey: true},
		Model:    "m",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if !errors.Is(err, ErrResponseTooLarge) || IsUnavailable(err) {
		t.Fatalf("Übergroßer Puffer: err=%v, erwartet nicht-retryables ErrResponseTooLarge", err)
	}

	// 3. Übergroßer Gesamt-Stream -> ErrResponseTooLarge.
	maxSSELineBytes = 4096
	maxSSEStreamBytes = 128
	maxResponseBufferBytes = 4096

	bigStreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for range 20 {
			_, _ = io.WriteString(w, ": keep-alive-padding-1234567890\n\n")
		}
	}))
	defer bigStreamSrv.Close()

	_, err = ChatAPI(context.Background(), client, Request{
		Provider: Provider{Name: "bigstream", URL: bigStreamSrv.URL, Key: "", HasKey: true},
		Model:    "m",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if !errors.Is(err, ErrResponseTooLarge) || IsUnavailable(err) {
		t.Fatalf("Übergroßer Stream: err=%v, erwartet nicht-retryables ErrResponseTooLarge", err)
	}
}

func TestSSEErrorClassificationTransientDefaultAndCodePrecedence(t *testing.T) {
	cases := []struct {
		name            string
		payload         SSEErrorPayload
		wantStatus      int
		wantUnavailable bool
	}{
		{
			name:            "connection-reset-text",
			payload:         SSEErrorPayload{Message: "connection reset by peer"},
			wantStatus:      http.StatusServiceUnavailable,
			wantUnavailable: true,
		},
		{
			name:            "upstream-disconnected-text",
			payload:         SSEErrorPayload{Message: "upstream disconnected"},
			wantStatus:      http.StatusServiceUnavailable,
			wantUnavailable: true,
		},
		{
			name:            "unknown-unclassified-text",
			payload:         SSEErrorPayload{Message: "unexpected glitch without keywords"},
			wantStatus:      http.StatusServiceUnavailable,
			wantUnavailable: true,
		},
		{
			name:            "code-precedes-server-error-type",
			payload:         SSEErrorPayload{Type: "server_error", Code: "invalid_request", Message: "bad parameter"},
			wantStatus:      http.StatusBadRequest,
			wantUnavailable: false,
		},
		{
			name:            "server-error-type-without-code",
			payload:         SSEErrorPayload{Type: "server_error", Message: "backend failed"},
			wantStatus:      http.StatusServiceUnavailable,
			wantUnavailable: true,
		},
		{
			name:            "does-not-support-tools-text",
			payload:         SSEErrorPayload{Message: "This model does not support tools"},
			wantStatus:      http.StatusBadRequest,
			wantUnavailable: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			httpErr := sseErrorToHTTPError(&tc.payload)
			if httpErr.StatusCode != tc.wantStatus {
				t.Fatalf("StatusCode = %d, erwartet %d", httpErr.StatusCode, tc.wantStatus)
			}
			if got := IsUnavailable(httpErr); got != tc.wantUnavailable {
				t.Fatalf("IsUnavailable = %v, erwartet %v (err=%v)", got, tc.wantUnavailable, httpErr)
			}
		})
	}

	// End-to-End: "upstream disconnected" vor erstem Token wird wiederholt und gelingt im 2. Versuch.
	var retryHits atomic.Int32
	transientSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if retryHits.Add(1) == 1 {
			_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"upstream disconnected\"}}\n\n")
			return
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"wieder da\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer transientSrv.Close()

	retryClient := NewClient(nil, core.NewHookRegistry(), transientSrv.Client())
	retryClient.Sleep = func(_ context.Context, _ time.Duration) error { return nil }
	resp, err := retryClient.Complete(context.Background(), Request{
		Provider: Provider{Name: "sse-transient", URL: transientSrv.URL, Key: "", HasKey: true},
		Model:    "m",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if err != nil || resp.Message.Text() != "wieder da" || retryHits.Load() != 2 {
		t.Fatalf("SSE-Retry für upstream disconnected unerwartet: err=%v text=%q hits=%d", err, resp.Message.Text(), retryHits.Load())
	}

	// End-to-End: {"type":"server_error","code":"invalid_model"} schlägt sofort ohne Retry fehl.
	var permHits atomic.Int32
	permSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		permHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"error\":{\"type\":\"server_error\",\"code\":\"invalid_model\",\"message\":\"bad model\"}}\n\n")
	}))
	defer permSrv.Close()

	permClient := NewClient(nil, core.NewHookRegistry(), permSrv.Client())
	permClient.Sleep = func(_ context.Context, _ time.Duration) error {
		t.Fatal("Permanenter Fehlercode invalid_model darf keinen Retry auslösen")
		return nil
	}
	_, err = permClient.Complete(context.Background(), Request{
		Provider: Provider{Name: "sse-code-perm", URL: permSrv.URL, Key: "", HasKey: true},
		Model:    "m",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if err == nil || IsUnavailable(err) || permHits.Load() != 1 {
		t.Fatalf("code=invalid_model hätte sofort nach 1 Versuch fehlschlagen müssen: err=%v hits=%d", err, permHits.Load())
	}
}

func TestChatAPISSEErrorAfterFirstTokenReturnsStreamLostWithoutToolFallback(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Teilantwort\"}}]}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		_, _ = io.WriteString(w, "data: {\"error\":{\"code\":400,\"message\":\"error parsing tool call: invalid arguments\"}}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	client := NewClient(nil, core.NewHookRegistry(), srv.Client())
	client.Sleep = func(_ context.Context, _ time.Duration) error {
		t.Fatal("SSE-Fehler nach erstem Token darf keinen Retry-Sleep auslösen")
		return nil
	}

	prov := Provider{Name: "ollama-stream-err", URL: srv.URL, Key: "", HasKey: true}
	var streamed strings.Builder
	_, err := client.Complete(context.Background(), Request{
		Provider: prov,
		Model:    "llama3",
		Messages: []Message{{Role: "user", Content: "führe tool aus"}},
		Tools:    []ToolDef{{Type: "function", Function: ToolDefFunction{Name: "terminal"}}},
		OnText:   func(s string) { streamed.WriteString(s) },
	})
	if !errors.Is(err, ErrStreamLost) {
		t.Fatalf("Erwartete ErrStreamLost nach Teil-Stream + Tool-SSE-Fehler, bekam %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("HTTP-Anfragen = %d, erwartet 1 (kein Tooltext-Fallback nach erstem Token)", hits.Load())
	}
	if client.WithoutTools(prov) {
		t.Fatal("Provider darf nach ErrStreamLost nicht in withoutTools landen")
	}
	if streamed.String() != "Teilantwort" {
		t.Fatalf("Gestreamter Text = %q, erwartet \"Teilantwort\"", streamed.String())
	}
}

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
	if nilEv.EffectiveMaxAgeSeconds() != DefaultRateLimitMaxAgeSeconds {
		t.Fatalf("Default MaxAgeSeconds = %d, erwartet %d", nilEv.EffectiveMaxAgeSeconds(), DefaultRateLimitMaxAgeSeconds)
	}
	if got := (&RateLimitEvidence{MaxAgeSeconds: 0}).EffectiveMaxAgeSeconds(); got != 120 {
		t.Fatalf("MaxAgeSeconds(0) = %d, erwartet 120", got)
	}
	if got := (&RateLimitEvidence{MaxAgeSeconds: 45}).EffectiveMaxAgeSeconds(); got != 45 {
		t.Fatalf("MaxAgeSeconds(45) = %d, erwartet 45", got)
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
	if rl.Evidence.EffectiveMaxAgeSeconds() != 120 || rl.Evidence.MaxAgeSeconds != 120 {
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

func TestPatientStopsAtMaxRetryAttempts(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	client := NewClient(nil, core.NewHookRegistry(), nil)
	client.MaxRetryAttempts = 3
	client.Now = func() time.Time { return now }
	client.Sleep = func(_ context.Context, d time.Duration) error {
		now = now.Add(d)
		return nil
	}

	var calls int
	_, err := client.Patient(context.Background(), func(context.Context) (Response, error) {
		calls++
		return Response{}, ErrUnavailable
	})
	if !errors.Is(err, ErrRetryBudgetExceeded) {
		t.Fatalf("erwartet ErrRetryBudgetExceeded, bekam: %v", err)
	}
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("erwartet gekapseltes ErrUnavailable, bekam: %v", err)
	}
	if calls != 3 {
		t.Fatalf("Anzahl Versuche = %d, erwartet 3", calls)
	}
}

func TestPatientStopsAtMaxRetryDuration(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	start := now
	client := NewClient(nil, core.NewHookRegistry(), nil)
	client.MaxRetryAttempts = 100
	client.MaxRetryDuration = 90 * time.Second
	client.Now = func() time.Time { return now }
	client.Sleep = func(_ context.Context, d time.Duration) error {
		now = now.Add(d)
		return nil
	}

	var calls int
	_, err := client.Patient(context.Background(), func(context.Context) (Response, error) {
		calls++
		return Response{}, ErrUnavailable
	})
	if !errors.Is(err, ErrRetryBudgetExceeded) {
		t.Fatalf("erwartet ErrRetryBudgetExceeded, bekam: %v", err)
	}
	if calls != 3 {
		t.Fatalf("Anzahl Versuche = %d, erwartet 3 (0s, +60s, Abbruch vor +60s)", calls)
	}
	if elapsed := now.Sub(start); elapsed > 90*time.Second {
		t.Fatalf("verstrichene Zeit %s überschreitet MaxRetryDuration 90s", elapsed)
	}
}

func TestDefaultHTTPClientHasResponseHeaderTimeout(t *testing.T) {
	tr, ok := defaultHTTPClient.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("defaultHTTPClient.Transport = %T, erwartet *http.Transport", defaultHTTPClient.Transport)
	}
	if tr.ResponseHeaderTimeout != DefaultResponseHeaderTimeout {
		t.Fatalf("ResponseHeaderTimeout = %s, erwartet %s", tr.ResponseHeaderTimeout, DefaultResponseHeaderTimeout)
	}
	if tr.TLSHandshakeTimeout <= 0 || tr.TLSHandshakeTimeout > 15*time.Second {
		t.Fatalf("TLSHandshakeTimeout = %s, erwartet (0s, 15s]", tr.TLSHandshakeTimeout)
	}
}

func TestStreamSSEWithIdleTimeout(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()

	go func() {
		defer pw.Close()
		_, _ = io.WriteString(pw, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		time.Sleep(150 * time.Millisecond)
	}()

	var events []string
	err := StreamSSEWithIdleTimeout(context.Background(), pr, 40*time.Millisecond, func(_, data string) error {
		events = append(events, data)
		return nil
	})
	if !errors.Is(err, ErrStreamLost) {
		t.Fatalf("erwartet ErrStreamLost bei SSE-Idle-Timeout nach erstem Event, erhalten: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("erwartet 1 Event vor Timeout, erhalten: %d", len(events))
	}
}

func TestStreamSSEWithIdleTimeoutBeforeFirstEventReturnsLocalTimeout(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()

	err := StreamSSEWithIdleTimeout(context.Background(), pr, 35*time.Millisecond, func(_, _ string) error {
		return nil
	})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("erwartet ErrUnavailable vor erstem Event, erhalten: %v", err)
	}
	if !errors.Is(err, ErrLocalTimeout) {
		t.Fatalf("erwartet ErrLocalTimeout vor erstem Event, erhalten: %v", err)
	}
	if errors.Is(err, ErrStreamLost) {
		t.Fatalf("vor erstem Event darf kein ErrStreamLost geliefert werden: %v", err)
	}
}

func TestStreamSSEIdleTimeoutResetOnKeepAlive(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()

	go func() {
		defer pw.Close()
		for range 3 {
			time.Sleep(25 * time.Millisecond)
			_, _ = io.WriteString(pw, ": keep-alive\n")
		}
		_, _ = io.WriteString(pw, "data: [DONE]\n\n")
	}()

	var done bool
	err := StreamSSEWithIdleTimeout(context.Background(), pr, 60*time.Millisecond, func(_, data string) error {
		if data == "[DONE]" {
			done = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("unerwarteter Fehler trotz Keep-Alive: %v", err)
	}
	if !done {
		t.Fatal("[DONE] Event wurde nicht empfangen")
	}
}

func TestApplyRetryJitterAndConfig(t *testing.T) {
	c := NewClient(nil, nil, nil)
	c.RetryJitter = 0.2
	c.jitterRand = func() float64 { return 0.0 }
	if got := c.applyRetryJitter(10*time.Second, 0); got != 8*time.Second {
		t.Fatalf("jitter r=0: got %v, want 8s", got)
	}
	c.jitterRand = func() float64 { return 0.999999 }
	gotHigh := c.applyRetryJitter(10*time.Second, 0)
	if gotHigh < 11990*time.Millisecond || gotHigh > 12*time.Second {
		t.Fatalf("jitter r~1: got %v, want ~12s", gotHigh)
	}
	c.jitterRand = func() float64 { return 0.0 }
	if gotMin := c.applyRetryJitter(10*time.Second, 10*time.Second); gotMin != 10*time.Second {
		t.Fatalf("jitter minWait: got %v, want 10s", gotMin)
	}
	c.RetryJitter = -1
	if gotOff := c.applyRetryJitter(10*time.Second, 0); gotOff != 10*time.Second {
		t.Fatalf("jitter disabled: got %v, want 10s", gotOff)
	}
}

func TestStreamSSEIdleTimeoutIgnoresSlowOnEvent(t *testing.T) {
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte("data: a\n\n"))
		_, _ = pw.Write([]byte("data: [DONE]\n\n"))
		_ = pw.Close()
	}()

	var got []string
	err := StreamSSEWithIdleTimeout(context.Background(), pr, 30*time.Millisecond, func(_, data string) error {
		got = append(got, data)
		if data == "a" {
			time.Sleep(60 * time.Millisecond)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("unerwarteter Idle-Timeout während langsamer Event-Verarbeitung: %v", err)
	}
	if !slices.Equal(got, []string{"a", "[DONE]"}) {
		t.Fatalf("unerwartete Events: %#v", got)
	}
}

func TestPatientRetryJitterRespectsRetryAfterBelowSchedule(t *testing.T) {
	hooks := core.NewHookRegistry()
	client := NewClient(nil, hooks, nil)
	client.RetryJitter = 0.2
	client.jitterRand = func() float64 { return 0.0 }

	fakeNow := time.Unix(1_700_000_000, 0)
	var slept []time.Duration
	client.Now = func() time.Time { return fakeNow }
	client.Sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		fakeNow = fakeNow.Add(d)
		return nil
	}

	attempts := 0
	_, err := client.Patient(context.Background(), func(_ context.Context) (Response, error) {
		attempts++
		switch attempts {
		case 1, 2:
			return Response{}, &HTTPError{StatusCode: 429, RetryAfter: 55 * time.Second}
		default:
			return Response{Message: Message{Role: "assistant", Content: "ok"}}, nil
		}
	})
	if err != nil {
		t.Fatalf("Patient Fehler: %v", err)
	}
	if len(slept) != 1 || slept[0] < 55*time.Second {
		t.Fatalf("Wartezeit unterschritt Retry-After (55s): %v", slept)
	}
}

func TestStreamSSEIdleTimeoutMultiReadGenerations(t *testing.T) {
	pr, pw := io.Pipe()
	go func() {
		for i := range 5 {
			time.Sleep(5 * time.Millisecond)
			_, _ = fmt.Fprintf(pw, "data: ev%d\n\n", i)
		}
		_, _ = pw.Write([]byte("data: [DONE]\n\n"))
		_ = pw.Close()
	}()

	var got []string
	err := StreamSSEWithIdleTimeout(context.Background(), pr, 25*time.Millisecond, func(_, data string) error {
		got = append(got, data)
		if data != "[DONE]" {
			time.Sleep(30 * time.Millisecond)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("unerwarteter Idle-Timeout bei mehreren Read-Generationen: %v", err)
	}
	want := []string{"ev0", "ev1", "ev2", "ev3", "ev4", "[DONE]"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestIsolatedRetryRespectsRetryAfterAndPaceFloor(t *testing.T) {
	hooks := core.NewHookRegistry()
	hooks.Before("llm.pace", 0, func(c *core.Call) error {
		c.Result = 1 * time.Second
		return nil
	})
	client := NewClient(nil, hooks, nil)
	client.RetryJitter = 0.2
	client.jitterRand = func() float64 { return 0.0 }

	var slept []time.Duration
	client.Sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		return nil
	}

	attempts := 0
	_, err := client.isolatedRetry(context.Background(), Request{MaxRetries: 3}, func(_ context.Context) (Response, error) {
		attempts++
		switch attempts {
		case 1, 2:
			return Response{}, &HTTPError{StatusCode: 503, RetryAfter: 55 * time.Second}
		default:
			return Response{Message: Message{Role: "assistant", Content: "ok"}}, nil
		}
	})
	if err != nil {
		t.Fatalf("isolatedRetry Fehler: %v", err)
	}
	if len(slept) != 2 || slept[0] != 1*time.Second || slept[1] < 55*time.Second {
		t.Fatalf("unerwartete Wartezeiten: %v (erwartet [1s, >=55s])", slept)
	}
}

type fakeNetTimeoutErr struct{ msg string }

func (e fakeNetTimeoutErr) Error() string   { return e.msg }
func (e fakeNetTimeoutErr) Timeout() bool   { return true }
func (e fakeNetTimeoutErr) Temporary() bool { return true }

func TestDefaultsForReasoningAndRetryBudget(t *testing.T) {
	if DefaultMaxRetryAttempts != 8 {
		t.Fatalf("DefaultMaxRetryAttempts = %d, erwartet 8", DefaultMaxRetryAttempts)
	}
	if DefaultMaxRetryDuration != 15*time.Minute {
		t.Fatalf("DefaultMaxRetryDuration = %s, erwartet 15m", DefaultMaxRetryDuration)
	}
	if DefaultResponseHeaderTimeout != 300*time.Second {
		t.Fatalf("DefaultResponseHeaderTimeout = %s, erwartet 300s", DefaultResponseHeaderTimeout)
	}
	if DefaultSSEIdleTimeout != 300*time.Second {
		t.Fatalf("DefaultSSEIdleTimeout = %s, erwartet 300s", DefaultSSEIdleTimeout)
	}
}

func TestClientConfigOverridesTimeoutsAndRetryBudget(t *testing.T) {
	cfg, err := core.NewConfig(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Save(map[string]any{
		"llm": map[string]any{
			"response_header_timeout_seconds": 180,
			"sse_idle_timeout_seconds":        240,
			"max_retry_attempts":              5,
			"max_retry_duration_seconds":      420,
		},
	}, false); err != nil {
		t.Fatal(err)
	}
	client := NewClient(cfg, core.NewHookRegistry(), nil)

	if got := client.responseHeaderTimeout(); got != 180*time.Second {
		t.Fatalf("responseHeaderTimeout() = %s, erwartet 180s", got)
	}
	if got := client.sseIdleTimeout(); got != 240*time.Second {
		t.Fatalf("sseIdleTimeout() = %s, erwartet 240s", got)
	}
	if got := client.maxRetryAttempts(); got != 5 {
		t.Fatalf("maxRetryAttempts() = %d, erwartet 5", got)
	}
	if got := client.maxRetryDuration(); got != 420*time.Second {
		t.Fatalf("maxRetryDuration() = %s, erwartet 420s", got)
	}

	hc := client.httpClient()
	tr, ok := hc.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("httpClient().Transport = %T, erwartet *http.Transport", hc.Transport)
	}
	if tr.ResponseHeaderTimeout != 180*time.Second {
		t.Fatalf("Transport.ResponseHeaderTimeout = %s, erwartet 180s", tr.ResponseHeaderTimeout)
	}
	if hc2 := client.httpClient(); hc2 != hc {
		t.Fatal("httpClient() hätte bei unverändertem Timeout den gecachten Client liefern müssen")
	}

	client.ResponseHeaderTimeout = 45 * time.Second
	hc3 := client.httpClient()
	if tr3 := hc3.Transport.(*http.Transport); tr3.ResponseHeaderTimeout != 45*time.Second {
		t.Fatalf("Transport.ResponseHeaderTimeout nach Struct-Override = %s, erwartet 45s", tr3.ResponseHeaderTimeout)
	}
}

func TestPatientFailsFastOnRetryAfterExceedingBudget(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	client := NewClient(nil, core.NewHookRegistry(), nil)
	client.RetryJitter = -1
	client.Now = func() time.Time { return now }
	client.Sleep = func(_ context.Context, d time.Duration) error {
		t.Fatalf("darf bei Retry-After > Budget nicht schlafen (d=%s)", d)
		return nil
	}

	// 1. Direkter HTTPError mit RawRetryAfter = 1h bei Default-Budget 15m
	calls := 0
	_, err := client.Patient(context.Background(), func(context.Context) (Response, error) {
		calls++
		return Response{}, &HTTPError{
			StatusCode:    http.StatusTooManyRequests,
			RetryAfter:    900 * time.Second,
			RawRetryAfter: 3600 * time.Second,
		}
	})
	if !errors.Is(err, ErrRetryBudgetExceeded) {
		t.Fatalf("erwartet ErrRetryBudgetExceeded, bekam: %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, erwartet 1 (Fail-Fast)", calls)
	}

	// 2. HTTP-Header Retry-After: 3600 via readHTTPError
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "3600")
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}))
	defer srv.Close()

	hc := NewClient(nil, core.NewHookRegistry(), srv.Client())
	hc.Sleep = func(_ context.Context, d time.Duration) error {
		t.Fatalf("darf bei HTTP Retry-After 3600s > 15m Budget nicht schlafen (d=%s)", d)
		return nil
	}
	_, err = hc.Patient(context.Background(), func(ctx context.Context) (Response, error) {
		return ChatAPI(ctx, hc, Request{
			Provider: Provider{Name: "ra", URL: srv.URL, HasKey: true},
			Model:    "m",
			Messages: []Message{{Role: "user", Content: "hi"}},
		})
	})
	if !errors.Is(err, ErrRetryBudgetExceeded) {
		t.Fatalf("erwartet ErrRetryBudgetExceeded bei HTTP Retry-After 3600, bekam: %v", err)
	}
}

func TestPatientFailsFastOnPermanentQuotaExhaustion(t *testing.T) {
	client := NewClient(nil, core.NewHookRegistry(), nil)
	client.RetryJitter = -1
	client.Sleep = func(_ context.Context, d time.Duration) error {
		return nil
	}

	for _, body := range []string{
		`{"error":{"type":"insufficient_quota","message":"You exceeded your current quota"}}`,
		`{"error":{"message":"Quota exceeded for daily quota limit"}}`,
		`{"error":{"message":"Your credit balance is too low to access the API"}}`,
	} {
		calls := 0
		_, err := client.Patient(context.Background(), func(context.Context) (Response, error) {
			calls++
			return Response{}, &HTTPError{StatusCode: http.StatusTooManyRequests, Body: body}
		})
		if err == nil || calls != 1 {
			t.Fatalf("permanente Quota-Erschöpfung (%s) muss nach 1 Versuch abbrechen (calls=%d, err=%v)", body, calls, err)
		}
	}

	// Transientes RPM-429 darf weiterhin wiederholt werden.
	calls := 0
	res, err := client.Patient(context.Background(), func(context.Context) (Response, error) {
		calls++
		if calls == 1 {
			return Response{}, &HTTPError{
				StatusCode: http.StatusTooManyRequests,
				Body:       `{"error":{"message":"Quota exceeded for quota metric 'requests per minute'"}}`,
			}
		}
		return Response{Message: Message{Role: "assistant", Content: "ok"}}, nil
	})
	if err != nil || calls != 2 || res.Message.Text() != "ok" {
		t.Fatalf("transientes RPM-429 hätte wiederholt werden müssen: calls=%d, res=%+v, err=%v", calls, res, err)
	}
}

func TestPatientLimitsLocalPreFirstTokenTimeouts(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	client := NewClient(nil, core.NewHookRegistry(), nil)
	client.RetryJitter = -1
	client.Now = func() time.Time { return now }
	var slept []time.Duration
	client.Sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		now = now.Add(d)
		return nil
	}

	calls := 0
	_, err := client.Patient(context.Background(), func(context.Context) (Response, error) {
		calls++
		return Response{}, fakeNetTimeoutErr{msg: "net/http: timeout awaiting response headers"}
	})
	if !errors.Is(err, ErrRetryBudgetExceeded) {
		t.Fatalf("erwartet ErrRetryBudgetExceeded nach lokalen Timeouts, bekam: %v", err)
	}
	if calls != DefaultMaxLocalTimeoutRetries+1 {
		t.Fatalf("calls = %d, erwartet %d", calls, DefaultMaxLocalTimeoutRetries+1)
	}
	wantSleeps := []time.Duration{DefaultLocalTimeoutRetryWait}
	if !slices.Equal(slept, wantSleeps) {
		t.Fatalf("Schlafzeiten bei lokalen Timeouts = %v, erwartet %v (kein 60s/300s/900s Backoff)", slept, wantSleeps)
	}
}

func TestPatientFailsFastOnHTTPDateRetryAfter(t *testing.T) {
	future := time.Now().UTC().Add(2 * time.Hour).Format(http.TimeFormat)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", future)
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}))
	defer srv.Close()

	hc := NewClient(nil, core.NewHookRegistry(), srv.Client())
	hc.Sleep = func(_ context.Context, d time.Duration) error {
		t.Fatalf("darf bei HTTP-Datum Retry-After > 15m Budget nicht schlafen (d=%s)", d)
		return nil
	}
	_, err := hc.Patient(context.Background(), func(ctx context.Context) (Response, error) {
		return ChatAPI(ctx, hc, Request{
			Provider: Provider{Name: "ra-date", URL: srv.URL, HasKey: true},
			Model:    "m",
			Messages: []Message{{Role: "user", Content: "hi"}},
		})
	})
	if !errors.Is(err, ErrRetryBudgetExceeded) {
		t.Fatalf("erwartet ErrRetryBudgetExceeded bei HTTP-Datum Retry-After, bekam: %v", err)
	}
}

func TestChatAPIMetadataOnlySSETimeoutStaysLocalTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	client := NewClient(nil, core.NewHookRegistry(), srv.Client())
	client.SSEIdleTimeout = 40 * time.Millisecond

	_, err := ChatAPI(context.Background(), client, Request{
		Provider: Provider{Name: "meta", URL: srv.URL, HasKey: true},
		Model:    "m",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if !errors.Is(err, ErrUnavailable) || !errors.Is(err, ErrLocalTimeout) {
		t.Fatalf("erwartet ErrUnavailable+ErrLocalTimeout bei Timeout nach reinem Metadaten-Event, bekam: %v", err)
	}
	if errors.Is(err, ErrStreamLost) {
		t.Fatalf("Timeout vor erstem Inhaltstoken darf kein ErrStreamLost sein: %v", err)
	}
}

func TestPatientFailsFastOnHugeRetryAfterWithoutOverflow(t *testing.T) {
	now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	client := NewClient(nil, core.NewHookRegistry(), nil)
	client.Now = func() time.Time { return now }
	client.Sleep = func(_ context.Context, d time.Duration) error {
		t.Fatalf("darf bei riesigem Retry-After nicht schlafen (d=%s)", d)
		return nil
	}

	calls := 0
	_, err := client.Patient(context.Background(), func(_ context.Context) (Response, error) {
		calls++
		// Simuliere > 1s Request-Laufzeit, sodass elapsed + 9223372036s überlaufen würde.
		now = now.Add(2 * time.Second)
		capped, raw := parseRetryAfterHeader("999999999999", now)
		return Response{}, &HTTPError{
			StatusCode:    http.StatusTooManyRequests,
			Body:          "rate limit exceeded",
			RetryAfter:    capped,
			RawRetryAfter: raw,
		}
	})
	if !errors.Is(err, ErrRetryBudgetExceeded) {
		t.Fatalf("erwartet ErrRetryBudgetExceeded trotz riesigem Retry-After, bekam: %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, erwartet 1", calls)
	}
}

func TestPatientRetriesDailyLimitWhenRetryAfterFitsBudget(t *testing.T) {
	now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	hooks := core.NewHookRegistry()
	var waitingWaits []time.Duration
	hooks.After("llm.waiting", 0, func(c *core.Call) error {
		if len(c.Args) > 0 {
			if d, ok := c.Args[0].(time.Duration); ok {
				waitingWaits = append(waitingWaits, d)
			}
		}
		return nil
	})
	client := NewClient(nil, hooks, nil)
	client.MaxRetryAttempts = 2
	client.Now = func() time.Time { return now }
	client.RetryJitter = -1
	var slept []time.Duration
	client.Sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		now = now.Add(d)
		return nil
	}

	// Auch bei MaxRetryAttempts=2 und kombiniertem Text ("exceeded your current quota for the daily limit")
	// wartet Patient bereits vor dem ersten Retry auf Retry-After, statt den letzten Versuch sofort zu verbrennen.
	resetAt := now.Add(30 * time.Second)
	calls := 0
	resp, err := client.Patient(context.Background(), func(_ context.Context) (Response, error) {
		calls++
		if now.Before(resetAt) {
			return Response{}, &HTTPError{
				StatusCode:    http.StatusTooManyRequests,
				Body:          "You exceeded your current quota for the daily limit; resets shortly",
				RetryAfter:    30 * time.Second,
				RawRetryAfter: 30 * time.Second,
			}
		}
		return Response{Message: Message{Role: "assistant", Content: "ok"}}, nil
	})
	if err != nil || resp.Message.Content != "ok" {
		t.Fatalf("erwartet Erfolg nach Retry-After trotz daily-limit-Text bei MaxRetryAttempts=2, bekam resp=%+v err=%v", resp, err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, erwartet 2", calls)
	}
	if len(slept) != 1 || slept[0] != 30*time.Second {
		t.Fatalf("slept = %v, erwartet [30s]", slept)
	}
	if len(waitingWaits) != 1 || waitingWaits[0] != 30*time.Second {
		t.Fatalf("llm.waiting = %v, erwartet [30s]", waitingWaits)
	}

	// Gegentest: Tageslimit mit Retry-After > Budget bricht sofort ab.
	client2 := NewClient(nil, core.NewHookRegistry(), nil)
	client2.Now = func() time.Time { return now }
	client2.Sleep = func(_ context.Context, d time.Duration) error {
		t.Fatalf("darf bei daily limit mit Retry-After > Budget nicht schlafen (d=%s)", d)
		return nil
	}
	_, err = client2.Patient(context.Background(), func(_ context.Context) (Response, error) {
		return Response{}, &HTTPError{
			StatusCode:    http.StatusTooManyRequests,
			Body:          "daily limit reached",
			RetryAfter:    maxWaitDuration(),
			RawRetryAfter: 2 * time.Hour,
		}
	})
	if !errors.Is(err, ErrRetryBudgetExceeded) {
		t.Fatalf("erwartet ErrRetryBudgetExceeded bei daily limit + 2h Retry-After, bekam: %v", err)
	}

	// Auch bei MaxRetryDuration=30m, MaxRetryAttempts=2 und Retry-After=1200s (> 900s Cap)
	// wartet Patient volle 1200s bis zum Reset, statt nach 900s den letzten Versuch zu verbrennen.
	now3 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	resetAt3 := now3.Add(1200 * time.Second)
	client3 := NewClient(nil, core.NewHookRegistry(), nil)
	client3.MaxRetryDuration = 30 * time.Minute
	client3.MaxRetryAttempts = 2
	client3.jitterRand = func() float64 { return 0.5 } // Standard-Jitter aktiv (Faktor 1.0)
	client3.Now = func() time.Time { return now3 }
	var slept3 []time.Duration
	client3.Sleep = func(_ context.Context, d time.Duration) error {
		slept3 = append(slept3, d)
		now3 = now3.Add(d)
		return nil
	}
	calls3 := 0
	resp3, err := client3.Patient(context.Background(), func(_ context.Context) (Response, error) {
		calls3++
		if now3.Before(resetAt3) {
			return Response{}, &HTTPError{
				StatusCode:    http.StatusTooManyRequests,
				Body:          "daily limit reached",
				RetryAfter:    maxWaitDuration(),
				RawRetryAfter: 1200 * time.Second,
			}
		}
		return Response{Message: Message{Role: "assistant", Content: "after-reset"}}, nil
	})
	if err != nil || resp3.Message.Content != "after-reset" {
		t.Fatalf("erwartet Erfolg nach 1200s Reset-Wartezeit, bekam resp=%+v err=%v", resp3, err)
	}
	if calls3 != 2 || len(slept3) != 1 || slept3[0] != 1200*time.Second {
		t.Fatalf("calls=%d slept=%v, erwartet calls=2 slept=[20m0s]", calls3, slept3)
	}

	// Auch bei aktivem Standard-Jitter, unbegrenztem Zeitbudget (MaxRetryDuration=-1) und MaxRetryAttempts=2
	// unterschreitet Patient bei Zeitfenster-Quota nicht die 1200s bis zum Reset (kein 900s-Cap durch Jitter).
	now4 := time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)
	resetAt4 := now4.Add(1200 * time.Second)
	client4 := NewClient(nil, core.NewHookRegistry(), nil)
	client4.MaxRetryDuration = -1
	client4.MaxRetryAttempts = 2
	client4.jitterRand = func() float64 { return 0 } // minimaler Jitter-Faktor (0.8)
	client4.Now = func() time.Time { return now4 }
	var slept4 []time.Duration
	client4.Sleep = func(_ context.Context, d time.Duration) error {
		slept4 = append(slept4, d)
		now4 = now4.Add(d)
		return nil
	}
	calls4 := 0
	resp4, err := client4.Patient(context.Background(), func(_ context.Context) (Response, error) {
		calls4++
		if now4.Before(resetAt4) {
			return Response{}, &HTTPError{
				StatusCode:    http.StatusTooManyRequests,
				Body:          "weekly limit reached",
				RetryAfter:    maxWaitDuration(),
				RawRetryAfter: 1200 * time.Second,
			}
		}
		return Response{Message: Message{Role: "assistant", Content: "after-unlimited-reset"}}, nil
	})
	if err != nil || resp4.Message.Content != "after-unlimited-reset" {
		t.Fatalf("erwartet Erfolg nach 1200s Reset-Wartezeit bei MaxRetryDuration=-1, bekam resp=%+v err=%v", resp4, err)
	}
	if calls4 != 2 || len(slept4) != 1 || slept4[0] != 1200*time.Second {
		t.Fatalf("calls=%d slept=%v, erwartet calls=2 slept=[20m0s]", calls4, slept4)
	}
}

func TestPatientAbortsImmediatelyOnKimi5HourQuotaWithoutRetryAfter(t *testing.T) {
	client := NewClient(nil, nil, nil)
	client.MaxRetryAttempts = 3
	sleeps := 0
	client.Sleep = func(_ context.Context, _ time.Duration) error {
		sleeps++
		return nil
	}
	calls := 0
	_, err := client.Patient(context.Background(), func(_ context.Context) (Response, error) {
		calls++
		return Response{}, &HTTPError{
			StatusCode: http.StatusTooManyRequests,
			Body:       `{"error":{"message":"You've reached your 5-hour usage limit. Your quota will reset when the current 5-hour window ends.","type":"exceeded_current_quota_error"}}`,
		}
	})
	if err == nil {
		t.Fatal("erwartete 429-Fehler bei Kimi-5h-Quota")
	}
	if calls != 1 || sleeps != 0 {
		t.Fatalf("erwartete sofortigen Abbruch ohne Retry/Sleep, bekam calls=%d sleeps=%d err=%v", calls, sleeps, err)
	}
}

func TestNormalizeModelIDAndPresetRegisterUnregister(t *testing.T) {
	cases := map[string]string{
		"anthropic/claude-sonnet-4-20250514": "claude-sonnet-4",
		"openai/gpt-5-2026-01-15":            "gpt-5",
		"gpt-5-99999999":                     "gpt-5-99999999",
		"  ":                                 "",
	}
	for in, want := range cases {
		if got := NormalizeModelID(in); got != want {
			t.Fatalf("NormalizeModelID(%q) = %q, erwartet %q", in, got, want)
		}
	}

	reg := NewPresetRegistry()
	undo1 := reg.Register(Provider{Name: "p1", Title: "First"})
	undo2 := reg.Register(Provider{Name: "p1", Title: "Second"})
	if got, ok := reg.Get("p1"); !ok || got.Title != "Second" {
		t.Fatalf("Preset nach Ersatz = %+v (ok=%v)", got, ok)
	}
	undo2()
	if got, ok := reg.Get("p1"); !ok || got.Title != "First" {
		t.Fatalf("Preset nach undo2 = %+v (ok=%v), erwartet First", got, ok)
	}
	undo1()
	if _, ok := reg.Get("p1"); ok {
		t.Fatal("Preset p1 sollte nach undo1 entfernt sein")
	}
}
