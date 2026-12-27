package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/internal/auth"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

const (
	// PluginName ist der kanonische Plugin-Name für das gebündelte Gemini-Plugin.
	PluginName = "s0lite/gemini"
	// PresetName ist der Provider-Preset-Schlüssel in der Konfiguration.
	PresetName = "gemini"
	// OAuthPresetName ist der Provider-Preset-Schlüssel für Google-OAuth-/Subscription-Auth.
	OAuthPresetName = "gemini-oauth"
	// DefaultURL ist die Standard-Basis-URL der Google Gemini v1beta API.
	DefaultURL = "https://generativelanguage.googleapis.com/v1beta"
)

// Preset liefert das vorkonfigurierte Google-Gemini-Provider-Preset.
func Preset() llm.Provider {
	return llm.Provider{
		Name:   PresetName,
		Title:  "Google Gemini",
		URL:    DefaultURL,
		Key:    "$GEMINI_API_KEY",
		HasKey: true,
		API:    "gemini",
		Reasoning: llm.ReasoningConfig{
			Field:  "generationConfig/thinkingConfig/thinkingLevel",
			Levels: []string{"minimal", "low", "medium", "high"},
		},
	}
}

// OAuthPreset liefert das vorkonfigurierte Google-Gemini-OAuth-Provider-Preset.
func OAuthPreset() llm.Provider {
	return llm.Provider{
		Name:   OAuthPresetName,
		Title:  "Google Gemini (OAuth)",
		URL:    DefaultURL,
		Key:    "",
		HasKey: true,
		API:    "gemini",
		Extras: map[string]any{
			"auth": "oauth",
		},
		Reasoning: llm.ReasoningConfig{
			Field:  "generationConfig/thinkingConfig/thinkingLevel",
			Levels: []string{"minimal", "low", "medium", "high"},
		},
	}
}

// Adapter implementiert die Google Gemini API sowie Preset-, OAuth-, Auth- und Models-Hooks.
type Adapter struct {
	AuthURL      string
	TokenURL     string
	ClientID     string
	ClientSecret string
	Scopes       []string
	HTTPClient   *http.Client
	Now          func() time.Time
	Config       *core.Config

	authMu      sync.Mutex
	cfgMu       sync.RWMutex
	observedCfg *core.Config
}

// NewAdapter erzeugt einen neuen Gemini-Provider-Adapter.
func NewAdapter() *Adapter {
	return &Adapter{}
}

// Plugin liefert das gebündelte Plugin s0lite/gemini für die PluginRegistry.
func Plugin() core.Plugin {
	return NewAdapter().Plugin()
}

// Plugin liefert das gebündelte core.Plugin für diesen Adapter.
func (a *Adapter) Plugin() core.Plugin {
	return core.Plugin{
		Name: PluginName,
		Meta: core.PluginMeta{
			Title:       "Google Gemini",
			Description: "Google Gemini API Provider & OAuth Subscription Login (s0lite/gemini)",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After("core.config.load", 0, a.onConfigLoad)
			reg.Before("llm.auth", 0, a.onLLMAuth)
			reg.Before("llm.auth_ready", 0, a.onLLMAuthReady)
			reg.Before("llm.models", 0, a.onLLMModels)
			reg.Before("llm.api", 0, a.onLLMAPI)
			reg.After("model.choose_provider", 0, a.onChooseProvider)
		},
	}
}

func (a *Adapter) onConfigLoad(call *core.Call) error {
	if call == nil {
		return nil
	}
	if len(call.Args) > 0 {
		if cfg, ok := call.Args[0].(*core.Config); ok && cfg != nil {
			a.rememberConfig(cfg)
		}
	}
	m, _ := call.Result.(map[string]any)
	m = llm.MergeProviderPreset(m, Preset())
	m = llm.MergeProviderPreset(m, OAuthPreset())
	call.Result = m
	return nil
}

func (a *Adapter) onLLMAuth(call *core.Call) error {
	if call == nil || len(call.Args) < 2 {
		return nil
	}
	req, ok := call.Args[0].(*http.Request)
	if !ok || req == nil {
		return nil
	}
	prov, ok := call.Args[1].(llm.Provider)
	if !ok || prov.EffectiveAPI() != "gemini" {
		return nil
	}
	var resolvedKey string
	if len(call.Args) > 2 {
		resolvedKey, _ = call.Args[2].(string)
	}

	cfg := a.config()
	toks := auth.ReadEnvTokens(cfg, tokenSpec)
	if isOAuthActive(prov, cfg, req, resolvedKey, toks) {
		ctx := call.Context
		if ctx == nil {
			ctx = context.Background()
		}
		accessToken, err := a.ensureFreshToken(ctx, cfg)
		if err != nil {
			return err
		}
		if accessToken == "" {
			return errors.New("nicht bei Google angemeldet (keine Google-OAuth-Tokens gefunden) – wähle gemini-oauth im interaktiven /provider-Dialog zur Anmeldung")
		}
		req.Header.Del("x-goog-api-key")
		req.Header.Set("Authorization", "Bearer "+accessToken)
		call.SetResult(req)
		return nil
	}

	if resolvedKey != "" && req.Header.Get("x-goog-api-key") == "" {
		req.Header.Set("x-goog-api-key", resolvedKey)
	}
	call.SetResult(req)
	return nil
}

func (a *Adapter) onLLMAuthReady(call *core.Call) error {
	if call == nil || len(call.Args) < 1 {
		return nil
	}
	var handled *bool
	if len(call.Args) > 1 {
		handled, _ = call.Args[1].(*bool)
	}
	if handled != nil && *handled {
		return nil
	}
	prov, ok := call.Args[0].(llm.Provider)
	if !ok || prov.EffectiveAPI() != "gemini" {
		return nil
	}
	var out *llm.AuthReadiness
	if len(call.Args) > 2 {
		out, _ = call.Args[2].(*llm.AuthReadiness)
	}
	var client *llm.Client
	if len(call.Args) > 3 {
		client, _ = call.Args[3].(*llm.Client)
	}

	res := a.checkAuthReady(prov, a.resolveEffectiveConfig(client))
	if handled != nil {
		*handled = true
	}
	if out != nil {
		*out = res
	}
	call.SetResult(res)
	return nil
}

func (a *Adapter) onLLMModels(call *core.Call) error {
	if call == nil || len(call.Args) < 1 {
		return nil
	}
	prov, ok := call.Args[0].(llm.Provider)
	if !ok || prov.EffectiveAPI() != "gemini" {
		return nil
	}
	var client *llm.Client
	if len(call.Args) > 1 {
		client, _ = call.Args[1].(*llm.Client)
	}
	if client == nil {
		client = llm.DefaultClient
	}
	ids, err := a.Models(call.Context, client, prov)
	if err != nil {
		return err
	}
	call.SetResult(ids)
	return nil
}

func (a *Adapter) onLLMAPI(call *core.Call) error {
	if call == nil || len(call.Args) < 1 {
		return nil
	}
	apiName, _ := call.Args[0].(string)
	if strings.TrimSpace(apiName) != "gemini" {
		return nil
	}
	call.SetResult(llm.APIFunc(a.Complete))
	return nil
}

// Models ruft GET /models?pageSize=1000 ab, filtert auf generateContent und entfernt das Präfix "models/".
func (a *Adapter) Models(ctx context.Context, client *llm.Client, provider llm.Provider) ([]string, error) {
	if client == nil {
		client = llm.DefaultClient
	}
	resp, err := client.Fetch(ctx, provider, http.MethodGet, "models?pageSize=1000", nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, llm.ReadHTTPError(resp)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if err != nil {
		return nil, err
	}

	var parsed struct {
		Models []struct {
			Name                       string   `json:"name"`
			SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("Gemini-Modellantwort parsen: %w", err)
	}

	seen := make(map[string]struct{}, len(parsed.Models))
	ids := make([]string, 0, len(parsed.Models))
	for _, m := range parsed.Models {
		if !slices.Contains(m.SupportedGenerationMethods, "generateContent") {
			continue
		}
		id := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(m.Name), "models/"))
		if id == "" {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, nil
}

type geminiContent struct {
	Role  string           `json:"role"`
	Parts []map[string]any `json:"parts"`
}

func appendGeminiTurn(contents []geminiContent, role string, parts []map[string]any) []geminiContent {
	if len(parts) == 0 {
		return contents
	}
	if n := len(contents); n > 0 && contents[n-1].Role == role {
		contents[n-1].Parts = append(contents[n-1].Parts, parts...)
		return contents
	}
	return append(contents, geminiContent{
		Role:  role,
		Parts: parts,
	})
}

func extractSavedParts(raw any) []map[string]any {
	if raw == nil {
		return nil
	}
	cloned := llm.CloneAnyValue(raw)
	switch items := cloned.(type) {
	case []map[string]any:
		if len(items) == 0 {
			return nil
		}
		return items
	case []any:
		out := make([]map[string]any, 0, len(items))
		for _, item := range items {
			if m, ok := item.(map[string]any); ok && len(m) > 0 {
				out = append(out, m)
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	default:
		return nil
	}
}

func parseJSONObjectArgs(raw string) map[string]any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return map[string]any{}
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil && parsed != nil {
		return parsed
	}
	return map[string]any{}
}

func buildGeminiPayload(req llm.Request) map[string]any {
	payload := make(map[string]any)
	for k, v := range req.Body {
		payload[k] = llm.CloneAnyValue(v)
	}

	var sysParts []string
	contents := make([]geminiContent, 0, len(req.Messages))
	callNames := make(map[string]string)

	for _, msg := range req.Messages {
		for _, tc := range msg.ToolCalls {
			if tc.ID != "" && tc.Function.Name != "" {
				callNames[tc.ID] = tc.Function.Name
			}
		}

		switch msg.Role {
		case "system", "developer":
			if txt := msg.Text(); strings.TrimSpace(txt) != "" {
				sysParts = append(sysParts, txt)
			}

		case "user":
			var parts []map[string]any
			for _, p := range msg.Parts() {
				if p.Type == "image_url" || p.ImageURL != nil {
					if p.ImageURL == nil {
						continue
					}
					imgURL := strings.TrimSpace(p.ImageURL.URL)
					if imgURL == "" {
						continue
					}
					if mime, data, ok := llm.ParseBase64DataURI(imgURL); ok {
						parts = append(parts, map[string]any{
							"inlineData": map[string]any{
								"mimeType": mime,
								"data":     data,
							},
						})
					} else {
						parts = append(parts, map[string]any{
							"fileData": map[string]any{
								"fileUri": imgURL,
							},
						})
					}
					continue
				}
				if p.Text != "" {
					parts = append(parts, map[string]any{"text": p.Text})
				}
			}
			contents = appendGeminiTurn(contents, "user", parts)

		case "tool":
			fnName := strings.TrimSpace(msg.Name)
			if fnName == "" && msg.ToolCallID != "" {
				fnName = callNames[msg.ToolCallID]
			}
			parts := []map[string]any{
				{
					"functionResponse": map[string]any{
						"name": fnName,
						"response": map[string]any{
							"result": msg.Text(),
						},
					},
				},
			}
			contents = appendGeminiTurn(contents, "user", parts)

		case "assistant":
			if msg.Extras != nil {
				if saved := extractSavedParts(msg.Extras["gemini.parts"]); len(saved) > 0 {
					contents = appendGeminiTurn(contents, "model", saved)
					continue
				}
			}
			var parts []map[string]any
			if txt := msg.Text(); txt != "" {
				parts = append(parts, map[string]any{"text": txt})
			}
			for _, tc := range msg.ToolCalls {
				parts = append(parts, map[string]any{
					"functionCall": map[string]any{
						"name": tc.Function.Name,
						"args": parseJSONObjectArgs(tc.Function.Arguments),
					},
				})
			}
			contents = appendGeminiTurn(contents, "model", parts)
		}
	}

	if len(sysParts) > 0 {
		payload["systemInstruction"] = map[string]any{
			"parts": []map[string]any{
				{"text": strings.Join(sysParts, "\n\n")},
			},
		}
	} else {
		delete(payload, "systemInstruction")
	}

	payload["contents"] = contents

	if len(req.Tools) > 0 {
		decls := make([]map[string]any, 0, len(req.Tools))
		for _, td := range req.Tools {
			schema := map[string]any{"type": "object", "properties": map[string]any{}}
			if td.Function.Parameters != nil {
				schema = llm.CloneAnyValue(td.Function.Parameters).(map[string]any)
			}
			decl := map[string]any{
				"name":                 td.Function.Name,
				"parametersJsonSchema": schema,
			}
			if td.Function.Description != "" {
				decl["description"] = td.Function.Description
			}
			decls = append(decls, decl)
		}
		payload["tools"] = []map[string]any{
			{"functionDeclarations": decls},
		}
	} else {
		delete(payload, "tools")
	}

	ensureGeminiIncludeThoughts(payload)
	return payload
}

func ensureGeminiIncludeThoughts(payload map[string]any) {
	genCfg, ok := payload["generationConfig"].(map[string]any)
	if !ok || genCfg == nil {
		return
	}
	tCfg, ok := genCfg["thinkingConfig"].(map[string]any)
	if !ok || len(tCfg) == 0 {
		return
	}
	if _, explicit := tCfg["includeThoughts"]; explicit {
		return
	}
	if lvl, ok := tCfg["thinkingLevel"].(string); ok {
		switch strings.ToLower(strings.TrimSpace(lvl)) {
		case "", "none", "off":
			return
		}
	}
	if budget, ok := tCfg["thinkingBudget"]; ok {
		switch v := budget.(type) {
		case int:
			if v == 0 {
				return
			}
		case int64:
			if v == 0 {
				return
			}
		case float64:
			if v == 0 {
				return
			}
		}
	}
	tCfg["includeThoughts"] = true
}

func classifyGeminiError(code int, status, message string) *llm.HTTPError {
	if code >= 400 && code <= 599 {
		return &llm.HTTPError{StatusCode: code, Body: message}
	}
	st := strings.ToUpper(strings.TrimSpace(status))
	switch st {
	case "RESOURCE_EXHAUSTED":
		return &llm.HTTPError{StatusCode: http.StatusTooManyRequests, Body: message}
	case "UNAVAILABLE":
		return &llm.HTTPError{StatusCode: http.StatusServiceUnavailable, Body: message}
	case "DEADLINE_EXCEEDED":
		return &llm.HTTPError{StatusCode: http.StatusRequestTimeout, Body: message}
	case "INTERNAL":
		return &llm.HTTPError{StatusCode: http.StatusInternalServerError, Body: message}
	case "UNAUTHENTICATED":
		return &llm.HTTPError{StatusCode: http.StatusUnauthorized, Body: message}
	case "PERMISSION_DENIED":
		return &llm.HTTPError{StatusCode: http.StatusForbidden, Body: message}
	case "NOT_FOUND":
		return &llm.HTTPError{StatusCode: http.StatusNotFound, Body: message}
	case "INVALID_ARGUMENT", "FAILED_PRECONDITION":
		return &llm.HTTPError{StatusCode: http.StatusBadRequest, Body: message}
	default:
		return llm.SSEErrorToHTTPError(&llm.SSEErrorPayload{
			Status:  code,
			Type:    status,
			Message: message,
		})
	}
}

func isBlockedFinishReason(reason string) bool {
	switch strings.ToUpper(strings.TrimSpace(reason)) {
	case "SAFETY", "RECITATION", "PROHIBITED_CONTENT", "BLOCKLIST", "SPII", "IMAGE_SAFETY", "MALFORMED_FUNCTION_CALL":
		return true
	default:
		return false
	}
}

// Complete führt eine Anfrage gegen die Gemini Streaming API
// (POST /models/<model>:streamGenerateContent?alt=sse) aus.
func (a *Adapter) Complete(ctx context.Context, client *llm.Client, req llm.Request) (llm.Response, error) {
	if client == nil {
		client = llm.DefaultClient
	}
	if ctx == nil {
		ctx = context.Background()
	}

	modelID := strings.TrimPrefix(strings.TrimSpace(req.Model), "models/")
	if modelID == "" {
		return llm.Response{}, errors.New("Gemini-Modell darf nicht leer sein")
	}
	endpoint := fmt.Sprintf("models/%s:streamGenerateContent?alt=sse", url.PathEscape(modelID))
	payload := buildGeminiPayload(req)

	resp, err := client.Fetch(ctx, req.Provider, http.MethodPost, endpoint, payload, req.Headers)
	if err != nil {
		return llm.Response{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return llm.Response{}, llm.ReadHTTPError(resp)
	}

	var (
		contentBuf    strings.Builder
		reasoningBuf  strings.Builder
		rawParts      []map[string]any
		hasThoughtSig bool
		toolCalls     []llm.ToolCall
		callSeq       int
		usage         llm.Usage
		receivedToken bool
		sawFinish     bool
		blockedErr    error
		bufferedBytes int
	)

	addBuffered := func(n int) error {
		bufferedBytes += n
		return llm.CheckBufferLimit(bufferedBytes)
	}

	processEvent := func(_, rawData string) error {
		trimmed := strings.TrimSpace(rawData)
		if trimmed == "" || trimmed == "[DONE]" {
			return nil
		}

		var chunk struct {
			Error *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
				Status  string `json:"status"`
			} `json:"error"`
			PromptFeedback *struct {
				BlockReason        string `json:"blockReason"`
				BlockReasonMessage string `json:"blockReasonMessage"`
			} `json:"promptFeedback"`
			Candidates []struct {
				FinishReason string `json:"finishReason"`
				Content      *struct {
					Role  string           `json:"role"`
					Parts []map[string]any `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
			UsageMetadata *struct {
				PromptTokenCount        int `json:"promptTokenCount"`
				CandidatesTokenCount    int `json:"candidatesTokenCount"`
				TotalTokenCount         int `json:"totalTokenCount"`
				CachedContentTokenCount int `json:"cachedContentTokenCount"`
			} `json:"usageMetadata"`
		}
		if err := json.Unmarshal([]byte(trimmed), &chunk); err != nil {
			return fmt.Errorf("ungültiger Gemini-SSE-Chunk: %w", err)
		}

		if chunk.Error != nil && (chunk.Error.Code != 0 || chunk.Error.Message != "" || chunk.Error.Status != "") {
			httpErr := classifyGeminiError(chunk.Error.Code, chunk.Error.Status, chunk.Error.Message)
			if receivedToken {
				return fmt.Errorf("%w: %w", llm.ErrStreamLost, httpErr)
			}
			return httpErr
		}

		if chunk.PromptFeedback != nil && strings.TrimSpace(chunk.PromptFeedback.BlockReason) != "" {
			msg := strings.TrimSpace(chunk.PromptFeedback.BlockReasonMessage)
			if msg != "" {
				blockedErr = fmt.Errorf("Gemini-Prompt blockiert (%s): %s", chunk.PromptFeedback.BlockReason, msg)
			} else {
				blockedErr = fmt.Errorf("Gemini-Prompt blockiert (%s)", chunk.PromptFeedback.BlockReason)
			}
			return llm.ErrStopSSE
		}

		if um := chunk.UsageMetadata; um != nil {
			usage.PromptTokens = um.PromptTokenCount
			usage.CachedTokens = um.CachedContentTokenCount
			usage.TotalTokens = um.TotalTokenCount
			if um.TotalTokenCount >= um.PromptTokenCount && um.TotalTokenCount > 0 {
				usage.CompletionTokens = um.TotalTokenCount - um.PromptTokenCount
			} else {
				usage.CompletionTokens = um.CandidatesTokenCount
				if usage.TotalTokens == 0 && (usage.PromptTokens > 0 || usage.CompletionTokens > 0) {
					usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
				}
			}
		}

		for _, cand := range chunk.Candidates {
			if cand.Content != nil {
				for _, part := range cand.Content.Parts {
					if part == nil {
						continue
					}
					clonedPart := llm.CloneAnyValue(part).(map[string]any)
					rawParts = append(rawParts, clonedPart)

					if sig, _ := part["thoughtSignature"].(string); sig != "" {
						hasThoughtSig = true
					}

					isThought, _ := part["thought"].(bool)
					if txt, _ := part["text"].(string); txt != "" {
						if err := addBuffered(len(txt)); err != nil {
							return err
						}
						receivedToken = true
						if isThought {
							reasoningBuf.WriteString(txt)
							if req.OnThink != nil {
								req.OnThink(txt)
							}
						} else {
							contentBuf.WriteString(txt)
							if req.OnText != nil {
								req.OnText(txt)
							}
						}
					}

					if fc, ok := part["functionCall"].(map[string]any); ok && fc != nil {
						name, _ := fc["name"].(string)
						callID, _ := fc["id"].(string)
						if strings.TrimSpace(callID) == "" {
							callSeq++
							callID = fmt.Sprintf("call_%d", callSeq)
						}
						argsStr := "{}"
						if argsVal, exists := fc["args"]; exists && argsVal != nil {
							if encoded, encErr := json.Marshal(argsVal); encErr == nil {
								argsStr = string(encoded)
							}
						}
						if err := addBuffered(len(name) + len(argsStr) + len(callID)); err != nil {
							return err
						}
						receivedToken = true
						client.Calling(ctx, name)
						toolCalls = append(toolCalls, llm.ToolCall{
							ID:   callID,
							Type: "function",
							Function: llm.ToolCallFunction{
								Name:      name,
								Arguments: argsStr,
							},
						})
					}
				}
			}

			if cand.FinishReason != "" {
				if isBlockedFinishReason(cand.FinishReason) {
					blockedErr = fmt.Errorf("Gemini-Antwort blockiert (%s)", cand.FinishReason)
					return llm.ErrStopSSE
				}
				sawFinish = true
			}
		}

		return nil
	}

	sseClient := client
	if sseClient == nil {
		sseClient = llm.DefaultClient
	}
	if err := sseClient.StreamSSE(ctx, resp.Body, processEvent); err != nil {
		if errors.Is(err, llm.ErrLocalTimeout) {
			if receivedToken {
				if errors.Is(err, llm.ErrStreamLost) {
					return llm.Response{}, err
				}
				return llm.Response{}, fmt.Errorf("%w: %v", llm.ErrStreamLost, err)
			}
			if errors.Is(err, llm.ErrUnavailable) && !errors.Is(err, llm.ErrStreamLost) {
				return llm.Response{}, err
			}
			return llm.Response{}, fmt.Errorf("%w (%w): %v", llm.ErrUnavailable, llm.ErrLocalTimeout, err)
		}
		if errors.Is(err, llm.ErrResponseTooLarge) || errors.Is(err, llm.ErrStreamLost) || errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return llm.Response{}, err
		}
		var httpErr *llm.HTTPError
		if errors.As(err, &httpErr) {
			return llm.Response{}, err
		}
		if receivedToken {
			return llm.Response{}, fmt.Errorf("%w: %v", llm.ErrStreamLost, err)
		}
		if errors.Is(err, llm.ErrUnavailable) {
			return llm.Response{}, err
		}
		return llm.Response{}, fmt.Errorf("%w: %w", llm.ErrUnavailable, err)
	}

	if blockedErr != nil {
		return llm.Response{}, blockedErr
	}
	if !receivedToken && !sawFinish {
		return llm.Response{}, fmt.Errorf("%w: leerer Gemini-SSE-Stream ohne Antwort", llm.ErrUnavailable)
	}
	if !sawFinish {
		return llm.Response{}, fmt.Errorf("%w: Gemini-Stream vor finishReason unterbrochen", llm.ErrStreamLost)
	}

	msg := llm.Message{
		Role:      "assistant",
		Content:   contentBuf.String(),
		ToolCalls: toolCalls,
	}
	extras := make(map[string]any)
	if hasThoughtSig && len(rawParts) > 0 {
		extras["gemini.parts"] = rawParts
	}
	if reasoningBuf.Len() > 0 {
		extras["llm.reasoning"] = reasoningBuf.String()
	}
	if len(extras) > 0 {
		msg.Extras = extras
	}

	if req.OnCall != nil {
		for _, tc := range toolCalls {
			req.OnCall(tc)
		}
	}

	return llm.Response{
		Message:  msg,
		Usage:    usage,
		Model:    modelID,
		Provider: req.Provider.Name,
	}, nil
}
