package acp

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/tools"
)

// MethodContext kapselt Kontext, Extension, Request-Felder und Notification-Helfer
// für einen Eintrag in METHODS.
type MethodContext struct {
	Context   context.Context
	Extension *Extension
	Method    string
	ID        json.RawMessage
	Params    json.RawMessage
	Notify    func(method string, params any) error

	connWriter *lineWriter
}

// MethodHandler verarbeitet eine einzelne ACP-JSON-RPC-Methode im Worker.
type MethodHandler func(ctx *MethodContext) (any, error)

var (
	methodsMu sync.RWMutex
	// METHODS bildet JSON-RPC-Methodennamen auf ACP-Worker-Handler ab und ist
	// durch Plugins oder Tests erweiterbar.
	METHODS = map[string]MethodHandler{}
)

func init() {
	METHODS["session/new"] = opened
	METHODS["session/resume"] = opened
	METHODS["session/set_config_option"] = setOption
	METHODS["session/prompt"] = prompt
	METHODS["session/cancel"] = cancel
}

// RegisterMethod registriert oder überschreibt einen ACP-Worker-Handler in METHODS threadsicher.
func RegisterMethod(name string, fn MethodHandler) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || fn == nil {
		return
	}
	methodsMu.Lock()
	METHODS[trimmed] = fn
	methodsMu.Unlock()
}

func lookupMethod(name string) MethodHandler {
	methodsMu.RLock()
	fn := METHODS[strings.TrimSpace(name)]
	methodsMu.RUnlock()
	return fn
}

func (e *Extension) currentWorkerCtx() context.Context {
	e.workerCtxMu.Lock()
	defer e.workerCtxMu.Unlock()
	return e.workerCtx
}

func (e *Extension) setWorkerCtx(ctx context.Context) {
	e.workerCtxMu.Lock()
	e.workerCtx = ctx
	e.workerCtxMu.Unlock()
}

func (e *Extension) setActiveNotify(lw *lineWriter) {
	e.notifyMu.Lock()
	e.activeNotify = lw
	e.notifyMu.Unlock()
}

func (e *Extension) sendSessionUpdate(update map[string]any) {
	if !e.workerActive.Load() || e.Store == nil {
		return
	}
	e.notifyMu.Lock()
	lw := e.activeNotify
	e.notifyMu.Unlock()
	if lw == nil {
		return
	}
	_ = lw.writeJSON(rpcNotification{
		JSONRPC: "2.0",
		Method:  "session/update",
		Params: map[string]any{
			"sessionId": e.Store.ID(),
			"update":    update,
		},
	})
}

func (e *Extension) clearStepIDs() {
	e.stepMu.Lock()
	e.stepCallIDs = make(map[*tools.Step]string)
	e.stepMu.Unlock()
}

func (e *Extension) assignStepCallID(step *tools.Step) string {
	id := fmt.Sprintf("call_%d", e.stepSeq.Add(1))
	if step == nil {
		return id
	}
	e.stepMu.Lock()
	if e.stepCallIDs == nil {
		e.stepCallIDs = make(map[*tools.Step]string)
	}
	e.stepCallIDs[step] = id
	e.stepMu.Unlock()
	return id
}

func (e *Extension) takeStepCallID(step *tools.Step) string {
	if step != nil {
		e.stepMu.Lock()
		id, ok := e.stepCallIDs[step]
		if ok {
			delete(e.stepCallIDs, step)
		}
		e.stepMu.Unlock()
		if ok {
			return id
		}
	}
	return fmt.Sprintf("call_%d", e.stepSeq.Add(1))
}

func (e *Extension) activeProviderAndModel() (provName, modelID string) {
	cfg := e.config()
	if cfg == nil {
		return "", ""
	}
	if v, ok := cfg.Get("provider"); ok {
		if s, ok := v.(string); ok {
			provName = strings.TrimSpace(s)
		}
	}
	if v, ok := cfg.Get("model"); ok {
		switch val := v.(type) {
		case string:
			modelID = strings.TrimSpace(val)
		case map[string]any:
			if name, ok := val["name"].(string); ok {
				modelID = strings.TrimSpace(name)
			}
		}
	}
	if modelID == "" && provName != "" {
		if v, ok := cfg.Get("providers", provName, "model"); ok {
			if s, ok := v.(string); ok {
				modelID = strings.TrimSpace(s)
			}
		}
	}
	return provName, modelID
}

func (e *Extension) configOptions() []map[string]any {
	cfg := e.config()
	provName, modelID := e.activeProviderAndModel()
	currentValue := ""
	if provName != "" && modelID != "" {
		currentValue = provName + "/" + modelID
	}

	seen := make(map[string]struct{})
	var values []string
	addOption := func(v string) {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return
		}
		if _, exists := seen[trimmed]; exists {
			return
		}
		seen[trimmed] = struct{}{}
		values = append(values, trimmed)
	}

	if currentValue != "" {
		addOption(currentValue)
	}
	if cfg != nil {
		for _, p := range llm.ListProviders(cfg) {
			for mKey := range p.Models {
				addOption(p.Name + "/" + mKey)
			}
			if v, ok := cfg.Get("providers", p.Name, "model"); ok {
				if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
					addOption(p.Name + "/" + strings.TrimSpace(s))
				}
			}
		}
	}

	slices.SortFunc(values, cmp.Compare)
	options := make([]map[string]any, 0, len(values))
	for _, val := range values {
		options = append(options, map[string]any{
			"value": val,
			"name":  val,
		})
	}

	return []map[string]any{
		{
			"id":           "model",
			"name":         "Model",
			"category":     "model",
			"type":         "select",
			"currentValue": currentValue,
			"options":      options,
		},
	}
}

func resolveProviderInConfig(cfg *core.Config, input string) (string, bool) {
	if cfg == nil {
		return "", false
	}
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return "", false
	}
	if _, ok := cfg.Provider(trimmed); ok {
		return trimmed, true
	}
	for name := range cfg.Providers() {
		if strings.EqualFold(name, trimmed) {
			return name, true
		}
	}
	return "", false
}

func opened(mctx *MethodContext) (any, error) {
	ext := mctx.Extension
	if ext == nil || ext.Store == nil {
		return nil, &RPCError{Code: -32603, Message: "Worker-Store nicht initialisiert"}
	}
	return map[string]any{
		"sessionId":     ext.Store.ID(),
		"configOptions": ext.configOptions(),
	}, nil
}

func setOption(mctx *MethodContext) (any, error) {
	ext := mctx.Extension
	cfg := ext.config()
	if cfg == nil {
		return nil, &RPCError{Code: -32603, Message: "keine Konfiguration verfügbar"}
	}

	var params struct {
		ConfigID string `json:"configId"`
		OptionID string `json:"optionId"`
		ID       string `json:"id"`
		Value    string `json:"value"`
	}
	if len(bytes.TrimSpace(mctx.Params)) > 0 {
		if err := json.Unmarshal(mctx.Params, &params); err != nil {
			return nil, &RPCError{Code: -32602, Message: fmt.Sprintf("ungültige Parameter: %v", err)}
		}
	}

	optID := strings.TrimSpace(params.ConfigID)
	if optID == "" {
		optID = strings.TrimSpace(params.OptionID)
	}
	if optID == "" {
		optID = strings.TrimSpace(params.ID)
	}
	if optID != "model" {
		return nil, &RPCError{Code: -32602, Message: fmt.Sprintf("unbekannte Konfigurationsoption %q", optID)}
	}

	provInput, modelID, ok := strings.Cut(strings.TrimSpace(params.Value), "/")
	provInput = strings.TrimSpace(provInput)
	modelID = strings.TrimSpace(modelID)
	if !ok || provInput == "" || modelID == "" {
		return nil, &RPCError{Code: -32602, Message: "ungültiges Modellformat, erwartet <provider>/<model-id>"}
	}

	canonicalProv, found := resolveProviderInConfig(cfg, provInput)
	if !found {
		return nil, &RPCError{Code: -32602, Message: fmt.Sprintf("unbekannter Provider %q", provInput)}
	}

	if err := cfg.Save(map[string]any{
		"provider": canonicalProv,
		"model":    modelID,
	}, true); err != nil {
		return nil, &RPCError{Code: -32603, Message: err.Error()}
	}

	return map[string]any{
		"configOptions": ext.configOptions(),
	}, nil
}

func extractPromptText(rawParams json.RawMessage) (string, error) {
	if len(bytes.TrimSpace(rawParams)) == 0 {
		return "", errors.New("Prompt darf nicht leer sein")
	}
	var payload struct {
		Prompt json.RawMessage `json:"prompt"`
		Text   string          `json:"text"`
	}
	if err := json.Unmarshal(rawParams, &payload); err != nil {
		return "", fmt.Errorf("ungültige Prompt-Parameter: %w", err)
	}

	trimmedPrompt := bytes.TrimSpace(payload.Prompt)
	if len(trimmedPrompt) > 0 {
		if trimmedPrompt[0] == '"' {
			var s string
			if err := json.Unmarshal(trimmedPrompt, &s); err != nil {
				return "", fmt.Errorf("ungültiger Prompt-String: %w", err)
			}
			if strings.TrimSpace(s) == "" {
				return "", errors.New("Prompt darf nicht leer sein")
			}
			return s, nil
		}
		if trimmedPrompt[0] == '[' {
			var blocks []struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				Resource *struct {
					Text string `json:"text"`
				} `json:"resource"`
			}
			if err := json.Unmarshal(trimmedPrompt, &blocks); err != nil {
				return "", fmt.Errorf("ungültige Prompt-Blöcke: %w", err)
			}
			var parts []string
			for _, b := range blocks {
				switch b.Type {
				case "text", "":
					if b.Text != "" {
						parts = append(parts, b.Text)
					}
				case "resource":
					if b.Resource != nil && b.Resource.Text != "" {
						parts = append(parts, b.Resource.Text)
					} else if b.Text != "" {
						parts = append(parts, b.Text)
					}
				}
			}
			joined := strings.Join(parts, "\n")
			if strings.TrimSpace(joined) == "" {
				return "", errors.New("Prompt darf nicht leer sein")
			}
			return joined, nil
		}
	}

	if strings.TrimSpace(payload.Text) != "" {
		return payload.Text, nil
	}
	return "", errors.New("Prompt darf nicht leer sein")
}

func prompt(mctx *MethodContext) (any, error) {
	ext := mctx.Extension
	if ext == nil || ext.Kernel == nil {
		return nil, &RPCError{Code: -32603, Message: "Worker-Kernel nicht initialisiert"}
	}

	text, parseErr := extractPromptText(mctx.Params)
	if parseErr != nil {
		return nil, &RPCError{Code: -32602, Message: parseErr.Error()}
	}

	if !ext.promptMu.TryLock() {
		return nil, &RPCError{Code: -32000, Message: "eine Prompt-Ausführung läuft bereits"}
	}
	defer ext.promptMu.Unlock()

	promptCtx := extensions.WithAskingSuppressed(mctx.Context)
	if wCtx := ext.currentWorkerCtx(); wCtx != nil {
		var cancelCtx context.CancelFunc
		promptCtx, cancelCtx = context.WithCancel(promptCtx)
		defer cancelCtx()
		stopWatch := context.AfterFunc(wCtx, cancelCtx)
		defer stopWatch()
	}

	ext.clearStepIDs()
	ext.setActiveNotify(mctx.connWriter)
	defer func() {
		ext.setActiveNotify(nil)
		ext.clearStepIDs()
	}()

	var runErr error
	if strings.HasPrefix(strings.TrimSpace(text), "/") {
		runErr = ext.Kernel.Handle(promptCtx, text)
	} else {
		_, ansErr := ext.Kernel.Answer(promptCtx, text, true)
		if ansErr != nil {
			if promptCtx.Err() != nil {
				runErr = promptCtx.Err()
			} else {
				runErr = ext.Kernel.Handle(promptCtx, text)
			}
		}
	}

	// Notification-Sink explizit vor der finalen JSON-RPC-Antwort schließen,
	// damit kein verspätetes Update nach der Prompt-Antwort gesendet wird.
	ext.setActiveNotify(nil)
	ext.clearStepIDs()

	if runErr == nil {
		return map[string]any{"stopReason": "end_turn"}, nil
	}
	if core.IsTurnCanceled(runErr) || errors.Is(runErr, context.Canceled) {
		return map[string]any{"stopReason": "cancelled"}, nil
	}
	return nil, &RPCError{Code: -32000, Message: runErr.Error()}
}

func cancel(mctx *MethodContext) (any, error) {
	ext := mctx.Extension
	if ext != nil && ext.Kernel != nil {
		ext.Kernel.CancelTurn()
	}
	return map[string]any{}, nil
}

func (e *Extension) onChatChange(_ *core.Call) error {
	if !e.workerActive.Load() {
		return nil
	}
	return errors.New("Chat-Wechsel im ACP-Worker nicht erlaubt")
}

func (e *Extension) onProgressBegin(call *core.Call) error {
	if !e.workerActive.Load() || call == nil {
		return nil
	}
	call.SetResult(false)
	return nil
}

func (e *Extension) onAgentStream(call *core.Call) error {
	if !e.workerActive.Load() || call == nil || len(call.Args) == 0 {
		return nil
	}
	chunk, _ := call.Args[0].(string)
	if chunk == "" {
		return nil
	}
	e.sendSessionUpdate(map[string]any{
		"sessionUpdate": "agent_message_chunk",
		"content": map[string]any{
			"type": "text",
			"text": chunk,
		},
	})
	return nil
}

func resolveToolTitle(call *core.Call) (title string, rawInput map[string]any) {
	if call == nil || len(call.Args) == 0 {
		return "", nil
	}
	step, ok := call.Args[0].(*tools.Step)
	if !ok || step == nil {
		return "", nil
	}
	title = strings.TrimSpace(step.Title)
	if len(call.Args) > 2 {
		if args, ok := call.Args[2].(map[string]any); ok {
			rawInput = args
			if step.Tool == "terminal" && (title == "" || title == step.Tool) {
				if cmd, ok := args["command"].(string); ok && strings.TrimSpace(cmd) != "" {
					title = strings.Join(strings.Fields(cmd), " ")
				}
			}
		}
	}
	if title == "" {
		title = step.Tool
	}
	return title, rawInput
}

func (e *Extension) onToolsStart(call *core.Call) error {
	if !e.workerActive.Load() || call == nil || len(call.Args) == 0 {
		return nil
	}
	step, ok := call.Args[0].(*tools.Step)
	if !ok || step == nil {
		return nil
	}
	callID := e.assignStepCallID(step)
	title, rawInput := resolveToolTitle(call)
	kind := "other"
	if step.Tool == "terminal" {
		kind = "execute"
	}
	update := map[string]any{
		"sessionUpdate": "tool_call",
		"toolCallId":    callID,
		"title":         title,
		"kind":          kind,
		"status":        "in_progress",
	}
	if len(rawInput) > 0 {
		update["rawInput"] = rawInput
	}
	e.sendSessionUpdate(update)
	return nil
}

func (e *Extension) onToolsFinish(call *core.Call) error {
	if !e.workerActive.Load() || call == nil || len(call.Args) == 0 {
		return nil
	}
	step, ok := call.Args[0].(*tools.Step)
	if !ok || step == nil {
		return nil
	}
	callID := e.takeStepCallID(step)
	status := "completed"
	if step.OK != nil && !*step.OK {
		status = "failed"
	}
	update := map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    callID,
		"status":        status,
	}
	if step.Output != "" {
		update["content"] = []map[string]any{
			{
				"type":    "content",
				"content": map[string]any{
					"type": "text",
					"text": step.Output,
				},
			},
		}
		update["rawOutput"] = step.Output
	}
	e.sendSessionUpdate(update)
	return nil
}

func (e *Extension) onSessionReceive(call *core.Call) error {
	if !e.workerActive.Load() || call == nil || len(call.Args) == 0 {
		return nil
	}
	raw, ok := call.Args[0].(map[string]any)
	if !ok || raw == nil {
		return nil
	}
	msgType, _ := raw["type"].(string)
	if msgType != "acp" {
		return nil
	}

	call.SetResult(extensions.SessionResponse{OK: true, Code: 0})

	var connOut io.Writer
	if len(call.Args) > 1 {
		if w, ok := call.Args[1].(io.Writer); ok {
			connOut = w
		}
	}
	lw := &lineWriter{w: connOut}

	msgRaw, exists := raw["message"]
	if !exists || msgRaw == nil {
		sendRPCError(lw, nil, -32600, "Invalid Request: message fehlt")
		return nil
	}
	msgBytes, err := json.Marshal(msgRaw)
	if err != nil {
		sendRPCError(lw, nil, -32700, fmt.Sprintf("Parse error: %v", err))
		return nil
	}
	var msg rpcMessage
	if err := json.Unmarshal(msgBytes, &msg); err != nil {
		sendRPCError(lw, nil, -32700, fmt.Sprintf("Parse error: %v", err))
		return nil
	}
	if strings.TrimSpace(msg.Method) == "" {
		if msg.hasID() {
			sendRPCError(lw, msg.ID, -32600, "Invalid Request: method fehlt")
		}
		return nil
	}

	handler := lookupMethod(msg.Method)
	if handler == nil {
		if msg.hasID() {
			sendRPCError(lw, msg.ID, -32601, fmt.Sprintf("Method not found: %s", msg.Method))
		}
		return nil
	}

	e.promptWG.Add(1)
	defer e.promptWG.Done()

	reqCtx := call.Context
	if reqCtx == nil {
		reqCtx = context.Background()
	}
	mctx := &MethodContext{
		Context:    reqCtx,
		Extension:  e,
		Method:     msg.Method,
		ID:         msg.ID,
		Params:     msg.Params,
		connWriter: lw,
		Notify: func(method string, params any) error {
			return lw.writeJSON(rpcNotification{
				JSONRPC: "2.0",
				Method:  method,
				Params:  params,
			})
		},
	}

	res, runErr := handler(mctx)
	if !msg.hasID() {
		return nil
	}
	if runErr != nil {
		var rpcErr *RPCError
		if !errors.As(runErr, &rpcErr) || rpcErr == nil {
			rpcErr = &RPCError{Code: -32000, Message: runErr.Error()}
		}
		_ = lw.writeJSON(rpcResponse{
			JSONRPC: "2.0",
			ID:      msg.ID,
			Error:   rpcErr,
		})
		return nil
	}
	if res == nil {
		res = map[string]any{}
	}
	_ = lw.writeJSON(rpcResponse{
		JSONRPC: "2.0",
		ID:      msg.ID,
		Result:  res,
	})
	return nil
}

func (e *Extension) runWorker(ctx context.Context) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if e.Kernel == nil || e.Store == nil {
		return 1, errors.New("acp worker erfordert initialisierten Kernel und Chat-Store")
	}

	u := e.ui()
	protoOut, restoreFD := isolateProtocolStdout(u)
	defer restoreFD()

	if e.Session != nil {
		if err := e.Session.Claim(e.Store.ID()); err != nil {
			return 1, err
		}
	}

	workerCtx, workerCancel := context.WithCancel(ctx)
	defer workerCancel()
	e.setWorkerCtx(workerCtx)
	defer e.setWorkerCtx(nil)

	e.workerActive.Store(true)
	defer e.workerActive.Store(false)

	if _, err := io.WriteString(protoOut, e.Store.ID()+"\n"); err != nil {
		return 1, err
	}

	for {
		_, err := u.ReadLine(workerCtx)
		if err != nil {
			break
		}
	}

	workerCancel()
	e.Kernel.CancelTurn()
	e.promptWG.Wait()
	if e.Session != nil {
		e.Session.Close()
	}
	return 0, nil
}
