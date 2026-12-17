package image

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

const refusedPlaceholder = "[An image was here. The model refused the request with it, so it was removed from the conversation. Images cannot be shown to this model now: do not load more.]"

type refusedGuardKey struct{}

func withRefusedGuard(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, refusedGuardKey{}, true)
}

func isRefusedGuarded(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(refusedGuardKey{}).(bool)
	return v
}

func extractRequestFromCall(call *core.Call) (llm.Request, bool) {
	if call == nil {
		return llm.Request{}, false
	}
	for _, arg := range call.Args {
		switch v := arg.(type) {
		case llm.Request:
			return v, true
		case *llm.Request:
			if v != nil {
				return *v, true
			}
		}
	}
	return llm.Request{}, false
}

func (e *Extension) clientFromCall(call *core.Call) *llm.Client {
	if call != nil {
		for _, arg := range call.Args {
			if cl, ok := arg.(*llm.Client); ok && cl != nil {
				return cl
			}
		}
	}
	if e != nil && e.Client != nil {
		return e.Client
	}
	if e != nil && e.Agent != nil && e.Agent.Client != nil {
		return e.Agent.Client
	}
	return llm.DefaultClient
}

func messageHasImage(msg llm.Message) bool {
	for _, p := range msg.Parts() {
		if p.Type == "image_url" || p.ImageURL != nil {
			return true
		}
	}
	return false
}

func stripImagesFrom(msgs []llm.Message, startIdx int) ([]llm.Message, int) {
	if len(msgs) == 0 {
		return nil, 0
	}
	if startIdx < 0 {
		startIdx = 0
	}
	out := llm.CloneMessages(msgs)
	removed := 0
	for i := startIdx; i < len(out); i++ {
		if !messageHasImage(out[i]) {
			continue
		}
		removed++
		parts := out[i].Parts()
		cleaned := make([]llm.ContentPart, 0, len(parts))
		replaced := false
		for _, p := range parts {
			if p.Type == "image_url" || p.ImageURL != nil {
				if !replaced {
					cleaned = append(cleaned, llm.ContentPart{
						Type: "text",
						Text: refusedPlaceholder,
					})
					replaced = true
				}
				continue
			}
			cleaned = append(cleaned, p)
		}
		if len(cleaned) == 1 && cleaned[0].Type == "text" {
			out[i].Content = cleaned[0].Text
		} else {
			out[i].Content = cleaned
		}
	}
	return out, removed
}

func lastAssistantIndex(msgs []llm.Message) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" {
			return i
		}
	}
	return -1
}

func messagesEqualForSync(a, b llm.Message) bool {
	if a.Role != b.Role || a.ToolCallID != b.ToolCallID || a.Name != b.Name {
		return false
	}
	if len(a.ToolCalls) != len(b.ToolCalls) {
		return false
	}
	for i := range a.ToolCalls {
		if a.ToolCalls[i] != b.ToolCalls[i] {
			return false
		}
	}
	pa := a.Parts()
	pb := b.Parts()
	if len(pa) != len(pb) {
		return false
	}
	for i := range pa {
		if pa[i].Type != pb[i].Type || pa[i].Text != pb[i].Text {
			return false
		}
		if (pa[i].ImageURL == nil) != (pb[i].ImageURL == nil) {
			return false
		}
		if pa[i].ImageURL != nil && *pa[i].ImageURL != *pb[i].ImageURL {
			return false
		}
	}
	return true
}

func messagesMatchStorePrefix(reqMsgs, storeMsgs []llm.Message) bool {
	if len(reqMsgs) == 0 || len(reqMsgs) > len(storeMsgs) {
		return false
	}
	for i := range reqMsgs {
		if !messagesEqualForSync(reqMsgs[i], storeMsgs[i]) {
			return false
		}
	}
	return true
}

func (e *Extension) persistAndWarn(ctx context.Context, origReqMsgs, cleanedReqMsgs []llm.Message, removedCount int) {
	if removedCount <= 0 {
		return
	}
	if e != nil && e.Store != nil {
		storeMsgs := e.Store.Messages()
		if messagesMatchStorePrefix(origReqMsgs, storeMsgs) {
			updated := make([]llm.Message, 0, len(storeMsgs))
			updated = append(updated, llm.CloneMessages(cleanedReqMsgs)...)
			if len(storeMsgs) > len(origReqMsgs) {
				updated = append(updated, llm.CloneMessages(storeMsgs[len(origReqMsgs):])...)
			}
			if e.Agent != nil {
				_ = e.Agent.Restart(ctx, updated)
			} else {
				_ = e.Store.Restart(updated)
			}
		}
	}
	e.ui().Write(
		fmt.Sprintf("Warnung: Bilder aus %d Nachricht(en) entfernt, da das Modell die Anfrage abgelehnt hat.\n", removedCount),
		core.WriteOptions{Color: "warning"},
	)
}

func (e *Extension) onLLMComplete(call *core.Call) error {
	if call == nil || call.Err == nil {
		return nil
	}
	if isRefusedGuarded(call.Context) {
		return nil
	}

	origErr := call.Err
	if errors.Is(origErr, context.Canceled) || llm.IsUnavailable(origErr) {
		return nil
	}

	req, ok := extractRequestFromCall(call)
	if !ok || len(req.Messages) == 0 {
		return nil
	}

	_, totalImages := stripImagesFrom(req.Messages, 0)
	if totalImages == 0 {
		return nil
	}

	client := e.clientFromCall(call)
	if client == nil {
		return nil
	}
	ctx := call.Context
	if ctx == nil {
		ctx = context.Background()
	}
	retryCtx := withRefusedGuard(ctx)

	lastAsst := lastAssistantIndex(req.Messages)
	stage1Start := lastAsst + 1

	stage1Msgs, stage1Removed := stripImagesFrom(req.Messages, stage1Start)
	if stage1Removed > 0 {
		stage1Req := req
		stage1Req.Messages = stage1Msgs
		resp1, err1 := client.Complete(retryCtx, stage1Req)
		if err1 == nil {
			e.persistAndWarn(ctx, req.Messages, stage1Msgs, stage1Removed)
			call.SetResult(resp1)
			call.Err = nil
			return nil
		}
		if errors.Is(err1, context.Canceled) || llm.IsUnavailable(err1) {
			call.Err = origErr
			return nil
		}
	}

	stage2Msgs, stage2Removed := stripImagesFrom(req.Messages, 0)
	if stage2Removed > stage1Removed {
		stage2Req := req
		stage2Req.Messages = stage2Msgs
		resp2, err2 := client.Complete(retryCtx, stage2Req)
		if err2 == nil {
			e.persistAndWarn(ctx, req.Messages, stage2Msgs, stage2Removed)
			call.SetResult(resp2)
			call.Err = nil
			return nil
		}
	}

	// Auch bildlos fehlgeschlagen: Store bleibt unverändert, ursprünglicher Fehler bleibt erhalten.
	call.Result = llm.Response{}
	call.Err = origErr
	return nil
}

// PlaceholderText liefert den verwendeten Ersatztext für entfernte Bilder.
func PlaceholderText() string {
	return strings.TrimSpace(refusedPlaceholder)
}
