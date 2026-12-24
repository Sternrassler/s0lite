package gemini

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
	"github.com/Sternrassler/s0lite/internal/llm"
)

func setupGeminiTestPlugin(t *testing.T) (*core.Config, *core.HookRegistry, *core.PluginRegistry) {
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

func TestGeminiPresetAuthAndModelsFilter(t *testing.T) {
	cfg, hooks, _ := setupGeminiTestPlugin(t)
	t.Setenv("GEMINI_API_KEY", "AIza-test-key")

	prov, ok := llm.ProviderFromConfig(cfg, "gemini")
	if !ok {
		t.Fatal("Gemini-Preset fehlt nach core.config.load")
	}
	if prov.Title != "Google Gemini" || prov.URL != DefaultURL || prov.Key != "$GEMINI_API_KEY" || prov.EffectiveAPI() != "gemini" {
		t.Fatalf("Gemini-Preset unerwartet: %#v", prov)
	}
	if prov.Reasoning.Field != "generationConfig/thinkingConfig/thinkingLevel" || !slices.Equal(prov.Reasoning.Levels, []string{"minimal", "low", "medium", "high"}) {
		t.Fatalf("Reasoning-Config unerwartet: %#v", prov.Reasoning)
	}

	var gotQuery, gotGoogKey, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotGoogKey = r.Header.Get("x-goog-api-key")
		gotAuth = r.Header.Get("Authorization")
		if r.Method == http.MethodGet && r.URL.Path == "/models" {
			gotQuery = r.URL.RawQuery
			_, _ = io.WriteString(w, `{
				"models": [
					{"name": "models/gemini-2.5-pro", "supportedGenerationMethods": ["generateContent", "countTokens"]},
					{"name": "models/embedding-001", "supportedGenerationMethods": ["embedContent"]},
					{"name": "models/gemini-2.5-flash", "supportedGenerationMethods": ["generateContent"]}
				]
			}`)
			return
		}
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer srv.Close()

	client := llm.NewClient(cfg, hooks, srv.Client())
	testProv := prov
	testProv.URL = srv.URL

	models, err := client.Models(context.Background(), testProv)
	if err != nil {
		t.Fatalf("Models Fehler: %v", err)
	}
	if gotQuery != "pageSize=1000" {
		t.Fatalf("Models Query = %q, erwartet pageSize=1000", gotQuery)
	}
	if !slices.Equal(models, []string{"gemini-2.5-flash", "gemini-2.5-pro"}) {
		t.Fatalf("Gefilterte Modelle unerwartet: %v", models)
	}
	if gotGoogKey != "AIza-test-key" || gotAuth != "" {
		t.Fatalf("Auth-Header unerwartet: x-goog-api-key=%q Authorization=%q", gotGoogKey, gotAuth)
	}
}

func TestGeminiStreamGenerateContentToolsThoughtSignatureAndUsage(t *testing.T) {
	cfg, hooks, _ := setupGeminiTestPlugin(t)
	t.Setenv("GEMINI_API_KEY", "AIza-test-key")

	var capturedPaths []string
	var capturedQueries []string
	var capturedPayloads []map[string]any
	var reqSeq atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedPaths = append(capturedPaths, r.URL.Path)
		capturedQueries = append(capturedQueries, r.URL.RawQuery)
		raw, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)
		capturedPayloads = append(capturedPayloads, payload)

		w.Header().Set("Content-Type", "text/event-stream")
		if reqSeq.Add(1) == 1 {
			_, _ = io.WriteString(w, strings.Join([]string{
				`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Ich überlege...","thought":true}]}}]}`,
				``,
				`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Führe Tool aus.","thoughtSignature":"sig-xyz"},{"functionCall":{"name":"terminal","args":{"command":"pwd"}},"thoughtSignature":"sig-call"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":20,"totalTokenCount":130,"cachedContentTokenCount":80}}`,
				``,
			}, "\n"))
			return
		}
		_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"fertig\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":50,\"totalTokenCount\":55}}\n\n")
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
		Model:    "gemini-2.5-pro",
		Messages: []llm.Message{
			{Role: "system", Content: "Systeminstruktion"},
			{Role: "user", Content: "Teil 1"},
			{
				Role: "user",
				Content: []llm.ContentPart{
					{Type: "text", Text: "Bildanalyse"},
					{Type: "image_url", ImageURL: &llm.ImageURL{URL: "data:image/jpeg;base64,/9j/4AA="}},
				},
			},
		},
		Tools: []llm.ToolDef{
			{
				Type: "function",
				Function: llm.ToolDefFunction{
					Name:        "terminal",
					Description: "Run shell",
					Parameters:  map[string]any{"type": "object", "properties": map[string]any{"command": map[string]any{"type": "string"}}},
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

	if capturedPaths[0] != "/models/gemini-2.5-pro:streamGenerateContent" || capturedQueries[0] != "alt=sse" {
		t.Fatalf("Pfad/Query unerwartet: path=%q query=%q", capturedPaths[0], capturedQueries[0])
	}

	p0 := capturedPayloads[0]
	sysInstr, _ := p0["systemInstruction"].(map[string]any)
	sysParts, _ := sysInstr["parts"].([]any)
	if len(sysParts) != 1 || sysParts[0].(map[string]any)["text"] != "Systeminstruktion" {
		t.Fatalf("systemInstruction unerwartet: %#v", p0["systemInstruction"])
	}
	contents0 := p0["contents"].([]any)
	if len(contents0) != 1 {
		t.Fatalf("Aufeinanderfolgende User-Contents hätten gemergt werden müssen: %#v", contents0)
	}
	userParts := contents0[0].(map[string]any)["parts"].([]any)
	if len(userParts) != 3 {
		t.Fatalf("Erwartete 3 gemergte Parts, bekam %#v", userParts)
	}
	inline := userParts[2].(map[string]any)["inlineData"].(map[string]any)
	if inline["mimeType"] != "image/jpeg" || inline["data"] != "/9j/4AA=" {
		t.Fatalf("inlineData unerwartet: %#v", inline)
	}

	tools0 := p0["tools"].([]any)
	decls := tools0[0].(map[string]any)["functionDeclarations"].([]any)
	decl0 := decls[0].(map[string]any)
	if decl0["name"] != "terminal" || decl0["parametersJsonSchema"] == nil {
		t.Fatalf("Tools parametersJsonSchema unerwartet: %#v", decl0)
	}

	// Usage: completion = total - prompt = 130 - 100 = 30
	if resp.Usage.PromptTokens != 100 || resp.Usage.CompletionTokens != 30 || resp.Usage.TotalTokens != 130 || resp.Usage.CachedTokens != 80 {
		t.Fatalf("Usage unerwartet: %#v", resp.Usage)
	}
	if streamedText.String() != "Führe Tool aus." || streamedThink.String() != "Ich überlege..." {
		t.Fatalf("Stream-Callbacks unerwartet: text=%q think=%q", streamedText.String(), streamedThink.String())
	}
	if callingCount.Load() == 0 {
		t.Fatal("llm.Calling() wurde bei functionCall nicht ausgelöst")
	}
	if len(onCalls) != 1 || onCalls[0].ID != "call_1" || onCalls[0].Function.Name != "terminal" {
		t.Fatalf("Fehlende Call-ID hätte als call_1 erzeugt werden müssen: %#v", onCalls)
	}
	if resp.Message.Extras["llm.reasoning"] != "Ich überlege..." {
		t.Fatalf("Extras[llm.reasoning] = %#v", resp.Message.Extras["llm.reasoning"])
	}
	if _, ok := resp.Message.Extras["gemini.parts"]; !ok {
		t.Fatalf("Extras[gemini.parts] fehlt bei thoughtSignature: %#v", resp.Message.Extras)
	}

	// 2. Turn: gemini.parts unverändert zurücksenden + tool-Message (auch ohne msg.Name) -> functionResponse
	_, err = client.Complete(context.Background(), llm.Request{
		Provider: prov,
		Model:    "gemini-2.5-pro",
		Messages: []llm.Message{
			{Role: "user", Content: "hi"},
			resp.Message,
			{Role: "tool", ToolCallID: onCalls[0].ID, Content: "/tmp/work"},
		},
	})
	if err != nil {
		t.Fatalf("Complete #2 Fehler: %v", err)
	}

	contents1 := capturedPayloads[1]["contents"].([]any)
	if len(contents1) != 3 {
		t.Fatalf("Erwartete 3 alternierende Contents, bekam %#v", contents1)
	}
	modelContent := contents1[1].(map[string]any)
	if modelContent["role"] != "model" {
		t.Fatalf("Assistant-Rolle muss model sein, bekam %#v", modelContent["role"])
	}
	modelParts := modelContent["parts"].([]any)
	if len(modelParts) != 3 || modelParts[1].(map[string]any)["thoughtSignature"] != "sig-xyz" {
		t.Fatalf("gemini.parts wurden nicht unverändert zurückgesendet: %#v", modelParts)
	}
	fnResp := contents1[2].(map[string]any)["parts"].([]any)[0].(map[string]any)["functionResponse"].(map[string]any)
	if fnResp["name"] != "terminal" || fnResp["response"].(map[string]any)["result"] != "/tmp/work" {
		t.Fatalf("functionResponse unerwartet: %#v", fnResp)
	}
}

func TestGeminiBlockReasonAndStreamErrors(t *testing.T) {
	cfg, hooks, _ := setupGeminiTestPlugin(t)
	t.Setenv("GEMINI_API_KEY", "AIza-test-key")

	// 1. promptFeedback.blockReason -> klarer Fehler
	blockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"promptFeedback\":{\"blockReason\":\"SAFETY\",\"blockReasonMessage\":\"blocked content\"}}\n\n")
	}))
	defer blockSrv.Close()

	prov := Preset()
	prov.URL = blockSrv.URL
	_, err := llm.NewClient(cfg, hooks, blockSrv.Client()).Complete(context.Background(), llm.Request{
		Provider: prov,
		Model:    "gemini-2.5-flash",
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
	})
	if err == nil || !strings.Contains(err.Error(), "SAFETY") {
		t.Fatalf("blockReason SAFETY hätte klaren Fehler liefern müssen, bekam %v", err)
	}

	// 2. Stream-Error (RESOURCE_EXHAUSTED -> 429 / ErrUnavailable)
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"error\":{\"code\":429,\"message\":\"Quota exceeded\",\"status\":\"RESOURCE_EXHAUSTED\"}}\n\n")
	}))
	defer errSrv.Close()

	errClient := llm.NewClient(cfg, hooks, errSrv.Client())
	errClient.Hooks = core.NewHookRegistry()
	// Isolierte Prüfung ohne Patient-Endlosschleife via direktem Adapter-Aufruf:
	adapter := NewAdapter()
	errProv := prov
	errProv.URL = errSrv.URL
	_, streamErr := adapter.Complete(context.Background(), errClient, llm.Request{
		Provider: errProv,
		Model:    "gemini-2.5-flash",
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
	})
	if !errors.Is(streamErr, llm.ErrUnavailable) {
		t.Fatalf("RESOURCE_EXHAUSTED hätte ErrUnavailable liefern müssen, bekam %v", streamErr)
	}
}

func TestGeminiCheckAuthReadyAPIKeyAndHeader(t *testing.T) {
	cfg, hooks, _ := setupGeminiTestPlugin(t)
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv(EnvAccessToken, "")
	t.Setenv(EnvRefreshToken, "")

	client := llm.NewClient(cfg, hooks, nil)
	prov, ok := llm.ProviderFromConfig(cfg, PresetName)
	if !ok {
		t.Fatal("Gemini-Preset fehlt")
	}

	// 1. Fehlender API-Key -> excluded (api-key).
	missing := client.CheckAuthReady(context.Background(), prov)
	if missing.Status != llm.AuthStatusExcluded || missing.Mode != llm.AuthModeAPIKey || len(missing.AuthContextHash) != 64 {
		t.Fatalf("Fehlender GEMINI_API_KEY unerwartet: %+v", missing)
	}

	// 2. Gesetzter API-Key -> available (api-key), geheimnisfreier Hash.
	const secretKey = "AIza-secret-test-999"
	t.Setenv("GEMINI_API_KEY", secretKey)
	avail := client.CheckAuthReady(context.Background(), prov)
	if avail.Status != llm.AuthStatusAvailable || avail.Mode != llm.AuthModeAPIKey || len(avail.AuthContextHash) != 64 {
		t.Fatalf("Gesetzter GEMINI_API_KEY unerwartet: %+v", avail)
	}
	if strings.Contains(avail.AuthContextHash, secretKey) || strings.Contains(avail.Reason, secretKey) {
		t.Fatal("AuthReadiness darf kein Klartext-Secret enthalten")
	}

	// 3. Expliziter x-goog-api-key Header -> available (api-key).
	t.Setenv("GEMINI_API_KEY", "")
	hdrProv := prov.Clone()
	hdrProv.Headers = map[string]string{"x-goog-api-key": "AIza-hdr-secret"}
	hdrRes := client.CheckAuthReady(context.Background(), hdrProv)
	if hdrRes.Status != llm.AuthStatusAvailable || hdrRes.Mode != llm.AuthModeAPIKey {
		t.Fatalf("Expliziter x-goog-api-key Header unerwartet: %+v", hdrRes)
	}
}

func TestGeminiBuildPayloadAutoIncludeThoughts(t *testing.T) {
	// 1. thinkingLevel aktiv ohne explizites includeThoughts -> automatisch true
	p1 := buildGeminiPayload(llm.Request{
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
		Body: map[string]any{
			"generationConfig": map[string]any{
				"thinkingConfig": map[string]any{
					"thinkingLevel": "high",
				},
			},
		},
	})
	tc1 := p1["generationConfig"].(map[string]any)["thinkingConfig"].(map[string]any)
	if tc1["includeThoughts"] != true {
		t.Fatalf("includeThoughts = %#v, erwartet true", tc1["includeThoughts"])
	}

	// 2. Explizites includeThoughts=false bleibt respektiert
	p2 := buildGeminiPayload(llm.Request{
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
		Body: map[string]any{
			"generationConfig": map[string]any{
				"thinkingConfig": map[string]any{
					"thinkingLevel":   "high",
					"includeThoughts": false,
				},
			},
		},
	})
	tc2 := p2["generationConfig"].(map[string]any)["thinkingConfig"].(map[string]any)
	if tc2["includeThoughts"] != false {
		t.Fatalf("explizites includeThoughts=false wurde überschrieben: %#v", tc2["includeThoughts"])
	}

	// 3. Deaktiviertes Thinking (thinkingBudget=0 oder thinkingLevel=none) -> kein includeThoughts
	p3 := buildGeminiPayload(llm.Request{
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
		Body: map[string]any{
			"generationConfig": map[string]any{
				"thinkingConfig": map[string]any{
					"thinkingBudget": 0,
				},
			},
		},
	})
	tc3 := p3["generationConfig"].(map[string]any)["thinkingConfig"].(map[string]any)
	if _, exists := tc3["includeThoughts"]; exists {
		t.Fatalf("bei thinkingBudget=0 darf includeThoughts nicht gesetzt werden: %#v", tc3)
	}
}

func TestGeminiRespectsClientSSEIdleTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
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
		Provider: llm.Provider{Name: "gemini", URL: srv.URL, Key: "AIza-test", HasKey: true},
		Model:    "gemini-2.5-pro",
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
	})
	if !errors.Is(err, llm.ErrLocalTimeout) || !errors.Is(err, llm.ErrUnavailable) {
		t.Fatalf("erwartet ErrUnavailable+ErrLocalTimeout via client.SSEIdleTimeout, bekam: %v", err)
	}
}
