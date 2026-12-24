package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/tools"
)

func TestToolCallSignatureCanonicalization(t *testing.T) {
	sig1 := toolCallSignature("read", `{"b": 2, "a": 1}`)
	sig2 := toolCallSignature("read", " \n\t{\"a\":1,\"b\":2}\r\n ")
	if sig1 != sig2 {
		t.Fatalf("äquivalente Objekte lieferten unterschiedliche Signaturen: %s != %s", sig1, sig2)
	}

	// Exakter Hex-SHA-256-Vertrag: sha256(toolName + "\x00" + canonicalArgs)
	expectedSum := sha256.Sum256([]byte("read\x00" + `{"a":1,"b":2}`))
	if got, want := sig1, hex.EncodeToString(expectedSum[:]); got != want {
		t.Fatalf("Signatur = %q, erwartet %q", got, want)
	}

	// Verschachtelte Objekte und Arrays mit Objekten
	nested1 := toolCallSignature("exec", `{"outer":{"z":true,"a":[1,{"y":2,"x":1}]},"first":"ok"}`)
	nested2 := toolCallSignature("exec", `{"first":"ok","outer":{"a":[1,{"x":1,"y":2}],"z":true}}`)
	if nested1 != nested2 {
		t.Fatalf("verschachtelte Objekte lieferten unterschiedliche Signaturen: %s != %s", nested1, nested2)
	}

	// Zahlenpräzision > 2^53 (float64 würde beide gleich runden)
	prec1 := toolCallSignature("calc", `{"id":9007199254740992}`)
	prec2 := toolCallSignature("calc", `{"id":9007199254740993}`)
	if prec1 == prec2 {
		t.Fatalf("Zahlenpräzision verloren: %s == %s", prec1, prec2)
	}
	precOrder1 := toolCallSignature("calc", `{"b":1,"id":9007199254740993}`)
	precOrder2 := toolCallSignature("calc", `{"id":9007199254740993,"b":1}`)
	if precOrder1 != precOrder2 {
		t.Fatalf("Schlüsselreihenfolge mit präziser Zahl nicht kanonisch: %s != %s", precOrder1, precOrder2)
	}

	// Ungültiges Roh-JSON wird per TrimSpace getrimmt als Rohstring gehasht
	invalid1 := toolCallSignature("bash", "  {not valid json\n ")
	invalid2 := toolCallSignature("bash", "{not valid json")
	if invalid1 != invalid2 {
		t.Fatalf("ungültiges Roh-JSON mit Whitespace nicht identisch: %s != %s", invalid1, invalid2)
	}
	invalidSum := sha256.Sum256([]byte("bash\x00{not valid json"))
	if invalid1 != hex.EncodeToString(invalidSum[:]) {
		t.Fatalf("ungültiges Roh-JSON-Hash = %s, erwartet %s", invalid1, hex.EncodeToString(invalidSum[:]))
	}

	// Trailing-Tokens werden als ungültiges JSON behandelt
	trailing1 := toolCallSignature("bash", `  {"a":1} {"b":2}  `)
	trailing2 := toolCallSignature("bash", `{"a":1} {"b":2}`)
	single := toolCallSignature("bash", `{"a":1}`)
	if trailing1 != trailing2 {
		t.Fatalf("Trailing-Tokens nicht identisch getrimmt: %s != %s", trailing1, trailing2)
	}
	if trailing1 == single {
		t.Fatalf("Trailing-Tokens dürfen nicht wie einzelnes Objekt gehasht werden")
	}

	// Leere Argumente vs. leeres Objekt sowie unterschiedliche Tool-Namen
	emptySig := toolCallSignature("noop", "   ")
	emptyObjSig := toolCallSignature("noop", "{}")
	if emptySig == emptyObjSig {
		t.Fatalf("leere Roh-Argumente und {} dürfen nicht kollidieren")
	}
	if toolCallSignature("a", "b") == toolCallSignature("a\x00b", "") {
		t.Fatalf("Trennzeichen \\x00 sollte Tool-Name und Argumente eindeutig trennen")
	}
}

func TestLoopBreakerCountAndReset(t *testing.T) {
	b := newToolLoopBreaker(3)
	sigA := toolCallSignature("toolA", `{"x":1}`)
	sigB := toolCallSignature("toolB", `{"x":1}`)

	// 2 Fehlschläge für A, dann Erfolg mit OK == nil -> Reset
	b.recordResult(sigA, tools.Result{Text: "err1", OK: tools.BoolPtr(false)})
	b.recordResult(sigA, tools.Result{Text: "err2", OK: tools.BoolPtr(false)})
	if b.failCount != 2 || b.lastSig != sigA {
		t.Fatalf("unerwarteter Zustand nach 2 Fehlern: count=%d sig=%s", b.failCount, b.lastSig)
	}
	b.recordResult(sigA, tools.Result{Text: "poll ok", OK: nil})
	if b.failCount != 0 || b.lastSig != "" || b.shortCircuited {
		t.Fatalf("OK == nil hat Serie nicht zurückgesetzt: %+v", *b)
	}

	// 2 Fehlschläge für A, dann Erfolg mit OK == true -> Reset
	b.recordResult(sigA, tools.Result{Text: "err1", OK: tools.BoolPtr(false)})
	b.recordResult(sigA, tools.Result{Text: "err2", OK: tools.BoolPtr(false)})
	b.recordResult(sigA, tools.Result{Text: "ok", OK: tools.BoolPtr(true)})
	if b.failCount != 0 || b.lastSig != "" || b.shortCircuited {
		t.Fatalf("OK == true hat Serie nicht zurückgesetzt: %+v", *b)
	}

	// 2 Fehlschläge für A, dann Fehlschlag für B -> Reset auf B mit count=1
	b.recordResult(sigA, tools.Result{Text: "err1", OK: tools.BoolPtr(false)})
	b.recordResult(sigA, tools.Result{Text: "err2", OK: tools.BoolPtr(false)})
	b.recordResult(sigB, tools.Result{Text: "errB", OK: tools.BoolPtr(false)})
	if b.failCount != 1 || b.lastSig != sigB || b.shortCircuited {
		t.Fatalf("andere Signatur hat Serie nicht zurückgesetzt: %+v", *b)
	}

	// 3 Fehlschläge -> prepareBatch short-circuit -> erneuter Versuch -> abort
	b.reset()
	for i := 0; i < 3; i++ {
		b.recordResult(sigA, tools.Result{Text: "fail", OK: tools.BoolPtr(false)})
	}
	callA := llm.ToolCall{ID: "c1", Type: "function", Function: llm.ToolCallFunction{Name: "toolA", Arguments: `{"x":1}`}}
	_, decs, abortIdx := b.prepareBatch([]llm.ToolCall{callA})
	if abortIdx != -1 || len(decs) != 1 || decs[0] != loopBreakerShortCircuit {
		t.Fatalf("erwartet ShortCircuit bei Versuch 4, bekam decs=%v abortIdx=%d", decs, abortIdx)
	}
	b.recordShortCircuit(sigA)

	_, decs2, abortIdx2 := b.prepareBatch([]llm.ToolCall{callA})
	if abortIdx2 != 0 || decs2[0] != loopBreakerAbort {
		t.Fatalf("erwartet Abort bei Versuch 5, bekam decs=%v abortIdx=%d", decs2, abortIdx2)
	}
}

func TestMaxRepeatedToolErrorsConfigResolution(t *testing.T) {
	newCfgAgent := func(val any, hasKey bool) *Agent {
		base := t.TempDir()
		hooks := core.NewHookRegistry()
		cfg, err := core.NewConfigWithHooks(base, "", hooks)
		if err != nil {
			t.Fatal(err)
		}
		if hasKey {
			if err := cfg.Save(map[string]any{
				"agent": map[string]any{
					"maxRepeatedToolErrors": val,
				},
			}, false); err != nil {
				t.Fatal(err)
			}
		}
		return &Agent{Config: cfg}
	}

	var nilAgent *Agent
	if got := nilAgent.maxRepeatedToolErrors(); got != DefaultMaxRepeatedToolErrors {
		t.Fatalf("nil-Agent Limit = %d, erwartet %d", got, DefaultMaxRepeatedToolErrors)
	}

	agMissing := newCfgAgent(nil, false)
	if got := agMissing.maxRepeatedToolErrors(); got != DefaultMaxRepeatedToolErrors {
		t.Fatalf("fehlendes Config-Feld = %d, erwartet %d", got, DefaultMaxRepeatedToolErrors)
	}

	agFieldDisabled := newCfgAgent(5, true)
	agFieldDisabled.MaxRepeatedToolErrors = -1
	if got := agFieldDisabled.maxRepeatedToolErrors(); got != 0 {
		t.Fatalf("MaxRepeatedToolErrors=-1 = %d, erwartet 0", got)
	}

	agFieldOverride := newCfgAgent(1, true)
	agFieldOverride.MaxRepeatedToolErrors = 4
	if got := agFieldOverride.maxRepeatedToolErrors(); got != 4 {
		t.Fatalf("MaxRepeatedToolErrors=4 = %d, erwartet 4", got)
	}

	for _, tc := range []struct {
		name string
		val  any
		want int
	}{
		{name: "positive float64", val: float64(5), want: 5},
		{name: "positive json.Number", val: json.Number("2"), want: 2},
		{name: "zero int disables", val: 0, want: 0},
		{name: "zero float64 disables", val: float64(0), want: 0},
		{name: "negative disables", val: -2, want: 0},
		{name: "string invalid defaults", val: "2", want: DefaultMaxRepeatedToolErrors},
		{name: "bool invalid defaults", val: false, want: DefaultMaxRepeatedToolErrors},
		{name: "fractional float invalid defaults", val: 2.5, want: DefaultMaxRepeatedToolErrors},
		{name: "NaN invalid defaults", val: math.NaN(), want: DefaultMaxRepeatedToolErrors},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ag := newCfgAgent(tc.val, true)
			if got := ag.maxRepeatedToolErrors(); got != tc.want {
				t.Fatalf("maxRepeatedToolErrors(%v) = %d, erwartet %d", tc.val, got, tc.want)
			}
		})
	}
}

func assertAllToolCallsAnswered(t *testing.T, msgs []llm.Message) {
	t.Helper()
	for i := 0; i < len(msgs); i++ {
		if msgs[i].Role != "assistant" || len(msgs[i].ToolCalls) == 0 {
			continue
		}
		want := len(msgs[i].ToolCalls)
		if i+want >= len(msgs) {
			t.Fatalf("Assistant-Nachricht[%d] hat %d ToolCalls, aber nur %d Folgenachrichten im Verlauf", i, want, len(msgs)-1-i)
		}
		for j, tc := range msgs[i].ToolCalls {
			reply := msgs[i+1+j]
			if reply.Role != "tool" {
				t.Fatalf("Erwartet role=tool direkt nach Assistant-Nachricht[%d] für ToolCall %q (Index %d), bekam role=%q", i, tc.ID, j, reply.Role)
			}
			if reply.ToolCallID != tc.ID {
				t.Fatalf("Tool-Antwort an Position %d hat ToolCallID=%q, erwartet %q", i+1+j, reply.ToolCallID, tc.ID)
			}
		}
		i += want
	}
}

func TestAgentTurnLoopBreakerShortCircuitAndAbort(t *testing.T) {
	var round atomic.Int32
	var toolRuns atomic.Int32

	ag, store, toolsReg, _, _ := setupLoopTestAgent(t, func(_ context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
		r := round.Add(1)
		return llm.Response{
			Message: llm.Message{
				Role: "assistant",
				ToolCalls: []llm.ToolCall{
					{
						ID:   fmt.Sprintf("call_%d", r),
						Type: "function",
						Function: llm.ToolCallFunction{
							Name:      "fail_tool",
							Arguments: `{"b":2, "a":1}`,
						},
					},
				},
			},
		}, nil
	})

	toolsReg.Register(tools.Tool{
		Name: "fail_tool",
		Run: func(_ context.Context, _ map[string]any) (tools.Result, error) {
			toolRuns.Add(1)
			return tools.Result{Text: "Error: boom", OK: tools.BoolPtr(false)}, nil
		},
	})

	err := ag.Turn(context.Background(), "start")
	if !errors.Is(err, ErrRepeatedToolCallLoop) {
		t.Fatalf("erwartet ErrRepeatedToolCallLoop, bekam: %v", err)
	}
	if got := toolRuns.Load(); got != DefaultMaxRepeatedToolErrors {
		t.Fatalf("tools.Run Ausführungen = %d, erwartet %d (Versuche 4 und 5 müssen ohne tools.Run laufen)", got, DefaultMaxRepeatedToolErrors)
	}
	if got := round.Load(); got != 5 {
		t.Fatalf("LLM-Runden = %d, erwartet 5 (3 regulär + 1 Kurzschluss + 1 Abbruch)", got)
	}

	assertAllToolCallsAnswered(t, store.Messages())

	wantShortCircuit := "Error: identical failing tool call repeated 3 times in a row; do not retry the exact same arguments — inspect the error, adjust parameters, or report the blocker."
	wantAbort := "Error: " + repeatedToolCallLoopError("fail_tool").Error()
	var toolMsgs []string
	for _, m := range store.Messages() {
		if m.Role == "tool" {
			toolMsgs = append(toolMsgs, m.Text())
		}
	}
	if len(toolMsgs) != 5 {
		t.Fatalf("gespeicherte Tool-Nachrichten = %d, erwartet 5: %v", len(toolMsgs), toolMsgs)
	}
	for i := 0; i < 3; i++ {
		if toolMsgs[i] != "Error: boom" {
			t.Fatalf("Tool-Nachricht[%d] = %q, erwartet %q", i, toolMsgs[i], "Error: boom")
		}
	}
	if toolMsgs[3] != wantShortCircuit {
		t.Fatalf("Kurzschluss-Nachricht = %q, erwartet %q", toolMsgs[3], wantShortCircuit)
	}
	if toolMsgs[4] != wantAbort {
		t.Fatalf("Abbruch-Nachricht = %q, erwartet %q", toolMsgs[4], wantAbort)
	}
}

func TestAgentTurnLoopBreakerFollowUpTurnAfterAbort(t *testing.T) {
	var round atomic.Int32
	var toolRuns atomic.Int32
	var followUpReqMsgs []llm.Message

	ag, store, toolsReg, _, _ := setupLoopTestAgent(t, func(_ context.Context, _ *llm.Client, req llm.Request) (llm.Response, error) {
		r := round.Add(1)
		switch {
		case r <= 4:
			return llm.Response{
				Message: llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{
						{
							ID:   fmt.Sprintf("call_%d", r),
							Type: "function",
							Function: llm.ToolCallFunction{
								Name:      "fail_tool",
								Arguments: `{"x":1}`,
							},
						},
					},
				},
			}, nil
		case r == 5:
			// Batch mit abortIdx == 0 und einem weiteren Call dahinter: beide müssen beantwortet werden.
			return llm.Response{
				Message: llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{
						{ID: "abort_0", Type: "function", Function: llm.ToolCallFunction{Name: "fail_tool", Arguments: `{"x":1}`}},
						{ID: "skipped_1", Type: "function", Function: llm.ToolCallFunction{Name: "other_tool", Arguments: `{}`}},
					},
				},
			}, nil
		default:
			followUpReqMsgs = llm.CloneMessages(req.Messages)
			return llm.Response{
				Message: llm.Message{Role: "assistant", Content: "folge-turn erfolgreich"},
			}, nil
		}
	})

	var otherRuns atomic.Int32
	toolsReg.Register(tools.Tool{
		Name: "fail_tool",
		Run: func(_ context.Context, _ map[string]any) (tools.Result, error) {
			toolRuns.Add(1)
			return tools.Result{Text: "Error: boom", OK: tools.BoolPtr(false)}, nil
		},
	})
	toolsReg.Register(tools.Tool{
		Name: "other_tool",
		Run: func(_ context.Context, _ map[string]any) (tools.Result, error) {
			otherRuns.Add(1)
			return tools.Result{Text: "ok", OK: tools.BoolPtr(true)}, nil
		},
	})

	err := ag.Turn(context.Background(), "erster turn")
	if !errors.Is(err, ErrRepeatedToolCallLoop) {
		t.Fatalf("erwartet ErrRepeatedToolCallLoop, bekam: %v", err)
	}
	if got := toolRuns.Load(); got != 3 {
		t.Fatalf("fail_tool Ausführungen = %d, erwartet 3", got)
	}
	if got := otherRuns.Load(); got != 0 {
		t.Fatalf("other_tool darf bei abortIdx == 0 nicht ausgeführt werden, lief %dx", got)
	}
	assertAllToolCallsAnswered(t, store.Messages())

	// Folge-Turn muss mit konsistenter History (keine offenen tool_call_ids vor der neuen User-Nachricht) gelingen.
	if err := ag.Turn(context.Background(), "zweiter turn"); err != nil {
		t.Fatalf("Folge-Turn nach Loop-Breaker-Abbruch fehlgeschlagen: %v", err)
	}
	if len(followUpReqMsgs) == 0 {
		t.Fatal("Folge-Turn hat keinen LLM-Request gesendet")
	}
	assertAllToolCallsAnswered(t, followUpReqMsgs)
	lastReqMsg := followUpReqMsgs[len(followUpReqMsgs)-1]
	if lastReqMsg.Role != "user" || lastReqMsg.Text() != "zweiter turn" {
		t.Fatalf("letzte Nachricht im Folge-Turn-Request = %+v, erwartet user 'zweiter turn'", lastReqMsg)
	}
	finalMsgs := store.Messages()
	if finalMsgs[len(finalMsgs)-1].Text() != "folge-turn erfolgreich" {
		t.Fatalf("finale Antwort = %q, erwartet %q", finalMsgs[len(finalMsgs)-1].Text(), "folge-turn erfolgreich")
	}
}

func TestAgentTurnLoopBreakerRecoveryAndTurnIsolation(t *testing.T) {
	var round atomic.Int32
	var failRuns atomic.Int32

	ag, _, toolsReg, _, _ := setupLoopTestAgent(t, func(_ context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
		r := round.Add(1)
		switch {
		case r <= 4:
			// Runden 1-3: echte Fehlschläge mit variierter Key-Reihenfolge; Runde 4: Kurzschluss.
			args := `{"a":1,"b":2}`
			if r%2 == 0 {
				args = `{"b": 2, "a": 1}`
			}
			return llm.Response{
				Message: llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{
						{ID: fmt.Sprintf("r%d", r), Type: "function", Function: llm.ToolCallFunction{Name: "flaky", Arguments: args}},
					},
				},
			}, nil
		case r == 5:
			// Nach Kurzschluss geänderte Argumente -> Recovery!
			return llm.Response{
				Message: llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{
						{ID: "r5", Type: "function", Function: llm.ToolCallFunction{Name: "flaky", Arguments: `{"a":1,"b":3}`}},
					},
				},
			}, nil
		case r == 6:
			// Nach Recovery darf das ursprüngliche Argument-Paar wieder neu beginnen (1. Fehlversuch).
			return llm.Response{
				Message: llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{
						{ID: "r6", Type: "function", Function: llm.ToolCallFunction{Name: "flaky", Arguments: `{"a":1,"b":2}`}},
					},
				},
			}, nil
		default:
			return llm.Response{
				Message: llm.Message{Role: "assistant", Content: "erholt"},
			}, nil
		}
	})

	toolsReg.Register(tools.Tool{
		Name: "flaky",
		Run: func(_ context.Context, args map[string]any) (tools.Result, error) {
			failRuns.Add(1)
			if bVal, ok := args["b"].(float64); ok && bVal == 3 {
				return tools.Result{Text: "recovered", OK: tools.BoolPtr(true)}, nil
			}
			return tools.Result{Text: "fail", OK: tools.BoolPtr(false)}, nil
		},
	})

	if err := ag.Turn(context.Background(), "turn 1"); err != nil {
		t.Fatalf("Turn 1 sollte sich erholen, bekam Fehler: %v", err)
	}
	// Runden 1,2,3 (3x) + Runde 4 kurzgeschlossen (0x) + Runde 5 (1x) + Runde 6 (1x) = 5 Ausführungen.
	if got := failRuns.Load(); got != 5 {
		t.Fatalf("Tool-Ausführungen in Turn 1 = %d, erwartet 5", got)
	}

	// Turn 2: turn-lokaler Zähler startet wieder frisch bei 0 (3 Fehlschläge erlaubt, kein Kurzschluss).
	var turn2Round atomic.Int32
	var turn2Runs atomic.Int32
	ag2, _, toolsReg2, _, _ := setupLoopTestAgent(t, func(_ context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
		r := turn2Round.Add(1)
		if r <= 3 {
			return llm.Response{
				Message: llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{
						{ID: fmt.Sprintf("t2_%d", r), Type: "function", Function: llm.ToolCallFunction{Name: "fail", Arguments: `{"x":1}`}},
					},
				},
			}, nil
		}
		return llm.Response{Message: llm.Message{Role: "assistant", Content: "fertig"}}, nil
	})
	toolsReg2.Register(tools.Tool{
		Name: "fail",
		Run: func(_ context.Context, _ map[string]any) (tools.Result, error) {
			turn2Runs.Add(1)
			return tools.Result{Text: "fail", OK: tools.BoolPtr(false)}, nil
		},
	})
	if err := ag2.Turn(context.Background(), "turn A"); err != nil {
		t.Fatalf("turn A unerwarteter Fehler: %v", err)
	}
	turn2Round.Store(0)
	if err := ag2.Turn(context.Background(), "turn B"); err != nil {
		t.Fatalf("turn B unerwarteter Fehler (Zähler muss turn-lokal frisch sein): %v", err)
	}
	if got := turn2Runs.Load(); got != 6 {
		t.Fatalf("Tool-Ausführungen über zwei getrennte Turns = %d, erwartet 6", got)
	}
}

func TestAgentTurnLoopBreakerParallelBatchesDeterministicOrder(t *testing.T) {
	// Fall 1: Paralleler Batch [fail(slow), ok(fast)] setzt Serie zurück, obwohl ok(fast) früher fertig wird!
	t.Run("ok after fail in index order resets streak", func(t *testing.T) {
		var round atomic.Int32
		var failRuns atomic.Int32
		ag, _, toolsReg, _, _ := setupLoopTestAgent(t, func(_ context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
			r := round.Add(1)
			switch r {
			case 1, 2:
				return llm.Response{
					Message: llm.Message{
						Role: "assistant",
						ToolCalls: []llm.ToolCall{
							{ID: fmt.Sprintf("f%d", r), Type: "function", Function: llm.ToolCallFunction{Name: "slow_fail", Arguments: `{"k":1}`}},
						},
					},
				}, nil
			case 3:
				// Index 0: slow_fail (macht 3. Fehler, schläft 25ms), Index 1: fast_ok (sofort fertig -> setzt Serie zurück).
				return llm.Response{
					Message: llm.Message{
						Role: "assistant",
						ToolCalls: []llm.ToolCall{
							{ID: "p0", Type: "function", Function: llm.ToolCallFunction{Name: "slow_fail", Arguments: `{"k":1}`}},
							{ID: "p1", Type: "function", Function: llm.ToolCallFunction{Name: "fast_ok", Arguments: `{}`}},
						},
					},
				}, nil
			case 4:
				// Darf NICHT kurzgeschlossen werden, weil fast_ok bei Index 1 die Serie zurückgesetzt hat!
				return llm.Response{
					Message: llm.Message{
						Role: "assistant",
						ToolCalls: []llm.ToolCall{
							{ID: "f4", Type: "function", Function: llm.ToolCallFunction{Name: "slow_fail", Arguments: `{"k":1}`}},
						},
					},
				}, nil
			default:
				return llm.Response{Message: llm.Message{Role: "assistant", Content: "done"}}, nil
			}
		})

		toolsReg.Register(tools.Tool{
			Name: "slow_fail",
			Run: func(_ context.Context, _ map[string]any) (tools.Result, error) {
				n := failRuns.Add(1)
				if n == 3 {
					time.Sleep(25 * time.Millisecond)
				}
				return tools.Result{Text: "err", OK: tools.BoolPtr(false)}, nil
			},
		})
		toolsReg.Register(tools.Tool{
			Name: "fast_ok",
			Run: func(_ context.Context, _ map[string]any) (tools.Result, error) {
				return tools.Result{Text: "ok", OK: nil}, nil // OK == nil zählt ebenfalls als Erfolg
			},
		})

		if err := ag.Turn(context.Background(), "parallel order"); err != nil {
			t.Fatalf("Turn unerwarteter Fehler: %v", err)
		}
		if got := failRuns.Load(); got != 4 {
			t.Fatalf("slow_fail Ausführungen = %d, erwartet 4 (Index-1-Erfolg muss Serie zurückgesetzt haben)", got)
		}
	})

	// Fall 2: Nach 3 Fehlschlägen enthält Batch [c0(A), c1(B)] -> c0 kurzgeschlossen, c1 läuft regulär;
	// tools.group meldet nur die tatsächlich ausgeführte Gruppengröße (1).
	t.Run("short circuit index 0 allows different signature index 1", func(t *testing.T) {
		var round atomic.Int32
		var failRuns atomic.Int32
		var okRuns atomic.Int32

		ag, store, toolsReg, hooks, _ := setupLoopTestAgent(t, func(_ context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
			r := round.Add(1)
			switch {
			case r <= 3:
				return llm.Response{
					Message: llm.Message{
						Role: "assistant",
						ToolCalls: []llm.ToolCall{
							{ID: fmt.Sprintf("a%d", r), Type: "function", Function: llm.ToolCallFunction{Name: "bad", Arguments: `{"x":1}`}},
						},
					},
				}, nil
			case r == 4:
				return llm.Response{
					Message: llm.Message{
						Role: "assistant",
						ToolCalls: []llm.ToolCall{
							{ID: "sc0", Type: "function", Function: llm.ToolCallFunction{Name: "bad", Arguments: `{"x":1}`}},
							{ID: "ok1", Type: "function", Function: llm.ToolCallFunction{Name: "good", Arguments: `{}`}},
						},
					},
				}, nil
			default:
				return llm.Response{Message: llm.Message{Role: "assistant", Content: "recovered"}}, nil
			}
		})

		var groupMu sync.Mutex
		var groupSizes []int
		hooks.After("tools.group", 0, func(c *core.Call) error {
			if c != nil && len(c.Args) > 0 {
				if n, ok := c.Args[0].(int); ok {
					groupMu.Lock()
					groupSizes = append(groupSizes, n)
					groupMu.Unlock()
				}
			}
			return nil
		})

		toolsReg.Register(tools.Tool{
			Name: "bad",
			Run: func(_ context.Context, _ map[string]any) (tools.Result, error) {
				failRuns.Add(1)
				return tools.Result{Text: "bad", OK: tools.BoolPtr(false)}, nil
			},
		})
		toolsReg.Register(tools.Tool{
			Name: "good",
			Run: func(_ context.Context, _ map[string]any) (tools.Result, error) {
				okRuns.Add(1)
				return tools.Result{Text: "good", OK: tools.BoolPtr(true)}, nil
			},
		})

		if err := ag.Turn(context.Background(), "mixed batch"); err != nil {
			t.Fatalf("Turn unerwarteter Fehler: %v", err)
		}
		if got := failRuns.Load(); got != 3 {
			t.Fatalf("bad Ausführungen = %d, erwartet 3", got)
		}
		if got := okRuns.Load(); got != 1 {
			t.Fatalf("good Ausführungen = %d, erwartet 1", got)
		}
		groupMu.Lock()
		gotGroups := append([]int(nil), groupSizes...)
		groupMu.Unlock()
		if !slices.Equal(gotGroups, []int{1, 1, 1, 1}) {
			t.Fatalf("tools.group Größen = %v, erwartet [1 1 1 1] (nur tatsächlich gestartete Tools)", gotGroups)
		}
		assertAllToolCallsAnswered(t, store.Messages())
		var sawShortCircuit, sawGood bool
		for _, m := range store.Messages() {
			if m.Role == "tool" && m.ToolCallID == "sc0" && strings.Contains(m.Text(), "repeated 3 times in a row") {
				sawShortCircuit = true
			}
			if m.Role == "tool" && m.ToolCallID == "ok1" && m.Text() == "good" {
				sawGood = true
			}
		}
		if !sawShortCircuit || !sawGood {
			t.Fatalf("Tool-Ergebnisse unvollständig: shortCircuit=%v good=%v", sawShortCircuit, sawGood)
		}
	})

	// Fall 3: Nach 3 Fehlschlägen enthält Batch [sc0(A), ab1(A), skip2(B)] -> sc0 kurzgeschlossen via Keep,
	// ab1 und skip2 erhalten Abbruch-Tool-Result, B läuft nicht, State("tools")/tools.group werden für den Abbruch-Batch nicht ausgelöst.
	t.Run("same signature twice after limit short circuits first and aborts without tools hook", func(t *testing.T) {
		var round atomic.Int32
		var failRuns atomic.Int32
		var otherRuns atomic.Int32

		ag, store, toolsReg, hooks, _ := setupLoopTestAgent(t, func(_ context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
			r := round.Add(1)
			if r <= 3 {
				return llm.Response{
					Message: llm.Message{
						Role: "assistant",
						ToolCalls: []llm.ToolCall{
							{ID: fmt.Sprintf("a%d", r), Type: "function", Function: llm.ToolCallFunction{Name: "bad", Arguments: `{"x":1}`}},
						},
					},
				}, nil
			}
			return llm.Response{
				Message: llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{
						{ID: "sc0", Type: "function", Function: llm.ToolCallFunction{Name: "bad", Arguments: `{"x":1}`}},
						{ID: "ab1", Type: "function", Function: llm.ToolCallFunction{Name: "bad", Arguments: `{"x":1}`}},
						{ID: "skip2", Type: "function", Function: llm.ToolCallFunction{Name: "other", Arguments: `{}`}},
					},
				},
			}, nil
		})

		var hookMu sync.Mutex
		var groupSizes []int
		var toolsStates int
		hooks.After("tools.group", 0, func(c *core.Call) error {
			if c != nil && len(c.Args) > 0 {
				if n, ok := c.Args[0].(int); ok {
					hookMu.Lock()
					groupSizes = append(groupSizes, n)
					hookMu.Unlock()
				}
			}
			return nil
		})
		hooks.After("agent.state", 0, func(c *core.Call) error {
			if c != nil && len(c.Args) > 0 && c.Args[0] == "tools" {
				hookMu.Lock()
				toolsStates++
				hookMu.Unlock()
			}
			return nil
		})

		toolsReg.Register(tools.Tool{
			Name: "bad",
			Run: func(_ context.Context, _ map[string]any) (tools.Result, error) {
				failRuns.Add(1)
				return tools.Result{Text: "bad", OK: tools.BoolPtr(false)}, nil
			},
		})
		toolsReg.Register(tools.Tool{
			Name: "other",
			Run: func(_ context.Context, _ map[string]any) (tools.Result, error) {
				otherRuns.Add(1)
				return tools.Result{Text: "other", OK: tools.BoolPtr(true)}, nil
			},
		})

		err := ag.Turn(context.Background(), "double retry")
		if !errors.Is(err, ErrRepeatedToolCallLoop) {
			t.Fatalf("erwartet ErrRepeatedToolCallLoop, bekam: %v", err)
		}
		if got := failRuns.Load(); got != 3 {
			t.Fatalf("bad Ausführungen = %d, erwartet 3", got)
		}
		if got := otherRuns.Load(); got != 0 {
			t.Fatalf("other darf nach abortIdx > 0 nicht ausgeführt werden, lief %dx", got)
		}
		hookMu.Lock()
		gotGroups := append([]int(nil), groupSizes...)
		gotToolsStates := toolsStates
		hookMu.Unlock()
		if !slices.Equal(gotGroups, []int{1, 1, 1}) {
			t.Fatalf("tools.group Größen = %v, erwartet [1 1 1] (kein tools.group beim Abbruch-Batch)", gotGroups)
		}
		if gotToolsStates != 3 {
			t.Fatalf("State(\"tools\") Aufrufe = %d, erwartet 3 (kein State(\"tools\") beim Abbruch-Batch)", gotToolsStates)
		}
		assertAllToolCallsAnswered(t, store.Messages())

		wantAbort := "Error: " + repeatedToolCallLoopError("bad").Error()
		var sawSC0, sawAB1, sawSkip2 bool
		for _, m := range store.Messages() {
			if m.Role != "tool" {
				continue
			}
			switch m.ToolCallID {
			case "sc0":
				if strings.Contains(m.Text(), "repeated 3 times in a row") {
					sawSC0 = true
				}
			case "ab1":
				if m.Text() == wantAbort {
					sawAB1 = true
				}
			case "skip2":
				if m.Text() == wantAbort {
					sawSkip2 = true
				}
			}
		}
		if !sawSC0 || !sawAB1 || !sawSkip2 {
			t.Fatalf("Tool-Antworten beim Abbruch-Batch unvollständig: sc0=%v ab1=%v skip2=%v", sawSC0, sawAB1, sawSkip2)
		}
	})

	// Fall 4: Dokumentiertes Parallelitätsverhalten — nach 2 Fehlschlägen laufen im Batch [A, A]
	// beide Calls regulär über tools.Run (gesamt 4 Ausführungen), weil Ergebnisse erst nach tools.Run feststehen;
	// der nächste Versuch wird dann kurzgeschlossen und der darauffolgende bricht ab.
	t.Run("parallel duplicate calls before limit both run then next short circuits and aborts", func(t *testing.T) {
		var round atomic.Int32
		var runs atomic.Int32

		ag, store, toolsReg, _, _ := setupLoopTestAgent(t, func(_ context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
			r := round.Add(1)
			switch r {
			case 1, 2:
				return llm.Response{
					Message: llm.Message{
						Role: "assistant",
						ToolCalls: []llm.ToolCall{
							{ID: fmt.Sprintf("f%d", r), Type: "function", Function: llm.ToolCallFunction{Name: "bad", Arguments: `{"x":1}`}},
						},
					},
				}, nil
			case 3:
				return llm.Response{
					Message: llm.Message{
						Role: "assistant",
						ToolCalls: []llm.ToolCall{
							{ID: "p0", Type: "function", Function: llm.ToolCallFunction{Name: "bad", Arguments: `{"x":1}`}},
							{ID: "p1", Type: "function", Function: llm.ToolCallFunction{Name: "bad", Arguments: `{"x":1}`}},
						},
					},
				}, nil
			default:
				return llm.Response{
					Message: llm.Message{
						Role: "assistant",
						ToolCalls: []llm.ToolCall{
							{ID: fmt.Sprintf("after_%d", r), Type: "function", Function: llm.ToolCallFunction{Name: "bad", Arguments: `{"x":1}`}},
						},
					},
				}, nil
			}
		})

		toolsReg.Register(tools.Tool{
			Name: "bad",
			Run: func(_ context.Context, _ map[string]any) (tools.Result, error) {
				runs.Add(1)
				return tools.Result{Text: "bad", OK: tools.BoolPtr(false)}, nil
			},
		})

		err := ag.Turn(context.Background(), "parallel duplicates")
		if !errors.Is(err, ErrRepeatedToolCallLoop) {
			t.Fatalf("erwartet ErrRepeatedToolCallLoop, bekam: %v", err)
		}
		if got := runs.Load(); got != 4 {
			t.Fatalf("bad Ausführungen = %d, erwartet 4 (2 + paralleler Batch [A, A])", got)
		}
		if got := round.Load(); got != 5 {
			t.Fatalf("LLM-Runden = %d, erwartet 5 (2 einzeln + 1 Batch [A,A] + 1 Kurzschluss + 1 Abbruch)", got)
		}
		assertAllToolCallsAnswered(t, store.Messages())
		var sawSC bool
		for _, m := range store.Messages() {
			if m.Role == "tool" && m.ToolCallID == "after_4" && strings.Contains(m.Text(), "repeated 3 times in a row") {
				sawSC = true
			}
		}
		if !sawSC {
			t.Fatalf("erwartet Kurzschluss für after_4 nach parallelem Batch [A, A]")
		}
	})
}

func TestAgentTurnLoopBreakerConfiguration(t *testing.T) {
	t.Run("disabled via negative MaxRepeatedToolErrors", func(t *testing.T) {
		var round atomic.Int32
		var runs atomic.Int32
		ag, _, toolsReg, _, _ := setupLoopTestAgent(t, func(_ context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
			r := round.Add(1)
			if r <= 6 {
				return llm.Response{
					Message: llm.Message{
						Role: "assistant",
						ToolCalls: []llm.ToolCall{
							{ID: fmt.Sprintf("c%d", r), Type: "function", Function: llm.ToolCallFunction{Name: "fail", Arguments: `{"x":1}`}},
						},
					},
				}, nil
			}
			return llm.Response{Message: llm.Message{Role: "assistant", Content: "done"}}, nil
		})
		ag.MaxRepeatedToolErrors = -1
		toolsReg.Register(tools.Tool{
			Name: "fail",
			Run: func(_ context.Context, _ map[string]any) (tools.Result, error) {
				runs.Add(1)
				return tools.Result{Text: "err", OK: tools.BoolPtr(false)}, nil
			},
		})

		if err := ag.Turn(context.Background(), "disabled field"); err != nil {
			t.Fatalf("Turn unerwarteter Fehler: %v", err)
		}
		if got := runs.Load(); got != 6 {
			t.Fatalf("Tool-Ausführungen = %d, erwartet 6 ohne Kurzschluss", got)
		}
	})

	t.Run("disabled via config agent.maxRepeatedToolErrors <= 0", func(t *testing.T) {
		for _, cfgVal := range []int{0, -5} {
			var round atomic.Int32
			var runs atomic.Int32
			ag, _, toolsReg, _, _ := setupLoopTestAgent(t, func(_ context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
				r := round.Add(1)
				if r <= 6 {
					return llm.Response{
						Message: llm.Message{
							Role: "assistant",
							ToolCalls: []llm.ToolCall{
								{ID: fmt.Sprintf("c%d", r), Type: "function", Function: llm.ToolCallFunction{Name: "fail", Arguments: `{"x":1}`}},
							},
						},
					}, nil
				}
				return llm.Response{Message: llm.Message{Role: "assistant", Content: "done"}}, nil
			})
			if err := ag.Config.Save(map[string]any{
				"agent": map[string]any{
					"maxRepeatedToolErrors": cfgVal,
				},
			}, false); err != nil {
				t.Fatal(err)
			}
			toolsReg.Register(tools.Tool{
				Name: "fail",
				Run: func(_ context.Context, _ map[string]any) (tools.Result, error) {
					runs.Add(1)
					return tools.Result{Text: "err", OK: tools.BoolPtr(false)}, nil
				},
			})

			if err := ag.Turn(context.Background(), "disabled config"); err != nil {
				t.Fatalf("Turn (cfgVal=%d) unerwarteter Fehler: %v", cfgVal, err)
			}
			if got := runs.Load(); got != 6 {
				t.Fatalf("Tool-Ausführungen (cfgVal=%d) = %d, erwartet 6", cfgVal, got)
			}
		}
	})

	t.Run("custom limit via config agent.maxRepeatedToolErrors", func(t *testing.T) {
		var round atomic.Int32
		var runs atomic.Int32
		ag, store, toolsReg, _, _ := setupLoopTestAgent(t, func(_ context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
			r := round.Add(1)
			return llm.Response{
				Message: llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{
						{ID: fmt.Sprintf("c%d", r), Type: "function", Function: llm.ToolCallFunction{Name: "fail", Arguments: `{"x":1}`}},
					},
				},
			}, nil
		})
		if err := ag.Config.Save(map[string]any{
			"agent": map[string]any{
				"maxRepeatedToolErrors": 2,
			},
		}, false); err != nil {
			t.Fatal(err)
		}
		toolsReg.Register(tools.Tool{
			Name: "fail",
			Run: func(_ context.Context, _ map[string]any) (tools.Result, error) {
				runs.Add(1)
				return tools.Result{Text: "err", OK: tools.BoolPtr(false)}, nil
			},
		})

		err := ag.Turn(context.Background(), "custom limit")
		if !errors.Is(err, ErrRepeatedToolCallLoop) {
			t.Fatalf("erwartet ErrRepeatedToolCallLoop, bekam: %v", err)
		}
		if got := runs.Load(); got != 2 {
			t.Fatalf("Tool-Ausführungen = %d, erwartet 2", got)
		}
		wantShortCircuit := "Error: identical failing tool call repeated 2 times in a row; do not retry the exact same arguments — inspect the error, adjust parameters, or report the blocker."
		var sawShortCircuit bool
		for _, m := range store.Messages() {
			if m.Role == "tool" && m.Text() == wantShortCircuit {
				sawShortCircuit = true
			}
		}
		if !sawShortCircuit {
			t.Fatalf("erwartete Kurzschluss-Nachricht %q nicht im Store gefunden", wantShortCircuit)
		}
	})
}
