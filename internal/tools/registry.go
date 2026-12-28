package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

// MaxOutputChars ist die Standard-Obergrenze für gekürzte Tool-Ausgaben.
const MaxOutputChars = 20000

// InterruptedMessage wird bei Abbruch (ctx.Cancel) an bisherige Tool-Ausgaben angehängt.
const InterruptedMessage = "[Interrupted by the user]"

// Tool beschreibt ein ausführbares Agent-Werkzeug.
type Tool struct {
	Name        string
	Description string
	Parameters  map[string]any
	Run         func(ctx context.Context, args map[string]any) (Result, error)
	Extras      map[string]any
}

// Result beschreibt das Rückgabeergebnis einer Tool-Ausführung.
type Result struct {
	Text   string
	OK     *bool
	Extras map[string]any
}

// Step protokolliert einen einzelnen Tool-Ausführungsschritt über die Hook-Kette.
type Step struct {
	Tool     string
	Title    string
	OK       *bool
	Duration time.Duration
	Output   string
	Extras   map[string]any
}

// Shorten kürzt text UTF-8-sicher auf maximal limit Runes unter Erhalt von Anfang und Ende.
func Shorten(text string, limit int) string {
	if limit <= 0 {
		limit = MaxOutputChars
	}
	total := utf8.RuneCountInString(text)
	if total <= limit {
		return text
	}
	const sep = "\n...[truncated]...\n"
	sepRunes := utf8.RuneCountInString(sep)
	runes := []rune(text)
	if limit <= sepRunes+2 {
		return string(runes[:limit])
	}
	avail := limit - sepRunes
	headLen := avail / 2
	tailLen := avail - headLen
	return string(runes[:headLen]) + sep + string(runes[len(runes)-tailLen:])
}

// WriteVisibleControlRune schreibt Steuerzeichen in sichtbarer Notation (^A..^Z, \x.., \u....)
// in b und liefert true, wenn r als Steuerzeichen behandelt wurde.
func WriteVisibleControlRune(b *strings.Builder, r rune) bool {
	switch {
	case r >= 0x01 && r <= 0x1a:
		b.WriteByte('^')
		b.WriteByte(byte('A' + r - 1))
		return true
	case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
		_, _ = fmt.Fprintf(b, `\x%02x`, r)
		return true
	case unicode.IsControl(r):
		if r <= 0xff {
			_, _ = fmt.Fprintf(b, `\x%02x`, r)
		} else {
			_, _ = fmt.Fprintf(b, `\u%04x`, r)
		}
		return true
	default:
		return false
	}
}

// Flat normalisiert text einzeilig (Whitespaces zu einfachem Leerzeichen) und macht
// Steuerzeichen als ^C bzw. \x.. sichtbar.
func Flat(text string) string {
	if text == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(text))
	lastSpace := true
	for _, r := range text {
		switch {
		case r == '\t' || r == '\n' || r == '\r' || r == ' ':
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
		case WriteVisibleControlRune(&b, r):
			lastSpace = false
		case unicode.IsSpace(r):
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
		default:
			b.WriteRune(r)
			lastSpace = false
		}
	}
	return strings.TrimSpace(b.String())
}

// Registry verwaltet registrierte Tools und führt Aufrufe über Step-Lifecycle-Hooks aus.
type Registry struct {
	mu    sync.RWMutex
	tools map[string]Tool
	order []string
	hooks *core.HookRegistry
}

// NewRegistry erzeugt eine isolierte Tool-Registry.
// Ist hooks nil, wird eine frische isolierte Hook-Registry initialisiert.
func NewRegistry(hooks *core.HookRegistry) *Registry {
	if hooks == nil {
		hooks = core.NewHookRegistry()
	}
	return &Registry{
		tools: make(map[string]Tool),
		hooks: hooks,
	}
}

func (r *Registry) hookRegistry() *core.HookRegistry {
	if r != nil && r.hooks != nil {
		return r.hooks
	}
	return core.NewHookRegistry()
}

// Register registriert oder aktualisiert ein Tool in der Registry.
func (r *Registry) Register(t Tool) {
	if r == nil {
		return
	}
	name := strings.TrimSpace(t.Name)
	if name == "" {
		return
	}
	t.Name = name
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tools == nil {
		r.tools = make(map[string]Tool)
	}
	if _, exists := r.tools[name]; !exists {
		r.order = append(r.order, name)
	}
	r.tools[name] = t
}

// Unregister entfernt ein Tool anhand seines Namens aus der Registry.
func (r *Registry) Unregister(name string) {
	if r == nil {
		return
	}
	key := strings.TrimSpace(name)
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.tools, key)
	filtered := r.order[:0]
	for _, item := range r.order {
		if item != key {
			filtered = append(filtered, item)
		}
	}
	r.order = filtered
}

// Get liefert ein registriertes Tool ohne Hook-Filterung.
func (r *Registry) Get(name string) (Tool, bool) {
	if r == nil {
		return Tool{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[strings.TrimSpace(name)]
	return t, ok
}

// List liefert alle verfügbaren Tools über den Hook tools.list.
func (r *Registry) List(ctx context.Context) []Tool {
	if ctx == nil {
		ctx = context.Background()
	}
	snapshot := func() []Tool {
		if r == nil {
			return nil
		}
		r.mu.RLock()
		defer r.mu.RUnlock()
		out := make([]Tool, 0, len(r.order))
		for _, name := range r.order {
			if t, ok := r.tools[name]; ok {
				out = append(out, t)
			}
		}
		return out
	}

	res, err := r.hookRegistry().InvokeContext(ctx, core.HookToolsList, func(_ context.Context, _ *core.Call) (any, error) {
		return snapshot(), nil
	}, r)
	if err != nil {
		return snapshot()
	}
	if list, ok := res.([]Tool); ok {
		return list
	}
	return snapshot()
}

// ToolDefs liefert alle aktiven Tools als OpenAI-kompatible ToolDef-Liste.
func (r *Registry) ToolDefs(ctx context.Context) []llm.ToolDef {
	list := r.List(ctx)
	if len(list) == 0 {
		return nil
	}
	defs := make([]llm.ToolDef, 0, len(list))
	for _, t := range list {
		defs = append(defs, llm.ToolDef{
			Type: "function",
			Function: llm.ToolDefFunction{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  t.Parameters,
			},
		})
	}
	return defs
}

func formatInterruptedResult(res Result) Result {
	if res.Text == "" {
		res.Text = InterruptedMessage
	} else if !strings.Contains(res.Text, InterruptedMessage) {
		res.Text = strings.TrimRight(res.Text, "\n") + "\n" + InterruptedMessage
	}
	if res.OK == nil {
		res.OK = new(false)
	}
	res.Text = Shorten(res.Text, MaxOutputChars)
	return res
}

func formatErrorResult(res Result, err error) Result {
	errLine := "Error: " + err.Error()
	if res.Text == "" {
		res.Text = errLine
	} else {
		res.Text = strings.TrimRight(res.Text, "\n") + "\n" + errLine
	}
	res.OK = new(false)
	res.Text = Shorten(res.Text, MaxOutputChars)
	return res
}

// parseToolArgs dekodiert JSON-Argumente mit UseNumber für präzisionssichere
// Schema-Validierung, lehnt Trailing-Tokens ab und normalisiert leere/null-Argumente.
func parseToolArgs(rawArgs string) (map[string]any, error) {
	trimmed := strings.TrimSpace(rawArgs)
	if trimmed == "" {
		return make(map[string]any), nil
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var args map[string]any
	if err := dec.Decode(&args); err != nil {
		return nil, err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("unexpected trailing JSON token")
		}
		return nil, err
	}
	if args == nil {
		args = make(map[string]any)
	}
	return args, nil
}

// normalizeJSONNumbers wandelt alle json.Number-Werte rekursiv in float64 um,
// damit Hooks und Tool-Handler json.Unmarshal-kompatible Zahlentypen erhalten.
func normalizeJSONNumbers(val any) (any, error) {
	switch v := val.(type) {
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return nil, err
		}
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("number %q out of float64 range", v)
		}
		return f, nil
	case map[string]any:
		for k, elem := range v {
			norm, err := normalizeJSONNumbers(elem)
			if err != nil {
				return nil, err
			}
			v[k] = norm
		}
		return v, nil
	case []any:
		for i, elem := range v {
			norm, err := normalizeJSONNumbers(elem)
			if err != nil {
				return nil, err
			}
			v[i] = norm
		}
		return v, nil
	default:
		return val, nil
	}
}

// Run führt call innerhalb eines Step-Lifecycles über die Hooks tools.run,
// tools.list, tools.title, tools.group, tools.start, tools.invoke und tools.finish aus.
// Unbehandelte Go-Fehler werden niemals nach außen bzw. ans Modell weitergereicht.
func (r *Registry) Run(ctx context.Context, call llm.ToolCall) (out Result) {
	defer func() {
		if rec := recover(); rec != nil {
			out = formatErrorResult(out, fmt.Errorf("panic: %v", rec))
		}
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	hooks := r.hookRegistry()

	hookRes, hookErr := hooks.InvokeContext(ctx, core.HookToolsRun, func(runCtx context.Context, c *core.Call) (runRes any, runErr error) {
		activeCall := call
		if len(c.Args) > 0 {
			if passed, ok := c.Args[0].(llm.ToolCall); ok {
				activeCall = passed
			}
		}

		matched, args, errRes := r.prepareToolExecution(runCtx, activeCall)
		if errRes != nil {
			return *errRes, nil
		}

		step := &Step{
			Tool:   matched.Name,
			Title:  matched.Name,
			Extras: make(map[string]any),
		}

		var (
			result       Result
			startedAt    time.Time
			stepStarted  bool
			stepFinished bool
		)
		finishStep := func(res *Result) {
			if stepFinished {
				return
			}
			stepFinished = true
			if !startedAt.IsZero() && step.Duration == 0 {
				step.Duration = time.Since(startedAt)
			}
			step.Output = res.Text
			step.OK = res.OK
			if len(res.Extras) > 0 {
				maps.Copy(step.Extras, res.Extras)
			}
			_, _ = hooks.InvokeContext(runCtx, core.HookToolsFinish, func(_ context.Context, _ *core.Call) (any, error) {
				return step, nil
			}, step, res, *matched, args)
		}
		defer func() {
			if rec := recover(); rec != nil {
				panicResult := formatErrorResult(result, fmt.Errorf("panic: %v", rec))
				runRes = panicResult
				runErr = nil
				if stepStarted && !stepFinished {
					defer func() {
						if finishRec := recover(); finishRec != nil {
							runRes = formatErrorResult(panicResult, fmt.Errorf("panic in tools.finish: %v", finishRec))
						}
					}()
					finishStep(&panicResult)
					runRes = panicResult
				}
			}
		}()

		titleRes, _ := hooks.InvokeContext(runCtx, core.HookToolsTitle, func(_ context.Context, _ *core.Call) (any, error) {
			return matched.Name, nil
		}, *matched, args, step)
		if s, ok := titleRes.(string); ok && strings.TrimSpace(s) != "" {
			step.Title = s
		}

		_, _ = hooks.InvokeContext(runCtx, core.HookToolsGroup, func(_ context.Context, _ *core.Call) (any, error) {
			return step, nil
		}, step, *matched, args)

		startedAt = time.Now()
		stepStarted = true
		_, _ = hooks.InvokeContext(runCtx, core.HookToolsStart, func(_ context.Context, _ *core.Call) (any, error) {
			return step, nil
		}, step, *matched, args)

		startedAt = time.Now()
		invokeRes, invokeErr := hooks.InvokeContext(runCtx, core.HookToolsInvoke, func(invokeCtx context.Context, _ *core.Call) (res any, err error) {
			if matched.Run == nil {
				return Result{
					Text: fmt.Sprintf("Error: tool %q has no handler", matched.Name),
					OK:   new(false),
				}, nil
			}
			defer func() {
				if rec := recover(); rec != nil {
					res = Result{}
					err = fmt.Errorf("panic: %v", rec)
				}
			}()
			return matched.Run(invokeCtx, args)
		}, *matched, args, step)
		step.Duration = time.Since(startedAt)

		if res, ok := invokeRes.(Result); ok {
			result = res
		}

		switch {
		case runCtx.Err() != nil || errors.Is(invokeErr, context.Canceled) || errors.Is(invokeErr, context.DeadlineExceeded):
			result = formatInterruptedResult(result)
		case invokeErr != nil:
			result = formatErrorResult(result, invokeErr)
		default:
			result.Text = Shorten(result.Text, MaxOutputChars)
		}

		finishStep(&result)

		return result, nil
	}, call)

	if res, ok := hookRes.(Result); ok {
		out = res
	}
	if ctx.Err() != nil || errors.Is(hookErr, context.Canceled) || errors.Is(hookErr, context.DeadlineExceeded) {
		return formatInterruptedResult(out)
	}
	if hookErr != nil {
		return formatErrorResult(out, hookErr)
	}
	return out
}

func (r *Registry) prepareToolExecution(runCtx context.Context, activeCall llm.ToolCall) (*Tool, map[string]any, *Result) {
	available := r.List(runCtx)
	var matched *Tool
	names := make([]string, 0, len(available))
	for i := range available {
		names = append(names, available[i].Name)
		if available[i].Name == activeCall.Function.Name {
			cp := available[i]
			matched = &cp
		}
	}
	slices.SortFunc(names, cmp.Compare)

	if matched == nil {
		res := unknownToolResult(activeCall.Function.Name, names)
		return nil, nil, &res
	}

	args, err := parseToolArgs(activeCall.Function.Arguments)
	if err != nil {
		res := invalidToolArgsResult("invalid JSON arguments", matched.Name, err)
		return nil, nil, &res
	}
	if err := ValidateArgs(matched.Parameters, args); err != nil {
		res := invalidToolArgsResult("invalid arguments", matched.Name, err)
		return nil, nil, &res
	}
	if _, err := normalizeJSONNumbers(args); err != nil {
		res := invalidToolArgsResult("invalid JSON arguments", matched.Name, err)
		return nil, nil, &res
	}
	return matched, args, nil
}

func unknownToolResult(toolName string, names []string) Result {
	availText := "No tools available."
	if len(names) > 0 {
		availText = "Available tools: " + strings.Join(names, ", ")
	}
	msg := fmt.Sprintf("Error: unknown tool %q. %s", toolName, availText)
	if strings.TrimSpace(toolName) == "" {
		msg = "Error: invalid tool call (missing tool name). " + availText
	}
	return Result{
		Text: Shorten(msg, MaxOutputChars),
		OK:   new(false),
	}
}

func invalidToolArgsResult(kind, toolName string, err error) Result {
	return Result{
		Text: Shorten(fmt.Sprintf("Error: %s for tool %q: %v", kind, toolName, err), MaxOutputChars),
		OK:   new(false),
	}
}

// ResolveStepTitle ermittelt den Anzeigetitel eines laufenden Tool-Schritts aus einem Hook-Call
// und liefert optional die übergebenen Tool-Argumente mit zurück.
func ResolveStepTitle(call *core.Call) (title string, rawInput map[string]any) {
	if call == nil || len(call.Args) == 0 {
		return "", nil
	}
	step, ok := call.Args[0].(*Step)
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
