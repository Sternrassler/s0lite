package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/extensions/tui"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/testutil"
	"github.com/Sternrassler/s0lite/internal/tools"
)

type routerTestHarness struct {
	home       string
	workDir    string
	cfgPath    string
	hooks      *core.HookRegistry
	cmds       *core.CommandRegistry
	plugins    *core.PluginRegistry
	cfg        *core.Config
	ui         *core.UI
	stdout     *bytes.Buffer
	stderr     *bytes.Buffer
	store      *chat.Store
	kernel     *core.Kernel
	client     *llm.Client
	toolsReg   *tools.Registry
	ag         *agent.Agent
	modelExt   *extensions.ModelExtension
	paramsExt  *extensions.ParamsExtension
	reasonExt  *extensions.ReasoningExtension
	statusExt  *extensions.StatuslineExtension
	inputExt   *tui.InputExtension
	pluginsExt *extensions.PluginsExtension
	routerExt  *Extension
}

func newRouterTestHarness(t *testing.T, initialCfg map[string]any) *routerTestHarness {
	t.Helper()

	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	userHome := filepath.Join(base, "user")
	workDir := filepath.Join(base, "work")
	if err := os.MkdirAll(userHome, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", userHome)
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")
	_ = os.Unsetenv(EnvRouterMode)

	globalRoot := core.Personal("/")
	if err := os.MkdirAll(globalRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(globalRoot, "config.json")
	if initialCfg != nil {
		raw, err := json.MarshalIndent(initialCfg, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()

	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	ui.IsStdinTTY = func() bool { return false }
	ui.Hooks = hooks

	cfg, err := core.NewConfigWithHooks(workDir, "", hooks)
	if err != nil {
		t.Fatal(err)
	}

	store := chat.NewStore(cfg, hooks, cmds, ui)
	kernel := core.NewKernel(cfg, hooks, cmds, plugins, ui)
	client := llm.NewClient(cfg, hooks, nil)
	toolsReg := tools.NewRegistry(hooks)
	ag := agent.NewAgent(store, client, toolsReg, hooks, cmds, cfg)

	modelExt := extensions.NewModelExtension(cfg, hooks, client, ui)
	paramsExt := extensions.NewParamsExtension(cfg, hooks, ui)
	reasonExt := extensions.NewReasoningExtension(cfg, hooks, ui)
	statusExt := extensions.NewStatuslineExtension(cfg, hooks, ui)
	inputExt := tui.NewInputExtension(cfg, hooks, cmds, kernel, store, ui)
	pluginsExt := extensions.NewPluginsExtension(cfg, hooks, cmds, plugins, kernel, ag, ui, nil)
	routerExt := NewExtension(cfg, hooks, kernel, ag, toolsReg, inputExt, ui)

	hooks.After("kernel.configure", -50, func(_ *core.Call) error {
		if kernel.Config != nil {
			client.Config = kernel.Config
			store.Config = kernel.Config
			ag.Config = kernel.Config
			modelExt.Config = kernel.Config
			paramsExt.Config = kernel.Config
			reasonExt.Config = kernel.Config
			statusExt.Config = kernel.Config
			inputExt.Config = kernel.Config
			pluginsExt.Config = kernel.Config
			routerExt.Config = kernel.Config
			routerExt.Sync()
		}
		return nil
	})

	plugins.RegisterBundled(modelExt.Plugin())
	plugins.RegisterBundled(paramsExt.Plugin())
	plugins.RegisterBundled(reasonExt.Plugin())
	plugins.RegisterBundled(statusExt.Plugin())
	plugins.RegisterBundled(inputExt.Plugin())
	plugins.RegisterBundled(pluginsExt.Plugin())
	plugins.RegisterBundled(store.Plugin())
	plugins.RegisterBundled(ag.Plugin())
	plugins.RegisterBundled(routerExt.Plugin())

	if err := kernel.Configure(nil); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		store.End()
	})

	return &routerTestHarness{
		home:       home,
		workDir:    workDir,
		cfgPath:    cfgPath,
		hooks:      hooks,
		cmds:       cmds,
		plugins:    plugins,
		cfg:        kernel.Config,
		ui:         ui,
		stdout:     &stdout,
		stderr:     &stderr,
		store:      store,
		kernel:     kernel,
		client:     client,
		toolsReg:   toolsReg,
		ag:         ag,
		modelExt:   modelExt,
		paramsExt:  paramsExt,
		reasonExt:  reasonExt,
		statusExt:  statusExt,
		inputExt:   inputExt,
		pluginsExt: pluginsExt,
		routerExt:  routerExt,
	}
}

func writeMockSSE(w http.ResponseWriter, content string) {
	w.Header().Set("Content-Type", "text/event-stream")
	chunk, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{
			{"delta": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"},
		},
		"usage": map[string]any{
			"prompt_tokens":     20,
			"completion_tokens": 5,
			"total_tokens":      25,
		},
	})
	_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
}

func writeMockSSEToolCall(w http.ResponseWriter, id, name, argsJSON string) {
	w.Header().Set("Content-Type", "text/event-stream")
	chunk, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{
			{
				"delta": map[string]any{
					"role": "assistant",
					"tool_calls": []map[string]any{
						{
							"index": 0,
							"id":    id,
							"type":  "function",
							"function": map[string]any{
								"name":      name,
								"arguments": argsJSON,
							},
						},
					},
				},
				"finish_reason": "tool_calls",
			},
		},
	})
	_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
}

func TestRouterTwoPhaseLLMCurrentAndConfigImmutability(t *testing.T) {
	h := newRouterTestHarness(t, map[string]any{
		"provider": "openrouter",
		"model":    "base-model",
		"providers": map[string]any{
			"openrouter": map[string]any{
				"url": "https://example.invalid/v1",
				"key": "",
				"body": map[string]any{
					"top_p": 0.9,
				},
				"models": map[string]any{
					"base-model": map[string]any{
						"body": map[string]any{
							"temperature": 0.7,
							"base_only":   true,
						},
					},
					"target-model": map[string]any{
						"body": map[string]any{
							"temperature": 0.25,
							"dropped":     "by-tier",
							"empty_obj":   map[string]any{},
						},
					},
				},
			},
		},
		"router": map[string]any{
			"tiers": map[string]any{
				"openrouter": map[string]any{
					"deep": map[string]any{
						"model":     "target-model",
						"reasoning": "high",
						"body": map[string]any{
							"dropped":    nil,
							"max_tokens": 4096,
						},
					},
					"plain": map[string]any{
						"model":     "target-model",
						"reasoning": "default",
					},
				},
			},
		},
	})

	origBytes, err := os.ReadFile(h.cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Ohne Override bleibt Benutzer-Basis aktiv.
	cur, err := h.modelExt.Current(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if cur.Provider.Name != "openrouter" || cur.Model != "base-model" || cur.Body["base_only"] != true {
		t.Fatalf("Basis-Current unerwartet: %#v", cur)
	}

	// 2. Mit Override "deep": Phase A setzt target-model vor params (Order 0),
	// Phase B setzt reasoning/effort und merged/bereinigt tier.body nach params.
	if code, err := h.cmds.Run(context.Background(), "/router set deep"); err != nil || code != 0 {
		t.Fatalf("/router set deep Fehler (%d, %v)", code, err)
	}
	cur, err = h.modelExt.Current(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if cur.Model != "target-model" {
		t.Fatalf("Model = %q, erwartet target-model", cur.Model)
	}
	if _, hasBaseOnly := cur.Body["base_only"]; hasBaseOnly {
		t.Fatalf("base_only vom Basismodell hätte durch Phase A nicht geladen werden dürfen: %#v", cur.Body)
	}
	if cur.Body["temperature"] != 0.25 || cur.Body["top_p"] != 0.9 {
		t.Fatalf("Body-Parameter des Zielmodells fehlen: %#v", cur.Body)
	}
	if cur.Body["max_tokens"] != float64(4096) {
		t.Fatalf("Tier-Body max_tokens fehlt: %#v", cur.Body)
	}
	if _, hasDropped := cur.Body["dropped"]; hasDropped {
		t.Fatalf("nil-Wert aus Tier-Body hätte durch CleanParams entfernt werden müssen: %#v", cur.Body)
	}
	if _, hasEmpty := cur.Body["empty_obj"]; hasEmpty {
		t.Fatalf("leeres Objekt hätte entfernt werden müssen: %#v", cur.Body)
	}
	rm, _ := cur.Body["reasoning"].(map[string]any)
	if rm["effort"] != "high" {
		t.Fatalf("OpenRouter reasoning.effort = %#v, erwartet \"high\"", cur.Body["reasoning"])
	}

	// 3. reasoning="default" erzwingt kein Reasoning-Feld.
	if code, err := h.cmds.Run(context.Background(), "/router set plain"); err != nil || code != 0 {
		t.Fatalf("/router set plain Fehler (%d, %v)", code, err)
	}
	cur, err = h.modelExt.Current(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := cur.Body["reasoning"]; exists {
		t.Fatalf("reasoning='default' darf kein zusätzliches Feld erzwingen: %#v", cur.Body)
	}

	afterBytes, err := os.ReadFile(h.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(origBytes, afterBytes) {
		t.Fatalf("config.json wurde mutiert:\nvorher:\n%s\nnachher:\n%s", string(origBytes), string(afterBytes))
	}
}

func TestRouterCrossProviderModelsFallbackWildcardAndReset(t *testing.T) {
	h := newRouterTestHarness(t, map[string]any{
		"provider": "alpha",
		"model":    "alpha-base",
		"providers": map[string]any{
			"alpha": map[string]any{
				"url": "https://alpha.invalid/v1",
				"key": "",
			},
			"beta-api": map[string]any{
				"url": "https://beta.invalid/v1",
				"key": "",
				"reasoning": map[string]any{
					"field": "thinking/level",
				},
			},
		},
		"router": map[string]any{
			"autoReset": true,
			"resetTier": "fast",
			"tiers": map[string]any{
				"*": map[string]any{
					"fast": map[string]any{
						"models":    []string{"", "wildcard-fast-1", "wildcard-fast-2"},
						"reasoning": "minimal",
					},
					"cross": map[string]any{
						"provider":  "Beta_API",
						"models":    []string{"cross-model-1"},
						"reasoning": "high",
					},
				},
			},
		},
	})

	// 1. Cross-Provider-Tier + normalisierte Key-Auflösung ("Beta_API" -> "beta-api") + models-Fallback.
	if code, err := h.cmds.Run(context.Background(), "/router set cross"); err != nil || code != 0 {
		t.Fatalf("/router set cross Fehler (%d, %v)", code, err)
	}
	cur, err := h.modelExt.Current(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if cur.Provider.Name != "beta-api" || cur.Model != "cross-model-1" {
		t.Fatalf("Cross-Provider-Auflösung unerwartet: provider=%q model=%q", cur.Provider.Name, cur.Model)
	}
	th, _ := cur.Body["thinking"].(map[string]any)
	if th["level"] != "high" {
		t.Fatalf("thinking.level unerwartet: %#v", cur.Body)
	}

	// 2. agent.turn mit Err != nil darf NICHT zurücksetzen; mit Err == nil setzt auf resetTier ("fast") zurück.
	if _, err := h.hooks.Invoke("agent.turn", func(_ *core.Call) (any, error) {
		return nil, errors.New("boom")
	}, "test"); err == nil {
		t.Fatal("erwartete Fehler aus agent.turn")
	}
	cur, _ = h.modelExt.Current(context.Background())
	if cur.Model != "cross-model-1" {
		t.Fatalf("bei Fehler-Turn darf autoReset nicht greifen, bekam %q", cur.Model)
	}

	if _, err := h.hooks.Invoke("agent.turn", func(_ *core.Call) (any, error) {
		return nil, nil
	}, "test"); err != nil {
		t.Fatal(err)
	}
	cur, _ = h.modelExt.Current(context.Background())
	if cur.Provider.Name != "alpha" || cur.Model != "wildcard-fast-1" {
		t.Fatalf("Auto-Reset auf resetTier/Wildcard unerwartet: provider=%q model=%q", cur.Provider.Name, cur.Model)
	}

	// 3. agent.Continue(ctx, "") ohne Prompt-Argument löst keine Regelklassifikation aus.
	if code, err := h.cmds.Run(context.Background(), "/router set cross"); err != nil || code != 0 {
		t.Fatal(err)
	}
	// Reset auf User-Basis prüfen wenn resetTier geleert wird:
	if err := h.cfg.Save(map[string]any{"router": map[string]any{"resetTier": ""}}, false); err != nil {
		t.Fatal(err)
	}
	// Leere Prompt-Args in Before("agent.turn") -> keine Änderung vor dem Turn,
	// danach After("agent.turn") setzt auf User-Basis zurück.
	if _, err := h.hooks.Invoke("agent.turn", func(_ *core.Call) (any, error) {
		// Während des Turns (Continue ohne Prompt) ist manuelles Tier noch aktiv.
		c, _ := h.modelExt.Current(context.Background())
		if c.Model != "cross-model-1" {
			t.Fatalf("Continue ohne Prompt hat Tier unerwartet verändert: %q", c.Model)
		}
		return nil, nil
	}, ""); err != nil {
		t.Fatal(err)
	}
	cur, _ = h.modelExt.Current(context.Background())
	if cur.Provider.Name != "alpha" || cur.Model != "alpha-base" {
		t.Fatalf("Reset auf Benutzer-Basis fehlgeschlagen: provider=%q model=%q", cur.Provider.Name, cur.Model)
	}

	// 4. chat.start / chat.end setzen Override zurück.
	if code, err := h.cmds.Run(context.Background(), "/router set cross"); err != nil || code != 0 {
		t.Fatal(err)
	}
	_, _ = h.hooks.Invoke("chat.end", nil, h.store)
	cur, _ = h.modelExt.Current(context.Background())
	if cur.Model != "alpha-base" {
		t.Fatalf("chat.end hätte Override zurücksetzen müssen, bekam %q", cur.Model)
	}

	// 5. Deaktiviertes Plugin greift nicht in llm.current ein.
	if code, err := h.cmds.Run(context.Background(), "/router set cross"); err != nil || code != 0 {
		t.Fatal(err)
	}
	if code, err := h.cmds.Run(context.Background(), "/plugins off s0lite/router"); err != nil || code != 0 {
		t.Fatalf("/plugins off fehlgeschlagen (%d, %v)", code, err)
	}
	cur, _ = h.modelExt.Current(context.Background())
	if cur.Model != "alpha-base" {
		t.Fatalf("deaktiviertes Plugin darf llm.current nicht ändern, bekam %q", cur.Model)
	}
	if defs := h.toolsReg.ToolDefs(context.Background()); len(defs) != 0 {
		t.Fatalf("deaktiviertes Plugin darf switch_model_tier nicht in tools.list liefern: %#v", defs)
	}
}

func TestRouterRuleClassificationModesEnvAndInvalidConfig(t *testing.T) {
	h := newRouterTestHarness(t, map[string]any{
		"provider": "mock",
		"model":    "mock-base",
		"providers": map[string]any{
			"mock": map[string]any{"url": "https://mock.invalid/v1", "key": ""},
		},
		"router": map[string]any{
			"autoReset": false,
			"tiers": map[string]any{
				"mock": map[string]any{
					"fast": map[string]any{"model": "mock-fast", "reasoning": "low"},
					"deep": map[string]any{"model": "mock-deep", "reasoning": "high"},
				},
			},
			"rules": []map[string]any{
				{"tier": "fast", "match": "[invalid-regex", "reason": "kaputt"},
				{"tier": "fast", "maxLen": 10, "reason": "kurz"},
				{"tier": "deep", "match": `(?i)architektur`, "minLen": 11, "reason": "Architektur"},
			},
		},
	})

	// Ungültige Regex erzeugt klaren Validierungshinweis ohne Panic.
	errs := h.routerExt.LoadConfig().Errors
	if len(errs) == 0 || !strings.Contains(errs[0], "ungültige Regex") {
		t.Fatalf("erwartete Regex-Validierungshinweis, bekam %#v", errs)
	}

	// Gültige Regeln funktionieren trotz ungültiger Regel weiter (mode=auto Default bei Tiers).
	_, _ = h.hooks.Invoke("agent.turn", func(_ *core.Call) (any, error) {
		cur, _ := h.modelExt.Current(context.Background())
		if cur.Model != "mock-deep" {
			t.Fatalf("erwartete mock-deep für Architektur-Prompt, bekam %q", cur.Model)
		}
		return nil, nil
	}, "Bitte Architektur detailliert analysieren")

	// Env-Override S0LITE_ROUTER_MODE=hint: schaltet nicht um, sondern setzt input.notes + Statusline.
	if code, err := h.cmds.Run(context.Background(), "/router reset"); err != nil || code != 0 {
		t.Fatal(err)
	}
	t.Setenv(EnvRouterMode, "hint")
	_, _ = h.hooks.Invoke("agent.turn", func(_ *core.Call) (any, error) {
		cur, _ := h.modelExt.Current(context.Background())
		if cur.Model != "mock-base" {
			t.Fatalf("im hint-Modus darf nicht automatisch umgeschaltet werden, bekam %q", cur.Model)
		}
		return nil, nil
	}, "hi")

	notes := h.inputExt.Notes()
	joinedNotes := strings.Join(notes, "\n")
	if !strings.Contains(joinedNotes, "fast") || !strings.Contains(joinedNotes, "kurz") {
		t.Fatalf("input.notes fehlt Hint-Empfehlung: %q", joinedNotes)
	}
	if sl := h.routerExt.statusLineWithConfig(h.routerExt.LoadConfig()); !strings.Contains(sl, "router: hint") || !strings.Contains(sl, "hint -> fast") {
		t.Fatalf("Statusline fehlt Hint-Info: %q", sl)
	}

	// Env-Override S0LITE_ROUTER_MODE=off greift nicht in llm.current ein.
	t.Setenv(EnvRouterMode, "off")
	if code, err := h.cmds.Run(context.Background(), "/router set deep"); err != nil || code != 0 {
		t.Fatal(err)
	}
	cur, _ := h.modelExt.Current(context.Background())
	if cur.Model != "mock-base" {
		t.Fatalf("im mode=off darf Override nicht auf llm.current wirken, bekam %q", cur.Model)
	}

	// Ungültiger S0LITE_ROUTER_MODE erzeugt Validierungshinweis ohne Panic.
	t.Setenv(EnvRouterMode, "totally-invalid")
	rc := h.routerExt.LoadConfig()
	if rc.Mode != ModeOff || len(rc.Errors) < 2 {
		t.Fatalf("erwartete ModeOff + Validierungsfehler bei ungültigem Env-Modus, bekam mode=%q errs=%v", rc.Mode, rc.Errors)
	}
}

func TestRouterMultiStepTurnSwitchModelTierAndAgentSections(t *testing.T) {
	var mu sync.Mutex
	var payloads []map[string]any
	var round atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		payloads = append(payloads, body)
		mu.Unlock()

		switch round.Add(1) {
		case 1:
			writeMockSSEToolCall(w, "call_1", "switch_model_tier", `{"tier":"frontier","reason":"tiefe Analyse nötig"}`)
		case 2:
			writeMockSSE(w, "erledigt-auto")
		case 3:
			writeMockSSEToolCall(w, "call_2", "switch_model_tier", `{"tier":"frontier","reason":"nur hinweis"}`)
		default:
			writeMockSSE(w, "erledigt-hint")
		}
	}))
	defer srv.Close()

	h := newRouterTestHarness(t, map[string]any{
		"provider": "mock",
		"model":    "mock-base",
		"providers": map[string]any{
			"mock": map[string]any{"url": srv.URL, "key": ""},
		},
		"router": map[string]any{
			"autoReset": true,
			"tiers": map[string]any{
				"mock": map[string]any{
					"fast": map[string]any{
						"model":       "mock-fast",
						"reasoning":   "low",
						"description": "Schnell",
					},
					"frontier": map[string]any{
						"model":       "mock-frontier",
						"reasoning":   "xhigh",
						"description": "Komplexe Aufgaben",
					},
				},
			},
		},
	})

	// agent.sections enthält kompakte Tier-Übersicht; tools.list enthält switch_model_tier.
	secs := h.ag.Sections(context.Background())
	var foundRouterSec string
	for _, s := range secs {
		if s.Name == "router" {
			foundRouterSec = s.Text
		}
	}
	if !strings.Contains(foundRouterSec, "frontier") || !strings.Contains(foundRouterSec, "Komplexe Aufgaben") {
		t.Fatalf("agent.sections router unerwartet: %q", foundRouterSec)
	}
	toolDefs := h.toolsReg.ToolDefs(context.Background())
	hasSwitchTool := false
	for _, td := range toolDefs {
		if td.Function.Name == ToolSwitchModelTier {
			hasSwitchTool = true
		}
	}
	if !hasSwitchTool {
		t.Fatalf("switch_model_tier fehlt in ToolDefs: %#v", toolDefs)
	}

	// Turn im Modus auto: Step 1 nutzt mock-base + ruft switch_model_tier auf;
	// Step 2 im selben Turn sendet sofort mock-frontier + reasoning_effort=xhigh!
	if err := h.ag.Turn(context.Background(), "Analysiere das Problem"); err != nil {
		t.Fatalf("Turn (auto) fehlgeschlagen: %v", err)
	}
	mu.Lock()
	if len(payloads) != 2 {
		mu.Unlock()
		t.Fatalf("erwartete 2 Requests im Turn, bekam %d", len(payloads))
	}
	step1 := payloads[0]
	step2 := payloads[1]
	mu.Unlock()

	if step1["model"] != "mock-base" {
		t.Fatalf("Step 1 model = %v, erwartet mock-base", step1["model"])
	}
	if step2["model"] != "mock-frontier" || step2["reasoning_effort"] != "xhigh" {
		t.Fatalf("Step 2 nach switch_model_tier unerwartet: %#v", step2)
	}

	// Turn im Modus hint: switch_model_tier schaltet NICHT um, meldet nur Empfehlung.
	if code, err := h.cmds.Run(context.Background(), "/router hint"); err != nil || code != 0 {
		t.Fatal(err)
	}
	if err := h.ag.Turn(context.Background(), "Noch eine Frage"); err != nil {
		t.Fatalf("Turn (hint) fehlgeschlagen: %v", err)
	}
	mu.Lock()
	if len(payloads) != 4 {
		mu.Unlock()
		t.Fatalf("erwartete insgesamt 4 Requests, bekam %d", len(payloads))
	}
	step4 := payloads[3]
	mu.Unlock()
	if step4["model"] != "mock-base" {
		t.Fatalf("im hint-Modus darf Step 2 nicht umschalten, bekam %v", step4["model"])
	}

	// Pflichtparameter-Validierung für switch_model_tier.
	resMissing := h.toolsReg.Run(context.Background(), llm.ToolCall{
		ID:       "bad1",
		Type:     "function",
		Function: llm.ToolCallFunction{Name: ToolSwitchModelTier, Arguments: `{"tier":"frontier"}`},
	})
	if resMissing.OK == nil || *resMissing.OK {
		t.Fatalf("fehlendes Pflichtfeld reason hätte fehlschlagen müssen: %#v", resMissing)
	}

	// Bei mode == off wird switch_model_tier aus tools.list entfernt und agent.sections leer.
	if code, err := h.cmds.Run(context.Background(), "/router off"); err != nil || code != 0 {
		t.Fatal(err)
	}
	if defs := h.toolsReg.ToolDefs(context.Background()); len(defs) != 0 {
		t.Fatalf("im mode=off darf switch_model_tier nicht gelistet sein: %#v", defs)
	}
	for _, s := range h.ag.Sections(context.Background()) {
		if s.Name == "router" {
			t.Fatalf("im mode=off darf agent.sections keine router-Section liefern")
		}
	}
}

func TestRouterGuardsToolsInvokeAndNoBrainPaths(t *testing.T) {
	// Statische Prüfung: router.go enthält keine fest verdrahteten Brain-/Governance-Pfade.
	rawRouterSrc, err := os.ReadFile("router.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"vscode/brain", "pflichtkern.md", ".dswf"} {
		if strings.Contains(string(rawRouterSrc), forbidden) {
			t.Fatalf("router.go darf keine Referenz auf %q enthalten", forbidden)
		}
	}

	h := newRouterTestHarness(t, map[string]any{
		"provider": "mock",
		"model":    "mock-base",
		"providers": map[string]any{
			"mock": map[string]any{"url": "https://mock.invalid/v1", "key": ""},
		},
		"router": map[string]any{
			"tiers": map[string]any{
				"mock": map[string]any{
					"fast":     map[string]any{"model": "mock-fast"},
					"worker":   map[string]any{"model": "mock-worker"},
					"frontier": map[string]any{"model": "mock-frontier"},
				},
			},
			"guards": []map[string]any{
				{
					"tools":           []string{"bash_sim"},
					"pathGlobs":       []string{"protected/**"},
					"commandPatterns": []string{`deploy\s+--prod`},
					"minTier":         "worker",
					"order":           []string{"fast", "worker", "frontier"},
					"message":         "Geschützter Bereich erfordert mindestens Tier worker.",
				},
			},
		},
	})

	var executed atomic.Int32
	h.toolsReg.Register(tools.Tool{
		Name: "bash_sim",
		Run: func(_ context.Context, _ map[string]any) (tools.Result, error) {
			executed.Add(1)
			return tools.Result{Text: "ok", OK: new(true)}, nil
		},
	})

	// 1. Auf Tier "fast" wird geschützter Pfad im nicht-interaktiven Modus mit Hinweis auf switch_model_tier blockiert.
	if code, err := h.cmds.Run(context.Background(), "/router set fast"); err != nil || code != 0 {
		t.Fatal(err)
	}
	res1 := h.toolsReg.Run(context.Background(), llm.ToolCall{
		ID:       "g1",
		Function: llm.ToolCallFunction{Name: "bash_sim", Arguments: `{"path":"protected/secret.txt"}`},
	})
	if res1.OK == nil || *res1.OK || executed.Load() != 0 {
		t.Fatalf("Guard hätte Tool blockieren müssen: res=%#v executed=%d", res1, executed.Load())
	}
	if !strings.Contains(res1.Text, ToolSwitchModelTier) || !strings.Contains(res1.Text, "worker") {
		t.Fatalf("Blockierungsmeldung fehlt Hinweis auf switch_model_tier/worker: %q", res1.Text)
	}

	// Unbeteiligter Pfad läuft auf "fast" durch.
	resFree := h.toolsReg.Run(context.Background(), llm.ToolCall{
		ID:       "g2",
		Function: llm.ToolCallFunction{Name: "bash_sim", Arguments: `{"path":"notes/todo.txt"}`},
	})
	if resFree.OK == nil || !*resFree.OK || executed.Load() != 1 {
		t.Fatalf("nicht-geschützter Pfad hätte durchlaufen müssen: res=%#v executed=%d", resFree, executed.Load())
	}

	// 2. Auf Tier "frontier" (Rank >= worker gemäß guard.order) wird commandPattern durchgelassen.
	if code, err := h.cmds.Run(context.Background(), "/router set frontier"); err != nil || code != 0 {
		t.Fatal(err)
	}
	res2 := h.toolsReg.Run(context.Background(), llm.ToolCall{
		ID:       "g3",
		Function: llm.ToolCallFunction{Name: "bash_sim", Arguments: `{"command":"deploy --prod"}`},
	})
	if res2.OK == nil || !*res2.OK || executed.Load() != 2 {
		t.Fatalf("Tier frontier hätte Guard passieren müssen: res=%#v executed=%d", res2, executed.Load())
	}

	// 3. Interaktiver Modus (input.asking + input.run): Bestätigung "allow" lässt zu, "block" blockiert.
	if code, err := h.cmds.Run(context.Background(), "/router set fast"); err != nil || code != 0 {
		t.Fatal(err)
	}
	h.hooks.After("input.asking", 10, func(c *core.Call) error {
		c.SetResult(true)
		return nil
	})
	dialogAnswer := "block"
	h.hooks.Before("input.run", -10, func(c *core.Call) error {
		c.SetResult(dialogAnswer)
		return nil
	})

	resBlockInteractive := h.toolsReg.Run(context.Background(), llm.ToolCall{
		ID:       "g4",
		Function: llm.ToolCallFunction{Name: "bash_sim", Arguments: `{"command":"deploy --prod"}`},
	})
	if resBlockInteractive.OK == nil || *resBlockInteractive.OK || executed.Load() != 2 {
		t.Fatalf("interaktive Ablehnung hätte blockieren müssen: res=%#v", resBlockInteractive)
	}

	dialogAnswer = "allow"
	resAllowInteractive := h.toolsReg.Run(context.Background(), llm.ToolCall{
		ID:       "g5",
		Function: llm.ToolCallFunction{Name: "bash_sim", Arguments: `{"command":"deploy --prod"}`},
	})
	if resAllowInteractive.OK == nil || !*resAllowInteractive.OK || executed.Load() != 3 {
		t.Fatalf("interaktive Bestätigung hätte durchlassen müssen: res=%#v", resAllowInteractive)
	}
}

func TestRouterStatuslineInputAboveAndSlashCommands(t *testing.T) {
	h := newRouterTestHarness(t, map[string]any{
		"provider": "mock",
		"model":    "mock-base",
		"providers": map[string]any{
			"mock": map[string]any{"url": "https://mock.invalid/v1", "key": ""},
		},
		"router": map[string]any{
			"tiers": map[string]any{
				"mock": map[string]any{
					"worker": map[string]any{
						"model":       "mock-worker",
						"reasoning":   "medium",
						"description": "Standard-Umsetzung",
					},
				},
			},
			"rules": []map[string]any{
				{
					"tier":   "worker",
					"match":  `.*`,
					"reason": "Normal\x1b[31m\nInjection\x1b]0;title\x07",
				},
			},
		},
	})

	bottomLines := func(b *tui.Box) []string {
		var lines []string
		res, _ := h.hooks.Invoke("ui.bottom_lines", func(c *core.Call) (any, error) { return lines, nil }, b, &lines)
		if out, ok := res.([]string); ok && len(out) > len(lines) {
			return out
		}
		return lines
	}

	// Turn-Klassifikation setzt Reason mit Steuerzeichen — Statusline muss bereinigen & einzeilig sein.
	_, _ = h.hooks.Invoke("agent.turn", func(_ *core.Call) (any, error) {
		above := bottomLines(nil)
		// Direktes statusline.items-Item prüfen (keine separate ui.bottom_lines-Zeile).
		var items []extensions.Item
		_, _ = h.hooks.Invoke("statusline.items", func(c *core.Call) (any, error) { return items, nil }, &items)
		routerItems := 0
		for _, it := range items {
			if it.Title == "router" {
				routerItems++
				if it.Text != "⇄ mock-base -> mock-worker-medium" {
					t.Fatalf("Router-Statusline-Item unerwartet: %q", it.Text)
				}
			}
		}
		if routerItems != 1 {
			t.Fatalf("erwartete genau 1 router-Item in statusline.items, bekam %d (%#v)", routerItems, items)
		}
		if len(above) != 1 {
			t.Fatalf("erwartete genau 1 gepackte Statusline-Zeile ohne separate Router-Zeile, bekam %#v", above)
		}
		if strings.Contains(above[0], "\x1b") {
			t.Fatalf("Steuerzeichen nicht bereinigt: %q", above[0])
		}
		if !strings.Contains(above[0], "⇄ mock-base -> mock-worker-medium") {
			t.Fatalf("kompaktes Router-Statusline-Item fehlt: %q", above[0])
		}
		t.Setenv("COLUMNS", "40")
		narrow := bottomLines(nil)
		if len(narrow) == 0 || !strings.Contains(strings.Join(narrow, "\n"), "⇄") {
			t.Fatalf("erwartete Router-Item auch bei Breite 40, bekam %#v", narrow)
		}
		for _, l := range narrow {
			if core.Cells(l) > 40 {
				t.Fatalf("Statusline-Zeile überschreitet Terminalbreite 40: cells=%d line=%q", core.Cells(l), l)
			}
		}
		return nil, nil
	}, "arbeite bitte")

	// /router statusline off blendet Zeile aus, statusline on blendet sie wieder ein.
	if code, err := h.cmds.Run(context.Background(), "/router statusline off"); err != nil || code != 0 {
		t.Fatalf("/router statusline off Fehler (%d, %v)", code, err)
	}
	for _, l := range bottomLines(nil) {
		if strings.Contains(l, "⇄") {
			t.Fatalf("Router-Statuszeile hätte bei statusline=off ausgeblendet sein müssen: %q", l)
		}
	}
	if code, err := h.cmds.Run(context.Background(), "/router statusline on"); err != nil || code != 0 {
		t.Fatalf("/router statusline on Fehler (%d, %v)", code, err)
	}
	foundAfterOn := false
	for _, l := range bottomLines(nil) {
		if strings.Contains(l, "⇄") {
			foundAfterOn = true
		}
	}
	if !foundAfterOn {
		t.Fatal("Router-Statuszeile hätte nach statusline on wieder erscheinen müssen")
	}

	// /router status, /router set, /router reset, /router hint, /router auto, /router off
	h.stdout.Reset()
	if code, err := h.cmds.Run(context.Background(), "/router"); err != nil || code != 0 {
		t.Fatalf("/router Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(h.stdout.String(), "Router mode:") || !strings.Contains(h.stdout.String(), "worker") {
		t.Fatalf("/router status Ausgabe unerwartet: %q", h.stdout.String())
	}

	for _, cmd := range []string{
		"/router hint",
		"/router auto",
		"/router set worker",
		"/router reset",
		"/router off",
	} {
		if code, err := h.cmds.Run(context.Background(), cmd); err != nil || code != 0 {
			t.Fatalf("Befehl %q fehlgeschlagen (%d, %v)", cmd, code, err)
		}
	}

	if code, err := h.cmds.Run(context.Background(), "/router set unbekannt"); err == nil || code == 0 {
		t.Fatal("unbekanntes Tier bei /router set hätte fehlschlagen müssen")
	}
	if code, err := h.cmds.Run(context.Background(), "/router invalidsub"); err == nil || code == 0 {
		t.Fatal("unbekannter Subcommand hätte fehlschlagen müssen")
	}
}

func TestRouterGuardsNoProviderTiersInvalidPatternsMessagesAndSanitization(t *testing.T) {
	// 1. Guards ohne konfigurierte Tiers für den aktiven Provider dürfen Tools nicht blockieren.
	hNoTiers := newRouterTestHarness(t, map[string]any{
		"provider": "prov-b",
		"model":    "b-base",
		"providers": map[string]any{
			"prov-a": map[string]any{"url": "https://a.invalid/v1", "key": ""},
			"prov-b": map[string]any{"url": "https://b.invalid/v1", "key": ""},
		},
		"router": map[string]any{
			"tiers": map[string]any{
				"prov-a": map[string]any{
					"worker": map[string]any{"model": "a-worker"},
				},
			},
			"guards": []map[string]any{
				{
					"tools":     []string{"shell_sim"},
					"pathGlobs": []string{"secret/**"},
					"minTier":   "worker",
				},
			},
		},
	})
	var ranNoTiers atomic.Int32
	hNoTiers.toolsReg.Register(tools.Tool{
		Name: "shell_sim",
		Run: func(_ context.Context, _ map[string]any) (tools.Result, error) {
			ranNoTiers.Add(1)
			return tools.Result{Text: "ok", OK: new(true)}, nil
		},
	})
	resNoTiers := hNoTiers.toolsReg.Run(context.Background(), llm.ToolCall{
		ID:       "nt1",
		Function: llm.ToolCallFunction{Name: "shell_sim", Arguments: `{"path":"secret/file.txt"}`},
	})
	if resNoTiers.OK == nil || !*resNoTiers.OK || ranNoTiers.Load() != 1 {
		t.Fatalf("Guard ohne Tiers für aktiven Provider hätte nicht blockieren dürfen: res=%#v ran=%d", resNoTiers, ranNoTiers.Load())
	}

	// 2. Ungültige Guard-Muster deaktivieren den Guard statt alles zu überblockieren;
	// numerisches minTier schlägt echtes Tier vor; unbekanntes minTier erzeugt Validierungswarnung;
	// benutzerdefinierte Meldung ohne Schlusspunkt wird sauber formatiert; hint-Modus verweist auf /router set.
	h := newRouterTestHarness(t, map[string]any{
		"provider": "mock",
		"model":    "mock-base",
		"providers": map[string]any{
			"mock": map[string]any{"url": "https://mock.invalid/v1", "key": ""},
		},
		"router": map[string]any{
			"tiers": map[string]any{
				"mock": map[string]any{
					"fast":   map[string]any{"model": "mock-fast", "rank": 1},
					"worker": map[string]any{"model": "mock-worker", "rank": 2},
				},
			},
			"guards": []map[string]any{
				{
					"tools":     []string{"broken_tool"},
					"pathGlobs": []string{"[invalid-glob"},
					"minTier":   "worker",
				},
				{
					"tools":           []string{"broken_regex_tool"},
					"commandPatterns": []string{"[invalid-regex"},
					"minTier":         "worker",
				},
				{
					"tools":   []string{"unknown_tier_tool"},
					"minTier": "phantom-tier",
				},
				{
					"tools":   []string{"ranked_tool"},
					"minTier": 2,
					"message": "Nur mit höherem Tier erlaubt",
				},
			},
		},
	})

	errs := h.routerExt.LoadConfig().Errors
	joinedErrs := strings.Join(errs, "\n")
	if !strings.Contains(joinedErrs, "ungültiger Glob") || !strings.Contains(joinedErrs, "ungültige Regex") || !strings.Contains(joinedErrs, "unbekanntes Tier") {
		t.Fatalf("erwartete Validierungswarnungen für Glob, Regex und unbekanntes minTier, bekam: %v", errs)
	}
	notes := strings.Join(h.inputExt.Notes(), "\n")
	if !strings.Contains(notes, "weitere, siehe /router status") {
		t.Fatalf("input.notes sollte bei mehreren Konfigurationsfehlern auf weitere Fehler und /router status hinweisen: %q", notes)
	}

	var ranBroken atomic.Int32
	for _, name := range []string{"broken_tool", "broken_regex_tool", "ranked_tool"} {
		toolName := name
		h.toolsReg.Register(tools.Tool{
			Name: toolName,
			Run: func(_ context.Context, _ map[string]any) (tools.Result, error) {
				ranBroken.Add(1)
				return tools.Result{Text: "ok", OK: new(true)}, nil
			},
		})
	}

	// Ungültige Guards dürfen nicht überblockieren.
	if res := h.toolsReg.Run(context.Background(), llm.ToolCall{
		ID:       "b1",
		Function: llm.ToolCallFunction{Name: "broken_tool", Arguments: `{"path":"any.txt"}`},
	}); res.OK == nil || !*res.OK {
		t.Fatalf("ungültiger Glob-Guard hätte nicht blockieren dürfen: %#v", res)
	}
	if res := h.toolsReg.Run(context.Background(), llm.ToolCall{
		ID:       "b2",
		Function: llm.ToolCallFunction{Name: "broken_regex_tool", Arguments: `{"command":"echo hi"}`},
	}); res.OK == nil || !*res.OK {
		t.Fatalf("ungültiger Regex-Guard hätte nicht blockieren dürfen: %#v", res)
	}

	// Numerisches minTier=2 schlägt im auto-Modus konkretes Tier "worker" vor und trennt Detail sauber mit Punkt.
	if code, err := h.cmds.Run(context.Background(), "/router set fast"); err != nil || code != 0 {
		t.Fatal(err)
	}
	resRanked := h.toolsReg.Run(context.Background(), llm.ToolCall{
		ID:       "r1",
		Function: llm.ToolCallFunction{Name: "ranked_tool", Arguments: `{}`},
	})
	if resRanked.OK == nil || *resRanked.OK {
		t.Fatalf("ranked_tool hätte blockiert werden müssen: %#v", resRanked)
	}
	if !strings.Contains(resRanked.Text, `Fehler: Router-Guard blockiert Tool "ranked_tool"`) {
		t.Fatalf("erwartete deutsche Blockiermeldung, bekam: %q", resRanked.Text)
	}
	if !strings.Contains(resRanked.Text, "Nur mit höherem Tier erlaubt. Nutze switch_model_tier(tier=\"worker\"") {
		t.Fatalf("erwartete saubere Zeichensetzung und konkretes Tier worker statt Rang 2: %q", resRanked.Text)
	}

	// Im hint-Modus empfiehlt die Blockiermeldung /router set worker statt automatischem switch_model_tier.
	if code, err := h.cmds.Run(context.Background(), "/router hint"); err != nil || code != 0 {
		t.Fatal(err)
	}
	resHintGuard := h.toolsReg.Run(context.Background(), llm.ToolCall{
		ID:       "r2",
		Function: llm.ToolCallFunction{Name: "ranked_tool", Arguments: `{}`},
	})
	if resHintGuard.OK == nil || *resHintGuard.OK {
		t.Fatalf("ranked_tool hätte im hint-Modus blockiert werden müssen: %#v", resHintGuard)
	}
	if !strings.Contains(resHintGuard.Text, "/router set worker") {
		t.Fatalf("hint-Guard-Meldung sollte /router set worker empfehlen: %q", resHintGuard.Text)
	}

	// 3. Interaktiver Guard-Dialog bereinigt Steuerzeichen in Label, Note und Choice-Descriptions.
	hEsc := newRouterTestHarness(t, map[string]any{
		"provider": "mock",
		"model":    "mock-base",
		"providers": map[string]any{
			"mock": map[string]any{"url": "https://mock.invalid/v1", "key": ""},
		},
		"router": map[string]any{
			"tiers": map[string]any{
				"mock": map[string]any{
					"fast\x1b[31m":       map[string]any{"model": "mock-fast", "rank": 1},
					"worker\x1b]0;x\x07": map[string]any{"model": "mock-worker", "rank": 2},
				},
			},
			"guards": []map[string]any{
				{
					"tools":   []string{"guarded_tool"},
					"minTier": "worker\x1b]0;x\x07",
					"message": "Achtung\x1b[31m",
				},
			},
		},
	})
	hEsc.toolsReg.Register(tools.Tool{
		Name: "guarded_tool",
		Run: func(_ context.Context, _ map[string]any) (tools.Result, error) {
			return tools.Result{Text: "ok", OK: new(true)}, nil
		},
	})
	if code, err := hEsc.cmds.Run(context.Background(), "/router set fast\x1b[31m"); err != nil || code != 0 {
		t.Fatal(err)
	}
	hEsc.hooks.After("input.asking", 10, func(c *core.Call) error {
		c.SetResult(true)
		return nil
	})
	var capturedBox *core.DialogBox
	hEsc.hooks.Before("input.run", -10, func(c *core.Call) error {
		if len(c.Args) > 0 {
			capturedBox, _ = c.Args[0].(*core.DialogBox)
		}
		c.SetResult("block")
		return nil
	})
	_ = hEsc.toolsReg.Run(context.Background(), llm.ToolCall{
		ID:       "e1",
		Function: llm.ToolCallFunction{Name: "guarded_tool", Arguments: `{}`},
	})
	if capturedBox == nil {
		t.Fatal("erwartete Dialog-Box im interaktiven Guard-Test")
	}
	for _, field := range []string{capturedBox.Label, capturedBox.Note} {
		if strings.Contains(field, "\x1b") || strings.Contains(field, "\x07") {
			t.Fatalf("Dialogfeld enthält unbereinigte Steuerzeichen: %q", field)
		}
	}
	for _, ch := range capturedBox.Choices {
		if strings.Contains(ch.Description, "\x1b") || strings.Contains(ch.Description, "\x07") || strings.Contains(ch.Description, "\n") {
			t.Fatalf("Dialog-Choice-Description enthält unbereinigte Steuerzeichen: %q", ch.Description)
		}
	}
}

func TestRouterHintPersistenceContinueModeSwitchingSanitizationAndNoDoubleRegister(t *testing.T) {
	var mu sync.Mutex
	var requestedModels []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		if m, ok := body["model"].(string); ok {
			requestedModels = append(requestedModels, m)
		}
		mu.Unlock()
		writeMockSSE(w, "ok")
	}))
	defer srv.Close()

	h := newRouterTestHarness(t, map[string]any{
		"provider": "mock",
		"model":    "mock-base",
		"providers": map[string]any{
			"mock": map[string]any{"url": srv.URL, "key": ""},
		},
		"router": map[string]any{
			"autoReset": true,
			"resetTier": "fast",
			"tiers": map[string]any{
				"mock": map[string]any{
					"fast": map[string]any{"model": "mock-fast", "reasoning": "low"},
					"deep": map[string]any{"model": "mock-deep", "reasoning": "high"},
				},
			},
			"rules": []map[string]any{
				{"tier": "deep", "match": `(?i)architektur`, "reason": "Architektur-Check"},
			},
		},
	})

	// 1. Doppelte Hook-Registrierung über RegisterHooks nach Plugin().InitWith darf nicht doppeln.
	testutil.InitPlugin(h.routerExt.Plugin(), h.hooks, nil)
	aboveCount := 0
	var bottomLines []string
	_, _ = h.hooks.Invoke("ui.bottom_lines", func(c *core.Call) (any, error) { return bottomLines, nil }, nil, &bottomLines)
	for _, line := range bottomLines {
		aboveCount += strings.Count(line, "⇄")
	}
	if aboveCount != 1 {
		t.Fatalf("erwartete genau 1 Router-Statuszeile trotz zusätzlichem RegisterHooks, bekam %d", aboveCount)
	}

	// 2. /continue <grund> bzw. agent.Continue darf Grund-String nicht als User-Prompt klassifizieren.
	if err := h.store.AppendMessage(llm.Message{Role: "user", Content: "hallo"}); err != nil {
		t.Fatal(err)
	}
	if err := h.ag.Continue(context.Background(), "architektur"); err != nil {
		t.Fatalf("agent.Continue fehlgeschlagen: %v", err)
	}
	mu.Lock()
	if len(requestedModels) != 1 || requestedModels[0] != "mock-base" {
		mu.Unlock()
		t.Fatalf("agent.Continue mit Grund 'architektur' hätte mock-base senden müssen, bekam %v", requestedModels)
	}
	mu.Unlock()

	// 3. Wechsel von auto (mit aktivem Regel-Tier) nach hint räumt Regel-Tier sofort ab;
	// nach Turn-Ende im hint-Modus (mit autoReset=true und resetTier=fast) bleibt Hint sichtbar
	// UND resetTier schaltet im hint-Modus NICHT automatisch um!
	if err := h.cfg.Save(map[string]any{"router": map[string]any{"autoReset": false}}, false); err != nil {
		t.Fatal(err)
	}
	_, _ = h.hooks.Invoke("agent.turn", func(_ *core.Call) (any, error) {
		return nil, nil
	}, "Bitte Architektur prüfen")
	cur, _ := h.modelExt.Current(context.Background())
	if cur.Model != "mock-deep" {
		t.Fatalf("erwartete mock-deep im auto-Modus, bekam %q", cur.Model)
	}

	if code, err := h.cmds.Run(context.Background(), "/router hint"); err != nil || code != 0 {
		t.Fatal(err)
	}
	cur, _ = h.modelExt.Current(context.Background())
	if cur.Model != "mock-base" {
		t.Fatalf("Wechsel nach hint hätte Regel-Tier abräumen müssen, bekam %q", cur.Model)
	}

	if err := h.cfg.Save(map[string]any{"router": map[string]any{"autoReset": true}}, false); err != nil {
		t.Fatal(err)
	}
	_, _ = h.hooks.Invoke("agent.turn", func(_ *core.Call) (any, error) {
		return nil, nil
	}, "Noch eine Architektur-Frage")
	// Nach Turn-Ende: Hinweis noch vorhanden, aber kein Auto-Switch auf resetTier ("fast")!
	joinedNotes := strings.Join(h.inputExt.Notes(), "\n")
	if !strings.Contains(joinedNotes, "deep") || !strings.Contains(joinedNotes, "Architektur-Check") {
		t.Fatalf("Hint-Empfehlung hätte nach Turn-Ende sichtbar bleiben müssen: %q", joinedNotes)
	}
	if sl := h.routerExt.statusLineWithConfig(h.routerExt.LoadConfig()); !strings.Contains(sl, "hint -> deep") || !strings.Contains(sl, "tier: base") {
		t.Fatalf("Statusline nach Hint-Turn unerwartet: %q", sl)
	}
	cur, _ = h.modelExt.Current(context.Background())
	if cur.Model != "mock-base" {
		t.Fatalf("im hint-Modus darf autoReset/resetTier nicht automatisch auf mock-fast umschalten, bekam %q", cur.Model)
	}
	// chat.end räumt Hint sauber ab.
	_, _ = h.hooks.Invoke("chat.end", nil, h.store)
	if sl := h.routerExt.statusLineWithConfig(h.routerExt.LoadConfig()); strings.Contains(sl, "hint ->") {
		t.Fatalf("chat.end hätte Hint entfernen müssen: %q", sl)
	}

	// 4. Env S0LITE_ROUTER_MODE wirkt auch nach vorherigem /router hint; /router auto während Env zeigt Laufzeit-Override;
	// Sync() räumt Laufzeit-Override wieder zugunsten von Env/Config ab.
	t.Setenv(EnvRouterMode, "off")
	if rc := h.routerExt.LoadConfig(); rc.Mode != ModeOff || !rc.ModeFromEnv {
		t.Fatalf("Env S0LITE_ROUTER_MODE=off hätte nach /router hint greifen müssen: %#v", rc)
	}
	h.stdout.Reset()
	if code, err := h.cmds.Run(context.Background(), "/router set deep"); err != nil || code != 0 {
		t.Fatalf("/router set im mode=off Fehler (%d, %v)", code, err)
	}
	if out := h.stdout.String(); !strings.Contains(out, "inaktiv") || !strings.Contains(out, "/router auto") {
		t.Fatalf("/router set im mode=off hätte deutliche Warnung ausgeben müssen, bekam %q", out)
	}

	if code, err := h.cmds.Run(context.Background(), "/router auto"); err != nil || code != 0 {
		t.Fatal(err)
	}
	h.stdout.Reset()
	if code, err := h.cmds.Run(context.Background(), "/router status"); err != nil || code != 0 {
		t.Fatal(err)
	}
	if out := h.stdout.String(); !strings.Contains(out, "Laufzeit-Override") {
		t.Fatalf("/router status sollte aktiven Laufzeit-Override anzeigen, bekam %q", out)
	}

	// /router set im auto-Modus mit autoReset=true dokumentiert Turn-Reset und pausiertes Regel-Routing.
	h.stdout.Reset()
	if code, err := h.cmds.Run(context.Background(), "/router set deep"); err != nil || code != 0 {
		t.Fatal(err)
	}
	if out := h.stdout.String(); !strings.Contains(out, "Regel-Routing pausiert") || !strings.Contains(out, "zurückgesetzt") {
		t.Fatalf("/router set Ausgabe fehlt Auto-Reset-/Regel-Hinweis: %q", out)
	}

	h.routerExt.Sync()
	if rc := h.routerExt.LoadConfig(); rc.Mode != ModeOff || !rc.ModeFromEnv {
		t.Fatalf("Sync() hätte Laufzeit-Override zurücksetzen müssen, bekam %#v", rc)
	}

	// 5. /router status bereinigt Steuerzeichen in resetTier, provider und model.
	hSan := newRouterTestHarness(t, map[string]any{
		"provider": "mock\x1b[31m",
		"model":    "base\x1b]0;evil\x07",
		"providers": map[string]any{
			"mock\x1b[31m": map[string]any{"url": "https://mock.invalid/v1", "key": ""},
		},
		"router": map[string]any{
			"resetTier": "bad\x1b[31m\x1b]0;title\x07",
			"tiers": map[string]any{
				"mock\x1b[31m": map[string]any{
					"fast": map[string]any{"model": "m-fast"},
				},
			},
		},
	})
	hSan.stdout.Reset()
	if code, err := hSan.cmds.Run(context.Background(), "/router status"); err != nil || code != 0 {
		t.Fatalf("/router status Sanitization-Test Fehler (%d, %v)", code, err)
	}
	statusOut := hSan.stdout.String()
	if strings.Contains(statusOut, "\x1b") || strings.Contains(statusOut, "\x07") {
		t.Fatalf("/router status enthält unbereinigte Steuerzeichen: %q", statusOut)
	}
}

func TestRouterStatuslineSameModelDifferentEffort(t *testing.T) {
	cfg, err := core.DefaultConfig()
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	if err := cfg.Save(map[string]any{
		"provider": "mock",
		"model":    "mock-same",
		"providers": map[string]any{
			"mock": map[string]any{
				"models": map[string]any{
					"mock-same": map[string]any{
						"body": map[string]any{
							"reasoning_effort": "low",
						},
					},
				},
			},
		},
		"router": map[string]any{
			"mode":       "auto",
			"statusline": true,
			"tiers": map[string]any{
				"mock": map[string]any{
					"deep": map[string]any{
						"model":     "mock-same",
						"reasoning": "high",
					},
					"same": map[string]any{
						"model":     "mock-same",
						"reasoning": "low",
					},
				},
			},
		},
	}, false); err != nil {
		t.Fatalf("cfg.Save: %v", err)
	}

	ext := NewExtension(cfg, core.NewHookRegistry(), nil, nil, nil, nil, nil)
	rc := ext.LoadConfig()
	ext.mu.Lock()
	ext.activeTier = "deep"
	ext.mu.Unlock()
	if got := ext.compactStatuslineText(rc); got != "⇄ mock-same-low -> mock-same-high" {
		t.Fatalf("gleiches Modell / anderer Effort: got %q, want %q", got, "⇄ mock-same-low -> mock-same-high")
	}

	ext.mu.Lock()
	ext.activeTier = "same"
	ext.mu.Unlock()
	if got := ext.compactStatuslineText(rc); got != "⇄ same:mock-same-low" {
		t.Fatalf("gleiches Modell / gleicher Effort: got %q, want %q", got, "⇄ same:mock-same-low")
	}
}

func TestRouterTypedHookArgValidation(t *testing.T) {
	h := newRouterTestHarness(t, map[string]any{
		"provider": "mock",
		"model":    "mock-base",
		"providers": map[string]any{
			"mock": map[string]any{"url": "https://mock.invalid/v1", "key": ""},
		},
		"router": map[string]any{
			"mode": "auto",
			"tiers": map[string]any{
				"mock": map[string]any{
					"fast": map[string]any{"model": "mock-fast"},
				},
			},
			"rules": []map[string]any{
				{"tier": "fast", "match": `(?i)quick`},
			},
		},
	})

	// Ungültiger Typ in agent.turn -> expliziter Fehler statt stillem Ignorieren.
	if _, err := h.hooks.Invoke("agent.turn", nil, 12345); err == nil {
		t.Fatal("erwartete Typfehler bei nicht-string Argument in agent.turn")
	}
	if _, err := h.hooks.Invoke("agent.turn", nil, nil); err == nil {
		t.Fatal("erwartete Typfehler bei nil für string-Argument in agent.turn")
	}

	// Ungültiger Typ in agent.work -> expliziter Fehler.
	if _, err := h.hooks.Invoke("agent.work", nil, 99); err == nil {
		t.Fatal("erwartete Typfehler bei nicht-string Argument in agent.work")
	}
	if _, err := h.hooks.Invoke("agent.work", nil, nil); err == nil {
		t.Fatal("erwartete Typfehler bei nil für string-Argument in agent.work")
	}

	// Ungültiger Typ in llm.current -> expliziter Fehler (wenn call.Result nicht bereits durch einen früheren Hook gesetzt wurde).
	soloHooks := core.NewHookRegistry()
	soloExt := NewExtension(h.cfg, soloHooks, nil, nil, nil, nil, nil)
	testutil.InitPlugin(soloExt.Plugin(), soloHooks, nil)
	if _, err := soloHooks.Invoke("llm.current", nil, "not-current"); err == nil {
		t.Fatal("erwartete Typfehler bei ungültigem Argument in llm.current")
	}

	// *llm.Current als Argument in llm.current funktioniert weiterhin fehlerfrei.
	if code, err := h.cmds.Run(context.Background(), "/router set fast"); err != nil || code != 0 {
		t.Fatalf("/router set fast: (%d, %v)", code, err)
	}
	curArg := &llm.Current{Provider: llm.Provider{Name: "mock"}, Model: "mock-base"}
	res, err := h.hooks.Invoke("llm.current", nil, curArg)
	if err != nil {
		t.Fatalf("llm.current mit *llm.Current fehlgeschlagen: %v", err)
	}
	gotCur, ok := res.(llm.Current)
	if !ok || gotCur.Model != "mock-fast" {
		t.Fatalf("llm.current Ergebnis = %#v, erwartet Model mock-fast", res)
	}

	// Auch soloExt übernimmt *llm.Current aus call.Args[0] direkt.
	soloExt.mu.Lock()
	soloExt.activeTier = "fast"
	soloExt.mu.Unlock()
	resSolo, err := soloHooks.Invoke("llm.current", nil, curArg)
	if err != nil {
		t.Fatalf("soloHooks llm.current mit *llm.Current fehlgeschlagen: %v", err)
	}
	if gotSolo, ok := resSolo.(llm.Current); !ok || gotSolo.Model != "mock-fast" {
		t.Fatalf("soloHooks llm.current Ergebnis = %#v, erwartet Model mock-fast", resSolo)
	}
}
