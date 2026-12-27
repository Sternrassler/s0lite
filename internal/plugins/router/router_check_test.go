package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Sternrassler/s0lite/internal/llm"
)

func TestRouterTestsSchemaValidationErrors(t *testing.T) {
	t.Run("non-array router.tests reports error", func(t *testing.T) {
		h := newRouterTestHarness(t, map[string]any{
			"provider": "mock",
			"model":    "mock-base",
			"providers": map[string]any{
				"mock": map[string]any{"url": "https://mock.invalid/v1", "key": ""},
			},
			"router": map[string]any{
				"tiers": map[string]any{
					"mock": map[string]any{
						"fast": map[string]any{"model": "mock-fast"},
					},
				},
				"tests": "not-an-array",
			},
		})

		rc := h.routerExt.LoadConfig()
		if len(rc.Errors) != 1 || !strings.Contains(rc.Errors[0], "router.tests: Array erwartet") {
			t.Fatalf("erwartete Array-Fehler in Errors, bekam %#v", rc.Errors)
		}
		if len(rc.Warnings) != 0 {
			t.Fatalf("erwartete keine Warnings bei Nicht-Array, bekam %#v", rc.Warnings)
		}
		if !slices.Equal(h.routerExt.LoadConfig().Errors, rc.Errors) {
			t.Fatalf("Validate() weicht von Errors ab")
		}
	})

	t.Run("invalid entries report Errors and are skipped during golden evaluation", func(t *testing.T) {
		h := newRouterTestHarness(t, map[string]any{
			"provider": "mock",
			"model":    "mock-base",
			"providers": map[string]any{
				"mock": map[string]any{"url": "https://mock.invalid/v1", "key": ""},
			},
			"router": map[string]any{
				"tiers": map[string]any{
					"mock": map[string]any{
						"fast": map[string]any{"model": "mock-fast"},
					},
				},
				"rules": []map[string]any{
					{"tier": "fast", "match": `^ping$`},
				},
				"tests": []any{
					"nicht-ein-objekt",
					map[string]any{"expectTier": "fast"},                      // missing prompt
					map[string]any{"prompt": "   \t ", "expectTier": "fast"},  // empty prompt
					map[string]any{"prompt": 42, "expectTier": "fast"},        // non-string prompt
					map[string]any{"prompt": "ping", "expectTier": 123},       // non-string expectTier
					map[string]any{"prompt": "ping", "expectTier": "ghost"},   // unknown expectTier
					map[string]any{"prompt": "ping", "expectTier": "fast"},    // valid pass
					map[string]any{"prompt": "unmatched-x", "expectTier": ""}, // valid pass (empty -> unmatched)
					map[string]any{"prompt": "ping", "expectTier": ""},        // valid fail (index 8)
				},
			},
		})

		rc := h.routerExt.LoadConfig()
		wantErrSubs := []string{
			"router.tests[0]: Objekt erwartet",
			"router.tests[1].prompt: darf nicht leer sein",
			"router.tests[2].prompt: darf nicht leer sein",
			"router.tests[3].prompt: Zeichenkette erwartet",
			"router.tests[4].expectTier: Zeichenkette erwartet",
			`router.tests[5].expectTier: Tier "ghost" für Provider "mock" nicht definiert`,
		}
		if len(rc.Errors) != len(wantErrSubs) {
			t.Fatalf("erwartete %d Schemafehler, bekam %d: %#v", len(wantErrSubs), len(rc.Errors), rc.Errors)
		}
		for i, sub := range wantErrSubs {
			if !strings.Contains(rc.Errors[i], sub) {
				t.Fatalf("Errors[%d] = %q, erwartet Teilstring %q", i, rc.Errors[i], sub)
			}
		}

		// Ungültige Einträge (0..5) wurden übersprungen; nur Eintrag 8 liefert Golden-Warning mit Originalindex 8.
		if len(rc.Warnings) != 1 || !strings.Contains(rc.Warnings[0], "router.tests[8]") {
			t.Fatalf("erwartete genau eine Golden-Warning für router.tests[8], bekam %#v", rc.Warnings)
		}
		if !slices.Equal(h.routerExt.LoadConfig().Errors, rc.Errors) {
			t.Fatalf("Validate() darf keine Golden-Warnings enthalten: got %#v, want %#v", h.routerExt.LoadConfig().Errors, rc.Errors)
		}
	})

	t.Run("wildcard fallback tiers validate expectTier", func(t *testing.T) {
		h := newRouterTestHarness(t, map[string]any{
			"provider": "custom-prov",
			"model":    "custom-base",
			"providers": map[string]any{
				"custom-prov": map[string]any{"url": "https://custom.invalid/v1", "key": ""},
			},
			"router": map[string]any{
				"tiers": map[string]any{
					"*": map[string]any{
						"mini": map[string]any{"model": "wildcard-mini"},
					},
				},
				"rules": []map[string]any{
					{"tier": "mini", "match": `^quick$`},
				},
				"tests": []map[string]any{
					{"prompt": "quick", "expectTier": "mini"},
					{"prompt": "quick", "expectTier": "missing-in-wildcard"},
				},
			},
		})

		rc := h.routerExt.LoadConfig()
		if len(rc.Errors) != 1 || !strings.Contains(rc.Errors[0], "router.tests[1].expectTier") || !strings.Contains(rc.Errors[0], "missing-in-wildcard") {
			t.Fatalf("erwartete genau einen Wildcard-Tier-Fehler für tests[1], bekam %#v", rc.Errors)
		}
		if len(rc.Warnings) != 0 {
			t.Fatalf("erwartete keine Golden-Warnings (tests[0] passt, tests[1] übersprungen), bekam %#v", rc.Warnings)
		}
	})
}

func TestRouterTestsGoldenEvaluationWarningsAndReachabilityCoexistence(t *testing.T) {
	h := newRouterTestHarness(t, map[string]any{
		"provider": "mock",
		"model":    "mock-base",
		"providers": map[string]any{
			"mock": map[string]any{"url": "https://mock.invalid/v1", "key": ""},
		},
		"router": map[string]any{
			"tiers": map[string]any{
				"mock": map[string]any{
					"fast": map[string]any{"model": "mock-fast"},
					"deep": map[string]any{"model": "mock-deep"},
				},
			},
			"rules": []map[string]any{
				{"tier": "fast", "match": `^fix:`, "minLen": 0, "maxLen": 0, "reason": "quick-fix"},
				{"tier": "deep", "match": `^fix:`, "minLen": 5, "maxLen": 50, "reason": "shadowed-deep"},
			},
			"tests": []map[string]any{
				{"prompt": "fix: typo", "expectTier": "FAST"},            // pass (case-insensitive)
				{"prompt": "plain question"},                             // pass (missing expectTier -> unmatched)
				{"prompt": "another plain question", "expectTier": ""},   // pass (empty expectTier -> unmatched)
				{"prompt": "fix: complex arch", "expectTier": "deep"},    // fail (expected deep, got fast)
				{"prompt": "no rule matches", "expectTier": "fast"},      // fail (expected fast, got unmatched)
				{"prompt": "fix: should be unmatched", "expectTier": ""}, // fail (expected unmatched, got fast)
			},
		},
	})

	rc := h.routerExt.LoadConfig()
	if len(rc.Errors) != 0 {
		t.Fatalf("erwartete keine Errors, bekam %#v", rc.Errors)
	}
	if len(h.routerExt.LoadConfig().Errors) != 0 {
		t.Fatalf("Validate() muss leer sein bei reinen Warnings, bekam %#v", h.routerExt.LoadConfig().Errors)
	}

	// 1 Reachability-Warning + 3 Golden-Warnings.
	if len(rc.Warnings) != 4 {
		t.Fatalf("erwartete 4 Warnings (1 Reachability + 3 Golden), bekam %d: %#v", len(rc.Warnings), rc.Warnings)
	}
	joined := strings.Join(rc.Warnings, "\n")
	for _, want := range []string{
		"router.rules[1]",
		"router.tests[3]",
		"router.tests[4]",
		"router.tests[5]",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("Warnings fehlt %q in:\n%s", want, joined)
		}
	}
}

func TestRouterCheckCommandPassFailErrorsSanitizationAndNoLLM(t *testing.T) {
	var httpCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		httpCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	// 1. Pass case (with reachability warning still returns exit code 0).
	hPass := newRouterTestHarness(t, map[string]any{
		"provider": "mock",
		"model":    "mock-base",
		"providers": map[string]any{
			"mock": map[string]any{"url": srv.URL, "key": ""},
		},
		"router": map[string]any{
			"mode": "auto",
			"tiers": map[string]any{
				"mock": map[string]any{
					"fast": map[string]any{"model": "mock-fast"},
					"deep": map[string]any{"model": "mock-deep"},
				},
			},
			"rules": []map[string]any{
				{"tier": "fast", "match": `^quick`, "minLen": 0, "maxLen": 0},
				{"tier": "deep", "match": `^quick`, "minLen": 5, "maxLen": 20},
			},
			"tests": []map[string]any{
				{"prompt": "quick ping", "expectTier": "fast"},
				{"prompt": "other prompt"},
			},
		},
	})

	hPass.stdout.Reset()
	code, err := hPass.cmds.Run(context.Background(), "/router check")
	if err != nil || code != 0 {
		t.Fatalf("/router check (pass) = (%d, %v), want (0, nil)", code, err)
	}
	outPass := hPass.stdout.String()
	for _, want := range []string{
		"Reachability warnings (1):",
		"Golden tests (2):",
		"PASS router.tests[0]: expect=fast actual=fast",
		"PASS router.tests[1]: expect=unmatched actual=unmatched",
		"Summary: PASS (passed=2, failed=0, skipped=0, errors=0, reachability_warnings=1)",
	} {
		if !strings.Contains(outPass, want) {
			t.Fatalf("/router check Ausgabe fehlt %q:\n%s", want, outPass)
		}
	}
	if httpCalls.Load() != 0 {
		t.Fatalf("erwartete 0 HTTP/LLM-Calls bei /router check, bekam %d", httpCalls.Load())
	}
	if snap := hPass.routerExt.TelemetrySnapshot(); snap != (TelemetrySnapshot{}) {
		t.Fatalf("TelemetrySnapshot mutiert durch /router check: %+v", snap)
	}

	// Usage error on extra args.
	if code, err := hPass.cmds.Run(context.Background(), "/router check extra"); err == nil || code != 1 {
		t.Fatalf("/router check mit Zusatzargumenten hätte Exit-Code 1 liefern müssen: (%d, %v)", code, err)
	}

	// 2. Fail & Errors & Sanitization case.
	hFail := newRouterTestHarness(t, map[string]any{
		"provider": "mock",
		"model":    "mock-base",
		"providers": map[string]any{
			"mock": map[string]any{"url": srv.URL, "key": ""},
		},
		"router": map[string]any{
			"tiers": map[string]any{
				"mock": map[string]any{
					"fast": map[string]any{"model": "mock-fast"},
				},
			},
			"rules": []map[string]any{
				{"tier": "fast", "match": `^go$`},
			},
			"tests": []any{
				map[string]any{"prompt": "go", "expectTier": "evil\x1b[31m\x1b]0;pwn\x07\n"},
				map[string]any{"prompt": "go", "expectTier": ""},
			},
		},
	})

	hFail.stdout.Reset()
	code, err = hFail.cmds.Run(context.Background(), "/router check")
	if err == nil || code != 1 {
		t.Fatalf("/router check (fail+errors) = (%d, %v), want (1, non-nil)", code, err)
	}
	outFail := hFail.stdout.String()
	if strings.Contains(outFail, "\x1b") || strings.Contains(outFail, "\x07") || strings.Contains(outFail, "pwn") {
		t.Fatalf("/router check Ausgabe enthält unbereinigte Steuerzeichen/OSC: %q", outFail)
	}
	for _, want := range []string{
		"Errors (1):",
		"SKIP router.tests[0]: ungültiges Schema",
		"FAIL router.tests[1]:",
		"Summary: FAIL (passed=0, failed=1, skipped=1, errors=1, reachability_warnings=0)",
	} {
		if !strings.Contains(outFail, want) {
			t.Fatalf("/router check (fail) fehlt %q:\n%s", want, outFail)
		}
	}
	if httpCalls.Load() != 0 {
		t.Fatalf("erwartete 0 HTTP/LLM-Calls bei /router check (fail), bekam %d", httpCalls.Load())
	}
}

func TestRouterTestCommandSlashArgvContextSanitizationAndZeroMutation(t *testing.T) {
	var httpCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		httpCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	h := newRouterTestHarness(t, map[string]any{
		"provider": "mock",
		"model":    "mock-base",
		"providers": map[string]any{
			"mock": map[string]any{"url": srv.URL, "key": ""},
		},
		"router": map[string]any{
			"mode":      "auto",
			"autoReset": false,
			"order":     []string{"fast", "deep"},
			"tiers": map[string]any{
				"mock": map[string]any{
					"fast": map[string]any{"model": "mock-fast", "reasoning": "low"},
					"deep": map[string]any{"model": "mock-deep", "reasoning": "high"},
				},
			},
			"rules": []any{
				"ungültiger-eintrag",
				map[string]any{"tier": "fast", "match": `(?i)quick`, "reason": "schnell\x1b[31m\n"},
				map[string]any{"tier": "deep", "match": `(?i)deep`, "reason": "tief\x1b]0;secret\x07"},
			},
		},
	})

	// Vorzustand setzen: aktives Tier = deep (manual), warm cache >= 32000 Tokens -> Downgrade auf fast wird von cache_guard geblockt!
	if code, err := h.cmds.Run(context.Background(), "/router set deep"); err != nil || code != 0 {
		t.Fatalf("/router set deep: (%d, %v)", code, err)
	}
	gen := h.routerExt.cacheTel.BeginCall()
	h.routerExt.cacheTel.Record(gen, "mock", "mock-deep", llm.Usage{PromptTokens: 40000, CachedTokens: 10000})

	cfgBefore, err := os.ReadFile(h.cfgPath)
	if err != nil {
		t.Fatalf("config.json lesen: %v", err)
	}

	// 1. Leerer Prompt (Slash und RunArgv) -> Exit-Code 1.
	for _, runFn := range []func() (int, error){
		func() (int, error) { return h.cmds.Run(context.Background(), "/router test") },
		func() (int, error) { return h.cmds.Run(context.Background(), "/router test   \t ") },
		func() (int, error) { return h.cmds.RunArgv(context.Background(), []string{"/router", "test"}) },
		func() (int, error) { return h.cmds.RunArgv(context.Background(), []string{"/router", "test", "  "}) },
	} {
		if code, err := runFn(); err == nil || code != 1 {
			t.Fatalf("leerer /router test Prompt hätte Exit-Code 1 liefern müssen: (%d, %v)", code, err)
		}
	}

	// 2. Slash-Freitext mit Mehrfachtreffer und Steuerzeichen.
	h.stdout.Reset()
	code, err := h.cmds.Run(context.Background(), "/router test quick and deep \x1b[32m\x1b]0;osc\x07")
	if err != nil || code != 0 {
		t.Fatalf("/router test (slash) = (%d, %v), want (0, nil)", code, err)
	}
	outSlash := h.stdout.String()
	if strings.Contains(outSlash, "\x1b") || strings.Contains(outSlash, "\x07") || strings.Contains(outSlash, "secret") || strings.Contains(outSlash, "osc") {
		t.Fatalf("/router test enthält unbereinigte Steuerzeichen/OSC: %q", outSlash)
	}
	for _, want := range []string{
		"mode: auto",
		"cache_guard: enabled=true",
		"state=warm",
		"decision=blocked",
		"Selected: fast -> mock/mock-fast [low] (router.rules[1])",
		"Matches (2):",
		"router.rules[1]: tier=fast, reason=schnell",
		"router.rules[2]: tier=deep, reason=tief",
	} {
		if !strings.Contains(outSlash, want) {
			t.Fatalf("/router test Ausgabe fehlt %q:\n%s", want, outSlash)
		}
	}

	// 3. RunArgv (CommandArgsFromContext) mit unmatched Prompt und Leerzeichen-Bewahrung.
	h.stdout.Reset()
	code, err = h.cmds.RunArgv(context.Background(), []string{"/router", "test", "unrelated   prompt"})
	if err != nil || code != 0 {
		t.Fatalf("/router test (RunArgv) = (%d, %v), want (0, nil)", code, err)
	}
	outArgv := h.stdout.String()
	for _, want := range []string{
		"prompt=unrelated   prompt",
		"mode: auto",
		"cache_guard:",
		"decision=n/a",
		"Selected: unmatched",
		"Matches (0): none",
	} {
		if !strings.Contains(outArgv, want) {
			t.Fatalf("/router test (RunArgv) fehlt %q:\n%s", want, outArgv)
		}
	}

	// 4. Keine Seiteneffekte: 0 HTTP-Calls, unveränderte TelemetrySnapshot, aktiver Tier, CacheTelemetry und config.json.
	if httpCalls.Load() != 0 {
		t.Fatalf("erwartete 0 HTTP/LLM-Calls bei /router test, bekam %d", httpCalls.Load())
	}
	if snap := h.routerExt.TelemetrySnapshot(); snap != (TelemetrySnapshot{}) {
		t.Fatalf("RoutingTelemetry wurde durch /router test verändert: %+v", snap)
	}
	h.routerExt.mu.Lock()
	activeTier := h.routerExt.activeTier
	activeSource := h.routerExt.activeSource
	lastDec := h.routerExt.lastDecision
	h.routerExt.mu.Unlock()
	if activeTier != "deep" || activeSource != "manual" || lastDec.Tier != "deep" {
		t.Fatalf("Router-Zustand wurde durch /router test verändert: tier=%q source=%q last=%+v", activeTier, activeSource, lastDec)
	}
	if h.routerExt.cacheTel.BeginCall() != gen {
		t.Fatalf("CacheTelemetry Generation wurde durch /router test verändert")
	}
	cfgAfter, err := os.ReadFile(h.cfgPath)
	if err != nil {
		t.Fatalf("config.json lesen (nachher): %v", err)
	}
	if string(cfgAfter) != string(cfgBefore) {
		t.Fatalf("config.json wurde durch /router test verändert")
	}
}

func TestRouterCommandDocumentsCheckAndTest(t *testing.T) {
	h := newRouterTestHarness(t, nil)
	cmd, ok := h.cmds.Find("/router")
	if !ok || cmd == nil {
		t.Fatal("Command /router nicht registriert")
	}
	if _, exists := cmd.Options["check"]; !exists {
		t.Fatalf("routerCommand().Options fehlt 'check': %#v", cmd.Options)
	}
	if _, exists := cmd.Options["test <prompt>"]; !exists {
		t.Fatalf("routerCommand().Options fehlt 'test <prompt>': %#v", cmd.Options)
	}

	_, err := h.cmds.Run(context.Background(), "/router unknown-subcmd")
	if err == nil {
		t.Fatal("erwartete Verwendungsfehler bei unbekanntem Subcommand")
	}
	msg := err.Error()
	if !strings.Contains(msg, "check") || !strings.Contains(msg, "test <prompt>") {
		t.Fatalf("Verwendungsfehlermeldung fehlt check / test <prompt>: %q", msg)
	}
}
