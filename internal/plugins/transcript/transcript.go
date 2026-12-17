package transcript

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/tools"
)

const (
	// PluginName ist der kanonische Name des gebündelten Transcript-Plugins.
	PluginName = "s0lite/transcript"
	// TimeExtraKey speichert den lokalen Zeitstempel in Message.Extras.
	TimeExtraKey = "transcript.time"
	// ReasoningExtraKey enthält das Modell-Reasoning aus llm.Client.
	ReasoningExtraKey = "llm.reasoning"
	// TimeFormat ist das lokale Zeitstempel-Format YYYY-MM-DD HH:MM:SS.
	TimeFormat = "2006-01-02 15:04:05"
)

// Extension stempelt Nachrichten mit lokalen Zeitstempeln, rendert vollständige
// Transkripte inklusive Thinking und Tool-Calls und stellt den interaktiven Viewer (/transcript) bereit.
type Extension struct {
	Config *core.Config
	Hooks  *core.HookRegistry
	Store  *chat.Store
	Input  *extensions.InputExtension
	UI     *core.UI
	Now    func() time.Time

	mu             sync.Mutex
	viewing        bool
	bufferedOutput []string
}

// NewExtension erzeugt eine konfigurierte Transcript-Extension.
func NewExtension(
	cfg *core.Config,
	hooks *core.HookRegistry,
	store *chat.Store,
	inp *extensions.InputExtension,
	ui *core.UI,
) *Extension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &Extension{
		Config: cfg,
		Hooks:  hooks,
		Store:  store,
		Input:  inp,
		UI:     ui,
		Now:    time.Now,
	}
}

func (e *Extension) hooks() *core.HookRegistry {
	if e != nil && e.Hooks != nil {
		return e.Hooks
	}
	return core.Hooks
}

func (e *Extension) ui() *core.UI {
	if e != nil && e.UI != nil {
		return e.UI
	}
	return core.DefaultUI
}

func (e *Extension) now() time.Time {
	if e != nil && e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// BufferedOutput liefert eine Kopie des während einer aktiven Viewer-Sitzung
// gepufferten Turn-Outputs (hauptsächlich zur Verifikation in Tests).
func (e *Extension) BufferedOutput() []string {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.bufferedOutput...)
}

func (e *Extension) stampMessages(msgs []llm.Message) []llm.Message {
	if len(msgs) == 0 {
		return msgs
	}
	ts := e.now().Local().Format(TimeFormat)
	out := llm.CloneMessages(msgs)
	for i := range out {
		if out[i].Extras == nil {
			out[i].Extras = map[string]any{TimeExtraKey: ts}
			continue
		}
		if cur, ok := out[i].Extras[TimeExtraKey].(string); !ok || strings.TrimSpace(cur) == "" {
			out[i].Extras[TimeExtraKey] = ts
		}
	}
	return out
}

func (e *Extension) onBeforeMessages(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	switch v := call.Args[0].(type) {
	case []llm.Message:
		call.Args[0] = e.stampMessages(v)
	case llm.Message:
		stamped := e.stampMessages([]llm.Message{v})
		call.Args[0] = stamped[0]
	}
	return nil
}

func (e *Extension) onAfterKeep(call *core.Call) error {
	if call == nil || call.Err != nil {
		return nil
	}
	e.mu.Lock()
	isViewing := e.viewing
	e.mu.Unlock()
	if !isViewing {
		return nil
	}

	var kept []llm.Message
	switch v := call.Result.(type) {
	case []llm.Message:
		kept = v
	case llm.Message:
		kept = []llm.Message{v}
	default:
		if len(call.Args) > 0 {
			switch a := call.Args[0].(type) {
			case []llm.Message:
				kept = a
			case llm.Message:
				kept = []llm.Message{a}
			}
		}
	}
	if len(kept) == 0 {
		return nil
	}

	var b strings.Builder
	for _, msg := range kept {
		sec := e.formatMessage(msg)
		if sec == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(sec)
	}
	if b.Len() > 0 {
		e.ui().Write(b.String(), core.WriteOptions{Raw: true})
	}
	return nil
}

func (e *Extension) onProgressBegin(call *core.Call) error {
	if call == nil {
		return nil
	}
	e.mu.Lock()
	isViewing := e.viewing
	e.mu.Unlock()
	if isViewing {
		call.SetResult(false)
	}
	return nil
}

func (e *Extension) onBeforeStream(call *core.Call) error {
	if call == nil {
		return nil
	}
	e.mu.Lock()
	isViewing := e.viewing
	if isViewing && len(call.Args) > 0 {
		if chunk, ok := call.Args[0].(string); ok && chunk != "" {
			e.bufferedOutput = append(e.bufferedOutput, chunk)
		}
	}
	e.mu.Unlock()
	if isViewing {
		call.SetResult(nil)
	}
	return nil
}

func (e *Extension) onBeforeSay(call *core.Call) error {
	if call == nil {
		return nil
	}
	e.mu.Lock()
	isViewing := e.viewing
	if isViewing && len(call.Args) > 0 {
		if text, ok := call.Args[0].(string); ok && text != "" {
			e.bufferedOutput = append(e.bufferedOutput, text)
		}
	}
	e.mu.Unlock()
	return nil
}

// sanitizeControl normalisiert Zeilenenden und macht sämtliche Terminal-Steuerzeichen
// (außer \n) wie tools.Flat sichtbar (^C, \x1b usw.).
func sanitizeControl(text string) string {
	if text == "" {
		return ""
	}
	normalized := strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	var b strings.Builder
	b.Grow(len(normalized))
	for _, r := range normalized {
		switch {
		case r == '\n':
			b.WriteByte('\n')
		case r == '\t':
			b.WriteString("    ")
		case r >= 0x01 && r <= 0x1a:
			b.WriteByte('^')
			b.WriteByte(byte('A' + r - 1))
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			_, _ = fmt.Fprintf(&b, `\x%02x`, r)
		case unicode.IsControl(r):
			if r <= 0xff {
				_, _ = fmt.Fprintf(&b, `\x%02x`, r)
			} else {
				_, _ = fmt.Fprintf(&b, `\u%04x`, r)
			}
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func formatHeader(u *core.UI, title, color, ts string) string {
	head := u.Paint(tools.Flat(title), color, true)
	if cleanTS := tools.Flat(ts); cleanTS != "" {
		return head + "  " + u.Paint(cleanTS, "muted", false)
	}
	return head
}

func formatToolArgs(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err == nil && obj != nil {
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		lines := make([]string, 0, len(keys))
		for _, k := range keys {
			var valStr string
			switch v := obj[k].(type) {
			case string:
				valStr = v
			default:
				if encoded, encErr := json.Marshal(v); encErr == nil {
					valStr = string(encoded)
				} else {
					valStr = fmt.Sprint(v)
				}
			}
			lines = append(lines, fmt.Sprintf("  %s: %s", tools.Flat(k), tools.Flat(valStr)))
		}
		return lines
	}
	return []string{"  " + tools.Flat(trimmed)}
}

func (e *Extension) formatMessage(msg llm.Message) string {
	if msg.Role == "system" {
		return ""
	}
	u := e.ui()
	ts, _ := msg.Extras[TimeExtraKey].(string)
	var b strings.Builder

	writeBlock := func(header, body string) {
		b.WriteString(header)
		b.WriteByte('\n')
		if body != "" {
			b.WriteString(strings.TrimRight(body, "\n"))
			b.WriteByte('\n')
		}
		b.WriteByte('\n')
	}

	switch msg.Role {
	case "user":
		var bodyParts []string
		if txt := sanitizeControl(msg.Text()); strings.TrimSpace(txt) != "" {
			bodyParts = append(bodyParts, txt)
		}
		for _, p := range msg.Parts() {
			if p.Type == "image_url" && p.ImageURL != nil {
				url := p.ImageURL.URL
				if strings.HasPrefix(url, "data:") {
					bodyParts = append(bodyParts, "[image]")
				} else {
					bodyParts = append(bodyParts, "[image: "+tools.Flat(url)+"]")
				}
			}
		}
		writeBlock(formatHeader(u, "User", "highlight", ts), strings.Join(bodyParts, "\n"))

	case "assistant":
		if reasoning, _ := msg.Extras[ReasoningExtraKey].(string); strings.TrimSpace(reasoning) != "" {
			cleanReasoning := u.Paint(sanitizeControl(reasoning), "muted", false)
			writeBlock(formatHeader(u, "Thinking", "purple", ts), cleanReasoning)
		}
		if txt := msg.Text(); strings.TrimSpace(txt) != "" {
			writeBlock(formatHeader(u, "Assistant", "success", ts), sanitizeControl(txt))
		}
		for _, tc := range msg.ToolCalls {
			header := formatHeader(u, "Tool call: "+tools.Flat(tc.Function.Name), "blue", ts)
			argLines := formatToolArgs(tc.Function.Arguments)
			writeBlock(header, strings.Join(argLines, "\n"))
		}

	case "tool":
		title := "Tool result"
		if strings.TrimSpace(msg.Name) != "" {
			title = "Tool result (" + tools.Flat(msg.Name) + ")"
		}
		writeBlock(formatHeader(u, title, "yellow", ts), sanitizeControl(msg.Text()))

	default:
		writeBlock(formatHeader(u, msg.Role, "primary", ts), sanitizeControl(msg.Text()))
	}

	return b.String()
}

// Text rendert die vollständige Konversation (ohne System-Prompt) farbig mit Zeitstempeln.
func (e *Extension) Text() string {
	if e == nil || e.Store == nil {
		return ""
	}
	msgs := e.Store.Messages()
	var b strings.Builder
	for _, msg := range msgs {
		sec := e.formatMessage(msg)
		if sec == "" {
			continue
		}
		b.WriteString(sec)
	}
	return b.String()
}

func (e *Extension) canAsk(ctx context.Context) bool {
	if extensions.IsRemoteSession(ctx) {
		return false
	}
	u := e.ui()
	if e.Input != nil {
		if ctx != nil {
			res, err := e.hooks().InvokeContext(ctx, "input.asking", func(_ context.Context, _ *core.Call) (any, error) {
				return e.Input.Asking(), nil
			}, u)
			if err == nil {
				if b, ok := res.(bool); ok {
					return b
				}
			}
		}
		return e.Input.Asking()
	}
	res, err := e.hooks().InvokeContext(ctx, "input.asking", func(_ context.Context, _ *core.Call) (any, error) {
		return u.TTY() && u.StdinIsTTY(), nil
	}, u)
	if err == nil {
		if b, ok := res.(bool); ok {
			return b
		}
	}
	return u.TTY() && u.StdinIsTTY()
}

func (e *Extension) runViewerDialog(ctx context.Context, box *extensions.Box) error {
	if e.Input != nil {
		_, err := e.Input.Run(ctx, box)
		if errors.Is(err, extensions.ErrDialogCancelled) || errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	_, err := e.hooks().InvokeContext(ctx, "input.run", func(_ context.Context, _ *core.Call) (any, error) {
		return "", extensions.ErrDialogCancelled
	}, box, e.ui())
	if errors.Is(err, extensions.ErrDialogCancelled) || errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func (e *Extension) runTranscriptCommand(ctx context.Context, _ string) (int, error) {
	if e == nil || e.Store == nil {
		return 1, errors.New("kein aktiver Chat-Store verfügbar")
	}
	u := e.ui()

	if extensions.IsRemoteSession(ctx) || !e.canAsk(ctx) {
		text := e.Text()
		if text != "" {
			u.Write(text, core.WriteOptions{Raw: u.TTY()})
		} else {
			u.Write("Keine Nachrichten im Verlauf\n", core.WriteOptions{Color: "muted"})
		}
		return 0, nil
	}

	e.mu.Lock()
	if e.viewing {
		e.mu.Unlock()
		u.Write("Transkript-Ansicht ist bereits geöffnet\n", core.WriteOptions{Color: "muted"})
		return 0, nil
	}
	e.viewing = true
	e.bufferedOutput = nil
	e.mu.Unlock()

	defer func() {
		e.mu.Lock()
		e.viewing = false
		e.mu.Unlock()
		e.Store.Redraw()
	}()

	drawTranscript := func() {
		u.Clear()
		if text := e.Text(); text != "" {
			u.Write(text, core.WriteOptions{Raw: true})
		} else {
			u.Write("Keine Nachrichten im Verlauf\n", core.WriteOptions{Color: "muted"})
		}
	}
	drawTranscript()

	box := extensions.NewBox()
	box.Label = "Press any key to exit"
	box.KeysOnly = true
	box.AnyKey = true
	box.AllowEmpty = true
	box.OnResize = func(_, _ int) {
		drawTranscript()
	}

	if err := e.runViewerDialog(ctx, box); err != nil {
		return 1, err
	}
	return 0, nil
}

func (e *Extension) transcriptCommand() core.Command {
	return core.Command{
		Name:        "transcript",
		Description: "Zeigt das vollständige Gesprächstranskript inkl. Thinking und Tool-Calls an",
		Run:         e.runTranscriptCommand,
	}
}

// RegisterHooks registriert Zeitstempel- und Live-Viewer-Hooks.
func (e *Extension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.Before("agent.keep", 0, e.onBeforeMessages)
	hooks.Before("agent.restart", 0, e.onBeforeMessages)
	hooks.After("agent.keep", 0, e.onAfterKeep)
	hooks.Before("progress.begin", -10, e.onProgressBegin)
	hooks.Before("agent.stream", -10, e.onBeforeStream)
	hooks.Before("agent.say", -10, e.onBeforeSay)
}

// RegisterCommands registriert /transcript in cmds.
func (e *Extension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(e.transcriptCommand())
}

// Register registriert Hooks und Commands der Transcript-Extension.
func (e *Extension) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	e.RegisterHooks(hooks)
	e.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte Plugin s0lite/transcript für die PluginRegistry.
func (e *Extension) Plugin() core.Plugin {
	return core.Plugin{
		Name: PluginName,
		Meta: core.PluginMeta{
			Title:       "Transcript",
			Description: "Zeitstempel-Tracking und vollständiger Transkript-Viewer (/transcript)",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.Before("agent.keep", 0, e.onBeforeMessages)
			reg.Before("agent.restart", 0, e.onBeforeMessages)
			reg.After("agent.keep", 0, e.onAfterKeep)
			reg.Before("progress.begin", -10, e.onProgressBegin)
			reg.Before("agent.stream", -10, e.onBeforeStream)
			reg.Before("agent.say", -10, e.onBeforeSay)
			reg.RegisterCommand(e.transcriptCommand())
		},
	}
}
