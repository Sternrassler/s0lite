package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/Sternrassler/s0lite/internal/core"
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

type codexSSEEnvelope struct {
	Type        string               `json:"type"`
	Delta       string               `json:"delta"`
	ItemID      string               `json:"item_id"`
	OutputIndex int                  `json:"output_index"`
	Item        map[string]any       `json:"item"`
	Error       *llm.SSEErrorPayload `json:"error"`
	Message     string               `json:"message"`
	Code        any                  `json:"code"`
	Response    *codexSSEResponse    `json:"response"`
}

type codexSSEResponse struct {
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
}

type codexSSEState struct {
	ctx                 context.Context
	client              *llm.Client
	req                 llm.Request
	model               string
	contentBuf          strings.Builder
	reasoningBuf        strings.Builder
	codexReasoningItems []map[string]any
	pendingByID         map[string]*codexPendingCall
	pendingOrder        []*codexPendingCall
	toolCalls           []llm.ToolCall
	usage               llm.Usage
	receivedToken       bool
	sawCompleted        bool
	blockedErr          error
	bufferedBytes       int
	headerLimits        *llm.RateLimits
	eventLimits         *llm.RateLimits
}

func (st *codexSSEState) addBuffered(n int) error {
	st.bufferedBytes += n
	return llm.CheckBufferLimit(st.bufferedBytes)
}

func (st *codexSSEState) getOrCreateCall(itemID string) *codexPendingCall {
	if itemID != "" {
		if pc, ok := st.pendingByID[itemID]; ok {
			return pc
		}
	} else if len(st.pendingOrder) > 0 {
		return st.pendingOrder[len(st.pendingOrder)-1]
	}
	pc := &codexPendingCall{id: itemID}
	if itemID != "" {
		st.pendingByID[itemID] = pc
	}
	st.pendingOrder = append(st.pendingOrder, pc)
	return pc
}

func (st *codexSSEState) appendText(txt string) error {
	if txt == "" {
		return nil
	}
	if err := st.addBuffered(len(txt)); err != nil {
		return err
	}
	st.receivedToken = true
	st.contentBuf.WriteString(txt)
	if st.req.OnText != nil {
		st.req.OnText(txt)
	}
	return nil
}

func (st *codexSSEState) appendReasoning(txt string) error {
	if txt == "" {
		return nil
	}
	if err := st.addBuffered(len(txt)); err != nil {
		return err
	}
	st.receivedToken = true
	st.reasoningBuf.WriteString(txt)
	if st.req.OnThink != nil {
		st.req.OnThink(txt)
	}
	return nil
}

func (st *codexSSEState) wrapSSEError(errPayload *llm.SSEErrorPayload) error {
	httpErr := llm.SSEErrorToHTTPError(errPayload)
	if st.receivedToken {
		return fmt.Errorf("%w: %w", llm.ErrStreamLost, httpErr)
	}
	return httpErr
}

func (st *codexSSEState) handleOutputItemAdded(item map[string]any) error {
	if item == nil {
		return nil
	}
	itemType, _ := item["type"].(string)
	if itemType != "function_call" {
		return nil
	}
	itemID, _ := item["id"].(string)
	callID, _ := item["call_id"].(string)
	name, _ := item["name"].(string)
	args, _ := item["arguments"].(string)
	pc := st.getOrCreateCall(itemID)
	if callID != "" {
		pc.callID = callID
	}
	if name != "" {
		pc.name = name
	}
	if args != "" && pc.args.Len() == 0 {
		if err := st.addBuffered(len(args)); err != nil {
			return err
		}
		pc.args.WriteString(args)
	}
	st.receivedToken = true
	st.client.Calling(st.ctx, pc.name)
	return nil
}

func (st *codexSSEState) handleOutputItemDone(item map[string]any) error {
	if item == nil {
		return nil
	}
	itemType, _ := item["type"].(string)
	switch itemType {
	case "reasoning":
		clonedItem := llm.CloneAnyValue(item).(map[string]any)
		st.codexReasoningItems = append(st.codexReasoningItems, clonedItem)
		if st.reasoningBuf.Len() == 0 {
			return st.appendReasoning(extractReasoningSummaryText(clonedItem))
		}
	case "function_call":
		st.finishFunctionCallItem(item)
	case "message":
		if st.contentBuf.Len() == 0 {
			return st.appendText(extractMessageOutputText(item))
		}
	}
	return nil
}

func (st *codexSSEState) finishFunctionCallItem(item map[string]any) {
	itemID, _ := item["id"].(string)
	pc := st.getOrCreateCall(itemID)
	pc.done = true
	callID, _ := item["call_id"].(string)
	if callID == "" {
		callID = pc.callID
	}
	if callID == "" {
		callID = itemID
	}
	if callID == "" {
		callID = llm.GenerateToolCallID()
	}
	name, _ := item["name"].(string)
	if name == "" {
		name = pc.name
	}
	args, _ := item["arguments"].(string)
	if strings.TrimSpace(args) == "" {
		args = pc.args.String()
	}
	if strings.TrimSpace(args) == "" {
		args = "{}"
	}
	st.receivedToken = true
	st.toolCalls = append(st.toolCalls, llm.ToolCall{
		ID:   callID,
		Type: "function",
		Function: llm.ToolCallFunction{
			Name:      name,
			Arguments: args,
		},
	})
}

func (st *codexSSEState) handleCompleted(resp *codexSSEResponse) {
	st.sawCompleted = true
	if resp == nil {
		return
	}
	if resp.Model != "" {
		st.model = resp.Model
	}
	if u := resp.Usage; u != nil {
		st.usage.PromptTokens = u.InputTokens
		st.usage.CompletionTokens = u.OutputTokens
		st.usage.TotalTokens = u.TotalTokens
		if st.usage.TotalTokens == 0 && (u.InputTokens > 0 || u.OutputTokens > 0) {
			st.usage.TotalTokens = u.InputTokens + u.OutputTokens
		}
		if u.InputTokensDetails != nil {
			st.usage.CachedTokens = u.InputTokensDetails.CachedTokens
		}
	}
}

func (st *codexSSEState) processEvent(eventName, rawData string) error {
	trimmed := strings.TrimSpace(rawData)
	if trimmed == "" || trimmed == "[DONE]" {
		return nil
	}
	var envelope codexSSEEnvelope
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
			errPayload = &llm.SSEErrorPayload{Message: envelope.Message, Code: envelope.Code}
		}
		return st.wrapSSEError(errPayload)
	case "response.failed":
		errPayload := &llm.SSEErrorPayload{Type: "server_error", Message: "Codex-Antwort fehlgeschlagen"}
		if envelope.Response != nil && envelope.Response.Error != nil {
			errPayload = envelope.Response.Error
		} else if envelope.Error != nil {
			errPayload = envelope.Error
		}
		return st.wrapSSEError(errPayload)
	case "response.output_text.delta":
		return st.appendText(envelope.Delta)
	case "response.reasoning_summary_text.delta":
		return st.appendReasoning(envelope.Delta)
	case "response.output_item.added":
		return st.handleOutputItemAdded(envelope.Item)
	case "response.function_call_arguments.delta":
		pc := st.getOrCreateCall(envelope.ItemID)
		if envelope.Delta != "" {
			if err := st.addBuffered(len(envelope.Delta)); err != nil {
				return err
			}
			pc.args.WriteString(envelope.Delta)
		}
		st.receivedToken = true
		st.client.Calling(st.ctx, pc.name)
	case "response.output_item.done":
		return st.handleOutputItemDone(envelope.Item)
	case "response.completed", "response.done":
		st.handleCompleted(envelope.Response)
	case "codex.rate_limits":
		if st.headerLimits == nil {
			if parsed := parseCodexRateLimitsEvent(trimmed, st.req.Provider.Name, st.model); parsed != nil {
				st.eventLimits = parsed
			}
		}
	case "response.incomplete":
		reason := ""
		if envelope.Response != nil && envelope.Response.IncompleteDetails != nil {
			reason = strings.TrimSpace(envelope.Response.IncompleteDetails.Reason)
		}
		if strings.EqualFold(reason, "content_filter") {
			st.blockedErr = errors.New("Codex-Antwort durch content_filter blockiert")
			return llm.ErrStopSSE
		}
		st.sawCompleted = true
	}
	return nil
}

func (st *codexSSEState) flushPendingCalls() {
	for _, pc := range st.pendingOrder {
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
		st.toolCalls = append(st.toolCalls, llm.ToolCall{
			ID:   callID,
			Type: "function",
			Function: llm.ToolCallFunction{
				Name:      pc.name,
				Arguments: args,
			},
		})
	}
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

	st := &codexSSEState{
		ctx:          ctx,
		client:       client,
		req:          req,
		model:        req.Model,
		pendingByID:  make(map[string]*codexPendingCall),
		headerLimits: parseCodexRateLimitHeaders(resp.Header, req.Provider.Name, req.Model),
	}
	if err := llm.RunSSEStream(ctx, client, resp.Body, &st.receivedToken, st.processEvent); err != nil {
		return llm.Response{}, err
	}
	if st.blockedErr != nil {
		return llm.Response{}, st.blockedErr
	}
	if !st.receivedToken && !st.sawCompleted {
		return llm.Response{}, fmt.Errorf("%w: leerer Codex-SSE-Stream ohne Antwort", llm.ErrUnavailable)
	}
	if !st.sawCompleted {
		return llm.Response{}, fmt.Errorf("%w: Codex-Stream vor response.completed unterbrochen", llm.ErrStreamLost)
	}

	st.flushPendingCalls()
	msg := llm.Message{
		Role:      "assistant",
		Content:   st.contentBuf.String(),
		ToolCalls: st.toolCalls,
	}
	extras := make(map[string]any)
	if len(st.codexReasoningItems) > 0 {
		extras["codex.reasoning"] = st.codexReasoningItems
	}
	if st.reasoningBuf.Len() > 0 {
		extras["llm.reasoning"] = st.reasoningBuf.String()
	}
	if len(extras) > 0 {
		msg.Extras = extras
	}
	if req.OnCall != nil {
		for _, tc := range st.toolCalls {
			req.OnCall(tc)
		}
	}

	rateLimits := st.headerLimits
	evidenceSource := "codex-headers"
	if rateLimits == nil {
		rateLimits = st.eventLimits
		evidenceSource = "codex-event"
	}
	if rateLimits != nil {
		a.populateAndCacheRateLimits(rateLimits, evidenceSource, req, resp, client, st.model)
	}

	return llm.Response{
		Message:    msg,
		Usage:      st.usage,
		Model:      st.model,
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
	authHash := a.checkAuthReady(req.Provider, a.cfgCache.ResolveWithFallback(a.Config, client.EffectiveConfig())).AuthContextHash
	observedAt := core.Now(a.Now)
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
