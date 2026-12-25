package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

func setupAnthropicTestPlugin(t *testing.T) (*core.Config, *core.HookRegistry, *core.PluginRegistry) {
	t.Helper()
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("HOME", filepath.Join(t.TempDir(), "user"))
	t.Setenv("S0LITE_HOME", home)

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	cfg, err := core.NewConfigWithHooks(t.TempDir(), "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	k := core.NewKernel(cfg, hooks, cmds, plugins, nil)
	plugins.RegisterBundled(Plugin())
	if err := k.Configure(nil); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Reload(); err != nil {
		t.Fatal(err)
	}
	return cfg, hooks, plugins
}

func TestAnthropicPresetAuthModelsAndMaxTokensCaching(t *testing.T) {
	cfg, hooks, _ := setupAnthropicTestPlugin(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test-key")

	prov, ok := llm.ProviderFromConfig(cfg, "anthropic")
	if !ok {
		t.Fatal("Anthropic-Preset fehlt nach core.config.load")
	}
	if prov.Title != "Anthropic API" || prov.URL != DefaultURL || prov.Key != "$ANTHROPIC_API_KEY" || prov.EffectiveAPI() != "anthropic" {
		t.Fatalf("Anthropic-Preset unerwartet: %#v", prov)
	}
	if prov.Headers["anthropic-version"] != "2023-06-01" {
		t.Fatalf("anthropic-version Header = %q, erwartet 2023-06-01", prov.Headers["anthropic-version"])
	}
	if prov.Reasoning.Field != "output_config/effort" || !slices.Equal(prov.Reasoning.Levels, []string{"low", "medium", "high", "max"}) {
		t.Fatalf("Reasoning-Config unerwartet: %#v", prov.Reasoning)
	}

	var (
		gotQuery      string
		gotXAPIKey    string
		gotAuthHeader string
		gotVersion    string
		modelInfoHits atomic.Int32
		sentMaxTokens []float64
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotXAPIKey = r.Header.Get("x-api-key")
		gotAuthHeader = r.Header.Get("Authorization")
		gotVersion = r.Header.Get("anthropic-version")

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/models":
			gotQuery = r.URL.RawQuery
			_, _ = io.WriteString(w, `{"data":[{"id":"claude-sonnet-4-5"},{"id":"claude-haiku-4-5"}]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/models/claude-sonnet-4-5":
			modelInfoHits.Add(1)
			_, _ = io.WriteString(w, `{"id":"claude-sonnet-4-5","max_tokens":16384}`)
		case r.Method == http.MethodPost && r.URL.Path == "/messages":
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			if mt, ok := body["max_tokens"].(float64); ok {
				sentMaxTokens = append(sentMaxTokens, mt)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-sonnet-4-5\",\"usage\":{\"input_tokens\":10,\"output_tokens\":0}}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := llm.NewClient(cfg, hooks, srv.Client())
	testProv := prov
	testProv.URL = srv.URL

	models, err := client.Models(context.Background(), testProv)
	if err != nil {
		t.Fatalf("Models Fehler: %v", err)
	}
	if gotQuery != "limit=1000" {
		t.Fatalf("Models Query = %q, erwartet limit=1000", gotQuery)
	}
	if !slices.Equal(models, []string{"claude-haiku-4-5", "claude-sonnet-4-5"}) {
		t.Fatalf("Models = %v", models)
	}
	if gotXAPIKey != "sk-ant-test-key" || gotAuthHeader != "" || gotVersion != "2023-06-01" {
		t.Fatalf("Auth/Version-Header unerwartet: x-api-key=%q Authorization=%q version=%q", gotXAPIKey, gotAuthHeader, gotVersion)
	}

	// Zwei Requests für dasselbe Modell: GET /models/<id> darf nur 1x aufgerufen werden.
	for i := 0; i < 2; i++ {
		if _, err := client.Complete(context.Background(), llm.Request{
			Provider: testProv,
			Model:    "claude-sonnet-4-5",
			Messages: []llm.Message{{Role: "user", Content: "hi"}},
		}); err != nil {
			t.Fatalf("Complete #%d Fehler: %v", i+1, err)
		}
	}
	if modelInfoHits.Load() != 1 {
		t.Fatalf("GET /models/<id> Aufrufe = %d, erwartet 1 (Caching)", modelInfoHits.Load())
	}
	if !slices.Equal(sentMaxTokens, []float64{16384, 16384}) {
		t.Fatalf("Gesendete max_tokens = %v, erwartet [16384 16384]", sentMaxTokens)
	}
}

func TestAnthropicMessagesTurnMergingToolsImagesCacheCallingAndThinkingRoundtrip(t *testing.T) {
	cfg, hooks, _ := setupAnthropicTestPlugin(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")

	var capturedPayloads []map[string]any
	var reqSeq atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/models/"):
			_, _ = io.WriteString(w, `{"max_tokens":8192}`)
		case r.Method == http.MethodPost && r.URL.Path == "/messages":
			raw, _ := io.ReadAll(r.Body)
			var payload map[string]any
			_ = json.Unmarshal(raw, &payload)
			capturedPayloads = append(capturedPayloads, payload)

			w.Header().Set("Content-Type", "text/event-stream")
			if reqSeq.Add(1) == 1 {
				_, _ = io.WriteString(w, strings.Join([]string{
					`event: message_start`,
					`data: {"type":"message_start","message":{"model":"claude-sonnet-4-5","usage":{"input_tokens":100,"cache_read_input_tokens":400,"cache_creation_input_tokens":50,"output_tokens":0}}}`,
					``,
					`event: content_block_start`,
					`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
					``,
					`event: content_block_delta`,
					`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"step 1"}}`,
					``,
					`event: content_block_delta`,
					`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-abc"}}`,
					``,
					`event: content_block_stop`,
					`data: {"type":"content_block_stop","index":0}`,
					``,
					`event: content_block_start`,
					`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
					``,
					`event: content_block_delta`,
					`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Ich prüfe das."}}`,
					``,
					`event: content_block_stop`,
					`data: {"type":"content_block_stop","index":1}`,
					``,
					`event: content_block_start`,
					`data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"terminal","input":{}}}`,
					``,
					`event: content_block_delta`,
					`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"command\":\"ls\"}"}}`,
					``,
					`event: content_block_stop`,
					`data: {"type":"content_block_stop","index":2}`,
					``,
					`event: message_delta`,
					`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":25}}`,
					``,
					`event: message_stop`,
					`data: {"type":"message_stop"}`,
					``,
				}, "\n"))
				return
			}
			_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-sonnet-4-5\",\"usage\":{\"input_tokens\":10,\"output_tokens\":0}}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"fertig\"}}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var callingCount atomic.Int32
	hooks.After("llm.calling", 0, func(_ *core.Call) error {
		callingCount.Add(1)
		return nil
	})

	client := llm.NewClient(cfg, hooks, srv.Client())
	prov := Preset()
	prov.URL = srv.URL

	var streamedText, streamedThink strings.Builder
	var onCalls []llm.ToolCall

	resp, err := client.Complete(context.Background(), llm.Request{
		Provider: prov,
		Model:    "claude-sonnet-4-5",
		Messages: []llm.Message{
			{Role: "system", Content: "Systemregel"},
			{Role: "user", Content: "Erster Teil"},
			{
				Role: "user",
				Content: []llm.ContentPart{
					{Type: "text", Text: "Mit Bild"},
					{Type: "image_url", ImageURL: &llm.ImageURL{URL: "data:image/png;base64,iVBORw=="}},
				},
			},
		},
		Tools: []llm.ToolDef{
			{
				Type: "function",
				Function: llm.ToolDefFunction{
					Name:        "terminal",
					Description: "Shell",
					Parameters:  map[string]any{"type": "object"},
				},
			},
		},
		OnText:  func(s string) { streamedText.WriteString(s) },
		OnThink: func(s string) { streamedThink.WriteString(s) },
		OnCall:  func(tc llm.ToolCall) { onCalls = append(onCalls, tc) },
	})
	if err != nil {
		t.Fatalf("Complete #1 Fehler: %v", err)
	}

	p0 := capturedPayloads[0]
	if p0["system"] != "Systemregel" {
		t.Fatalf("Top-Level system = %#v, erwartet \"Systemregel\"", p0["system"])
	}
	cc, _ := p0["cache_control"].(map[string]any)
	if cc["type"] != "ephemeral" {
		t.Fatalf("Top-Level cache_control = %#v, erwartet ephemeral", p0["cache_control"])
	}
	msgs0, _ := p0["messages"].([]any)
	if len(msgs0) != 1 {
		t.Fatalf("Aufeinanderfolgende User-Messages hätten zusammengeführt werden müssen, bekam %d: %#v", len(msgs0), msgs0)
	}
	firstUser := msgs0[0].(map[string]any)
	userBlocks := firstUser["content"].([]any)
	if len(userBlocks) != 3 {
		t.Fatalf("Erwartete 3 gemergte User-Blöcke (text, text, image), bekam %#v", userBlocks)
	}
	imgBlock := userBlocks[2].(map[string]any)
	imgSrc := imgBlock["source"].(map[string]any)
	if imgBlock["type"] != "image" || imgSrc["type"] != "base64" || imgSrc["media_type"] != "image/png" || imgSrc["data"] != "iVBORw==" {
		t.Fatalf("Base64-Bildblock unerwartet: %#v", imgBlock)
	}

	// Usage-Mapping prüfen
	if resp.Usage.PromptTokens != 550 || resp.Usage.CachedTokens != 400 || resp.Usage.CompletionTokens != 25 || resp.Usage.TotalTokens != 575 {
		t.Fatalf("Usage unerwartet: %#v", resp.Usage)
	}
	if streamedText.String() != "Ich prüfe das." || streamedThink.String() != "step 1" {
		t.Fatalf("Stream-Callbacks unerwartet: text=%q think=%q", streamedText.String(), streamedThink.String())
	}
	if callingCount.Load() == 0 {
		t.Fatal("llm.Calling() wurde bei Tool-Call-Deltas nicht gemeldet")
	}
	if len(onCalls) != 1 || onCalls[0].ID != "toolu_1" || onCalls[0].Function.Name != "terminal" || onCalls[0].Function.Arguments != `{"command":"ls"}` {
		t.Fatalf("ToolCalls unerwartet: %#v", onCalls)
	}
	if resp.Message.Extras["llm.reasoning"] != "step 1" {
		t.Fatalf("Extras[llm.reasoning] = %#v, erwartet \"step 1\"", resp.Message.Extras["llm.reasoning"])
	}
	if _, ok := resp.Message.Extras["anthropic.content"]; !ok {
		t.Fatalf("Extras[anthropic.content] fehlt: %#v", resp.Message.Extras)
	}

	// 2. Turn: Assistant-Message (inkl. anthropic.content) + Tool-Result + User-Nachricht (merged!)
	_, err = client.Complete(context.Background(), llm.Request{
		Provider: prov,
		Model:    "claude-sonnet-4-5",
		Messages: []llm.Message{
			{Role: "system", Content: "Systemregel"},
			{Role: "user", Content: "hi"},
			resp.Message,
			{Role: "tool", ToolCallID: "toolu_1", Name: "terminal", Content: "file1"},
			{Role: "user", Content: "und weiter"},
		},
	})
	if err != nil {
		t.Fatalf("Complete #2 Fehler: %v", err)
	}

	msgs1 := capturedPayloads[1]["messages"].([]any)
	if len(msgs1) != 3 {
		t.Fatalf("Turn-Alternierung unerwartet (%d Turns): %#v", len(msgs1), msgs1)
	}
	asstMsg := msgs1[1].(map[string]any)
	asstBlocks := asstMsg["content"].([]any)
	if len(asstBlocks) != 3 || asstBlocks[0].(map[string]any)["type"] != "thinking" || asstBlocks[0].(map[string]any)["signature"] != "sig-abc" {
		t.Fatalf("anthropic.content nicht unverändert zurückgesendet: %#v", asstBlocks)
	}
	mergedToolAndUser := msgs1[2].(map[string]any)
	if mergedToolAndUser["role"] != "user" || len(mergedToolAndUser["content"].([]any)) != 2 {
		t.Fatalf("tool + user hätten als ein user-Turn gemergt werden müssen: %#v", mergedToolAndUser)
	}
}

func TestAnthropicThinking400RecoveryRefusalAndStreamErrors(t *testing.T) {
	cfg, hooks, _ := setupAnthropicTestPlugin(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")

	// 1. HTTP 400 wegen ungültigem thinking-Block -> einmalige Wiederholung ohne gespeicherte Blöcke
	var payloads [][]map[string]any
	var attemptSeq atomic.Int32
	recoverySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"max_tokens":4096}`)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var p map[string]any
		_ = json.Unmarshal(raw, &p)
		msgs, _ := p["messages"].([]any)
		var parsed []map[string]any
		for _, m := range msgs {
			parsed = append(parsed, m.(map[string]any))
		}
		payloads = append(payloads, parsed)

		if attemptSeq.Add(1) == 1 {
			http.Error(w, `{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid thinking signature"}}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-sonnet-4-5\",\"usage\":{\"input_tokens\":5,\"output_tokens\":0}}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"recovered\"}}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer recoverySrv.Close()

	client := llm.NewClient(cfg, hooks, recoverySrv.Client())
	prov := Preset()
	prov.URL = recoverySrv.URL

	resp, err := client.Complete(context.Background(), llm.Request{
		Provider: prov,
		Model:    "claude-sonnet-4-5",
		Messages: []llm.Message{
			{Role: "user", Content: "hi"},
			{
				Role:    "assistant",
				Content: "alt",
				Extras: map[string]any{
					"anthropic.content": []map[string]any{
						{"type": "thinking", "thinking": "stale", "signature": "bad-sig"},
						{"type": "text", "text": "alt"},
					},
				},
			},
			{Role: "user", Content: "weiter"},
		},
	})
	if err != nil {
		t.Fatalf("Thinking-400-Recovery fehlgeschlagen: %v", err)
	}
	if resp.Message.Text() != "recovered" || attemptSeq.Load() != 2 {
		t.Fatalf("Recovery unerwartet: text=%q attempts=%d", resp.Message.Text(), attemptSeq.Load())
	}
	retryAsstBlocks := payloads[1][1]["content"].([]any)
	if len(retryAsstBlocks) != 1 || retryAsstBlocks[0].(map[string]any)["type"] != "text" {
		t.Fatalf("Zweiter Versuch hätte ohne thinking-Block senden müssen: %#v", retryAsstBlocks)
	}

	// 2. stop_reason == "refusal" -> Fehler
	refusalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"max_tokens":4096}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-sonnet-4-5\",\"usage\":{\"input_tokens\":5,\"output_tokens\":0}}}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"refusal\"},\"usage\":{\"output_tokens\":1}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer refusalSrv.Close()

	refProv := prov
	refProv.URL = refusalSrv.URL
	if _, err := llm.NewClient(cfg, hooks, refusalSrv.Client()).Complete(context.Background(), llm.Request{
		Provider: refProv,
		Model:    "claude-sonnet-4-5",
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
	}); err == nil || !strings.Contains(err.Error(), "refusal") {
		t.Fatalf("stop_reason=refusal hätte Fehler liefern müssen, bekam %v", err)
	}

	// 3. overloaded_error / rate_limit_error -> llm.ErrUnavailable + Retry
	var errSeq atomic.Int32
	unavailSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"max_tokens":4096}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch errSeq.Add(1) {
		case 1:
			_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n")
		case 2:
			_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"Too many requests\"}}\n\n")
		default:
			_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-sonnet-4-5\",\"usage\":{\"input_tokens\":5,\"output_tokens\":0}}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		}
	}))
	defer unavailSrv.Close()

	unavailClient := llm.NewClient(cfg, hooks, unavailSrv.Client())
	unavailClient.Sleep = func(_ context.Context, _ time.Duration) error { return nil }
	unavailProv := prov
	unavailProv.URL = unavailSrv.URL
	res, err := unavailClient.Complete(context.Background(), llm.Request{
		Provider: unavailProv,
		Model:    "claude-sonnet-4-5",
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
	})
	if err != nil || res.Message.Text() != "ok" || errSeq.Load() != 3 {
		t.Fatalf("overloaded_error/rate_limit_error Retry unerwartet: err=%v text=%q attempts=%d", err, res.Message.Text(), errSeq.Load())
	}

	// Direkte Prüfung: overloaded_error -> ErrUnavailable, invalid_request_error -> nicht Unavailable
	if !errors.Is(classifyAnthropicError("overloaded_error", "busy"), llm.ErrUnavailable) {
		t.Fatal("overloaded_error muss llm.ErrUnavailable wrappen")
	}
	if llm.IsUnavailable(classifyAnthropicError("invalid_request_error", "bad")) {
		t.Fatal("invalid_request_error darf nicht Unavailable sein")
	}
}

func TestAnthropicCacheCreationSplitAndRateLimitHeaders(t *testing.T) {
	cfg, hooks, _ := setupAnthropicTestPlugin(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"max_tokens":4096}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("anthropic-ratelimit-unified-5h-utilization", "0.18")
		w.Header().Set("anthropic-ratelimit-unified-5h-reset", "1792500000")
		w.Header().Set("anthropic-ratelimit-unified-7d_sonnet-utilization", "0.42")
		w.Header().Set("anthropic-ratelimit-unified-7d_sonnet-reset", "1793000000")
		w.Header().Set("anthropic-ratelimit-unified-7d-utilization", "0.75")
		_, _ = io.WriteString(w, "event: message_start\n"+
			"data: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":100,\"output_tokens\":0,\"cache_read_input_tokens\":200,\"cache_creation_input_tokens\":150,\"cache_creation\":{\"ephemeral_5m_input_tokens\":100,\"ephemeral_1h_input_tokens\":50}}}}\n\n"+
			"event: content_block_start\n"+
			"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"ok\"}}\n\n"+
			"event: message_delta\n"+
			"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":25}}\n\n"+
			"event: message_stop\n"+
			"data: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	client := llm.NewClient(cfg, hooks, srv.Client())
	prov := llm.Provider{Name: "anthropic", URL: srv.URL, API: "anthropic", Key: "sk-ant-test", HasKey: true}
	resp, err := client.Complete(context.Background(), llm.Request{
		Provider: prov,
		Model:    "claude-sonnet-4-6",
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Complete Fehler: %v", err)
	}
	if resp.Usage.PromptTokens != 450 || resp.Usage.CachedTokens != 200 || resp.Usage.CacheWriteTokens != 100 || resp.Usage.CacheWriteLongTokens != 50 || resp.Usage.CompletionTokens != 25 {
		t.Fatalf("unerwartete Usage: %+v", resp.Usage)
	}
	if resp.RateLimits == nil || resp.RateLimits.FiveHour == nil || resp.RateLimits.Secondary == nil {
		t.Fatalf("erwartete RateLimits, bekam %+v", resp.RateLimits)
	}
	if resp.RateLimits.FiveHour.UsedPercent != 18 || resp.RateLimits.FiveHour.ResetAt != 1792500000 {
		t.Fatalf("5h Limit unerwartet: %+v", resp.RateLimits.FiveHour)
	}
	if resp.RateLimits.Secondary.UsedPercent != 42 || resp.RateLimits.SecondaryLabel != "Wk" || resp.RateLimits.Secondary.ResetAt != 1793000000 {
		t.Fatalf("modellabhängiges 7d_sonnet Limit unerwartet: %+v", resp.RateLimits)
	}

	// 0.0 wird nicht verworfen; Fallback auf 7d bei generischem Modell.
	hdr := http.Header{}
	hdr.Set("anthropic-ratelimit-unified-5h-utilization", "0")
	hdr.Set("anthropic-ratelimit-unified-7d_opus-utilization", "0.61")
	hdr.Set("anthropic-ratelimit-unified-7d-utilization", "0.33")
	opusLimits := parseAnthropicRateLimits(hdr, "anthropic", "claude-opus-4-6")
	if opusLimits == nil || opusLimits.FiveHour == nil || opusLimits.FiveHour.UsedPercent != 0 || opusLimits.Secondary == nil || opusLimits.Secondary.UsedPercent != 61 {
		t.Fatalf("Opus/0%% RateLimits unerwartet: %+v", opusLimits)
	}

	// Überschreitung (> 1.0) wird ebenfalls als Faktor auf 100% umgerechnet (1.05 -> 105%).
	overHdr := http.Header{}
	overHdr.Set("anthropic-ratelimit-unified-5h-utilization", "1.05")
	overLimits := parseAnthropicRateLimits(overHdr, "anthropic", "claude-sonnet-4-6")
	if overLimits == nil || overLimits.FiveHour == nil || overLimits.FiveHour.UsedPercent < 104.9 || overLimits.FiveHour.UsedPercent > 105.1 {
		t.Fatalf("Utilization 1.05 muss 105%% ergeben, bekam %+v", overLimits)
	}
}

func TestAnthropicRateLimitEvidenceAndAPIKeyReadiness(t *testing.T) {
	fixedNow := time.Date(2026, 12, 17, 14, 0, 0, 0, time.UTC)
	adapter := NewAdapter()
	adapter.Now = func() time.Time { return fixedNow }

	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("HOME", filepath.Join(t.TempDir(), "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("ANTHROPIC_API_KEY", "")

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	cfg, err := core.NewConfigWithHooks(t.TempDir(), "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	adapter.Config = cfg
	k := core.NewKernel(cfg, hooks, cmds, plugins, nil)
	plugins.RegisterBundled(adapter.Plugin())
	if err := k.Configure(nil); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"max_tokens":4096}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("anthropic-ratelimit-unified-5h-utilization", "0.18")
		w.Header().Set("anthropic-ratelimit-unified-5h-reset", "1792500000")
		w.Header().Set("anthropic-ratelimit-unified-7d_sonnet-utilization", "0.42")
		w.Header().Set("anthropic-ratelimit-unified-7d_sonnet-reset", "1793000000")
		_, _ = io.WriteString(w, "event: message_start\n"+
			"data: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":10,\"output_tokens\":0}}}\n\n"+
			"event: content_block_start\n"+
			"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"ok\"}}\n\n"+
			"event: message_delta\n"+
			"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n"+
			"event: message_stop\n"+
			"data: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	client := llm.NewClient(cfg, hooks, srv.Client())
	prov := llm.Provider{Name: "anthropic", URL: srv.URL, API: "anthropic", Key: "sk-ant-ev-secret", HasKey: true}

	ar := client.CheckAuthReady(context.Background(), prov)
	if ar.Status != llm.AuthStatusAvailable || ar.Mode != llm.AuthModeAPIKey {
		t.Fatalf("API-Key AuthReadiness unerwartet: %+v", ar)
	}
	if strings.Contains(ar.AuthContextHash, "sk-ant-ev-secret") || strings.Contains(ar.Reason, "sk-ant-ev-secret") {
		t.Fatal("AuthReadiness darf kein Secret enthalten")
	}

	resp, err := client.Complete(context.Background(), llm.Request{
		Provider: prov,
		Model:    "claude-sonnet-4-6",
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Complete Fehler: %v", err)
	}
	if resp.RateLimits == nil || resp.RateLimits.Evidence == nil {
		t.Fatalf("RateLimitEvidence fehlt: %+v", resp.RateLimits)
	}
	ev := resp.RateLimits.Evidence
	if !ev.ObservedAt.Equal(fixedNow) {
		t.Fatalf("ObservedAt = %v, erwartet %v", ev.ObservedAt, fixedNow)
	}
	if ev.MaxAgeSeconds != llm.DefaultRateLimitMaxAgeSeconds {
		t.Fatalf("MaxAgeSeconds = %d, erwartet %d", ev.MaxAgeSeconds, llm.DefaultRateLimitMaxAgeSeconds)
	}
	if ev.Source != "anthropic-headers" || ev.Endpoint != srv.URL+"/messages" || ev.Model != "claude-sonnet-4-6" {
		t.Fatalf("Evidence-Metadaten unerwartet: %+v", ev)
	}
	if ev.AuthContextHash != ar.AuthContextHash {
		t.Fatalf("Evidence.AuthContextHash (%q) != CheckAuthReady.AuthContextHash (%q)", ev.AuthContextHash, ar.AuthContextHash)
	}
	if ev.RemainingPct == nil || *ev.RemainingPct != 58 {
		t.Fatalf("RemainingPct = %v, erwartet 58", ev.RemainingPct)
	}
	if !ev.ResetAt.Equal(time.Unix(1793000000, 0).UTC()) {
		t.Fatalf("ResetAt = %v, erwartet %v", ev.ResetAt, time.Unix(1793000000, 0).UTC())
	}
}

func TestAnthropicMessageStartOnlySSETimeoutStaysLocalTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10}}}\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	adapter := NewAdapter()
	client := llm.NewClient(nil, core.NewHookRegistry(), srv.Client())
	client.SSEIdleTimeout = 40 * time.Millisecond

	_, err := adapter.Complete(context.Background(), client, llm.Request{
		Provider: llm.Provider{Name: "anthropic", URL: srv.URL, Key: "sk-ant-test", HasKey: true},
		Model:    "claude-sonnet-4-5",
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
		Body:     map[string]any{"max_tokens": 1024},
	})
	if !errors.Is(err, llm.ErrUnavailable) || !errors.Is(err, llm.ErrLocalTimeout) {
		t.Fatalf("erwartet ErrUnavailable+ErrLocalTimeout nach reinem message_start, bekam: %v", err)
	}
	if errors.Is(err, llm.ErrStreamLost) {
		t.Fatalf("Timeout nach reinem message_start darf kein ErrStreamLost sein: %v", err)
	}
}

func TestAnthropicCachesRateLimitsOn429AndServesHook(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", filepath.Join(tmp, "home"))
	t.Setenv("S0LITE_HOME", filepath.Join(tmp, "s0lite"))
	now := time.Date(2026, 12, 25, 22, 0, 0, 0, time.UTC)
	resetAt := strconv.FormatInt(now.Add(20*time.Minute).Unix(), 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("anthropic-ratelimit-unified-5h-utilization", "1.0")
		w.Header().Set("anthropic-ratelimit-unified-5h-reset", resetAt)
		w.Header().Set("Retry-After", "1200")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Error"}}`))
	}))
	defer srv.Close()

	adapter := NewAdapter()
	adapter.Now = func() time.Time { return now }
	hooks := core.NewHookRegistry()
	plugins := core.NewPluginRegistry()
	cfg, err := core.NewConfigWithHooks(t.TempDir(), "", hooks)
	if err != nil {
		t.Fatalf("NewConfigWithHooks: %v", err)
	}
	k := core.NewKernel(cfg, hooks, core.NewCommandRegistry(), plugins, nil)
	plugins.RegisterBundled(adapter.Plugin())
	if err := k.Configure(nil); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	client := llm.NewClient(cfg, hooks, srv.Client())
	prov := llm.Provider{
		Name:   "anthropic",
		URL:    srv.URL,
		API:    "anthropic",
		Key:    "sk-ant-test",
		HasKey: true,
	}

	_, err = adapter.Complete(context.Background(), client, llm.Request{
		Provider: prov,
		Model:    "claude-sonnet-4-6",
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
		Body:     map[string]any{"max_tokens": 1024},
	})
	var httpErr *llm.HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("erwartete HTTP 429 Fehler, bekam %v", err)
	}

	handled := false
	res, hookErr := hooks.InvokeContext(context.Background(), "llm.rate_limits", nil, prov, "claude-sonnet-4-6", &handled)
	if hookErr != nil {
		t.Fatalf("llm.rate_limits Hook-Fehler: %v", hookErr)
	}
	if !handled {
		t.Fatal("erwartete handled=true nach gecachter 429-Antwort")
	}
	rl, ok := res.(*llm.RateLimits)
	if !ok || rl == nil || rl.Evidence == nil || rl.Evidence.RemainingPct == nil {
		t.Fatalf("erwartete gecachte RateLimits mit Evidence, bekam %#v", res)
	}
	if *rl.Evidence.RemainingPct != 0 {
		t.Fatalf("erwartete RemainingPct=0 bei 1.0 Auslastung, bekam %v", *rl.Evidence.RemainingPct)
	}
}
