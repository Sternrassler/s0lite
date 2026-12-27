package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/plugins/acp"
	"github.com/Sternrassler/s0lite/internal/plugins/anthropic"
	"github.com/Sternrassler/s0lite/internal/plugins/codex"
	"github.com/Sternrassler/s0lite/internal/plugins/gemini"
	"github.com/Sternrassler/s0lite/internal/plugins/goal"
	"github.com/Sternrassler/s0lite/internal/plugins/heal"
	"github.com/Sternrassler/s0lite/internal/plugins/image"
	"github.com/Sternrassler/s0lite/internal/plugins/kimi"
	mcpplugin "github.com/Sternrassler/s0lite/internal/plugins/mcp"
	"github.com/Sternrassler/s0lite/internal/plugins/memory"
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

func watchSignalCancel(ctx context.Context, sigCh <-chan os.Signal, stopSignal func()) (context.Context, context.CancelFunc, *atomic.Bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(ctx)
	interrupted := &atomic.Bool{}
	if sigCh != nil {
		go func() {
			select {
			case _, ok := <-sigCh:
				if ok {
					interrupted.Store(true)
					if stopSignal != nil {
						stopSignal()
					}
					cancel()
				}
			case <-runCtx.Done():
			}
		}()
	}
	return runCtx, cancel, interrupted
}

func forwardTargetSession(ctx context.Context, opts launchOptions, ui *core.UI) (bool, int) {
	targetSession := ""
	if !opts.isolated {
		if opts.sessionSet {
			targetSession = opts.sessionID
		} else if len(opts.rest) > 0 {
			targetSession = strings.TrimSpace(os.Getenv("S0LITE_SESSION"))
		}
	}
	if targetSession == "" {
		return false, 0
	}
	if len(opts.rest) == 0 {
		ui.Fail(errors.New("--session=<id> erfordert einen Befehl"))
		return true, 1
	}
	code, fwdErr := extensions.ForwardSessionCommand(ctx, targetSession, opts.rest, ui)
	if fwdErr != nil {
		ui.Fail(fwdErr)
		if code == 0 {
			return true, 1
		}
		return true, code
	}
	return true, code
}

func initIsolatedConfig(store *chat.Store, isolated bool, runArgv []string, hooks *core.HookRegistry) (*core.Config, error) {
	if !isolated || isResumeWithID(runArgv) || isStandaloneInfoFlag(runArgv) {
		return nil, nil
	}
	if err := store.SetIsolated(true); err != nil {
		return nil, err
	}
	cfg, err := core.NewConfigWithHooks("", store.Dir(), hooks)
	if err != nil {
		return nil, err
	}
	store.Config = cfg
	return cfg, nil
}

func startMemoryAndMCP(initialCfg *core.Config, kernel *core.Kernel, mgr *terminal.Manager, toolsReg *tools.Registry, ui *core.UI) func() {
	mcpExt := mcpplugin.NewExtension(initialCfg, kernel.Hooks, kernel.Commands, ui)
	memCwd, _ := os.Getwd()
	memCoreCfg := initialCfg
	if memCoreCfg == nil {
		var cfgErr error
		memCoreCfg, cfgErr = core.NewConfigWithHooks(memCwd, "", kernel.Hooks)
		if cfgErr != nil {
			_, stderr := ui.Writers()
			fmt.Fprintf(stderr, "Warnung: Memory-Konfiguration konnte nicht geladen werden: %v\n", cfgErr)
		}
	}
	memCfg := memory.LoadConfig(memCoreCfg, memCwd)
	memExt := memory.NewExtension(memCfg, mcpExt, ui, os.Getenv("S0LITE_ISOLATE") == "1")
	memExt.Reserve()
	memExt.RegisterCommand(kernel.Commands)
	if err := mcpExt.Start(); err != nil {
		_, stderr := ui.Writers()
		fmt.Fprintf(stderr, "Warnung: MCP-Bridge konnte nicht gestartet werden: %v\n", err)
	}
	if err := memExt.Start(context.Background()); err != nil {
		_, stderr := ui.Writers()
		fmt.Fprintf(stderr, "Warnung: Memory-Adapter konnte nicht gestartet werden: %v\n", err)
	} else {
		memExt.CwdFunc = func() string {
			if d, ok := mgr.SessionCwd(0); ok && d != "" {
				return d
			}
			return memCwd
		}
		memExt.RegisterTools(toolsReg)
		memExt.RegisterHooks(kernel.Hooks)
	}
	return func() {
		_ = memExt.Close()
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer closeCancel()
		_ = mcpExt.Close(closeCtx)
	}
}

func registerPluginReloadHook(kernel *core.Kernel) {
	var loadedPluginsMu sync.Mutex
	lastLoadedPluginsKey := "__init__"
	kernel.Hooks.After("kernel.configure", -80, func(_ *core.Call) error {
		loaded := kernel.Plugins.Loaded()
		names := make([]string, len(loaded))
		for i, p := range loaded {
			names[i] = p.Name
		}
		curKey := strings.Join(names, "\n")

		loadedPluginsMu.Lock()
		changed := curKey != lastLoadedPluginsKey
		if changed {
			lastLoadedPluginsKey = curKey
		}
		loadedPluginsMu.Unlock()

		if changed && kernel.Config != nil {
			return kernel.Config.Reload()
		}
		return nil
	})
}

type fallbackStreamBuffer struct {
	mu          sync.Mutex
	buf         strings.Builder
	wasStreamed bool
	endedNL     bool
}

func (f *fallbackStreamBuffer) append(chunk string) {
	if cleaned := core.SanitizeTerminalText(chunk); cleaned != "" {
		f.mu.Lock()
		f.buf.WriteString(cleaned)
		f.wasStreamed = true
		f.endedNL = strings.HasSuffix(cleaned, "\n")
		f.mu.Unlock()
	}
}

func (f *fallbackStreamBuffer) take() (partial string, wasStreamed, endedNL bool) {
	f.mu.Lock()
	partial = f.buf.String()
	wasStreamed = f.wasStreamed
	endedNL = f.endedNL
	f.buf.Reset()
	f.wasStreamed = false
	f.endedNL = false
	f.mu.Unlock()
	return partial, wasStreamed, endedNL
}

func (f *fallbackStreamBuffer) handleState(ui *core.UI, c *core.Call) {
	state, _ := c.Args[0].(string)
	switch state {
	case "retry":
		partial, wasStreamed, endedNL := f.take()
		resetStreamedOnRetry(ui, partial, wasStreamed, endedNL)
		var attempt, maxAttempts int
		if len(c.Args) > 1 {
			attempt, _ = c.Args[1].(int)
		}
		if len(c.Args) > 2 {
			maxAttempts, _ = c.Args[2].(int)
		}
		if attempt > 0 && maxAttempts > 0 {
			ui.Write(fmt.Sprintf("Verbindung unterbrochen, neuer Versuch (%d/%d)\n", attempt, maxAttempts), core.WriteOptions{Color: "warning"})
		} else {
			ui.Write("Verbindung unterbrochen, neuer Versuch\n", core.WriteOptions{Color: "warning"})
		}
	case "":
		_, wasStreamed, endedNL := f.take()
		if wasStreamed && !endedNL {
			ui.Write("\n", core.WriteOptions{})
		}
	}
}

func (f *fallbackStreamBuffer) handleSay(ui *core.UI, store *chat.Store, progressLoaded bool, text string) {
	if !progressLoaded {
		_, wasStreamed, endedNL := f.take()
		if text != "" {
			if wasStreamed {
				if !endedNL && !strings.HasSuffix(text, "\n") {
					ui.Write("\n", core.WriteOptions{})
				}
			} else {
				ui.Write(strings.TrimRight(text, "\n")+"\n", core.WriteOptions{})
			}
		}
	}
	if text != "" {
		if err := store.AppendScrollback("out", strings.TrimRight(text, "\n")+"\n"); err != nil {
			ui.Fail(err)
		}
	}
}

func registerFallbackOutputHooks(kernel *core.Kernel, store *chat.Store, ag *agent.Agent, ui *core.UI) {
	// Minimaler Fallback-Writer für Streaming/Retry/Antwortausgabe, ausschließlich
	// aktiv wenn das gebündelte Plugin "progress" deaktiviert oder nicht geladen ist.
	// Bei aktivem Plugin "progress" übernimmt ProgressExtension (inkl. #13-Skip via progress.begin).
	var stream fallbackStreamBuffer

	kernel.Hooks.After("agent.stream", 20, func(c *core.Call) error {
		if isPluginLoaded(kernel.Plugins, "progress") || c == nil || len(c.Args) == 0 {
			return nil
		}
		chunk, _ := c.Args[0].(string)
		if chunk == "" {
			return nil
		}
		stream.append(chunk)
		ui.Write(chunk, core.WriteOptions{})
		return nil
	})

	kernel.Hooks.After("agent.state", 20, func(c *core.Call) error {
		if isPluginLoaded(kernel.Plugins, "progress") || c == nil || len(c.Args) == 0 {
			return nil
		}
		stream.handleState(ui, c)
		return nil
	})

	kernel.Hooks.After("agent.say", 10, func(c *core.Call) error {
		var text string
		if c != nil && len(c.Args) > 0 {
			text, _ = c.Args[0].(string)
		}
		stream.handleSay(ui, store, isPluginLoaded(kernel.Plugins, "progress"), text)
		return nil
	})

	kernel.Hooks.After("agent.turn", 50, func(c *core.Call) error {
		if c != nil && c.Err != nil && !errors.Is(c.Err, context.Canceled) && !errors.Is(c.Err, extensions.ErrPaused) {
			if err := store.AppendScrollback("err", c.Err.Error()); err != nil {
				ui.Fail(err)
			}
		}
		return nil
	})

	kernel.Hooks.After("kernel.message", 0, func(c *core.Call) error {
		if c == nil || c.Err != nil || len(c.Args) == 0 {
			return nil
		}
		text, _ := c.Args[0].(string)
		if strings.TrimSpace(text) == "" {
			return nil
		}
		return ag.Turn(c.Context, text)
	})
}

func finalizeExecutionExit(ui *core.UI, store *chat.Store, code int, err error, interrupted, cleanExit bool) int {
	ui.ResetBottomBar()
	if interrupted {
		store.End()
		store.Farewell()
		return 130
	}
	if cleanExit {
		store.End()
		store.Farewell()
		return 0
	}
	if err != nil {
		ui.Fail(err)
		if code == 0 {
			return 1
		}
		return code
	}
	if code == 0 {
		store.End()
		store.Farewell()
	}
	return code
}

func executeWithSignalStop(
	ctx context.Context,
	argv []string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	sigCh <-chan os.Signal,
	stopSignal func(),
	hooks *core.HookRegistry,
	cmds *core.CommandRegistry,
	plugins *core.PluginRegistry,
) int {
	runCtx, cancel, interrupted := watchSignalCancel(ctx, sigCh, stopSignal)
	defer cancel()

	ui := core.NewUI(stdin, stdout, stderr, nil)
	launchOpts, argErr := parseLaunchArgs(argv)
	if argErr != nil {
		ui.Fail(argErr)
		return 1
	}
	if handled, exitCode := forwardTargetSession(runCtx, launchOpts, ui); handled {
		return exitCode
	}

	if hooks == nil {
		hooks = core.Hooks
	}
	ui.Hooks = hooks
	if cmds == nil {
		cmds = core.Commands
	}
	if plugins == nil {
		plugins = core.Plugins
	}
	if hooks != core.Hooks {
		llm.Presets.RegisterHooks(hooks)
	}

	runArgv := launchOpts.rest
	store := chat.NewStore(nil, hooks, cmds, ui)
	initialCfg, cfgErr := initIsolatedConfig(store, launchOpts.isolated, runArgv, hooks)
	if cfgErr != nil {
		ui.Fail(cfgErr)
		return 1
	}

	kernel := core.NewKernel(initialCfg, hooks, cmds, plugins, ui)
	llmClient := llm.NewClient(initialCfg, kernel.Hooks, nil)
	mgr := terminal.NewManager(kernel.Hooks, ui)
	configureTerminalSpill(mgr, initialCfg, ui)
	toolsReg := tools.NewRegistry(kernel.Hooks)
	registerTerminalTool(toolsReg, mgr, kernel)

	ag := agent.NewAgent(store, llmClient, toolsReg, kernel.Hooks, kernel.Commands, initialCfg)
	bg := extensions.NewBackgroundExtension(mgr, kernel.Hooks, kernel, ui)
	paramsExt := extensions.NewParamsExtension(initialCfg, kernel.Hooks, ui)
	reasoningExt := extensions.NewReasoningExtension(initialCfg, kernel.Hooks, ui)
	cacheExt := extensions.NewCacheExtension(initialCfg, kernel.Hooks)
	modelExt := extensions.NewModelExtension(initialCfg, kernel.Hooks, llmClient, ui)
	cwdExt := extensions.NewCwdExtension(initialCfg, kernel.Hooks, kernel, store, ui)
	branchExt := extensions.NewBranchExtension(initialCfg, kernel.Hooks)
	usageExt := extensions.NewUsageExtension(initialCfg, kernel.Hooks, store)
	todayExt := extensions.NewTodayExtension(initialCfg, kernel.Hooks)
	titleExt := extensions.NewTitleExtension(store, ui)
	waitExt := extensions.NewWaitExtension(kernel.Hooks, kernel, ag, ui)
	cmdsExt := extensions.NewCommandsExtension(initialCfg, kernel.Hooks, kernel.Commands, kernel, store, ag, ui)
	trustExt := extensions.NewTrustExtension(initialCfg, kernel.Hooks, kernel.Commands, kernel, store, ag, ui)
	trustExt.OrigArgs = append([]string(nil), argv...)
	contextExt := extensions.NewContextExtension(initialCfg, kernel.Hooks)
	skillsExt := extensions.NewSkillsExtension(initialCfg, kernel.Hooks, kernel.Plugins)
	compactExt := extensions.NewCompactExtension(initialCfg, kernel.Hooks, store, llmClient, ag, ui, contextExt, skillsExt)
	headerExt := extensions.NewHeaderExtension(initialCfg, kernel.Hooks, kernel.Plugins, ui, contextExt, skillsExt)
	infoExt := extensions.NewInfoExtension(initialCfg, kernel.Hooks, kernel.Plugins, store, llmClient, ui, headerExt, contextExt, skillsExt, modelExt)
	inputExt := extensions.NewInputExtension(initialCfg, kernel.Hooks, kernel.Commands, kernel, store, ui)
	ui.SetAskingFunc(func() bool {
		if !isPluginLoaded(kernel.Plugins, "input") {
			return false
		}
		return inputExt.Asking()
	})
	ui.SetRunDialogFunc(func(callCtx context.Context, box *core.DialogBox) (string, error) {
		if !isPluginLoaded(kernel.Plugins, "input") {
			return "", core.ErrDialogCancelled
		}
		return inputExt.RunDialog(callCtx, box)
	})
	pasteExt := extensions.NewPasteExtension(initialCfg, kernel.Hooks, store, ag, ui)
	mdExt := extensions.NewMarkdownExtension(kernel.Hooks, ui)
	progressExt := extensions.NewProgressExtension(initialCfg, kernel.Hooks, store, llmClient, inputExt, ui)
	statuslineExt := extensions.NewStatuslineExtension(initialCfg, kernel.Hooks, ui)
	pluginsExt := extensions.NewPluginsExtension(initialCfg, kernel.Hooks, kernel.Commands, kernel.Plugins, kernel, ag, ui, skillsExt)
	githubExt := extensions.NewGitHubExtension(kernel.Hooks, ui)
	sessionExt := extensions.NewSessionExtension(initialCfg, kernel.Hooks, kernel.Commands, kernel, store, inputExt, ui)
	sessionExt.DisableForward = true
	steerExt := extensions.NewSteerExtension(initialCfg, kernel.Hooks, kernel.Commands, kernel, store, ag, inputExt, sessionExt, ui)
	acpExt := acp.NewExtension(initialCfg, kernel.Hooks, kernel.Commands, kernel, store, sessionExt, ui)
	pipeExt := pipe.NewExtension(initialCfg, kernel.Hooks, kernel.Commands, kernel, store, sessionExt, ui)
	goalExt := goal.NewExtension(initialCfg, kernel.Hooks, kernel, store, ag, inputExt, waitExt, steerExt, ui)
	transcriptExt := transcript.NewExtension(initialCfg, kernel.Hooks, store, inputExt, ui)
	imageExt := image.NewExtension(initialCfg, kernel.Hooks, store, ag, llmClient, ui)
	healExt := heal.NewExtension(initialCfg, kernel.Hooks, llmClient)
	statsExt := stats.NewExtension(initialCfg, kernel.Hooks, ui)
	tipsExt := tips.NewExtension(initialCfg, kernel.Hooks, kernel.Plugins, ui)
	updateExt := update.NewExtension(initialCfg, kernel.Hooks, kernel, store, ag, inputExt, ui)
	voiceExt := voice.NewExtension(initialCfg, kernel.Hooks, kernel, ag, inputExt, ui)
	websearchExt := websearch.NewExtension(initialCfg, kernel.Hooks, toolsReg, ui)
	routerExt := router.NewExtension(initialCfg, kernel.Hooks, kernel, ag, toolsReg, inputExt, ui)
	reviewExt := review.NewExtension(initialCfg, kernel.Hooks, kernel, store, ag, llmClient, toolsReg, inputExt, ui)
	reviewExt.TerminalCwdFunc = mgr.SessionCwd
	reviewExt.TerminalBusyFunc = func() bool { return mgr.RunningCount() > 0 }
	defer startMemoryAndMCP(initialCfg, kernel, mgr, toolsReg, ui)()
	cmdsExt.Header = headerExt

	var cleanExit atomic.Bool
	cmdsExt.ExitFunc = func() {
		cleanExit.Store(true)
		cancel()
	}
	cwdExt.ReloadFunc = func(_ context.Context) error {
		if err := kernel.Configure(nil); err != nil {
			return err
		}
		sessions := mgr.RunningSessions()
		mgr.ResetSession()
		if len(sessions) > 0 {
			ids := make([]string, len(sessions))
			for i, s := range sessions {
				ids[i] = strconv.Itoa(s.Session)
			}
			ui.Write(fmt.Sprintf("Geschlossene Terminal-Sessions: %s\n", strings.Join(ids, ", ")), core.WriteOptions{Color: "muted"})
		}
		return nil
	}

	registerPluginReloadHook(kernel)
	kernel.Hooks.After("kernel.configure", -50, func(_ *core.Call) error {
		if kernel.Config != nil {
			llmClient.Config = kernel.Config
			paramsExt.Config = kernel.Config
			reasoningExt.Config = kernel.Config
			cacheExt.Config = kernel.Config
			modelExt.Config = kernel.Config
			store.Config = kernel.Config
			ag.Config = kernel.Config
			cwdExt.Config = kernel.Config
			branchExt.Config = kernel.Config
			usageExt.Config = kernel.Config
			usageExt.SyncConfig()
			todayExt.Config = kernel.Config
			cmdsExt.Config = kernel.Config
			trustExt.Config = kernel.Config
			contextExt.Config = kernel.Config
			skillsExt.Config = kernel.Config
			compactExt.Config = kernel.Config
			headerExt.Config = kernel.Config
			infoExt.Config = kernel.Config
			inputExt.Config = kernel.Config
			pasteExt.Config = kernel.Config
			progressExt.Config = kernel.Config
			statuslineExt.Config = kernel.Config
			pluginsExt.Config = kernel.Config
			sessionExt.Config = kernel.Config
			steerExt.Config = kernel.Config
			acpExt.Config = kernel.Config
			pipeExt.Config = kernel.Config
			goalExt.Config = kernel.Config
			transcriptExt.Config = kernel.Config
			imageExt.Config = kernel.Config
			healExt.Config = kernel.Config
			statsExt.SetConfig(kernel.Config)
			tipsExt.Config = kernel.Config
			updateExt.Config = kernel.Config
			voiceExt.Config = kernel.Config
			routerExt.Config = kernel.Config
			routerExt.Sync()
			reviewExt.Config = kernel.Config
			reviewExt.Sync()
			mgr.SetDir(kernel.Config.Cwd)
		}
		return nil
	})

	registerFallbackOutputHooks(kernel, store, ag, ui)

	kernel.Plugins.RegisterBundled(terminal.Plugin(mgr, ui))
	kernel.Plugins.RegisterBundled(bg.Plugin())
	kernel.Plugins.RegisterBundled(paramsExt.Plugin())
	kernel.Plugins.RegisterBundled(reasoningExt.Plugin())
	kernel.Plugins.RegisterBundled(cacheExt.Plugin())
	kernel.Plugins.RegisterBundled(modelExt.Plugin())
	kernel.Plugins.RegisterBundled(store.Plugin())
	kernel.Plugins.RegisterBundled(ag.Plugin())
	kernel.Plugins.RegisterBundled(cwdExt.Plugin())
	kernel.Plugins.RegisterBundled(branchExt.Plugin())
	kernel.Plugins.RegisterBundled(usageExt.Plugin())
	kernel.Plugins.RegisterBundled(todayExt.Plugin())
	kernel.Plugins.RegisterBundled(titleExt.Plugin())
	kernel.Plugins.RegisterBundled(waitExt.Plugin())
	kernel.Plugins.RegisterBundled(cmdsExt.Plugin())
	kernel.Plugins.RegisterBundled(trustExt.Plugin())
	kernel.Plugins.RegisterBundled(contextExt.Plugin())
	kernel.Plugins.RegisterBundled(skillsExt.Plugin())
	kernel.Plugins.RegisterBundled(compactExt.Plugin())
	kernel.Plugins.RegisterBundled(headerExt.Plugin())
	kernel.Plugins.RegisterBundled(infoExt.Plugin())
	kernel.Plugins.RegisterBundled(inputExt.Plugin())
	kernel.Plugins.RegisterBundled(pasteExt.Plugin())
	kernel.Plugins.RegisterBundled(mdExt.Plugin())
	kernel.Plugins.RegisterBundled(progressExt.Plugin())
	kernel.Plugins.RegisterBundled(statuslineExt.Plugin())
	kernel.Plugins.RegisterBundled(pluginsExt.Plugin())
	kernel.Plugins.RegisterBundled(githubExt.Plugin())
	kernel.Plugins.RegisterBundled(steerExt.Plugin())
	kernel.Plugins.RegisterBundled(sessionExt.Plugin())
	kernel.Plugins.RegisterBundled(acpExt.Plugin())
	kernel.Plugins.RegisterBundled(pipeExt.Plugin())
	kernel.Plugins.RegisterBundled(goalExt.Plugin())
	kernel.Plugins.RegisterBundled(transcriptExt.Plugin())
	kernel.Plugins.RegisterBundled(imageExt.Plugin())
	kernel.Plugins.RegisterBundled(healExt.Plugin())
	kernel.Plugins.RegisterBundled(statsExt.Plugin())
	kernel.Plugins.RegisterBundled(tipsExt.Plugin())
	kernel.Plugins.RegisterBundled(updateExt.Plugin())
	kernel.Plugins.RegisterBundled(websearchExt.Plugin())
	kernel.Plugins.RegisterBundled(voiceExt.Plugin())
	kernel.Plugins.RegisterBundled(anthropic.Plugin())
	kernel.Plugins.RegisterBundled(gemini.Plugin())
	kernel.Plugins.RegisterBundled(codex.Plugin())
	kernel.Plugins.RegisterBundled(kimi.Plugin())
	kernel.Plugins.RegisterBundled(routerExt.Plugin())
	kernel.Plugins.RegisterBundled(reviewExt.Plugin())

	defer func() {
		ui.ResetBottomBar()
		voiceExt.Stop()
		updateExt.Stop()
		goalExt.Stop()
		steerExt.Stop()
		waitExt.Stop()
		store.End()
		sessionExt.Close()
		bg.Stop()
		mgr.CloseAll()
	}()

	code, err := kernel.Run(runCtx, runArgv)
	if err == nil && code == 0 && !interrupted.Load() && !cleanExit.Load() && shouldEnterSessionAfterCLI(runArgv) {
		if sessErr := kernel.Session(runCtx); sessErr != nil {
			if errors.Is(sessErr, context.Canceled) {
				code = 130
			} else {
				code = 1
			}
			err = sessErr
		}
	}

	return finalizeExecutionExit(ui, store, code, err, interrupted.Load(), cleanExit.Load())
}

func executeWithRegistries(
	ctx context.Context,
	argv []string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	sigCh <-chan os.Signal,
	hooks *core.HookRegistry,
	cmds *core.CommandRegistry,
	plugins *core.PluginRegistry,
) int {
	return executeWithSignalStop(ctx, argv, stdin, stdout, stderr, sigCh, nil, hooks, cmds, plugins)
}

func main() {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)

	code := executeWithSignalStop(
		context.Background(),
		os.Args[1:],
		os.Stdin,
		os.Stdout,
		os.Stderr,
		sigCh,
		func() { signal.Stop(sigCh) },
		core.Hooks,
		core.Commands,
		core.Plugins,
	)
	signal.Stop(sigCh)
	os.Exit(code)
}
