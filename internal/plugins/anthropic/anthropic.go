package anthropic

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

const (
	// PluginName ist der kanonische Plugin-Name für das gebündelte Anthropic-Plugin.
	PluginName = "s0lite/anthropic"
	// PresetName ist der Provider-Preset-Schlüssel in der Konfiguration.
	PresetName = "anthropic"
	// DefaultURL ist die Standard-Basis-URL der Anthropic Messages API.
	DefaultURL = "https://api.anthropic.com/v1"
	// DefaultVersion ist der Standard-Wert für den Header anthropic-version.
	DefaultVersion = "2023-06-01"
	// DefaultMaxTokens ist das Fallback-Limit, falls /models/<id> kein max_tokens liefert.
	DefaultMaxTokens = 8192
)

// Preset liefert das vorkonfigurierte Anthropic-Provider-Preset.
func Preset() llm.Provider {
	return llm.Provider{
		Name:   PresetName,
		Title:  "Anthropic API",
		URL:    DefaultURL,
		Key:    "$ANTHROPIC_API_KEY",
		HasKey: true,
		API:    "anthropic",
		Headers: map[string]string{
			"anthropic-version": DefaultVersion,
		},
		Reasoning: llm.ReasoningConfig{
			Field:  "output_config/effort",
			Levels: []string{"low", "medium", "high", "max"},
		},
	}
}

// Adapter implementiert die Anthropic Messages API sowie Preset-, OAuth-, Auth- und Models-Hooks.
type Adapter struct {
	AuthURL    string
	TokenURL   string
	ClientID   string
	Scopes     []string
	HTTPClient *http.Client
	Now        func() time.Time
	Config     *core.Config

	mu             sync.RWMutex
	maxTokensCache map[string]int
	authMu         sync.Mutex
	cfgMu          sync.RWMutex
	observedCfg    *core.Config
	loginTimeout   time.Duration
}

// NewAdapter erzeugt einen neuen Anthropic-Provider-Adapter mit leerem max_tokens-Cache.
func NewAdapter() *Adapter {
	return &Adapter{
		maxTokensCache: make(map[string]int),
	}
}

// Plugin liefert das gebündelte Plugin s0lite/anthropic für die PluginRegistry.
func Plugin() core.Plugin {
	return NewAdapter().Plugin()
}

// Plugin liefert das gebündelte core.Plugin für diesen Adapter.
func (a *Adapter) Plugin() core.Plugin {
	return core.Plugin{
		Name: PluginName,
		Meta: core.PluginMeta{
			Title:       "Anthropic",
			Description: "Anthropic Messages API Provider & OAuth Subscription Login (s0lite/anthropic)",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After("core.config.load", 0, a.onConfigLoad)
			reg.Before("llm.auth", 0, a.onLLMAuth)
			reg.Before("llm.auth_ready", 0, a.onLLMAuthReady)
			reg.Before("llm.models", 0, a.onLLMModels)
			reg.Before("llm.api", 0, a.onLLMAPI)
			reg.Wrap("model.choose_provider", 0, a.wrapChooseProvider)
			reg.Wrap("input.run", -100, a.wrapInputRun)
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
	call.Result = llm.MergeProviderPreset(m, Preset())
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
	if !ok || prov.EffectiveAPI() != "anthropic" {
		return nil
	}
	var resolvedKey string
	if len(call.Args) > 2 {
		resolvedKey, _ = call.Args[2].(string)
	}

	cfg := a.config()
	toks := readTokensFromEnv(cfg)
	if isSubscriptionAuthActive(prov, cfg, req, resolvedKey, toks) {
		if err := validateOAuthTargetURL(req.URL); err != nil {
			return err
		}
		ctx := call.Context
		if ctx == nil {
			ctx = context.Background()
		}
		accessToken, err := a.ensureFreshToken(ctx, cfg)
		if err != nil {
			return err
		}
		if accessToken == "" {
			return errors.New("nicht bei Claude angemeldet (keine Anthropic-OAuth-Tokens gefunden) – wähle anthropic → Claude-Subscription-OAuth im interaktiven /provider-Dialog zur Anmeldung")
		}
		req.Header.Del("x-api-key")
		req.Header.Set("Authorization", "Bearer "+accessToken)
		if req.Header.Get("anthropic-version") == "" {
			req.Header.Set("anthropic-version", DefaultVersion)
		}
		call.SetResult(req)
		return nil
	}

	if resolvedKey != "" && req.Header.Get("x-api-key") == "" {
		req.Header.Set("x-api-key", resolvedKey)
	}
	if req.Header.Get("anthropic-version") == "" {
		req.Header.Set("anthropic-version", DefaultVersion)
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
	if !ok || prov.EffectiveAPI() != "anthropic" {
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
	if !ok || prov.EffectiveAPI() != "anthropic" {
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
	if strings.TrimSpace(apiName) != "anthropic" {
		return nil
	}
	call.SetResult(llm.APIFunc(a.Complete))
	return nil
}

// Models ruft GET /models?limit=1000 ab und liefert sortierte Modell-IDs.
func (a *Adapter) Models(ctx context.Context, client *llm.Client, provider llm.Provider) ([]string, error) {
	if client == nil {
		client = llm.DefaultClient
	}
	resp, err := client.Fetch(ctx, provider, http.MethodGet, "models?limit=1000", nil, nil)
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
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("Anthropic-Modellantwort parsen: %w", err)
	}

	seen := make(map[string]struct{}, len(parsed.Data))
	ids := make([]string, 0, len(parsed.Data))
	for _, item := range parsed.Data {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	slices.SortFunc(ids, cmp.Compare[string])
	return ids, nil
}

func positiveIntFromAny(v any) int {
	switch val := v.(type) {
	case int:
		if val > 0 {
			return val
		}
	case int64:
		if val > 0 {
			return int(val)
		}
	case float64:
		if val > 0 {
			return int(val)
		}
	case json.Number:
		if n, err := val.Int64(); err == nil && n > 0 {
			return int(n)
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

func (a *Adapter) resolveMaxTokens(ctx context.Context, client *llm.Client, req llm.Request) int {
	if req.Body != nil {
		if n := positiveIntFromAny(req.Body["max_tokens"]); n > 0 {
			return n
		}
	}
	modelID := strings.TrimSpace(req.Model)
	if modelID == "" {
		return DefaultMaxTokens
	}
	cacheKey := strings.TrimRight(strings.TrimSpace(req.Provider.URL), "/") + "\x00" + modelID

	a.mu.RLock()
	cached := a.maxTokensCache[cacheKey]
	a.mu.RUnlock()
	if cached > 0 {
		return cached
	}

	resp, err := client.Fetch(ctx, req.Provider, http.MethodGet, "models/"+url.PathEscape(modelID), nil, req.Headers)
	if err != nil {
		return DefaultMaxTokens
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		a.mu.Lock()
		a.maxTokensCache[cacheKey] = DefaultMaxTokens
		a.mu.Unlock()
		return DefaultMaxTokens
	}
	if resp.StatusCode >= 400 {
		return DefaultMaxTokens
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return DefaultMaxTokens
	}
	var info struct {
		MaxTokens int `json:"max_tokens"`
	}
	if err := json.Unmarshal(raw, &info); err != nil || info.MaxTokens <= 0 {
		return DefaultMaxTokens
	}

	a.mu.Lock()
	a.maxTokensCache[cacheKey] = info.MaxTokens
	a.mu.Unlock()
	return info.MaxTokens
}

func extractSavedBlocks(raw any) []map[string]any {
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

func convertPartsToAnthropicBlocks(parts []llm.ContentPart) []map[string]any {
	blocks := make([]map[string]any, 0, len(parts))
	for _, p := range parts {
		if p.Type == "image_url" || p.ImageURL != nil {
			if p.ImageURL == nil {
				continue
			}
			imgURL := strings.TrimSpace(p.ImageURL.URL)
			if imgURL == "" {
				continue
			}
			if mime, data, ok := llm.ParseBase64DataURI(imgURL); ok {
				blocks = append(blocks, map[string]any{
					"type": "image",
					"source": map[string]any{
						"type":       "base64",
						"media_type": mime,
						"data":       data,
					},
				})
			} else {
				blocks = append(blocks, map[string]any{
					"type": "image",
					"source": map[string]any{
						"type": "url",
						"url":  imgURL,
					},
				})
			}
			continue
		}
		if p.Text != "" {
			blocks = append(blocks, map[string]any{
				"type": "text",
				"text": p.Text,
			})
		}
	}
	return blocks
}

type anthropicTurn struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

func appendTurnBlocks(turns []anthropicTurn, role string, blocks []map[string]any) []anthropicTurn {
	if len(blocks) == 0 {
		return turns
	}
	if n := len(turns); n > 0 && turns[n-1].Role == role {
		existing, _ := turns[n-1].Content.([]map[string]any)
		turns[n-1].Content = append(existing, blocks...)
		return turns
	}
	return append(turns, anthropicTurn{
		Role:    role,
		Content: blocks,
	})
}

func buildAnthropicPayload(req llm.Request, maxTokens int, useSavedBlocks bool) (map[string]any, bool) {
	payload := make(map[string]any)
	for k, v := range req.Body {
		payload[k] = llm.CloneAnyValue(v)
	}
	if req.Model != "" {
		payload["model"] = req.Model
	}
	payload["max_tokens"] = maxTokens
	payload["stream"] = true
	if _, exists := payload["cache_control"]; !exists {
		payload["cache_control"] = map[string]any{"type": "ephemeral"}
	}

	var sysParts []string
	turns := make([]anthropicTurn, 0, len(req.Messages))
	usedSavedBlocks := false

	for _, msg := range req.Messages {
		switch msg.Role {
		case "system", "developer":
			if txt := msg.Text(); strings.TrimSpace(txt) != "" {
				sysParts = append(sysParts, txt)
			}
		case "user":
			blocks := convertPartsToAnthropicBlocks(msg.Parts())
			turns = appendTurnBlocks(turns, "user", blocks)
		case "tool":
			parts := msg.Parts()
			hasImage := false
			for _, p := range parts {
				if p.Type == "image_url" || p.ImageURL != nil {
					hasImage = true
					break
				}
			}
			var contentVal any = msg.Text()
			if hasImage {
				contentVal = convertPartsToAnthropicBlocks(parts)
			}
			block := map[string]any{
				"type":        "tool_result",
				"tool_use_id": msg.ToolCallID,
				"content":     contentVal,
			}
			turns = appendTurnBlocks(turns, "user", []map[string]any{block})
		case "assistant":
			if useSavedBlocks && msg.Extras != nil {
				if saved := extractSavedBlocks(msg.Extras["anthropic.content"]); len(saved) > 0 {
					usedSavedBlocks = true
					turns = appendTurnBlocks(turns, "assistant", saved)
					continue
				}
			}
			var blocks []map[string]any
			if txt := msg.Text(); txt != "" {
				blocks = append(blocks, map[string]any{
					"type": "text",
					"text": txt,
				})
			}
			for _, tc := range msg.ToolCalls {
				id := tc.ID
				if id == "" {
					id = llm.GenerateToolCallID()
				}
				blocks = append(blocks, map[string]any{
					"type":  "tool_use",
					"id":    id,
					"name":  tc.Function.Name,
					"input": parseJSONObjectArgs(tc.Function.Arguments),
				})
			}
			turns = appendTurnBlocks(turns, "assistant", blocks)
		}
	}

	if len(sysParts) > 0 {
		payload["system"] = strings.Join(sysParts, "\n\n")
	} else {
		delete(payload, "system")
	}
	payload["messages"] = turns

	if len(req.Tools) > 0 {
		toolsOut := make([]map[string]any, 0, len(req.Tools))
		for _, td := range req.Tools {
			schema := map[string]any{"type": "object", "properties": map[string]any{}}
			if td.Function.Parameters != nil {
				schema = llm.CloneAnyValue(td.Function.Parameters).(map[string]any)
			}
			toolObj := map[string]any{
				"name":         td.Function.Name,
				"input_schema": schema,
			}
			if td.Function.Description != "" {
				toolObj["description"] = td.Function.Description
			}
			toolsOut = append(toolsOut, toolObj)
		}
		payload["tools"] = toolsOut
	} else {
		delete(payload, "tools")
	}

	return payload, usedSavedBlocks
}

func isInvalidThinking400(err error) bool {
	var httpErr *llm.HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusBadRequest {
		return false
	}
	lower := strings.ToLower(httpErr.Body)
	return strings.Contains(lower, "thinking") || strings.Contains(lower, "signature")
}

func classifyAnthropicError(errType, message string) *llm.HTTPError {
	t := strings.ToLower(strings.TrimSpace(errType))
	switch t {
	case "overloaded_error":
		return &llm.HTTPError{StatusCode: http.StatusServiceUnavailable, Body: message}
	case "rate_limit_error":
		return &llm.HTTPError{StatusCode: http.StatusTooManyRequests, Body: message}
	case "api_error", "timeout_error":
		return &llm.HTTPError{StatusCode: http.StatusServiceUnavailable, Body: message}
	case "authentication_error":
		return &llm.HTTPError{StatusCode: http.StatusUnauthorized, Body: message}
	case "permission_error":
		return &llm.HTTPError{StatusCode: http.StatusForbidden, Body: message}
	case "not_found_error":
		return &llm.HTTPError{StatusCode: http.StatusNotFound, Body: message}
	case "invalid_request_error", "request_too_large":
		return &llm.HTTPError{StatusCode: http.StatusBadRequest, Body: message}
	default:
		return llm.SSEErrorToHTTPError(&llm.SSEErrorPayload{
			Type:    errType,
			Message: message,
		})
	}
}

type anthropicStreamBlock struct {
	typ          string
	id           string
	name         string
	data         string
	textBuf      strings.Builder
	thinkingBuf  strings.Builder
	signatureBuf strings.Builder
	inputBuf     strings.Builder
	initialInput map[string]any
}

type anthropicSSEUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheCreation            *struct {
		Ephemeral5mInputTokens int `json:"ephemeral_5m_input_tokens"`
		Ephemeral1hInputTokens int `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
}

// Complete führt eine Anfrage gegen die Anthropic Messages API (POST /messages, SSE) aus.
func (a *Adapter) Complete(ctx context.Context, client *llm.Client, req llm.Request) (llm.Response, error) {
	if client == nil {
		client = llm.DefaultClient
	}
	if ctx == nil {
		ctx = context.Background()
	}

	maxTokens := a.resolveMaxTokens(ctx, client, req)
	useSavedBlocks := true

	for attempt := 0; attempt < 2; attempt++ {
		payload, usedSaved := buildAnthropicPayload(req, maxTokens, useSavedBlocks)
		resp, err := client.Fetch(ctx, req.Provider, http.MethodPost, "messages", payload, req.Headers)
		if err != nil {
			return llm.Response{}, err
		}
		if resp.StatusCode >= 400 {
			httpErr := llm.ReadHTTPError(resp)
			_ = resp.Body.Close()
			if attempt == 0 && usedSaved && isInvalidThinking400(httpErr) {
				useSavedBlocks = false
				continue
			}
			return llm.Response{}, httpErr
		}
		outResp, streamErr := a.readSSE(ctx, client, req, resp.Body)
		_ = resp.Body.Close()
		if streamErr == nil {
			outResp.RateLimits = parseAnthropicRateLimits(resp.Header, req.Provider.Name, outResp.Model)
			if outResp.RateLimits != nil {
				endpointURL := strings.TrimRight(strings.TrimSpace(req.Provider.URL), "/") + "/messages"
				if resp.Request != nil && resp.Request.URL != nil {
					endpointURL = resp.Request.URL.String()
				}
				authHash := a.checkAuthReady(req.Provider, a.resolveEffectiveConfig(client)).AuthContextHash
				observedAt := a.now()
				if (a == nil || a.Now == nil) && client != nil && client.Now != nil {
					observedAt = client.Now()
				}
				outResp.RateLimits.PopulateEvidence(
					observedAt,
					llm.DefaultRateLimitMaxAgeSeconds,
					"anthropic-headers",
					endpointURL,
					authHash,
					outResp.Model,
				)
			}
		}
		return outResp, streamErr
	}
	return llm.Response{}, errors.New("Anthropic-Request unerwartet beendet")
}

func (a *Adapter) readSSE(ctx context.Context, client *llm.Client, req llm.Request, body io.Reader) (llm.Response, error) {
	var (
		model                 = req.Model
		stopReason            string
		contentBuf            strings.Builder
		reasoningBuf          strings.Builder
		blocks                = make(map[int]*anthropicStreamBlock)
		maxBlockIdx           = -1
		inputTokens           int
		outputTokens          int
		cacheReadTokens       int
		cacheCreationTokens   int
		cacheWriteShortTokens int
		cacheWriteLongTokens  int
		receivedToken         bool
		sawStop               bool
		bufferedBytes         int
	)

	addBuffered := func(n int) error {
		bufferedBytes += n
		return llm.CheckBufferLimit(bufferedBytes)
	}

	getBlock := func(idx int, typ string) *anthropicStreamBlock {
		if idx > maxBlockIdx {
			maxBlockIdx = idx
		}
		blk, exists := blocks[idx]
		if !exists {
			blk = &anthropicStreamBlock{typ: typ}
			blocks[idx] = blk
		} else if blk.typ == "" && typ != "" {
			blk.typ = typ
		}
		return blk
	}

	processEvent := func(eventName, rawData string) error {
		trimmed := strings.TrimSpace(rawData)
		if trimmed == "" || trimmed == "[DONE]" {
			return nil
		}

		var envelope struct {
			Type    string `json:"type"`
			Index   int    `json:"index"`
			Message *struct {
				Model string             `json:"model"`
				Usage *anthropicSSEUsage `json:"usage"`
			} `json:"message"`
			ContentBlock *struct {
				Type      string         `json:"type"`
				ID        string         `json:"id"`
				Name      string         `json:"name"`
				Text      string         `json:"text"`
				Thinking  string         `json:"thinking"`
				Signature string         `json:"signature"`
				Data      string         `json:"data"`
				Input     map[string]any `json:"input"`
			} `json:"content_block"`
			Delta *struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				Thinking    string `json:"thinking"`
				Signature   string `json:"signature"`
				PartialJSON string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
			} `json:"delta"`
			Usage *anthropicSSEUsage `json:"usage"`
			Error *struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(trimmed), &envelope); err != nil {
			return fmt.Errorf("ungültiges Anthropic-SSE-Event: %w", err)
		}

		evType := strings.TrimSpace(envelope.Type)
		if evType == "" {
			evType = strings.TrimSpace(eventName)
		}

		switch evType {
		case "ping":
			return nil

		case "error":
			errType := ""
			errMsg := ""
			if envelope.Error != nil {
				errType = envelope.Error.Type
				errMsg = envelope.Error.Message
			}
			httpErr := classifyAnthropicError(errType, errMsg)
			if receivedToken {
				return fmt.Errorf("%w: %w", llm.ErrStreamLost, httpErr)
			}
			return httpErr

		case "message_start":
			if envelope.Message != nil {
				if envelope.Message.Model != "" {
					model = envelope.Message.Model
				}
				if u := envelope.Message.Usage; u != nil {
					inputTokens = u.InputTokens
					outputTokens = u.OutputTokens
					cacheReadTokens = u.CacheReadInputTokens
					cacheCreationTokens = u.CacheCreationInputTokens
					if u.CacheCreation != nil {
						cacheWriteShortTokens = u.CacheCreation.Ephemeral5mInputTokens
						cacheWriteLongTokens = u.CacheCreation.Ephemeral1hInputTokens
					}
				}
			}

		case "content_block_start":
			if envelope.ContentBlock == nil {
				return nil
			}
			cb := envelope.ContentBlock
			blk := getBlock(envelope.Index, cb.Type)
			switch cb.Type {
			case "text":
				if cb.Text != "" {
					if err := addBuffered(len(cb.Text)); err != nil {
						return err
					}
					receivedToken = true
					blk.textBuf.WriteString(cb.Text)
					contentBuf.WriteString(cb.Text)
					if req.OnText != nil {
						req.OnText(cb.Text)
					}
				}
			case "thinking":
				if cb.Thinking != "" {
					if err := addBuffered(len(cb.Thinking)); err != nil {
						return err
					}
					receivedToken = true
					blk.thinkingBuf.WriteString(cb.Thinking)
					reasoningBuf.WriteString(cb.Thinking)
					if req.OnThink != nil {
						req.OnThink(cb.Thinking)
					}
				}
				if cb.Signature != "" {
					if err := addBuffered(len(cb.Signature)); err != nil {
						return err
					}
					blk.signatureBuf.WriteString(cb.Signature)
				}
			case "redacted_thinking":
				if cb.Data != "" {
					if err := addBuffered(len(cb.Data)); err != nil {
						return err
					}
					blk.data = cb.Data
				}
			case "tool_use":
				blk.id = cb.ID
				blk.name = cb.Name
				if len(cb.Input) > 0 {
					blk.initialInput = llm.CloneAnyValue(cb.Input).(map[string]any)
				}
				receivedToken = true
				client.Calling(ctx, cb.Name)
			}

		case "content_block_delta":
			if envelope.Delta == nil {
				return nil
			}
			d := envelope.Delta
			blk := getBlock(envelope.Index, "")
			switch d.Type {
			case "text_delta":
				if d.Text != "" {
					if err := addBuffered(len(d.Text)); err != nil {
						return err
					}
					receivedToken = true
					blk.textBuf.WriteString(d.Text)
					contentBuf.WriteString(d.Text)
					if req.OnText != nil {
						req.OnText(d.Text)
					}
				}
			case "thinking_delta":
				if d.Thinking != "" {
					if err := addBuffered(len(d.Thinking)); err != nil {
						return err
					}
					receivedToken = true
					blk.thinkingBuf.WriteString(d.Thinking)
					reasoningBuf.WriteString(d.Thinking)
					if req.OnThink != nil {
						req.OnThink(d.Thinking)
					}
				}
			case "signature_delta":
				if d.Signature != "" {
					if err := addBuffered(len(d.Signature)); err != nil {
						return err
					}
					blk.signatureBuf.WriteString(d.Signature)
				}
			case "input_json_delta":
				if d.PartialJSON != "" {
					if err := addBuffered(len(d.PartialJSON)); err != nil {
						return err
					}
					blk.inputBuf.WriteString(d.PartialJSON)
				}
				receivedToken = true
				client.Calling(ctx, blk.name)
			}

		case "message_delta":
			if envelope.Delta != nil && envelope.Delta.StopReason != "" {
				stopReason = envelope.Delta.StopReason
			}
			if u := envelope.Usage; u != nil {
				if u.OutputTokens > 0 {
					outputTokens = u.OutputTokens
				}
				if u.InputTokens > 0 {
					inputTokens = u.InputTokens
				}
				if u.CacheReadInputTokens > 0 {
					cacheReadTokens = u.CacheReadInputTokens
				}
				if u.CacheCreationInputTokens > 0 {
					cacheCreationTokens = u.CacheCreationInputTokens
				}
				if u.CacheCreation != nil {
					if u.CacheCreation.Ephemeral5mInputTokens > 0 {
						cacheWriteShortTokens = u.CacheCreation.Ephemeral5mInputTokens
					}
					if u.CacheCreation.Ephemeral1hInputTokens > 0 {
						cacheWriteLongTokens = u.CacheCreation.Ephemeral1hInputTokens
					}
				}
			}

		case "message_stop":
			sawStop = true
			return llm.ErrStopSSE
		}
		return nil
	}

	if err := llm.StreamSSE(ctx, body, processEvent); err != nil {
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
		return llm.Response{}, fmt.Errorf("%w: %v", llm.ErrUnavailable, err)
	}

	if stopReason == "refusal" {
		return llm.Response{}, errors.New("Anthropic-Antwort abgelehnt (stop_reason=refusal)")
	}
	if !sawStop {
		if !receivedToken && stopReason == "" {
			return llm.Response{}, fmt.Errorf("%w: leerer Anthropic-SSE-Stream ohne Antwort", llm.ErrUnavailable)
		}
		if stopReason == "" {
			return llm.Response{}, fmt.Errorf("%w: Anthropic-Stream vor message_stop unterbrochen", llm.ErrStreamLost)
		}
	}

	savedBlocks := make([]map[string]any, 0, len(blocks))
	var toolCalls []llm.ToolCall

	for idx := 0; idx <= maxBlockIdx; idx++ {
		blk, exists := blocks[idx]
		if !exists {
			continue
		}
		switch blk.typ {
		case "text":
			savedBlocks = append(savedBlocks, map[string]any{
				"type": "text",
				"text": blk.textBuf.String(),
			})
		case "thinking":
			blockMap := map[string]any{
				"type":     "thinking",
				"thinking": blk.thinkingBuf.String(),
			}
			if sig := blk.signatureBuf.String(); sig != "" {
				blockMap["signature"] = sig
			}
			savedBlocks = append(savedBlocks, blockMap)
		case "redacted_thinking":
			savedBlocks = append(savedBlocks, map[string]any{
				"type": "redacted_thinking",
				"data": blk.data,
			})
		case "tool_use":
			id := blk.id
			if id == "" {
				id = llm.GenerateToolCallID()
			}
			argsStr := blk.inputBuf.String()
			var inputMap map[string]any
			if strings.TrimSpace(argsStr) != "" {
				inputMap = parseJSONObjectArgs(argsStr)
			} else if len(blk.initialInput) > 0 {
				inputMap = blk.initialInput
				if encoded, err := json.Marshal(inputMap); err == nil {
					argsStr = string(encoded)
				} else {
					argsStr = "{}"
				}
			} else {
				argsStr = "{}"
				inputMap = map[string]any{}
			}
			savedBlocks = append(savedBlocks, map[string]any{
				"type":  "tool_use",
				"id":    id,
				"name":  blk.name,
				"input": inputMap,
			})
			toolCalls = append(toolCalls, llm.ToolCall{
				ID:   id,
				Type: "function",
				Function: llm.ToolCallFunction{
					Name:      blk.name,
					Arguments: argsStr,
				},
			})
		}
	}

	writeShort := cacheWriteShortTokens
	writeLong := cacheWriteLongTokens
	if writeShort == 0 && writeLong == 0 && cacheCreationTokens > 0 {
		writeShort = cacheCreationTokens
	} else if cacheCreationTokens > writeShort+writeLong {
		writeShort += cacheCreationTokens - (writeShort + writeLong)
	}
	totalCacheCreation := cacheCreationTokens
	if totalCacheCreation == 0 {
		totalCacheCreation = writeShort + writeLong
	}
	promptTokens := inputTokens + cacheReadTokens + totalCacheCreation
	usage := llm.Usage{
		PromptTokens:         promptTokens,
		CompletionTokens:     outputTokens,
		TotalTokens:          promptTokens + outputTokens,
		CachedTokens:         cacheReadTokens,
		CacheWriteTokens:     writeShort,
		CacheWriteLongTokens: writeLong,
	}

	msg := llm.Message{
		Role:      "assistant",
		Content:   contentBuf.String(),
		ToolCalls: toolCalls,
	}
	extras := make(map[string]any)
	if len(savedBlocks) > 0 {
		extras["anthropic.content"] = savedBlocks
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
		Model:    model,
		Provider: req.Provider.Name,
	}, nil
}

func parseAnthropicReset(raw string) int64 {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0
	}
	if n, err := strconv.ParseInt(trimmed, 10, 64); err == nil && n > 0 {
		return n
	}
	if f, err := strconv.ParseFloat(trimmed, 64); err == nil && f > 0 {
		return int64(f)
	}
	if t, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return t.Unix()
	}
	if t, err := time.Parse(time.RFC3339, trimmed); err == nil {
		return t.Unix()
	}
	return 0
}

func parseAnthropicWindow(hdr http.Header, key string, windowMinutes int, label string) *llm.RateLimitWindow {
	if hdr == nil || key == "" {
		return nil
	}
	rawUtil := strings.TrimSpace(hdr.Get("anthropic-ratelimit-unified-" + key + "-utilization"))
	if rawUtil == "" {
		return nil
	}
	val, err := strconv.ParseFloat(rawUtil, 64)
	if err != nil || val < 0 {
		return nil
	}
	val *= 100.0
	return &llm.RateLimitWindow{
		UsedPercent:   val,
		WindowMinutes: windowMinutes,
		ResetAt:       parseAnthropicReset(hdr.Get("anthropic-ratelimit-unified-" + key + "-reset")),
		Label:         label,
	}
}

func parseAnthropicRateLimits(hdr http.Header, providerName, model string) *llm.RateLimits {
	if hdr == nil {
		return nil
	}
	fiveHour := parseAnthropicWindow(hdr, "5h", 300, "5h")

	lowerModel := strings.ToLower(strings.TrimSpace(model))
	var candidates []string
	switch {
	case strings.Contains(lowerModel, "opus"):
		candidates = []string{"7d_opus", "7d-opus", "7d"}
	case strings.Contains(lowerModel, "sonnet"):
		candidates = []string{"7d_sonnet", "7d-sonnet", "7d"}
	case strings.Contains(lowerModel, "haiku"):
		candidates = []string{"7d_haiku", "7d-haiku", "7d"}
	default:
		candidates = []string{"7d"}
	}

	var secondary *llm.RateLimitWindow
	for _, suffix := range candidates {
		if w := parseAnthropicWindow(hdr, suffix, 7*24*60, "Wk"); w != nil {
			secondary = w
			break
		}
	}
	if fiveHour == nil && secondary == nil {
		return nil
	}
	secLabel := ""
	if secondary != nil {
		secLabel = "Wk"
	}
	return &llm.RateLimits{
		Provider:       providerName,
		Model:          model,
		FiveHour:       fiveHour,
		Secondary:      secondary,
		SecondaryLabel: secLabel,
	}
}
