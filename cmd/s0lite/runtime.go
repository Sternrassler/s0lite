package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/extensions/compact"
	"github.com/Sternrassler/s0lite/internal/extensions/session"
	"github.com/Sternrassler/s0lite/internal/extensions/tui"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/plugins/acp"
	"github.com/Sternrassler/s0lite/internal/plugins/anthropic"
	"github.com/Sternrassler/s0lite/internal/plugins/codex"
	"github.com/Sternrassler/s0lite/internal/plugins/gemini"
	"github.com/Sternrassler/s0lite/internal/plugins/goal"
	"github.com/Sternrassler/s0lite/internal/plugins/heal"
	"github.com/Sternrassler/s0lite/internal/plugins/image"
	"github.com/Sternrassler/s0lite/internal/plugins/kimi"
	"github.com/Sternrassler/s0lite/internal/plugins/pipe"
	"github.com/Sternrassler/s0lite/internal/plugins/review"
	"github.com/Sternrassler/s0lite/internal/plugins/router"
	"github.com/Sternrassler/s0lite/internal/plugins/stats"
	"github.com/Sternrassler/s0lite/internal/plugins/tips"
	"github.com/Sternrassler/s0lite/internal/plugins/transcript"
	"github.com/Sternrassler/s0lite/internal/plugins/update"
	"github.com/Sternrassler/s0lite/internal/plugins/voice"
	"github.com/Sternrassler/s0lite/internal/plugins/websearch"
	"github.com/Sternrassler/s0lite/internal/terminal"
	"github.com/Sternrassler/s0lite/internal/tools"
)

type bundledRuntime struct {
	kernel *core.Kernel
	store  *chat.Store
	ui     *core.UI
	client *llm.Client
	mgr    *terminal.Manager
	tools  *tools.Registry
	agent  *agent.Agent

	bg         *session.BackgroundExtension
	params     *extensions.ParamsExtension
	reasoning  *extensions.ReasoningExtension
	cache      *compact.CacheExtension
	model      *extensions.ModelExtension
	cwd        *extensions.CwdExtension
	branch     *session.BranchExtension
	usage      *compact.UsageExtension
	today      *extensions.TodayExtension
	title      *session.TitleExtension
	wait       *session.WaitExtension
	cmds       *extensions.CommandsExtension
	trust      *extensions.TrustExtension
	context    *extensions.ContextExtension
	skills     *extensions.SkillsExtension
	compact    *compact.CompactExtension
	header     *extensions.HeaderExtension
	info       *extensions.InfoExtension
	input      *tui.InputExtension
	paste      *extensions.PasteExtension
	md         *tui.MarkdownExtension
	progress   *tui.ProgressExtension
	statusline *extensions.StatuslineExtension
	plugins    *extensions.PluginsExtension
	github     *extensions.GitHubExtension
	session    *session.SessionExtension
	steer      *session.SteerExtension

	acp        *acp.Extension
	pipe       *pipe.Extension
	goal       *goal.Extension
	transcript *transcript.Extension
	image      *image.Extension
	heal       *heal.Extension
	stats      *stats.Extension
	tips       *tips.Extension
	update     *update.Extension
	voice      *voice.Extension
	websearch  *websearch.Extension
	router     *router.Extension
	review     *review.Extension
}

func newBundledRuntime(initialCfg *core.Config, kernel *core.Kernel, store *chat.Store, ui *core.UI, argv []string) *bundledRuntime {
	rt := &bundledRuntime{
		kernel: kernel,
		store:  store,
		ui:     ui,
		client: llm.NewClient(initialCfg, kernel.Hooks, nil),
		mgr:    terminal.NewManager(kernel.Hooks, ui),
		tools:  tools.NewRegistry(kernel.Hooks),
	}
	configureTerminalSpill(rt.mgr, initialCfg, ui)
	registerTerminalTool(rt.tools, rt.mgr, kernel)
	rt.agent = agent.NewAgent(store, rt.client, rt.tools, kernel.Hooks, kernel.Commands, initialCfg)

	rt.initCoreExtensions(initialCfg, argv)
	rt.initPlugins(initialCfg)
	return rt
}

func (rt *bundledRuntime) initCoreExtensions(initialCfg *core.Config, argv []string) {
	k, s, ui := rt.kernel, rt.store, rt.ui
	rt.bg = session.NewBackgroundExtension(rt.mgr, k.Hooks, k, ui)
	rt.params = extensions.NewParamsExtension(initialCfg, k.Hooks, ui)
	rt.reasoning = extensions.NewReasoningExtension(initialCfg, k.Hooks, ui)
	rt.cache = compact.NewCacheExtension(initialCfg, k.Hooks)
	rt.model = extensions.NewModelExtension(initialCfg, k.Hooks, rt.client, ui)
	rt.cwd = extensions.NewCwdExtension(initialCfg, k.Hooks, k, s, ui)
	rt.branch = session.NewBranchExtension(initialCfg, k.Hooks)
	rt.usage = compact.NewUsageExtension(initialCfg, k.Hooks, s)
	rt.today = extensions.NewTodayExtension(initialCfg, k.Hooks)
	rt.title = session.NewTitleExtension(s, ui)
	rt.wait = session.NewWaitExtension(k.Hooks, k, rt.agent, ui)
	rt.cmds = extensions.NewCommandsExtension(initialCfg, k.Hooks, k.Commands, k, s, rt.agent, ui)
	rt.trust = extensions.NewTrustExtension(initialCfg, k.Hooks, k.Commands, k, s, rt.agent, ui)
	rt.trust.OrigArgs = append([]string(nil), argv...)
	rt.context = extensions.NewContextExtension(initialCfg, k.Hooks)
	rt.skills = extensions.NewSkillsExtension(initialCfg, k.Hooks, k.Plugins)
	rt.compact = compact.NewCompactExtension(initialCfg, k.Hooks, s, rt.client, rt.agent, ui, rt.context, rt.skills)
	rt.header = extensions.NewHeaderExtension(initialCfg, k.Hooks, k.Plugins, ui, rt.context, rt.skills)
	rt.info = extensions.NewInfoExtension(initialCfg, k.Hooks, k.Plugins, s, rt.client, ui, rt.header, rt.context, rt.skills, rt.model)
	rt.input = tui.NewInputExtension(initialCfg, k.Hooks, k.Commands, k, s, ui)
	ui.SetAskingFunc(func() bool {
		if !k.Plugins.IsLoaded("input") {
			return false
		}
		return rt.input.Asking()
	})
	ui.SetRunDialogFunc(func(callCtx context.Context, box *core.DialogBox) (string, error) {
		if !k.Plugins.IsLoaded("input") {
			return "", core.ErrDialogCancelled
		}
		return rt.input.RunDialog(callCtx, box)
	})
	rt.paste = extensions.NewPasteExtension(initialCfg, k.Hooks, s, rt.agent, ui)
	rt.md = tui.NewMarkdownExtension(k.Hooks, ui)
	rt.progress = tui.NewProgressExtension(initialCfg, k.Hooks, s, rt.client, rt.input, ui)
	rt.statusline = extensions.NewStatuslineExtension(initialCfg, k.Hooks, ui)
	rt.plugins = extensions.NewPluginsExtension(initialCfg, k.Hooks, k.Commands, k.Plugins, k, rt.agent, ui, rt.skills)
	rt.github = extensions.NewGitHubExtension(k.Hooks, ui)
	rt.session = session.NewSessionExtension(initialCfg, k.Hooks, k.Commands, k, s, rt.input, ui)
	rt.session.DisableForward = true
	rt.steer = session.NewSteerExtension(initialCfg, k.Hooks, k.Commands, k, s, rt.agent, rt.input, rt.session, ui)
	rt.cmds.Header = rt.header
}

func (rt *bundledRuntime) initPlugins(initialCfg *core.Config) {
	k, s, ui := rt.kernel, rt.store, rt.ui
	rt.acp = acp.NewExtension(initialCfg, k.Hooks, k.Commands, k, s, rt.session, ui)
	rt.pipe = pipe.NewExtension(initialCfg, k.Hooks, k.Commands, k, s, rt.session, ui)
	rt.goal = goal.NewExtension(initialCfg, k.Hooks, k, s, rt.agent, rt.input, rt.wait, rt.steer, ui)
	rt.transcript = transcript.NewExtension(initialCfg, k.Hooks, s, rt.input, ui)
	rt.image = image.NewExtension(initialCfg, k.Hooks, s, rt.agent, rt.client, ui)
	rt.heal = heal.NewExtension(initialCfg, k.Hooks, rt.client)
	rt.stats = stats.NewExtension(initialCfg, k.Hooks, ui)
	rt.tips = tips.NewExtension(initialCfg, k.Hooks, k.Plugins, ui)
	rt.update = update.NewExtension(initialCfg, k.Hooks, k, s, rt.agent, rt.input, ui)
	rt.voice = voice.NewExtension(initialCfg, k.Hooks, k, rt.agent, rt.input, ui)
	rt.websearch = websearch.NewExtension(initialCfg, k.Hooks, rt.tools, ui)
	rt.router = router.NewExtension(initialCfg, k.Hooks, k, rt.agent, rt.tools, rt.input, ui)
	rt.review = review.NewExtension(initialCfg, k.Hooks, k, s, rt.agent, rt.client, rt.tools, rt.input, ui)
	rt.review.TerminalCwdFunc = rt.mgr.SessionCwd
	rt.review.TerminalBusyFunc = func() bool { return rt.mgr.RunningCount() > 0 }
}

func (rt *bundledRuntime) wireLifecycle(cancel context.CancelFunc, cleanExit *atomic.Bool) {
	rt.cmds.ExitFunc = func() {
		cleanExit.Store(true)
		cancel()
	}
	rt.cwd.ReloadFunc = func(_ context.Context) error {
		if err := rt.kernel.Configure(nil); err != nil {
			return err
		}
		sessions := rt.mgr.RunningSessions()
		rt.mgr.ResetSession()
		if len(sessions) > 0 {
			ids := make([]string, len(sessions))
			for i, s := range sessions {
				ids[i] = strconv.Itoa(s.Session)
			}
			rt.ui.Write(fmt.Sprintf("Geschlossene Terminal-Sessions: %s\n", strings.Join(ids, ", ")), core.WriteOptions{Color: "muted"})
		}
		return nil
	}

	registerPluginReloadHook(rt.kernel)
	rt.kernel.Hooks.After(core.HookKernelConfigure, -50, func(_ *core.Call) error {
		if rt.kernel.Config != nil {
			rt.syncConfig(rt.kernel.Config)
		}
		return nil
	})
	registerFallbackOutputHooks(rt.kernel, rt.store, rt.agent, rt.ui)
}

func (rt *bundledRuntime) syncConfig(cfg *core.Config) {
	rt.client.Config = cfg
	rt.params.Config = cfg
	rt.reasoning.Config = cfg
	rt.cache.Config = cfg
	rt.model.Config = cfg
	rt.store.Config = cfg
	rt.agent.Config = cfg
	rt.cwd.Config = cfg
	rt.branch.Config = cfg
	rt.usage.Config = cfg
	rt.usage.SyncConfig()
	rt.today.Config = cfg
	rt.cmds.Config = cfg
	rt.trust.Config = cfg
	rt.context.Config = cfg
	rt.skills.Config = cfg
	rt.compact.Config = cfg
	rt.header.Config = cfg
	rt.info.Config = cfg
	rt.input.Config = cfg
	rt.paste.Config = cfg
	rt.progress.Config = cfg
	rt.statusline.Config = cfg
	rt.plugins.Config = cfg
	rt.session.Config = cfg
	rt.steer.Config = cfg
	rt.acp.Config = cfg
	rt.pipe.Config = cfg
	rt.goal.Config = cfg
	rt.transcript.Config = cfg
	rt.image.Config = cfg
	rt.heal.Config = cfg
	rt.stats.SetConfig(cfg)
	rt.tips.Config = cfg
	rt.update.Config = cfg
	rt.voice.Config = cfg
	rt.router.Config = cfg
	rt.router.Sync()
	rt.review.Config = cfg
	rt.review.Sync()
	rt.mgr.SetDir(cfg.Cwd)
}

func (rt *bundledRuntime) registerBundledPlugins() {
	reg := rt.kernel.Plugins
	for _, p := range []core.Plugin{
		terminal.Plugin(rt.mgr, rt.ui),
		rt.bg.Plugin(),
		rt.params.Plugin(),
		rt.reasoning.Plugin(),
		rt.cache.Plugin(),
		rt.model.Plugin(),
		rt.store.Plugin(),
		rt.agent.Plugin(),
		rt.cwd.Plugin(),
		rt.branch.Plugin(),
		rt.usage.Plugin(),
		rt.today.Plugin(),
		rt.title.Plugin(),
		rt.wait.Plugin(),
		rt.cmds.Plugin(),
		rt.trust.Plugin(),
		rt.context.Plugin(),
		rt.skills.Plugin(),
		rt.compact.Plugin(),
		rt.header.Plugin(),
		rt.info.Plugin(),
		rt.input.Plugin(),
		rt.paste.Plugin(),
		rt.md.Plugin(),
		rt.progress.Plugin(),
		rt.statusline.Plugin(),
		rt.plugins.Plugin(),
		rt.github.Plugin(),
		rt.steer.Plugin(),
		rt.session.Plugin(),
		rt.acp.Plugin(),
		rt.pipe.Plugin(),
		rt.goal.Plugin(),
		rt.transcript.Plugin(),
		rt.image.Plugin(),
		rt.heal.Plugin(),
		rt.stats.Plugin(),
		rt.tips.Plugin(),
		rt.update.Plugin(),
		rt.websearch.Plugin(),
		rt.voice.Plugin(),
		anthropic.Plugin(),
		gemini.Plugin(),
		codex.Plugin(),
		kimi.Plugin(),
		rt.router.Plugin(),
		rt.review.Plugin(),
	} {
		reg.RegisterBundled(p)
	}
}

func (rt *bundledRuntime) close() {
	rt.ui.ResetBottomBar()
	rt.voice.Stop()
	rt.update.Stop()
	rt.goal.Stop()
	rt.steer.Stop()
	rt.wait.Stop()
	rt.store.End()
	rt.session.Close()
	rt.bg.Stop()
	rt.mgr.CloseAll()
}
