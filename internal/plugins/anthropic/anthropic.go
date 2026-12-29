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

// preset liefert das vorkonfigurierte Anthropic-Provider-Preset.
func preset() llm.Provider {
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

// anthropicAdapter implementiert die Anthropic Messages API sowie Preset-, OAuth-, Auth- und Models-Hooks.
type anthropicAdapter struct {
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
	cfgCache       auth.ConfigCache
	loginTimeout   time.Duration
	rateLimits     llm.RateLimitCache
}

// newAdapter erzeugt einen neuen Anthropic-Provider-Adapter mit leerem max_tokens-Cache.
func newAdapter() *anthropicAdapter {
	return &anthropicAdapter{
		maxTokensCache: make(map[string]int),
	}
}

// Plugin liefert das gebündelte Plugin s0lite/anthropic für die PluginRegistry.
func Plugin() core.Plugin {
	return newAdapter().Plugin()
}

// Plugin liefert das gebündelte core.Plugin für diesen Adapter.
func (a *anthropicAdapter) Plugin() core.Plugin {
	return core.Plugin{
		Name: PluginName,
		Meta: core.PluginMeta{
			Title:       "Anthropic",
			Description: "Anthropic Messages API Provider & OAuth Subscription Login (s0lite/anthropic)",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After(core.HookCoreConfigLoad, 0, a.onConfigLoad)
			reg.Before(core.HookLLMAuth, 0, a.onLLMAuth)
			reg.Before(core.HookLLMAuthReady, 0, a.onLLMAuthReady)
			reg.Before(core.HookLLMModels, 0, a.onLLMModels)
			reg.Before(core.HookLLMAPI, 0, a.onLLMAPI)
			reg.Before(core.HookLLMRateLimits, 0, a.onRateLimits)
			reg.Wrap(core.HookModelChooseProvider, 0, a.wrapChooseProvider)
			reg.Wrap(core.HookInputRun, -100, a.wrapInputRun)
		},
	}
}

func (a *anthropicAdapter) onConfigLoad(call *core.Call) error {
	return llm.MergePresetOnConfigLoad(call, a.cfgCache.Remember, preset())
}

func (a *anthropicAdapter) onLLMAuth(call *core.Call) error {
	return llm.HandleAuthHook(
		call,
		func(prov llm.Provider, _ *http.Request) bool { return prov.EffectiveAPI() == "anthropic" },
		func(ctx context.Context, req *http.Request, prov llm.Provider, resolvedKey string) error {
			cfg := a.config()
			toks := auth.ReadEnvTokens(cfg, tokenSpec)
			if auth.IsSubscriptionAuthActive(auth.EffectiveAuthMode(prov.Name, prov.Extras, cfg), resolvedKey, req, toks, isAnthropicAPIURL, "x-api-key", "Authorization") {
				if err := auth.ValidateOAuthTargetURL(req.URL, isAnthropicAPIURL, "Anthropic", "*.anthropic.com"); err != nil {
					return err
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
			} else if resolvedKey != "" && req.Header.Get("x-api-key") == "" {
				req.Header.Set("x-api-key", resolvedKey)
			}
			if req.Header.Get("anthropic-version") == "" {
				req.Header.Set("anthropic-version", DefaultVersion)
			}
			return nil
		},
	)
}

func (a *anthropicAdapter) onLLMAuthReady(call *core.Call) error {
	return llm.HandleAuthReadyHook(
		call,
		func(prov llm.Provider) bool { return prov.EffectiveAPI() == "anthropic" },
		func(prov llm.Provider, client *llm.Client) llm.AuthReadiness {
			return a.checkAuthReady(prov, a.cfgCache.ResolveWithFallback(a.Config, client.EffectiveConfig()))
		},
	)
}

func (a *anthropicAdapter) onLLMModels(call *core.Call) error {
	return llm.HandleModelsHook(
		call,
		func(prov llm.Provider) bool { return prov.EffectiveAPI() == "anthropic" },
		a.Models,
	)
}

func (a *anthropicAdapter) onLLMAPI(call *core.Call) error {
	return llm.HandleAPIHook(call, "anthropic", a.Complete)
}

// Models ruft GET /models?limit=1000 ab und liefert sortierte Modell-IDs.
func (a *anthropicAdapter) Models(ctx context.Context, client *llm.Client, provider llm.Provider) ([]string, error) {
	if client == nil {
		client = llm.DefaultClient
	}
	resp, err := client.Fetch(ctx, provider, http.MethodGet, "models?limit=1000", nil, nil)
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

func (a *anthropicAdapter) resolveMaxTokens(ctx context.Context, client *llm.Client, req llm.Request) int {
	if req.Body != nil {
		if n := core.PositiveIntFromAny(req.Body["max_tokens"]); n > 0 {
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
	defer func() { _ = resp.Body.Close() }()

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

type anthropicImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
}

type anthropicTextOrImageBlock struct {
	Type   string                `json:"type"`
	Text   string                `json:"text,omitempty"`
	Source *anthropicImageSource `json:"source,omitempty"`
}

type anthropicToolUseBlock struct {
	Type  string `json:"type"`
	ID    string `json:"id"`
	Name  string `json:"name"`
	Input any    `json:"input"`
}

type anthropicToolResultBlock struct {
	Type      string `json:"type"`
	ToolUseID string `json:"tool_use_id"`
	Content   any    `json:"content"`
}

type anthropicCacheControl struct {
	Type string `json:"type"`
}

type anthropicToolDef struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	InputSchema any    `json:"input_schema"`
}

func convertPartsToAnthropicBlocks(parts []llm.ContentPart) []any {
	blocks := make([]any, 0, len(parts))
	for _, p := range parts {
		if p.Type == llm.ContentTypeImageURL || p.ImageURL != nil {
			if p.ImageURL == nil {
				continue
			}
			imgURL := strings.TrimSpace(p.ImageURL.URL)
			if imgURL == "" {
				continue
			}
			if mime, data, ok := llm.ParseBase64DataURI(imgURL); ok {
				blocks = append(blocks, anthropicTextOrImageBlock{
					Type:   "image",
					Source: &anthropicImageSource{Type: "base64", MediaType: mime, Data: data},
				})
			} else {
				blocks = append(blocks, anthropicTextOrImageBlock{
					Type:   "image",
					Source: &anthropicImageSource{Type: "url", URL: imgURL},
				})
			}
			continue
		}
		if p.Text != "" {
			blocks = append(blocks, anthropicTextOrImageBlock{Type: "text", Text: p.Text})
		}
	}
	return blocks
}

type anthropicTurn struct {
	Role    string `json:"role"`
	Content []any  `json:"content"`
}

func appendTurnBlocks(turns []anthropicTurn, role string, blocks []any) []anthropicTurn {
	if len(blocks) == 0 {
		return turns
	}
	if n := len(turns); n > 0 && turns[n-1].Role == role {
		turns[n-1].Content = append(turns[n-1].Content, blocks...)
		return turns
	}
	return append(turns, anthropicTurn{
		Role:    role,
		Content: append([]any(nil), blocks...),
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
		payload["cache_control"] = anthropicCacheControl{Type: "ephemeral"}
	}

	var sysParts []string
	turns := make([]anthropicTurn, 0, len(req.Messages))
	usedSavedBlocks := false

	for _, msg := range req.Messages {
		switch msg.Role {
		case llm.RoleSystem, llm.RoleDeveloper:
			if txt := msg.Text(); strings.TrimSpace(txt) != "" {
				sysParts = append(sysParts, txt)
			}
		case llm.RoleUser:
			blocks := convertPartsToAnthropicBlocks(msg.Parts())
			turns = appendTurnBlocks(turns, "user", blocks)
		case llm.RoleTool:
			parts := msg.Parts()
			hasImage := false
			for _, p := range parts {
				if p.Type == llm.ContentTypeImageURL || p.ImageURL != nil {
					hasImage = true
					break
				}
			}
			var contentVal any = msg.Text()
			if hasImage {
				contentVal = convertPartsToAnthropicBlocks(parts)
			}
			block := anthropicToolResultBlock{
				Type:      "tool_result",
				ToolUseID: msg.ToolCallID,
				Content:   contentVal,
			}
			turns = appendTurnBlocks(turns, "user", []any{block})
		case llm.RoleAssistant:
			if useSavedBlocks && msg.Extras != nil {
				if saved := llm.ExtractSavedItems(msg.Extras["anthropic.content"]); len(saved) > 0 {
					usedSavedBlocks = true
					turns = appendTurnBlocks(turns, "assistant", saved)
					continue
				}
			}
			var blocks []any
			if txt := msg.Text(); txt != "" {
				blocks = append(blocks, anthropicTextOrImageBlock{Type: "text", Text: txt})
			}
			for _, tc := range msg.ToolCalls {
				id := tc.ID
				if id == "" {
					id = llm.GenerateToolCallID()
				}
				blocks = append(blocks, anthropicToolUseBlock{
					Type:  "tool_use",
					ID:    id,
					Name:  tc.Function.Name,
					Input: llm.ParseJSONObjectArgs(tc.Function.Arguments),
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
		payload["tools"] = buildAnthropicToolDefs(req.Tools)
	} else {
		delete(payload, "tools")
	}

	return payload, usedSavedBlocks
}

func buildAnthropicToolDefs(tools []llm.ToolDef) []anthropicToolDef {
	toolsOut := make([]anthropicToolDef, 0, len(tools))
	for _, td := range tools {
		var schema any = struct {
			Type       string   `json:"type"`
			Properties struct{} `json:"properties"`
		}{Type: "object"}
		if td.Function.Parameters != nil {
			schema = llm.CloneAnyValue(td.Function.Parameters)
		}
		toolsOut = append(toolsOut, anthropicToolDef{
			Name:        td.Function.Name,
			Description: td.Function.Description,
			InputSchema: schema,
		})
	}
	return toolsOut
}

func (a *anthropicAdapter) onRateLimits(call *core.Call) error {
	if a == nil {
		return nil
	}
	return a.rateLimits.HandleHook(call, "anthropic", PresetName)
}
