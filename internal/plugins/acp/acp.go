package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/tools"
)

const (
	// PluginName ist der kanonische Plugin-Name für das gebündelte ACP-Plugin.
	PluginName = "s0lite/acp"
	// ProtocolVersion ist die unterstützte ACP-Protokollversion.
	ProtocolVersion = 1
)

// RPCError beschreibt einen JSON-RPC-2.0-Fehler.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func (m rpcMessage) hasID() bool {
	trimmed := bytes.TrimSpace(m.ID)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type rpcNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type lineWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (lw *lineWriter) writeJSON(v any) error {
	if lw == nil || lw.w == nil {
		return nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	return lw.writeRawLine(buf.Bytes())
}

func (lw *lineWriter) writeRawLine(raw []byte) error {
	if lw == nil || lw.w == nil {
		return nil
	}
	trimmed := bytes.TrimRight(raw, "\r\n")
	if len(trimmed) == 0 {
		return nil
	}
	buf := make([]byte, len(trimmed)+1)
	copy(buf, trimmed)
	buf[len(trimmed)] = '\n'
	lw.mu.Lock()
	defer lw.mu.Unlock()
	_, err := lw.w.Write(buf)
	return err
}

// Extension stellt den ACP-Router ("acp") und den isolierten ACP-Worker ("acp worker") bereit.
type Extension struct {
	Config         *core.Config
	Hooks          *core.HookRegistry
	Commands       *core.CommandRegistry
	Kernel         *core.Kernel
	Store          *chat.Store
	Session        *extensions.SessionExtension
	UI             *core.UI
	ExecutableFunc func() (string, error)

	workerActive atomic.Bool
	workerCtxMu  sync.Mutex
	workerCtx    context.Context

	promptMu     sync.Mutex
	promptWG     sync.WaitGroup
	notifyMu     sync.Mutex
	activeNotify *lineWriter

	stepSeq     atomic.Uint64
	stepMu      sync.Mutex
	stepCallIDs map[*tools.Step]string
}

// NewExtension erzeugt eine konfigurierte ACP-Extension.
func NewExtension(
	cfg *core.Config,
	hooks *core.HookRegistry,
	cmds *core.CommandRegistry,
	kernel *core.Kernel,
	store *chat.Store,
	session *extensions.SessionExtension,
	ui *core.UI,
) *Extension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if cmds == nil {
		cmds = core.Commands
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &Extension{
		Config:      cfg,
		Hooks:       hooks,
		Commands:    cmds,
		Kernel:      kernel,
		Store:       store,
		Session:     session,
		UI:          ui,
		stepCallIDs: make(map[*tools.Step]string),
	}
}

func (e *Extension) hooks() *core.HookRegistry {
	if e != nil && e.Hooks != nil {
		return e.Hooks
	}
	return core.Hooks
}

func (e *Extension) commands() *core.CommandRegistry {
	if e != nil && e.Commands != nil {
		return e.Commands
	}
	if e != nil && e.Kernel != nil && e.Kernel.Commands != nil {
		return e.Kernel.Commands
	}
	return core.Commands
}

func (e *Extension) ui() *core.UI {
	if e != nil && e.UI != nil {
		return e.UI
	}
	return core.DefaultUI
}

func (e *Extension) config() *core.Config {
	if e != nil && e.Config != nil {
		return e.Config
	}
	if e != nil && e.Kernel != nil && e.Kernel.Config != nil {
		return e.Kernel.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

func commandArgs(ctx context.Context, args string) []string {
	if raw, ok := core.CommandArgsFromContext(ctx); ok {
		return raw
	}
	return strings.Fields(args)
}

func unwrapWriterFile(w io.Writer) (*os.File, bool) {
	for w != nil {
		if f, ok := w.(*os.File); ok {
			return f, true
		}
		unwrapper, ok := w.(interface{ Unwrap() io.Writer })
		if !ok {
			return nil, false
		}
		next := unwrapper.Unwrap()
		if next == w {
			return nil, false
		}
		w = next
	}
	return nil, false
}

// isolateProtocolStdout leitet ui.Stdout sowie FD 1 auf stderr um und liefert
// einen exklusiven Protokoll-Writer für das ursprüngliche stdout.
// ui.Stdout verbleibt bewusst auf stderr, damit nachgelagerte Ausgaben
// (z. B. Store.Farewell) den JSON-RPC-Strom auf stdout niemals verunreinigen.
func isolateProtocolStdout(u *core.UI) (protoOut io.Writer, restoreFD func()) {
	origOut, origErr := u.Writers()
	if origOut == nil {
		origOut = os.Stdout
	}
	if origErr == nil {
		origErr = os.Stderr
	}
	protoOut = origOut
	restoreFD = func() {}

	if outFile, ok := u.StdoutFile(); ok && outFile == os.Stdout {
		outFD := int(outFile.Fd())
		errFD := int(os.Stderr.Fd())
		if errFile, errOk := unwrapWriterFile(origErr); errOk {
			errFD = int(errFile.Fd())
		}
		if errFD != outFD {
			if dupFD, err := syscall.Dup(outFD); err == nil {
				syscall.CloseOnExec(dupFD)
				protoFile := os.NewFile(uintptr(dupFD), "protocol-stdout")
				if dupErr := syscall.Dup3(errFD, outFD, 0); dupErr == nil {
					protoOut = protoFile
					restoreFD = func() {
						_ = syscall.Dup3(dupFD, outFD, 0)
						_ = protoFile.Close()
					}
				} else {
					_ = protoFile.Close()
				}
			}
		}
	}

	u.SwapWriters(origErr, nil)
	return protoOut, restoreFD
}

func (e *Extension) runACPCommand(ctx context.Context, args string) (int, error) {
	fields := commandArgs(ctx, args)
	u := e.ui()
	if u.StdinIsTTY() || u.TTY() {
		return 1, errors.New("acp erfordert nicht-interaktive stdin/stdout-Pipes (kein TTY)")
	}

	if len(fields) == 0 {
		return e.runRouter(ctx)
	}
	if len(fields) == 1 && fields[0] == "worker" {
		return e.runWorker(ctx)
	}
	return 1, fmt.Errorf("unbekannte Argumente für acp: %s", strings.Join(fields, " "))
}

func (e *Extension) acpCommand() core.Command {
	return core.Command{
		Name:        "acp",
		Description: "Startet den Agent Client Protocol v1 JSON-RPC-Server ([worker])",
		Run:         e.runACPCommand,
	}
}

// RegisterHooks registriert die benötigten Worker-Hooks für ACP.
func (e *Extension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.Before("chat.change", 0, e.onChatChange)
	hooks.Before("progress.begin", 0, e.onProgressBegin)
	hooks.Before("session.receive", 0, e.onSessionReceive)
	hooks.After("agent.stream", 0, e.onAgentStream)
	hooks.After("tools.start", 10, e.onToolsStart)
	hooks.After("tools.finish", 10, e.onToolsFinish)
}

// RegisterCommands registriert den Befehl acp.
func (e *Extension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(e.acpCommand())
}

// Register registriert Hooks und Commands der ACP-Extension.
func (e *Extension) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	e.RegisterHooks(hooks)
	e.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte Plugin s0lite/acp für die PluginRegistry.
func (e *Extension) Plugin() core.Plugin {
	return core.Plugin{
		Name: PluginName,
		Meta: core.PluginMeta{
			Title:       "ACP",
			Description: "Agent Client Protocol v1 (JSON-RPC 2.0 Router/Worker, s0lite/acp)",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.Before("chat.change", 0, e.onChatChange)
			reg.Before("progress.begin", 0, e.onProgressBegin)
			reg.Before("session.receive", 0, e.onSessionReceive)
			reg.After("agent.stream", 0, e.onAgentStream)
			reg.After("tools.start", 10, e.onToolsStart)
			reg.After("tools.finish", 10, e.onToolsFinish)
			reg.RegisterCommand(e.acpCommand())
		},
	}
}
