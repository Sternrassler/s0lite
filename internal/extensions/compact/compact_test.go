package compact

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/testutil"
	"github.com/Sternrassler/s0lite/internal/tools"
)

func setupCompactTestEnv(
	t *testing.T,
	apiFn llm.APIFunc,
) (*CompactExtension, *agent.Agent, *chat.Store, *core.Config, *core.HookRegistry, *core.CommandRegistry, *core.UI, *bytes.Buffer) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Setenv("NO_COLOR", "1")

	localDir := filepath.Join(base, "local")
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	cfg, err := core.NewConfigWithHooks(base, localDir, hooks)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Save(map[string]any{
		"provider": "openai",
		"model":    "gpt-test",
	}, false); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })

	store := chat.NewStore(cfg, hooks, cmds, ui)
	client := llm.NewClient(cfg, hooks, nil)
	if apiFn != nil {
		client.APIs = map[string]llm.APIFunc{
			"chat": apiFn,
		}
	}
	toolsReg := tools.NewRegistry(hooks)
	ag := agent.NewAgent(store, client, toolsReg, hooks, cmds, cfg)
	ag.Register(hooks, cmds)

	ctxExt := extensions.NewContextExtension(cfg, hooks)
	skillsExt := extensions.NewSkillsExtension(cfg, hooks, nil)
	compactExt := NewCompactExtension(cfg, hooks, store, client, ag, ui, ctxExt, skillsExt)
	testutil.InitPlugin(compactExt.Plugin(), hooks, cmds)

	return compactExt, ag, store, cfg, hooks, cmds, ui, &stdout
}

func TestCompactLimitsEstimateAndHook(t *testing.T) {
	ext, _, _, cfg, hooks, _, _, _ := setupCompactTestEnv(t, nil)

	// Standardwerte unabhängig vom Modell.
	compact, limit := ext.Limits()
	if compact != 150000 || limit != 200000 {
		t.Fatalf("Default Limits = (%d, %d), erwartet (150000, 200000)", compact, limit)
	}

	if err := cfg.Save(map[string]any{
		"model": "completely-different-model",
		"context": map[string]any{
			"compact": 80000,
			"limit":   120000,
		},
	}, false); err != nil {
		t.Fatal(err)
	}
	compact, limit = ext.Limits()
	if compact != 80000 || limit != 120000 {
		t.Fatalf("Konfigurierte Limits = (%d, %d), erwartet (80000, 120000)", compact, limit)
	}

	// Estimate: len(chars)/4 über Text und Tool-Calls, ohne Base64-Bilddaten.
	msgs := []llm.Message{
		{
			Role: "user",
			Content: []llm.ContentPart{
				{Type: "text", Text: strings.Repeat("a", 400)},
				{Type: "image_url", ImageURL: &llm.ImageURL{URL: "data:image/png;base64," + strings.Repeat("B", 40000)}},
			},
		},
		{
			Role: "assistant",
			ToolCalls: []llm.ToolCall{
				{
					ID:   "tc1",
					Type: "function",
					Function: llm.ToolCallFunction{
						Name:      "terminal",         // 8 chars
						Arguments: `{"command":"ls"}`, // 16 chars
					},
				},
			},
		},
	}
	// 400 + 8 + 16 = 424 chars => 424 / 4 = 106 tokens.
	if got := ext.Estimate(msgs); got != 106 {
		t.Fatalf("Estimate = %d, erwartet 106 (Base64-Daten dürfen nicht mitgezählt werden)", got)
	}

	// Eingebettete Base64-Data-URIs in Markdown, Tool-Outputs und Tool-Argumenten dürfen Estimate nicht aufblähen.
	embeddedMsgs := []llm.Message{
		{
			Role:    "user",
			Content: "siehe ![shot](data:image/png;base64," + strings.Repeat("B", 40000) + ") ende", // ohne URI: 20 chars
		},
		{
			Role:    "tool",
			Content: `{"img":"data:image/jpeg;base64,` + strings.Repeat("C", 40000) + `"}`, // ohne URI: 10 chars
		},
		{
			Role:    "user",
			Content: "data:image/svg+xml;charset=utf-8;base64," + strings.Repeat("D", 40000), // ohne URI: 0 chars
		},
		{
			Role: "assistant",
			ToolCalls: []llm.ToolCall{
				{
					ID:   "tc_img",
					Type: "function",
					// "show" (4 chars) + ohne URI: 10 chars
					Function: llm.ToolCallFunction{
						Name:      "show",
						Arguments: `{"b64":"data:image/png;base64,` + strings.Repeat("E", 40000) + `"}`,
					},
				},
			},
		},
	}
	// 20 + 10 + 0 + 4 + 10 = 44 chars => 44 / 4 = 11 tokens.
	if got := ext.Estimate(embeddedMsgs); got != 11 {
		t.Fatalf("Estimate mit eingebetteten Base64-Data-URIs = %d, erwartet 11", got)
	}
	// Normaler Text mit getrennten "data:" und ";base64," (keine Data-URI) bleibt vollständig gezählt.
	plainNonURI := "note data: text before ;base64,abc123"
	if got := ext.Estimate([]llm.Message{{Role: "user", Content: plainNonURI}}); got != len(plainNonURI)/4 {
		t.Fatalf("Estimate für normalen Text ohne Data-URI = %d, erwartet %d", got, len(plainNonURI)/4)
	}

	// compact.estimate Hook kann Schätzung erweitern.
	hooks.After("compact.estimate", 0, func(c *core.Call) error {
		if n, ok := c.Result.(int); ok {
			c.SetResult(n + 50)
		}
		return nil
	})
	if got := ext.Estimate(msgs); got != 156 {
		t.Fatalf("Estimate mit compact.estimate-Hook = %d, erwartet 156", got)
	}
}

func TestCompactSizeTrackingResetsAndStatusline(t *testing.T) {
	ext, ag, store, _, hooks, _, _, _ := setupCompactTestEnv(t, nil)

	// Vor Usage: reine Schätzung (400 chars = 100 tokens).
	msg1 := llm.Message{Role: "user", Content: strings.Repeat("x", 400)}
	if err := ag.Keep(context.Background(), msg1); err != nil {
		t.Fatal(err)
	}
	if got := ext.Size(); got != 100 {
		t.Fatalf("Size vor agent.count = %d, erwartet 100", got)
	}
	if got := ext.StatusItem(); got != "⊞ 100 (0%)" {
		t.Fatalf("StatusItem nach Keep = %q, erwartet \"⊞ 100\"", got)
	}

	// Statusline-Hook prüft Order -3 und core.StatusItem "context".
	statusMap := map[string]string{}
	if _, err := hooks.Invoke("statusline", nil, statusMap); err != nil {
		t.Fatal(err)
	}
	if statusMap["context"] != "⊞ 100 (0%)" {
		t.Fatalf("statusMap[\"context\"] = %q, erwartet \"⊞ 100\"", statusMap["context"])
	}

	// agent.count setzt Provider-TotalTokens, danach angehängte Keep-Nachricht addiert Delta.
	assistantMsg := llm.Message{Role: "assistant", Content: strings.Repeat("y", 200)}
	if err := ag.Keep(context.Background(), assistantMsg); err != nil {
		t.Fatal(err)
	}
	ag.Count(context.Background(), llm.Usage{PromptTokens: 900, CompletionTokens: 100, TotalTokens: 1000})
	if got := ext.Size(); got != 1000 {
		t.Fatalf("Size direkt nach agent.count = %d, erwartet 1000", got)
	}

	deltaMsg := llm.Message{Role: "user", Content: strings.Repeat("z", 800)} // +200 tokens
	if err := ag.Keep(context.Background(), deltaMsg); err != nil {
		t.Fatal(err)
	}
	if got := ext.Size(); got != 1200 {
		t.Fatalf("Size nach Delta-Keep = %d, erwartet 1200", got)
	}
	if got := ext.StatusItem(); got != "⊞ 1.2K (1%)" {
		t.Fatalf("StatusItem nach Delta-Keep = %q, erwartet \"⊞ 1.2K\"", got)
	}

	// Resume / Clear -> chat.start setzt auf komplette Schätzung zurück.
	prevID := store.ID()
	if err := store.ClearContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := ext.Size(); got != 0 {
		t.Fatalf("Size nach ClearContext = %d, erwartet 0", got)
	}
	if err := store.Resume(context.Background(), prevID); err != nil {
		t.Fatal(err)
	}
	// Geschätzte Summe aller 3 Nachrichten: (400 + 200 + 800) / 4 = 350.
	if got := ext.Size(); got != 350 {
		t.Fatalf("Size nach Resume (komplette Schätzung) = %d, erwartet 350", got)
	}
}

func TestCompactExecutionArchiveRebuildAndHooks(t *testing.T) {
	var seenReq llm.Request
	var sawCompactingState atomic.Bool
	var sawBusyDuringCompact atomic.Bool
	var countUsageSeen int

	var agRef *agent.Agent
	ext, ag, store, _, hooks, cmds, _, stdout := setupCompactTestEnv(t, func(_ context.Context, _ *llm.Client, req llm.Request) (llm.Response, error) {
		seenReq = req
		if agRef != nil && !agRef.Idle() {
			sawBusyDuringCompact.Store(true)
		}
		return llm.Response{
			Message: llm.Message{Role: "assistant", Content: "## Goal\nFertigstellen\n\n## Done\nTeil 1"},
			Usage:   llm.Usage{PromptTokens: 450, CompletionTokens: 50, TotalTokens: 500},
		}, nil
	})
	agRef = ag

	var statesMu sync.Mutex
	var statesSeen []string
	hooks.After("agent.state", 0, func(c *core.Call) error {
		if c != nil && len(c.Args) > 0 {
			if s, ok := c.Args[0].(string); ok {
				statesMu.Lock()
				statesSeen = append(statesSeen, s)
				statesMu.Unlock()
				if s == "Compacting" {
					sawCompactingState.Store(true)
				}
			}
		}
		return nil
	})
	hooks.After("agent.count", 0, func(c *core.Call) error {
		if u, ok := llm.ExtractUsageFromCall(c); ok {
			countUsageSeen = u.TotalTokens
		}
		return nil
	})
	hooks.After("compact.summary", 0, func(c *core.Call) error {
		cur, _ := c.Result.(string)
		c.SetResult(cur + "\n\nExtra hook info")
		return nil
	})

	// /compact bei leerer Konversation gibt klares Feedback aus.
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/compact"); err != nil || code != 0 {
		t.Fatalf("/compact leer Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(stdout.String(), "Nothing to compact") {
		t.Fatalf("/compact bei leerer Konversation sollte Feedback ausgeben, bekam: %q", stdout.String())
	}

	if err := ag.Opening(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := ag.Keep(context.Background(), llm.Message{Role: "user", Content: strings.Repeat("u", 4000)}); err != nil {
		t.Fatal(err)
	}
	if err := ag.Keep(context.Background(), llm.Message{Role: "assistant", Content: strings.Repeat("a", 4000)}); err != nil {
		t.Fatal(err)
	}
	ag.Count(context.Background(), llm.Usage{TotalTokens: 3000})

	var streamed bool
	hooks.After("agent.stream", 0, func(_ *core.Call) error {
		streamed = true
		return nil
	})

	// /compact mit Instruktionen ausführen.
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/compact keep file paths"); err != nil || code != 0 {
		t.Fatalf("/compact Fehler (%d, %v)", code, err)
	}

	if !sawCompactingState.Load() {
		t.Fatal("agent.State(\"Compacting\") wurde nicht gesetzt")
	}
	statesMu.Lock()
	gotStates := append([]string(nil), statesSeen...)
	statesMu.Unlock()
	if len(gotStates) < 2 || gotStates[len(gotStates)-2] != "Compacting" || gotStates[len(gotStates)-1] != "" {
		t.Fatalf("Standalone /compact State-Übergang unerwartet: %v", gotStates)
	}
	if !sawBusyDuringCompact.Load() {
		t.Fatal("Compact muss als agent.Work laufen (Idle() == false)")
	}
	if streamed {
		t.Fatal("Summary darf während Compaction nicht gestreamt werden")
	}
	if seenReq.OnText != nil {
		t.Fatal("Compaction-Request darf keinen OnText-Callback setzen")
	}
	if countUsageSeen != 500 {
		t.Fatalf("agent.Count Usage = %d, erwartet 500", countUsageSeen)
	}

	// Gesendete Nachrichten: bestehende unverändert + User-Prompt compaction (+ Instruktionen).
	if len(seenReq.Messages) != 4 {
		t.Fatalf("Gesendete Nachrichten = %d, erwartet 4 (system, user, assistant, compaction): %#v", len(seenReq.Messages), seenReq.Messages)
	}
	lastReqMsg := seenReq.Messages[3]
	if lastReqMsg.Role != "user" || !strings.Contains(lastReqMsg.Text(), "summarize our conversation as handoff") || !strings.Contains(lastReqMsg.Text(), "keep file paths") {
		t.Fatalf("Compaction-User-Prompt unerwartet: %#v", lastReqMsg)
	}

	// Konversation neu aufgebaut: System-Prompt + Summary-User-Nachricht inkl. Hook.
	msgs := store.Messages()
	if len(msgs) != 2 {
		t.Fatalf("Nachrichten nach Compaction = %d, erwartet 2: %#v", len(msgs), msgs)
	}
	if msgs[0].Role != "system" {
		t.Fatalf("Erste Nachricht muss System-Prompt sein, bekam %q", msgs[0].Role)
	}
	if msgs[1].Role != "user" || !strings.Contains(msgs[1].Text(), "Summary of our conversation so far:") || !strings.Contains(msgs[1].Text(), "Extra hook info") {
		t.Fatalf("Zweite Nachricht muss Summary + Hook sein: %#v", msgs[1])
	}

	// Archivierung als messages.1.jsonl prüfen.
	archivePath := filepath.Join(store.Dir(), "messages.1.jsonl")
	if _, err := os.Stat(archivePath); err != nil {
		t.Fatalf("Archiv %s wurde nicht angelegt: %v", archivePath, err)
	}

	// Nach Compaction wird komplett geschätzt (kein altes TotalTokens mehr).
	if got := ext.Size(); got != ext.Estimate(msgs) {
		t.Fatalf("Size nach Compaction = %d, erwartet geschätzt %d", got, ext.Estimate(msgs))
	}

	// Meldung "Context compacted <vorher> to <nachher> tokens".
	out := stdout.String()
	if !strings.Contains(out, "Context compacted 3.0K to ") || !strings.Contains(out, " tokens") {
		t.Fatalf("Compaction-Ausgabe unerwartet: %q", out)
	}
}

func TestCompactRollbackOnErrorAndCancel(t *testing.T) {
	// Fehlerfall: Konversation bleibt unverändert.
	extErr, agErr, storeErr, _, _, _, _, _ := setupCompactTestEnv(t, func(_ context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
		return llm.Response{}, errors.New("provider fehler")
	})
	if err := agErr.Keep(context.Background(), llm.Message{Role: "user", Content: "wichtig"}); err != nil {
		t.Fatal(err)
	}
	beforeMsgs := storeErr.Messages()
	if err := extErr.Compact(context.Background(), ""); err == nil {
		t.Fatal("Compact hätte Provider-Fehler zurückgeben müssen")
	}
	afterMsgs := storeErr.Messages()
	if len(afterMsgs) != len(beforeMsgs) || afterMsgs[0].Text() != "wichtig" {
		t.Fatalf("Konversation wurde bei Fehler verändert: %#v", afterMsgs)
	}
	if _, err := os.Stat(filepath.Join(storeErr.Dir(), "messages.1.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("Bei Fehler darf kein Archiv messages.1.jsonl entstehen")
	}

	// Abbruchfall (ctx canceled): Konversation bleibt unverändert.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	extCancel, agCancel, storeCancel, _, _, _, _, _ := setupCompactTestEnv(t, func(c context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
		return llm.Response{}, c.Err()
	})
	if err := agCancel.Keep(context.Background(), llm.Message{Role: "user", Content: "bleibt"}); err != nil {
		t.Fatal(err)
	}
	if err := extCancel.Compact(ctx, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("Compact Fehler bei Abbruch = %v, erwartet context.Canceled", err)
	}
	if got := storeCancel.Messages(); len(got) != 1 || got[0].Text() != "bleibt" {
		t.Fatalf("Konversation wurde bei Abbruch verändert: %#v", got)
	}

	// Fehler nach Complete/Count (z. B. in compact.summary): Konversation UND Usage-Zustand bleiben unverändert.
	extLate, agLate, storeLate, _, hooksLate, _, _, _ := setupCompactTestEnv(t, func(_ context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
		return llm.Response{
			Message: llm.Message{Role: "assistant", Content: "summary"},
			Usage:   llm.Usage{TotalTokens: 9999},
		}, nil
	})
	if err := agLate.Keep(context.Background(), llm.Message{Role: "user", Content: "unveraendert"}); err != nil {
		t.Fatal(err)
	}
	agLate.Count(context.Background(), llm.Usage{TotalTokens: 321})
	hooksLate.After("compact.summary", 0, func(_ *core.Call) error {
		return errors.New("summary hook fehler")
	})
	if err := extLate.Compact(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "summary hook fehler") {
		t.Fatalf("Compact hätte summary-Hook-Fehler liefern müssen, bekam: %v", err)
	}
	if got := extLate.Size(); got != 321 {
		t.Fatalf("Size nach spätem Compaction-Fehler = %d, erwartet unverändert 321", got)
	}
	if got := storeLate.Messages(); len(got) != 1 || got[0].Text() != "unveraendert" {
		t.Fatalf("Konversation wurde nach spätem Compaction-Fehler verändert: %#v", got)
	}
}

func TestCompactAutoAgentMoreWithToolCallsAndContinue(t *testing.T) {
	var round atomic.Int32
	var seenRound2Msgs []llm.Message
	var seenRound3Msgs []llm.Message

	_, ag, store, cfg, hooks, _, _, _ := setupCompactTestEnv(t, func(_ context.Context, _ *llm.Client, req llm.Request) (llm.Response, error) {
		// Compaction-Call hat keine Tools und endet mit compaction-Prompt.
		if len(req.Tools) == 0 && len(req.Messages) > 0 && strings.Contains(req.Messages[len(req.Messages)-1].Text(), "summarize our conversation as handoff") {
			return llm.Response{
				Message: llm.Message{Role: "assistant", Content: "Kompakte Zusammenfassung der Tool-Arbeit"},
				Usage:   llm.Usage{TotalTokens: 150},
			}, nil
		}

		r := round.Add(1)
		switch r {
		case 1:
			return llm.Response{
				Message: llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{
						{ID: "call_1", Type: "function", Function: llm.ToolCallFunction{Name: "echo", Arguments: `{}`}},
					},
				},
				Usage: llm.Usage{TotalTokens: 500}, // >= compact (400)
			}, nil
		case 2:
			seenRound2Msgs = llm.CloneMessages(req.Messages)
			return llm.Response{
				Message: llm.Message{Role: "assistant", Content: "Arbeit nach Compaction abgeschlossen"},
				Usage:   llm.Usage{TotalTokens: 100},
			}, nil
		default:
			seenRound3Msgs = llm.CloneMessages(req.Messages)
			return llm.Response{
				Message: llm.Message{Role: "assistant", Content: "unerwartet"},
			}, nil
		}
	})

	if err := cfg.Save(map[string]any{
		"context": map[string]any{
			"compact": 400,
			"limit":   1000,
		},
	}, false); err != nil {
		t.Fatal(err)
	}

	ag.Tools.Register(tools.Tool{
		Name: "echo",
		Run: func(_ context.Context, _ map[string]any) (tools.Result, error) {
			return tools.Result{Text: "tool-result-ok", OK: new(true)}, nil
		},
	})

	// Order -1 verifizieren (zwischen -2 und 0) sowie Mid-Turn-State-Wiederherstellung ("working").
	var traceMu sync.Mutex
	var orderTrace []string
	var statesTrace []string
	var sawMoreOrderCheck atomic.Bool

	hooks.After("agent.state", 0, func(c *core.Call) error {
		if c != nil && len(c.Args) > 0 {
			if s, ok := c.Args[0].(string); ok {
				traceMu.Lock()
				statesTrace = append(statesTrace, s)
				traceMu.Unlock()
			}
		}
		return nil
	})
	hooks.After("agent.more", -2, func(c *core.Call) error {
		if round.Load() == 1 {
			if _, err := os.Stat(filepath.Join(store.Dir(), "messages.1.jsonl")); !os.IsNotExist(err) {
				t.Errorf("Order -2 lief erst nach der Archivierung durch Order -1")
			}
			if dst, ok := c.Args[0].(*[]string); ok && dst != nil && len(*dst) != 0 {
				t.Errorf("Order -2 sah bereits injizierte Nachrichten: %#v", *dst)
			}
			traceMu.Lock()
			orderTrace = append(orderTrace, "order:-2")
			traceMu.Unlock()
		}
		return nil
	})
	hooks.After("compaction.finish", 0, func(_ *core.Call) error {
		if round.Load() == 1 {
			traceMu.Lock()
			orderTrace = append(orderTrace, "compact:-1")
			traceMu.Unlock()
		}
		return nil
	})
	hooks.After("agent.more", 0, func(c *core.Call) error {
		// Läuft nach CompactExtension (Order -1).
		if round.Load() == 1 {
			if _, err := os.Stat(filepath.Join(store.Dir(), "messages.1.jsonl")); err != nil {
				t.Errorf("Order 0 lief vor der Archivierung durch Order -1: %v", err)
			}
			dst, ok := c.Args[0].(*[]string)
			if !ok || dst == nil || len(*dst) == 0 || !strings.Contains((*dst)[0], "continue the work from the summary") {
				t.Errorf("Order 0 sah compaction-continue aus Order -1 nicht: %#v", dst)
			}
			traceMu.Lock()
			orderTrace = append(orderTrace, "order:0")
			traceMu.Unlock()
			sawMoreOrderCheck.Store(true)
		}
		return nil
	})

	if err := ag.Turn(context.Background(), "starte tool"); err != nil {
		t.Fatalf("Turn Fehler: %v", err)
	}
	if !sawMoreOrderCheck.Load() {
		t.Fatal("agent.more (Order 0) lief nicht nach Round 1")
	}
	traceMu.Lock()
	gotOrder := append([]string(nil), orderTrace...)
	gotStates := append([]string(nil), statesTrace...)
	traceMu.Unlock()
	if !slices.Equal(gotOrder, []string{"order:-2", "compact:-1", "order:0"}) {
		t.Fatalf("agent.more Ausführungsreihenfolge = %v, erwartet [order:-2 compact:-1 order:0]", gotOrder)
	}
	idxCompacting := slices.Index(gotStates, "Compacting")
	if idxCompacting < 0 || idxCompacting+1 >= len(gotStates) || gotStates[idxCompacting+1] != "working" {
		t.Fatalf("Mid-Turn-Compaction muss State \"working\" statt \"\" wiederherstellen: %v", gotStates)
	}
	if len(seenRound3Msgs) != 0 {
		t.Fatalf("Unerwartete 3. LLM-Runde: %#v", seenRound3Msgs)
	}

	// In Runde 2 müssen System-Prompt + Summary + compaction-continue gesendet worden sein.
	if len(seenRound2Msgs) != 3 {
		t.Fatalf("Runde 2 Nachrichten = %d, erwartet 3 (system, summary, compaction-continue): %#v", len(seenRound2Msgs), seenRound2Msgs)
	}
	if seenRound2Msgs[0].Role != "system" {
		t.Fatalf("Nachricht 0 in Runde 2 muss system sein: %#v", seenRound2Msgs[0])
	}
	if seenRound2Msgs[1].Role != "user" || !strings.Contains(seenRound2Msgs[1].Text(), "Kompakte Zusammenfassung der Tool-Arbeit") {
		t.Fatalf("Nachricht 1 in Runde 2 muss Summary sein: %#v", seenRound2Msgs[1])
	}
	if seenRound2Msgs[2].Role != "user" || !strings.Contains(seenRound2Msgs[2].Text(), "conversation was compacted mid-task: continue the work from the summary") {
		t.Fatalf("Nachricht 2 in Runde 2 muss compaction-continue sein: %#v", seenRound2Msgs[2])
	}

	// Im Archiv messages.1.jsonl steht tool-result direkt nach assistant tool_calls (keine Summary dazwischen).
	archiveRaw, err := os.ReadFile(filepath.Join(store.Dir(), "messages.1.jsonl"))
	if err != nil {
		t.Fatalf("Archiv messages.1.jsonl fehlt: %v", err)
	}
	archiveStr := string(archiveRaw)
	idxCall := strings.Index(archiveStr, `"tool_calls"`)
	idxResult := strings.Index(archiveStr, `"role":"tool"`)
	if idxCall < 0 || idxResult < idxCall {
		t.Fatalf("Archiv enthält kein Tool-Result nach Tool-Call:\n%s", archiveStr)
	}
	between := archiveStr[idxCall:idxResult]
	if strings.Contains(between, "Summary of our conversation") {
		t.Fatalf("Summary darf nicht zwischen Tool-Call und Tool-Result stehen:\n%s", archiveStr)
	}
}

func TestCompactKernelMessagePreCompactionAndLimitRejection(t *testing.T) {
	ext, ag, store, cfg, hooks, cmds, ui, _ := setupCompactTestEnv(t, func(_ context.Context, _ *llm.Client, req llm.Request) (llm.Response, error) {
		if len(req.Messages) > 0 && strings.Contains(req.Messages[len(req.Messages)-1].Text(), "summarize our conversation as handoff") {
			return llm.Response{
				Message: llm.Message{Role: "assistant", Content: "kurz"},
				Usage:   llm.Usage{TotalTokens: 50},
			}, nil
		}
		return llm.Response{
			Message: llm.Message{Role: "assistant", Content: "antwort"},
			Usage:   llm.Usage{TotalTokens: 80},
		}, nil
	})

	if err := cfg.Save(map[string]any{
		"context": map[string]any{
			"compact": 200,
			"limit":   500,
		},
	}, false); err != nil {
		t.Fatal(err)
	}

	var turnCalls atomic.Int32
	hooks.After("kernel.message", 0, func(c *core.Call) error {
		if c == nil || c.Err != nil {
			return nil
		}
		turnCalls.Add(1)
		text, _ := c.Args[0].(string)
		return ag.Turn(c.Context, text)
	})

	kernel := core.NewKernel(cfg, hooks, cmds, nil, ui)

	// Vorhandenen Kontext künstlich auf 450 Tokens setzen (1800 Zeichen).
	if err := ag.Keep(context.Background(), llm.Message{Role: "user", Content: strings.Repeat("h", 1800)}); err != nil {
		t.Fatal(err)
	}

	// 1. Nachricht mit ~100 Tokens (400 chars): 450 + 100 >= 500 -> kompaktiert vorab, passt danach -> Turn läuft!
	if err := kernel.Message(context.Background(), strings.Repeat("m", 400)); err != nil {
		t.Fatalf("Nachricht hätte nach Vorab-Compaction akzeptiert werden müssen: %v", err)
	}
	if turnCalls.Load() != 1 {
		t.Fatalf("Turn-Aufrufe = %d, erwartet 1", turnCalls.Load())
	}
	if _, err := os.Stat(filepath.Join(store.Dir(), "messages.1.jsonl")); err != nil {
		t.Fatalf("Vorab-Compaction hätte messages.1.jsonl anlegen müssen: %v", err)
	}

	// 2. Nachricht mit 600 Tokens (2400 chars): auch nach Compaction >= 500 -> wird abgelehnt, Turn wird übersprungen!
	hugeMsg := strings.Repeat("x", 2400)
	err := kernel.Message(context.Background(), hugeMsg)
	if err == nil || !strings.Contains(err.Error(), "Kontextlimit") || !strings.Contains(err.Error(), "/context <compact> <limit>") {
		t.Fatalf("Übergroße Nachricht hätte mit Kontextlimit-Fehler inkl. Hinweis abgelehnt werden müssen, bekam: %v", err)
	}
	if turnCalls.Load() != 1 {
		t.Fatalf("Nach Ablehnung durfte ag.Turn nicht aufgerufen werden (turnCalls=%d)", turnCalls.Load())
	}

	// 3. Schlägt Vorab-Compaction fehl, wird der Fehler mit Kontext gewrappt zurückgegeben.
	preFailErr := errors.New("upstream kaputt")
	_, agFail, _, cfgFail, hooksFail, cmdsFail, uiFail, _ := setupCompactTestEnv(t, func(_ context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
		return llm.Response{}, preFailErr
	})
	if err := cfgFail.Save(map[string]any{
		"context": map[string]any{
			"compact": 200,
			"limit":   500,
		},
	}, false); err != nil {
		t.Fatal(err)
	}
	if err := agFail.Keep(context.Background(), llm.Message{Role: "user", Content: strings.Repeat("h", 1800)}); err != nil {
		t.Fatal(err)
	}
	kernelFail := core.NewKernel(cfgFail, hooksFail, cmdsFail, nil, uiFail)
	err = kernelFail.Message(context.Background(), strings.Repeat("m", 400))
	if err == nil || !errors.Is(err, preFailErr) || !strings.Contains(err.Error(), "Vorab-Kompaktierung fehlgeschlagen") {
		t.Fatalf("Fehler bei Vorab-Compaction unerwartet: %v", err)
	}
	_ = ext
}

func TestCompactAgentMoreCoexistenceAndErrorWrapping(t *testing.T) {
	// Teil 1: Koexistenz von CompactExtension (Order -1), Order-0-agent.more-Konsument (wie session.BackgroundExtension)
	// und Attach/drainAttachments über mehrere Tool-Call-Steps ohne Doppelinjektion.
	var round atomic.Int32
	var seenRound2Msgs []llm.Message
	var seenRound3Msgs []llm.Message
	var bgPending atomic.Bool
	var agRef *agent.Agent

	_, ag, store, cfg, hooks, _, _, _ := setupCompactTestEnv(t, func(_ context.Context, _ *llm.Client, req llm.Request) (llm.Response, error) {
		if len(req.Tools) == 0 && len(req.Messages) > 0 && strings.Contains(req.Messages[len(req.Messages)-1].Text(), "summarize our conversation as handoff") {
			return llm.Response{
				Message: llm.Message{Role: "assistant", Content: "Kompakte Zusammenfassung"},
				Usage:   llm.Usage{TotalTokens: 100},
			}, nil
		}
		switch round.Add(1) {
		case 1:
			return llm.Response{
				Message: llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{
						{ID: "c1", Type: "function", Function: llm.ToolCallFunction{Name: "step1", Arguments: `{}`}},
					},
				},
				Usage: llm.Usage{TotalTokens: 500}, // >= compact (400)
			}, nil
		case 2:
			seenRound2Msgs = llm.CloneMessages(req.Messages)
			return llm.Response{
				Message: llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{
						{ID: "c2", Type: "function", Function: llm.ToolCallFunction{Name: "step2", Arguments: `{}`}},
					},
				},
				Usage: llm.Usage{TotalTokens: 120}, // < compact (400)
			}, nil
		default:
			seenRound3Msgs = llm.CloneMessages(req.Messages)
			return llm.Response{
				Message: llm.Message{Role: "assistant", Content: "fertig"},
				Usage:   llm.Usage{TotalTokens: 100},
			}, nil
		}
	})
	agRef = ag

	if err := cfg.Save(map[string]any{
		"context": map[string]any{
			"compact": 400,
			"limit":   1000,
		},
	}, false); err != nil {
		t.Fatal(err)
	}

	ag.Tools.Register(tools.Tool{
		Name: "step1",
		Run: func(ctx context.Context, _ map[string]any) (tools.Result, error) {
			if err := agRef.Attach(ctx, "attach-from-step1"); err != nil {
				return tools.Result{}, err
			}
			bgPending.Store(true)
			return tools.Result{Text: "ok1", OK: new(true)}, nil
		},
	})
	ag.Tools.Register(tools.Tool{
		Name: "step2",
		Run: func(_ context.Context, _ map[string]any) (tools.Result, error) {
			return tools.Result{Text: "ok2", OK: new(true)}, nil
		},
	})

	// Order-0-Konsument analog session.BackgroundExtension.onAgentMore (einmaliges Draining).
	hooks.After("agent.more", 0, func(c *core.Call) error {
		if !bgPending.Swap(false) || c == nil {
			return nil
		}
		if dst, ok := c.Args[0].(*[]string); ok && dst != nil {
			*dst = append(*dst, "[system] Background session 0 has finished\nbg-done")
		}
		if _, ok := c.Result.(bool); ok {
			c.SetResult(true)
		}
		return nil
	})

	if err := ag.Turn(context.Background(), "starte mehrstufig"); err != nil {
		t.Fatalf("Turn Fehler: %v", err)
	}

	countSubstring := func(msgs []llm.Message, sub string) int {
		n := 0
		for _, m := range msgs {
			if strings.Contains(m.Text(), sub) {
				n++
			}
		}
		return n
	}

	for name, msgs := range map[string][]llm.Message{
		"round2": seenRound2Msgs,
		"round3": seenRound3Msgs,
		"store":  store.Messages(),
	} {
		for _, marker := range []string{
			"continue the work from the summary",
			"Background session 0 has finished",
			"attach-from-step1",
		} {
			if got := countSubstring(msgs, marker); got != 1 {
				t.Fatalf("%s: Marker %q erschien %dx statt 1x (Doppelinjektion/Verlust): %#v", name, marker, got, msgs)
			}
		}
	}

	// Teil 2: Fehler bei Auto-Compaction in agent.more enthält klaren Kontext und erhält Konversation.
	autoErr := errors.New("provider timeout")
	_, agAutoErr, storeAutoErr, cfgAutoErr, _, _, _, _ := setupCompactTestEnv(t, func(_ context.Context, _ *llm.Client, req llm.Request) (llm.Response, error) {
		if len(req.Tools) == 0 && len(req.Messages) > 0 && strings.Contains(req.Messages[len(req.Messages)-1].Text(), "summarize our conversation as handoff") {
			return llm.Response{}, autoErr
		}
		return llm.Response{
			Message: llm.Message{Role: "assistant", Content: "antwort"},
			Usage:   llm.Usage{TotalTokens: 300}, // >= compact (200)
		}, nil
	})
	if err := cfgAutoErr.Save(map[string]any{
		"context": map[string]any{
			"compact": 200,
			"limit":   1000,
		},
	}, false); err != nil {
		t.Fatal(err)
	}
	err := agAutoErr.Turn(context.Background(), "frage")
	if err == nil || !errors.Is(err, autoErr) || !strings.Contains(err.Error(), "automatische Kompaktierung fehlgeschlagen") {
		t.Fatalf("Auto-Compaction-Fehler unerwartet: %v", err)
	}
	finalMsgs := storeAutoErr.Messages()
	if len(finalMsgs) < 2 || finalMsgs[len(finalMsgs)-1].Text() != "antwort" {
		t.Fatalf("Konversation wurde nach fehlgeschlagener Auto-Compaction verändert: %#v", finalMsgs)
	}
}

func TestContextCommandBreakdownCacheReportAndLimitSaving(t *testing.T) {
	ext, ag, _, cfg, hooks, cmds, ui, stdout := setupCompactTestEnv(t, nil)

	// CacheExtension registrieren und mit 2 Requests befüllen (1. Request wird ignoriert).
	cacheExt := NewCacheExtension(cfg, hooks)
	testutil.InitPlugin(cacheExt.Plugin(), hooks, nil)
	_, _ = hooks.Invoke("llm.complete", nil, llm.Response{
		Usage: llm.Usage{PromptTokens: 10000, CachedTokens: 0},
	})
	_, _ = hooks.Invoke("llm.complete", nil, llm.Response{
		Usage: llm.Usage{PromptTokens: 42000, CachedTokens: 40740},
	})
	st := cacheExt.Stats()
	if st.LastKnown != 42000 || st.Last != 40740 || st.LastPercent != 97 {
		t.Fatalf("CacheStats unerwartet: %#v", st)
	}

	// AGENTS.md und Skill im vertrauten Arbeitsverzeichnis anlegen.
	projDir := cfg.Cwd
	if err := core.SetTrust(projDir, true); err != nil {
		t.Fatal(err)
	}
	agentsPath := filepath.Join(projDir, "AGENTS.md")
	if err := os.WriteFile(agentsPath, []byte(strings.Repeat("rule ", 400)), 0o600); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(projDir, ".s0lite", "skills", "demo")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: demo\ndescription: demo skill\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ext.skillsExt().Discover()

	// Konversation mit großer Nachricht, damit Conversation ganz oben im Breakdown steht.
	if err := ag.Keep(context.Background(), llm.Message{Role: "user", Content: strings.Repeat("c", 32000)}); err != nil {
		t.Fatal(err)
	}

	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/context"); err != nil || code != 0 {
		t.Fatalf("/context Fehler (%d, %v)", code, err)
	}
	out := stdout.String()

	if !strings.Contains(out, "8.0K used · compacts at 150K · limit 200K") {
		t.Fatalf("/context Header unerwartet:\n%s", out)
	}
	if !strings.Contains(out, "Estimated context window breakdown:") {
		t.Fatalf("/context Breakdown-Überschrift fehlt:\n%s", out)
	}
	for _, want := range []string{
		"Conversation",
		"System prompt",
		"Skills",
		"AGENTS.md",
		"Prompt cache hits, of the tokens the provider had seen before:",
		"Last request  97% 41K of 42K",
		"Conversation  97% 41K of 42K",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("/context Ausgabe fehlt %q:\n%s", want, out)
		}
	}

	// Absteigende Sortierung und Zeilenformat (<pct>% ~<size>  <label>) exakt gegen Breakdown prüfen.
	breakdown := ext.Breakdown(context.Background())
	if len(breakdown) != 4 {
		t.Fatalf("Breakdown-Einträge = %d, erwartet 4: %#v", len(breakdown), breakdown)
	}
	if breakdown[0].Label != "Conversation" || breakdown[0].Tokens != 8000 {
		t.Fatalf("Erster Breakdown-Eintrag = %#v, erwartet Conversation mit 8000 Tokens", breakdown[0])
	}
	for i := 1; i < len(breakdown); i++ {
		if breakdown[i-1].Tokens < breakdown[i].Tokens {
			t.Fatalf("Breakdown nicht absteigend sortiert bei Index %d: %#v", i, breakdown)
		}
	}
	wantLabels := map[string]bool{
		"Conversation":                     false,
		extensions.ShortenHome(agentsPath): false,
		"System prompt":                    false,
		"Skills":                           false,
	}
	for _, it := range breakdown {
		if _, ok := wantLabels[it.Label]; ok {
			wantLabels[it.Label] = true
		}
	}
	for lbl, found := range wantLabels {
		if !found {
			t.Fatalf("Breakdown fehlt erwartete Kategorie %q: %#v", lbl, breakdown)
		}
	}

	afterHeader := strings.SplitN(out, "Estimated context window breakdown:\n", 2)
	if len(afterHeader) != 2 {
		t.Fatalf("Breakdown-Sektion nicht gefunden:\n%s", out)
	}
	sections := strings.SplitN(afterHeader[1], "\n\nPrompt cache hits, of the tokens the provider had seen before:\n", 2)
	if len(sections) != 2 {
		t.Fatalf("Cache-Report-Sektion nicht sauber getrennt:\n%s", out)
	}
	breakdownLines := strings.Split(sections[0], "\n")
	if len(breakdownLines) != len(breakdown) {
		t.Fatalf("Breakdown-Zeilenanzahl = %d, erwartet %d:\n%s", len(breakdownLines), len(breakdown), sections[0])
	}
	for i, it := range breakdown {
		wantLine := fmt.Sprintf("  %3d%% ~%s  %s", calcContextPercent(it.Tokens, 200000), core.Number(it.Tokens), termtext.SanitizeTerminalText(it.Label))
		if breakdownLines[i] != wantLine {
			t.Fatalf("Breakdown-Zeile %d = %q, erwartet %q", i, breakdownLines[i], wantLine)
		}
	}
	cacheLines := strings.Split(strings.TrimRight(sections[1], "\n"), "\n")
	wantCacheLines := []string{
		"  Last request  97% 41K of 42K",
		"  Conversation  97% 41K of 42K",
	}
	if !slices.Equal(cacheLines, wantCacheLines) {
		t.Fatalf("Cache-Report-Zeilen = %#v, erwartet %#v", cacheLines, wantCacheLines)
	}

	// Absteigende Sortierung prüfen: Conversation (8.0K) vor AGENTS.md (~500) vor Skills.
	idxConv := strings.Index(out, "4% ~8.0K  Conversation")
	idxAgents := strings.Index(out, "AGENTS.md")
	idxSkills := strings.Index(out, "Skills")
	if idxConv < 0 || idxAgents < 0 || idxSkills < 0 || !(idxConv < idxAgents && idxAgents < idxSkills) {
		t.Fatalf("Breakdown-Sortierung nicht absteigend (conv=%d agents=%d skills=%d):\n%s", idxConv, idxAgents, idxSkills, out)
	}

	// /context mit ungültigen Argumenten (größerer Wert zuerst) ablehnen.
	if code, err := cmds.Run(context.Background(), "/context 200k 150k"); err == nil || code == 0 {
		t.Fatal("/context 200k 150k hätte fehlschlagen müssen")
	}
	if code, err := cmds.Run(context.Background(), "/context 100k"); err == nil || code == 0 {
		t.Fatal("/context mit nur 1 Argument hätte fehlschlagen müssen")
	}

	// /context 150k 200k speichert Limits persistent und löst agent.Note aus.
	var noteCmd, noteResult string
	hooks.After("agent.note", 0, func(c *core.Call) error {
		if c != nil && len(c.Args) >= 2 {
			noteCmd, _ = c.Args[0].(string)
			noteResult, _ = c.Args[1].(string)
		}
		return nil
	})

	if code, err := cmds.Run(context.Background(), "/context 120k 180000"); err != nil || code != 0 {
		t.Fatalf("/context 120k 180000 Fehler (%d, %v)", code, err)
	}
	compactLim, hardLim := ext.Limits()
	if compactLim != 120000 || hardLim != 180000 {
		t.Fatalf("Gespeicherte Limits = (%d, %d), erwartet (120000, 180000)", compactLim, hardLim)
	}
	if noteCmd != "context" || !strings.Contains(noteResult, "120K") || !strings.Contains(noteResult, "180K") {
		t.Fatalf("agent.Note nach /context unerwartet: cmd=%q res=%q", noteCmd, noteResult)
	}
	_ = ui
}
