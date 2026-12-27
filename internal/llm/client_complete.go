package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode"

	"github.com/Sternrassler/s0lite/internal/core"
)

type chatStreamAccumulator struct {
	req                   Request
	role                  string
	model                 string
	contentBuf            strings.Builder
	reasoningBuf          strings.Builder
	pendingLeadingSpace   strings.Builder
	leadingWhitespaceDone bool
	toolCalls             []ToolCall
	hasToolCall           []bool
	usage                 Usage
	receivedToken         bool
	sawFinish             bool
	sawDone               bool
	bufferedBytes         int
}

func (a *chatStreamAccumulator) addBuffered(n int) error {
	a.bufferedBytes += n
	return CheckBufferLimit(a.bufferedBytes)
}

func (a *chatStreamAccumulator) flushText(s string) {
	if s == "" {
		return
	}
	a.contentBuf.WriteString(s)
	if a.req.OnText != nil {
		a.req.OnText(s)
	}
}

func (a *chatStreamAccumulator) applyUsage(u *sseUsage) {
	if u == nil {
		return
	}
	a.usage.PromptTokens = u.PromptTokens
	a.usage.CompletionTokens = u.CompletionTokens
	a.usage.TotalTokens = u.TotalTokens
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > 0 {
		a.usage.CachedTokens = u.PromptTokensDetails.CachedTokens
	} else if u.PromptCacheHitTokens > 0 {
		a.usage.CachedTokens = u.PromptCacheHitTokens
	}
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CacheWriteTokens > 0 {
		a.usage.CacheWriteTokens = u.PromptTokensDetails.CacheWriteTokens
	} else if u.CacheCreationInputTokens > 0 {
		a.usage.CacheWriteTokens = u.CacheCreationInputTokens
	}
	if u.Cost != nil {
		v := *u.Cost
		a.usage.ReportedCostUSD = &v
	}
}

func (a *chatStreamAccumulator) applyToolCalls(ctx context.Context, client *Client, deltas []sseToolCallDelta) error {
	a.receivedToken = true
	if !a.leadingWhitespaceDone {
		a.pendingLeadingSpace.Reset()
		a.leadingWhitespaceDone = true
	}
	for _, tcDelta := range deltas {
		client.Calling(ctx, tcDelta.Function.Name)
		idx := 0
		if tcDelta.Index != nil && *tcDelta.Index >= 0 {
			idx = *tcDelta.Index
		} else if len(a.toolCalls) > 0 {
			idx = len(a.toolCalls) - 1
		}
		if maxToolCallIndex > 0 && idx >= maxToolCallIndex {
			return fmt.Errorf("%w: Tool-Call-Index %d überschreitet Limit", ErrResponseTooLarge, idx)
		}
		if err := a.addBuffered(len(tcDelta.ID) + len(tcDelta.Type) + len(tcDelta.Function.Name) + len(tcDelta.Function.Arguments)); err != nil {
			return err
		}
		for len(a.toolCalls) <= idx {
			a.toolCalls = append(a.toolCalls, ToolCall{})
			a.hasToolCall = append(a.hasToolCall, false)
		}
		a.hasToolCall[idx] = true
		if tcDelta.ID != "" {
			a.toolCalls[idx].ID = tcDelta.ID
		}
		if tcDelta.Type != "" {
			a.toolCalls[idx].Type = tcDelta.Type
		}
		if tcDelta.Function.Name != "" {
			a.toolCalls[idx].Function.Name += tcDelta.Function.Name
		}
		if tcDelta.Function.Arguments != "" {
			a.toolCalls[idx].Function.Arguments += tcDelta.Function.Arguments
		}
	}
	return nil
}

func (a *chatStreamAccumulator) applyContent(content string) error {
	if err := a.addBuffered(len(content)); err != nil {
		return err
	}
	if a.leadingWhitespaceDone {
		a.receivedToken = true
		a.flushText(content)
		return nil
	}
	combined := a.pendingLeadingSpace.String() + content
	if hasNonSpaceRune(combined) {
		a.pendingLeadingSpace.Reset()
		a.leadingWhitespaceDone = true
		a.receivedToken = true
		a.flushText(combined)
		return nil
	}
	a.pendingLeadingSpace.WriteString(content)
	return nil
}

func (a *chatStreamAccumulator) applyChoice(ctx context.Context, client *Client, choice sseChoice) error {
	if choice.FinishReason != nil && *choice.FinishReason != "" {
		a.sawFinish = true
	}
	delta := choice.Delta
	if choice.Message != nil && delta.Content == "" && len(delta.ToolCalls) == 0 && delta.ReasoningContent == "" && delta.Reasoning == "" && delta.Role == "" {
		delta = *choice.Message
	}
	if delta.Role != "" {
		a.role = delta.Role
	}

	reasoning := delta.ReasoningContent
	if reasoning == "" {
		reasoning = delta.Reasoning
	}
	if reasoning != "" {
		if err := a.addBuffered(len(reasoning)); err != nil {
			return err
		}
		a.receivedToken = true
		a.reasoningBuf.WriteString(reasoning)
		if a.req.OnThink != nil {
			a.req.OnThink(reasoning)
		}
	}
	if len(delta.ToolCalls) > 0 {
		if err := a.applyToolCalls(ctx, client, delta.ToolCalls); err != nil {
			return err
		}
	}
	if delta.Content != "" {
		if err := a.applyContent(delta.Content); err != nil {
			return err
		}
	}
	return nil
}

func (a *chatStreamAccumulator) processPayload(ctx context.Context, client *Client, rawPayload string) error {
	trimmed := strings.TrimSpace(rawPayload)
	if trimmed == "" {
		return nil
	}
	if trimmed == "[DONE]" {
		a.sawDone = true
		return ErrStopSSE
	}

	var chunk sseChunk
	if err := json.Unmarshal([]byte(trimmed), &chunk); err != nil {
		return fmt.Errorf("ungültiger SSE-Chunk: %w", err)
	}
	if chunk.Error != nil && (chunk.Error.Message != "" || chunk.Error.Type != "" || chunk.Error.Code != nil || chunk.Error.Status != 0) {
		httpErr := sseErrorToHTTPError(chunk.Error)
		if a.receivedToken {
			return fmt.Errorf("%w: %w", ErrStreamLost, httpErr)
		}
		return httpErr
	}

	if chunk.Model != "" {
		a.model = chunk.Model
	}
	a.applyUsage(chunk.Usage)

	for _, choice := range chunk.Choices {
		if err := a.applyChoice(ctx, client, choice); err != nil {
			return err
		}
	}
	return nil
}

func (a *chatStreamAccumulator) buildResponse() (Response, error) {
	if !a.sawDone {
		if !a.receivedToken && !a.sawFinish {
			return Response{}, fmt.Errorf("%w: leerer SSE-Stream ohne Antwort", ErrUnavailable)
		}
		if !a.sawFinish {
			return Response{}, fmt.Errorf("%w: Stream ohne [DONE] beendet", ErrStreamLost)
		}
	}
	role := a.role
	if role == "" {
		role = "assistant"
	}

	finalCalls := make([]ToolCall, 0, len(a.toolCalls))
	for i, tc := range a.toolCalls {
		if !a.hasToolCall[i] {
			continue
		}
		if tc.ID == "" {
			tc.ID = generateToolCallID()
		}
		if tc.Type == "" {
			tc.Type = "function"
		}
		finalCalls = append(finalCalls, tc)
	}

	if !a.leadingWhitespaceDone && a.pendingLeadingSpace.Len() > 0 && len(finalCalls) == 0 {
		a.flushText(a.pendingLeadingSpace.String())
		a.pendingLeadingSpace.Reset()
	}

	content := a.contentBuf.String()
	if len(finalCalls) > 0 {
		content = strings.TrimLeftFunc(content, unicode.IsSpace)
	}

	msg := Message{
		Role:      role,
		Content:   content,
		ToolCalls: finalCalls,
	}
	if a.reasoningBuf.Len() > 0 {
		msg.Extras = map[string]any{
			"llm.reasoning": a.reasoningBuf.String(),
		}
	}

	if a.req.OnCall != nil {
		for _, tc := range finalCalls {
			a.req.OnCall(tc)
		}
	}

	return Response{
		Message:  msg,
		Usage:    a.usage,
		Model:    a.model,
		Provider: a.req.Provider.Name,
	}, nil
}

func ChatAPI(ctx context.Context, client *Client, req Request) (Response, error) {
	if client == nil {
		client = DefaultClient
	}
	payload := buildChatPayload(req)
	resp, err := client.Fetch(ctx, req.Provider, http.MethodPost, "chat/completions", payload, req.Headers)
	if err != nil {
		return Response{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return Response{}, readHTTPError(resp)
	}

	acc := &chatStreamAccumulator{
		req:   req,
		model: req.Model,
	}
	if err := RunSSEStream(ctx, client, resp.Body, &acc.receivedToken, func(_, data string) error {
		return acc.processPayload(ctx, client, data)
	}); err != nil {
		return Response{}, err
	}
	return acc.buildResponse()
}

func isToolUnsupportedError(err error) bool {
	if errors.Is(err, ErrStreamLost) {
		return false
	}
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		return false
	}
	if httpErr.StatusCode != http.StatusBadRequest &&
		httpErr.StatusCode != http.StatusNotFound &&
		httpErr.StatusCode != http.StatusUnprocessableEntity &&
		httpErr.StatusCode != http.StatusNotImplemented {
		return false
	}
	lower := strings.ToLower(httpErr.Body)
	if lower == "" {
		return false
	}
	if strings.Contains(lower, "tool") || strings.Contains(lower, "function_call") || strings.Contains(lower, "function calling") || strings.Contains(lower, "functions") {
		return true
	}
	return false
}

func (c *Client) usesTextTools(req Request) bool {
	if !req.Isolated && c != nil && c.WithoutTools(req.Provider) {
		return true
	}
	if cfg := c.config(); cfg != nil {
		if val, ok := cfg.Get("tools"); ok {
			if s, ok := val.(string); ok && strings.EqualFold(strings.TrimSpace(s), "text") {
				return true
			}
		}
	}
	return false
}

func (c *Client) applyCurrentHook(ctx context.Context, req Request) (Request, error) {
	initial := Current{
		Provider: req.Provider,
		Model:    req.Model,
		Body:     req.Body,
	}
	res, err := c.hooks().InvokeContext(ctx, "llm.current", func(_ context.Context, _ *core.Call) (any, error) {
		return initial, nil
	}, initial)
	if err != nil {
		return req, err
	}
	switch cur := res.(type) {
	case Current:
		if req.Provider.URL == "" && cur.Provider.URL != "" {
			req.Provider = cur.Provider
		} else if req.Provider.Name == "" && cur.Provider.Name != "" {
			req.Provider = cur.Provider
		}
		if req.Model == "" && cur.Model != "" {
			req.Model = cur.Model
		}
		if len(cur.Body) > 0 {
			if len(req.Body) == 0 {
				req.Body = cloneAnyValue(cur.Body).(map[string]any)
			} else {
				req.Body = core.DeepMerge(cloneAnyValue(cur.Body).(map[string]any), req.Body)
			}
		}
	case *Current:
		if cur != nil {
			if req.Provider.URL == "" && cur.Provider.URL != "" {
				req.Provider = cur.Provider
			} else if req.Provider.Name == "" && cur.Provider.Name != "" {
				req.Provider = cur.Provider
			}
			if req.Model == "" && cur.Model != "" {
				req.Model = cur.Model
			}
			if len(cur.Body) > 0 {
				if len(req.Body) == 0 {
					req.Body = cloneAnyValue(cur.Body).(map[string]any)
				} else {
					req.Body = core.DeepMerge(cloneAnyValue(cur.Body).(map[string]any), req.Body)
				}
			}
		}
	}
	return req, nil
}

func (c *Client) invokeAPI(ctx context.Context, apiFn APIFunc, req Request) (Response, error) {
	if req.Isolated {
		return c.isolatedRetry(ctx, req, func(callCtx context.Context) (Response, error) {
			return apiFn(callCtx, c, req)
		})
	}
	return c.Patient(ctx, func(callCtx context.Context) (Response, error) {
		if _, err := c.hooks().InvokeContext(callCtx, "llm.calling", nil, req); err != nil {
			return Response{}, err
		}
		return apiFn(callCtx, c, req)
	})
}

func (c *Client) invokeToolText(ctx context.Context, apiFn APIFunc, req Request) (Response, error) {
	textReq := req
	textReq.Messages = WriteWithConfig(c.config(), req.Messages, req.Tools)
	textReq.Tools = nil

	var streamFilter *StreamFilter
	origOnText := req.OnText
	origOnCall := req.OnCall
	if origOnText != nil || origOnCall != nil {
		streamFilter = VisibleStream(origOnText, origOnCall)
		textReq.OnText = streamFilter.Write
		textReq.OnCall = nil
	}

	resp, err := c.invokeAPI(ctx, apiFn, textReq)
	if err != nil {
		return Response{}, err
	}

	var calls []ToolCall
	if streamFilter != nil {
		streamFilter.Flush()
		calls = streamFilter.Calls()
	}

	visible, parsedCalls := Read(resp.Message.Text())
	resp.Message.Content = visible
	if len(calls) == 0 && len(parsedCalls) > 0 {
		calls = parsedCalls
		if origOnCall != nil {
			for _, tc := range calls {
				origOnCall(tc)
			}
		}
	}
	if len(calls) > 0 {
		resp.Message.ToolCalls = calls
	}
	return resp, nil
}

// Complete führt eine LLM-Anfrage über den passenden API-Adapter inklusive
// llm.current-Merge, Patient-Retry, automatischem tooltext-Fallback und
// llm.complete-Hook aus.
//
// Hinweis für Plugin-Autoren: Der Hook "llm.complete" wird auch bei
// fehlgeschlagenen API-Aufrufen ausgelöst (mit leerer Response{} und gesetztem
// call.Err != nil sowie Request als zweitem Argument). After-Hooks auf
// "llm.complete" müssen daher stets call.Err prüfen, bevor sie call.Result
// bzw. Response auswerten.
func (c *Client) Complete(ctx context.Context, req Request) (Response, error) {
	if c == nil {
		c = DefaultClient
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var (
		prepared Request
		err      error
	)
	if req.Isolated {
		if strings.TrimSpace(req.Provider.Name) == "" {
			return Response{}, errors.New("isolierter LLM-Aufruf erfordert einen Provider-Namen")
		}
		if strings.TrimSpace(req.Model) == "" {
			return Response{}, errors.New("isolierter LLM-Aufruf erfordert ein Modell")
		}
		prepared = req
		ctx = WithIsolatedContext(ctx)
	} else {
		prepared, err = c.applyCurrentHook(ctx, req)
		if err != nil {
			return Response{}, err
		}
	}
	prepared.Provider.Normalize()

	apiName := prepared.Provider.EffectiveAPI()
	apiRes, err := c.hooks().InvokeContext(ctx, "llm.api", func(_ context.Context, _ *core.Call) (any, error) {
		fn, ok := c.apiFunc(apiName)
		if !ok {
			return nil, fmt.Errorf("unbekannte Provider-API %q", apiName)
		}
		return fn, nil
	}, apiName, prepared)
	if err != nil {
		return Response{}, err
	}

	var apiFn APIFunc
	var directResp *Response
	switch v := apiRes.(type) {
	case APIFunc:
		apiFn = v
	case func(context.Context, *Client, Request) (Response, error):
		apiFn = APIFunc(v)
	case Response:
		directResp = &v
	case *Response:
		directResp = v
	}
	if apiFn == nil && directResp == nil {
		return Response{}, fmt.Errorf("unbekannte Provider-API %q", apiName)
	}

	var resp Response
	if directResp != nil {
		resp = *directResp
	} else if c.usesTextTools(prepared) {
		resp, err = c.invokeToolText(ctx, apiFn, prepared)
	} else {
		resp, err = c.invokeAPI(ctx, apiFn, prepared)
		if err != nil && !errors.Is(err, ErrStreamLost) && len(prepared.Tools) > 0 && isToolUnsupportedError(err) {
			if !prepared.Isolated {
				c.SetWithoutTools(prepared.Provider, true)
			}
			resp, err = c.invokeToolText(ctx, apiFn, prepared)
		}
	}
	if prepared.Isolated {
		if err != nil {
			return Response{}, err
		}
		return resp, nil
	}
	completeErr := err
	hookRes, hookErr := c.hooks().InvokeContext(ctx, "llm.complete", func(_ context.Context, _ *core.Call) (any, error) {
		if completeErr != nil {
			return Response{}, completeErr
		}
		return resp, nil
	}, resp, prepared, c)
	if hookErr != nil {
		return Response{}, hookErr
	}
	if r, ok := hookRes.(Response); ok {
		resp = r
	}
	return resp, nil
}

// CompleteIsolated führt eine isolierte, deterministische LLM-Anfrage ohne
// llm.current-, llm.calling- und llm.complete-Hooks sowie ohne Mutation des
// Session-Zustands (withoutTools) und mit begrenzter Retry-Logik aus.
func (c *Client) CompleteIsolated(ctx context.Context, req Request) (Response, error) {
	req.Isolated = true
	return c.Complete(ctx, req)
}

// CompleteIsolated verwendet DefaultClient.CompleteIsolated.
func CompleteIsolated(ctx context.Context, req Request) (Response, error) {
	return DefaultClient.CompleteIsolated(ctx, req)
}
