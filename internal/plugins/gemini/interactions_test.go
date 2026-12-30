package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/auth"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func TestInteractionsPresetRoutingAndBackwardCompat(t *testing.T) {
	adapter := newAdapter()
	cfg, hooks, _ := setupUltraTestPlugin(t, adapter)

	ultraProv, ok := llm.ProviderFromConfig(cfg, UltraPresetName)
	if !ok {
		t.Fatal("google-ai-ultra Preset fehlt")
	}
	if ultraProv.EffectiveAPI() != InteractionsAPI || InteractionsAPI != "google-interactions" {
		t.Fatalf("ultraPreset EffectiveAPI = %q, erwartet %q", ultraProv.EffectiveAPI(), InteractionsAPI)
	}

	// Custom-API-Key Override ohne explizites api-Feld bleibt abwärtskompatibel auf gemini (streamGenerateContent).
	if err := cfg.Save(map[string]any{
		"providers": map[string]any{
			UltraPresetName: map[string]any{
				"key": "$GEMINI_API_KEY",
			},
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Reload(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GEMINI_API_KEY", "AIza-compat-key")

	compatProv, _ := llm.ProviderFromConfig(cfg, UltraPresetName)
	if compatProv.EffectiveAPI() != PresetName || isUltraMode(compatProv) {
		t.Fatalf("Custom-API-Key Override sollte abwärtskompatibel gemini ohne DPoP sein: %#v", compatProv)
	}

	// Expliziter Override auf google-interactions + API-Key nutzt google-interactions mit x-goog-api-key.
	var seenPath, seenGoogKey, seenAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		seenGoogKey = r.Header.Get("x-goog-api-key")
		seenAuth = r.Header.Get("Authorization")
		if r.Method == http.MethodGet && r.URL.Path == "/models" {
			_, _ = io.WriteString(w, `{"models":[{"name":"models/gemini-2.5-pro","supportedGenerationMethods":["generateContent"]}]}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, ":streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"gemini-compat-ok\"}]},\"finishReason\":\"STOP\"}]}\n\n")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, strings.Join([]string{
			`event: step.start`,
			`data: {"index":0,"step":{"type":"model_output"}}`,
			``,
			`event: step.delta`,
			`data: {"index":0,"delta":{"type":"text","text":"ok"}}`,
			``,
			`event: step.stop`,
			`data: {"index":0}`,
			``,
			`event: interaction.completed`,
			`data: {"interaction":{"status":"completed","usage":{"total_input_tokens":5,"total_output_tokens":2,"total_tokens":7}}}`,
			``,
		}, "\n"))
	}))
	defer srv.Close()

	if err := cfg.Save(map[string]any{
		"providers": map[string]any{
			UltraPresetName: map[string]any{
				"api": InteractionsAPI,
				"key": "$GEMINI_API_KEY",
				"url": srv.URL,
			},
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Reload(); err != nil {
		t.Fatal(err)
	}
	interKeyProv, _ := llm.ProviderFromConfig(cfg, UltraPresetName)
	if interKeyProv.EffectiveAPI() != InteractionsAPI {
		t.Fatalf("EffectiveAPI = %q, erwartet %q", interKeyProv.EffectiveAPI(), InteractionsAPI)
	}

	client := llm.NewClient(cfg, hooks, srv.Client())
	if ready := client.CheckAuthReady(context.Background(), interKeyProv); ready.Status != llm.AuthStatusAvailable || ready.Mode != llm.AuthModeAPIKey {
		t.Fatalf("CheckAuthReady für google-interactions + API-Key unerwartet: %+v", ready)
	}
	models, err := client.Models(context.Background(), interKeyProv)
	if err != nil || !slices.Equal(models, []string{"gemini-2.5-pro"}) {
		t.Fatalf("Models für google-interactions unerwartet: models=%v err=%v", models, err)
	}

	resp, err := client.Complete(context.Background(), llm.Request{
		Provider: interKeyProv,
		Model:    "gemini-2.5-pro",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Complete für google-interactions + API-Key fehlgeschlagen: %v", err)
	}
	if seenPath != "/interactions:createPerUserQuota" || seenGoogKey != "AIza-compat-key" || seenAuth != "" {
		t.Fatalf("Request/Auth unerwartet: path=%q key=%q auth=%q", seenPath, seenGoogKey, seenAuth)
	}
	if resp.Message.Text() != "ok" {
		t.Fatalf("Antworttext = %q, erwartet ok", resp.Message.Text())
	}

	// Leeres Modell wird abgelehnt.
	if _, err := adapter.CompleteInteractions(context.Background(), client, llm.Request{Provider: interKeyProv, Model: "  "}); err == nil {
		t.Fatal("Leeres Modell hätte Fehler liefern müssen")
	}

	// Abwärtskompatibilität für extras.auth in {api-key, apikey, api_key} + Header-Key ohne explizites key/api-Feld.
	for _, authMode := range []string{"api-key", "apikey", "api_key"} {
		t.Run("extras_auth_"+authMode, func(t *testing.T) {
			freshCfg, freshHooks, _ := setupUltraTestPlugin(t, newAdapter())
			t.Setenv("GEMINI_API_KEY", "AIza-compat-key")
			if err := freshCfg.Save(map[string]any{
				"providers": map[string]any{
					UltraPresetName: map[string]any{
						"url":     srv.URL,
						"extras":  map[string]any{"auth": authMode},
						"headers": map[string]any{"x-goog-api-key": "$GEMINI_API_KEY"},
					},
				},
			}, true); err != nil {
				t.Fatal(err)
			}
			if err := freshCfg.Reload(); err != nil {
				t.Fatal(err)
			}
			extrasAuthProv, _ := llm.ProviderFromConfig(freshCfg, UltraPresetName)
			if extrasAuthProv.EffectiveAPI() != PresetName || isUltraOAuthActive(extrasAuthProv, freshCfg, nil, "") {
				t.Fatalf("extras.auth=%q ohne explizites api muss auf %q ohne Ultra-OAuth zurückfallen, bekam %#v", authMode, PresetName, extrasAuthProv)
			}
			if _, hasDPoP := extrasAuthProv.Extras["dpop"]; hasDPoP {
				t.Fatalf("extras.auth=%q darf kein Preset-DPoP erben: %#v", authMode, extrasAuthProv.Extras)
			}
			freshClient := llm.NewClient(freshCfg, freshHooks, srv.Client())
			if ready := freshClient.CheckAuthReady(context.Background(), extrasAuthProv); ready.Status != llm.AuthStatusAvailable || ready.Mode != llm.AuthModeAPIKey {
				t.Fatalf("CheckAuthReady für extras.auth=%q unerwartet: %+v", authMode, ready)
			}
			seenPath, seenGoogKey, seenAuth = "", "", ""
			compatResp, err := freshClient.Complete(context.Background(), llm.Request{
				Provider: extrasAuthProv,
				Model:    "gemini-2.5-pro",
				Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
			})
			if err != nil {
				t.Fatalf("Complete für extras.auth=%q fehlgeschlagen: %v", authMode, err)
			}
			if seenPath != "/models/gemini-2.5-pro:streamGenerateContent" || seenGoogKey != "AIza-compat-key" || seenAuth != "" {
				t.Fatalf("extras.auth=%q muss über streamGenerateContent mit x-goog-api-key laufen: path=%q key=%q auth=%q", authMode, seenPath, seenGoogKey, seenAuth)
			}
			if compatResp.Message.Text() != "gemini-compat-ok" {
				t.Fatalf("Antworttext für extras.auth=%q = %q, erwartet gemini-compat-ok", authMode, compatResp.Message.Text())
			}
		})
	}
}

func TestInteractionsUltraOAuthBearerWithoutDPoPHeader(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)
	key, err := auth.GenerateDPoPKey()
	if err != nil {
		t.Fatal(err)
	}
	keyStr, err := auth.MarshalDPoPKey(key)
	if err != nil {
		t.Fatal(err)
	}

	var gotMethod, gotPath, gotAuth, gotDPoP, gotGoogKey string
	var gotPayload map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotDPoP = r.Header.Get("DPoP")
		gotGoogKey = r.Header.Get("x-goog-api-key")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotPayload)

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, strings.Join([]string{
			`event: step.start`,
			`data: {"event_type":"step.start","index":0,"step":{"type":"model_output"}}`,
			``,
			`event: step.delta`,
			`data: {"event_type":"step.delta","index":0,"delta":{"type":"text","text":"Hallo "}}`,
			``,
			`event: step.delta`,
			`data: {"event_type":"step.delta","index":0,"delta":{"type":"text","text":"Ultra"}}`,
			``,
			`event: step.stop`,
			`data: {"event_type":"step.stop","index":0}`,
			``,
			`event: interaction.completed`,
			`data: {"event_type":"interaction.completed","interaction":{"status":"completed","usage":{"total_input_tokens":12,"total_output_tokens":4,"total_tokens":16}}}`,
			``,
		}, "\n"))
	}))
	defer srv.Close()

	adapter := newAdapter()
	adapter.Now = func() time.Time { return fakeNow }
	cfg, hooks, _ := setupUltraTestPlugin(t, adapter)
	if err := adapter.ultraStore(cfg).Save(context.Background(), UltraPresetName, auth.TokenSet{
		AccessToken:  "ya29.ultra-interactions-token",
		RefreshToken: "1//ultra-rt",
		TokenType:    "DPoP",
		ExpiresAt:    fakeNow.Add(1 * time.Hour),
		DPoPKey:      keyStr,
		DPoPNonce:    "nonce-1",
	}); err != nil {
		t.Fatal(err)
	}

	srvURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	googleHTTP := &http.Client{
		Transport: testutil.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
			cloned := r.Clone(r.Context())
			cloned.URL.Scheme = srvURL.Scheme
			cloned.URL.Host = srvURL.Host
			cloned.Host = srvURL.Host
			tr := srv.Client().Transport
			if tr == nil {
				tr = http.DefaultTransport
			}
			return tr.RoundTrip(cloned)
		}),
	}

	ultraProv, _ := llm.ProviderFromConfig(cfg, UltraPresetName)
	client := llm.NewClient(cfg, hooks, googleHTTP)

	var streamed strings.Builder
	resp, err := client.Complete(context.Background(), llm.Request{
		Provider: ultraProv,
		Model:    "models/gemini-2.5-pro",
		Headers: map[string]string{
			"DPoP":           "should-not-be-sent",
			"x-goog-api-key": "should-not-be-sent",
		},
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "Sag Hallo"}},
		OnText:   func(s string) { streamed.WriteString(s) },
	})
	if err != nil {
		t.Fatalf("Ultra Interactions Complete Fehler: %v", err)
	}

	if gotMethod != http.MethodPost || gotPath != "/v1beta/interactions:createPerUserQuota" {
		t.Fatalf("Method/Path unerwartet: %s %s", gotMethod, gotPath)
	}
	if gotAuth != "Bearer ya29.ultra-interactions-token" {
		t.Fatalf("Authorization Header = %q, erwartet Bearer ya29.ultra-interactions-token", gotAuth)
	}
	if gotDPoP != "" || gotGoogKey != "" {
		t.Fatalf("DPoP (%q) und x-goog-api-key (%q) dürfen bei Ultra OAuth nicht gesendet werden", gotDPoP, gotGoogKey)
	}
	if gotPayload["store"] != false || gotPayload["stream"] != true || gotPayload["model"] != "gemini-2.5-pro" {
		t.Fatalf("Top-Level Payload unerwartet: %#v", gotPayload)
	}
	if streamed.String() != "Hallo Ultra" || resp.Message.Text() != "Hallo Ultra" {
		t.Fatalf("Text unerwartet: streamed=%q msg=%q", streamed.String(), resp.Message.Text())
	}
	if resp.Usage.PromptTokens != 12 || resp.Usage.CompletionTokens != 4 || resp.Usage.TotalTokens != 16 {
		t.Fatalf("Usage unerwartet: %#v", resp.Usage)
	}
}

func TestInteractionsBuildPayloadMapping(t *testing.T) {
	payload := buildInteractionsPayload(llm.Request{
		Model: "models/gemini-3-pro",
		Body: map[string]any{
			"response_format": map[string]any{
				"type": "json_object",
			},
			"generationConfig": map[string]any{
				"thinkingConfig": map[string]any{
					"thinkingLevel": "HIGH",
				},
			},
		},
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: "System 1"},
			{Role: llm.RoleDeveloper, Content: "Developer 2"},
			{
				Role: llm.RoleUser,
				Content: []llm.ContentPart{
					{Type: llm.ContentTypeText, Text: "Sieh dir beide Bilder an"},
					{Type: llm.ContentTypeImageURL, ImageURL: &llm.ImageURL{URL: "data:image/png;base64,iVBORw0KGgo="}},
					{Type: llm.ContentTypeImageURL, ImageURL: &llm.ImageURL{URL: "https://example.com/cat.jpg"}},
				},
			},
			{
				Role:    llm.RoleAssistant,
				Content: "Ich rufe bash auf.",
				Extras: map[string]any{
					"llm.reasoning": "Muss erst Dateien prüfen",
				},
				ToolCalls: []llm.ToolCall{
					{
						ID:   "call_abc",
						Type: "function",
						Function: llm.ToolCallFunction{
							Name:      "bash",
							Arguments: `{"cmd":"ls -la"}`,
						},
					},
				},
			},
			{
				Role:       llm.RoleTool,
				ToolCallID: "call_abc",
				Content:    "README.md",
			},
		},
		Tools: []llm.ToolDef{
			{
				Type: "function",
				Function: llm.ToolDefFunction{
					Name:        "bash",
					Description: "Run shell command",
					Parameters:  map[string]any{"type": "object", "properties": map[string]any{"cmd": map[string]any{"type": "string"}}},
				},
			},
			{
				Type: "function",
				Function: llm.ToolDefFunction{
					Name: "ping",
				},
			},
		},
	})

	// JSON Roundtrip für uniforme Map-/Slice-Inspektion.
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var p map[string]any
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}

	if p["model"] != "gemini-3-pro" || p["store"] != false || p["stream"] != true {
		t.Fatalf("Basis-Felder unerwartet: %#v", p)
	}
	if _, hasRF := p["response_format"]; hasRF {
		t.Fatalf("OpenAI response_format muss für interactions:createPerUserQuota herausgefiltert werden: %#v", p["response_format"])
	}
	if p["system_instruction"] != "System 1\n\nDeveloper 2" {
		t.Fatalf("system_instruction = %#v", p["system_instruction"])
	}
	if _, hasCamel := p["generationConfig"]; hasCamel {
		t.Fatalf("generationConfig hätte entfernt werden müssen: %#v", p["generationConfig"])
	}
	genCfg, _ := p["generation_config"].(map[string]any)
	if genCfg["thinking_level"] != "high" || genCfg["thinking_summaries"] != "auto" {
		t.Fatalf("generation_config unerwartet: %#v", genCfg)
	}

	steps, _ := p["input"].([]any)
	if len(steps) != 5 {
		t.Fatalf("Erwartete 5 input-Steps (user_input, thought, model_output, function_call, function_result), bekam %d: %#v", len(steps), steps)
	}

	// Step 0: user_input mit Text, Base64-Bild und URI-Bild.
	s0 := steps[0].(map[string]any)
	if s0["type"] != "user_input" {
		t.Fatalf("Step 0 type = %v", s0["type"])
	}
	c0 := s0["content"].([]any)
	if len(c0) != 3 {
		t.Fatalf("user_input content len = %d: %#v", len(c0), c0)
	}
	if c0[0].(map[string]any)["type"] != "text" || c0[0].(map[string]any)["text"] != "Sieh dir beide Bilder an" {
		t.Fatalf("Text part unerwartet: %#v", c0[0])
	}
	imgInline := c0[1].(map[string]any)
	if imgInline["type"] != "image" || imgInline["mime_type"] != "image/png" || imgInline["data"] != "iVBORw0KGgo=" {
		t.Fatalf("Base64 image part unerwartet: %#v", imgInline)
	}
	imgURI := c0[2].(map[string]any)
	if imgURI["type"] != "image" || imgURI["uri"] != "https://example.com/cat.jpg" {
		t.Fatalf("URI image part unerwartet: %#v", imgURI)
	}

	// Step 1: thought (Fallback aus llm.reasoning).
	s1 := steps[1].(map[string]any)
	if s1["type"] != "thought" || s1["summary"].([]any)[0].(map[string]any)["text"] != "Muss erst Dateien prüfen" {
		t.Fatalf("Step 1 thought unerwartet: %#v", s1)
	}

	// Step 2: model_output.
	s2 := steps[2].(map[string]any)
	if s2["type"] != "model_output" || s2["content"].([]any)[0].(map[string]any)["text"] != "Ich rufe bash auf." {
		t.Fatalf("Step 2 model_output unerwartet: %#v", s2)
	}

	// Step 3: function_call.
	s3 := steps[3].(map[string]any)
	if s3["type"] != "function_call" || s3["id"] != "call_abc" || s3["name"] != "bash" {
		t.Fatalf("Step 3 function_call unerwartet: %#v", s3)
	}
	if args, _ := s3["arguments"].(map[string]any); args["cmd"] != "ls -la" {
		t.Fatalf("Step 3 arguments unerwartet: %#v", s3["arguments"])
	}

	// Step 4: function_result (Name über callNames aus ToolCallID aufgelöst).
	s4 := steps[4].(map[string]any)
	if s4["type"] != "function_result" || s4["call_id"] != "call_abc" || s4["name"] != "bash" {
		t.Fatalf("Step 4 function_result unerwartet: %#v", s4)
	}
	if res, _ := s4["result"].([]any); len(res) != 1 || res[0].(map[string]any)["text"] != "README.md" {
		t.Fatalf("Step 4 result unerwartet: %#v", s4["result"])
	}

	// Tools inkl. Object-Schema-Fallback.
	tools, _ := p["tools"].([]any)
	if len(tools) != 2 {
		t.Fatalf("Tools len = %d", len(tools))
	}
	t1 := tools[1].(map[string]any)
	if t1["type"] != "function" || t1["name"] != "ping" {
		t.Fatalf("Tool 1 unerwartet: %#v", t1)
	}
	if params, _ := t1["parameters"].(map[string]any); params["type"] != "object" {
		t.Fatalf("Tool 1 Object-Schema-Fallback unerwartet: %#v", t1["parameters"])
	}

	// Thinking-Level Normalisierung: includeThoughts=false + default-Entfernung.
	pNoAuto := buildInteractionsPayload(llm.Request{
		Model:    "gemini-3-pro",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		Body: map[string]any{
			"generationConfig": map[string]any{
				"thinkingConfig": map[string]any{
					"thinkingLevel":   " Low ",
					"includeThoughts": false,
				},
			},
		},
	})
	gcNoAuto := pNoAuto["generation_config"].(map[string]any)
	if gcNoAuto["thinking_level"] != "low" {
		t.Fatalf("thinking_level = %v, erwartet low", gcNoAuto["thinking_level"])
	}
	if _, exists := gcNoAuto["thinking_summaries"]; exists {
		t.Fatalf("bei includeThoughts=false darf thinking_summaries nicht gesetzt werden: %#v", gcNoAuto)
	}

	pDefault := buildInteractionsPayload(llm.Request{
		Model:    "gemini-3-pro",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		Body: map[string]any{
			"generationConfig": map[string]any{
				"thinkingConfig": map[string]any{
					"thinkingLevel": "default",
				},
			},
		},
	})
	if _, exists := pDefault["generation_config"]; exists {
		t.Fatalf("thinkingLevel=default darf kein generation_config erzeugen: %#v", pDefault["generation_config"])
	}
}

func TestInteractionsSSETextReasoningMultiTurnAndToolCalls(t *testing.T) {
	cfg, hooks, _ := setupUltraTestPlugin(t, newAdapter())

	var reqSeq atomic.Int32
	var capturedPayloads []map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var p map[string]any
		_ = json.Unmarshal(raw, &p)
		capturedPayloads = append(capturedPayloads, p)

		w.Header().Set("Content-Type", "text/event-stream")
		if reqSeq.Add(1) == 1 {
			// Turn 1: SSE event:-Zeilen + thought + model_output + chunked function_call + usage
			_, _ = io.WriteString(w, strings.Join([]string{
				`event: interaction.created`,
				`data: {"interaction":{"id":"int_1","status":"in_progress"}}`,
				``,
				`event: step.start`,
				`data: {"index":0,"step":{"type":"thought"}}`,
				``,
				`event: step.delta`,
				`data: {"index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":"Ich prüfe "}}}`,
				``,
				`event: step.delta`,
				`data: {"index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":"das Verzeichnis."}}}`,
				``,
				`event: step.delta`,
				`data: {"index":0,"delta":{"type":"thought_signature","signature":"sig-thought-1"}}`,
				``,
				`event: step.stop`,
				`data: {"index":0}`,
				``,
				`event: step.start`,
				`data: {"index":1,"step":{"type":"model_output"}}`,
				``,
				`event: step.delta`,
				`data: {"index":1,"delta":{"type":"text","text":"Moment, "}}`,
				``,
				`event: step.delta`,
				`data: {"index":1,"delta":{"type":"text","text":"ich führe pwd aus."}}`,
				``,
				`event: step.stop`,
				`data: {"index":1}`,
				``,
				`event: step.start`,
				`data: {"index":2,"step":{"type":"function_call","id":"call_int_1","name":"terminal"}}`,
				``,
				`event: step.delta`,
				`data: {"index":2,"delta":{"type":"arguments","partial_arguments":"{\"command\":"}}`,
				``,
				`event: step.delta`,
				`data: {"index":2,"delta":{"type":"arguments","partial_arguments":"\"pwd\"}"}}`,
				``,
				`event: step.stop`,
				`data: {"index":2,"step":{"type":"function_call","signature":"sig-fc-1"}}`,
				``,
				`event: interaction.completed`,
				`data: {"interaction":{"id":"int_1","status":"requires_action","usage":{"total_input_tokens":100,"total_output_tokens":20,"total_thought_tokens":30,"total_cached_tokens":40,"total_tokens":150}}}`,
				``,
			}, "\n"))
			return
		}

		// Turn 2: JSON-Fallback ohne SSE event:-Zeilen
		_, _ = io.WriteString(w, strings.Join([]string{
			`data: {"event_type":"step.start","index":0,"step":{"type":"model_output"}}`,
			``,
			`data: {"event_type":"step.delta","index":0,"delta":{"type":"text","text":"Aktuelles Verzeichnis: /work"}}`,
			``,
			`data: {"event_type":"step.stop","index":0}`,
			``,
			`data: {"event_type":"interaction.completed","interaction":{"id":"int_2","status":"completed","usage":{"total_input_tokens":200,"total_output_tokens":15,"total_tokens":215}}}`,
			``,
		}, "\n"))
	}))
	defer srv.Close()

	var callingNames []string
	hooks.After(core.HookLLMCalling, 0, func(c *core.Call) error {
		if len(c.Args) > 0 {
			if name, ok := c.Args[0].(string); ok {
				callingNames = append(callingNames, name)
			}
		}
		return nil
	})

	prov := llm.Provider{
		Name:   "custom-interactions",
		URL:    srv.URL,
		Key:    "AIza-test",
		HasKey: true,
		API:    InteractionsAPI,
	}
	client := llm.NewClient(cfg, hooks, srv.Client())

	var textOut, thinkOut strings.Builder
	var onCalls []llm.ToolCall

	resp1, err := client.Complete(context.Background(), llm.Request{
		Provider: prov,
		Model:    "gemini-2.5-pro",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "Wo bin ich?"}},
		OnText:   func(s string) { textOut.WriteString(s) },
		OnThink:  func(s string) { thinkOut.WriteString(s) },
		OnCall:   func(tc llm.ToolCall) { onCalls = append(onCalls, tc) },
	})
	if err != nil {
		t.Fatalf("Turn 1 Fehler: %v", err)
	}

	if thinkOut.String() != "Ich prüfe das Verzeichnis." {
		t.Fatalf("OnThink = %q", thinkOut.String())
	}
	if textOut.String() != "Moment, ich führe pwd aus." || resp1.Message.Text() != "Moment, ich führe pwd aus." {
		t.Fatalf("Text = %q / %q", textOut.String(), resp1.Message.Text())
	}
	if resp1.Message.Extras["llm.reasoning"] != "Ich prüfe das Verzeichnis." {
		t.Fatalf("Extras[llm.reasoning] = %#v", resp1.Message.Extras["llm.reasoning"])
	}
	if !slices.Contains(callingNames, "terminal") {
		t.Fatalf("client.Calling(terminal) wurde nicht ausgelöst: %v", callingNames)
	}
	if len(onCalls) != 1 || onCalls[0].ID != "call_int_1" || onCalls[0].Function.Name != "terminal" || onCalls[0].Function.Arguments != `{"command":"pwd"}` {
		t.Fatalf("OnCall unerwartet: %#v", onCalls)
	}
	if resp1.Usage.PromptTokens != 100 || resp1.Usage.CompletionTokens != 50 || resp1.Usage.TotalTokens != 150 || resp1.Usage.CachedTokens != 40 {
		t.Fatalf("Usage unerwartet: %#v", resp1.Usage)
	}

	// Turn 2: gespeicherte Steps (inkl. thought_signature) + function_result
	resp2, err := client.Complete(context.Background(), llm.Request{
		Provider: prov,
		Model:    "gemini-2.5-pro",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: "Wo bin ich?"},
			resp1.Message,
			{Role: llm.RoleTool, ToolCallID: onCalls[0].ID, Content: "/work"},
		},
	})
	if err != nil {
		t.Fatalf("Turn 2 Fehler: %v", err)
	}
	if resp2.Message.Text() != "Aktuelles Verzeichnis: /work" {
		t.Fatalf("Turn 2 Text = %q", resp2.Message.Text())
	}

	input2 := capturedPayloads[1]["input"].([]any)
	if len(input2) != 5 {
		t.Fatalf("Turn 2 input len = %d, erwartet 5: %#v", len(input2), input2)
	}
	replayedThought := input2[1].(map[string]any)
	if replayedThought["type"] != "thought" || replayedThought["signature"] != "sig-thought-1" {
		t.Fatalf("Gespeicherter thought-Step inkl. Signatur wurde nicht unverändert zurückgesendet: %#v", replayedThought)
	}
	replayedCall := input2[3].(map[string]any)
	if replayedCall["type"] != "function_call" || replayedCall["signature"] != "sig-fc-1" {
		t.Fatalf("Gespeicherter function_call-Step inkl. Signatur unerwartet: %#v", replayedCall)
	}
	fnRes := input2[4].(map[string]any)
	if fnRes["type"] != "function_result" || fnRes["call_id"] != "call_int_1" || fnRes["name"] != "terminal" {
		t.Fatalf("function_result unerwartet: %#v", fnRes)
	}
}

func TestInteractionsSSEFunctionCallDeltaVariants(t *testing.T) {
	cfg, hooks, _ := setupUltraTestPlugin(t, newAdapter())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, strings.Join([]string{
			// Call 0: delta.type = "arguments_delta" mit partial_arguments
			`event: step.start`,
			`data: {"index":0,"step":{"type":"function_call","id":"c0","name":"tool_a"}}`,
			``,
			`event: step.delta`,
			`data: {"index":0,"delta":{"type":"arguments_delta","partial_arguments":"{\"a\":"}}`,
			``,
			`event: step.delta`,
			`data: {"index":0,"delta":{"type":"arguments_delta","partial_arguments":"1}"}}`,
			``,
			`event: step.stop`,
			`data: {"index":0}`,
			``,
			// Call 1: step.start mit function_call, delta.type fehlt (leer) + partial_arguments
			`event: step.start`,
			`data: {"index":1,"step":{"type":"function_call","id":"c1","name":"tool_b"}}`,
			``,
			`event: step.delta`,
			`data: {"index":1,"delta":{"partial_arguments":"{\"b\":\"ok\"}"}}`,
			``,
			`event: step.stop`,
			`data: {"index":1}`,
			``,
			// Call 2: step.start mit function_call, unbekannter delta.type + arguments
			`event: step.start`,
			`data: {"index":2,"step":{"type":"function_call","id":"c2","name":"tool_c"}}`,
			``,
			`event: step.delta`,
			`data: {"index":2,"delta":{"type":"custom_args_delta","arguments":{"c":true}}}`,
			``,
			`event: step.stop`,
			`data: {"index":2}`,
			``,
			// Call 3: ohne step.start und ohne delta.type, aber mit arguments-Feld
			`event: step.delta`,
			`data: {"index":3,"delta":{"id":"c3","name":"tool_d","partial_arguments":"{\"d\":42}"}}`,
			``,
			`event: step.stop`,
			`data: {"index":3}`,
			``,
			// Call 4: step.start mit function_call, danach type=signature mit Signatur UND arguments
			`event: step.start`,
			`data: {"index":4,"step":{"type":"function_call","id":"c4","name":"tool_sig_args"}}`,
			``,
			`event: step.delta`,
			`data: {"index":4,"delta":{"type":"signature","signature":"sig-c4","arguments":{"path":"example.txt"}}}`,
			``,
			`event: step.stop`,
			`data: {"index":4}`,
			``,
			// Call 5: step.start mit function_call, danach type=thought_summary mit partial_arguments und reines Signatur-Delta
			`event: step.start`,
			`data: {"index":5,"step":{"type":"function_call","id":"c5","name":"tool_thought_args"}}`,
			``,
			`event: step.delta`,
			`data: {"index":5,"delta":{"type":"thought_summary","partial_arguments":"{\"cmd\":\"pwd\"}"}}`,
			``,
			`event: step.delta`,
			`data: {"index":5,"delta":{"type":"signature","signature":"sig-pure-c5"}}`,
			``,
			`event: step.stop`,
			`data: {"index":5}`,
			``,
			// Call 6: step.start mit function_call, danach type=thought mit arguments
			`event: step.start`,
			`data: {"index":6,"step":{"type":"function_call","id":"c6","name":"tool_thought_raw_args"}}`,
			``,
			`event: step.delta`,
			`data: {"index":6,"delta":{"type":"thought","arguments":{"flag":true}}}`,
			``,
			`event: step.stop`,
			`data: {"index":6}`,
			``,
			// Call 7: ohne step.start mit type=signature + Signatur + arguments
			`event: step.delta`,
			`data: {"index":7,"delta":{"type":"signature","id":"c7","name":"tool_sig_no_start","signature":"sig-c7","arguments":{"k":"v"}}}`,
			``,
			`event: step.stop`,
			`data: {"index":7}`,
			``,
			// Step 8: reines Signatur-Delta auf einem thought-Step bleibt erhalten und erzeugt keinen Tool-Call
			`event: step.start`,
			`data: {"index":8,"step":{"type":"thought"}}`,
			``,
			`event: step.delta`,
			`data: {"index":8,"delta":{"type":"signature","signature":"sig-pure-thought"}}`,
			``,
			`event: step.stop`,
			`data: {"index":8}`,
			``,
			`event: interaction.completed`,
			`data: {"interaction":{"status":"requires_action"}}`,
			``,
		}, "\n"))
	}))
	defer srv.Close()

	prov := llm.Provider{
		Name:   "custom-interactions",
		URL:    srv.URL,
		Key:    "AIza-test",
		HasKey: true,
		API:    InteractionsAPI,
	}
	client := llm.NewClient(cfg, hooks, srv.Client())
	resp, err := client.Complete(context.Background(), llm.Request{
		Provider: prov,
		Model:    "gemini-2.5-pro",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "run tools"}},
	})
	if err != nil {
		t.Fatalf("Complete fehlgeschlagen: %v", err)
	}
	want := []struct {
		id   string
		name string
		args string
	}{
		{"c0", "tool_a", `{"a":1}`},
		{"c1", "tool_b", `{"b":"ok"}`},
		{"c2", "tool_c", `{"c":true}`},
		{"c3", "tool_d", `{"d":42}`},
		{"c4", "tool_sig_args", `{"path":"example.txt"}`},
		{"c5", "tool_thought_args", `{"cmd":"pwd"}`},
		{"c6", "tool_thought_raw_args", `{"flag":true}`},
		{"c7", "tool_sig_no_start", `{"k":"v"}`},
	}
	if len(resp.Message.ToolCalls) != len(want) {
		t.Fatalf("ToolCalls len = %d, erwartet %d: %#v", len(resp.Message.ToolCalls), len(want), resp.Message.ToolCalls)
	}
	for i, w := range want {
		got := resp.Message.ToolCalls[i]
		if got.ID != w.id || got.Function.Name != w.name || got.Function.Arguments != w.args {
			t.Fatalf("ToolCall[%d] = %#v, erwartet id=%q name=%q args=%q", i, got, w.id, w.name, w.args)
		}
	}
	savedSteps := llm.ExtractSavedItems(resp.Message.Extras[interactionsStepsExtrasKey])
	if len(savedSteps) != 9 {
		t.Fatalf("savedSteps len = %d, erwartet 9: %#v", len(savedSteps), savedSteps)
	}
	stepMap := func(i int) map[string]any {
		t.Helper()
		m, ok := savedSteps[i].(map[string]any)
		if !ok {
			t.Fatalf("savedSteps[%d] kein map[string]any: %#v", i, savedSteps[i])
		}
		return m
	}
	if stepMap(4)["signature"] != "sig-c4" {
		t.Fatalf("Call 4 Signatur verloren: %#v", savedSteps[4])
	}
	if stepMap(5)["signature"] != "sig-pure-c5" {
		t.Fatalf("Call 5 reine Signatur verloren: %#v", savedSteps[5])
	}
	if stepMap(7)["signature"] != "sig-c7" || stepMap(7)["type"] != "function_call" {
		t.Fatalf("Call 7 gespeicherter Step unerwartet: %#v", savedSteps[7])
	}
	if stepMap(8)["type"] != "thought" || stepMap(8)["signature"] != "sig-pure-thought" {
		t.Fatalf("Reines thought-Signatur-Delta unerwartet: %#v", savedSteps[8])
	}
}

func TestInteractionsSSEErrorsEmptyAbortedAndBufferBudget(t *testing.T) {
	adapter := newAdapter()
	noRetryClient := func(srv *httptest.Server) *llm.Client {
		c := llm.NewClient(nil, core.NewHookRegistry(), srv.Client())
		return c
	}
	provFor := func(srv *httptest.Server) llm.Provider {
		return llm.Provider{
			Name:   "test-interactions",
			URL:    srv.URL,
			Key:    "AIza-test",
			HasKey: true,
			API:    InteractionsAPI,
		}
	}

	t.Run("empty_stream_returns_ErrUnavailable", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, ": keepalive\n\n")
		}))
		defer srv.Close()

		_, err := adapter.CompleteInteractions(context.Background(), noRetryClient(srv), llm.Request{
			Provider: provFor(srv),
			Model:    "gemini-2.5-flash",
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		})
		if !errors.Is(err, llm.ErrUnavailable) {
			t.Fatalf("Leerer Stream erwartet ErrUnavailable, bekam: %v", err)
		}
	})

	t.Run("aborted_stream_before_completed_returns_ErrStreamLost", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: step.start\ndata: {\"index\":0,\"step\":{\"type\":\"model_output\"}}\n\n")
			_, _ = io.WriteString(w, "event: step.delta\ndata: {\"index\":0,\"delta\":{\"type\":\"text\",\"text\":\"teil\"}}\n\n")
		}))
		defer srv.Close()

		_, err := adapter.CompleteInteractions(context.Background(), noRetryClient(srv), llm.Request{
			Provider: provFor(srv),
			Model:    "gemini-2.5-flash",
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		})
		if !errors.Is(err, llm.ErrStreamLost) {
			t.Fatalf("Abgebrochener Stream erwartet ErrStreamLost, bekam: %v", err)
		}
	})

	t.Run("error_before_first_token_classified", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: error\ndata: {\"error\":{\"code\":429,\"status\":\"RESOURCE_EXHAUSTED\",\"message\":\"quota exceeded\"}}\n\n")
		}))
		defer srv.Close()

		_, err := adapter.CompleteInteractions(context.Background(), noRetryClient(srv), llm.Request{
			Provider: provFor(srv),
			Model:    "gemini-2.5-flash",
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		})
		var httpErr *llm.HTTPError
		if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("erwartet HTTPError 429, bekam: %v", err)
		}
		if !errors.Is(err, llm.ErrUnavailable) || errors.Is(err, llm.ErrStreamLost) {
			t.Fatalf("Fehler vor erstem Token muss ErrUnavailable (ohne ErrStreamLost) sein: %v", err)
		}
	})

	t.Run("error_after_first_token_wrapped_with_ErrStreamLost", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: step.delta\ndata: {\"index\":0,\"delta\":{\"type\":\"text\",\"text\":\"hallo\"}}\n\n")
			_, _ = io.WriteString(w, "event: error\ndata: {\"code\":\"rate_limit_exceeded\",\"message\":\"too many requests\"}\n\n")
		}))
		defer srv.Close()

		_, err := adapter.CompleteInteractions(context.Background(), noRetryClient(srv), llm.Request{
			Provider: provFor(srv),
			Model:    "gemini-2.5-flash",
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		})
		if !errors.Is(err, llm.ErrStreamLost) {
			t.Fatalf("Fehler nach erstem Token muss mit ErrStreamLost umschlossen sein: %v", err)
		}
		var httpErr *llm.HTTPError
		if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("erwartet umschlossenen HTTPError 429, bekam: %v", err)
		}
	})

	t.Run("failed_and_blocked_interaction_completed", func(t *testing.T) {
		srvFailed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: step.delta\ndata: {\"index\":0,\"delta\":{\"type\":\"text\",\"text\":\"a\"}}\n\n")
			_, _ = io.WriteString(w, "event: interaction.completed\ndata: {\"interaction\":{\"status\":\"failed\",\"error\":{\"status\":\"INTERNAL\",\"message\":\"boom\"}}}\n\n")
		}))
		defer srvFailed.Close()

		_, err := adapter.CompleteInteractions(context.Background(), noRetryClient(srvFailed), llm.Request{
			Provider: provFor(srvFailed),
			Model:    "gemini-2.5-flash",
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		})
		if !errors.Is(err, llm.ErrStreamLost) {
			t.Fatalf("Failed interaction nach Token erwartet ErrStreamLost, bekam: %v", err)
		}

		srvBlocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: interaction.completed\ndata: {\"interaction\":{\"status\":\"incomplete\",\"incomplete_reason\":\"SAFETY\"}}\n\n")
		}))
		defer srvBlocked.Close()

		_, blockedErr := adapter.CompleteInteractions(context.Background(), noRetryClient(srvBlocked), llm.Request{
			Provider: provFor(srvBlocked),
			Model:    "gemini-2.5-flash",
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		})
		if blockedErr == nil || !strings.Contains(blockedErr.Error(), "SAFETY") {
			t.Fatalf("Blocked interaction erwartet SAFETY-Fehler, bekam: %v", blockedErr)
		}

		srvCancelled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: interaction.completed\ndata: {\"interaction\":{\"status\":\"cancelled\"}}\n\n")
		}))
		defer srvCancelled.Close()

		_, cancelErr := adapter.CompleteInteractions(context.Background(), noRetryClient(srvCancelled), llm.Request{
			Provider: provFor(srvCancelled),
			Model:    "gemini-2.5-flash",
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		})
		if cancelErr == nil || !strings.Contains(cancelErr.Error(), "cancelled") {
			t.Fatalf("Cancelled interaction erwartet Fehler, bekam: %v", cancelErr)
		}
	})

	t.Run("stream_buffer_budget_exceeded", func(t *testing.T) {
		chunk := strings.Repeat("x", 1024*1024)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: step.start\ndata: {\"index\":0,\"step\":{\"type\":\"model_output\"}}\n\n")
			for range 33 {
				_, _ = io.WriteString(w, "event: step.delta\ndata: {\"index\":0,\"delta\":{\"type\":\"text\",\"text\":\""+chunk+"\"}}\n\n")
			}
		}))
		defer srv.Close()

		_, err := adapter.CompleteInteractions(context.Background(), noRetryClient(srv), llm.Request{
			Provider: provFor(srv),
			Model:    "gemini-2.5-flash",
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		})
		if !errors.Is(err, llm.ErrResponseTooLarge) {
			t.Fatalf("StreamBufferBudget-Überschreitung erwartet ErrResponseTooLarge, bekam: %v", err)
		}
	})

	t.Run("respects_client_sse_idle_timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			<-r.Context().Done()
		}))
		defer srv.Close()

		client := noRetryClient(srv)
		client.SSEIdleTimeout = 40 * time.Millisecond
		_, err := adapter.CompleteInteractions(context.Background(), client, llm.Request{
			Provider: provFor(srv),
			Model:    "gemini-2.5-pro",
			Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		})
		if !errors.Is(err, llm.ErrLocalTimeout) || !errors.Is(err, llm.ErrUnavailable) {
			t.Fatalf("erwartet ErrUnavailable+ErrLocalTimeout via client.SSEIdleTimeout, bekam: %v", err)
		}
	})
}
