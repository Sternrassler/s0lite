package extensions_test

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
	"github.com/Sternrassler/s0lite/internal/extensions/compact"
	"github.com/Sternrassler/s0lite/internal/extensions/session"
	"github.com/Sternrassler/s0lite/internal/extensions/tui"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/terminal"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func TestStatuslineAllSevenStandardItemsInOrder(t *testing.T) {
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
	if err := os.MkdirAll(workDir, 0o755); err != nil {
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
		"model":    "openrouter/anthropic/claude-sonnet-4-5",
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
	modelExt := extensions.NewModelExtension(cfg, hooks, client, ui)
	ctxExt := extensions.NewContextExtension(cfg, hooks)
	skillsExt := extensions.NewSkillsExtension(cfg, hooks, plugins)
	compactExt := compact.NewCompactExtension(cfg, hooks, store, client, nil, ui, ctxExt, skillsExt)
	waitExt := session.NewWaitExtension(hooks, kernel, nil, ui)
	waitExt.Unit = time.Minute
	defer waitExt.Stop()
	bgExt := session.NewBackgroundExtension(mgr, hooks, kernel, ui)
	cacheExt := compact.NewCacheExtension(cfg, hooks)
	titleExt := session.NewTitleExtension(store, ui)
	statuslineExt := extensions.NewStatuslineExtension(cfg, hooks, ui)

	// Über PluginRegistry registrieren (lädt alphabetisch: background vor wait!).
	for _, p := range []core.Plugin{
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

	// Wait-Timer aktivieren.
	if code, err := cmds.Run(context.Background(), "/wait 5"); err != nil || code != 0 {
		t.Fatalf("/wait 5 Fehler (%d, %v)", code, err)
	}
	// Cache ab 2. Request mit Daten füllen.
	cacheExt.Record(llm.Usage{PromptTokens: 100, CachedTokens: 0})
	cacheExt.Record(llm.Usage{PromptTokens: 100, CachedTokens: 50})
	// Titel setzen.
	if code, err := cmds.Run(context.Background(), "/title Sprint 8"); err != nil || code != 0 {
		t.Fatalf("/title Fehler (%d, %v)", code, err)
	}

	items := statuslineExt.Items()
	wantTitles := []string{"cwd", "model", "context", "wait", "terminals", "cache", "title"}
	if len(items) != len(wantTitles) {
		t.Fatalf("len(items) = %d, erwartet %d: %#v", len(items), len(wantTitles), items)
	}
	for i, want := range wantTitles {
		if items[i].Title != want {
			t.Fatalf("items[%d].Title = %q, erwartet %q (alle: %#v)", i, items[i].Title, want, items)
		}
	}

	if items[0].Text != "~/repo" || items[0].Off {
		t.Fatalf("cwd item = %#v, erwartet Text ~/repo, Off=false", items[0])
	}
	if items[1].Text != "✻ claude-sonnet-4-5" || items[1].Off {
		t.Fatalf("model item = %#v, erwartet Text '✻ claude-sonnet-4-5', Off=false", items[1])
	}
	if !strings.HasPrefix(items[2].Text, "⊞ ") || items[2].Off {
		t.Fatalf("context item = %#v, erwartet Prefix '⊞ ', Off=false", items[2])
	}
	if items[3].Text != "⏳ 5m" || items[3].Off {
		t.Fatalf("wait item = %#v, erwartet Text '⏳ 5m', Off=false", items[3])
	}
	if items[5].Text != "↺ 50%" || !items[5].Off {
		t.Fatalf("cache item = %#v, erwartet Text '↺ 50%%', Off=true", items[5])
	}
	if items[6].Text != "T Sprint 8" || items[6].Off {
		t.Fatalf("title item = %#v, erwartet Text 'T Sprint 8', Off=false", items[6])
	}

	// Abwärtskompatibilität: bestehende statusline-Hooks liefern weiter Werte.
	if compactExt.StatusItem() == "" {
		t.Fatalf("compactExt.StatusItem() unerwartet leer")
	}
}

func TestStatuslinePackNoBreakAndHighlightFirstChar(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")

	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return true })
	hooks := core.NewHookRegistry()
	s := extensions.NewStatuslineExtension(nil, hooks, ui)

	// Items: width 24 -> "~/work  ✻ sonnet-4-5" = 6 + 2 + 12 = 20 <= 24;
	// + "  ⊞ 12k" = 20 + 2 + 5 = 27 > 24 -> Umbruch vor "⊞ 12k";
	// + "  T Demo" = 5 + 2 + 6 = 13 <= 24.
	lines := s.Pack([]string{"~/work", "✻ sonnet-4-5", "⊞ 12k", "T Demo"}, 24)
	if len(lines) != 2 {
		t.Fatalf("Pack Zeilenanzahl = %d, erwartet 2: %#v", len(lines), lines)
	}

	wantFirst := "\x1b[" + core.ColorSGR("highlight") + "m~\x1b[0m/work  \x1b[" + core.ColorSGR("highlight") + "m✻\x1b[0m sonnet-4-5"
	if lines[0] != wantFirst {
		t.Fatalf("Zeile 0 = %q, erwartet %q", lines[0], wantFirst)
	}
	wantSecond := "\x1b[" + core.ColorSGR("highlight") + "m⊞\x1b[0m 12k  \x1b[" + core.ColorSGR("highlight") + "mT\x1b[0m Demo"
	if lines[1] != wantSecond {
		t.Fatalf("Zeile 1 = %q, erwartet %q", lines[1], wantSecond)
	}

	// Überlanges Einzel-extensions.Item wird niemals innerhalb des Items umgebrochen.
	longLines := s.Pack([]string{"~/sehr/langer/pfad/ohne/umbruch", "T kurz"}, 15)
	if len(longLines) != 2 {
		t.Fatalf("Überlanges extensions.Item wurde umgebrochen oder falsch gepackt: %#v", longLines)
	}
	if !strings.Contains(longLines[0], "/sehr/langer/pfad/ohne/umbruch") {
		t.Fatalf("Einzel-extensions.Item-Inhalt nicht vollständig: %q", longLines[0])
	}
}

func TestStatuslineCommandWithArgsAndPersistence(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Setenv("NO_COLOR", "1")

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	cfg, err := core.NewConfigWithHooks(base, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })

	hooks.After("statusline.items", -5, func(c *core.Call) error {
		core.AppendStatusItem(c, extensions.Item{Title: "cwd", Text: "~/proj"})
		return nil
	})
	hooks.After("statusline.items", -4, func(c *core.Call) error {
		core.AppendStatusItem(c, extensions.Item{Title: "model", Text: "✻ m1"})
		return nil
	})
	hooks.After("statusline.items", -1, func(c *core.Call) error {
		core.AppendStatusItem(c, extensions.Item{Title: "cache", Text: "↺ 40%", Off: true})
		return nil
	})

	s := extensions.NewStatuslineExtension(cfg, hooks, ui)
	testutil.InitPlugin(s.Plugin(), hooks, cmds)

	if code, err := cmds.Run(context.Background(), "/statusline cache model"); err != nil || code != 0 {
		t.Fatalf("/statusline Fehler (%d, %v)", code, err)
	}

	rawOrder, ok := cfg.Get("status.order")
	if !ok {
		t.Fatalf("status.order nicht gespeichert")
	}
	if gotOrder := testStringSlice(rawOrder); !slices.Equal(gotOrder, []string{"cache", "model"}) {
		t.Fatalf("status.order = %#v, erwartet [cache model]", gotOrder)
	}
	rawOff, ok := cfg.Get("status.off")
	if !ok {
		t.Fatalf("status.off nicht gespeichert")
	}
	if gotOff := testStringSlice(rawOff); !slices.Equal(gotOff, []string{"cwd"}) {
		t.Fatalf("status.off = %#v, erwartet [cwd]", gotOff)
	}

	// Nach Reload aus config.json müssen Reihenfolge und Off-Status erhalten bleiben.
	cfgReloaded, err := core.NewConfigWithHooks(base, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	sReloaded := extensions.NewStatuslineExtension(cfgReloaded, hooks, ui)
	lines := sReloaded.Lines(80)
	if len(lines) != 1 || lines[0] != "↺ 40%  ✻ m1" {
		t.Fatalf("Lines nach Reload = %#v, erwartet ['↺ 40%%  ✻ m1']", lines)
	}
}

func TestStatuslineInteractiveDialogLeftRightEnterAndLivePreview(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Setenv("NO_COLOR", "1")

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	cfg, err := core.NewConfigWithHooks(base, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return true })
	store := chat.NewStore(cfg, hooks, cmds, ui)
	inp := tui.NewInputExtension(cfg, hooks, cmds, nil, store, ui)

	hooks.After("statusline.items", -5, func(c *core.Call) error {
		core.AppendStatusItem(c, extensions.Item{Title: "cwd", Text: "~/proj"})
		return nil
	})
	hooks.After("statusline.items", -4, func(c *core.Call) error {
		core.AppendStatusItem(c, extensions.Item{Title: "model", Text: "✻ m1"})
		return nil
	})
	hooks.After("statusline.items", -1, func(c *core.Call) error {
		core.AppendStatusItem(c, extensions.Item{Title: "cache", Text: "↺ 75%", Off: true})
		return nil
	})

	s := extensions.NewStatuslineExtension(cfg, hooks, ui)
	testutil.InitPlugin(s.Plugin(), hooks, cmds)

	hooks.Before("input.asking", 0, func(c *core.Call) error {
		c.SetResult(true)
		return nil
	})

	var previewBeforeMove []string
	var previewAfterEnable []string
	var previewAfterReorder []string
	var renderedLines []string

	hooks.Before("input.run", 0, func(c *core.Call) error {
		box := c.Args[0].(*tui.Box)
		ctx := context.Background()

		// Initiale Live-Vorschau über dem Dialog: nur cwd und model aktiv.
		previewBeforeMove = inp.Above(box)
		renderedLines = inp.RenderAllLines(box, 80, 24)

		// Auswahl auf "cache" (nach unten über cwd -> model -> cache).
		_, _, _ = inp.ProcessKey(ctx, box, tui.KeyEvent{Name: "down"}, 80)
		_, _, _ = inp.ProcessKey(ctx, box, tui.KeyEvent{Name: "down"}, 80)
		// Left schiebt "cache" über die Trennlinie in aktive Items.
		_, _, _ = inp.ProcessKey(ctx, box, tui.KeyEvent{Name: "left"}, 80)
		previewAfterEnable = inp.Above(box)

		// Noch zweimal Left schiebt "cache" an den Anfang vor model und cwd.
		_, _, _ = inp.ProcessKey(ctx, box, tui.KeyEvent{Name: "left"}, 80)
		_, _, _ = inp.ProcessKey(ctx, box, tui.KeyEvent{Name: "left"}, 80)
		previewAfterReorder = inp.Above(box)

		// Right schiebt "cache" wieder eine Position nach rechts (nach cwd).
		_, _, _ = inp.ProcessKey(ctx, box, tui.KeyEvent{Name: "right"}, 80)

		done, _, kerr := inp.ProcessKey(ctx, box, tui.KeyEvent{Name: "enter"}, 80)
		if !done || kerr != nil {
			t.Fatalf("Enter im Dialog = (%v, %v), erwartet done=true, nil", done, kerr)
		}
		c.SetResult("ok")
		return nil
	})

	if code, err := cmds.Run(context.Background(), "/statusline"); err != nil || code != 0 {
		t.Fatalf("/statusline Dialog Fehler (%d, %v)", code, err)
	}

	if len(previewBeforeMove) != 1 || previewBeforeMove[0] != "~/proj  ✻ m1" {
		t.Fatalf("Initiale Live-Vorschau = %#v", previewBeforeMove)
	}
	// Live-Vorschau steht über der Dialog-tui.Box in RenderAllLines.
	if len(renderedLines) == 0 || !strings.Contains(renderedLines[0], "~/proj  ✻ m1") {
		t.Fatalf("Live-Vorschau nicht über Dialog gerendert: %#v", renderedLines)
	}
	if len(previewAfterEnable) != 1 || previewAfterEnable[0] != "~/proj  ✻ m1  ↺ 75%" {
		t.Fatalf("Live-Vorschau nach Aktivierung = %#v", previewAfterEnable)
	}
	if len(previewAfterReorder) != 1 || previewAfterReorder[0] != "↺ 75%  ~/proj  ✻ m1" {
		t.Fatalf("Live-Vorschau nach Linksverschiebung = %#v", previewAfterReorder)
	}

	rawOrder, _ := cfg.Get("status.order")
	if got := testStringSlice(rawOrder); !slices.Equal(got, []string{"cwd", "cache", "model"}) {
		t.Fatalf("Gespeicherte status.order = %#v, erwartet [cwd cache model]", got)
	}
	rawOff, ok := cfg.Get("status.off")
	if !ok {
		t.Fatalf("status.off nach Speichern erwartet")
	}
	if gotOff := testStringSlice(rawOff); len(gotOff) != 0 {
		t.Fatalf("Gespeicherte status.off = %#v, erwartet leer", gotOff)
	}
}

func TestStatuslineModelItemWithReasoningEffort(t *testing.T) {
	cases := []struct {
		name   string
		body   map[string]any
		expect string
	}{
		{name: "high", body: map[string]any{"reasoning_effort": "high"}, expect: "✻ gpt-5-high"},
		{name: "default", body: map[string]any{"reasoning_effort": "default"}, expect: "✻ gpt-5"},
		{name: "empty", body: map[string]any{}, expect: "✻ gpt-5"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := core.DefaultConfig()
			if err != nil {
				t.Fatalf("DefaultConfig: %v", err)
			}
			if err := cfg.Save(map[string]any{
				"provider": "openai",
				"model":    "gpt-5",
				"providers": map[string]any{
					"openai": map[string]any{
						"models": map[string]any{
							"gpt-5": map[string]any{
								"body": tc.body,
							},
						},
					},
				},
			}, false); err != nil {
				t.Fatalf("cfg.Save: %v", err)
			}
			hooks := core.NewHookRegistry()
			ui := core.NewUI(nil, &bytes.Buffer{}, &bytes.Buffer{}, func() bool { return false })
			testutil.InitPlugin((extensions.NewModelExtension(cfg, hooks, nil, ui)).Plugin(), hooks, nil)
			sl := extensions.NewStatuslineExtension(cfg, hooks, ui)

			items := sl.Items()
			if len(items) != 1 {
				t.Fatalf("erwartete 1 extensions.Item, bekam %#v", items)
			}
			if items[0].Text != tc.expect {
				t.Fatalf("model item = %q, erwartet %q", items[0].Text, tc.expect)
			}
		})
	}
}

func testStringSlice(v any) []string {
	switch x := v.(type) {
	case []string:
		return append([]string(nil), x...)
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if str, ok := item.(string); ok {
				if t := strings.TrimSpace(str); t != "" {
					out = append(out, t)
				}
			}
		}
		return out
	default:
		return nil
	}
}
