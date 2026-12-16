package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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
