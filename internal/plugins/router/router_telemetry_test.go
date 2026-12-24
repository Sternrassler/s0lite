package router

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/Sternrassler/s0lite/internal/core"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestRouterTelemetryEvaluateRules(t *testing.T) {
	rules := []RuleSpec{
		{
			Tier:    "broken",
			Match:   ".*",
			regex:   regexp.MustCompile(".*"),
			invalid: true,
		},
		{
			Tier:   "short",
			MinLen: 2,
			MaxLen: 5,
			Match:  "^[a-zäöü€]+$",
			regex:  regexp.MustCompile("^[a-zäöü€]+$"),
		},
		{
			Tier:   "arch",
			MinLen: 4,
			Match:  `(?i)architektur`,
			regex:  regexp.MustCompile(`(?i)architektur`),
		},
		{
			Tier:   "plan",
			MinLen: 4,
			Match:  `(?i)plan`,
			regex:  regexp.MustCompile(`(?i)plan`),
		},
		{
			Tier:    "broken_late",
			Match:   ".*",
			regex:   regexp.MustCompile(".*"),
			invalid: true,
		},
	}

	tests := []struct {
		name      string
		rules     []RuleSpec
		prompt    string
		wantFirst int
		wantCount int
	}{
		{
			name:      "nil rules return -1 and 0",
			rules:     nil,
			prompt:    "hello",
			wantFirst: -1,
			wantCount: 0,
		},
		{
			name:      "no matching rules (invalid rule ignored)",
			rules:     rules,
			prompt:    "unmatched prompt",
			wantFirst: -1,
			wantCount: 0,
		},
		{
			name:      "whitespace trimmed for rune length check but raw prompt checked by regex",
			rules:     rules,
			prompt:    "  abc  ",
			wantFirst: -1,
			wantCount: 0,
		},
		{
			name:      "utf8 multi-byte runes counted as runes not bytes",
			rules:     rules,
			prompt:    "äöü€",
			wantFirst: 1,
			wantCount: 1,
		},
		{
			name:      "whitespace trimmed for minLen and maxLen when regex allows spaces or is empty",
			rules:     []RuleSpec{{Tier: "trim", MinLen: 2, MaxLen: 4}},
			prompt:    "   äöü   ",
			wantFirst: 0,
			wantCount: 1,
		},
		{
			name:      "single regex match returns its 0-based index and count 1",
			rules:     rules,
			prompt:    "Bitte Architektur pruefen",
			wantFirst: 2,
			wantCount: 1,
		},
		{
			name:      "multiple matches return first index and total count",
			rules:     rules,
			prompt:    "Architektur und Plan erstellen",
			wantFirst: 2,
			wantCount: 2,
		},
		{
			name:      "minLen boundary rejects too-short trimmed prompt",
			rules:     []RuleSpec{{Tier: "trim", MinLen: 4}},
			prompt:    "  abc  ",
			wantFirst: -1,
			wantCount: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotFirst, gotCount := EvaluateRules(tc.rules, tc.prompt)
			if gotFirst != tc.wantFirst || gotCount != tc.wantCount {
				t.Fatalf("EvaluateRules() = (%d, %d), want (%d, %d)", gotFirst, gotCount, tc.wantFirst, tc.wantCount)
			}
		})
	}
}

func TestRouterTelemetryOnBeforeAgentTurnAndStatus(t *testing.T) {
	h := newRouterTestHarness(t, map[string]any{
		"provider": "mock",
		"model":    "mock-base",
		"providers": map[string]any{
			"mock": map[string]any{
				"url": "https://mock.invalid/v1",
				"key": "",
			},
		},
		"router": map[string]any{
			"mode":      "auto",
			"autoReset": true,
			"tiers": map[string]any{
				"mock": map[string]any{
					"fast": map[string]any{"model": "mock-fast"},
					"deep": map[string]any{"model": "mock-deep"},
				},
			},
			"rules": []map[string]any{
				{"tier": "nonexistent", "match": `^ghost:`, "reason": "unbekanntes Tier"},
				{"tier": "fast", "match": `(?i)quick`, "reason": "schnell"},
				{"tier": "deep", "match": `(?i)deep`, "reason": "tief"},
			},
		},
	})

	invokeTurn := func(prompt string) string {
		var model string
		_, err := h.hooks.Invoke("agent.turn", func(_ *core.Call) (any, error) {
			cur, _ := h.modelExt.Current(context.Background())
			model = cur.Model
			return nil, nil
		}, prompt)
		if err != nil {
			t.Fatalf("agent.turn(%q): %v", prompt, err)
		}
		return model
	}

	assertCounts := func(wantMatched, wantUnmatched, wantMulti uint64) {
		t.Helper()
		got := h.routerExt.TelemetrySnapshot()
		if got.Matched != wantMatched || got.Unmatched != wantUnmatched || got.MultiMatch != wantMulti {
			t.Fatalf("TelemetrySnapshot() = %+v, want matched=%d unmatched=%d multi_match=%d",
				got, wantMatched, wantUnmatched, wantMulti)
		}
	}

	// 1. Unmatched prompt in auto mode.
	if m := invokeTurn("normal question"); m != "mock-base" {
		t.Fatalf("expected mock-base for unmatched prompt, got %q", m)
	}
	assertCounts(0, 1, 0)

	// 2. Single match in auto mode selects matching tier.
	if m := invokeTurn("please do a deep analysis"); m != "mock-deep" {
		t.Fatalf("expected mock-deep for single match, got %q", m)
	}
	assertCounts(1, 1, 0)

	// 3. Multi-match in auto mode selects first matching rule ("fast").
	// autoReset=true does not clear telemetry counters.
	if m := invokeTurn("quick and deep check"); m != "mock-fast" {
		t.Fatalf("expected mock-fast for first matching rule, got %q", m)
	}
	assertCounts(2, 1, 1)

	// 4. First matching rule references unknown tier ("nonexistent"):
	// telemetry counts all matches (ghost + quick = 2), productive selection falls back to "fast".
	if m := invokeTurn("ghost: quick fallback"); m != "mock-fast" {
		t.Fatalf("expected fallback to mock-fast when first matching tier is missing, got %q", m)
	}
	assertCounts(3, 1, 2)

	// 5. ModeHint records telemetry without switching model.
	if code, err := h.cmds.Run(context.Background(), "/router hint"); err != nil || code != 0 {
		t.Fatalf("/router hint failed (%d, %v)", code, err)
	}
	if m := invokeTurn("hint unmatched"); m != "mock-base" {
		t.Fatalf("expected mock-base in hint mode, got %q", m)
	}
	assertCounts(3, 2, 2)
	if m := invokeTurn("hint quick and deep"); m != "mock-base" {
		t.Fatalf("expected mock-base in hint mode, got %q", m)
	}
	assertCounts(4, 2, 3)

	// 6. Non-recording paths: empty prompt, /continue, manual override, mode=off, inactive plugin.
	if code, err := h.cmds.Run(context.Background(), "/router auto"); err != nil || code != 0 {
		t.Fatalf("/router auto failed (%d, %v)", code, err)
	}
	_ = invokeTurn("   ")
	assertCounts(4, 2, 3)

	// /continue via agent.work wrapper must not record telemetry.
	_, _ = h.hooks.Invoke("agent.work", func(_ *core.Call) (any, error) {
		_ = invokeTurn("quick continue")
		return nil, nil
	}, "continue")
	assertCounts(4, 2, 3)

	// Manual override (/router set) pauses rule routing and telemetry.
	if code, err := h.cmds.Run(context.Background(), "/router set deep"); err != nil || code != 0 {
		t.Fatalf("/router set deep failed (%d, %v)", code, err)
	}
	_ = invokeTurn("quick while manual")
	assertCounts(4, 2, 3)

	// ModeOff must not record telemetry.
	if code, err := h.cmds.Run(context.Background(), "/router off"); err != nil || code != 0 {
		t.Fatalf("/router off failed (%d, %v)", code, err)
	}
	_ = invokeTurn("quick while off")
	assertCounts(4, 2, 3)

	// Inactive plugin must not record telemetry even in auto mode.
	if code, err := h.cmds.Run(context.Background(), "/router auto"); err != nil || code != 0 {
		t.Fatalf("/router auto failed (%d, %v)", code, err)
	}
	if code, err := h.cmds.Run(context.Background(), "/plugins off s0lite/router"); err != nil || code != 0 {
		t.Fatalf("/plugins off failed (%d, %v)", code, err)
	}
	_ = invokeTurn("quick while unloaded")
	assertCounts(4, 2, 3)

	if code, err := h.cmds.Run(context.Background(), "/plugins on s0lite/router"); err != nil || code != 0 {
		t.Fatalf("/plugins on failed (%d, %v)", code, err)
	}

	// /router status outputs compact Telemetry line.
	h.stdout.Reset()
	if code, err := h.cmds.Run(context.Background(), "/router status"); err != nil || code != 0 {
		t.Fatalf("/router status failed (%d, %v)", code, err)
	}
	wantStatus := "Telemetry: matched=4 · unmatched=2 · multi_match=3"
	if !strings.Contains(h.stdout.String(), wantStatus) {
		t.Fatalf("/router status missing %q in:\n%s", wantStatus, h.stdout.String())
	}
}

func TestRouterTelemetryNoTiersConfiguredSkipsRecording(t *testing.T) {
	h := newRouterTestHarness(t, map[string]any{
		"provider": "prov-b",
		"model":    "b-base",
		"providers": map[string]any{
			"prov-a": map[string]any{"url": "https://a.invalid/v1", "key": ""},
			"prov-b": map[string]any{"url": "https://b.invalid/v1", "key": ""},
		},
		"router": map[string]any{
			"mode": "auto",
			"tiers": map[string]any{
				"prov-a": map[string]any{
					"fast": map[string]any{"model": "a-fast"},
				},
			},
			"rules": []map[string]any{
				{"tier": "fast", "match": `(?i)quick`},
			},
		},
	})

	_, err := h.hooks.Invoke("agent.turn", func(_ *core.Call) (any, error) {
		return nil, nil
	}, "quick")
	if err != nil {
		t.Fatalf("agent.turn: %v", err)
	}
	got := h.routerExt.TelemetrySnapshot()
	if got != (TelemetrySnapshot{}) {
		t.Fatalf("expected zero telemetry without configured tiers for active provider, got %+v", got)
	}
}

func TestRouterTelemetryZeroPII(t *testing.T) {
	// Struct invariant: no string, byte-slice, map, or pointer fields in telemetry types.
	for _, typ := range []reflect.Type{
		reflect.TypeOf(RoutingTelemetry{}),
		reflect.TypeOf(TelemetrySnapshot{}),
	} {
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			switch f.Type.Kind() {
			case reflect.String, reflect.Slice, reflect.Map, reflect.Ptr, reflect.Interface:
				t.Fatalf("telemetry type %s contains disallowed field %s (%s) — potential PII storage", typ.Name(), f.Name, f.Type)
			}
		}
	}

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
					"deep": map[string]any{"model": "mock-deep"},
				},
			},
			"rules": []map[string]any{
				{"tier": "fast", "match": `(?i)alpha`, "reason": "fast-rule"},
				{"tier": "deep", "match": `(?i)beta`, "reason": "deep-rule"},
			},
		},
	})

	canary := "PII_CANARY_alice.mueller@example.com_TOKEN_987654"
	prompts := []string{
		"unmatched " + canary,
		"alpha " + canary,
		"alpha beta " + canary,
	}
	for _, p := range prompts {
		if _, err := h.hooks.Invoke("agent.turn", func(_ *core.Call) (any, error) { return nil, nil }, p); err != nil {
			t.Fatalf("agent.turn: %v", err)
		}
	}

	h.stdout.Reset()
	h.stderr.Reset()
	if code, err := h.cmds.Run(context.Background(), "/router status"); err != nil || code != 0 {
		t.Fatalf("/router status failed (%d, %v)", code, err)
	}
	out := h.stdout.String()
	errOut := h.stderr.String()
	snap := h.routerExt.TelemetrySnapshot()
	if strings.Contains(out, canary) || strings.Contains(errOut, canary) || strings.Contains(fmt.Sprintf("%+v", snap), canary) {
		t.Fatalf("PII canary leaked into telemetry or status output: stdout=%q stderr=%q snap=%+v", out, errOut, snap)
	}
	if snap != (TelemetrySnapshot{Matched: 2, Unmatched: 1, MultiMatch: 1}) {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
}

func TestRouterTelemetryConcurrentRace(t *testing.T) {
	h := newRouterTestHarness(t, map[string]any{
		"provider": "mock",
		"model":    "mock-base",
		"providers": map[string]any{
			"mock": map[string]any{"url": "https://mock.invalid/v1", "key": ""},
		},
		"router": map[string]any{
			"mode":      "auto",
			"autoReset": false,
			"tiers": map[string]any{
				"mock": map[string]any{
					"fast": map[string]any{"model": "mock-fast"},
					"deep": map[string]any{"model": "mock-deep"},
				},
			},
			"rules": []map[string]any{
				{"tier": "fast", "match": `^one`},
				{"tier": "deep", "match": `both$`},
			},
		},
	})

	// Use a thread-safe UI writer so concurrent /router status calls do not race on bytes.Buffer.
	var safeOut, safeErr syncBuffer
	safeUI := core.NewUI(strings.NewReader(""), &safeOut, &safeErr, func() bool { return false })
	safeUI.IsStdinTTY = func() bool { return false }
	h.routerExt.UI = safeUI

	const workers = 12
	const itersPerWorker = 30 // divisible by 3: 10 unmatched, 10 single, 10 multi per worker

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < itersPerWorker; i++ {
				var prompt string
				switch i % 3 {
				case 0:
					prompt = fmt.Sprintf("none-%d-%d", id, i)
				case 1:
					prompt = fmt.Sprintf("one-%d-%d", id, i)
				case 2:
					prompt = fmt.Sprintf("one-%d-%d-both", id, i)
				}
				if _, err := h.hooks.Invoke("agent.turn", func(_ *core.Call) (any, error) { return nil, nil }, prompt); err != nil {
					t.Errorf("agent.turn error: %v", err)
				}
				snap := h.routerExt.TelemetrySnapshot()
				if snap.MultiMatch > snap.Matched {
					t.Errorf("inconsistent snapshot: multi_match (%d) > matched (%d)", snap.MultiMatch, snap.Matched)
				}
				if i%5 == 0 {
					if code, err := h.cmds.Run(context.Background(), "/router status"); err != nil || code != 0 {
						t.Errorf("/router status error: %d %v", code, err)
					}
				}
			}
		}(w)
	}
	wg.Wait()

	wantPerCase := uint64(workers * (itersPerWorker / 3))
	want := TelemetrySnapshot{
		Matched:    2 * wantPerCase,
		Unmatched:  wantPerCase,
		MultiMatch: wantPerCase,
	}
	got := h.routerExt.TelemetrySnapshot()
	if got != want {
		t.Fatalf("final concurrent snapshot = %+v, want %+v", got, want)
	}
}
