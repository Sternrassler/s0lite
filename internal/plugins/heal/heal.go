package heal

import (
	"context"
	"errors"
	"strings"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

const (
	// PluginName ist der kanonische Name des gebündelten Heal-Plugins.
	PluginName = "s0lite/heal"
	// ThreeEmptyRepliesErr ist die exakte Fehlermeldung nach 3 leeren Modellantworten in Folge.
	ThreeEmptyRepliesErr = "The model sent three empty replies in a row."

	emptyReplyHint = "Your previous reply was empty (no text and no tool calls). Please respond to the user or invoke the appropriate tool."
)

type healGuardKey struct{}

func withHealGuard(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, healGuardKey{}, true)
}

func isHealGuarded(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(healGuardKey{}).(bool)
	return v
}

// Extension fängt leere Modellantworten (kein Text, 0 Tool-Calls) ab und
// wiederholt bis zu 2x bevor nach 3 leeren Antworten in Folge ein Fehler geliefert wird.
type Extension struct {
	Config *core.Config
	Hooks  *core.HookRegistry
	Client *llm.Client
}

// NewExtension erzeugt eine konfigurierte Heal-Extension.
func NewExtension(cfg *core.Config, hooks *core.HookRegistry, client *llm.Client) *Extension {
	if hooks == nil {
		hooks = core.Hooks
	}
	return &Extension{
		Config: cfg,
		Hooks:  hooks,
		Client: client,
	}
}

func isEmptyResponse(resp llm.Response) bool {
	return strings.TrimSpace(resp.Message.Text()) == "" && len(resp.Message.ToolCalls) == 0
}

func resolveResponseFromCall(call *core.Call, argResp llm.Response) llm.Response {
	if call != nil {
		switch r := call.Result.(type) {
		case llm.Response:
			return r
		case *llm.Response:
			if r != nil {
				return *r
			}
		}
	}
	return argResp
}

func (e *Extension) clientFromCall(call *core.Call) (*llm.Client, error) {
	if call != nil && len(call.Args) > 2 {
		cl, err := core.CallArg[*llm.Client](call, 2)
		if err != nil {
			return nil, err
		}
		if cl != nil {
			return cl, nil
		}
	}
	if e != nil && e.Client != nil {
		return e.Client, nil
	}
	return llm.DefaultClient, nil
}

func (e *Extension) onLLMComplete(call *core.Call, resp llm.Response, req llm.Request) error {
	if call == nil || call.Err != nil {
		return nil
	}
	if isHealGuarded(call.Context) {
		return nil
	}

	effectiveResp := resolveResponseFromCall(call, resp)
	if !isEmptyResponse(effectiveResp) {
		return nil
	}

	client, err := e.clientFromCall(call)
	if err != nil {
		return err
	}
	if client == nil {
		return nil
	}

	ctx := call.Context
	if ctx == nil {
		ctx = context.Background()
	}
	retryCtx := withHealGuard(ctx)

	// 1. Wiederholung: unveränderter Request.
	resp1, err1 := client.Complete(retryCtx, req)
	if err1 != nil {
		return err1
	}
	if !isEmptyResponse(resp1) {
		call.SetResult(resp1)
		return nil
	}

	// 2. Wiederholung: mit temporärer, nicht persistierter User-Hinweis-Nachricht.
	req2 := req
	req2.Messages = append(llm.CloneMessages(req.Messages), llm.Message{
		Role:    "user",
		Content: emptyReplyHint,
	})
	resp2, err2 := client.Complete(retryCtx, req2)
	if err2 != nil {
		return err2
	}
	if !isEmptyResponse(resp2) {
		call.SetResult(resp2)
		return nil
	}

	return errors.New(ThreeEmptyRepliesErr)
}

// RegisterHooks registriert den Hook llm.complete der Heal-Extension.
func (e *Extension) RegisterHooks(hooks *core.HookRegistry) {
	if e == nil || hooks == nil {
		return
	}
	core.AfterTyped2(hooks, "llm.complete", 0, e.onLLMComplete)
}

// Register registriert Hooks der Heal-Extension.
func (e *Extension) Register(hooks *core.HookRegistry, _ *core.CommandRegistry) {
	e.RegisterHooks(hooks)
}

// Plugin liefert das gebündelte Plugin s0lite/heal für die PluginRegistry.
func (e *Extension) Plugin() core.Plugin {
	return core.Plugin{
		Name: PluginName,
		Meta: core.PluginMeta{
			Title:       "Heal",
			Description: "Automatische Wiederholung bei leeren Modellantworten",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			if e == nil {
				return
			}
			core.RegistrarAfterTyped2(reg, "llm.complete", 0, e.onLLMComplete)
		},
	}
}
