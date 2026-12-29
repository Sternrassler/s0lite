package main

import (
	"context"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions/session"
	mcpplugin "github.com/Sternrassler/s0lite/internal/plugins/mcp"
	"github.com/Sternrassler/s0lite/internal/plugins/memory"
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
	code, fwdErr := session.ForwardSessionCommand(ctx, targetSession, opts.rest, ui)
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

func startMemoryAndMCP(initialCfg *core.Config, kernel *core.Kernel, store *chat.Store, mgr *terminal.Manager, toolsReg *tools.Registry, ui *core.UI) func() {
	mcpExt := mcpplugin.NewExtension(initialCfg, kernel.Hooks, kernel.Commands, ui)
	memCwd, _ := os.Getwd()
	memCoreCfg := initialCfg
	if memCoreCfg == nil {
		var cfgErr error
		memCoreCfg, cfgErr = core.NewConfigWithHooks(memCwd, "", kernel.Hooks)
		if cfgErr != nil {
			_, stderr := ui.Writers()
			_, _ = fmt.Fprintf(stderr, "Warnung: Memory-Konfiguration konnte nicht geladen werden: %v\n", cfgErr)
		}
	}
	memCfg := memory.LoadConfig(memCoreCfg, memCwd)
	memExt := memory.NewExtension(memCfg, mcpExt, ui, os.Getenv("S0LITE_ISOLATE") == "1")
	memExt.Reserve()
	memExt.RegisterCommand(kernel.Commands)
	if err := mcpExt.Start(); err != nil {
		_, stderr := ui.Writers()
		_, _ = fmt.Fprintf(stderr, "Warnung: MCP-Bridge konnte nicht gestartet werden: %v\n", err)
	}
	if err := memExt.Start(context.Background()); err != nil {
		_, stderr := ui.Writers()
		_, _ = fmt.Fprintf(stderr, "Warnung: Memory-Adapter konnte nicht gestartet werden: %v\n", err)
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
	var sessionToolCalls atomic.Int64
	kernel.Hooks.After(core.HookToolsExecute, 0, func(_ *core.Call) error {
		sessionToolCalls.Add(1)
		return nil
	})
	return func() {
		if memExt.Config.Enabled && memExt.Config.SessionSummary {
			sumTimeout := time.Duration(memExt.Config.TimeoutSeconds) * time.Second
			if sumTimeout <= 0 || sumTimeout > 5*time.Second {
				sumTimeout = 5 * time.Second
			}
			sumCtx, sumCancel := context.WithTimeout(context.Background(), sumTimeout)
			defer sumCancel()
			if _, err := memExt.RecordSessionSummary(sumCtx, store.ID(), store.Title(), int(sessionToolCalls.Load()), time.Now().UTC()); err != nil {
				_, stderr := ui.Writers()
				_, _ = fmt.Fprintf(stderr, "Warnung: Memory-Session-Summary konnte nicht gespeichert werden: %v\n", err)
			}
		}
		_ = memExt.Close()
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer closeCancel()
		_ = mcpExt.Close(closeCtx)
	}
}

func registerPluginReloadHook(kernel *core.Kernel) {
	var loadedPluginsMu sync.Mutex
	lastLoadedPluginsKey := "__init__"
	kernel.Hooks.After(core.HookKernelConfigure, -80, func(_ *core.Call) error {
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
	if cleaned := termtext.SanitizeTerminalText(chunk); cleaned != "" {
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
		f.writeFallbackSay(ui, text)
	}
	if text != "" {
		if err := store.AppendScrollback("out", strings.TrimRight(text, "\n")+"\n"); err != nil {
			ui.Fail(err)
		}
	}
}

func (f *fallbackStreamBuffer) writeFallbackSay(ui *core.UI, text string) {
	_, wasStreamed, endedNL := f.take()
	if text == "" {
		return
	}
	if !wasStreamed {
		ui.Write(strings.TrimRight(text, "\n")+"\n", core.WriteOptions{})
		return
	}
	if !endedNL && !strings.HasSuffix(text, "\n") {
		ui.Write("\n", core.WriteOptions{})
	}
}

func registerFallbackOutputHooks(kernel *core.Kernel, store *chat.Store, ag *agent.Agent, ui *core.UI) {
	// Minimaler Fallback-Writer für Streaming/Retry/Antwortausgabe, ausschließlich
	// aktiv wenn das gebündelte Plugin "progress" deaktiviert oder nicht geladen ist.
	// Bei aktivem Plugin "progress" übernimmt ProgressExtension (inkl. #13-Skip via progress.begin).
	var stream fallbackStreamBuffer

	kernel.Hooks.After(core.HookAgentStream, 20, func(c *core.Call) error {
		if kernel.Plugins.IsLoaded("progress") || c == nil || len(c.Args) == 0 {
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

	kernel.Hooks.After(core.HookAgentState, 20, func(c *core.Call) error {
		if kernel.Plugins.IsLoaded("progress") || c == nil || len(c.Args) == 0 {
			return nil
		}
		stream.handleState(ui, c)
		return nil
	})

	kernel.Hooks.After(core.HookAgentSay, 10, func(c *core.Call) error {
		var text string
		if c != nil && len(c.Args) > 0 {
			text, _ = c.Args[0].(string)
		}
		stream.handleSay(ui, store, kernel.Plugins.IsLoaded("progress"), text)
		return nil
	})

	kernel.Hooks.After(core.HookAgentTurn, 50, func(c *core.Call) error {
		if c != nil && c.Err != nil && !errors.Is(c.Err, context.Canceled) && !errors.Is(c.Err, core.ErrPaused) {
			if err := store.AppendScrollback("err", c.Err.Error()); err != nil {
				ui.Fail(err)
			}
		}
		return nil
	})

	kernel.Hooks.After(core.HookKernelMessage, 0, func(c *core.Call) error {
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
		hooks = core.NewHookRegistry()
	}
	ui.Hooks = hooks
	if cmds == nil {
		cmds = core.NewCommandRegistry()
	}
	if plugins == nil {
		plugins = core.NewPluginRegistry()
	}

	runArgv := launchOpts.rest
	store := chat.NewStore(nil, hooks, cmds, ui)
	initialCfg, cfgErr := initIsolatedConfig(store, launchOpts.isolated, runArgv, hooks)
	if cfgErr != nil {
		ui.Fail(cfgErr)
		return 1
	}

	kernel := core.NewKernel(initialCfg, hooks, cmds, plugins, ui)
	rt := newBundledRuntime(initialCfg, kernel, store, ui, argv)
	if launchOpts.maxStepsSet {
		if launchOpts.maxSteps <= 0 {
			rt.agent.MaxSteps = -1
		} else {
			rt.agent.MaxSteps = launchOpts.maxSteps
		}
	}
	defer startMemoryAndMCP(initialCfg, kernel, store, rt.mgr, rt.tools, ui)()

	var cleanExit atomic.Bool
	rt.wireLifecycle(cancel, &cleanExit)
	rt.registerBundledPlugins()
	defer rt.close()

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
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	signal.Stop(sigCh)
	os.Exit(code)
}
