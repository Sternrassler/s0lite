package pipe

import (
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
	Session  *extensions.SessionExtension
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
		Config:   cfg,
		Hooks:    hooks,
		Commands: cmds,
		Kernel:   kernel,
		Store:    store,
		Session:  session,
		UI:       ui,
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

func (e *Extension) onAgentStream(call *core.Call) error {
	if !e.active.Load() || call == nil || len(call.Args) == 0 {
		return nil
	}
	chunk, _ := call.Args[0].(string)
	if chunk == "" {
		return nil
	}
	e.emit(struct {
		Delta string `json:"delta"`
	}{Delta: chunk})
	return nil
}

func (e *Extension) onAgentSay(call *core.Call) error {
	if !e.active.Load() || call == nil || len(call.Args) == 0 {
		return nil
	}
	text, _ := call.Args[0].(string)
	if text == "" {
		return nil
	}
	e.emit(struct {
		Assistant string `json:"assistant"`
	}{Assistant: text})
	return nil
}

func resolveToolTitle(call *core.Call) string {
	if call == nil || len(call.Args) == 0 {
		return ""
	}
	step, ok := call.Args[0].(*tools.Step)
	if !ok || step == nil {
		return ""
	}
	title := strings.TrimSpace(step.Title)
	if step.Tool == "terminal" && (title == "" || title == step.Tool) && len(call.Args) > 2 {
		if args, ok := call.Args[2].(map[string]any); ok {
			if cmd, ok := args["command"].(string); ok && strings.TrimSpace(cmd) != "" {
				title = strings.Join(strings.Fields(cmd), " ")
			}
		}
	}
	if title == "" {
		title = step.Tool
	}
	return title
}

func (e *Extension) onToolsStart(call *core.Call) error {
	if !e.active.Load() {
		return nil
	}
	title := resolveToolTitle(call)
	if title == "" {
		return nil
	}
	e.emit(struct {
		Tool string `json:"tool"`
	}{Tool: title})
	return nil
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
// ui.Stdout verbleibt bewusst auf stderr, damit auch nachgelagerte Ausgaben
// (z. B. Store.Farewell) den Protokollstrom nicht verschmutzen.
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

func commandArgs(ctx context.Context, args string) []string {
	if raw, ok := core.CommandArgsFromContext(ctx); ok {
		return raw
	}
	return strings.Fields(args)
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
	cmdCtx := extensions.WithAskingSuppressed(baseCtx)
	code, err := e.commands().Run(cmdCtx, trimmed)
	if err != nil {
		if code == 0 {
			code = 1
		}
		return pipeReceipt{Code: code, Error: err.Error()}
	}
	return pipeReceipt{Code: code}
}

func (e *Extension) runPipeCommand(ctx context.Context, args string) (int, error) {
	fields := commandArgs(ctx, args)
	u := e.ui()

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

	protoOut, restoreFD := isolateProtocolStdout(u)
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

	lineCh := make(chan pipeLine)
	go func() {
		defer close(lineCh)
		for {
			line, err := u.ReadLine(readerCtx)
			select {
			case lineCh <- pipeLine{text: line, err: err}:
			case <-readerCtx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()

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
			if turnErr != nil {
				_ = jw.send(struct {
					Error string `json:"error"`
				}{Error: turnErr.Error()})
			} else {
				_ = jw.send(struct {
					Done bool `json:"done"`
				}{Done: true})
			}
			return 0, nil

		case item, ok := <-lineCh:
			if !ok {
				lineCh = nil
				if !messageSeen {
					_ = jw.send(struct {
						Done bool `json:"done"`
					}{Done: true})
					return 0, nil
				}
				continue
			}
			if item.err != nil {
				if errors.Is(item.err, io.EOF) {
					lineCh = nil
					if !messageSeen {
						_ = jw.send(struct {
							Done bool `json:"done"`
						}{Done: true})
						return 0, nil
					}
					continue
				}
				if errors.Is(item.err, context.Canceled) && ctx.Err() != nil {
					if !messageSeen {
						_ = jw.send(struct {
							Error string `json:"error"`
						}{Error: ctx.Err().Error()})
						return 0, nil
					}
					lineCh = nil
					continue
				}
				_ = jw.send(struct {
					Error string `json:"error"`
				}{Error: item.err.Error()})
				if !messageSeen {
					return 0, nil
				}
				lineCh = nil
				continue
			}

			trimmed := strings.TrimSpace(item.text)
			if trimmed == "" {
				continue
			}

			var in pipeInput
			if err := json.Unmarshal([]byte(trimmed), &in); err != nil {
				_ = jw.send(pipeReceipt{Code: 1, Error: fmt.Sprintf("ungültige JSON-Zeile: %v", err)})
				continue
			}
			if in.Message != nil && in.Command != nil {
				_ = jw.send(pipeReceipt{Code: 1, Error: "message und command dürfen nicht in derselben Zeile stehen"})
				continue
			}
			if in.Message == nil && in.Command == nil {
				_ = jw.send(pipeReceipt{Code: 1, Error: `erwartet {"message":...} oder {"command":...}`})
				continue
			}

			if in.Command != nil {
				receipt := e.runSessionCommand(ctx, *in.Command)
				_ = jw.send(receipt)
				continue
			}

			msgText := *in.Message
			if strings.TrimSpace(msgText) == "" {
				_ = jw.send(pipeReceipt{Code: 1, Error: "Nachricht darf nicht leer sein"})
				continue
			}
			if messageSeen {
				_ = jw.send(pipeReceipt{Code: 1, Error: "Nachricht wurde bereits gesendet"})
				continue
			}

			messageSeen = true
			turnDone = make(chan error, 1)
			startedCh := e.prepareTurnStartSignal()
			turnWG.Add(1)
			go func(text string) {
				defer turnWG.Done()
				defer e.signalTurnStarted()
				baseCtx, cleanup := detachedCommandContext(ctx)
				defer cleanup()
				turnCtx := extensions.WithAskingSuppressed(baseCtx)
				turnDone <- e.Kernel.Handle(turnCtx, text)
			}(msgText)
			<-startedCh

		case <-ctx.Done():
			if !messageSeen {
				_ = jw.send(struct {
					Error string `json:"error"`
				}{Error: ctx.Err().Error()})
				return 0, nil
			}
			turnErr := <-turnDone
			turnWG.Wait()
			if turnErr != nil {
				_ = jw.send(struct {
					Error string `json:"error"`
				}{Error: turnErr.Error()})
			} else {
				_ = jw.send(struct {
					Done bool `json:"done"`
				}{Done: true})
			}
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

// RegisterHooks registriert die benötigten Lebenszyklus- und Stream-Hooks für pipe.
func (e *Extension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.Before("progress.begin", 0, e.onProgressBegin)
	hooks.Before("kernel.message", -100, e.onBeforeKernelMessage)
	hooks.After("agent.stream", 0, e.onAgentStream)
	hooks.After("agent.say", 0, e.onAgentSay)
	hooks.After("tools.start", 10, e.onToolsStart)
}

// RegisterCommands registriert den Befehl pipe.
func (e *Extension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(e.pipeCommand())
}

// Register registriert Hooks und Commands der Pipe-Extension.
func (e *Extension) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	e.RegisterHooks(hooks)
	e.RegisterCommands(cmds)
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
			reg.Before("progress.begin", 0, e.onProgressBegin)
			reg.Before("kernel.message", -100, e.onBeforeKernelMessage)
			reg.After("agent.stream", 0, e.onAgentStream)
			reg.After("agent.say", 0, e.onAgentSay)
			reg.After("tools.start", 10, e.onToolsStart)
			reg.RegisterCommand(e.pipeCommand())
		},
	}
}
