package tools

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

func TestShortenUTF8SafeAndPreservesHeadAndTail(t *testing.T) {
	short := "kurzer Text"
	if got := Shorten(short, 20000); got != short {
		t.Fatalf("Shorten(kurz) = %q, erwartet %q", got, short)
	}

	// Mehrbyte-UTF-8-Runen (ä, 🚀) dürfen beim Kürzen nicht zerrissen werden.
	prefix := strings.Repeat("ä", 10005)
	suffix := strings.Repeat("🚀", 10005)
	longText := prefix + suffix

	got := Shorten(longText, MaxOutputChars)
	if !utf8.ValidString(got) {
		t.Fatal("Shorten lieferte ungültiges UTF-8")
	}
	if utf8.RuneCountInString(got) > MaxOutputChars {
		t.Fatalf("Rune-Anzahl = %d > %d", utf8.RuneCountInString(got), MaxOutputChars)
	}
	if !strings.HasPrefix(got, "äää") || !strings.HasSuffix(got, "🚀🚀🚀") || !strings.Contains(got, "...[truncated]...") {
		t.Fatalf("Shorten muss Anfang, Trenner und Ende erhalten")
	}
}

func TestFlatNormalizesLinesAndFormatsControlChars(t *testing.T) {
	input := "  erste\n\tzweite   zeile \r\n\x03\x1b[31m\x00\x7fende  "
	got := Flat(input)
	want := `erste zweite zeile ^C\x1b[31m\x00\x7fende`
	if got != want {
		t.Fatalf("Flat = %q, erwartet %q", got, want)
	}
}

func TestRegistryLifecycleHooksStepAndRunCases(t *testing.T) {
	hooks := core.NewHookRegistry()
	reg := NewRegistry(hooks)

	reg.Register(Tool{
		Name:        "alpha",
		Description: "Alpha Tool",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"msg": map[string]any{"type": "string"},
			},
		},
		Run: func(_ context.Context, args map[string]any) (Result, error) {
			msg, _ := args["msg"].(string)
			return Result{
				Text:   "ok:" + msg,
				OK:     BoolPtr(true),
				Extras: map[string]any{"len": len(msg)},
			}, nil
		},
	})
	reg.Register(Tool{
		Name:        "failer",
		Description: "Fehler-Tool",
		Run: func(_ context.Context, _ map[string]any) (Result, error) {
			return Result{}, errors.New("boom")
		},
	})
	reg.Register(Tool{
		Name:        "canceler",
		Description: "Abbruch-Tool",
		Run: func(ctx context.Context, _ map[string]any) (Result, error) {
			<-ctx.Done()
			return Result{Text: "Teil-Ausgabe"}, ctx.Err()
		},
	})

	var trace []string
	var finishedStep *Step
	hooks.Before("tools.run", 0, func(_ *core.Call) error {
		trace = append(trace, "tools.run")
		return nil
	})
	hooks.After("tools.list", 0, func(_ *core.Call) error {
		trace = append(trace, "tools.list")
		return nil
	})
	hooks.After("tools.title", 0, func(c *core.Call) error {
		trace = append(trace, "tools.title")
		c.SetResult("Alpha Custom Title")
		return nil
	})
	hooks.After("tools.group", 0, func(_ *core.Call) error {
		trace = append(trace, "tools.group")
		return nil
	})
	hooks.After("tools.start", 0, func(_ *core.Call) error {
		trace = append(trace, "tools.start")
		return nil
	})
	hooks.After("tools.invoke", 0, func(_ *core.Call) error {
		trace = append(trace, "tools.invoke")
		return nil
	})
	hooks.After("tools.finish", 0, func(c *core.Call) error {
		trace = append(trace, "tools.finish")
		if len(c.Args) > 0 {
			if st, ok := c.Args[0].(*Step); ok {
				cp := *st
				finishedStep = &cp
			}
		}
		return nil
	})

	// 1. Erfolgreicher Lauf durch alle 7 Hooks
	res := reg.Run(context.Background(), llm.ToolCall{
		ID:   "c1",
		Type: "function",
		Function: llm.ToolCallFunction{
			Name:      "alpha",
			Arguments: `{"msg":"welt"}`,
		},
	})
	if res.OK == nil || !*res.OK || res.Text != "ok:welt" {
		t.Fatalf("Erfolgs-Result unerwartet: %#v", res)
	}
	wantTrace := []string{
		"tools.run",
		"tools.list",
		"tools.title",
		"tools.group",
		"tools.start",
		"tools.invoke",
		"tools.finish",
	}
	if !slices.Equal(trace, wantTrace) {
		t.Fatalf("Hook-Reihenfolge = %v, erwartet %v", trace, wantTrace)
	}
	if finishedStep == nil || finishedStep.Title != "Alpha Custom Title" || finishedStep.Output != "ok:welt" || finishedStep.Extras["len"] != 4 {
		t.Fatalf("finishedStep unerwartet: %#v", finishedStep)
	}

	// 2. ToolDefs liefert Schemata
	defs := reg.ToolDefs(context.Background())
	if len(defs) != 3 || defs[0].Function.Name != "alpha" {
		t.Fatalf("ToolDefs unerwartet: %#v", defs)
	}

	// 3. Unbekanntes Tool liefert verfügbare Tool-Namen
	unknownRes := reg.Run(context.Background(), llm.ToolCall{
		Function: llm.ToolCallFunction{Name: "missing", Arguments: `{}`},
	})
	if unknownRes.OK == nil || *unknownRes.OK {
		t.Fatalf("Unbekanntes Tool muss OK=false liefern: %#v", unknownRes)
	}
	if !strings.Contains(unknownRes.Text, "alpha") || !strings.Contains(unknownRes.Text, "failer") || !strings.Contains(unknownRes.Text, "canceler") {
		t.Fatalf("Unbekanntes Tool muss verfügbare Namen nennen: %q", unknownRes.Text)
	}

	// 4. Leerer Tool-Name (aus fehlerhaftem tooltext.Read)
	emptyNameRes := reg.Run(context.Background(), llm.ToolCall{
		Function: llm.ToolCallFunction{Name: "", Arguments: `{bad}`},
	})
	if emptyNameRes.OK == nil || *emptyNameRes.OK || !strings.Contains(emptyNameRes.Text, "alpha") {
		t.Fatalf("Leerer Tool-Name unerwartet: %#v", emptyNameRes)
	}

	// 5. Ungültiges JSON liefert Error: ... ohne Go-Panic/Fehler
	badJSONRes := reg.Run(context.Background(), llm.ToolCall{
		Function: llm.ToolCallFunction{Name: "alpha", Arguments: `{kaputt`},
	})
	if badJSONRes.OK == nil || *badJSONRes.OK || !strings.HasPrefix(badJSONRes.Text, "Error:") {
		t.Fatalf("Ungültiges JSON unerwartet: %#v", badJSONRes)
	}

	// 6. Tool-Fehler liefert Error: ...
	errRes := reg.Run(context.Background(), llm.ToolCall{
		Function: llm.ToolCallFunction{Name: "failer", Arguments: `{}`},
	})
	if errRes.OK == nil || *errRes.OK || errRes.Text != "Error: boom" {
		t.Fatalf("Tool-Fehler Result unerwartet: %#v", errRes)
	}

	// 7. Abbruch via ctx.Cancel hängt [Interrupted by the user] hinter Ausgabe
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	cancelRes := reg.Run(cancelCtx, llm.ToolCall{
		Function: llm.ToolCallFunction{Name: "canceler", Arguments: `{}`},
	})
	if cancelRes.OK == nil || *cancelRes.OK {
		t.Fatalf("Abbruch muss OK=false liefern: %#v", cancelRes)
	}
	wantCancel := "Teil-Ausgabe\n" + InterruptedMessage
	if cancelRes.Text != wantCancel {
		t.Fatalf("Abbruch-Text = %q, erwartet %q", cancelRes.Text, wantCancel)
	}
}

func TestRegistryRunRecoversToolAndHookPanics(t *testing.T) {
	hooks := core.NewHookRegistry()
	reg := NewRegistry(hooks)

	reg.Register(Tool{
		Name:        "panicker",
		Description: "Panikt bei Ausführung",
		Run: func(_ context.Context, _ map[string]any) (Result, error) {
			panic("tool exploded")
		},
	})

	var finishedStep *Step
	hooks.After("tools.finish", 0, func(c *core.Call) error {
		if len(c.Args) > 0 {
			if st, ok := c.Args[0].(*Step); ok {
				cp := *st
				finishedStep = &cp
			}
		}
		return nil
	})

	res := reg.Run(context.Background(), llm.ToolCall{
		Function: llm.ToolCallFunction{Name: "panicker", Arguments: `{}`},
	})
	if res.OK == nil || *res.OK {
		t.Fatalf("Panic-Tool muss OK=false liefern: %#v", res)
	}
	if !strings.HasPrefix(res.Text, "Error:") || !strings.Contains(res.Text, "tool exploded") {
		t.Fatalf("Panic-Tool Text unerwartet: %q", res.Text)
	}
	if finishedStep == nil || finishedStep.OK == nil || *finishedStep.OK || !strings.Contains(finishedStep.Output, "tool exploded") {
		t.Fatalf("tools.finish nach Panic unerwartet: %#v", finishedStep)
	}

	// Auch ein Panic in einem Hook darf Run nicht abstürzen lassen.
	hooks2 := core.NewHookRegistry()
	reg2 := NewRegistry(hooks2)
	reg2.Register(Tool{
		Name: "oktool",
		Run: func(_ context.Context, _ map[string]any) (Result, error) {
			return Result{Text: "ok", OK: BoolPtr(true)}, nil
		},
	})
	hooks2.Before("tools.start", 0, func(_ *core.Call) error {
		panic("hook boom")
	})

	hookPanicRes := reg2.Run(context.Background(), llm.ToolCall{
		Function: llm.ToolCallFunction{Name: "oktool", Arguments: `{}`},
	})
	if hookPanicRes.OK == nil || *hookPanicRes.OK {
		t.Fatalf("Hook-Panic muss OK=false liefern: %#v", hookPanicRes)
	}
	if !strings.HasPrefix(hookPanicRes.Text, "Error:") || !strings.Contains(hookPanicRes.Text, "hook boom") {
		t.Fatalf("Hook-Panic Text unerwartet: %q", hookPanicRes.Text)
	}
}

func TestRegistryRunCallsFinishAfterHookPanic(t *testing.T) {
	newReg := func() (*core.HookRegistry, *Registry) {
		h := core.NewHookRegistry()
		r := NewRegistry(h)
		r.Register(Tool{
			Name: "oktool",
			Run: func(_ context.Context, _ map[string]any) (Result, error) {
				return Result{Text: "ok", OK: BoolPtr(true)}, nil
			},
		})
		return h, r
	}

	t.Run("panic-in-tools-start-finishes-started-step", func(t *testing.T) {
		h, r := newReg()
		started := false
		finishCount := 0
		var finishedStep *Step

		h.Before("tools.start", 0, func(_ *core.Call) error {
			started = true
			return nil
		})
		h.After("tools.start", 0, func(_ *core.Call) error {
			panic("start boom")
		})
		h.After("tools.finish", 0, func(c *core.Call) error {
			finishCount++
			if len(c.Args) > 0 {
				if st, ok := c.Args[0].(*Step); ok {
					cp := *st
					finishedStep = &cp
				}
			}
			return nil
		})

		res := r.Run(context.Background(), llm.ToolCall{
			Function: llm.ToolCallFunction{Name: "oktool", Arguments: `{}`},
		})
		if !started {
			t.Fatal("tools.start Before-Hook wurde nicht ausgeführt")
		}
		if res.OK == nil || *res.OK || !strings.HasPrefix(res.Text, "Error:") || !strings.Contains(res.Text, "start boom") {
			t.Fatalf("Result nach tools.start-Panic unerwartet: %#v", res)
		}
		if finishCount != 1 || finishedStep == nil {
			t.Fatalf("tools.finish Aufrufe = %d, step=%#v, erwartet 1", finishCount, finishedStep)
		}
		if finishedStep.OK == nil || *finishedStep.OK || !strings.Contains(finishedStep.Output, "start boom") {
			t.Fatalf("finishedStep nach tools.start-Panic unerwartet: %#v", finishedStep)
		}
	})

	t.Run("panic-in-tools-invoke-hook-finishes-started-step", func(t *testing.T) {
		h, r := newReg()
		finishCount := 0
		var finishedStep *Step

		h.Before("tools.invoke", 0, func(_ *core.Call) error {
			panic("invoke hook boom")
		})
		h.After("tools.finish", 0, func(c *core.Call) error {
			finishCount++
			if len(c.Args) > 0 {
				if st, ok := c.Args[0].(*Step); ok {
					cp := *st
					finishedStep = &cp
				}
			}
			return nil
		})

		res := r.Run(context.Background(), llm.ToolCall{
			Function: llm.ToolCallFunction{Name: "oktool", Arguments: `{}`},
		})
		if res.OK == nil || *res.OK || !strings.HasPrefix(res.Text, "Error:") || !strings.Contains(res.Text, "invoke hook boom") {
			t.Fatalf("Result nach tools.invoke-Hook-Panic unerwartet: %#v", res)
		}
		if finishCount != 1 || finishedStep == nil {
			t.Fatalf("tools.finish Aufrufe = %d, step=%#v, erwartet 1", finishCount, finishedStep)
		}
		if finishedStep.OK == nil || *finishedStep.OK || !strings.Contains(finishedStep.Output, "invoke hook boom") {
			t.Fatalf("finishedStep nach tools.invoke-Hook-Panic unerwartet: %#v", finishedStep)
		}
	})

	t.Run("panic-before-tools-start-does-not-call-finish", func(t *testing.T) {
		h, r := newReg()
		finishCount := 0

		h.Before("tools.title", 0, func(_ *core.Call) error {
			panic("title boom")
		})
		h.After("tools.finish", 0, func(_ *core.Call) error {
			finishCount++
			return nil
		})

		res := r.Run(context.Background(), llm.ToolCall{
			Function: llm.ToolCallFunction{Name: "oktool", Arguments: `{}`},
		})
		if res.OK == nil || *res.OK || !strings.HasPrefix(res.Text, "Error:") || !strings.Contains(res.Text, "title boom") {
			t.Fatalf("Result nach tools.title-Panic unerwartet: %#v", res)
		}
		if finishCount != 0 {
			t.Fatalf("tools.finish darf nicht aufgerufen werden, wenn tools.start nie lief (Aufrufe=%d)", finishCount)
		}
	})

	t.Run("panic-in-tools-finish-does-not-recurse", func(t *testing.T) {
		h, r := newReg()
		finishCount := 0

		h.After("tools.finish", 0, func(_ *core.Call) error {
			finishCount++
			panic("finish boom")
		})

		res := r.Run(context.Background(), llm.ToolCall{
			Function: llm.ToolCallFunction{Name: "oktool", Arguments: `{}`},
		})
		if res.OK == nil || *res.OK || !strings.Contains(res.Text, "Error:") || !strings.Contains(res.Text, "finish boom") {
			t.Fatalf("Result nach tools.finish-Panic unerwartet: %#v", res)
		}
		if finishCount != 1 {
			t.Fatalf("tools.finish darf bei eigenem Panic nur einmal laufen (Aufrufe=%d)", finishCount)
		}
	})
}

func TestRegistryRunValidateArgsGateAndNormalization(t *testing.T) {
	registerLifecycleSpy := func(hooks *core.HookRegistry, trace *[]string, seenArgs map[string]map[string]any) {
		capture := func(name string, argsArg any) {
			*trace = append(*trace, name)
			if seenArgs != nil {
				if m, ok := argsArg.(map[string]any); ok {
					seenArgs[name] = m
				}
			}
		}
		hooks.Before("tools.title", 0, func(c *core.Call) error {
			var arg any
			if len(c.Args) > 1 {
				arg = c.Args[1]
			}
			capture("tools.title", arg)
			return nil
		})
		hooks.Before("tools.group", 0, func(c *core.Call) error {
			var arg any
			if len(c.Args) > 2 {
				arg = c.Args[2]
			}
			capture("tools.group", arg)
			return nil
		})
		hooks.Before("tools.start", 0, func(c *core.Call) error {
			var arg any
			if len(c.Args) > 2 {
				arg = c.Args[2]
			}
			capture("tools.start", arg)
			return nil
		})
		hooks.Before("tools.invoke", 0, func(c *core.Call) error {
			var arg any
			if len(c.Args) > 1 {
				arg = c.Args[1]
			}
			capture("tools.invoke", arg)
			return nil
		})
		hooks.Before("tools.finish", 0, func(c *core.Call) error {
			var arg any
			if len(c.Args) > 3 {
				arg = c.Args[3]
			}
			capture("tools.finish", arg)
			return nil
		})
	}

	t.Run("invalid-args-rejected-before-hooks-and-handler", func(t *testing.T) {
		hooks := core.NewHookRegistry()
		reg := NewRegistry(hooks)

		var trace []string
		handlerCalls := 0
		registerLifecycleSpy(hooks, &trace, nil)

		reg.Register(Tool{
			Name: "search",
			Parameters: map[string]any{
				"type":     "object",
				"required": []string{"query"},
				"properties": map[string]any{
					"query": map[string]any{"type": "string"},
					"limit": map[string]any{"type": "integer", "minimum": 1},
				},
			},
			Run: func(_ context.Context, _ map[string]any) (Result, error) {
				handlerCalls++
				return Result{Text: "ok", OK: BoolPtr(true)}, nil
			},
		})

		for _, raw := range []string{
			`{}`,
			``,
			`null`,
			`{"query":"go","limit":"5"}`,
			`{"query":"go","limit":1.5}`,
			`{"query":"go","limit":0}`,
		} {
			trace = nil
			handlerCalls = 0
			res := reg.Run(context.Background(), llm.ToolCall{
				Function: llm.ToolCallFunction{Name: "search", Arguments: raw},
			})
			if res.OK == nil || *res.OK {
				t.Fatalf("Args %q müssen OK=false liefern: %#v", raw, res)
			}
			wantPrefix := `Error: invalid arguments for tool "search": `
			if !strings.HasPrefix(res.Text, wantPrefix) {
				t.Fatalf("Args %q Text = %q, erwartet Präfix %q", raw, res.Text, wantPrefix)
			}
			if handlerCalls != 0 {
				t.Fatalf("Args %q: Handler wurde %d-mal aufgerufen, erwartet 0", raw, handlerCalls)
			}
			if len(trace) != 0 {
				t.Fatalf("Args %q: Lifecycle-Hooks liefen trotz Validierungsfehler: %v", raw, trace)
			}
		}
	})

	t.Run("trailing-json-tokens-and-float64-overflow-rejected-before-hooks-and-handler", func(t *testing.T) {
		hooks := core.NewHookRegistry()
		reg := NewRegistry(hooks)

		var trace []string
		handlerCalls := 0
		registerLifecycleSpy(hooks, &trace, nil)

		reg.Register(Tool{
			Name: "echo",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"msg": map[string]any{"type": "string"},
					"n":   map[string]any{"type": "number"},
				},
			},
			Run: func(_ context.Context, _ map[string]any) (Result, error) {
				handlerCalls++
				return Result{Text: "ok", OK: BoolPtr(true)}, nil
			},
		})

		for _, raw := range []string{
			`{"msg":"hi"} {"extra":1}`,
			`{"msg":"hi"} trailing`,
			`{"msg":"hi"} 123`,
			`null {}`,
			`{"n": 1e500}`,
			`{"nested": {"deep": [1e500]}}`,
		} {
			trace = nil
			handlerCalls = 0
			res := reg.Run(context.Background(), llm.ToolCall{
				Function: llm.ToolCallFunction{Name: "echo", Arguments: raw},
			})
			if res.OK == nil || *res.OK {
				t.Fatalf("Args %q müssen OK=false liefern: %#v", raw, res)
			}
			wantPrefix := `Error: invalid JSON arguments for tool "echo": `
			if !strings.HasPrefix(res.Text, wantPrefix) {
				t.Fatalf("Args %q Text = %q, erwartet Präfix %q", raw, res.Text, wantPrefix)
			}
			if handlerCalls != 0 {
				t.Fatalf("Args %q: Handler wurde %d-mal aufgerufen, erwartet 0", raw, handlerCalls)
			}
			if len(trace) != 0 {
				t.Fatalf("Args %q: Lifecycle-Hooks liefen trotz JSON-Fehler: %v", raw, trace)
			}
		}

		// Trailing Whitespace allein ist gültiges JSON.
		res := reg.Run(context.Background(), llm.ToolCall{
			Function: llm.ToolCallFunction{Name: "echo", Arguments: "{\"msg\":\"hi\"}  \n\t "},
		})
		if res.OK == nil || !*res.OK || handlerCalls != 1 {
			t.Fatalf("Trailing Whitespace muss erlaubt sein: res=%#v calls=%d", res, handlerCalls)
		}
	})

	t.Run("numbers-normalized-to-float64-in-hooks-and-handler", func(t *testing.T) {
		hooks := core.NewHookRegistry()
		reg := NewRegistry(hooks)

		var trace []string
		seenArgs := make(map[string]map[string]any)
		registerLifecycleSpy(hooks, &trace, seenArgs)

		var handlerArgs map[string]any
		reg.Register(Tool{
			Name: "calc",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"count": map[string]any{"type": "integer"},
					"ratio": map[string]any{"type": "number"},
					"nested": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"val": map[string]any{"type": "integer"},
							"arr": map[string]any{"type": "array"},
						},
					},
				},
			},
			Run: func(_ context.Context, args map[string]any) (Result, error) {
				handlerArgs = args
				return Result{Text: "done", OK: BoolPtr(true)}, nil
			},
		})

		res := reg.Run(context.Background(), llm.ToolCall{
			Function: llm.ToolCallFunction{
				Name:      "calc",
				Arguments: `{"count": 42, "ratio": 1.5, "nested": {"val": 7, "arr": [10, {"deep": 99}]}}`,
			},
		})
		if res.OK == nil || !*res.OK {
			t.Fatalf("calc unerwartet fehlgeschlagen: %#v", res)
		}

		assertFloat64Args := func(label string, m map[string]any) {
			t.Helper()
			if v, ok := m["count"].(float64); !ok || v != 42 {
				t.Fatalf("%s: count = %#v (%T), erwartet float64(42)", label, m["count"], m["count"])
			}
			if v, ok := m["ratio"].(float64); !ok || v != 1.5 {
				t.Fatalf("%s: ratio = %#v (%T), erwartet float64(1.5)", label, m["ratio"], m["ratio"])
			}
			nested, ok := m["nested"].(map[string]any)
			if !ok {
				t.Fatalf("%s: nested = %#v (%T)", label, m["nested"], m["nested"])
			}
			if v, ok := nested["val"].(float64); !ok || v != 7 {
				t.Fatalf("%s: nested.val = %#v (%T), erwartet float64(7)", label, nested["val"], nested["val"])
			}
			arr, ok := nested["arr"].([]any)
			if !ok || len(arr) != 2 {
				t.Fatalf("%s: nested.arr = %#v (%T)", label, nested["arr"], nested["arr"])
			}
			if v, ok := arr[0].(float64); !ok || v != 10 {
				t.Fatalf("%s: nested.arr[0] = %#v (%T), erwartet float64(10)", label, arr[0], arr[0])
			}
			deepMap, ok := arr[1].(map[string]any)
			if !ok {
				t.Fatalf("%s: nested.arr[1] = %#v (%T)", label, arr[1], arr[1])
			}
			if v, ok := deepMap["deep"].(float64); !ok || v != 99 {
				t.Fatalf("%s: nested.arr[1].deep = %#v (%T), erwartet float64(99)", label, deepMap["deep"], deepMap["deep"])
			}
		}

		assertFloat64Args("handler", handlerArgs)
		for _, hookName := range []string{"tools.title", "tools.group", "tools.start", "tools.invoke", "tools.finish"} {
			assertFloat64Args(hookName, seenArgs[hookName])
		}
	})

	t.Run("precision-safe-64bit-integer-validation", func(t *testing.T) {
		hooks := core.NewHookRegistry()
		reg := NewRegistry(hooks)

		var trace []string
		registerLifecycleSpy(hooks, &trace, nil)

		var gotID any
		handlerCalls := 0
		reg.Register(Tool{
			Name: "precise",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id": map[string]any{
						"type":    "integer",
						"minimum": json.Number("9007199254740993"),
						"enum":    []any{json.Number("9007199254740993")},
					},
				},
				"required": []string{"id"},
			},
			Run: func(_ context.Context, args map[string]any) (Result, error) {
				handlerCalls++
				gotID = args["id"]
				return Result{Text: "ok", OK: BoolPtr(true)}, nil
			},
		})

		// 9007199254740992 (= 2^53) wird präzisionssicher gegen 9007199254740993 (= 2^53 + 1) abgewiesen.
		failRes := reg.Run(context.Background(), llm.ToolCall{
			Function: llm.ToolCallFunction{Name: "precise", Arguments: `{"id": 9007199254740992}`},
		})
		if failRes.OK == nil || *failRes.OK || handlerCalls != 0 || len(trace) != 0 {
			t.Fatalf("9007199254740992 hätte vor Hooks/Handler scheitern müssen: res=%#v calls=%d trace=%v", failRes, handlerCalls, trace)
		}

		// 9007199254740993 besteht Validierung und erreicht Handler als float64.
		okRes := reg.Run(context.Background(), llm.ToolCall{
			Function: llm.ToolCallFunction{Name: "precise", Arguments: `{"id": 9007199254740993}`},
		})
		if okRes.OK == nil || !*okRes.OK || handlerCalls != 1 {
			t.Fatalf("9007199254740993 hätte bestehen müssen: res=%#v calls=%d", okRes, handlerCalls)
		}
		if _, isFloat := gotID.(float64); !isFloat {
			t.Fatalf("Handler muss nach Normalisierung float64 erhalten, bekam %T (%#v)", gotID, gotID)
		}
	})

	t.Run("nil-and-empty-parameters-preserve-existing-behavior", func(t *testing.T) {
		hooks := core.NewHookRegistry()
		reg := NewRegistry(hooks)

		seenArgs := make(map[string]map[string]any)
		var trace []string
		registerLifecycleSpy(hooks, &trace, seenArgs)

		reg.Register(Tool{
			Name:       "nilschema",
			Parameters: nil,
			Run: func(_ context.Context, args map[string]any) (Result, error) {
				if args == nil {
					t.Fatal("args darf nicht nil sein")
				}
				if v, ok := args["n"].(float64); ok && v == 3 {
					return Result{Text: "nil-num", OK: BoolPtr(true)}, nil
				}
				return Result{Text: "nil-empty", OK: BoolPtr(true)}, nil
			},
		})
		reg.Register(Tool{
			Name:       "emptyschema",
			Parameters: map[string]any{},
			Run: func(_ context.Context, args map[string]any) (Result, error) {
				if v, ok := args["n"].(float64); !ok || v != 7 {
					t.Fatalf("emptyschema: n = %#v (%T), erwartet float64(7)", args["n"], args["n"])
				}
				return Result{Text: "empty-ok", OK: BoolPtr(true)}, nil
			},
		})

		for _, raw := range []string{"", "null"} {
			res := reg.Run(context.Background(), llm.ToolCall{
				Function: llm.ToolCallFunction{Name: "nilschema", Arguments: raw},
			})
			if res.OK == nil || !*res.OK || res.Text != "nil-empty" {
				t.Fatalf("nilschema mit %q unerwartet: %#v", raw, res)
			}
		}

		resNil := reg.Run(context.Background(), llm.ToolCall{
			Function: llm.ToolCallFunction{Name: "nilschema", Arguments: `{"n": 3}`},
		})
		if resNil.OK == nil || !*resNil.OK || resNil.Text != "nil-num" {
			t.Fatalf("nilschema mit Zahl unerwartet: %#v", resNil)
		}
		if v, ok := seenArgs["tools.start"]["n"].(float64); !ok || v != 3 {
			t.Fatalf("nilschema Hook n = %#v (%T), erwartet float64(3)", seenArgs["tools.start"]["n"], seenArgs["tools.start"]["n"])
		}

		resEmpty := reg.Run(context.Background(), llm.ToolCall{
			Function: llm.ToolCallFunction{Name: "emptyschema", Arguments: `{"n": 7}`},
		})
		if resEmpty.OK == nil || !*resEmpty.OK || resEmpty.Text != "empty-ok" {
			t.Fatalf("emptyschema unerwartet: %#v", resEmpty)
		}
	})
}

func TestNewRegistryNilAndZeroValueIsolatedFromGlobalHooks(t *testing.T) {
	t.Parallel()

	hookNames := []string{
		"tools.list",
		"tools.run",
		"tools.title",
		"tools.group",
		"tools.start",
		"tools.invoke",
		"tools.finish",
	}

	var globalHookHits atomic.Int32
	for _, name := range hookNames {
		core.Hooks.Before(name, 0, func(_ *core.Call) error {
			globalHookHits.Add(1)
			return nil
		})
	}
	t.Cleanup(func() {
		for _, name := range hookNames {
			core.Hooks.Clear(name)
		}
	})

	DefaultRegistry.Register(Tool{
		Name:        "global_only_tool",
		Description: "Nur in DefaultRegistry",
		Run: func(_ context.Context, _ map[string]any) (Result, error) {
			return Result{Text: "global", OK: BoolPtr(true)}, nil
		},
	})
	t.Cleanup(func() {
		DefaultRegistry.Unregister("global_only_tool")
	})

	t.Run("isolated", func(t *testing.T) {
		t.Run("NewRegistry(nil)", func(t *testing.T) {
			t.Parallel()

			reg := NewRegistry(nil)
			if reg.hooks == nil || reg.hooks == core.Hooks {
				t.Fatalf("NewRegistry(nil) muss frische isolierte HookRegistry initialisieren, got %p (core.Hooks=%p)", reg.hooks, core.Hooks)
			}
			if h := reg.hookRegistry(); h == nil || h == core.Hooks {
				t.Fatalf("hookRegistry() darf nicht core.Hooks liefern: %p", h)
			}

			reg.Register(Tool{
				Name:        "isolated_tool",
				Description: "Isoliertes Test-Tool",
				Run: func(_ context.Context, _ map[string]any) (Result, error) {
					return Result{Text: "isolated-ok", OK: BoolPtr(true)}, nil
				},
			})
			if _, exists := DefaultRegistry.Get("isolated_tool"); exists {
				t.Fatal("Register auf NewRegistry(nil) darf DefaultRegistry nicht mutieren")
			}

			ctx := context.Background()
			list := reg.List(ctx)
			if len(list) != 1 || list[0].Name != "isolated_tool" {
				t.Fatalf("List() = %#v, erwartet nur isolated_tool", list)
			}
			defs := reg.ToolDefs(ctx)
			if len(defs) != 1 || defs[0].Function.Name != "isolated_tool" {
				t.Fatalf("ToolDefs() = %#v, erwartet nur isolated_tool", defs)
			}

			res := reg.Run(ctx, llm.ToolCall{
				Function: llm.ToolCallFunction{Name: "isolated_tool", Arguments: `{}`},
			})
			if res.OK == nil || !*res.OK || res.Text != "isolated-ok" {
				t.Fatalf("Run(isolated_tool) unerwartet: %#v", res)
			}

			missingRes := reg.Run(ctx, llm.ToolCall{
				Function: llm.ToolCallFunction{Name: "global_only_tool", Arguments: `{}`},
			})
			if missingRes.OK == nil || *missingRes.OK {
				t.Fatalf("global_only_tool darf in NewRegistry(nil) nicht sichtbar sein: %#v", missingRes)
			}
		})

		t.Run("zero-value-struct", func(t *testing.T) {
			t.Parallel()

			zero := &Registry{}
			if h := zero.hookRegistry(); h == nil || h == core.Hooks {
				t.Fatalf("(&Registry{}).hookRegistry() darf nicht core.Hooks liefern: %p", h)
			}
			if zero.hooks != nil {
				t.Fatal("hookRegistry() darf Nullwert-Struct nicht mutieren")
			}

			ctx := context.Background()
			var wg sync.WaitGroup
			for range 4 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if got := zero.List(ctx); len(got) != 0 {
						t.Errorf("(&Registry{}).List() = %#v, erwartet leer", got)
					}
					if got := zero.ToolDefs(ctx); len(got) != 0 {
						t.Errorf("(&Registry{}).ToolDefs() = %#v, erwartet leer", got)
					}
					res := zero.Run(ctx, llm.ToolCall{
						Function: llm.ToolCallFunction{Name: "global_only_tool", Arguments: `{}`},
					})
					if res.OK == nil || *res.OK {
						t.Errorf("(&Registry{}).Run(global_only_tool) muss fehlschlagen: %#v", res)
					}
				}()
			}
			wg.Wait()

			zeroWithTool := &Registry{}
			zeroWithTool.Register(Tool{
				Name: "zero_local",
				Run: func(_ context.Context, _ map[string]any) (Result, error) {
					return Result{Text: "zero-ok", OK: BoolPtr(true)}, nil
				},
			})
			if _, exists := DefaultRegistry.Get("zero_local"); exists {
				t.Fatal("Register auf &Registry{} darf DefaultRegistry nicht mutieren")
			}
			res := zeroWithTool.Run(ctx, llm.ToolCall{
				Function: llm.ToolCallFunction{Name: "zero_local", Arguments: `{}`},
			})
			if res.OK == nil || !*res.OK || res.Text != "zero-ok" {
				t.Fatalf("Run(zero_local) unerwartet: %#v", res)
			}
		})

		t.Run("nil-receiver", func(t *testing.T) {
			t.Parallel()

			var nilReg *Registry
			if h := nilReg.hookRegistry(); h == nil || h == core.Hooks {
				t.Fatalf("(*Registry)(nil).hookRegistry() darf nicht core.Hooks liefern: %p", h)
			}

			ctx := context.Background()
			if got := nilReg.List(ctx); len(got) != 0 {
				t.Fatalf("(*Registry)(nil).List() = %#v, erwartet leer", got)
			}
			if got := nilReg.ToolDefs(ctx); len(got) != 0 {
				t.Fatalf("(*Registry)(nil).ToolDefs() = %#v, erwartet leer", got)
			}
			res := nilReg.Run(ctx, llm.ToolCall{
				Function: llm.ToolCallFunction{Name: "global_only_tool", Arguments: `{}`},
			})
			if res.OK == nil || *res.OK || !strings.HasPrefix(res.Text, "Error:") {
				t.Fatalf("(*Registry)(nil).Run() unerwartet: %#v", res)
			}
		})
	})

	if hits := globalHookHits.Load(); hits != 0 {
		t.Fatalf("globale core.Hooks wurden %d-mal ausgelöst, erwartet 0", hits)
	}

	// Gegenprobe: core.Hooks selbst blieb intakt und nicht mutiert.
	if _, err := core.Hooks.InvokeContext(context.Background(), "tools.list", nil); err != nil {
		t.Fatalf("core.Hooks.InvokeContext Fehler: %v", err)
	}
	if hits := globalHookHits.Load(); hits != 1 {
		t.Fatalf("core.Hooks Spy-Hook wurde bei direktem Invoke %d-mal ausgelöst, erwartet 1", hits)
	}
}
