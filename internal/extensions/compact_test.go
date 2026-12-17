package extensions

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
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

	ctxExt := NewContextExtension(cfg, hooks)
	skillsExt := NewSkillsExtension(cfg, hooks, nil)
	compactExt := NewCompactExtension(cfg, hooks, store, client, ag, ui, ctxExt, skillsExt)
	compactExt.Register(hooks, cmds)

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
	if got := ext.StatusItem(); got != "⊞ 100" {
		t.Fatalf("StatusItem nach Keep = %q, erwartet \"⊞ 100\"", got)
	}

	// Statusline-Hook prüft Order -3 und Item "context".
	statusMap := map[string]string{}
	if _, err := hooks.Invoke("statusline", nil, statusMap); err != nil {
		t.Fatal(err)
	}
	if statusMap["context"] != "⊞ 100" {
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
	if got := ext.StatusItem(); got != "⊞ 1.2K" {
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

	hooks.After("agent.state", 0, func(c *core.Call) error {
		if c != nil && len(c.Args) > 0 && c.Args[0] == "Compacting" {
			sawCompactingState.Store(true)
		}
		return nil
	})
	hooks.After("agent.count", 0, func(c *core.Call) error {
		if u, ok := extractUsageFromCountCall(c); ok {
			countUsageSeen = u.TotalTokens
		}
		return nil
	})
	hooks.After("compact.summary", 0, func(c *core.Call) error {
		cur, _ := c.Result.(string)
		c.SetResult(cur + "\n\nExtra hook info")
		return nil
	})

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
			return tools.Result{Text: "tool-result-ok", OK: tools.BoolPtr(true)}, nil
		},
	})

	// Prüfen, dass im Archiv zwischen Tool-Call und Tool-Result keine Summary steht.
	var sawMoreOrderCheck atomic.Bool
	hooks.After("agent.more", 0, func(c *core.Call) error {
		// Läuft nach CompactExtension (Order -1).
		if round.Load() == 1 {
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
	if err == nil || !strings.Contains(err.Error(), "Kontextlimit") {
		t.Fatalf("Übergroße Nachricht hätte mit Kontextlimit-Fehler abgelehnt werden müssen, bekam: %v", err)
	}
	if turnCalls.Load() != 1 {
		t.Fatalf("Nach Ablehnung durfte ag.Turn nicht aufgerufen werden (turnCalls=%d)", turnCalls.Load())
	}
	_ = ext
}

func TestContextCommandBreakdownCacheReportAndLimitSaving(t *testing.T) {
	ext, ag, _, cfg, hooks, cmds, ui, stdout := setupCompactTestEnv(t, nil)

	// CacheExtension registrieren und mit 2 Requests befüllen (1. Request wird ignoriert).
	cacheExt := NewCacheExtension(cfg, hooks)
	cacheExt.RegisterHooks(hooks)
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
