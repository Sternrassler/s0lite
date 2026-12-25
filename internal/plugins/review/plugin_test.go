package review

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/tools"
)

type reviewPluginHarness struct {
	home       string
	userHome   string
	repoDir    string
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
	statusExt  *extensions.StatuslineExtension
	inputExt   *extensions.InputExtension
	pluginsExt *extensions.PluginsExtension
	reviewExt  *Extension
}

func newReviewPluginHarness(t *testing.T, initialCfg map[string]any, httpClient *http.Client) *reviewPluginHarness {
	t.Helper()

	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	userHome := filepath.Join(base, "user")
	if err := os.MkdirAll(userHome, 0o755); err != nil {
		t.Fatal(err)
	}
	repoDir := setupTempGitRepo(t)

	t.Setenv("HOME", userHome)
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")
	_ = os.Unsetenv(EnvReviewMode)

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
	llm.Presets.RegisterHooks(hooks)

	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	ui.IsStdinTTY = func() bool { return false }
	ui.Hooks = hooks

	cfg, err := core.NewConfigWithHooks(repoDir, "", hooks)
	if err != nil {
		t.Fatal(err)
	}

	store := chat.NewStore(cfg, hooks, cmds, ui)
	kernel := core.NewKernel(cfg, hooks, cmds, plugins, ui)
	client := llm.NewClient(cfg, hooks, httpClient)
	toolsReg := tools.NewRegistry(hooks)
	ag := agent.NewAgent(store, client, toolsReg, hooks, cmds, cfg)

	statusExt := extensions.NewStatuslineExtension(cfg, hooks, ui)
	inputExt := extensions.NewInputExtension(cfg, hooks, cmds, kernel, store, ui)
	pluginsExt := extensions.NewPluginsExtension(cfg, hooks, cmds, plugins, kernel, ag, ui, nil)
	reviewExt := NewExtension(cfg, hooks, kernel, store, ag, client, toolsReg, inputExt, ui)

	plugins.RegisterBundled(statusExt.Plugin())
	plugins.RegisterBundled(inputExt.Plugin())
	plugins.RegisterBundled(pluginsExt.Plugin())
	plugins.RegisterBundled(store.Plugin())
	plugins.RegisterBundled(ag.Plugin())
	plugins.RegisterBundled(reviewExt.Plugin())

	if err := kernel.Configure(nil); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		store.End()
	})

	return &reviewPluginHarness{
		home:       home,
		userHome:   userHome,
		repoDir:    repoDir,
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
		statusExt:  statusExt,
		inputExt:   inputExt,
		pluginsExt: pluginsExt,
		reviewExt:  reviewExt,
	}
}

func reviewToolNames(list []tools.Tool) []string {
	out := make([]string, 0, len(list))
	for _, t := range list {
		if isReviewToolName(t.Name) {
			out = append(out, t.Name)
		}
	}
	slices.Sort(out)
	return out
}

func findReviewStatusItem(items []extensions.Item) (extensions.Item, bool) {
	for _, it := range items {
		if it.Title == "review" {
			return it, true
		}
	}
	return extensions.Item{}, false
}

func findReviewSection(secs []agent.Section) (agent.Section, bool) {
	for _, s := range secs {
		if s.Name == "review" {
			return s, true
		}
	}
	return agent.Section{}, false
}

func TestPluginEntrypointAndDisableReenable(t *testing.T) {
	topPlugin := Plugin()
	if topPlugin.Name != PluginName || topPlugin.InitWith == nil {
		t.Fatalf("Plugin() unerwartet: %+v", topPlugin)
	}

	// Isolierte Prüfung des paketweiten Plugin()-Einstiegs inklusive Config-Fallback bei /plugins off/on.
	wantTools := []string{ToolReviewPlan, ToolReviewRun, ToolReviewScope, ToolReviewVerify}
	func() {
		origHooks := core.Hooks
		origTools := tools.DefaultRegistry
		core.Hooks = core.NewHookRegistry()
		tools.DefaultRegistry = tools.NewRegistry(core.Hooks)
		defer func() {
			core.Hooks = origHooks
			tools.DefaultRegistry = origTools
			core.SetDefaultConfig(nil)
		}()

		isoBase := t.TempDir()
		isoHome := filepath.Join(isoBase, "s0home")
		isoUserHome := filepath.Join(isoBase, "user")
		isoRepoDir := setupTempGitRepo(t)
		if err := os.MkdirAll(isoUserHome, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", isoUserHome)
		t.Setenv("S0LITE_HOME", isoHome)
		t.Setenv("NO_COLOR", "1")
		t.Setenv(EnvReviewMode, "")

		isoHooks := core.NewHookRegistry()
		isoCmds := core.NewCommandRegistry()
		isoPlugins := core.NewPluginRegistry()
		var isoOut, isoErr bytes.Buffer
		isoUI := core.NewUI(strings.NewReader(""), &isoOut, &isoErr, func() bool { return false })
		isoUI.IsStdinTTY = func() bool { return false }
		isoUI.Hooks = isoHooks

		isoCfg, err := core.NewConfigWithHooks(isoRepoDir, "", isoHooks)
		if err != nil {
			t.Fatal(err)
		}
		isoKernel := core.NewKernel(isoCfg, isoHooks, isoCmds, isoPlugins, isoUI)
		isoPluginsExt := extensions.NewPluginsExtension(isoCfg, isoHooks, isoCmds, isoPlugins, isoKernel, nil, isoUI, nil)
		isoPlugins.RegisterBundled(isoPluginsExt.Plugin())
		isoPlugins.RegisterBundled(Plugin())
		if err := isoKernel.Configure(nil); err != nil {
			t.Fatalf("isoKernel.Configure: %v", err)
		}
		if _, ok := isoCmds.Find("review"); !ok {
			t.Fatal("paketweites Plugin() hat /review nicht registriert")
		}
		if _, ok := tools.DefaultRegistry.Get(ToolReviewScope); !ok {
			t.Fatal("paketweites Plugin() hat review_scope nicht registriert")
		}

		// /plugins off s0lite/review über isolierte PluginRegistry greift über Config-Fallback.
		if code, err := isoCmds.Run(context.Background(), "/plugins off s0lite/review"); err != nil || code != 0 {
			t.Fatalf("iso /plugins off s0lite/review = (%d, %v)", code, err)
		}
		if _, ok := isoCmds.Find("review"); ok {
			t.Fatal("iso /review darf nach /plugins off nicht aktiv sein")
		}
		if res := tools.DefaultRegistry.Run(context.Background(), llm.ToolCall{
			ID:       "tc_iso_off",
			Type:     "function",
			Function: llm.ToolCallFunction{Name: ToolReviewScope, Arguments: `{}`},
		}); res.OK == nil || *res.OK {
			t.Fatalf("iso review_scope nach /plugins off muss OK=false liefern: %+v", res)
		}
		if got := reviewToolNames(tools.DefaultRegistry.List(context.Background())); len(got) != 0 {
			t.Fatalf("iso Tools nach /plugins off müssen leer sein, bekam %v", got)
		}
		if _, ok := tools.DefaultRegistry.Get(ToolReviewScope); ok {
			t.Fatal("iso review_scope sollte nach /plugins off aus tools.DefaultRegistry entfernt worden sein")
		}
		var isoSecs []agent.Section
		if _, err := isoHooks.InvokeContext(context.Background(), "agent.sections", nil, &isoSecs); err != nil {
			t.Fatalf("iso agent.sections nach off: %v", err)
		}
		if _, ok := findReviewSection(isoSecs); ok {
			t.Fatal("iso agent.sections darf nach /plugins off keine Section anhängen")
		}
		var isoItems []extensions.Item
		if _, err := isoHooks.InvokeContext(context.Background(), "statusline.items", nil, &isoItems); err != nil {
			t.Fatalf("iso statusline.items nach off: %v", err)
		}
		if _, ok := findReviewStatusItem(isoItems); ok {
			t.Fatal("iso statusline.items darf nach /plugins off kein review-Item anhängen")
		}

		// /plugins on s0lite/review reaktiviert Command, Tools und Hooks wieder.
		if code, err := isoCmds.Run(context.Background(), "/plugins on s0lite/review"); err != nil || code != 0 {
			t.Fatalf("iso /plugins on s0lite/review = (%d, %v)", code, err)
		}
		if _, ok := isoCmds.Find("review"); !ok {
			t.Fatal("iso /review muss nach /plugins on wieder aktiv sein")
		}
		if got := reviewToolNames(tools.DefaultRegistry.List(context.Background())); !slices.Equal(got, wantTools) {
			t.Fatalf("iso Tools nach /plugins on = %v, erwartet %v", got, wantTools)
		}
		for _, name := range wantTools {
			if _, ok := tools.DefaultRegistry.Get(name); !ok {
				t.Fatalf("iso Tool %s sollte nach /plugins on wieder in tools.DefaultRegistry registriert sein", name)
			}
		}
		isoSecs = nil
		if _, err := isoHooks.InvokeContext(context.Background(), "agent.sections", nil, &isoSecs); err != nil {
			t.Fatalf("iso agent.sections nach on: %v", err)
		}
		if _, ok := findReviewSection(isoSecs); !ok {
			t.Fatal("iso agent.sections muss nach /plugins on wieder Section \"review\" enthalten")
		}
		isoItems = nil
		if _, err := isoHooks.InvokeContext(context.Background(), "statusline.items", nil, &isoItems); err != nil {
			t.Fatalf("iso statusline.items nach on: %v", err)
		}
		if it, ok := findReviewStatusItem(isoItems); !ok || it.Text != "rev:assist" {
			t.Fatalf("iso statusline.items nach /plugins on unerwartet: ok=%t item=%+v", ok, it)
		}
	}()

	// Vollständige Prüfung über Extension.Plugin() inklusive /plugins off/on s0lite/review.
	h := newReviewPluginHarness(t, nil, nil)

	if _, ok := h.cmds.Find("review"); !ok {
		t.Fatal("/review sollte nach Plugin-Init registriert sein")
	}
	if got := reviewToolNames(h.toolsReg.List(context.Background())); !slices.Equal(got, wantTools) {
		t.Fatalf("Tools nach Init = %v, erwartet %v", got, wantTools)
	}
	if _, ok := findReviewSection(h.ag.Sections(context.Background())); !ok {
		t.Fatal("agent.sections sollte Section \"review\" enthalten")
	}
	if it, ok := findReviewStatusItem(h.statusExt.Items()); !ok || it.Text != "rev:assist" {
		t.Fatalf("statusline.items unerwartet: ok=%t item=%+v", ok, it)
	}

	// /plugins off s0lite/review deaktiviert Hooks, Command und Tools.
	if code, err := h.cmds.Run(context.Background(), "/plugins off s0lite/review"); err != nil || code != 0 {
		t.Fatalf("/plugins off s0lite/review = (%d, %v)", code, err)
	}
	if _, ok := h.cmds.Find("review"); ok {
		t.Fatal("/review darf bei deaktiviertem Plugin nicht aktiv sein")
	}
	if code, err := h.cmds.Run(context.Background(), "/review status"); !errors.Is(err, core.ErrCommandNotFound) || code == 0 {
		t.Fatalf("/review status bei deaktiviertem Plugin hätte ErrCommandNotFound liefern müssen: (%d, %v)", code, err)
	}
	if got := reviewToolNames(h.toolsReg.List(context.Background())); len(got) != 0 {
		t.Fatalf("Tools bei deaktiviertem Plugin müssen leer sein, bekam %v", got)
	}
	if _, ok := h.toolsReg.Get(ToolReviewScope); ok {
		t.Fatal("review_scope sollte aus tools.Registry entfernt worden sein")
	}
	if res := h.toolsReg.Run(context.Background(), llm.ToolCall{
		ID:       "tc_off",
		Type:     "function",
		Function: llm.ToolCallFunction{Name: ToolReviewScope, Arguments: `{}`},
	}); res.OK == nil || *res.OK {
		t.Fatalf("review_scope bei deaktiviertem Plugin muss fail-closed OK=false liefern: %+v", res)
	}
	if _, ok := findReviewSection(h.ag.Sections(context.Background())); ok {
		t.Fatal("agent.sections darf bei deaktiviertem Plugin keine Section anhängen")
	}
	if _, ok := findReviewStatusItem(h.statusExt.Items()); ok {
		t.Fatal("statusline.items darf bei deaktiviertem Plugin kein review-Item anhängen")
	}

	// /plugins on s0lite/review aktiviert alles wieder.
	if code, err := h.cmds.Run(context.Background(), "/plugins on s0lite/review"); err != nil || code != 0 {
		t.Fatalf("/plugins on s0lite/review = (%d, %v)", code, err)
	}
	if _, ok := h.cmds.Find("review"); !ok {
		t.Fatal("/review muss nach /plugins on wieder aktiv sein")
	}
	if got := reviewToolNames(h.toolsReg.List(context.Background())); !slices.Equal(got, wantTools) {
		t.Fatalf("Tools nach /plugins on = %v, erwartet %v", got, wantTools)
	}
	if _, ok := findReviewSection(h.ag.Sections(context.Background())); !ok {
		t.Fatal("agent.sections muss nach /plugins on wieder Section \"review\" enthalten")
	}
	if it, ok := findReviewStatusItem(h.statusExt.Items()); !ok || it.Text != "rev:assist" {
		t.Fatalf("statusline.items nach /plugins on unerwartet: ok=%t item=%+v", ok, it)
	}
}

func TestTopLevelPluginDisableReenable(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	userHome := filepath.Join(base, "user")
	repoDir := setupTempGitRepo(t)
	if err := os.MkdirAll(userHome, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", userHome)
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")
	t.Setenv(EnvReviewMode, "")

	origHooks := core.Hooks
	origCmds := core.Commands
	origPlugins := core.Plugins
	origTools := tools.DefaultRegistry

	core.Hooks = core.NewHookRegistry()
	core.Commands = core.NewCommandRegistry()
	core.Plugins = core.NewPluginRegistry()
	tools.DefaultRegistry = tools.NewRegistry(core.Hooks)
	t.Cleanup(func() {
		core.Hooks = origHooks
		core.Commands = origCmds
		core.Plugins = origPlugins
		tools.DefaultRegistry = origTools
		core.SetDefaultConfig(nil)
	})

	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	ui.IsStdinTTY = func() bool { return false }
	ui.Hooks = core.Hooks

	cfg, err := core.NewConfigWithHooks(repoDir, "", core.Hooks)
	if err != nil {
		t.Fatal(err)
	}

	kernel := core.NewKernel(cfg, core.Hooks, core.Commands, core.Plugins, ui)
	pluginsExt := extensions.NewPluginsExtension(cfg, core.Hooks, core.Commands, core.Plugins, kernel, nil, ui, nil)
	core.Plugins.RegisterBundled(pluginsExt.Plugin())
	core.Plugins.RegisterBundled(Plugin())

	if err := kernel.Configure(nil); err != nil {
		t.Fatalf("kernel.Configure: %v", err)
	}

	if _, ok := core.Commands.Find("review"); !ok {
		t.Fatal("/review sollte nach Plugin()-Init registriert sein")
	}
	wantTools := []string{ToolReviewPlan, ToolReviewRun, ToolReviewScope, ToolReviewVerify}
	if got := reviewToolNames(tools.DefaultRegistry.List(context.Background())); !slices.Equal(got, wantTools) {
		t.Fatalf("Tools in tools.DefaultRegistry nach Init = %v, erwartet %v", got, wantTools)
	}
	for _, name := range wantTools {
		if _, ok := tools.DefaultRegistry.Get(name); !ok {
			t.Fatalf("Tool %s sollte in tools.DefaultRegistry registriert sein", name)
		}
	}

	var secs []agent.Section
	if _, err := core.Hooks.InvokeContext(context.Background(), "agent.sections", nil, &secs); err != nil {
		t.Fatalf("agent.sections Invoke: %v", err)
	}
	if _, ok := findReviewSection(secs); !ok {
		t.Fatal("agent.sections sollte bei aktivem Plugin() Section \"review\" enthalten")
	}
	var items []extensions.Item
	if _, err := core.Hooks.InvokeContext(context.Background(), "statusline.items", nil, &items); err != nil {
		t.Fatalf("statusline.items Invoke: %v", err)
	}
	if it, ok := findReviewStatusItem(items); !ok || it.Text != "rev:assist" {
		t.Fatalf("statusline.items bei aktivem Plugin() unerwartet: ok=%t item=%+v", ok, it)
	}

	if code, err := core.Commands.Run(context.Background(), "/plugins off s0lite/review"); err != nil || code != 0 {
		t.Fatalf("/plugins off s0lite/review = (%d, %v)", code, err)
	}
	if _, ok := core.Commands.Find("review"); ok {
		t.Fatal("/review darf nach /plugins off s0lite/review nicht aktiv sein")
	}
	if got := reviewToolNames(tools.DefaultRegistry.List(context.Background())); len(got) != 0 {
		t.Fatalf("Tools in tools.DefaultRegistry nach /plugins off müssen leer sein, bekam %v", got)
	}
	for _, name := range wantTools {
		if _, ok := tools.DefaultRegistry.Get(name); ok {
			t.Fatalf("Tool %s sollte nach /plugins off aus tools.DefaultRegistry entfernt worden sein", name)
		}
	}
	if res := tools.DefaultRegistry.Run(context.Background(), llm.ToolCall{
		ID:       "tc_global_off",
		Type:     "function",
		Function: llm.ToolCallFunction{Name: ToolReviewScope, Arguments: `{}`},
	}); res.OK == nil || *res.OK {
		t.Fatalf("review_scope über DefaultRegistry nach /plugins off muss OK=false liefern: %+v", res)
	}
	secs = nil
	if _, err := core.Hooks.InvokeContext(context.Background(), "agent.sections", nil, &secs); err != nil {
		t.Fatalf("agent.sections Invoke nach off: %v", err)
	}
	if _, ok := findReviewSection(secs); ok {
		t.Fatal("agent.sections darf nach /plugins off keine Section anhängen")
	}
	items = nil
	if _, err := core.Hooks.InvokeContext(context.Background(), "statusline.items", nil, &items); err != nil {
		t.Fatalf("statusline.items Invoke nach off: %v", err)
	}
	if _, ok := findReviewStatusItem(items); ok {
		t.Fatal("statusline.items darf nach /plugins off kein review-Item anhängen")
	}

	if code, err := core.Commands.Run(context.Background(), "/plugins on s0lite/review"); err != nil || code != 0 {
		t.Fatalf("/plugins on s0lite/review = (%d, %v)", code, err)
	}
	if _, ok := core.Commands.Find("review"); !ok {
		t.Fatal("/review muss nach /plugins on wieder aktiv sein")
	}
	if got := reviewToolNames(tools.DefaultRegistry.List(context.Background())); !slices.Equal(got, wantTools) {
		t.Fatalf("Tools in tools.DefaultRegistry nach /plugins on = %v, erwartet %v", got, wantTools)
	}
	for _, name := range wantTools {
		if _, ok := tools.DefaultRegistry.Get(name); !ok {
			t.Fatalf("Tool %s sollte nach /plugins on wieder in tools.DefaultRegistry registriert sein", name)
		}
	}
	secs = nil
	if _, err := core.Hooks.InvokeContext(context.Background(), "agent.sections", nil, &secs); err != nil {
		t.Fatalf("agent.sections Invoke nach on: %v", err)
	}
	if _, ok := findReviewSection(secs); !ok {
		t.Fatal("agent.sections muss nach /plugins on wieder Section \"review\" enthalten")
	}
	items = nil
	if _, err := core.Hooks.InvokeContext(context.Background(), "statusline.items", nil, &items); err != nil {
		t.Fatalf("statusline.items Invoke nach on: %v", err)
	}
	if it, ok := findReviewStatusItem(items); !ok || it.Text != "rev:assist" {
		t.Fatalf("statusline.items nach /plugins on unerwartet: ok=%t item=%+v", ok, it)
	}
}

func TestReviewCommandsProviderToggleCascadeModeAndStatus(t *testing.T) {
	h := newReviewPluginHarness(t, map[string]any{
		"providers": map[string]any{
			"anth-prov": map[string]any{
				"url":   "https://anth.invalid/v1",
				"key":   "sk-ant-test-key-1234567890",
				"model": "claude-sonnet-4",
			},
			"openai-prov": map[string]any{
				"url":   "https://openai.invalid/v1",
				"key":   "sk-proj-test-key-1234567890",
				"model": "gpt-5.4",
			},
		},
		"review": map[string]any{
			"mode":          "assist",
			"recordDir":     "home",
			"criticalGlobs": []string{"internal/**\x1b(B"},
		},
	}, nil)

	// 1. /review cascade: Fehlerfälle + Erfolg.
	if code, err := h.cmds.Run(context.Background(), "/review cascade"); err == nil || code != 1 {
		t.Fatalf("/review cascade ohne Args hätte Exit-Code 1 liefern müssen: (%d, %v)", code, err)
	}
	if code, err := h.cmds.RunArgv(context.Background(), []string{"/review", "cascade", "anth-prov", " "}); err == nil || code != 1 {
		t.Fatalf("/review cascade mit leerem Eintrag hätte Exit-Code 1 liefern müssen: (%d, %v)", code, err)
	}
	h.stdout.Reset()
	if code, err := h.cmds.Run(context.Background(), "/review cascade anth-prov openai-prov"); err != nil || code != 0 {
		t.Fatalf("/review cascade fehlgeschlagen: (%d, %v)", code, err)
	}
	if !strings.Contains(h.stdout.String(), "anth-prov, openai-prov") {
		t.Fatalf("Cascade-Ausgabe unerwartet: %q", h.stdout.String())
	}

	// 2. /review off|suspend|resume|on <provider>: Fehlerfälle + CandidateInactive.
	if code, err := h.cmds.Run(context.Background(), "/review off"); err == nil || code != 1 {
		t.Fatalf("/review off ohne Provider hätte Exit-Code 1 liefern müssen: (%d, %v)", code, err)
	}
	if code, err := h.cmds.Run(context.Background(), "/review off unknown-provider-xyz"); err == nil || code != 1 {
		t.Fatalf("/review off unbekannter Provider hätte Exit-Code 1 liefern müssen: (%d, %v)", code, err)
	}

	if code, err := h.cmds.Run(context.Background(), "/review off anth-prov"); err != nil || code != 0 {
		t.Fatalf("/review off anth-prov fehlgeschlagen: (%d, %v)", code, err)
	}
	if code, err := h.cmds.Run(context.Background(), "/review suspend openai-prov"); err != nil || code != 0 {
		t.Fatalf("/review suspend openai-prov fehlgeschlagen: (%d, %v)", code, err)
	}

	rc, err := LoadConfig(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	cands := ResolveCascadeCandidates(rc, h.cfg, "")
	if len(cands) != 2 || !cands[0].Inactive || !cands[1].Inactive {
		t.Fatalf("erwartete beide Kandidaten als Inactive, bekam: %+v", cands)
	}
	sel := &CascadeSelector{Config: rc, CoreConfig: h.cfg, Client: h.client, Hooks: h.hooks}
	pre, err := sel.PreflightCandidates(context.Background(), CascadeRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if pre[0].Outcome != CandidateInactive || pre[1].Outcome != CandidateInactive {
		t.Fatalf("PreflightCandidates hätte CandidateInactive liefern müssen: %+v", pre)
	}

	// resume hebt review_suspended auf, on hebt beide Flags auf.
	if code, err := h.cmds.Run(context.Background(), "/review resume openai-prov"); err != nil || code != 0 {
		t.Fatalf("/review resume openai-prov fehlgeschlagen: (%d, %v)", code, err)
	}
	if code, err := h.cmds.Run(context.Background(), "/review on anth-prov"); err != nil || code != 0 {
		t.Fatalf("/review on anth-prov fehlgeschlagen: (%d, %v)", code, err)
	}
	cands = ResolveCascadeCandidates(rc, h.cfg, "")
	if cands[0].Inactive || cands[1].Inactive {
		t.Fatalf("nach resume/on sollten beide Kandidaten wieder aktiv sein: %+v", cands)
	}

	// In-Memory-Fallback bei fehlgeschlagenem Config.Save(..., true) (z. B. LocalDir zeigt auf reguläre Datei).
	blockingFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blockingFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	origLocalDir := h.cfg.LocalDir
	h.cfg.LocalDir = blockingFile
	h.stdout.Reset()
	if code, err := h.cmds.Run(context.Background(), "/review off anth-prov"); err != nil || code != 0 {
		t.Fatalf("/review off mit In-Memory-Fallback fehlgeschlagen: (%d, %v)", code, err)
	}
	if !strings.Contains(h.stdout.String(), "In-Memory-Fallback, nicht persistent nach Neustart") {
		t.Fatalf("In-Memory-Fallback-Hinweis unvollständig: %q", h.stdout.String())
	}
	cands = ResolveCascadeCandidates(rc, h.cfg, "")
	if !cands[0].Inactive {
		t.Fatal("In-Memory-Fallback muss anth-prov als Inactive markieren")
	}
	h.cfg.LocalDir = origLocalDir
	if code, err := h.cmds.Run(context.Background(), "/review on anth-prov"); err != nil || code != 0 {
		t.Fatalf("/review on nach Fallback fehlgeschlagen: (%d, %v)", code, err)
	}

	// 3. /review status: Herkunft + Sanitisierung prüfen.
	h.stdout.Reset()
	if code, err := h.cmds.Run(context.Background(), "/review status"); err != nil || code != 0 {
		t.Fatalf("/review status fehlgeschlagen: (%d, %v)", code, err)
	}
	statusOut := h.stdout.String()
	for _, want := range []string{
		"Review mode: assist (Herkunft: Config)",
		"Record dir: home",
		"Thresholds:",
		"Globs:",
		"critical=internal/**",
		"Cascade (anth-prov, openai-prov):",
		"Last scope:",
		"Last run:",
		"Last verify:",
	} {
		if !strings.Contains(statusOut, want) {
			t.Errorf("/review status Ausgabe fehlt %q:\n%s", want, statusOut)
		}
	}
	if strings.Contains(statusOut, "\x1b") {
		t.Fatalf("/review status Ausgabe enthält nicht-sanitisierte ESC-Sequenz: %q", statusOut)
	}

	// 4. /review mode + Env/Laufzeit-Override + InputExtension.Refresh() + Tool-Sichtbarkeit.
	if code, err := h.cmds.Run(context.Background(), "/review mode invalid"); err == nil || code != 1 {
		t.Fatalf("/review mode invalid hätte Exit-Code 1 liefern müssen: (%d, %v)", code, err)
	}

	t.Setenv(EnvReviewMode, ModeEnforce)
	h.stdout.Reset()
	if code, err := h.cmds.Run(context.Background(), "/review status"); err != nil || code != 0 {
		t.Fatal(err)
	}
	if !strings.Contains(h.stdout.String(), "Review mode: enforce (Herkunft: Env)") {
		t.Fatalf("Env-Override nicht in /review status sichtbar: %q", h.stdout.String())
	}

	// InputExtension.Refresh() Verdrahtung über pipe-gestützte Session-Box prüfen.
	pr, pw := io.Pipe()
	ttyUI := core.NewUI(pr, io.Discard, io.Discard, func() bool { return true })
	ttyUI.IsStdinTTY = func() bool { return true }
	ttyInput := extensions.NewInputExtension(h.cfg, h.hooks, h.cmds, h.kernel, h.store, ttyUI)
	ttyInput.AskingFunc = func() bool { return true }
	h.reviewExt.Input = ttyInput

	var aboveCalls atomic.Int32
	aboveCh := make(chan int32, 32)
	h.hooks.After("input.above", 5, func(_ *core.Call) error {
		n := aboveCalls.Add(1)
		select {
		case aboveCh <- n:
		default:
		}
		return nil
	})

	runCtx, cancelRun := context.WithCancel(context.Background())
	box := extensions.NewBox()
	box.Session = true
	runDone := make(chan error, 1)
	go func() {
		_, runErr := ttyInput.Run(runCtx, box)
		runDone <- runErr
	}()
	stopTTY := func() {
		cancelRun()
		_ = pw.Close()
		_ = pr.Close()
		<-runDone
		h.reviewExt.Input = h.inputExt
	}
	stoppedTTY := false
	defer func() {
		if !stoppedTTY {
			stopTTY()
		}
	}()

	waitForAbove := func(minCount int32) bool {
		if aboveCalls.Load() >= minCount {
			return true
		}
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		for {
			select {
			case n := <-aboveCh:
				if n >= minCount {
					return true
				}
			case <-timer.C:
				return aboveCalls.Load() >= minCount
			}
		}
	}

	// Warte ereignisgesteuert bis die erste Zeichnung erfolgt ist.
	if !waitForAbove(1) {
		t.Fatal("erste input.above-Zeichnung nicht eingetroffen")
	}
	beforeRefresh := aboveCalls.Load()

	// /review mode off setzt Laufzeit-Override trotz gesetztem S0LITE_REVIEW_MODE, entfernt Tools und ruft Refresh() auf.
	h.stdout.Reset()
	if code, err := h.cmds.Run(context.Background(), "/review mode off"); err != nil || code != 0 {
		t.Fatalf("/review mode off fehlgeschlagen: (%d, %v)", code, err)
	}
	if !strings.Contains(h.stdout.String(), "Laufzeit-Override") {
		t.Fatalf("/review mode bei gesetztem S0LITE_REVIEW_MODE sollte Laufzeit-Override ausweisen: %q", h.stdout.String())
	}
	if !waitForAbove(beforeRefresh + 1) {
		t.Fatalf("InputExtension.Refresh() wurde bei /review mode nicht ausgelöst (before=%d, after=%d)", beforeRefresh, aboveCalls.Load())
	}
	stopTTY()
	stoppedTTY = true

	h.stdout.Reset()
	if code, err := h.cmds.Run(context.Background(), "/review status"); err != nil || code != 0 {
		t.Fatal(err)
	}
	if !strings.Contains(h.stdout.String(), "Review mode: off (Herkunft: Laufzeit)") {
		t.Fatalf("Laufzeit-Override nicht in /review status sichtbar: %q", h.stdout.String())
	}
	if got := reviewToolNames(h.toolsReg.List(context.Background())); len(got) != 0 {
		t.Fatalf("bei mode=off dürfen keine review_*-Tools sichtbar sein: %v", got)
	}
	if _, ok := findReviewSection(h.ag.Sections(context.Background())); ok {
		t.Fatal("bei mode=off darf keine review-Section angehängt werden")
	}
	if it, ok := findReviewStatusItem(h.statusExt.Items()); !ok || it.Text != "rev:off" {
		t.Fatalf("Statusline bei mode=off = %+v (ok=%t), erwartet rev:off", it, ok)
	}
	if code, err := h.cmds.Run(context.Background(), "/review run"); err == nil || code != 1 {
		t.Fatalf("/review run bei mode=off hätte Exit-Code 1 liefern müssen: (%d, %v)", code, err)
	}
}

func TestReviewRunApproveVerifyAndToolsCommitAndWorkingTree(t *testing.T) {
	var mockRequests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mockRequests.Add(1)
		_, _ = io.ReadAll(r.Body)
		writeSSETextResponse(w, `{"verdict":"erfuellt","summary":"Alles geprüft","findings":[],"gaps":[],"signals":{"contradictionResolved":true,"providerIndependent":true,"coreAssumptionsVerified":true}}`)
	}))
	defer srv.Close()

	h := newReviewPluginHarness(t, map[string]any{
		"provider": "openai",
		"model":    "gpt-5.4",
		"providers": map[string]any{
			"anthropic-rev": map[string]any{
				"url":   srv.URL,
				"key":   "sk-ant-mock-1234567890",
				"api":   "chat",
				"model": "claude-sonnet-4",
			},
		},
		"review": map[string]any{
			"mode":        "assist",
			"recordDir":   "home",
			"cascade":     []string{"anthropic-rev"},
			"stage3Globs": []string{"critical/**"},
		},
	}, srv.Client())

	registerStaticAuthReady(h.hooks, map[string]llm.AuthReadiness{
		"anthropic-rev": {
			Status:          llm.AuthStatusAvailable,
			Mode:            llm.AuthModeAPIKey,
			AuthContextHash: "hash-anth-rev",
		},
	})

	// Writer-Vendor in Tracker aufzeichnen (openai -> nicht anthropic).
	_, _ = h.hooks.Invoke("llm.complete", nil, llm.Request{
		Provider: llm.Provider{Name: "openai"},
		Model:    "gpt-5.4",
	}, llm.Response{Provider: "openai", Model: "gpt-5.4"})

	// Statusline vor erster Scope-Ermittlung: rev:assist / rev:enforce.
	if it, ok := findReviewStatusItem(h.statusExt.Items()); !ok || it.Text != "rev:assist" {
		t.Fatalf("Statusline vor Scope = %+v, erwartet rev:assist", it)
	}

	// 1. Saubere Stufe 0 im Working-Tree via review_scope -> rev:S0✓.
	writeTestFile(t, filepath.Join(h.repoDir, "notes.md"), []byte("# Notes\n"), 0o644)
	scopeRes := h.toolsReg.Run(context.Background(), llm.ToolCall{
		ID:       "tc_scope_0",
		Type:     "function",
		Function: llm.ToolCallFunction{Name: ToolReviewScope, Arguments: `{}`},
	})
	if scopeRes.OK == nil || !*scopeRes.OK {
		t.Fatalf("review_scope Stufe 0 fehlgeschlagen: %+v", scopeRes)
	}
	var scopeRep0 ScopeReport
	if err := json.Unmarshal([]byte(scopeRes.Text), &scopeRep0); err != nil {
		t.Fatalf("ScopeReport JSON ungültig: %v (%s)", err, scopeRes.Text)
	}
	if scopeRep0.Stage != Stage0 || scopeRep0.SnapshotMode != SnapshotModeWorkingTree {
		t.Fatalf("erwartete Stage0/working-tree, bekam: %+v", scopeRep0)
	}
	if it, ok := findReviewStatusItem(h.statusExt.Items()); !ok || it.Text != "rev:S0✓" {
		t.Fatalf("Statusline bei sauberer Stufe 0 = %+v, erwartet rev:S0✓", it)
	}

	// 2. Working-Tree-Lauf über review_run (mit stage2-Trigger) -> publiziert, aber Verify scheitert (working-tree abgelehnt -> rev:S2!).
	runWTRes := h.toolsReg.Run(context.Background(), llm.ToolCall{
		ID:       "tc_run_wt",
		Type:     "function",
		Function: llm.ToolCallFunction{Name: ToolReviewRun, Arguments: `{"trigger":"stage2","objective":"Working Tree prüfen"}`},
	})
	if runWTRes.OK == nil || !*runWTRes.OK {
		t.Fatalf("review_run working-tree fehlgeschlagen: %+v", runWTRes)
	}
	var runWTRep RunReport
	if err := json.Unmarshal([]byte(runWTRes.Text), &runWTRep); err != nil {
		t.Fatalf("RunReport JSON ungültig: %v", err)
	}
	if runWTRep.SnapshotMode != SnapshotModeWorkingTree || runWTRep.Stage != Stage2 || runWTRep.Verdict != VerdictErfuellt {
		t.Fatalf("unerwarteter Working-Tree RunReport: %+v", runWTRep)
	}
	if mockRequests.Load() != 1 {
		t.Fatalf("erwartete 1 Mock-LLM-Aufruf für working-tree, bekam %d", mockRequests.Load())
	}
	if it, ok := findReviewStatusItem(h.statusExt.Items()); !ok || it.Text != "rev:S2?" {
		t.Fatalf("Statusline nach Run vor Verify = %+v, erwartet rev:S2?", it)
	}

	verifyWTRes := h.toolsReg.Run(context.Background(), llm.ToolCall{
		ID:       "tc_verify_wt",
		Type:     "function",
		Function: llm.ToolCallFunction{Name: ToolReviewVerify, Arguments: `{}`},
	})
	if verifyWTRes.OK == nil || *verifyWTRes.OK {
		t.Fatalf("review_verify auf working-tree hätte OK=false liefern müssen: %+v", verifyWTRes)
	}
	if it, ok := findReviewStatusItem(h.statusExt.Items()); !ok || it.Text != "rev:S2!" {
		t.Fatalf("Statusline nach fehlgeschlagenem Verify = %+v, erwartet rev:S2!", it)
	}

	// 3. Commit-Range in Stufe 3: critical/auth.go -> /review run <base>..<head> -> /review verify fails (fehlende Freigabe) -> /review approve -> /review verify passes -> rev:S3✓!
	if err := os.Remove(filepath.Join(h.repoDir, "notes.md")); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	baseSHA, err := ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(h.repoDir, "critical", "auth.go"), []byte("package critical\n\nfunc Check() bool { return true }\n"), 0o644)
	runTestGit(t, h.repoDir, "add", "critical/auth.go")
	runTestGit(t, h.repoDir, "commit", "-m", "add critical auth")
	headSHA, err := ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	// review_scope auf Commit-Range prüfen.
	scopeCommitRes := h.toolsReg.Run(context.Background(), llm.ToolCall{
		ID:       "tc_scope_commit",
		Type:     "function",
		Function: llm.ToolCallFunction{Name: ToolReviewScope, Arguments: `{"range":"` + baseSHA + `..` + headSHA + `"}`},
	})
	if scopeCommitRes.OK == nil || !*scopeCommitRes.OK {
		t.Fatalf("review_scope commit fehlgeschlagen: %+v", scopeCommitRes)
	}
	var scopeCommitRep ScopeReport
	if err := json.Unmarshal([]byte(scopeCommitRes.Text), &scopeCommitRep); err != nil {
		t.Fatal(err)
	}
	if scopeCommitRep.Stage != Stage3 || !slices.Contains(scopeCommitRep.MissingEvidence, "userApproval") {
		t.Fatalf("erwartete Stage3 mit fehlender userApproval, bekam: %+v", scopeCommitRep)
	}

	// /review run <base>..<head> (ohne expliziten Trigger -> stage3 via stage3Globs).
	if code, err := h.cmds.Run(context.Background(), "/review run "+baseSHA+".."+headSHA); err != nil || code != 0 {
		t.Fatalf("/review run commit fehlgeschlagen: (%d, %v)", code, err)
	}
	if it, ok := findReviewStatusItem(h.statusExt.Items()); !ok || it.Text != "rev:S3?" {
		t.Fatalf("Statusline nach Stage3-Run vor Approve/Verify = %+v, erwartet rev:S3?", it)
	}

	// Artefakte prüfen.
	taskID := h.store.ID()
	runRep, ok := h.reviewExt.lastRunForTask(taskID)
	if !ok {
		t.Fatal("lastRunForTask fehlt nach /review run")
	}
	for _, p := range []string{runRep.RecordPath, runRep.DiffPatchPath, runRep.ReportPath} {
		if _, statErr := os.Stat(p); statErr != nil {
			t.Fatalf("publiziertes Artefakt %q fehlt: %v", p, statErr)
		}
	}

	// System-Prompt-Section prüfen.
	sec, ok := findReviewSection(h.ag.Sections(context.Background()))
	if !ok {
		t.Fatal("agent.sections fehlt review-Section")
	}
	for _, want := range []string{"Mode: assist", "Stage: stage3 (3)", runRep.RunID, ToolReviewScope, ToolReviewRun, ToolReviewVerify} {
		if !strings.Contains(sec.Text, want) {
			t.Errorf("agent.section fehlt %q:\n%s", want, sec.Text)
		}
	}

	// /review verify ohne /review approve schlägt fehl (Exit-Code 1) ohne doppelte UI-Ausgabe.
	h.stdout.Reset()
	if code, err := h.cmds.Run(context.Background(), "/review verify"); err == nil || code != 1 {
		t.Fatalf("/review verify vor approve hätte Exit-Code 1 liefern müssen: (%d, %v)", code, err)
	}
	if h.stdout.Len() != 0 {
		t.Fatalf("/review verify darf Verstöße bei Fehler nicht zusätzlich über UI.Write duplizieren: %q", h.stdout.String())
	}

	// /review approve: ungültige IDs, überzählige Parameter oder fehlender Run -> Exit-Code 1.
	if code, err := h.cmds.Run(context.Background(), "/review approve ../bad "+runRep.RunID); err == nil || code != 1 {
		t.Fatalf("/review approve mit Traversal-taskId hätte Exit-Code 1 liefern müssen: (%d, %v)", code, err)
	}
	if code, err := h.cmds.Run(context.Background(), "/review approve "+taskID+" "+runRep.RunID+" unexpected-extra"); err == nil || code != 1 {
		t.Fatalf("/review approve mit überzähligem Parameter hätte Exit-Code 1 liefern müssen: (%d, %v)", code, err)
	}
	if code, err := h.cmds.Run(context.Background(), "/review approve "+taskID+" missing-run-id"); err == nil || code != 1 {
		t.Fatalf("/review approve mit fehlendem Run hätte Exit-Code 1 liefern müssen: (%d, %v)", code, err)
	}

	// Gültiges /review approve -> erhält RecordSHA256, zeigt Laufkontext und bindet UserApproval.
	origDigest := runRep.RecordSHA256
	h.stdout.Reset()
	if code, err := h.cmds.Run(context.Background(), "/review approve "+taskID+" "+runRep.RunID); err != nil || code != 0 {
		t.Fatalf("/review approve fehlgeschlagen: (%d, %v)", code, err)
	}
	for _, want := range []string{"stage=stage3", "verdict=erfuellt", "gaps=0"} {
		if !strings.Contains(h.stdout.String(), want) {
			t.Errorf("/review approve Ausgabe fehlt %q: %q", want, h.stdout.String())
		}
	}
	repoID := h.reviewExt.resolveRepoID(h.repoDir)
	rc, err := LoadConfig(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	approvedRec, err := LoadPreviousRecord(rc, h.repoDir, repoID, taskID, runRep.RunID)
	if err != nil {
		t.Fatalf("LoadPreviousRecord nach approve: %v", err)
	}
	if approvedRec.RecordSHA256 != origDigest {
		t.Fatalf("RecordSHA256 wurde durch approve verändert: vorher %s, nachher %s", origDigest, approvedRec.RecordSHA256)
	}
	if err := ValidateUserApprovalBinding(approvedRec.UserApproval, runRep.RunID, origDigest); err != nil {
		t.Fatalf("UserApproval-Bindung ungültig: %v", err)
	}

	// Jetzt besteht /review verify UND review_verify!
	if code, err := h.cmds.Run(context.Background(), "/review verify "+taskID); err != nil || code != 0 {
		t.Fatalf("/review verify nach approve fehlgeschlagen: (%d, %v)", code, err)
	}
	if it, ok := findReviewStatusItem(h.statusExt.Items()); !ok || it.Text != "rev:S3✓" {
		t.Fatalf("Statusline nach bestandenem Stage3-Verify = %+v, erwartet rev:S3✓", it)
	}

	verifyOKRes := h.toolsReg.Run(context.Background(), llm.ToolCall{
		ID:       "tc_verify_ok",
		Type:     "function",
		Function: llm.ToolCallFunction{Name: ToolReviewVerify, Arguments: `{"task_id":"` + taskID + `"}`},
	})
	if verifyOKRes.OK == nil || !*verifyOKRes.OK {
		t.Fatalf("review_verify nach approve hätte OK=true liefern müssen: %+v", verifyOKRes)
	}

	// Manipuliertes record.json -> /review approve und /review verify schlagen fehl (Exit-Code 1).
	rawRec, err := os.ReadFile(runRep.RecordPath)
	if err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(string(rawRec), `"verdict": "erfuellt"`, `"verdict": "offen"`, 1)
	if err := os.WriteFile(runRep.RecordPath, []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, err := h.cmds.Run(context.Background(), "/review approve "+taskID+" "+runRep.RunID); err == nil || code != 1 {
		t.Fatalf("/review approve auf manipuliertem Run hätte Exit-Code 1 liefern müssen: (%d, %v)", code, err)
	}
	if code, err := h.cmds.Run(context.Background(), "/review verify "+taskID); err == nil || code != 1 {
		t.Fatalf("/review verify auf manipuliertem Run hätte Exit-Code 1 liefern müssen: (%d, %v)", code, err)
	}
	if code, err := h.cmds.Run(context.Background(), "/review verify nonexistent-task"); err == nil || code != 1 {
		t.Fatalf("/review verify auf fehlendem Task-Run hätte Exit-Code 1 liefern müssen: (%d, %v)", code, err)
	}
}

func TestReviewStatuslineAndSectionsStates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		writeSSETextResponse(w, `{"verdict":"offen","summary":"Noch offen","gaps":["Test fehlt"]}`)
	}))
	defer srv.Close()

	h := newReviewPluginHarness(t, map[string]any{
		"provider": "openai",
		"model":    "gpt-5.4",
		"providers": map[string]any{
			"anthropic-rev": map[string]any{
				"url":   srv.URL,
				"key":   "sk-ant-mock-1234567890",
				"api":   "chat",
				"model": "claude-sonnet-4",
			},
		},
		"review": map[string]any{
			"mode":    "enforce",
			"cascade": []string{"anthropic-rev"},
		},
	}, srv.Client())

	registerStaticAuthReady(h.hooks, map[string]llm.AuthReadiness{
		"anthropic-rev": {
			Status:          llm.AuthStatusAvailable,
			Mode:            llm.AuthModeAPIKey,
			AuthContextHash: "hash-anth-rev",
		},
	})
	_, _ = h.hooks.Invoke("llm.complete", nil, llm.Request{
		Provider: llm.Provider{Name: "openai"},
		Model:    "gpt-5.4",
	}, llm.Response{Provider: "openai", Model: "gpt-5.4"})

	// 1. Vor Scope-Ermittlung im enforce-Modus -> rev:enforce.
	if it, ok := findReviewStatusItem(h.statusExt.Items()); !ok || it.Text != "rev:enforce" {
		t.Fatalf("Statusline im enforce-Modus vor Scope = %+v, erwartet rev:enforce", it)
	}
	if sec, ok := findReviewSection(h.ag.Sections(context.Background())); !ok || !strings.Contains(sec.Text, "Mode: enforce") {
		t.Fatalf("Section im enforce-Modus unerwartet: ok=%t sec=%+v", ok, sec)
	}

	// 2. Run mit Urteil "offen" -> rev:S2?.
	if code, err := h.cmds.Run(context.Background(), "/review run stage2"); err != nil || code != 0 {
		t.Fatalf("/review run stage2 fehlgeschlagen: (%d, %v)", code, err)
	}
	if it, ok := findReviewStatusItem(h.statusExt.Items()); !ok || it.Text != "rev:S2?" {
		t.Fatalf("Statusline bei Urteil offen = %+v, erwartet rev:S2?", it)
	}

	// 3. Verify schlägt fehl -> rev:S2! und Steuerzeichenfreiheit prüfen.
	if code, err := h.cmds.Run(context.Background(), "/review verify"); err == nil || code != 1 {
		t.Fatalf("/review verify hätte fehlschlagen müssen: (%d, %v)", code, err)
	}
	it, ok := findReviewStatusItem(h.statusExt.Items())
	if !ok || it.Text != "rev:S2!" {
		t.Fatalf("Statusline nach fehlgeschlagenem Verify = %+v, erwartet rev:S2!", it)
	}
	if strings.ContainsAny(it.Text, "\x00\x1b\r\n") {
		t.Fatalf("Statusline enthält Steuerzeichen: %q", it.Text)
	}

	// 4. Commit-Range Fehlerfälle bei /review run.
	if code, err := h.cmds.Run(context.Background(), "/review run bad...range"); err == nil || code != 1 {
		t.Fatalf("/review run mit ... hätte Exit-Code 1 liefern müssen: (%d, %v)", code, err)
	}
	if code, err := h.cmds.Run(context.Background(), "/review run unknown-trigger"); err == nil || code != 1 {
		t.Fatalf("/review run mit unbekanntem Trigger hätte Exit-Code 1 liefern müssen: (%d, %v)", code, err)
	}
}

func TestReviewCommandsWithoutPersistentConfig(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Setenv("NO_COLOR", "1")
	t.Setenv(EnvReviewMode, "")
	core.SetDefaultConfig(nil)
	t.Cleanup(func() {
		core.SetDefaultConfig(nil)
	})

	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	ui.IsStdinTTY = func() bool { return false }

	ext := NewExtension(nil, core.NewHookRegistry(), nil, nil, nil, nil, nil, nil, ui)
	if ext.persistentConfig() != nil {
		t.Fatal("erwartete persistentConfig() == nil")
	}

	// /review off <provider> ohne persistente Config muss Flag in providerExtrasFallback halten.
	if code, err := ext.runReviewCommand(context.Background(), "off openai"); err != nil || code != 0 {
		t.Fatalf("/review off openai ohne Config fehlgeschlagen: (%d, %v)", code, err)
	}
	if !strings.Contains(stdout.String(), "In-Memory-Fallback") {
		t.Fatalf("erwartete In-Memory-Fallback-Hinweis, bekam: %q", stdout.String())
	}
	rc := Config{Cascade: []string{"openai"}}
	cands := ext.resolveCandidatesWithFallback(rc, nil, "")
	if len(cands) != 1 || !cands[0].Inactive {
		t.Fatalf("providerExtrasFallback hätte openai als Inactive markieren müssen: %+v", cands)
	}

	// /review on <provider> hebt das Fallback-Flag wieder auf.
	if code, err := ext.runReviewCommand(context.Background(), "on openai"); err != nil || code != 0 {
		t.Fatalf("/review on openai ohne Config fehlgeschlagen: (%d, %v)", code, err)
	}
	cands = ext.resolveCandidatesWithFallback(rc, nil, "")
	if len(cands) != 1 || cands[0].Inactive {
		t.Fatalf("nach /review on sollte openai wieder aktiv sein: %+v", cands)
	}

	// /review cascade ohne persistente Config muss fail-closed mit Exit-Code 1 abbrechen.
	if code, err := ext.runReviewCommand(context.Background(), "cascade openai"); err == nil || code != 1 {
		t.Fatalf("/review cascade ohne persistente Config hätte Exit-Code 1 liefern müssen: (%d, %v)", code, err)
	}
}

func TestStatuslineActiveReviewerItem(t *testing.T) {
	h := newReviewPluginHarness(t, nil, nil)
	ext := h.reviewExt

	var items []extensions.Item
	if _, err := h.hooks.InvokeContext(context.Background(), "statusline.items", nil, &items); err != nil {
		t.Fatalf("statusline.items Invoke: %v", err)
	}
	if len(items) != 1 || items[0].Title != "review" {
		t.Fatalf("ohne aktiven Reviewer genau ein review-Item erwartet, bekam %+v", items)
	}

	ext.setActiveReviewer("codex", "gpt-5.4", Stage2)
	items = nil
	if _, err := h.hooks.InvokeContext(context.Background(), "statusline.items", nil, &items); err != nil {
		t.Fatalf("statusline.items Invoke mit aktivem Reviewer: %v", err)
	}
	if len(items) != 2 || items[1].Title != "reviewer" || items[1].Text != "gpt-5.4 (S2)" {
		t.Fatalf("mit aktivem Reviewer zweites Item reviewer=gpt-5.4 (S2) erwartet, bekam %+v", items)
	}

	ext.setActiveReviewer("", "", 0)
	items = nil
	if _, err := h.hooks.InvokeContext(context.Background(), "statusline.items", nil, &items); err != nil {
		t.Fatalf("statusline.items Invoke nach Clear: %v", err)
	}
	if len(items) != 1 || items[0].Title != "review" {
		t.Fatalf("nach Clear wieder genau ein review-Item erwartet, bekam %+v", items)
	}
}

func TestExtensionRateLimitCooldown(t *testing.T) {
	ext := &Extension{}
	now := time.Date(2026, 12, 18, 17, 0, 0, 0, time.UTC)

	// Kein Cooldown bei Nicht-429-Fehlern.
	ext.recordRateLimitCooldown("codex", &llm.HTTPError{StatusCode: http.StatusBadRequest, Body: "bad"}, now)
	if _, active := ext.checkRateLimitCooldown("codex", now); active {
		t.Fatal("400-Fehler darf keinen Rate-Limit-Cooldown setzen")
	}

	// 429 mit resets_in_seconds setzt präzisen Cooldown (gedeckelt auf 1h).
	ext.recordRateLimitCooldown("codex", &llm.HTTPError{
		StatusCode: http.StatusTooManyRequests,
		Body:       `{"error":{"resets_in_seconds":180}}`,
	}, now)
	until, active := ext.checkRateLimitCooldown("codex", now.Add(30*time.Second))
	if !active || !until.Equal(now.Add(180*time.Second)) {
		t.Fatalf("erwartete Cooldown bis +180s, bekam active=%v until=%v", active, until)
	}
	// Nach Ablauf wieder frei.
	if _, active := ext.checkRateLimitCooldown("codex", now.Add(181*time.Second)); active {
		t.Fatal("Cooldown hätte nach Ablauf wieder inaktiv sein müssen")
	}

	// 429 ohne Zeitangabe nutzt 60s-Fallback; extrem großes resets_at wird auf 1h gedeckelt.
	ext.recordRateLimitCooldown("kimi", &llm.HTTPError{StatusCode: http.StatusTooManyRequests, Body: "rate limit"}, now)
	untilFallback, activeFallback := ext.checkRateLimitCooldown("kimi", now)
	if !activeFallback || !untilFallback.Equal(now.Add(60*time.Second)) {
		t.Fatalf("erwartete 60s-Fallback-Cooldown, bekam active=%v until=%v", activeFallback, untilFallback)
	}
	ext.recordRateLimitCooldown("anthropic", &llm.HTTPError{
		StatusCode: http.StatusTooManyRequests,
		Body:       fmt.Sprintf(`{"resets_at":%d}`, now.Add(5*time.Hour).Unix()),
	}, now)
	untilCap, activeCap := ext.checkRateLimitCooldown("anthropic", now)
	if !activeCap || !untilCap.Equal(now.Add(time.Hour)) {
		t.Fatalf("erwartete 1h-Deckel, bekam active=%v until=%v", activeCap, untilCap)
	}

	// HTTP Retry-After-Header wird ausgewertet (und ebenfalls bei 1h gedeckelt).
	ext.recordRateLimitCooldown("anthropic-ra", &llm.HTTPError{
		StatusCode:    http.StatusTooManyRequests,
		Body:          `{"type":"error","error":{"type":"rate_limit_error","message":"Error"}}`,
		RetryAfter:    5 * time.Minute,
		RawRetryAfter: 5 * time.Minute,
	}, now)
	untilRA, activeRA := ext.checkRateLimitCooldown("anthropic-ra", now)
	if !activeRA || !untilRA.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("erwartete 5m-Cooldown aus Retry-After, bekam active=%v until=%v", activeRA, untilRA)
	}

	ext.recordRateLimitCooldown("anthropic-ra-cap", &llm.HTTPError{
		StatusCode:    http.StatusTooManyRequests,
		Body:          "rate limit",
		RetryAfter:    15 * time.Minute,
		RawRetryAfter: 3 * time.Hour,
	}, now)
	untilRACap, activeRACap := ext.checkRateLimitCooldown("anthropic-ra-cap", now)
	if !activeRACap || !untilRACap.Equal(now.Add(time.Hour)) {
		t.Fatalf("erwartete 1h-Deckel für RawRetryAfter, bekam active=%v until=%v", activeRACap, untilRACap)
	}

	// Kimi 5h-Quota ohne Zeitstempel erhält 15m-Cooldown statt 60s-Fallback.
	ext.recordRateLimitCooldown("kimi-quota", &llm.HTTPError{
		StatusCode: http.StatusTooManyRequests,
		Body:       `{"error":{"message":"You've reached your 5-hour usage limit.","type":"exceeded_current_quota_error"}}`,
	}, now)
	untilQuota, activeQuota := ext.checkRateLimitCooldown("kimi-quota", now)
	if !activeQuota || !untilQuota.Equal(now.Add(15*time.Minute)) {
		t.Fatalf("erwartete 15m-Cooldown für Kimi-5h-Quota, bekam active=%v until=%v", activeQuota, untilQuota)
	}
}
