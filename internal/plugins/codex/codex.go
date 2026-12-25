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

// Preset liefert das vorkonfigurierte OpenAI-Codex-Provider-Preset.
func Preset() llm.Provider {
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

// Adapter implementiert das OpenAI Codex Plugin (Preset, Device-Code-Login,
// Token-Refresh, Fetch-Header, Models und Responses-API).
type Adapter struct {
	AuthBaseURL string
	ClientID    string
	HTTPClient  *http.Client
	Now         func() time.Time
	Sleep       func(context.Context, time.Duration) error
	Config      *core.Config

	authMu       sync.Mutex
	cfgMu        sync.RWMutex
	observedCfg  *core.Config
	sessionID    string
	rateLimitsMu sync.RWMutex
	rateLimits   map[string]*llm.RateLimits
}

// NewAdapter erzeugt einen neuen Codex-Provider-Adapter.
func NewAdapter() *Adapter {
	return &Adapter{}
}

// Plugin liefert das gebündelte Plugin s0lite/codex für die PluginRegistry.
func Plugin() core.Plugin {
	return NewAdapter().Plugin()
}

// Plugin liefert das gebündelte core.Plugin für diesen Adapter.
func (a *Adapter) Plugin() core.Plugin {
	return core.Plugin{
		Name: PluginName,
		Meta: core.PluginMeta{
			Title:       "OpenAI Codex",
			Description: "OpenAI Codex Responses API Provider & OAuth Device Login (s0lite/codex)",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After("core.config.load", 0, a.onConfigLoad)
			reg.Before("llm.fetch", 0, a.onLLMFetch)
			reg.Before("llm.auth_ready", 0, a.onLLMAuthReady)
			reg.Before("llm.models", 0, a.onLLMModels)
			reg.Before("llm.api", 0, a.onLLMAPI)
			reg.Before("llm.rate_limits", 0, a.onRateLimits)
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
	call.Result = llm.MergeProviderPreset(m, Preset())
	return nil
}

func (a *Adapter) onLLMFetch(call *core.Call) error {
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
	cfg := a.resolveEffectiveConfig(client)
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
		if _, accountID := ParseJWTClaims(accessToken); accountID != "" {
			req.Header.Set("ChatGPT-Account-ID", accountID)
		}
	}
	req.Header.Set("session-id", a.getSessionID())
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
	if !ok || prov.EffectiveAPI() != "codex" {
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
	if !ok || prov.EffectiveAPI() != "codex" {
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
	if strings.TrimSpace(apiName) != "codex" {
		return nil
	}
	call.SetResult(llm.APIFunc(a.Complete))
	return nil
}

// Models ruft GET /models?client_version=<Version> ab und extrahiert die Modell-Slugs.
func (a *Adapter) Models(ctx context.Context, client *llm.Client, provider llm.Provider) ([]string, error) {
	if client == nil {
		client = llm.DefaultClient
	}
	endpoint := "models?client_version=" + url.QueryEscape(core.Version)
	resp, err := client.Fetch(ctx, provider, http.MethodGet, endpoint, nil, nil)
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

func extractSavedReasoningItems(raw any) []map[string]any {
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

	var sysTexts []string
	inputItems := make([]map[string]any, 0, len(req.Messages))

	for _, msg := range req.Messages {
		switch msg.Role {
		case "system", "developer":
			if txt := msg.Text(); strings.TrimSpace(txt) != "" {
				sysTexts = append(sysTexts, txt)
			}

		case "user":
			var content []map[string]any
			for _, p := range msg.Parts() {
				if p.Type == "image_url" || p.ImageURL != nil {
					if p.ImageURL == nil || strings.TrimSpace(p.ImageURL.URL) == "" {
						continue
					}
					img := map[string]any{
						"type":      "input_image",
						"image_url": p.ImageURL.URL,
					}
					if p.ImageURL.Detail != "" {
						img["detail"] = p.ImageURL.Detail
					}
					content = append(content, img)
					continue
				}
				if p.Text != "" {
					content = append(content, map[string]any{
						"type": "input_text",
						"text": p.Text,
					})
				}
			}
			if len(content) > 0 {
				inputItems = append(inputItems, map[string]any{
					"role":    "user",
					"content": content,
				})
			}

		case "assistant":
			if msg.Extras != nil {
				if saved := extractSavedReasoningItems(msg.Extras["codex.reasoning"]); len(saved) > 0 {
					inputItems = append(inputItems, saved...)
				}
			}
			if txt := msg.Text(); txt != "" {
				inputItems = append(inputItems, map[string]any{
					"role": "assistant",
					"content": []map[string]any{
						{
							"type": "output_text",
							"text": txt,
						},
					},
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
				inputItems = append(inputItems, map[string]any{
					"type":      "function_call",
					"call_id":   callID,
					"name":      tc.Function.Name,
					"arguments": args,
				})
			}

		case "tool":
			inputItems = append(inputItems, map[string]any{
				"type":    "function_call_output",
				"call_id": msg.ToolCallID,
				"output":  msg.Text(),
			})
		}
	}

	if len(sysTexts) > 0 {
		devItem := map[string]any{
			"role": "developer",
			"content": []map[string]any{
				{
					"type": "input_text",
					"text": strings.Join(sysTexts, "\n\n"),
				},
			},
		}
		inputItems = append([]map[string]any{devItem}, inputItems...)
	}
	payload["input"] = inputItems

	if len(req.Tools) > 0 {
		toolsOut := make([]map[string]any, 0, len(req.Tools))
		for _, td := range req.Tools {
			params := map[string]any{"type": "object", "properties": map[string]any{}}
			if td.Function.Parameters != nil {
				params = llm.CloneAnyValue(td.Function.Parameters).(map[string]any)
			}
			toolObj := map[string]any{
				"type":       "function",
				"name":       td.Function.Name,
				"parameters": params,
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

	return payload
}

func (a *Adapter) onRateLimits(call *core.Call) error {
	if a == nil || call == nil || len(call.Args) == 0 {
		return nil
	}
	var provName string
	switch v := call.Args[0].(type) {
	case llm.Provider:
		if v.EffectiveAPI() != "codex" && !strings.EqualFold(strings.TrimSpace(v.Name), PresetName) {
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
