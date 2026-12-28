package compact

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/extensions/session"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/plugins/heal"
	"github.com/Sternrassler/s0lite/internal/terminal"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func findItemByTitle(items []core.StatusItem, title string) (core.StatusItem, bool) {
	for _, it := range items {
		if it.Title == title {
			return it, true
		}
	}
	return core.StatusItem{}, false
}

func newTestUsageHarness(t *testing.T) (*core.Config, *core.HookRegistry, *chat.Store, *UsageExtension, *extensions.StatuslineExtension) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	workDir := filepath.Join(base, "user", "proj")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	hooks := core.NewHookRegistry()
	cfg, err := core.NewConfigWithHooks(workDir, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetHookRegistry(hooks)

	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	cmds := core.NewCommandRegistry()
	store := chat.NewStore(cfg, hooks, cmds, ui)
	store.Start(nil)
	t.Cleanup(store.End)

	usageExt := NewUsageExtension(cfg, hooks, store)
	usageExt.Now = func() time.Time { return time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC) }
	testutil.InitPlugin(usageExt.Plugin(), hooks, nil)

	statuslineExt := extensions.NewStatuslineExtension(cfg, hooks, ui)
	testutil.InitPlugin(statuslineExt.Plugin(), hooks, nil)

	return cfg, hooks, store, usageExt, statuslineExt
}

func TestUsageInitialItemsAndCostFormatting(t *testing.T) {
	cfg, hooks, _, _, statuslineExt := newTestUsageHarness(t)
	if err := cfg.Save(map[string]any{
		"provider": "anthropic",
		"model":    "claude-sonnet-4-6",
	}, false); err != nil {
		t.Fatal(err)
	}

	// Startzustand: 0 Tokens, 0,00 $, keine Limits.
	items := statuslineExt.Items()
	for _, want := range []struct {
		title string
		text  string
	}{
		{"input", "↓ 0"},
		{"output", "↑ 0"},
		{"token_cache", "⟲ 0"},
		{"cost", "¤ 0,00 $"},
		{"limits", ""},
	} {
		it, ok := findItemByTitle(items, want.title)
		if !ok {
			t.Fatalf("core.StatusItem %q fehlt in %#v", want.title, items)
		}
		if it.Text != want.text {
			t.Fatalf("Initial core.StatusItem %q = %q, erwartet %q", want.title, it.Text, want.text)
		}
	}

	// 1. Aufruf: winzige Nutzung -> "< 0,01 $", Cache Read + Write anzeigen.
	_, err := hooks.Invoke("llm.complete", func(_ *core.Call) (any, error) {
		return llm.Response{
			Provider: "anthropic",
			Model:    "claude-sonnet-4-6",
			Message:  llm.Message{Role: "assistant", Content: "ok"},
			Usage: llm.Usage{
				PromptTokens:     1000,
				CompletionTokens: 100,
				CachedTokens:     500,
				CacheWriteTokens: 100,
			},
		}, nil
	}, llm.Request{Model: "claude-sonnet-4-6"})
	if err != nil {
		t.Fatal(err)
	}

	items = statuslineExt.Items()
	if it, _ := findItemByTitle(items, "input"); it.Text != "↓ 1.0K" {
		t.Fatalf("input = %q, erwartet %q", it.Text, "↓ 1.0K")
	}
	if it, _ := findItemByTitle(items, "output"); it.Text != "↑ 100" {
		t.Fatalf("output = %q, erwartet %q", it.Text, "↑ 100")
	}
	if it, _ := findItemByTitle(items, "token_cache"); it.Text != "⟲ 500+100 (50%)" {
		t.Fatalf("token_cache = %q, erwartet %q", it.Text, "⟲ 500+100 (50%)")
	}
	if it, _ := findItemByTitle(items, "cost"); it.Text != "¤ < 0,01 $" {
		t.Fatalf("cost = %q, erwartet %q", it.Text, "¤ < 0,01 $")
	}

	// 2. Aufruf: unbekanntes Modell mit providerseitigem ReportedCostUSD = 0.42 USD.
	reported := 0.42
	_, err = hooks.Invoke("llm.complete", func(_ *core.Call) (any, error) {
		return llm.Response{
			Provider: "openrouter",
			Model:    "openrouter/custom-reported-model",
			Message:  llm.Message{Role: "assistant", Content: "ok"},
			Usage: llm.Usage{
				PromptTokens:     500,
				CompletionTokens: 50,
				ReportedCostUSD:  &reported,
			},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	items = statuslineExt.Items()
	if it, _ := findItemByTitle(items, "input"); it.Text != "↓ 1.5K" {
		t.Fatalf("input nach 2. Call = %q, erwartet %q", it.Text, "↓ 1.5K")
	}
	if it, _ := findItemByTitle(items, "cost"); it.Text != "¤ 0,42 $" {
		t.Fatalf("cost nach 2. Call = %q, erwartet %q", it.Text, "¤ 0,42 $")
	}

	// 3. Aufruf: unbekanntes Modell ohne Preis -> Präfix "≥ " vor bekannter Summe.
	_, err = hooks.Invoke("llm.complete", func(_ *core.Call) (any, error) {
		return llm.Response{
			Provider: "custom",
			Model:    "unknown-local-model-xyz",
			Message:  llm.Message{Role: "assistant", Content: "ok"},
			Usage: llm.Usage{
				PromptTokens:     100,
				CompletionTokens: 10,
			},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	items = statuslineExt.Items()
	if it, _ := findItemByTitle(items, "cost"); it.Text != "¤ ≥ 0,42 $" {
		t.Fatalf("cost mit unbepreistem Call = %q, erwartet %q", it.Text, "¤ ≥ 0,42 $")
	}
}

func TestUsageUncostedOnlyShowsUnbekanntAndPricingOverrideApplies(t *testing.T) {
	cfg, hooks, _, usageExt, statuslineExt := newTestUsageHarness(t)

	// Erst unbekanntes Modell ohne Override -> "¤ unbekannt".
	_, err := hooks.Invoke("llm.complete", func(_ *core.Call) (any, error) {
		return llm.Response{
			Model:   "my-custom-model",
			Message: llm.Message{Role: "assistant", Content: "hi"},
			Usage: llm.Usage{
				PromptTokens:     1_000_000,
				CompletionTokens: 100_000,
			},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if it, _ := findItemByTitle(statuslineExt.Items(), "cost"); it.Text != "¤ unbekannt" {
		t.Fatalf("cost ohne Preis = %q, erwartet %q", it.Text, "¤ unbekannt")
	}

	// Jetzt Chat resetten und Override unter "pricing" in Config hinterlegen.
	if _, err := hooks.Invoke("chat.new", nil); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Save(map[string]any{
		"pricing": map[string]any{
			"my-custom-model": map[string]any{
				"input":  2.5,
				"output": 10.0,
			},
		},
	}, false); err != nil {
		t.Fatal(err)
	}
	usageExt.SyncConfig()

	_, err = hooks.Invoke("llm.complete", func(_ *core.Call) (any, error) {
		return llm.Response{
			Model:   "my-custom-model",
			Message: llm.Message{Role: "assistant", Content: "hi"},
			Usage: llm.Usage{
				PromptTokens:     1_000_000,
				CompletionTokens: 100_000,
			},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// 1M * 2.50 + 0.1M * 10.00 = 3,50 $
	if it, _ := findItemByTitle(statuslineExt.Items(), "cost"); it.Text != "¤ 3,50 $" {
		t.Fatalf("cost mit Override = %q, erwartet %q", it.Text, "¤ 3,50 $")
	}
}

func TestUsageHealDeduplicationWithRealHealExtension(t *testing.T) {
	cfg, hooks, _, _, statuslineExt := newTestUsageHarness(t)

	client := llm.NewClient(cfg, hooks, nil)
	healExt := heal.NewExtension(cfg, hooks, client)
	testutil.InitPlugin(healExt.Plugin(), hooks, nil)

	attempts := 0
	hooks.Before("llm.api", 0, func(call *core.Call) error {
		fn := llm.APIFunc(func(_ context.Context, _ *llm.Client, req llm.Request) (llm.Response, error) {
			attempts++
			if attempts == 1 {
				// Leere Antwort beim ersten Versuch -> Heal wiederholt.
				return llm.Response{
					Provider: "anthropic",
					Model:    "claude-sonnet-4-6",
					Message:  llm.Message{Role: "assistant", Content: ""},
					Usage: llm.Usage{
						PromptTokens:     100,
						CompletionTokens: 5,
					},
				}, nil
			}
			// Zweiter Versuch liefert gültige Antwort.
			return llm.Response{
				Provider: "anthropic",
				Model:    "claude-sonnet-4-6",
				Message:  llm.Message{Role: "assistant", Content: "Antwort nach Retry"},
				Usage: llm.Usage{
					PromptTokens:     120,
					CompletionTokens: 20,
				},
			}, nil
		})
		call.SetResult(fn)
		return nil
	})

	resp, err := client.Complete(context.Background(), llm.Request{
		Provider: llm.Provider{Name: "anthropic", API: "anthropic"},
		Model:    "claude-sonnet-4-6",
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("client.Complete Fehler: %v", err)
	}
	if resp.Message.Text() != "Antwort nach Retry" {
		t.Fatalf("Antwort = %q", resp.Message.Text())
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, erwartet 2", attempts)
	}

	items := statuslineExt.Items()
	// Erwartet: 100 + 120 = 220 (nicht 340 durch Doppelzählung!) und 5 + 20 = 25.
	if it, _ := findItemByTitle(items, "input"); it.Text != "↓ 220" {
		t.Fatalf("input nach Heal-Retry = %q, erwartet %q (Doppelzählung?)", it.Text, "↓ 220")
	}
	if it, _ := findItemByTitle(items, "output"); it.Text != "↑ 25" {
		t.Fatalf("output nach Heal-Retry = %q, erwartet %q", it.Text, "↑ 25")
	}
}

func TestUsagePersistenceAcrossResumeAndChatNew(t *testing.T) {
	cfg, hooks, store, _, _ := newTestUsageHarness(t)
	if err := store.AppendMessage(llm.Message{Role: "user", Content: "hi"}); err != nil {
		t.Fatal(err)
	}

	_, err := hooks.Invoke("llm.complete", func(_ *core.Call) (any, error) {
		return llm.Response{
			Provider: "anthropic",
			Model:    "claude-sonnet-4-6",
			Message:  llm.Message{Role: "assistant", Content: "persist"},
			Usage: llm.Usage{
				PromptTokens:     2000,
				CompletionTokens: 500,
				CachedTokens:     400,
				CacheWriteTokens: 100,
			},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	chatID := store.ID()
	if chatID == "" {
		t.Fatal("Chat-ID darf nicht leer sein")
	}
	store.End()

	// Neue Extension-Instanz simuliert Programm-Neustart + Resume desselben Chats.
	hooks2 := core.NewHookRegistry()
	cmds2 := core.NewCommandRegistry()
	var stdout, stderr bytes.Buffer
	ui2 := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	store2 := chat.NewStore(cfg, hooks2, cmds2, ui2)
	usageExt2 := NewUsageExtension(cfg, hooks2, store2)
	testutil.InitPlugin(usageExt2.Plugin(), hooks2, nil)
	statusline2 := extensions.NewStatuslineExtension(cfg, hooks2, ui2)
	testutil.InitPlugin(statusline2.Plugin(), hooks2, nil)

	if err := store2.Resume(context.Background(), chatID); err != nil {
		t.Fatalf("Resume(%q) Fehler: %v", chatID, err)
	}
	t.Cleanup(store2.End)

	items := statusline2.Items()
	if it, _ := findItemByTitle(items, "input"); it.Text != "↓ 2.0K" {
		t.Fatalf("restauriertes input = %q, erwartet %q", it.Text, "↓ 2.0K")
	}
	if it, _ := findItemByTitle(items, "output"); it.Text != "↑ 500" {
		t.Fatalf("restauriertes output = %q, erwartet %q", it.Text, "↑ 500")
	}
	if it, _ := findItemByTitle(items, "token_cache"); it.Text != "⟲ 400+100 (20%)" {
		t.Fatalf("restauriertes token_cache = %q, erwartet %q", it.Text, "⟲ 400+100 (20%)")
	}

	// /clear bzw. Store.Clear setzt Zähler und persistierte usage zurück.
	if err := store2.Clear(); err != nil {
		t.Fatalf("Store.Clear Fehler: %v", err)
	}
	itemsAfterNew := statusline2.Items()
	if it, _ := findItemByTitle(itemsAfterNew, "input"); it.Text != "↓ 0" {
		t.Fatalf("input nach Clear = %q, erwartet %q", it.Text, "↓ 0")
	}
	if it, _ := findItemByTitle(itemsAfterNew, "cost"); it.Text != "¤ 0,00 $" {
		t.Fatalf("cost nach Clear = %q, erwartet %q", it.Text, "¤ 0,00 $")
	}
}

func TestUsageRateLimitsProviderModelFilterAndHook(t *testing.T) {
	cfg, hooks, _, _, statuslineExt := newTestUsageHarness(t)
	if err := cfg.Save(map[string]any{
		"provider": "anthropic",
		"model":    "claude-sonnet-4-6",
	}, false); err != nil {
		t.Fatal(err)
	}

	// Anthropic-Limits über llm.complete einliefern.
	_, err := hooks.Invoke("llm.complete", func(_ *core.Call) (any, error) {
		return llm.Response{
			Provider: "anthropic",
			Model:    "claude-sonnet-4-6",
			Message:  llm.Message{Role: "assistant", Content: "ok"},
			RateLimits: &llm.RateLimits{
				Provider:       "anthropic",
				Model:          "claude-sonnet-4-6",
				FiveHour:       &llm.RateLimitWindow{Label: "5h", UsedPercent: 34},
				Secondary:      &llm.RateLimitWindow{Label: "7d", UsedPercent: 18},
				SecondaryLabel: "7d",
			},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if it, _ := findItemByTitle(statuslineExt.Items(), "limits"); it.Text != "⏱ 5h:34% 7d:18%" {
		t.Fatalf("limits = %q, erwartet %q", it.Text, "⏱ 5h:34% 7d:18%")
	}

	// Modell-Snapshot-Suffix (z. B. claude-sonnet-4-6-20260501) bleibt kompatibel.
	if err := cfg.Save(map[string]any{
		"provider": "anthropic",
		"model":    "anthropic/claude-sonnet-4-6-20260501",
	}, false); err != nil {
		t.Fatal(err)
	}
	if it, _ := findItemByTitle(statuslineExt.Items(), "limits"); it.Text != "⏱ 5h:34% 7d:18%" {
		t.Fatalf("limits bei kompatiblem Snapshot-Modell = %q, erwartet %q", it.Text, "⏱ 5h:34% 7d:18%")
	}

	// Modellwechsel auf opus -> veraltetes sonnet-Limit darf nicht angezeigt werden.
	if err := cfg.Save(map[string]any{
		"provider": "anthropic",
		"model":    "claude-opus-4-6",
	}, false); err != nil {
		t.Fatal(err)
	}
	if it, _ := findItemByTitle(statuslineExt.Items(), "limits"); it.Text != "" {
		t.Fatalf("limits nach Wechsel auf opus = %q, erwartet leer", it.Text)
	}

	// Providerwechsel auf kimi -> llm.rate_limits Hook liefert Kimi-Limits (5h + 30d).
	hooks.Before("llm.rate_limits", 0, func(call *core.Call) error {
		if len(call.Args) > 0 {
			if prov, ok := call.Args[0].(llm.Provider); ok && prov.Name == "kimi" {
				call.SetResult(&llm.RateLimits{
					Provider:       "kimi",
					Model:          "kimi-for-coding",
					FiveHour:       &llm.RateLimitWindow{Label: "5h", UsedPercent: 12},
					Secondary:      &llm.RateLimitWindow{Label: "30d", UsedPercent: 60},
					SecondaryLabel: "30d",
				})
			}
		}
		return nil
	})
	if err := cfg.Save(map[string]any{
		"provider": "kimi",
		"model":    "kimi-for-coding",
	}, false); err != nil {
		t.Fatal(err)
	}
	if it, _ := findItemByTitle(statuslineExt.Items(), "limits"); it.Text != "⏱ 5h:12% 30d:60%" {
		t.Fatalf("limits für kimi via llm.rate_limits = %q, erwartet %q", it.Text, "⏱ 5h:12% 30d:60%")
	}
}

func TestStatuslineAllExtendedItemsDeterministicOrder(t *testing.T) {
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(origWd)
	})

	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	workDir := filepath.Join(base, "user", "repo")
	if err := os.MkdirAll(filepath.Join(workDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, ".git", "HEAD"), []byte("ref: refs/heads/feat/statusline\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatal(err)
	}

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	cfg, err := core.NewConfigWithHooks(workDir, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetHookRegistry(hooks)
	if err := cfg.Save(map[string]any{
		"provider": "openai",
		"model":    "gpt-5",
	}, false); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	kernel := core.NewKernel(cfg, hooks, cmds, plugins, ui)
	store := chat.NewStore(cfg, hooks, cmds, ui)
	client := llm.NewClient(cfg, hooks, nil)
	mgr := terminal.NewManager(hooks, ui)
	defer mgr.CloseAll()

	cwdExt := extensions.NewCwdExtension(cfg, hooks, kernel, store, ui)
	branchExt := session.NewBranchExtension(cfg, hooks)
	modelExt := extensions.NewModelExtension(cfg, hooks, client, ui)
	ctxExt := extensions.NewContextExtension(cfg, hooks)
	skillsExt := extensions.NewSkillsExtension(cfg, hooks, plugins)
	compactExt := NewCompactExtension(cfg, hooks, store, client, nil, ui, ctxExt, skillsExt)
	usageExt := NewUsageExtension(cfg, hooks, store)
	waitExt := session.NewWaitExtension(hooks, kernel, nil, ui)
	defer waitExt.Stop()
	bgExt := session.NewBackgroundExtension(mgr, hooks, kernel, ui)
	cacheExt := NewCacheExtension(cfg, hooks)
	titleExt := session.NewTitleExtension(store, ui)
	statuslineExt := extensions.NewStatuslineExtension(cfg, hooks, ui)

	// Alphabetisch ungünstige Registrierungsreihenfolge: PluginRegistry lädt nach Namen.
	for _, p := range []core.Plugin{
		usageExt.Plugin(),
		branchExt.Plugin(),
		cwdExt.Plugin(),
		modelExt.Plugin(),
		compactExt.Plugin(),
		waitExt.Plugin(),
		bgExt.Plugin(),
		cacheExt.Plugin(),
		titleExt.Plugin(),
		statuslineExt.Plugin(),
	} {
		plugins.RegisterBundled(p)
	}
	plugins.Load(workDir, cfg)

	items := statuslineExt.Items()
	gotTitles := make([]string, len(items))
	for i, it := range items {
		gotTitles[i] = it.Title
	}
	wantTitles := []string{
		"cwd", "branch", "model", "context",
		"input", "output", "token_cache", "cost", "limits",
		"wait", "terminals", "cache", "title",
	}
	if !slices.Equal(gotTitles, wantTitles) {
		t.Fatalf("Statusline-Reihenfolge = %v, erwartet %v", gotTitles, wantTitles)
	}
	if items[0].Text != "~/repo" || items[1].Text != "⌥ feat/statusline" {
		t.Fatalf("cwd/branch = %#v, %#v", items[0], items[1])
	}
}

func TestUsageHealAllThreeEmptyRepliesCountsInitialAndRetries(t *testing.T) {
	cfg, hooks, _, _, statuslineExt := newTestUsageHarness(t)

	client := llm.NewClient(cfg, hooks, nil)
	healExt := heal.NewExtension(cfg, hooks, client)
	testutil.InitPlugin(healExt.Plugin(), hooks, nil)

	attempts := 0
	hooks.Before("llm.api", 0, func(call *core.Call) error {
		fn := llm.APIFunc(func(_ context.Context, _ *llm.Client, req llm.Request) (llm.Response, error) {
			attempts++
			return llm.Response{
				Provider: "anthropic",
				Model:    "claude-sonnet-4-6",
				Message:  llm.Message{Role: "assistant", Content: ""},
				Usage: llm.Usage{
					PromptTokens:     100 * attempts,
					CompletionTokens: 5 * attempts,
				},
			}, nil
		})
		call.SetResult(fn)
		return nil
	})

	_, err := client.Complete(context.Background(), llm.Request{
		Provider: llm.Provider{Name: "anthropic", API: "anthropic"},
		Model:    "claude-sonnet-4-6",
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
	})
	if err == nil || err.Error() != heal.ThreeEmptyRepliesErr {
		t.Fatalf("Erwartete ThreeEmptyRepliesErr, bekam %v", err)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, erwartet 3", attempts)
	}

	items := statuslineExt.Items()
	// Alle 3 realen Provider-Antworten müssen gezählt werden: 100+200+300=600, 5+10+15=30.
	if it, _ := findItemByTitle(items, "input"); it.Text != "↓ 600" {
		t.Fatalf("input nach 3 leeren Antworten = %q, erwartet %q", it.Text, "↓ 600")
	}
	if it, _ := findItemByTitle(items, "output"); it.Text != "↑ 30" {
		t.Fatalf("output nach 3 leeren Antworten = %q, erwartet %q", it.Text, "↑ 30")
	}
	if it, _ := findItemByTitle(items, "cost"); it.Text != "¤ < 0,01 $" {
		t.Fatalf("cost nach 3 leeren Antworten = %q, erwartet %q", it.Text, "¤ < 0,01 $")
	}
}

func TestUsageRateLimitsRejectsVariantSuffixMismatch(t *testing.T) {
	cfg, hooks, _, _, statuslineExt := newTestUsageHarness(t)
	if err := cfg.Save(map[string]any{
		"provider": "codex",
		"model":    "gpt-5.3-codex-spark",
	}, false); err != nil {
		t.Fatal(err)
	}

	_, err := hooks.Invoke("llm.complete", func(_ *core.Call) (any, error) {
		return llm.Response{
			Provider: "codex",
			Model:    "gpt-5.3-codex-spark",
			Message:  llm.Message{Role: "assistant", Content: "ok"},
			RateLimits: &llm.RateLimits{
				Provider: "codex",
				Model:    "gpt-5.3-codex-spark",
				FiveHour: &llm.RateLimitWindow{Label: "5h", UsedPercent: 9},
			},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if it, _ := findItemByTitle(statuslineExt.Items(), "limits"); it.Text != "⏱ 5h:9%" {
		t.Fatalf("Spark-Limit = %q, erwartet %q", it.Text, "⏱ 5h:9%")
	}

	// Wechsel auf Basismodell gpt-5.3-codex darf NICHT das Spark-Limit anzeigen.
	if err := cfg.Save(map[string]any{
		"provider": "codex",
		"model":    "gpt-5.3-codex",
	}, false); err != nil {
		t.Fatal(err)
	}
	if it, _ := findItemByTitle(statuslineExt.Items(), "limits"); it.Text != "" {
		t.Fatalf("Basismodell gpt-5.3-codex darf Spark-Limit nicht übernehmen, bekam %q", it.Text)
	}

	// Datierter Snapshot des Basismodells bleibt kompatibel.
	if !modelsCompatibleForLimits("gpt-5.3-codex-2026-03-01", "gpt-5.3-codex") {
		t.Fatal("Datierter Snapshot gpt-5.3-codex-2026-03-01 muss mit gpt-5.3-codex kompatibel sein")
	}
	if modelsCompatibleForLimits("gpt-5.3-codex-spark", "gpt-5.3-codex") {
		t.Fatal("gpt-5.3-codex-spark darf nicht als kompatibel zu gpt-5.3-codex gelten")
	}
}

func TestUsagePlugin_ReviewUsageStatusline(t *testing.T) {
	reg := core.NewHookRegistry()
	statuslineExt := extensions.NewStatuslineExtension(nil, reg, nil)
	testutil.InitPlugin(statuslineExt.Plugin(), reg, nil)
	ext := NewUsageExtension(nil, reg, nil)
	testutil.InitPlugin(ext.Plugin(), reg, nil)

	sessionCost := 0.12
	if _, err := reg.InvokeContext(context.Background(), "llm.complete", nil, &llm.Response{
		Provider: "custom-provider",
		Model:    "custom-model",
		Usage: llm.Usage{
			PromptTokens:     1000,
			CompletionTokens: 200,
			TotalTokens:      1200,
			ReportedCostUSD:  &sessionCost,
		},
	}); err != nil {
		t.Fatal(err)
	}

	reviewCost := 0.03
	if _, err := reg.InvokeContext(context.Background(), "review.usage", nil, "custom-provider", "custom-model", llm.Usage{
		ReportedCostUSD: &reviewCost,
	}); err != nil {
		t.Fatal(err)
	}

	it, ok := findItemByTitle(statuslineExt.Items(), "cost")
	if !ok {
		t.Fatal("statusline usage item missing")
	}
	if !strings.Contains(it.Text, "0,12 $/0,03 $") {
		t.Fatalf("usage statusline = %q, want substring %q", it.Text, "0,12 $/0,03 $")
	}

	if _, err := reg.InvokeContext(context.Background(), "chat.reset", nil); err != nil {
		t.Fatal(err)
	}
	if it, _ := findItemByTitle(statuslineExt.Items(), "cost"); strings.Contains(it.Text, "0,03") {
		t.Fatalf("review cost should be reset after chat.reset, got %q", it.Text)
	}
}
