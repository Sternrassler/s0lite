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
	// UltraPresetName ist der Provider-Preset-Schlüssel für Google-AI-Ultra-OAuth (PKCE + DPoP).
	UltraPresetName = "google-ai-ultra"
	// InteractionsAPI ist der Provider-API-Modus für die Google Interactions API.
	InteractionsAPI = "google-interactions"
	// DefaultURL ist die Standard-Basis-URL der Google Gemini v1beta API.
	DefaultURL = "https://generativelanguage.googleapis.com/v1beta"
)

// preset liefert das vorkonfigurierte Google-Gemini-Provider-Preset.
func preset() llm.Provider {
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

// oAuthPreset liefert das vorkonfigurierte Google-Gemini-OAuth-Provider-Preset.
func oAuthPreset() llm.Provider {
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

// ultraPreset liefert das vorkonfigurierte Google-AI-Ultra-OAuth-Preset (PKCE + DPoP).
func ultraPreset() llm.Provider {
	return llm.Provider{
		Name:   UltraPresetName,
		Title:  "Google AI Ultra (OAuth)",
		URL:    DefaultURL,
		Key:    "",
		HasKey: true,
		API:    InteractionsAPI,
		Extras: map[string]any{
			"auth": "oauth",
			"dpop": true,
		},
		Reasoning: llm.ReasoningConfig{
			Field:  "generationConfig/thinkingConfig/thinkingLevel",
			Levels: []string{"minimal", "low", "medium", "high"},
		},
	}
}

// geminiAdapter implementiert die Google Gemini API sowie Preset-, OAuth-, Auth- und Models-Hooks.
type geminiAdapter struct {
	AuthURL      string
	TokenURL     string
	ClientID     string
	ClientSecret string
	Scopes       []string
	HTTPClient   *http.Client
	Now          func() time.Time
	Config       *core.Config
	UltraStore   auth.TokenStore

	authMu       sync.Mutex
	cfgCache     auth.ConfigCache
	loginTimeout time.Duration
}

// newAdapter erzeugt einen neuen Gemini-Provider-Adapter.
func newAdapter() *geminiAdapter {
	return &geminiAdapter{}
}

// Plugin liefert das gebündelte Plugin s0lite/gemini für die PluginRegistry.
func Plugin() core.Plugin {
	return newAdapter().Plugin()
}

// Plugin liefert das gebündelte core.Plugin für diesen Adapter.
func (a *geminiAdapter) Plugin() core.Plugin {
	return core.Plugin{
		Name: PluginName,
		Meta: core.PluginMeta{
			Title:       "Google Gemini",
			Description: "Google Gemini API Provider & OAuth Subscription Login (s0lite/gemini)",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After(core.HookCoreConfigLoad, 0, a.onConfigLoad)
			reg.Before(core.HookLLMAuth, 0, a.onLLMAuth)
			reg.Before(core.HookLLMAuthReady, 0, a.onLLMAuthReady)
			reg.Before(core.HookLLMModels, 0, a.onLLMModels)
			reg.Before(core.HookLLMAPI, 0, a.onLLMAPI)
			reg.After(core.HookModelChooseProvider, 0, a.onChooseProvider)
			reg.Wrap(core.HookModelChooseProvider, 0, a.wrapChooseProvider)
			reg.Wrap(core.HookInputRun, -100, a.wrapInputRun)
		},
	}
}

func nestedStringMap(root any, keys ...string) map[string]any {
	cur, _ := root.(map[string]any)
	for _, k := range keys {
		if cur == nil {
			return nil
		}
		cur, _ = cur[k].(map[string]any)
	}
	return cur
}

func hasCustomAPIKeyConfig(data any, name string) bool {
	existing := nestedStringMap(data, "providers", name)
	if existing == nil {
		return false
	}
	if key, _ := existing["key"].(string); strings.TrimSpace(key) != "" {
		return true
	}
	if extras := nestedStringMap(existing, "extras"); extras != nil {
		if authMode, _ := extras["auth"].(string); authMode != "" {
			switch strings.ToLower(strings.TrimSpace(authMode)) {
			case "api-key", "apikey", "api_key":
				return true
			}
		}
	}
	return false
}

func isGeminiAPI(prov llm.Provider) bool {
	api := prov.EffectiveAPI()
	return api == PresetName || api == InteractionsAPI
}

func (a *geminiAdapter) onConfigLoad(call *core.Call) error {
	ultra := ultraPreset()
	if call != nil && hasCustomAPIKeyConfig(call.Result, UltraPresetName) {
		ultra.Extras = nil
		ultra.API = PresetName
	}
	return llm.MergePresetOnConfigLoad(call, a.cfgCache.Remember, preset(), oAuthPreset(), ultra)
}

func (a *geminiAdapter) onLLMAuth(call *core.Call) error {
	return llm.HandleAuthHook(
		call,
		func(prov llm.Provider, _ *http.Request) bool { return isGeminiAPI(prov) },
		func(ctx context.Context, req *http.Request, prov llm.Provider, resolvedKey string) error {
			cfg := a.config()
			if isUltraOAuthActive(prov, cfg, req, resolvedKey) {
				if err := auth.ValidateOAuthTargetURL(req.URL, isGoogleAPIURL, "Google AI Ultra", "*.googleapis.com"); err != nil {
					return err
				}
				accessToken, err := a.ensureFreshUltraToken(ctx, cfg)
				if err != nil {
					return err
				}
				if accessToken == "" {
					return errors.New("nicht bei Google AI Ultra angemeldet (keine Google-AI-Ultra-Tokens gefunden) – wähle google-ai-ultra im interaktiven /provider-Dialog zur Anmeldung")
				}
				req.Header.Del("x-goog-api-key")
				req.Header.Del("DPoP")
				req.Header.Set("Authorization", "Bearer "+accessToken)
				return nil
			}
			toks := auth.ReadEnvTokens(cfg, tokenSpec)
			if isOAuthActive(prov, cfg, req, resolvedKey, toks) {
				accessToken, err := a.ensureFreshToken(ctx, cfg)
				if err != nil {
					return err
				}
				if accessToken == "" {
					return errors.New("nicht bei Google angemeldet (keine Google-OAuth-Tokens gefunden) – wähle gemini-oauth im interaktiven /provider-Dialog zur Anmeldung")
				}
				req.Header.Del("x-goog-api-key")
				req.Header.Set("Authorization", "Bearer "+accessToken)
				return nil
			}
			if resolvedKey != "" && req.Header.Get("x-goog-api-key") == "" {
				req.Header.Set("x-goog-api-key", resolvedKey)
			}
			return nil
		},
	)
}

func (a *geminiAdapter) onLLMAuthReady(call *core.Call) error {
	return llm.HandleAuthReadyHook(
		call,
		isGeminiAPI,
		func(prov llm.Provider, client *llm.Client) llm.AuthReadiness {
			return a.checkAuthReady(prov, a.cfgCache.ResolveWithFallback(a.Config, client.EffectiveConfig()))
		},
	)
}

func (a *geminiAdapter) onLLMModels(call *core.Call) error {
	return llm.HandleModelsHook(
		call,
		isGeminiAPI,
		a.Models,
	)
}

func (a *geminiAdapter) onLLMAPI(call *core.Call) error {
	if err := llm.HandleAPIHook(call, PresetName, a.Complete); err != nil {
		return err
	}
	if call != nil && call.Result != nil {
		return nil
	}
	return llm.HandleAPIHook(call, InteractionsAPI, a.CompleteInteractions)
}

// Models ruft GET /models?pageSize=1000 ab, filtert auf generateContent und entfernt das Präfix "models/".
func (a *geminiAdapter) Models(ctx context.Context, client *llm.Client, provider llm.Provider) ([]string, error) {
	if client == nil {
		client = llm.DefaultClient
	}
	resp, err := client.Fetch(ctx, provider, http.MethodGet, "models?pageSize=1000", nil, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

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
	Role  string `json:"role,omitempty"`
	Parts []any  `json:"parts"`
}

type geminiPart struct {
	Text             string              `json:"text,omitempty"`
	InlineData       *geminiInlineData   `json:"inlineData,omitempty"`
	FileData         *geminiFileData     `json:"fileData,omitempty"`
	FunctionCall     *geminiFuncCall     `json:"functionCall,omitempty"`
	FunctionResponse *geminiFuncResponse `json:"functionResponse,omitempty"`
}

type geminiInlineData struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

type geminiFileData struct {
	FileURI string `json:"fileUri"`
}

type geminiFuncCall struct {
	Name string `json:"name"`
	Args any    `json:"args"`
}

type geminiFuncResponse struct {
	Name     string               `json:"name"`
	Response geminiFuncResultBody `json:"response"`
}

type geminiFuncResultBody struct {
	Result string `json:"result"`
}

type geminiToolSet struct {
	FunctionDeclarations []geminiFuncDecl `json:"functionDeclarations"`
}

type geminiFuncDecl struct {
	Name                 string `json:"name"`
	Description          string `json:"description,omitempty"`
	ParametersJSONSchema any    `json:"parametersJsonSchema"`
}

func emptyJSONObjectSchema() any {
	return struct {
		Type       string   `json:"type"`
		Properties struct{} `json:"properties"`
	}{Type: "object"}
}

func appendGeminiTurn(contents []geminiContent, role string, parts []any) []geminiContent {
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
		case llm.RoleSystem, llm.RoleDeveloper:
			if txt := msg.Text(); strings.TrimSpace(txt) != "" {
				sysParts = append(sysParts, txt)
			}

		case llm.RoleUser:
			contents = appendGeminiTurn(contents, "user", buildGeminiUserParts(msg.Parts()))

		case llm.RoleTool:
			fnName := strings.TrimSpace(msg.Name)
			if fnName == "" && msg.ToolCallID != "" {
				fnName = callNames[msg.ToolCallID]
			}
			parts := []any{geminiPart{
				FunctionResponse: &geminiFuncResponse{
					Name:     fnName,
					Response: geminiFuncResultBody{Result: msg.Text()},
				},
			}}
			contents = appendGeminiTurn(contents, "user", parts)

		case llm.RoleAssistant:
			if msg.Extras != nil {
				if saved := llm.ExtractSavedItems(msg.Extras["gemini.parts"]); len(saved) > 0 {
					contents = appendGeminiTurn(contents, "model", saved)
					continue
				}
			}
			var parts []any
			if txt := msg.Text(); txt != "" {
				parts = append(parts, geminiPart{Text: txt})
			}
			for _, tc := range msg.ToolCalls {
				parts = append(parts, geminiPart{
					FunctionCall: &geminiFuncCall{
						Name: tc.Function.Name,
						Args: llm.ParseJSONObjectArgs(tc.Function.Arguments),
					},
				})
			}
			contents = appendGeminiTurn(contents, "model", parts)
		}
	}

	if len(sysParts) > 0 {
		payload["systemInstruction"] = geminiContent{
			Parts: []any{geminiPart{Text: strings.Join(sysParts, "\n\n")}},
		}
	} else {
		delete(payload, "systemInstruction")
	}

	payload["contents"] = contents

	if len(req.Tools) > 0 {
		payload["tools"] = []geminiToolSet{{FunctionDeclarations: buildGeminiFunctionDeclarations(req.Tools)}}
	} else {
		delete(payload, "tools")
	}

	ensureGeminiIncludeThoughts(payload)
	return payload
}

func buildGeminiUserParts(contentParts []llm.ContentPart) []any {
	var parts []any
	for _, p := range contentParts {
		if p.Type == llm.ContentTypeImageURL || p.ImageURL != nil {
			if p.ImageURL == nil {
				continue
			}
			imgURL := strings.TrimSpace(p.ImageURL.URL)
			if imgURL == "" {
				continue
			}
			if mime, data, ok := llm.ParseBase64DataURI(imgURL); ok {
				parts = append(parts, geminiPart{InlineData: &geminiInlineData{MimeType: mime, Data: data}})
			} else {
				parts = append(parts, geminiPart{FileData: &geminiFileData{FileURI: imgURL}})
			}
			continue
		}
		if p.Text != "" {
			parts = append(parts, geminiPart{Text: p.Text})
		}
	}
	return parts
}

func buildGeminiFunctionDeclarations(tools []llm.ToolDef) []geminiFuncDecl {
	decls := make([]geminiFuncDecl, 0, len(tools))
	for _, td := range tools {
		schema := emptyJSONObjectSchema()
		if td.Function.Parameters != nil {
			schema = llm.CloneAnyValue(td.Function.Parameters)
		}
		decls = append(decls, geminiFuncDecl{
			Name:                 td.Function.Name,
			Description:          td.Function.Description,
			ParametersJSONSchema: schema,
		})
	}
	return decls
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

type geminiSSEChunk struct {
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error"`
	PromptFeedback *struct {
		BlockReason        string `json:"blockReason"`
		BlockReasonMessage string `json:"blockReasonMessage"`
	} `json:"promptFeedback"`
	Candidates    []geminiSSECandidate `json:"candidates"`
	UsageMetadata *geminiSSEUsage      `json:"usageMetadata"`
}

type geminiSSECandidate struct {
	FinishReason string `json:"finishReason"`
	Content      *struct {
		Role  string           `json:"role"`
		Parts []map[string]any `json:"parts"`
	} `json:"content"`
}

type geminiSSEUsage struct {
	PromptTokenCount        int `json:"promptTokenCount"`
	CandidatesTokenCount    int `json:"candidatesTokenCount"`
	TotalTokenCount         int `json:"totalTokenCount"`
	CachedContentTokenCount int `json:"cachedContentTokenCount"`
}

type geminiSSEState struct {
	ctx           context.Context
	client        *llm.Client
	req           llm.Request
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
	bufferBudget  llm.StreamBufferBudget
}

func (s *geminiSSEState) processEvent(_, rawData string) error {
	trimmed := strings.TrimSpace(rawData)
	if trimmed == "" || trimmed == "[DONE]" {
		return nil
	}

	var chunk geminiSSEChunk
	if err := json.Unmarshal([]byte(trimmed), &chunk); err != nil {
		return fmt.Errorf("ungültiger Gemini-SSE-Chunk: %w", err)
	}

	if err := s.checkChunkError(&chunk); err != nil {
		return err
	}
	if chunk.UsageMetadata != nil {
		s.applyUsage(chunk.UsageMetadata)
	}
	for _, cand := range chunk.Candidates {
		if err := s.processCandidate(cand); err != nil {
			return err
		}
	}
	return nil
}

func (s *geminiSSEState) checkChunkError(chunk *geminiSSEChunk) error {
	if chunk.Error != nil && (chunk.Error.Code != 0 || chunk.Error.Message != "" || chunk.Error.Status != "") {
		httpErr := classifyGeminiError(chunk.Error.Code, chunk.Error.Status, chunk.Error.Message)
		if s.receivedToken {
			return fmt.Errorf("%w: %w", llm.ErrStreamLost, httpErr)
		}
		return httpErr
	}
	if chunk.PromptFeedback != nil && strings.TrimSpace(chunk.PromptFeedback.BlockReason) != "" {
		msg := strings.TrimSpace(chunk.PromptFeedback.BlockReasonMessage)
		if msg != "" {
			s.blockedErr = fmt.Errorf("Gemini-Prompt blockiert (%s): %s", chunk.PromptFeedback.BlockReason, msg)
		} else {
			s.blockedErr = fmt.Errorf("Gemini-Prompt blockiert (%s)", chunk.PromptFeedback.BlockReason)
		}
		return llm.ErrStopSSE
	}
	return nil
}

func (s *geminiSSEState) applyUsage(um *geminiSSEUsage) {
	s.usage.PromptTokens = um.PromptTokenCount
	s.usage.CachedTokens = um.CachedContentTokenCount
	s.usage.TotalTokens = um.TotalTokenCount
	if um.TotalTokenCount >= um.PromptTokenCount && um.TotalTokenCount > 0 {
		s.usage.CompletionTokens = um.TotalTokenCount - um.PromptTokenCount
		return
	}
	s.usage.CompletionTokens = um.CandidatesTokenCount
	if s.usage.TotalTokens == 0 && (s.usage.PromptTokens > 0 || s.usage.CompletionTokens > 0) {
		s.usage.TotalTokens = s.usage.PromptTokens + s.usage.CompletionTokens
	}
}

func (s *geminiSSEState) processCandidate(cand geminiSSECandidate) error {
	if cand.Content != nil {
		for _, part := range cand.Content.Parts {
			if err := s.processPart(part); err != nil {
				return err
			}
		}
	}
	if cand.FinishReason != "" {
		if isBlockedFinishReason(cand.FinishReason) {
			s.blockedErr = fmt.Errorf("Gemini-Antwort blockiert (%s)", cand.FinishReason)
			return llm.ErrStopSSE
		}
		s.sawFinish = true
	}
	return nil
}

func (s *geminiSSEState) processPart(part map[string]any) error {
	if part == nil {
		return nil
	}
	clonedPart := llm.CloneAnyValue(part).(map[string]any)
	s.rawParts = append(s.rawParts, clonedPart)

	if sig, _ := part["thoughtSignature"].(string); sig != "" {
		s.hasThoughtSig = true
	}
	if err := s.processTextPart(part); err != nil {
		return err
	}
	return s.processFunctionCallPart(part)
}

func (s *geminiSSEState) processTextPart(part map[string]any) error {
	txt, _ := part["text"].(string)
	if txt == "" {
		return nil
	}
	if err := s.bufferBudget.Add(len(txt)); err != nil {
		return err
	}
	s.receivedToken = true
	if isThought, _ := part["thought"].(bool); isThought {
		s.reasoningBuf.WriteString(txt)
		if s.req.OnThink != nil {
			s.req.OnThink(txt)
		}
		return nil
	}
	s.contentBuf.WriteString(txt)
	if s.req.OnText != nil {
		s.req.OnText(txt)
	}
	return nil
}

func (s *geminiSSEState) processFunctionCallPart(part map[string]any) error {
	fc, ok := part["functionCall"].(map[string]any)
	if !ok || fc == nil {
		return nil
	}
	name, _ := fc["name"].(string)
	callID, _ := fc["id"].(string)
	if strings.TrimSpace(callID) == "" {
		s.callSeq++
		callID = fmt.Sprintf("call_%d", s.callSeq)
	}
	argsStr := "{}"
	if argsVal, exists := fc["args"]; exists && argsVal != nil {
		if encoded, encErr := json.Marshal(argsVal); encErr == nil {
			argsStr = string(encoded)
		}
	}
	if err := s.bufferBudget.Add(len(name) + len(argsStr) + len(callID)); err != nil {
		return err
	}
	s.receivedToken = true
	s.client.Calling(s.ctx, name)
	s.toolCalls = append(s.toolCalls, llm.ToolCall{
		ID:   callID,
		Type: "function",
		Function: llm.ToolCallFunction{
			Name:      name,
			Arguments: argsStr,
		},
	})
	return nil
}

func (s *geminiSSEState) buildResponse(modelID string) (llm.Response, error) {
	if s.blockedErr != nil {
		return llm.Response{}, s.blockedErr
	}
	if !s.receivedToken && !s.sawFinish {
		return llm.Response{}, fmt.Errorf("%w: leerer Gemini-SSE-Stream ohne Antwort", llm.ErrUnavailable)
	}
	if !s.sawFinish {
		return llm.Response{}, fmt.Errorf("%w: Gemini-Stream vor finishReason unterbrochen", llm.ErrStreamLost)
	}

	msg := llm.Message{
		Role:      llm.RoleAssistant,
		Content:   s.contentBuf.String(),
		ToolCalls: s.toolCalls,
	}
	extras := make(map[string]any)
	if s.hasThoughtSig && len(s.rawParts) > 0 {
		extras["gemini.parts"] = s.rawParts
	}
	if s.reasoningBuf.Len() > 0 {
		extras["llm.reasoning"] = s.reasoningBuf.String()
	}
	if len(extras) > 0 {
		msg.Extras = extras
	}

	if s.req.OnCall != nil {
		for _, tc := range s.toolCalls {
			s.req.OnCall(tc)
		}
	}

	return llm.Response{
		Message:  msg,
		Usage:    s.usage,
		Model:    modelID,
		Provider: s.req.Provider.Name,
	}, nil
}

// Complete führt eine Anfrage gegen die Gemini Streaming API
// (POST /models/<model>:streamGenerateContent?alt=sse) aus.
func (a *geminiAdapter) Complete(ctx context.Context, client *llm.Client, req llm.Request) (llm.Response, error) {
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
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 {
		return llm.Response{}, llm.ReadHTTPError(resp)
	}

	state := &geminiSSEState{ctx: ctx, client: client, req: req}
	if err := llm.RunSSEStream(ctx, client, resp.Body, &state.receivedToken, state.processEvent); err != nil {
		return llm.Response{}, err
	}
	return state.buildResponse(modelID)
}
