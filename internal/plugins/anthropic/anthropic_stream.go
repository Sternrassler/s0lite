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

	"github.com/Sternrassler/s0lite/internal/core"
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

	for attempt := range 2 {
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

type anthropicSSEEnvelope struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message *struct {
		Model string             `json:"model"`
		Usage *anthropicSSEUsage `json:"usage"`
	} `json:"message"`
	ContentBlock *anthropicSSEContentBlock `json:"content_block"`
	Delta        *anthropicSSEDelta        `json:"delta"`
	Usage        *anthropicSSEUsage        `json:"usage"`
	Error        *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

type anthropicSSEContentBlock struct {
	Type      string         `json:"type"`
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Text      string         `json:"text"`
	Thinking  string         `json:"thinking"`
	Signature string         `json:"signature"`
	Data      string         `json:"data"`
	Input     map[string]any `json:"input"`
}

type anthropicSSEDelta struct {
	Type        string `json:"type"`
	Text        string `json:"text"`
	Thinking    string `json:"thinking"`
	Signature   string `json:"signature"`
	PartialJSON string `json:"partial_json"`
	StopReason  string `json:"stop_reason"`
}

type anthropicSSEState struct {
	ctx                   context.Context
	client                *llm.Client
	req                   llm.Request
	model                 string
	stopReason            string
	contentBuf            strings.Builder
	reasoningBuf          strings.Builder
	blocks                map[int]*anthropicStreamBlock
	maxBlockIdx           int
	inputTokens           int
	outputTokens          int
	cacheReadTokens       int
	cacheCreationTokens   int
	cacheWriteShortTokens int
	cacheWriteLongTokens  int
	receivedToken         bool
	sawStop               bool
	bufferedBytes         int
}

func (st *anthropicSSEState) addBuffered(n int) error {
	st.bufferedBytes += n
	return llm.CheckBufferLimit(st.bufferedBytes)
}

func (st *anthropicSSEState) getBlock(idx int, typ string) *anthropicStreamBlock {
	if idx > st.maxBlockIdx {
		st.maxBlockIdx = idx
	}
	blk, exists := st.blocks[idx]
	if !exists {
		blk = &anthropicStreamBlock{typ: typ}
		st.blocks[idx] = blk
	} else if blk.typ == "" && typ != "" {
		blk.typ = typ
	}
	return blk
}

func (st *anthropicSSEState) appendChunk(chunk string, blockBuf, totalBuf *strings.Builder, emit func(string)) error {
	if chunk == "" {
		return nil
	}
	if err := st.addBuffered(len(chunk)); err != nil {
		return err
	}
	st.receivedToken = true
	blockBuf.WriteString(chunk)
	totalBuf.WriteString(chunk)
	if emit != nil {
		emit(chunk)
	}
	return nil
}

func (st *anthropicSSEState) handleContentBlockStart(idx int, cb *anthropicSSEContentBlock) error {
	if cb == nil {
		return nil
	}
	blk := st.getBlock(idx, cb.Type)
	switch cb.Type {
	case "text":
		return st.appendChunk(cb.Text, &blk.textBuf, &st.contentBuf, st.req.OnText)
	case "thinking":
		if err := st.appendChunk(cb.Thinking, &blk.thinkingBuf, &st.reasoningBuf, st.req.OnThink); err != nil {
			return err
		}
		if cb.Signature != "" {
			if err := st.addBuffered(len(cb.Signature)); err != nil {
				return err
			}
			blk.signatureBuf.WriteString(cb.Signature)
		}
	case "redacted_thinking":
		if cb.Data != "" {
			if err := st.addBuffered(len(cb.Data)); err != nil {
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
		st.receivedToken = true
		st.client.Calling(st.ctx, cb.Name)
	}
	return nil
}

func (st *anthropicSSEState) handleContentBlockDelta(idx int, d *anthropicSSEDelta) error {
	if d == nil {
		return nil
	}
	blk := st.getBlock(idx, "")
	switch d.Type {
	case "text_delta":
		return st.appendChunk(d.Text, &blk.textBuf, &st.contentBuf, st.req.OnText)
	case "thinking_delta":
		return st.appendChunk(d.Thinking, &blk.thinkingBuf, &st.reasoningBuf, st.req.OnThink)
	case "signature_delta":
		if d.Signature != "" {
			if err := st.addBuffered(len(d.Signature)); err != nil {
				return err
			}
			blk.signatureBuf.WriteString(d.Signature)
		}
	case "input_json_delta":
		if d.PartialJSON != "" {
			if err := st.addBuffered(len(d.PartialJSON)); err != nil {
				return err
			}
			blk.inputBuf.WriteString(d.PartialJSON)
		}
		st.receivedToken = true
		st.client.Calling(st.ctx, blk.name)
	}
	return nil
}

func (st *anthropicSSEState) applyMessageStartUsage(u *anthropicSSEUsage) {
	if u == nil {
		return
	}
	st.inputTokens = u.InputTokens
	st.outputTokens = u.OutputTokens
	st.cacheReadTokens = u.CacheReadInputTokens
	st.cacheCreationTokens = u.CacheCreationInputTokens
	if u.CacheCreation != nil {
		st.cacheWriteShortTokens = u.CacheCreation.Ephemeral5mInputTokens
		st.cacheWriteLongTokens = u.CacheCreation.Ephemeral1hInputTokens
	}
}

func (st *anthropicSSEState) applyMessageDeltaUsage(u *anthropicSSEUsage) {
	if u == nil {
		return
	}
	if u.OutputTokens > 0 {
		st.outputTokens = u.OutputTokens
	}
	if u.InputTokens > 0 {
		st.inputTokens = u.InputTokens
	}
	if u.CacheReadInputTokens > 0 {
		st.cacheReadTokens = u.CacheReadInputTokens
	}
	if u.CacheCreationInputTokens > 0 {
		st.cacheCreationTokens = u.CacheCreationInputTokens
	}
	if u.CacheCreation != nil {
		if u.CacheCreation.Ephemeral5mInputTokens > 0 {
			st.cacheWriteShortTokens = u.CacheCreation.Ephemeral5mInputTokens
		}
		if u.CacheCreation.Ephemeral1hInputTokens > 0 {
			st.cacheWriteLongTokens = u.CacheCreation.Ephemeral1hInputTokens
		}
	}
}

func (st *anthropicSSEState) processEvent(eventName, rawData string) error {
	trimmed := strings.TrimSpace(rawData)
	if trimmed == "" || trimmed == "[DONE]" {
		return nil
	}
	var envelope anthropicSSEEnvelope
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
		var errType, errMsg string
		if envelope.Error != nil {
			errType = envelope.Error.Type
			errMsg = envelope.Error.Message
		}
		httpErr := classifyAnthropicError(errType, errMsg)
		if st.receivedToken {
			return fmt.Errorf("%w: %w", llm.ErrStreamLost, httpErr)
		}
		return httpErr
	case "message_start":
		if envelope.Message != nil {
			if envelope.Message.Model != "" {
				st.model = envelope.Message.Model
			}
			st.applyMessageStartUsage(envelope.Message.Usage)
		}
	case "content_block_start":
		return st.handleContentBlockStart(envelope.Index, envelope.ContentBlock)
	case "content_block_delta":
		return st.handleContentBlockDelta(envelope.Index, envelope.Delta)
	case "message_delta":
		if envelope.Delta != nil && envelope.Delta.StopReason != "" {
			st.stopReason = envelope.Delta.StopReason
		}
		st.applyMessageDeltaUsage(envelope.Usage)
	case "message_stop":
		st.sawStop = true
		return llm.ErrStopSSE
	}
	return nil
}

func (st *anthropicSSEState) collectBlocks() ([]map[string]any, []llm.ToolCall) {
	savedBlocks := make([]map[string]any, 0, len(st.blocks))
	var toolCalls []llm.ToolCall

	for idx := range st.maxBlockIdx + 1 {
		blk, exists := st.blocks[idx]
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
			saved, tc := buildAnthropicToolUse(blk)
			savedBlocks = append(savedBlocks, saved)
			toolCalls = append(toolCalls, tc)
		}
	}
	return savedBlocks, toolCalls
}

func buildAnthropicToolUse(blk *anthropicStreamBlock) (map[string]any, llm.ToolCall) {
	id := blk.id
	if id == "" {
		id = llm.GenerateToolCallID()
	}
	argsStr := blk.inputBuf.String()
	var inputMap map[string]any
	switch {
	case strings.TrimSpace(argsStr) != "":
		inputMap = llm.ParseJSONObjectArgs(argsStr)
	case len(blk.initialInput) > 0:
		inputMap = blk.initialInput
		if encoded, err := json.Marshal(inputMap); err == nil {
			argsStr = string(encoded)
		} else {
			argsStr = "{}"
		}
	default:
		argsStr = "{}"
		inputMap = map[string]any{}
	}
	saved := map[string]any{
		"type":  "tool_use",
		"id":    id,
		"name":  blk.name,
		"input": inputMap,
	}
	tc := llm.ToolCall{
		ID:   id,
		Type: "function",
		Function: llm.ToolCallFunction{
			Name:      blk.name,
			Arguments: argsStr,
		},
	}
	return saved, tc
}

func (st *anthropicSSEState) buildUsage() llm.Usage {
	writeShort := st.cacheWriteShortTokens
	writeLong := st.cacheWriteLongTokens
	if writeShort == 0 && writeLong == 0 && st.cacheCreationTokens > 0 {
		writeShort = st.cacheCreationTokens
	} else if st.cacheCreationTokens > writeShort+writeLong {
		writeShort += st.cacheCreationTokens - (writeShort + writeLong)
	}
	totalCacheCreation := st.cacheCreationTokens
	if totalCacheCreation == 0 {
		totalCacheCreation = writeShort + writeLong
	}
	promptTokens := st.inputTokens + st.cacheReadTokens + totalCacheCreation
	return llm.Usage{
		PromptTokens:         promptTokens,
		CompletionTokens:     st.outputTokens,
		TotalTokens:          promptTokens + st.outputTokens,
		CachedTokens:         st.cacheReadTokens,
		CacheWriteTokens:     writeShort,
		CacheWriteLongTokens: writeLong,
	}
}

func (a *Adapter) readSSE(ctx context.Context, client *llm.Client, req llm.Request, body io.Reader) (llm.Response, error) {
	st := &anthropicSSEState{
		ctx:         ctx,
		client:      client,
		req:         req,
		model:       req.Model,
		blocks:      make(map[int]*anthropicStreamBlock),
		maxBlockIdx: -1,
	}
	if err := llm.RunSSEStream(ctx, client, body, &st.receivedToken, st.processEvent); err != nil {
		return llm.Response{}, err
	}
	if st.stopReason == "refusal" {
		return llm.Response{}, errors.New("Anthropic-Antwort abgelehnt (stop_reason=refusal)")
	}
	if !st.sawStop {
		if !st.receivedToken && st.stopReason == "" {
			return llm.Response{}, fmt.Errorf("%w: leerer Anthropic-SSE-Stream ohne Antwort", llm.ErrUnavailable)
		}
		if st.stopReason == "" {
			return llm.Response{}, fmt.Errorf("%w: Anthropic-Stream vor message_stop unterbrochen", llm.ErrStreamLost)
		}
	}

	savedBlocks, toolCalls := st.collectBlocks()
	msg := llm.Message{
		Role:      "assistant",
		Content:   st.contentBuf.String(),
		ToolCalls: toolCalls,
	}
	extras := make(map[string]any)
	if len(savedBlocks) > 0 {
		extras["anthropic.content"] = savedBlocks
	}
	if st.reasoningBuf.Len() > 0 {
		extras["llm.reasoning"] = st.reasoningBuf.String()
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
		Usage:    st.buildUsage(),
		Model:    st.model,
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
	authHash := a.checkAuthReady(req.Provider, a.cfgCache.ResolveWithFallback(a.Config, client.EffectiveConfig())).AuthContextHash
	observedAt := core.Now(a.Now)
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
