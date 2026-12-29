package codex

import (
	"context"
	"encoding/json"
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
	// PluginName ist der kanonische Plugin-Name für das gebündelte Codex-Plugin.
	PluginName = "s0lite/codex"
	// PresetName ist der Provider-Preset-Schlüssel in der Konfiguration.
	PresetName = "codex"
	// DefaultURL ist die Standard-Basis-URL der OpenAI Codex Responses API.
	DefaultURL = "https://chatgpt.com/backend-api/codex"
)

// preset liefert das vorkonfigurierte OpenAI-Codex-Provider-Preset.
func preset() llm.Provider {
	return llm.Provider{
		Name:   PresetName,
		Title:  "OpenAI Codex",
		URL:    DefaultURL,
		Key:    "",
		HasKey: true,
		API:    "codex",
		Reasoning: llm.ReasoningConfig{
			Field: "reasoning/effort",
		},
	}
}

// codexAdapter implementiert das OpenAI Codex Plugin (Preset, Device-Code-Login,
// Token-Refresh, Fetch-Header, Models und Responses-API).
type codexAdapter struct {
	AuthBaseURL string
	ClientID    string
	HTTPClient  *http.Client
	Now         func() time.Time
	Sleep       func(context.Context, time.Duration) error
	Config      *core.Config

	authMu     sync.Mutex
	cfgCache   auth.ConfigCache
	sessionID  string
	rateLimits llm.RateLimitCache
}

// newAdapter erzeugt einen neuen Codex-Provider-Adapter.
func newAdapter() *codexAdapter {
	return &codexAdapter{}
}

// Plugin liefert das gebündelte Plugin s0lite/codex für die PluginRegistry.
func Plugin() core.Plugin {
	return newAdapter().Plugin()
}

// Plugin liefert das gebündelte core.Plugin für diesen Adapter.
func (a *codexAdapter) Plugin() core.Plugin {
	return core.Plugin{
		Name: PluginName,
		Meta: core.PluginMeta{
			Title:       "OpenAI Codex",
			Description: "OpenAI Codex Responses API Provider & OAuth Device Login (s0lite/codex)",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After(core.HookCoreConfigLoad, 0, a.onConfigLoad)
			reg.Before(core.HookLLMFetch, 0, a.onLLMFetch)
			reg.Before(core.HookLLMAuthReady, 0, a.onLLMAuthReady)
			reg.Before(core.HookLLMModels, 0, a.onLLMModels)
			reg.Before(core.HookLLMAPI, 0, a.onLLMAPI)
			reg.Before(core.HookLLMRateLimits, 0, a.onRateLimits)
			reg.After(core.HookModelChooseProvider, 0, a.onChooseProvider)
		},
	}
}

func (a *codexAdapter) onConfigLoad(call *core.Call) error {
	return llm.MergePresetOnConfigLoad(call, a.cfgCache.Remember, preset())
}

func (a *codexAdapter) onLLMFetch(call *core.Call) error {
	if call == nil || len(call.Args) < 2 {
		return nil
	}
	req, ok := call.Args[0].(*http.Request)
	if !ok || req == nil {
		return nil
	}
	prov, ok := call.Args[1].(llm.Provider)
	if !ok || prov.EffectiveAPI() != "codex" {
		return nil
	}

	var client *llm.Client
	if len(call.Args) > 2 {
		client, _ = call.Args[2].(*llm.Client)
	}
	cfg := a.cfgCache.ResolveWithFallback(a.Config, client.EffectiveConfig())
	var httpClient *http.Client
	if client != nil {
		httpClient = client.HTTPClient
	}

	if a.isCodexAPIKeyMode(prov, cfg, req) {
		req.Header.Set("session-id", a.getSessionID())
		return nil
	}

	ctx := call.Context
	if ctx == nil {
		ctx = context.Background()
	}
	accessToken, err := a.ensureFreshToken(ctx, cfg, httpClient)
	if err != nil {
		return err
	}

	if accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+accessToken)
		if _, accountID := parseJWTClaims(accessToken); accountID != "" {
			req.Header.Set("ChatGPT-Account-ID", accountID)
		}
	}
	req.Header.Set("session-id", a.getSessionID())
	return nil
}

func (a *codexAdapter) onLLMAuthReady(call *core.Call) error {
	return llm.HandleAuthReadyHook(
		call,
		func(prov llm.Provider) bool { return prov.EffectiveAPI() == "codex" },
		func(prov llm.Provider, client *llm.Client) llm.AuthReadiness {
			return a.checkAuthReady(prov, a.cfgCache.ResolveWithFallback(a.Config, client.EffectiveConfig()))
		},
	)
}

func (a *codexAdapter) onLLMModels(call *core.Call) error {
	return llm.HandleModelsHook(
		call,
		func(prov llm.Provider) bool { return prov.EffectiveAPI() == "codex" },
		a.Models,
	)
}

func (a *codexAdapter) onLLMAPI(call *core.Call) error {
	return llm.HandleAPIHook(call, "codex", a.Complete)
}

// Models ruft GET /models?client_version=<Version> ab und extrahiert die Modell-Slugs.
func (a *codexAdapter) Models(ctx context.Context, client *llm.Client, provider llm.Provider) ([]string, error) {
	if client == nil {
		client = llm.DefaultClient
	}
	endpoint := "models?client_version=" + url.QueryEscape(core.Version)
	resp, err := client.Fetch(ctx, provider, http.MethodGet, endpoint, nil, nil)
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
			Slug string `json:"slug"`
			ID   string `json:"id"`
		} `json:"models"`
		Data []struct {
			Slug string `json:"slug"`
			ID   string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("Codex-Modellantwort parsen: %w", err)
	}

	seen := make(map[string]struct{})
	var ids []string
	collect := func(items []struct {
		Slug string `json:"slug"`
		ID   string `json:"id"`
	}) {
		for _, item := range items {
			slug := strings.TrimSpace(item.Slug)
			if slug == "" {
				slug = strings.TrimSpace(item.ID)
			}
			if slug == "" {
				continue
			}
			if _, exists := seen[slug]; exists {
				continue
			}
			seen[slug] = struct{}{}
			ids = append(ids, slug)
		}
	}
	collect(parsed.Models)
	if len(ids) == 0 {
		collect(parsed.Data)
	}
	slices.Sort(ids)
	return ids, nil
}

func ensureStringInclude(existing any, target string) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(s string) {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" || seen[trimmed] {
			return
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	switch v := existing.(type) {
	case []string:
		for _, item := range v {
			add(item)
		}
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				add(s)
			}
		}
	}
	add(target)
	return out
}

func buildCodexPayload(req llm.Request) map[string]any {
	payload := make(map[string]any)
	for k, v := range req.Body {
		payload[k] = llm.CloneAnyValue(v)
	}
	if req.Model != "" {
		payload["model"] = req.Model
	}
	payload["store"] = false
	payload["stream"] = true
	payload["include"] = ensureStringInclude(payload["include"], "reasoning.encrypted_content")

	reasoningMap := map[string]any{}
	if existing, ok := payload["reasoning"].(map[string]any); ok && existing != nil {
		reasoningMap = existing
	}
	if _, hasSummary := reasoningMap["summary"]; !hasSummary {
		reasoningMap["summary"] = "auto"
	}
	payload["reasoning"] = reasoningMap

	if _, hasInstr := payload["instructions"]; !hasInstr {
		payload["instructions"] = ""
	}

	payload["input"] = buildCodexInputItems(req.Messages)
	if len(req.Tools) > 0 {
		payload["tools"] = buildCodexToolDefs(req.Tools)
	} else {
		delete(payload, "tools")
	}
	return payload
}

type codexMessageItem struct {
	Role    string             `json:"role"`
	Content []codexContentPart `json:"content"`
}

type codexContentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

type codexFuncCallItem struct {
	Type      string `json:"type"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type codexFuncOutputItem struct {
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	Output string `json:"output"`
}

type codexToolDef struct {
	Type        string `json:"type"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters"`
}

func buildCodexInputItems(messages []llm.Message) []any {
	var sysTexts []string
	inputItems := make([]any, 0, len(messages))
	for _, msg := range messages {
		switch msg.Role {
		case llm.RoleSystem, llm.RoleDeveloper:
			if txt := msg.Text(); strings.TrimSpace(txt) != "" {
				sysTexts = append(sysTexts, txt)
			}
		case llm.RoleUser:
			if content := buildCodexUserContent(msg.Parts()); len(content) > 0 {
				inputItems = append(inputItems, codexMessageItem{Role: "user", Content: content})
			}
		case llm.RoleAssistant:
			inputItems = appendCodexAssistantItems(inputItems, msg)
		case llm.RoleTool:
			inputItems = append(inputItems, codexFuncOutputItem{
				Type:   "function_call_output",
				CallID: msg.ToolCallID,
				Output: msg.Text(),
			})
		}
	}
	if len(sysTexts) > 0 {
		devItem := codexMessageItem{
			Role:    "developer",
			Content: []codexContentPart{{Type: "input_text", Text: strings.Join(sysTexts, "\n\n")}},
		}
		inputItems = append([]any{devItem}, inputItems...)
	}
	return inputItems
}

func buildCodexUserContent(parts []llm.ContentPart) []codexContentPart {
	var content []codexContentPart
	for _, p := range parts {
		if p.Type == llm.ContentTypeImageURL || p.ImageURL != nil {
			if p.ImageURL == nil || strings.TrimSpace(p.ImageURL.URL) == "" {
				continue
			}
			content = append(content, codexContentPart{
				Type:     "input_image",
				ImageURL: p.ImageURL.URL,
				Detail:   p.ImageURL.Detail,
			})
			continue
		}
		if p.Text != "" {
			content = append(content, codexContentPart{Type: "input_text", Text: p.Text})
		}
	}
	return content
}

func appendCodexAssistantItems(inputItems []any, msg llm.Message) []any {
	if msg.Extras != nil {
		if saved := llm.ExtractSavedItems(msg.Extras["codex.reasoning"]); len(saved) > 0 {
			inputItems = append(inputItems, saved...)
		}
	}
	if txt := msg.Text(); txt != "" {
		inputItems = append(inputItems, codexMessageItem{
			Role:    "assistant",
			Content: []codexContentPart{{Type: "output_text", Text: txt}},
		})
	}
	for _, tc := range msg.ToolCalls {
		callID := tc.ID
		if callID == "" {
			callID = llm.GenerateToolCallID()
		}
		args := tc.Function.Arguments
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		inputItems = append(inputItems, codexFuncCallItem{
			Type:      "function_call",
			CallID:    callID,
			Name:      tc.Function.Name,
			Arguments: args,
		})
	}
	return inputItems
}

func buildCodexToolDefs(tools []llm.ToolDef) []codexToolDef {
	toolsOut := make([]codexToolDef, 0, len(tools))
	for _, td := range tools {
		var params any = struct {
			Type       string   `json:"type"`
			Properties struct{} `json:"properties"`
		}{Type: "object"}
		if td.Function.Parameters != nil {
			params = llm.CloneAnyValue(td.Function.Parameters)
		}
		toolsOut = append(toolsOut, codexToolDef{
			Type:        "function",
			Name:        td.Function.Name,
			Description: td.Function.Description,
			Parameters:  params,
		})
	}
	return toolsOut
}

func (a *codexAdapter) onRateLimits(call *core.Call) error {
	if a == nil {
		return nil
	}
	return a.rateLimits.HandleHook(call, "codex", PresetName)
}
