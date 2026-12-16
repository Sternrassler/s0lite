package tools

import (
	"context"
	"errors"
	"slices"
	"strings"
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
