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

	"github.com/Sternrassler/s0lite/internal/auth"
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
	rateLimitsMu   sync.RWMutex
	rateLimits     map[string]*llm.RateLimits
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
			reg.Before("llm.rate_limits", 0, a.onRateLimits)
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
	toks := auth.ReadEnvTokens(cfg, tokenSpec)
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

func (a *Adapter) onRateLimits(call *core.Call) error {
	if a == nil || call == nil || len(call.Args) == 0 {
		return nil
	}
	var provName string
	switch v := call.Args[0].(type) {
	case llm.Provider:
		if v.EffectiveAPI() != "anthropic" && !strings.EqualFold(strings.TrimSpace(v.Name), PresetName) {
			return nil
		}
		provName = v.Name
	case string:
		if !strings.EqualFold(strings.TrimSpace(v), PresetName) {
			return nil
		}
		provName = v
	default:
		return nil
	}
	model := ""
	if len(call.Args) > 1 {
		model, _ = call.Args[1].(string)
	}
	if cached := a.cachedRateLimits(provName, model); cached != nil {
		if len(call.Args) > 2 {
			if handled, ok := call.Args[2].(*bool); ok && handled != nil {
				*handled = true
			}
		}
		call.SetResult(cached)
	}
	return nil
}
