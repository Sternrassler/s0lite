package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/internal/llm"
)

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
			if rl := parseAnthropicRateLimits(resp.Header, req.Provider.Name, req.Model); rl != nil {
				a.populateAndCacheRateLimits(rl, req, resp, client, req.Model)
			}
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
				a.populateAndCacheRateLimits(outResp.RateLimits, req, resp, client, outResp.Model)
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

	sseClient := client
	if sseClient == nil {
		sseClient = llm.DefaultClient
	}
	if err := sseClient.StreamSSE(ctx, body, processEvent); err != nil {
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

func anthropicRateLimitCacheKey(providerName, model string) string {
	return strings.ToLower(strings.TrimSpace(providerName)) + "\x00" + strings.ToLower(strings.TrimSpace(model))
}

func (a *Adapter) populateAndCacheRateLimits(rl *llm.RateLimits, req llm.Request, resp *http.Response, client *llm.Client, model string) {
	if rl == nil {
		return
	}
	if model != "" {
		rl.Model = model
	}
	endpointURL := strings.TrimRight(strings.TrimSpace(req.Provider.URL), "/") + "/messages"
	if resp != nil && resp.Request != nil && resp.Request.URL != nil {
		endpointURL = resp.Request.URL.String()
	}
	authHash := a.checkAuthReady(req.Provider, a.resolveEffectiveConfig(client)).AuthContextHash
	observedAt := a.now()
	if (a == nil || a.Now == nil) && client != nil && client.Now != nil {
		observedAt = client.Now()
	}
	rl.PopulateEvidence(
		observedAt,
		llm.DefaultRateLimitMaxAgeSeconds,
		"anthropic-headers",
		endpointURL,
		authHash,
		rl.Model,
	)
	a.cacheRateLimits(rl)
	if reqModel := strings.TrimSpace(req.Model); reqModel != "" && !strings.EqualFold(reqModel, rl.Model) {
		alias := rl.Clone()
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
	key := anthropicRateLimitCacheKey(rl.Provider, rl.Model)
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
	key := anthropicRateLimitCacheKey(providerName, model)
	a.rateLimitsMu.RLock()
	rl := a.rateLimits[key]
	a.rateLimitsMu.RUnlock()
	if rl == nil {
		return nil
	}
	return rl.Clone()
}
