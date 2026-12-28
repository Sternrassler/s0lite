package pipe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/tools"
)

const (
	// PluginName ist der kanonische Plugin-Name für das gebündelte Pipe-Plugin.
	PluginName = "s0lite/pipe"
	// CheckBanner ist die Protokollkennung für "pipe --check".
	CheckBanner = "s0lite pipe 1"
)

// Extension stellt den steuerbaren JSON-Lines-Turn-Befehl "pipe" bereit.
type Extension struct {
	Config   *core.Config
	Hooks    *core.HookRegistry
	Commands *core.CommandRegistry
	Kernel   *core.Kernel
	Store    *chat.Store
	Session  core.SessionPort
	UI       *core.UI

	active atomic.Bool

	writerMu sync.Mutex
	writer   *jsonlWriter

	startMu     sync.Mutex
	startOnce   sync.Once
	turnStarted chan struct{}
}

// NewExtension erzeugt eine konfigurierte Pipe-Extension.
func NewExtension(
	cfg *core.Config,
	hooks *core.HookRegistry,
	cmds *core.CommandRegistry,
	kernel *core.Kernel,
	store *chat.Store,
	session core.SessionPort,
	ui *core.UI,
) *Extension {
	if hooks == nil {
		hooks = core.NewHookRegistry()
	}
	if cmds == nil {
		cmds = core.NewCommandRegistry()
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &Extension{
		Config:   cfg,
		Hooks:    hooks,
		Commands: cmds,
		Kernel:   kernel,
		Store:    store,
		Session:  session,
		UI:       ui,
	}
}

func (e *Extension) commands() *core.CommandRegistry {
	if e != nil && e.Commands != nil {
		return e.Commands
	}
	if e != nil && e.Kernel != nil && e.Kernel.Commands != nil {
		return e.Kernel.Commands
	}
	return nil
}

type jsonlWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (jw *jsonlWriter) send(v any) error {
	if jw == nil || jw.w == nil {
		return nil
	}
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	jw.mu.Lock()
	defer jw.mu.Unlock()
	_, err := io.WriteString(jw.w, buf.String())
	return err
}

func (e *Extension) currentWriter() *jsonlWriter {
	e.writerMu.Lock()
	defer e.writerMu.Unlock()
	return e.writer
}

func (e *Extension) setWriter(jw *jsonlWriter) {
	e.writerMu.Lock()
	e.writer = jw
	e.writerMu.Unlock()
}

func (e *Extension) emit(v any) {
	if !e.active.Load() {
		return
	}
	if jw := e.currentWriter(); jw != nil {
		_ = jw.send(v)
	}
}

func (e *Extension) prepareTurnStartSignal() chan struct{} {
	e.startMu.Lock()
	defer e.startMu.Unlock()
	ch := make(chan struct{})
	e.turnStarted = ch
	e.startOnce = sync.Once{}
	return ch
}

func (e *Extension) signalTurnStarted() {
	e.startMu.Lock()
	ch := e.turnStarted
	e.startMu.Unlock()
	if ch != nil {
		e.startOnce.Do(func() {
			close(ch)
		})
	}
}

func (e *Extension) onProgressBegin(call *core.Call) error {
	if !e.active.Load() || call == nil {
		return nil
	}
	call.SetResult(false)
	return nil
}

func (e *Extension) onBeforeKernelMessage(_ *core.Call) error {
	if e.active.Load() {
		e.signalTurnStarted()
	}
	return nil
}

func (e *Extension) emitStringArg(call *core.Call, build func(string) any) error {
	if !e.active.Load() || call == nil || len(call.Args) == 0 {
		return nil
	}
	text, _ := call.Args[0].(string)
	if text == "" {
		return nil
	}
	e.emit(build(text))
	return nil
}

func (e *Extension) onAgentStream(call *core.Call) error {
	return e.emitStringArg(call, func(chunk string) any {
		return struct {
			Delta string `json:"delta"`
		}{Delta: chunk}
	})
}

func (e *Extension) onAgentSay(call *core.Call) error {
	return e.emitStringArg(call, func(text string) any {
		return struct {
			Assistant string `json:"assistant"`
		}{Assistant: text}
	})
}

func (e *Extension) onToolsStart(call *core.Call) error {
	if !e.active.Load() {
		return nil
	}
	title, _ := tools.ResolveStepTitle(call)
	if title == "" {
		return nil
	}
	e.emit(struct {
		Tool string `json:"tool"`
	}{Tool: title})
	return nil
}

type pipeInput struct {
	Message *string `json:"message"`
	Command *string `json:"command"`
}

type pipeReceipt struct {
	Code  int    `json:"code"`
	Error string `json:"error,omitempty"`
}

type pipeLine struct {
	text string
	err  error
}

// detachedCommandContext erzeugt einen von parent-Cancellation abhängigen Kontext
// ohne geerbte CLI-Argv-Werte (z. B. CommandArgsFromContext des äußeren pipe-Befehls),
// damit Session-Kommandos wie /reasoning high oder /message <text> ihre eigenen
// Argumente korrekt auswerten.
func detachedCommandContext(parent context.Context) (context.Context, func()) {
	child, cancel := context.WithCancel(context.Background())
	if parent == nil {
		return child, cancel
	}
	if parent.Err() != nil {
		cancel()
		return child, cancel
	}
	stop := context.AfterFunc(parent, cancel)
	return child, func() {
		stop()
		cancel()
	}
}

func (e *Extension) runSessionCommand(ctx context.Context, cmdText string) pipeReceipt {
	trimmed := strings.TrimSpace(cmdText)
	if trimmed == "" {
		return pipeReceipt{Code: 1, Error: "Kommando darf nicht leer sein"}
	}
	if !strings.HasPrefix(trimmed, "/") {
		return pipeReceipt{Code: 1, Error: "Session-Kommando muss mit / beginnen"}
	}
	baseCtx, cleanup := detachedCommandContext(ctx)
	defer cleanup()
	cmdCtx := core.WithAskingSuppressed(baseCtx)
	code, err := e.commands().Run(cmdCtx, trimmed)
	if err != nil {
		if code == 0 {
			code = 1
		}
		return pipeReceipt{Code: code, Error: err.Error()}
	}
	return pipeReceipt{Code: code}
}

func sendPipeDone(jw *jsonlWriter) {
	_ = jw.send(struct {
		Done bool `json:"done"`
	}{Done: true})
}

func sendPipeError(jw *jsonlWriter, msg string) {
	_ = jw.send(struct {
		Error string `json:"error"`
	}{Error: msg})
}

func sendPipeTurnResult(jw *jsonlWriter, turnErr error) {
	if turnErr != nil {
		sendPipeError(jw, turnErr.Error())
		return
	}
	sendPipeDone(jw)
}

func startPipeLineReader(ctx context.Context, u *core.UI) <-chan pipeLine {
	lineCh := make(chan pipeLine)
	go func() {
		defer close(lineCh)
		for {
			line, err := u.ReadLine(ctx)
			select {
			case lineCh <- pipeLine{text: line, err: err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return lineCh
}

func parsePipeInputLine(raw string) (pipeInput, string) {
	var in pipeInput
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		return pipeInput{}, fmt.Sprintf("ungültige JSON-Zeile: %v", err)
	}
	if in.Message != nil && in.Command != nil {
		return pipeInput{}, "message und command dürfen nicht in derselben Zeile stehen"
	}
	if in.Message == nil && in.Command == nil {
		return pipeInput{}, `erwartet {"message":...} oder {"command":...}`
	}
	return in, ""
}

func handlePipeReadError(ctx context.Context, jw *jsonlWriter, err error, messageSeen bool) (done bool) {
	if errors.Is(err, io.EOF) {
		if !messageSeen {
			sendPipeDone(jw)
			return true
		}
		return false
	}
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		if !messageSeen {
			sendPipeError(jw, ctx.Err().Error())
			return true
		}
		return false
	}
	sendPipeError(jw, err.Error())
	return !messageSeen
}

func (e *Extension) startPipeTurn(ctx context.Context, msgText string, turnWG *sync.WaitGroup) chan error {
	turnDone := make(chan error, 1)
	startedCh := e.prepareTurnStartSignal()
	turnWG.Add(1)
	go func(text string) {
		defer turnWG.Done()
		defer e.signalTurnStarted()
		baseCtx, cleanup := detachedCommandContext(ctx)
		defer cleanup()
		turnCtx := core.WithAskingSuppressed(baseCtx)
		turnDone <- e.Kernel.Handle(turnCtx, text)
	}(msgText)
	<-startedCh
	return turnDone
}

func (e *Extension) runPipeCommand(ctx context.Context, args string) (int, error) {
	fields := core.CommandArgs(ctx, args)
	u := core.ResolveUI(e.UI)

	if len(fields) == 1 && fields[0] == "--check" {
		u.Write(CheckBanner+"\n", core.WriteOptions{})
		return 0, nil
	}
	if len(fields) > 0 {
		return 1, fmt.Errorf("unbekannte Argumente für pipe: %s", strings.Join(fields, " "))
	}
	if u.StdinIsTTY() || u.TTY() {
		return 1, errors.New("pipe erfordert nicht-interaktive stdin/stdout-Pipes (kein TTY)")
	}
	if e.Kernel == nil || e.Store == nil {
		return 1, errors.New("pipe erfordert initialisierten Kernel und Chat-Store")
	}
	if e.Session != nil {
		if err := e.Session.Claim(e.Store.ID()); err != nil {
			return 1, err
		}
	}

	protoOut, restoreFD := core.IsolateProtocolStdout(u)
	defer restoreFD()

	jw := &jsonlWriter{w: protoOut}
	e.setWriter(jw)
	e.active.Store(true)
	defer func() {
		e.active.Store(false)
		e.setWriter(nil)
	}()

	if err := jw.send(struct {
		Session string `json:"session"`
	}{Session: e.Store.ID()}); err != nil {
		return 1, err
	}

	readerCtx, readerCancel := context.WithCancel(ctx)
	defer readerCancel()
	lineCh := startPipeLineReader(readerCtx, u)

	var (
		messageSeen bool
		turnDone    chan error
		turnWG      sync.WaitGroup
	)
	defer turnWG.Wait()

	for {
		select {
		case turnErr := <-turnDone:
			readerCancel()
			turnWG.Wait()
			sendPipeTurnResult(jw, turnErr)
			return 0, nil

		case item, ok := <-lineCh:
			if !ok {
				lineCh = nil
				if !messageSeen {
					sendPipeDone(jw)
					return 0, nil
				}
				continue
			}
			if item.err != nil {
				if handlePipeReadError(ctx, jw, item.err, messageSeen) {
					return 0, nil
				}
				lineCh = nil
				continue
			}
			trimmed := strings.TrimSpace(item.text)
			if trimmed == "" {
				continue
			}
			in, parseErr := parsePipeInputLine(trimmed)
			if parseErr != "" {
				_ = jw.send(pipeReceipt{Code: 1, Error: parseErr})
				continue
			}
			if in.Command != nil {
				_ = jw.send(e.runSessionCommand(ctx, *in.Command))
				continue
			}
			if strings.TrimSpace(*in.Message) == "" {
				_ = jw.send(pipeReceipt{Code: 1, Error: "Nachricht darf nicht leer sein"})
				continue
			}
			if messageSeen {
				_ = jw.send(pipeReceipt{Code: 1, Error: "Nachricht wurde bereits gesendet"})
				continue
			}
			messageSeen = true
			turnDone = e.startPipeTurn(ctx, *in.Message, &turnWG)

		case <-ctx.Done():
			if !messageSeen {
				sendPipeError(jw, ctx.Err().Error())
				return 0, nil
			}
			turnErr := <-turnDone
			turnWG.Wait()
			sendPipeTurnResult(jw, turnErr)
			return 0, nil
		}
	}
}

func (e *Extension) pipeCommand() core.Command {
	return core.Command{
		Name:        "pipe",
		Description: "Führt einen steuerbaren Turn als UTF-8 JSON-Lines über stdin/stdout aus (--check)",
		Options: map[string]string{
			"--check": "Gibt Protokollkennung und Version aus",
		},
		Run: e.runPipeCommand,
	}
}

// Plugin liefert das gebündelte Plugin s0lite/pipe für die PluginRegistry.
func (e *Extension) Plugin() core.Plugin {
	return core.Plugin{
		Name: PluginName,
		Meta: core.PluginMeta{
			Title:       "Pipe",
			Description: "Steuerbares JSON-Lines-Turn-Protokoll (s0lite/pipe)",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.Before(core.HookProgressBegin, 0, e.onProgressBegin)
			reg.Before(core.HookKernelMessage, -100, e.onBeforeKernelMessage)
			reg.After(core.HookAgentStream, 0, e.onAgentStream)
			reg.After(core.HookAgentSay, 0, e.onAgentSay)
			reg.After(core.HookToolsStart, 10, e.onToolsStart)
			reg.RegisterCommand(e.pipeCommand())
		},
	}
}
