package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/Sternrassler/s0lite/internal/llm"
)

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
		if headerLimits := parseCodexRateLimitHeaders(resp.Header, req.Provider.Name, req.Model); headerLimits != nil {
			a.populateAndCacheRateLimits(headerLimits, "codex-headers", req, resp, client, req.Model)
		}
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
		a.populateAndCacheRateLimits(rateLimits, evidenceSource, req, resp, client, model)
	}

	return llm.Response{
		Message:    msg,
		Usage:      usage,
		Model:      model,
		Provider:   req.Provider.Name,
		RateLimits: rateLimits,
	}, nil
}

func codexRateLimitCacheKey(providerName, model string) string {
	return strings.ToLower(strings.TrimSpace(providerName)) + "\x00" + strings.ToLower(strings.TrimSpace(model))
}

func (a *Adapter) populateAndCacheRateLimits(rateLimits *llm.RateLimits, evidenceSource string, req llm.Request, resp *http.Response, client *llm.Client, model string) {
	if rateLimits == nil {
		return
	}
	if model != "" {
		rateLimits.Model = model
	}
	endpointURL := strings.TrimRight(strings.TrimSpace(req.Provider.URL), "/") + "/responses"
	if resp != nil && resp.Request != nil && resp.Request.URL != nil {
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
	a.cacheRateLimits(rateLimits)
	if reqModel := strings.TrimSpace(req.Model); reqModel != "" && !strings.EqualFold(reqModel, rateLimits.Model) {
		alias := rateLimits.Clone()
		alias.Model = reqModel
		if alias.Evidence != nil {
			alias.Evidence.Model = reqModel
		}
		a.cacheRateLimits(alias)
	}
}

func (a *Adapter) cacheRateLimits(rl *llm.RateLimits) {
	if a == nil || rl == nil {
		return
	}
	key := codexRateLimitCacheKey(rl.Provider, rl.Model)
	a.rateLimitsMu.Lock()
	if a.rateLimits == nil {
		a.rateLimits = make(map[string]*llm.RateLimits)
	}
	a.rateLimits[key] = rl.Clone()
	a.rateLimitsMu.Unlock()
}

func (a *Adapter) cachedRateLimits(providerName, model string) *llm.RateLimits {
	if a == nil {
		return nil
	}
	key := codexRateLimitCacheKey(providerName, model)
	a.rateLimitsMu.RLock()
	rl := a.rateLimits[key]
	a.rateLimitsMu.RUnlock()
	if rl == nil {
		return nil
	}
	return rl.Clone()
}
