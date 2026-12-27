package router

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/Sternrassler/s0lite/internal/core"
)

func TestValidateRuleReachability(t *testing.T) {
	tests := []struct {
		name     string
		rules    []RuleSpec
		wantLen  int
		contains []string
	}{
		{
			name:    "empty and single rule produce no warnings",
			rules:   []RuleSpec{{Tier: "fast", Match: ""}},
			wantLen: 0,
		},
		{
			name: "catch-all with open maxLen shadows subsequent rules",
			rules: []RuleSpec{
				{Tier: "fast", Match: "", MinLen: 0, MaxLen: 0},
				{Tier: "deep", Match: `(?i)architektur`, MinLen: 10, MaxLen: 200},
				{Tier: "worker", Match: "", MinLen: 5, MaxLen: 0},
			},
			wantLen:  2,
			contains: []string{"router.rules[1]", "router.rules[2]", "router.rules[0]", "Catch-all"},
		},
		{
			name: "identical regex with enclosing length interval shadows later rule",
			rules: []RuleSpec{
				{Tier: "fast", Match: `^fix:`, MinLen: 5, MaxLen: 100},
				{Tier: "deep", Match: `^fix:`, MinLen: 10, MaxLen: 50},
			},
			wantLen:  1,
			contains: []string{"router.rules[1]", "router.rules[0]", `identisches match="^fix:"`},
		},
		{
			name: "identical regex with infinite maxLen shadows bounded later rule",
			rules: []RuleSpec{
				{Tier: "fast", Match: `(?i)refactor`, MinLen: 10, MaxLen: 0},
				{Tier: "deep", Match: `(?i)refactor`, MinLen: 10, MaxLen: 80},
			},
			wantLen:  1,
			contains: []string{"router.rules[1]", "router.rules[0]"},
		},
		{
			name: "partial length overlap produces no warning",
			rules: []RuleSpec{
				{Tier: "fast", Match: "", MinLen: 0, MaxLen: 100},
				{Tier: "deep", Match: `(?i)plan`, MinLen: 50, MaxLen: 150},
				{Tier: "worker", Match: `(?i)plan`, MinLen: 10, MaxLen: 0},
			},
			wantLen: 0,
		},
		{
			name: "later broader rule after narrower rule produces no warning",
			rules: []RuleSpec{
				{Tier: "fast", Match: `(?i)ping`, MinLen: 1, MaxLen: 20},
				{Tier: "deep", Match: "", MinLen: 0, MaxLen: 0},
			},
			wantLen: 0,
		},
		{
			name: "different non-empty regexes produce no warning",
			rules: []RuleSpec{
				{Tier: "fast", Match: `^fix:`, MinLen: 0, MaxLen: 0},
				{Tier: "deep", Match: `^feat:`, MinLen: 10, MaxLen: 50},
			},
			wantLen: 0,
		},
		{
			name: "invalid rules are skipped both as shadow source and shadow target",
			rules: []RuleSpec{
				{Tier: "broken", Match: "", MinLen: 0, MaxLen: 0, invalid: true},
				{Tier: "fast", Match: `^ok$`, MinLen: 1, MaxLen: 10},
				{Tier: "broken2", Match: `^ok$`, MinLen: 2, MaxLen: 5, invalid: true},
			},
			wantLen: 0,
		},
		{
			name: "valid rule still shadows valid rule when invalid rule sits between them",
			rules: []RuleSpec{
				{Tier: "fast", Match: "", MinLen: 0, MaxLen: 0},
				{Tier: "broken", Match: "[", invalid: true},
				{Tier: "deep", Match: `^test$`, MinLen: 4, MaxLen: 20},
			},
			wantLen:  1,
			contains: []string{"router.rules[2]", "router.rules[0]"},
		},
		{
			name: "preserved config indices are used when srcIdx is set",
			rules: []RuleSpec{
				{Tier: "fast", Match: "", MinLen: 0, MaxLen: 0, srcIdx: 1, hasSrcIdx: true},
				{Tier: "deep", Match: `^test$`, MinLen: 4, MaxLen: 20, srcIdx: 3, hasSrcIdx: true},
			},
			wantLen:  1,
			contains: []string{"router.rules[3]", "router.rules[1]"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ValidateRuleReachability(tc.rules)
			if len(got) != tc.wantLen {
				t.Fatalf("erwartete %d Warnung(en), bekam %d: %#v", tc.wantLen, len(got), got)
			}
			joined := strings.Join(got, "\n")
			for _, sub := range tc.contains {
				if !strings.Contains(joined, sub) {
					t.Fatalf("Warnung %q fehlt erwarteten Teilstring %q", joined, sub)
				}
			}
			// Determinismus: wiederholter Aufruf liefert identisches Ergebnis.
			got2 := ValidateRuleReachability(tc.rules)
			if !slices.Equal(got, got2) {
				t.Fatalf("ValidateRuleReachability nicht deterministisch: %#v != %#v", got, got2)
			}
		})
	}
}

func TestValidateRuleConfigAndRouterStatusIntegration(t *testing.T) {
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
				{"tier": "fast", "match": "", "minLen": 0, "maxLen": 0, "reason": "immer-fast"},
				{"tier": "deep", "match": `(?i)architektur`, "minLen": 5, "maxLen": 100, "reason": "Architektur"},
			},
		},
	})

	rc := h.routerExt.LoadConfig()
	if len(rc.Errors) != 1 || !strings.Contains(rc.Errors[0], "ungültige Regex") {
		t.Fatalf("Errors unerwartet (sollten von Warnings getrennt bleiben): %#v", rc.Errors)
	}
	if len(rc.Warnings) != 1 || !strings.Contains(rc.Warnings[0], "router.rules[2]") || !strings.Contains(rc.Warnings[0], "router.rules[1]") {
		t.Fatalf("erwartete deterministische Shadowing-Warnung für rules[2] durch rules[1], bekam %#v", rc.Warnings)
	}

	// Validierung (Errors) darf Warnings nicht enthalten.
	if errs := h.routerExt.LoadConfig().Errors; !slices.Equal(errs, rc.Errors) {
		t.Fatalf("Validate() sollte unverändert Errors zurückgeben: got %#v, want %#v", errs, rc.Errors)
	}

	// Valide Regeln bleiben trotz Shadowing-Warnung normal aktiv (rules[1] greift).
	turnCallbackCalled := false
	res, err := h.hooks.Invoke("agent.turn", func(_ *core.Call) (any, error) {
		turnCallbackCalled = true
		cur, curErr := h.modelExt.Current(context.Background())
		if curErr != nil {
			t.Fatalf("modelExt.Current Fehler: %v", curErr)
		}
		if cur.Model != "mock-fast" {
			t.Fatalf("valide Regel hätte mock-fast aktivieren müssen, bekam %q", cur.Model)
		}
		return "ok", nil
	}, "Bitte Architektur detailliert analysieren")
	if err != nil {
		t.Fatalf("agent.turn Invoke Fehler: %v", err)
	}
	if res != "ok" {
		t.Fatalf("agent.turn Invoke Rückgabewert unerwartet: got %#v, want %q", res, "ok")
	}
	if !turnCallbackCalled {
		t.Fatal("agent.turn Callback wurde nicht ausgeführt")
	}

	// /router status gibt Warnungen in eigenem Block aus, getrennt von Errors.
	h.stdout.Reset()
	if code, err := h.cmds.Run(context.Background(), "/router status"); err != nil || code != 0 {
		t.Fatalf("/router status Fehler (%d, %v)", code, err)
	}
	out := h.stdout.String()
	if !strings.Contains(out, "Warnung: router.rules[0].match: ungültige Regex") {
		t.Fatalf("/router status fehlt Error-Zeile: %q", out)
	}
	if !strings.Contains(out, "Hinweis: Regel-Warnungen (valide Regeln bleiben aktiv):\n  - router.rules[2]") {
		t.Fatalf("/router status fehlt eigener Warnblock: %q", out)
	}
}

func TestValidateRuleConfigPreservesIndicesWithNonObjectEntries(t *testing.T) {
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
			"rules": []any{
				"kein-objekt",
				map[string]any{"tier": "fast", "match": "", "minLen": 0, "maxLen": 0},
				map[string]any{"tier": "deep", "match": `(?i)architektur`, "minLen": 5, "maxLen": 100},
			},
		},
	})

	rc := h.routerExt.LoadConfig()
	if len(rc.Errors) != 1 || !strings.Contains(rc.Errors[0], "router.rules[0]: Objekt erwartet") {
		t.Fatalf("Errors unerwartet: %#v", rc.Errors)
	}
	if len(rc.Warnings) != 1 || !strings.Contains(rc.Warnings[0], "router.rules[2]") || !strings.Contains(rc.Warnings[0], "router.rules[1]") {
		t.Fatalf("Shadowing-Warnung muss Original-Konfigurationsindizes rules[2] und rules[1] nennen, bekam %#v", rc.Warnings)
	}

	h.stdout.Reset()
	if code, err := h.cmds.Run(context.Background(), "/router status"); err != nil || code != 0 {
		t.Fatalf("/router status Fehler (%d, %v)", code, err)
	}
	out := h.stdout.String()
	if !strings.Contains(out, "Warnung: router.rules[0]: Objekt erwartet") {
		t.Fatalf("/router status fehlt Error für rules[0]: %q", out)
	}
	if !strings.Contains(out, "Hinweis: Regel-Warnungen (valide Regeln bleiben aktiv):\n  - router.rules[2]") || !strings.Contains(out, "von router.rules[1]") {
		t.Fatalf("/router status zeigt inkonsistente Indizes: %q", out)
	}
}

func TestValidateRuleStatusSanitizationAndWarningColor(t *testing.T) {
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
				{"tier": "fast\x1b[31m\n", "match": "^foo\x1b]0;evil\x07$", "minLen": 0, "maxLen": 0},
				{"tier": "deep\x1b[32m\r", "match": "^foo\x1b]0;evil\x07$", "minLen": 5, "maxLen": 20},
			},
		},
	})

	h.stdout.Reset()
	if code, err := h.cmds.Run(context.Background(), "/router status"); err != nil || code != 0 {
		t.Fatalf("/router status Fehler (%d, %v)", code, err)
	}
	out := h.stdout.String()
	if strings.Contains(out, "\x1b") || strings.Contains(out, "\x07") {
		t.Fatalf("/router status enthält unbereinigte Steuerzeichen: %q", out)
	}
	if !strings.Contains(out, "Hinweis: Regel-Warnungen (valide Regeln bleiben aktiv):\n  - router.rules[1]") {
		t.Fatalf("/router status fehlt Warnblock: %q", out)
	}

	// Mit TTY und ohne NO_COLOR wird der Warnblock in Warnfarbe ausgegeben.
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	var ttyOut, ttyErr bytes.Buffer
	ttyUI := core.NewUI(strings.NewReader(""), &ttyOut, &ttyErr, func() bool { return true })
	ttyUI.IsStdinTTY = func() bool { return false }
	ttyUI.Hooks = h.hooks

	ext := NewExtension(h.cfg, h.hooks, h.kernel, h.ag, h.toolsReg, h.inputExt, ttyUI)
	if code, err := ext.runRouterStatus(); err != nil || code != 0 {
		t.Fatalf("runRouterStatus (TTY) Fehler (%d, %v)", code, err)
	}
	coloredOut := ttyOut.String()
	wantWarnHeader := ttyUI.Paint("Hinweis: Regel-Warnungen (valide Regeln bleiben aktiv):\n", "warning", false)
	if !strings.Contains(wantWarnHeader, "\x1b[33m") {
		t.Fatalf("erwartete aktive ANSI-Warnfarbe im Testsetup, bekam %q", wantWarnHeader)
	}
	if !strings.Contains(coloredOut, wantWarnHeader) {
		t.Fatalf("erwartete Warnfarbe am Warnblock (%q), bekam %q", wantWarnHeader, coloredOut)
	}
}
