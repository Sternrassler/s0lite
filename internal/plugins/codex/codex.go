package codex

import (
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

	authMu      sync.Mutex
	cfgMu       sync.RWMutex
	observedCfg *core.Config
	sessionID   string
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

type codexPendingCall struct {
	id     string
	callID string
	name   string
	args   strings.Builder
	done   bool
}

func extractReasoningSummaryText(item map[string]any) string {
	summaryRaw, ok := item["summary"].([]any)
	if !ok {
		return ""
	}
	var b strings.Builder
	for _, entry := range summaryRaw {
		m, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if txt, ok := m["text"].(string); ok {
			b.WriteString(txt)
		}
	}
	return b.String()
}

func extractMessageOutputText(item map[string]any) string {
	contentRaw, ok := item["content"].([]any)
	if !ok {
		return ""
	}
	var b strings.Builder
	for _, entry := range contentRaw {
		m, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := m["type"].(string)
		if typ == "output_text" || typ == "text" {
			if txt, ok := m["text"].(string); ok {
				b.WriteString(txt)
			}
		}
	}
	return b.String()
}

// Complete führt eine Anfrage gegen die OpenAI Codex Responses API (POST /responses, SSE) aus.
func (a *Adapter) Complete(ctx context.Context, client *llm.Client, req llm.Request) (llm.Response, error) {
	if client == nil {
		client = llm.DefaultClient
	}
	if ctx == nil {
		ctx = context.Background()
	}

	payload := buildCodexPayload(req)
	resp, err := client.Fetch(ctx, req.Provider, http.MethodPost, "responses", payload, req.Headers)
	if err != nil {
		return llm.Response{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return llm.Response{}, llm.ReadHTTPError(resp)
	}

	var (
		model               = req.Model
		contentBuf          strings.Builder
		reasoningBuf        strings.Builder
		codexReasoningItems []map[string]any
		pendingByID         = make(map[string]*codexPendingCall)
		pendingOrder        []*codexPendingCall
		toolCalls           []llm.ToolCall
		usage               llm.Usage
		receivedToken       bool
		sawCompleted        bool
		blockedErr          error
		bufferedBytes       int
		headerLimits        = parseCodexRateLimitHeaders(resp.Header, req.Provider.Name, req.Model)
		eventLimits         *llm.RateLimits
	)

	addBuffered := func(n int) error {
		bufferedBytes += n
		return llm.CheckBufferLimit(bufferedBytes)
	}

	getOrCreateCall := func(itemID string) *codexPendingCall {
		if itemID != "" {
			if pc, ok := pendingByID[itemID]; ok {
				return pc
			}
		} else if len(pendingOrder) > 0 {
			return pendingOrder[len(pendingOrder)-1]
		}
		pc := &codexPendingCall{id: itemID}
		if itemID != "" {
			pendingByID[itemID] = pc
		}
		pendingOrder = append(pendingOrder, pc)
		return pc
	}

	processEvent := func(eventName, rawData string) error {
		trimmed := strings.TrimSpace(rawData)
		if trimmed == "" || trimmed == "[DONE]" {
			return nil
		}

		var envelope struct {
			Type        string               `json:"type"`
			Delta       string               `json:"delta"`
			ItemID      string               `json:"item_id"`
			OutputIndex int                  `json:"output_index"`
			Item        map[string]any       `json:"item"`
			Error       *llm.SSEErrorPayload `json:"error"`
			Message     string               `json:"message"`
			Code        any                  `json:"code"`
			Response    *struct {
				Model             string `json:"model"`
				IncompleteDetails *struct {
					Reason string `json:"reason"`
				} `json:"incomplete_details"`
				Error *llm.SSEErrorPayload `json:"error"`
				Usage *struct {
					InputTokens        int `json:"input_tokens"`
					OutputTokens       int `json:"output_tokens"`
					TotalTokens        int `json:"total_tokens"`
					InputTokensDetails *struct {
						CachedTokens int `json:"cached_tokens"`
					} `json:"input_tokens_details"`
				} `json:"usage"`
			} `json:"response"`
		}
		if err := json.Unmarshal([]byte(trimmed), &envelope); err != nil {
			return fmt.Errorf("ungültiges Codex-SSE-Event: %w", err)
		}

		evType := strings.TrimSpace(envelope.Type)
		if evType == "" {
			evType = strings.TrimSpace(eventName)
		}

		switch evType {
		case "error":
			errPayload := envelope.Error
			if errPayload == nil {
				errPayload = &llm.SSEErrorPayload{
					Message: envelope.Message,
					Code:    envelope.Code,
				}
			}
			httpErr := llm.SSEErrorToHTTPError(errPayload)
			if receivedToken {
				return fmt.Errorf("%w: %w", llm.ErrStreamLost, httpErr)
			}
			return httpErr

		case "response.failed":
			errPayload := &llm.SSEErrorPayload{
				Type:    "server_error",
				Message: "Codex-Antwort fehlgeschlagen",
			}
			if envelope.Response != nil && envelope.Response.Error != nil {
				errPayload = envelope.Response.Error
			} else if envelope.Error != nil {
				errPayload = envelope.Error
			}
			httpErr := llm.SSEErrorToHTTPError(errPayload)
			if receivedToken {
				return fmt.Errorf("%w: %w", llm.ErrStreamLost, httpErr)
			}
			return httpErr

		case "response.output_text.delta":
			if envelope.Delta != "" {
				if err := addBuffered(len(envelope.Delta)); err != nil {
					return err
				}
				receivedToken = true
				contentBuf.WriteString(envelope.Delta)
				if req.OnText != nil {
					req.OnText(envelope.Delta)
				}
			}

		case "response.reasoning_summary_text.delta":
			if envelope.Delta != "" {
				if err := addBuffered(len(envelope.Delta)); err != nil {
					return err
				}
				receivedToken = true
				reasoningBuf.WriteString(envelope.Delta)
				if req.OnThink != nil {
					req.OnThink(envelope.Delta)
				}
			}

		case "response.output_item.added":
			if envelope.Item == nil {
				return nil
			}
			itemType, _ := envelope.Item["type"].(string)
			if itemType == "function_call" {
				itemID, _ := envelope.Item["id"].(string)
				callID, _ := envelope.Item["call_id"].(string)
				name, _ := envelope.Item["name"].(string)
				args, _ := envelope.Item["arguments"].(string)
				pc := getOrCreateCall(itemID)
				if callID != "" {
					pc.callID = callID
				}
				if name != "" {
					pc.name = name
				}
				if args != "" && pc.args.Len() == 0 {
					if err := addBuffered(len(args)); err != nil {
						return err
					}
					pc.args.WriteString(args)
				}
				receivedToken = true
				client.Calling(ctx, pc.name)
			}

		case "response.function_call_arguments.delta":
			pc := getOrCreateCall(envelope.ItemID)
			if envelope.Delta != "" {
				if err := addBuffered(len(envelope.Delta)); err != nil {
					return err
				}
				pc.args.WriteString(envelope.Delta)
			}
			receivedToken = true
			client.Calling(ctx, pc.name)

		case "response.output_item.done":
			if envelope.Item == nil {
				return nil
			}
			itemType, _ := envelope.Item["type"].(string)
			switch itemType {
			case "reasoning":
				clonedItem := llm.CloneAnyValue(envelope.Item).(map[string]any)
				codexReasoningItems = append(codexReasoningItems, clonedItem)
				if reasoningBuf.Len() == 0 {
					if summary := extractReasoningSummaryText(clonedItem); summary != "" {
						if err := addBuffered(len(summary)); err != nil {
							return err
						}
						receivedToken = true
						reasoningBuf.WriteString(summary)
						if req.OnThink != nil {
							req.OnThink(summary)
						}
					}
				}

			case "function_call":
				itemID, _ := envelope.Item["id"].(string)
				pc := getOrCreateCall(itemID)
				pc.done = true
				callID, _ := envelope.Item["call_id"].(string)
				if callID == "" {
					callID = pc.callID
				}
				if callID == "" {
					callID = itemID
				}
				if callID == "" {
					callID = llm.GenerateToolCallID()
				}
				name, _ := envelope.Item["name"].(string)
				if name == "" {
					name = pc.name
				}
				args, _ := envelope.Item["arguments"].(string)
				if strings.TrimSpace(args) == "" {
					args = pc.args.String()
				}
				if strings.TrimSpace(args) == "" {
					args = "{}"
				}
				receivedToken = true
				toolCalls = append(toolCalls, llm.ToolCall{
					ID:   callID,
					Type: "function",
					Function: llm.ToolCallFunction{
						Name:      name,
						Arguments: args,
					},
				})

			case "message":
				if contentBuf.Len() == 0 {
					if txt := extractMessageOutputText(envelope.Item); txt != "" {
						if err := addBuffered(len(txt)); err != nil {
							return err
						}
						receivedToken = true
						contentBuf.WriteString(txt)
						if req.OnText != nil {
							req.OnText(txt)
						}
					}
				}
			}

		case "response.completed", "response.done":
			sawCompleted = true
			if envelope.Response != nil {
				if envelope.Response.Model != "" {
					model = envelope.Response.Model
				}
				if u := envelope.Response.Usage; u != nil {
					usage.PromptTokens = u.InputTokens
					usage.CompletionTokens = u.OutputTokens
					usage.TotalTokens = u.TotalTokens
					if usage.TotalTokens == 0 && (u.InputTokens > 0 || u.OutputTokens > 0) {
						usage.TotalTokens = u.InputTokens + u.OutputTokens
					}
					if u.InputTokensDetails != nil {
						usage.CachedTokens = u.InputTokensDetails.CachedTokens
					}
				}
			}

		case "codex.rate_limits":
			if headerLimits == nil {
				if parsed := parseCodexRateLimitsEvent(trimmed, req.Provider.Name, model); parsed != nil {
					eventLimits = parsed
				}
			}

		case "response.incomplete":
			reason := ""
			if envelope.Response != nil && envelope.Response.IncompleteDetails != nil {
				reason = strings.TrimSpace(envelope.Response.IncompleteDetails.Reason)
			}
			if strings.EqualFold(reason, "content_filter") {
				blockedErr = errors.New("Codex-Antwort durch content_filter blockiert")
				return llm.ErrStopSSE
			}
			sawCompleted = true
		}

		return nil
	}

	if err := llm.StreamSSE(ctx, resp.Body, processEvent); err != nil {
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

	if blockedErr != nil {
		return llm.Response{}, blockedErr
	}
	if !receivedToken && !sawCompleted {
		return llm.Response{}, fmt.Errorf("%w: leerer Codex-SSE-Stream ohne Antwort", llm.ErrUnavailable)
	}
	if !sawCompleted {
		return llm.Response{}, fmt.Errorf("%w: Codex-Stream vor response.completed unterbrochen", llm.ErrStreamLost)
	}

	for _, pc := range pendingOrder {
		if pc.done {
			continue
		}
		callID := pc.callID
		if callID == "" {
			callID = pc.id
		}
		if callID == "" {
			callID = llm.GenerateToolCallID()
		}
		args := pc.args.String()
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		toolCalls = append(toolCalls, llm.ToolCall{
			ID:   callID,
			Type: "function",
			Function: llm.ToolCallFunction{
				Name:      pc.name,
				Arguments: args,
			},
		})
	}

	msg := llm.Message{
		Role:      "assistant",
		Content:   contentBuf.String(),
		ToolCalls: toolCalls,
	}
	extras := make(map[string]any)
	if len(codexReasoningItems) > 0 {
		extras["codex.reasoning"] = codexReasoningItems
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

	rateLimits := headerLimits
	evidenceSource := "codex-headers"
	if rateLimits == nil {
		rateLimits = eventLimits
		evidenceSource = "codex-event"
	}
	if rateLimits != nil {
		if model != "" {
			rateLimits.Model = model
		}
		endpointURL := strings.TrimRight(strings.TrimSpace(req.Provider.URL), "/") + "/responses"
		if resp.Request != nil && resp.Request.URL != nil {
			endpointURL = resp.Request.URL.String()
		}
		authHash := a.checkAuthReady(req.Provider, a.resolveEffectiveConfig(client)).AuthContextHash
		observedAt := a.now()
		if (a == nil || a.Now == nil) && client != nil && client.Now != nil {
			observedAt = client.Now()
		}
		rateLimits.PopulateEvidence(
			observedAt,
			llm.DefaultRateLimitMaxAgeSeconds,
			evidenceSource,
			endpointURL,
			authHash,
			rateLimits.Model,
		)
	}

	return llm.Response{
		Message:    msg,
		Usage:      usage,
		Model:      model,
		Provider:   req.Provider.Name,
		RateLimits: rateLimits,
	}, nil
}

type codexRawWindow struct {
	usedPercent   *float64
	windowMinutes int
	resetAt       int64
}

type codexRawFamily struct {
	name      string
	limitName string
	primary   codexRawWindow
	secondary codexRawWindow
}

func (f *codexRawFamily) hasData() bool {
	return f != nil && (f.primary.usedPercent != nil || f.secondary.usedPercent != nil)
}

func buildCodexRateLimits(providerName, model string, primary, secondary codexRawWindow) *llm.RateLimits {
	if primary.usedPercent == nil && secondary.usedPercent == nil {
		return nil
	}
	var fiveHour, sec *llm.RateLimitWindow
	assign := func(w codexRawWindow, isPrimary bool) {
		if w.usedPercent == nil {
			return
		}
		pct := *w.usedPercent
		if pct < 0 {
			pct = 0
		}
		switch {
		case w.windowMinutes > 0 && w.windowMinutes <= 360:
			if fiveHour == nil {
				fiveHour = &llm.RateLimitWindow{
					UsedPercent:   pct,
					WindowMinutes: w.windowMinutes,
					ResetAt:       w.resetAt,
					Label:         "5h",
				}
			}
		case w.windowMinutes >= 1440:
			if sec == nil {
				sec = &llm.RateLimitWindow{
					UsedPercent:   pct,
					WindowMinutes: w.windowMinutes,
					ResetAt:       w.resetAt,
					Label:         "Wk",
				}
			}
		default:
			if isPrimary && fiveHour == nil {
				fiveHour = &llm.RateLimitWindow{
					UsedPercent:   pct,
					WindowMinutes: w.windowMinutes,
					ResetAt:       w.resetAt,
					Label:         "5h",
				}
			} else if sec == nil {
				sec = &llm.RateLimitWindow{
					UsedPercent:   pct,
					WindowMinutes: w.windowMinutes,
					ResetAt:       w.resetAt,
					Label:         "Wk",
				}
			}
		}
	}
	assign(primary, true)
	assign(secondary, false)
	if fiveHour == nil && sec == nil {
		return nil
	}
	secLabel := ""
	if sec != nil {
		secLabel = "Wk"
	}
	return &llm.RateLimits{
		Provider:       providerName,
		Model:          model,
		FiveHour:       fiveHour,
		Secondary:      sec,
		SecondaryLabel: secLabel,
	}
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isValidSnapshotDate(year, month, day string) bool {
	if !isAllASCIIDigits(year) || !isAllASCIIDigits(month) || !isAllASCIIDigits(day) {
		return false
	}
	y, err1 := strconv.Atoi(year)
	m, err2 := strconv.Atoi(month)
	d, err3 := strconv.Atoi(day)
	return err1 == nil && err2 == nil && err3 == nil && y >= 1900 && y <= 2999 && m >= 1 && m <= 12 && d >= 1 && d <= 31
}

func normalizeCodexModelName(s string) string {
	n := strings.ToLower(strings.TrimSpace(s))
	if n == "" {
		return ""
	}
	if idx := strings.LastIndex(n, "/"); idx >= 0 {
		n = n[idx+1:]
	}
	// Eindeutige datierte Snapshot-Suffixe (-YYYY-MM-DD oder -YYYYMMDD) entfernen.
	if len(n) > 11 && n[len(n)-11] == '-' && n[len(n)-6] == '-' && n[len(n)-3] == '-' {
		tail := n[len(n)-10:]
		if isValidSnapshotDate(tail[:4], tail[5:7], tail[8:10]) {
			return n[:len(n)-11]
		}
	}
	if len(n) > 9 && n[len(n)-9] == '-' {
		tail := n[len(n)-8:]
		if isValidSnapshotDate(tail[:4], tail[4:6], tail[6:8]) {
			return n[:len(n)-9]
		}
	}
	return n
}

func codexFamilyMatchesModel(fam *codexRawFamily, model string) bool {
	m := normalizeCodexModelName(model)
	if m == "" || fam == nil {
		return false
	}
	if limitName := normalizeCodexModelName(fam.limitName); limitName != "" && limitName == m {
		return true
	}
	fName := strings.ToLower(strings.TrimSpace(fam.name))
	if fName != "" && fName != "codex" {
		if normalizeCodexModelName(fName) == m {
			return true
		}
		if suffix, ok := strings.CutPrefix(fName, "codex-"); ok && suffix != "" {
			if normalizeCodexModelName(suffix) == m {
				return true
			}
		}
	}
	return false
}

func parseCodexRateLimitHeaders(hdr http.Header, providerName, model string) *llm.RateLimits {
	if hdr == nil {
		return nil
	}
	families := make(map[string]*codexRawFamily)
	getFam := func(name string) *codexRawFamily {
		f, ok := families[name]
		if !ok {
			f = &codexRawFamily{name: name}
			families[name] = f
		}
		return f
	}

	for rawKey, vals := range hdr {
		if len(vals) == 0 {
			continue
		}
		val := strings.TrimSpace(vals[0])
		if val == "" {
			continue
		}
		lowerKey := strings.ToLower(strings.TrimSpace(rawKey))
		if !strings.HasPrefix(lowerKey, "x-") {
			continue
		}
		rest := strings.TrimPrefix(lowerKey, "x-")
		parseWin := func(suffix string, target func(*codexRawFamily) *codexRawWindow, kind string) bool {
			if !strings.HasSuffix(rest, suffix) {
				return false
			}
			famName := strings.TrimSuffix(rest, suffix)
			if famName == "" {
				return false
			}
			fam := getFam(famName)
			win := target(fam)
			switch kind {
			case "pct":
				if f, err := strconv.ParseFloat(val, 64); err == nil {
					win.usedPercent = &f
				}
			case "min":
				if n, err := strconv.Atoi(val); err == nil && n > 0 {
					win.windowMinutes = n
				}
			case "reset":
				if n, err := strconv.ParseInt(val, 10, 64); err == nil && n > 0 {
					win.resetAt = n
				}
			}
			return true
		}

		primaryFn := func(f *codexRawFamily) *codexRawWindow { return &f.primary }
		secondaryFn := func(f *codexRawFamily) *codexRawWindow { return &f.secondary }

		switch {
		case parseWin("-primary-used-percent", primaryFn, "pct"):
		case parseWin("-primary-window-minutes", primaryFn, "min"):
		case parseWin("-primary-reset-at", primaryFn, "reset"):
		case parseWin("-secondary-used-percent", secondaryFn, "pct"):
		case parseWin("-secondary-window-minutes", secondaryFn, "min"):
		case parseWin("-secondary-reset-at", secondaryFn, "reset"):
		case strings.HasSuffix(rest, "-limit-name"):
			famName := strings.TrimSuffix(rest, "-limit-name")
			if famName != "" {
				getFam(famName).limitName = val
			}
		}
	}

	var activeNames []string
	for name, fam := range families {
		if fam.hasData() {
			activeNames = append(activeNames, name)
		}
	}
	if len(activeNames) == 0 {
		return nil
	}
	slices.Sort(activeNames)

	var chosen *codexRawFamily
	for _, name := range activeNames {
		if codexFamilyMatchesModel(families[name], model) {
			chosen = families[name]
			break
		}
	}
	if chosen == nil {
		if f, ok := families["codex"]; ok && f.hasData() {
			chosen = f
		}
	}
	if chosen == nil {
		return nil
	}
	return buildCodexRateLimits(providerName, model, chosen.primary, chosen.secondary)
}

type codexEventWindow struct {
	UsedPercent        *float64 `json:"used_percent"`
	WindowMinutes      int      `json:"window_minutes"`
	LimitWindowSeconds int      `json:"limit_window_seconds"`
	ResetAt            int64    `json:"reset_at"`
	ResetsAt           int64    `json:"resets_at"`
}

func (w *codexEventWindow) toRaw() codexRawWindow {
	if w == nil {
		return codexRawWindow{}
	}
	winMin := w.WindowMinutes
	if winMin <= 0 && w.LimitWindowSeconds > 0 {
		winMin = w.LimitWindowSeconds / 60
	}
	resetAt := w.ResetAt
	if resetAt == 0 && w.ResetsAt > 0 {
		resetAt = w.ResetsAt
	}
	return codexRawWindow{
		usedPercent:   w.UsedPercent,
		windowMinutes: winMin,
		resetAt:       resetAt,
	}
}

func parseCodexRateLimitsEvent(rawJSON, providerName, model string) *llm.RateLimits {
	var payload struct {
		Primary    *codexEventWindow `json:"primary"`
		Secondary  *codexEventWindow `json:"secondary"`
		RateLimits *struct {
			Primary   *codexEventWindow `json:"primary"`
			Secondary *codexEventWindow `json:"secondary"`
		} `json:"rate_limits"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &payload); err != nil {
		return nil
	}
	prim := payload.Primary
	sec := payload.Secondary
	if payload.RateLimits != nil {
		if prim == nil {
			prim = payload.RateLimits.Primary
		}
		if sec == nil {
			sec = payload.RateLimits.Secondary
		}
	}
	return buildCodexRateLimits(providerName, model, prim.toRaw(), sec.toRaw())
}
