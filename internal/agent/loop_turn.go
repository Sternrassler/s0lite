package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/tools"
)

// CUTS ist die maximale Anzahl aufeinanderfolgender Wiederholungen bei llm.ErrStreamLost.
func (a *Agent) applyContentHook(ctx context.Context, text string) (string, error) {
	res, err := a.hooks().InvokeContext(ctx, core.HookAgentContent, func(_ context.Context, _ *core.Call) (any, error) {
		return text, nil
	}, text)
	if err != nil {
		return "", err
	}
	if s, ok := res.(string); ok {
		return s, nil
	}
	return text, nil
}

// Turn führt einen vollständigen Nutzernachrichten-Turn inklusive Opening/Renew,
// Stream-Lost-Retries (CUTS=3) und parallelen Tool-Calls aus.
func (a *Agent) Turn(ctx context.Context, text string) error {
	if a == nil || a.Store == nil {
		return errors.New("Agent oder Store darf nicht nil sein")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(text) == "" {
		return nil
	}

	sem := a.ensureTurnSem()
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-ctx.Done():
		return ctx.Err()
	}

	return a.Work("turn", func() error {
		_, err := a.hooks().InvokeContext(ctx, core.HookAgentTurn, func(turnCtx context.Context, c *core.Call) (any, error) {
			input := text
			if len(c.Args) > 0 {
				if s, ok := c.Args[0].(string); ok {
					input = s
				}
			}

			a.State(turnCtx, "working")
			defer a.State(context.Background(), "")

			if err := a.Store.AddInput(input); err != nil {
				return nil, err
			}
			if err := a.Store.AppendScrollback("in", input); err != nil {
				return nil, err
			}

			if len(a.Store.Messages()) == 0 {
				if err := a.Opening(turnCtx); err != nil {
					return nil, err
				}
			} else {
				if err := a.Renew(turnCtx); err != nil {
					return nil, err
				}
			}

			processed, err := a.applyContentHook(turnCtx, input)
			if err != nil {
				return nil, err
			}

			attached := a.drainAttachments()
			var userMsg llm.Message
			if len(attached) > 0 {
				parts := make([]llm.ContentPart, 0, len(attached)+1)
				parts = append(parts, attached...)
				parts = append(parts, llm.ContentPart{Type: llm.ContentTypeText, Text: processed})
				userMsg = llm.Message{Role: llm.RoleUser, Content: parts}
			} else {
				userMsg = llm.Message{Role: llm.RoleUser, Content: processed}
			}
			if err := a.Keep(turnCtx, userMsg); err != nil {
				return nil, err
			}

			return nil, a.runLoop(turnCtx)
		}, text)
		return err
	})
}

// Continue setzt die bestehende Konversation ohne neue Nutzernachricht fort (/continue, Hook agent.go_on).
func (a *Agent) Continue(ctx context.Context, args string) error {
	if a == nil || a.Store == nil {
		return errors.New("Agent oder Store darf nicht nil sein")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	sem := a.ensureTurnSem()
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-ctx.Done():
		return ctx.Err()
	}

	return a.Work("continue", func() error {
		_, err := a.hooks().InvokeContext(ctx, core.HookAgentTurn, func(turnCtx context.Context, _ *core.Call) (any, error) {
			a.State(turnCtx, "working")
			defer a.State(context.Background(), "")

			msgs := a.Store.Messages()
			if len(msgs) == 0 {
				return nil, nil
			}
			if err := a.Renew(turnCtx); err != nil {
				return nil, err
			}
			if err := a.repairDanglingToolCalls(turnCtx, msgs); err != nil {
				return nil, err
			}
			if attached := a.drainAttachments(); len(attached) > 0 {
				if err := a.Keep(turnCtx, llm.Message{Role: llm.RoleUser, Content: attached}); err != nil {
					return nil, err
				}
			}

			return nil, a.runLoop(turnCtx)
		}, args)
		return err
	})
}

func (a *Agent) repairDanglingToolCalls(ctx context.Context, msgs []llm.Message) error {
	if len(msgs) == 0 {
		return nil
	}
	lastAssistantIdx := -1
	for i, msg := range slices.Backward(msgs) {
		if msg.Role == llm.RoleAssistant {
			lastAssistantIdx = i
			break
		}
		if msg.Role == llm.RoleUser || msg.Role == llm.RoleSystem {
			break
		}
	}
	if lastAssistantIdx < 0 || len(msgs[lastAssistantIdx].ToolCalls) == 0 {
		return nil
	}

	answered := make(map[string]bool)
	for i := lastAssistantIdx + 1; i < len(msgs); i++ {
		if msgs[i].Role == llm.RoleTool && msgs[i].ToolCallID != "" {
			answered[msgs[i].ToolCallID] = true
		}
	}
	for _, tc := range msgs[lastAssistantIdx].ToolCalls {
		if answered[tc.ID] {
			continue
		}
		if err := a.Keep(ctx, llm.Message{
			Role:       llm.RoleTool,
			ToolCallID: tc.ID,
			Name:       tc.Function.Name,
			Content:    tools.InterruptedMessage,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (a *Agent) maxSteps() int {
	if a == nil {
		return DefaultMaxSteps
	}
	if a.MaxSteps < 0 {
		return 0
	}
	if a.MaxSteps > 0 {
		return a.MaxSteps
	}
	if raw := strings.TrimSpace(os.Getenv("S0LITE_MAX_STEPS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			if n <= 0 {
				return 0
			}
			return n
		}
	}
	return a.configuredAgentLimit("maxSteps", DefaultMaxSteps)
}

func (a *Agent) configuredAgentLimit(key string, fallback int) int {
	if cfg := a.config(); cfg != nil {
		if raw, ok := cfg.Get("agent", key); ok && raw != nil {
			if n, valid := parseAgentLimit(raw); valid {
				if n <= 0 {
					return 0
				}
				return n
			}
		}
	}
	return fallback
}

func (a *Agent) maxParallelTools() int {
	if a == nil || a.MaxParallelTools == 0 {
		return DefaultMaxParallelTools
	}
	if a.MaxParallelTools < 0 {
		return 0
	}
	return a.MaxParallelTools
}

func (a *Agent) runLoop(ctx context.Context) error {
	client := a.client()
	if client == nil {
		return errors.New("Agent-Client darf nicht nil sein")
	}
	maxSteps := a.maxSteps()
	breaker := newToolLoopBreaker(a.maxRepeatedToolErrors())
	for step := 0; ; step++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if maxSteps > 0 && step >= maxSteps {
			return fmt.Errorf("%w (%d)", ErrMaxStepsExceeded, maxSteps)
		}
		a.State(ctx, "thinking")

		resp, err := a.completeStepWithCuts(ctx, client, a.Store.Messages(), a.tools().ToolDefs(ctx))
		if err != nil {
			return err
		}

		assistantMsg := resp.Message
		if assistantMsg.Role == "" {
			assistantMsg.Role = llm.RoleAssistant
		}
		if sayText := assistantMsg.Text(); sayText != "" {
			_, _ = a.hooks().InvokeContext(ctx, core.HookAgentSay, nil, sayText)
		}
		if err := a.Keep(ctx, assistantMsg); err != nil {
			return err
		}
		a.Count(ctx, resp.Usage)

		hasToolCalls := len(assistantMsg.ToolCalls) > 0
		if hasToolCalls {
			if err := a.executeToolBatch(ctx, breaker, assistantMsg.ToolCalls); err != nil {
				return err
			}
		}

		continued, err := a.collectMoreFollowups(ctx, assistantMsg.ToolCalls, hasToolCalls)
		if err != nil {
			return err
		}
		if !continued {
			return nil
		}
	}
}

func (a *Agent) completeStepWithCuts(ctx context.Context, client *llm.Client, msgs []llm.Message, toolDefs []llm.ToolDef) (llm.Response, error) {
	var streamed strings.Builder
	for cuts := 0; ; cuts++ {
		streamed.Reset()
		req := llm.Request{
			Messages: msgs,
			Tools:    toolDefs,
			OnText: func(chunk string) {
				streamed.WriteString(chunk)
				_, _ = a.hooks().InvokeContext(ctx, core.HookAgentStream, nil, chunk)
			},
		}
		resp, completeErr := client.Complete(ctx, req)
		if completeErr == nil {
			return resp, nil
		}
		if errors.Is(completeErr, llm.ErrStreamLost) {
			if cuts < CUTS {
				a.State(ctx, "retry", cuts+1, CUTS)
				continue
			}
			return llm.Response{}, completeErr
		}
		if errors.Is(completeErr, context.Canceled) || ctx.Err() != nil {
			return llm.Response{}, a.persistPartialOnCancel(ctx, completeErr, streamed.String())
		}
		return llm.Response{}, completeErr
	}
}

func (a *Agent) persistPartialOnCancel(ctx context.Context, completeErr error, partial string) error {
	cancelErr := completeErr
	if ctx.Err() != nil {
		cancelErr = ctx.Err()
	}
	if partial != "" {
		if appendErr := a.Keep(context.Background(), llm.Message{
			Role:    llm.RoleAssistant,
			Content: partial,
		}); appendErr != nil {
			return fmt.Errorf("Teilantwort speichern fehlgeschlagen (nach Abbruch: %s): %w", cancelErr.Error(), appendErr)
		}
		_, _ = a.hooks().InvokeContext(context.Background(), core.HookAgentSay, nil, partial)
	}
	return cancelErr
}

func (a *Agent) collectMoreFollowups(ctx context.Context, toolCalls []llm.ToolCall, hasToolCalls bool) (bool, error) {
	var injected []string
	moreRes, moreErr := a.hooks().InvokeContext(ctx, core.HookAgentMore, func(_ context.Context, _ *core.Call) (any, error) {
		return len(injected) > 0, nil
	}, &injected, toolCalls)
	if moreErr != nil {
		return false, moreErr
	}
	if extraList, ok := moreRes.([]string); ok && len(extraList) > 0 {
		injected = append(injected, extraList...)
	}
	continued := hasToolCalls
	for _, m := range injected {
		if strings.TrimSpace(m) == "" {
			continue
		}
		if err := a.Keep(ctx, llm.Message{Role: llm.RoleUser, Content: m}); err != nil {
			return false, err
		}
		continued = true
	}
	if attached := a.drainAttachments(); len(attached) > 0 {
		if err := a.Keep(ctx, llm.Message{Role: llm.RoleUser, Content: attached}); err != nil {
			return false, err
		}
		continued = true
	}
	return continued, nil
}

func (a *Agent) executeToolBatch(ctx context.Context, breaker *toolLoopBreaker, calls []llm.ToolCall) error {
	sigs, decisions, abortIdx := breaker.prepareBatch(calls)
	if abortIdx >= 0 {
		abortErr := repeatedToolCallLoopError(calls[abortIdx].Function.Name)
		abortText := "Error: " + abortErr.Error()
		for i, tc := range calls {
			if i < abortIdx && decisions[i] == loopBreakerShortCircuit {
				res := breaker.shortCircuitResult()
				breaker.recordShortCircuit(sigs[i])
				if err := a.keepToolResult(ctx, tc, res.Text); err != nil {
					return err
				}
				continue
			}
			if err := a.keepToolResult(ctx, tc, abortText); err != nil {
				return err
			}
		}
		return abortErr
	}

	runCount := 0
	for _, d := range decisions {
		if d == loopBreakerAllow {
			runCount++
		}
	}

	if runCount == 0 {
		for i, tc := range calls {
			res := breaker.shortCircuitResult()
			breaker.recordShortCircuit(sigs[i])
			if err := a.keepToolResult(ctx, tc, res.Text); err != nil {
				return err
			}
		}
		return ctx.Err()
	}

	a.State(ctx, "tools")
	a.clearNotes()

	if hooks := a.hooks(); hooks != nil {
		_, _ = hooks.InvokeContext(ctx, core.HookToolsGroup, nil, runCount)
	}

	results := make([]tools.Result, len(calls))
	maxPar := a.maxParallelTools()
	var sem chan struct{}
	if maxPar > 0 && runCount > maxPar {
		sem = make(chan struct{}, maxPar)
	}
	var wg sync.WaitGroup
	for i, tc := range calls {
		if decisions[i] == loopBreakerShortCircuit {
			results[i] = breaker.shortCircuitResult()
			continue
		}
		if sem != nil {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				results[i] = tools.Result{Text: tools.InterruptedMessage}
				continue
			}
		}
		wg.Add(1)
		go func(idx int, call llm.ToolCall) {
			defer wg.Done()
			if sem != nil {
				defer func() { <-sem }()
			}
			results[idx] = a.tools().Run(ctx, call)
		}(i, tc)
	}
	wg.Wait()

	notes := a.consumeNotes()
	noteText := strings.Join(notes, "\n")

	for i, tc := range calls {
		res := results[i]
		if decisions[i] == loopBreakerShortCircuit {
			breaker.recordShortCircuit(sigs[i])
		} else {
			res.Text = formatToolResultText(ctx, res.Text, noteText)
			breaker.recordResult(sigs[i], res)
		}
		if err := a.keepToolResult(ctx, tc, res.Text); err != nil {
			return err
		}
	}

	return ctx.Err()
}

func formatToolResultText(ctx context.Context, text, noteText string) string {
	if ctx.Err() != nil && !strings.Contains(text, tools.InterruptedMessage) {
		if text == "" {
			text = tools.InterruptedMessage
		} else {
			text = strings.TrimRight(text, "\n") + "\n" + tools.InterruptedMessage
		}
	}
	if noteText != "" {
		if text == "" {
			text = noteText
		} else {
			text = strings.TrimRight(text, "\n") + "\n" + noteText
		}
	}
	return text
}

func (a *Agent) keepToolResult(ctx context.Context, tc llm.ToolCall, text string) error {
	return a.Keep(ctx, llm.Message{
		Role:       llm.RoleTool,
		ToolCallID: tc.ID,
		Name:       tc.Function.Name,
		Content:    text,
	})
}

func (a *Agent) runContinueCommand(ctx context.Context, args string) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := a.hooks().InvokeContext(ctx, core.HookAgentGoOn, func(goCtx context.Context, c *core.Call) (any, error) {
		reason := args
		if len(c.Args) > 0 {
			if s, ok := c.Args[0].(string); ok {
				reason = s
			}
		}
		return nil, a.Continue(goCtx, reason)
	}, args)
	if err != nil {
		return 1, err
	}
	if code, ok := res.(int); ok {
		return code, nil
	}
	return 0, nil
}

func (a *Agent) continueCommand() core.Command {
	return core.Command{
		Name:        "continue",
		Description: "Setzt die Konversation ohne neue Nutzernachricht fort",
		Run:         a.runContinueCommand,
	}
}

// RegisterHooks registriert agent.ready und agent.acquire_idle für atomare Idle/Ready-Serialisierung.
func (a *Agent) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.Before(core.HookAgentReady, -10, a.onAgentReady)
	hooks.Before(core.HookAgentAcquireIdle, -10, a.onAgentAcquireIdle)
}

// RegisterCommands registriert /continue in cmds.
func (a *Agent) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(a.continueCommand())
}

// Register registriert Hooks und Commands des Agent-Loops.
func (a *Agent) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	a.RegisterHooks(hooks)
	a.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte agent-Plugin für die PluginRegistry.
func (a *Agent) Plugin() core.Plugin {
	return core.Plugin{
		Name: "agent",
		Meta: core.PluginMeta{
			Description: "Agent-Loop, System-Prompt-Sections und /continue",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.Before(core.HookAgentReady, -10, a.onAgentReady)
			reg.Before(core.HookAgentAcquireIdle, -10, a.onAgentAcquireIdle)
			reg.RegisterCommand(a.continueCommand())
		},
	}
}
