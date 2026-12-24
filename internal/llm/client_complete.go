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

	var (
		role                  string
		model                 = req.Model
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
	)
	addBuffered := func(n int) error {
		bufferedBytes += n
		return CheckBufferLimit(bufferedBytes)
	}

	flushText := func(s string) {
		if s == "" {
			return
		}
		contentBuf.WriteString(s)
		if req.OnText != nil {
			req.OnText(s)
		}
	}

	processPayload := func(rawPayload string) error {
		trimmed := strings.TrimSpace(rawPayload)
		if trimmed == "" {
			return nil
		}
		if trimmed == "[DONE]" {
			sawDone = true
			return ErrStopSSE
		}

		var chunk sseChunk
		if err := json.Unmarshal([]byte(trimmed), &chunk); err != nil {
			return fmt.Errorf("ungültiger SSE-Chunk: %w", err)
		}
		if chunk.Error != nil && (chunk.Error.Message != "" || chunk.Error.Type != "" || chunk.Error.Code != nil || chunk.Error.Status != 0) {
			httpErr := sseErrorToHTTPError(chunk.Error)
			if receivedToken {
				return fmt.Errorf("%w: %w", ErrStreamLost, httpErr)
			}
			return httpErr
		}

		if chunk.Model != "" {
			model = chunk.Model
		}
		if chunk.Usage != nil {
			usage.PromptTokens = chunk.Usage.PromptTokens
			usage.CompletionTokens = chunk.Usage.CompletionTokens
			usage.TotalTokens = chunk.Usage.TotalTokens
			if chunk.Usage.PromptTokensDetails != nil && chunk.Usage.PromptTokensDetails.CachedTokens > 0 {
				usage.CachedTokens = chunk.Usage.PromptTokensDetails.CachedTokens
			} else if chunk.Usage.PromptCacheHitTokens > 0 {
				usage.CachedTokens = chunk.Usage.PromptCacheHitTokens
			}
			if chunk.Usage.PromptTokensDetails != nil && chunk.Usage.PromptTokensDetails.CacheWriteTokens > 0 {
				usage.CacheWriteTokens = chunk.Usage.PromptTokensDetails.CacheWriteTokens
			} else if chunk.Usage.CacheCreationInputTokens > 0 {
				usage.CacheWriteTokens = chunk.Usage.CacheCreationInputTokens
			}
			if chunk.Usage.Cost != nil {
				v := *chunk.Usage.Cost
				usage.ReportedCostUSD = &v
			}
		}

		for _, choice := range chunk.Choices {
			if choice.FinishReason != nil && *choice.FinishReason != "" {
				sawFinish = true
			}
			delta := choice.Delta
			if choice.Message != nil && delta.Content == "" && len(delta.ToolCalls) == 0 && delta.ReasoningContent == "" && delta.Reasoning == "" && delta.Role == "" {
				delta = *choice.Message
			}
			if delta.Role != "" {
				role = delta.Role
			}

			reasoning := delta.ReasoningContent
			if reasoning == "" {
				reasoning = delta.Reasoning
			}
			if reasoning != "" {
				if err := addBuffered(len(reasoning)); err != nil {
					return err
				}
				receivedToken = true
				reasoningBuf.WriteString(reasoning)
				if req.OnThink != nil {
					req.OnThink(reasoning)
				}
			}

			if len(delta.ToolCalls) > 0 {
				receivedToken = true
				if !leadingWhitespaceDone {
					pendingLeadingSpace.Reset()
					leadingWhitespaceDone = true
				}
				for _, tcDelta := range delta.ToolCalls {
					client.Calling(ctx, tcDelta.Function.Name)
					idx := 0
					if tcDelta.Index != nil && *tcDelta.Index >= 0 {
						idx = *tcDelta.Index
					} else if len(toolCalls) > 0 {
						idx = len(toolCalls) - 1
					}
					if maxToolCallIndex > 0 && idx >= maxToolCallIndex {
						return fmt.Errorf("%w: Tool-Call-Index %d überschreitet Limit", ErrResponseTooLarge, idx)
					}
					if err := addBuffered(len(tcDelta.ID) + len(tcDelta.Type) + len(tcDelta.Function.Name) + len(tcDelta.Function.Arguments)); err != nil {
						return err
					}
					for len(toolCalls) <= idx {
						toolCalls = append(toolCalls, ToolCall{})
						hasToolCall = append(hasToolCall, false)
					}
					hasToolCall[idx] = true
					if tcDelta.ID != "" {
						toolCalls[idx].ID = tcDelta.ID
					}
					if tcDelta.Type != "" {
						toolCalls[idx].Type = tcDelta.Type
					}
					if tcDelta.Function.Name != "" {
						toolCalls[idx].Function.Name += tcDelta.Function.Name
					}
					if tcDelta.Function.Arguments != "" {
						toolCalls[idx].Function.Arguments += tcDelta.Function.Arguments
					}
				}
			}

			if delta.Content != "" {
				if err := addBuffered(len(delta.Content)); err != nil {
					return err
				}
				if leadingWhitespaceDone {
					receivedToken = true
					flushText(delta.Content)
				} else {
					combined := pendingLeadingSpace.String() + delta.Content
					if hasNonSpaceRune(combined) {
						pendingLeadingSpace.Reset()
						leadingWhitespaceDone = true
						receivedToken = true
						flushText(combined)
					} else {
						pendingLeadingSpace.WriteString(delta.Content)
					}
				}
			}
		}
		return nil
	}

	sseClient := client
	if sseClient == nil {
		sseClient = DefaultClient
	}
	if err := sseClient.StreamSSE(ctx, resp.Body, func(_, data string) error {
		return processPayload(data)
	}); err != nil {
		if errors.Is(err, ErrLocalTimeout) {
			if receivedToken {
				if errors.Is(err, ErrStreamLost) {
					return Response{}, err
				}
				return Response{}, fmt.Errorf("%w: %v", ErrStreamLost, err)
			}
			if errors.Is(err, ErrUnavailable) && !errors.Is(err, ErrStreamLost) {
				return Response{}, err
			}
			return Response{}, fmt.Errorf("%w (%w): %v", ErrUnavailable, ErrLocalTimeout, err)
		}
		if errors.Is(err, ErrResponseTooLarge) || errors.Is(err, ErrStreamLost) || errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return Response{}, err
		}
		var httpErr *HTTPError
		if errors.As(err, &httpErr) {
			return Response{}, err
		}
		if receivedToken {
			return Response{}, fmt.Errorf("%w: %v", ErrStreamLost, err)
		}
		if errors.Is(err, ErrUnavailable) {
			return Response{}, err
		}
		return Response{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}

	if !sawDone {
		if !receivedToken && !sawFinish {
			return Response{}, fmt.Errorf("%w: leerer SSE-Stream ohne Antwort", ErrUnavailable)
		}
		if !sawFinish {
			return Response{}, fmt.Errorf("%w: Stream ohne [DONE] beendet", ErrStreamLost)
		}
	}
	if role == "" {
		role = "assistant"
	}

	finalCalls := make([]ToolCall, 0, len(toolCalls))
	for i, tc := range toolCalls {
		if !hasToolCall[i] {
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

	if !leadingWhitespaceDone && pendingLeadingSpace.Len() > 0 && len(finalCalls) == 0 {
		flushText(pendingLeadingSpace.String())
		pendingLeadingSpace.Reset()
	}

	content := contentBuf.String()
	if len(finalCalls) > 0 {
		content = strings.TrimLeftFunc(content, unicode.IsSpace)
	}

	msg := Message{
		Role:      role,
		Content:   content,
		ToolCalls: finalCalls,
	}
	if reasoningBuf.Len() > 0 {
		msg.Extras = map[string]any{
			"llm.reasoning": reasoningBuf.String(),
		}
	}

	if req.OnCall != nil {
		for _, tc := range finalCalls {
			req.OnCall(tc)
		}
	}

	return Response{
		Message:  msg,
		Usage:    usage,
		Model:    model,
		Provider: req.Provider.Name,
	}, nil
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

// Complete verwendet DefaultClient.Complete.
func Complete(ctx context.Context, req Request) (Response, error) {
	return DefaultClient.Complete(ctx, req)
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
