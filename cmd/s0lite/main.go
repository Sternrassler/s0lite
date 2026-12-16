package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Sternrassler/s0lite/assets"
	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/terminal"
	"github.com/Sternrassler/s0lite/internal/tools"
)

func parseLaunchArgs(argv []string) (isolated bool, rest []string) {
	i := 0
	for i < len(argv) {
		if argv[i] == "--isolated" || argv[i] == "-isolated" {
			isolated = true
			i++
			continue
		}
		break
	}
	if i == 0 {
		return false, argv
	}
	return isolated, argv[i:]
}

func shouldEnterSessionAfterCLI(argv []string) bool {
	if len(argv) < 2 {
		return false
	}
	head := strings.ToLower(strings.TrimLeft(strings.TrimSpace(argv[0]), "-"))
	if head != "resume" {
		return false
	}
	if len(argv) == 2 {
		return true
	}
	sub := strings.ToLower(strings.TrimLeft(strings.TrimSpace(argv[2]), "-/"))
	return sub == "continue"
}

func loadTerminalToolDescription(cfg *core.Config) string {
	if cfg != nil {
		if content, err := cfg.Prompt("terminal"); err == nil && strings.TrimSpace(content) != "" {
			return strings.TrimSpace(content)
		}
	}
	if content, err := core.Prompt("terminal"); err == nil && strings.TrimSpace(content) != "" {
		return strings.TrimSpace(content)
	}
	if raw, err := assets.FS.ReadFile("prompts/terminal.md"); err == nil {
		return strings.TrimSpace(string(raw))
	}
	return "persistent bash per session, starts in cwd"
}

func registerTerminalTool(toolsReg *tools.Registry, mgr *terminal.Manager, kernel *core.Kernel) {
	if toolsReg == nil || mgr == nil {
		return
	}
	var cfg *core.Config
	if kernel != nil {
		cfg = kernel.Config
	}
	toolsReg.Register(tools.Tool{
		Name:        "terminal",
		Description: loadTerminalToolDescription(cfg),
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command": map[string]any{
					"type":        "string",
					"description": "Shell command to execute in the session",
				},
				"input": map[string]any{
					"type":        "string",
					"description": "Input to send to a running command",
				},
				"session": map[string]any{
					"type":        "integer",
					"description": "Session ID (default 0; distinct IDs for parallel calls)",
				},
				"background": map[string]any{
					"type":        "boolean",
					"description": "Run in background and notify on completion",
				},
				"reset": map[string]any{
					"type":        "boolean",
					"description": "Reset/kill the session",
				},
			},
		},
		Run: func(ctx context.Context, args map[string]any) (tools.Result, error) {
			res := mgr.Call(ctx, args)
			return tools.Result{
				Text: res.Output,
				OK:   res.OK,
			}, nil
		},
	})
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
	if ctx == nil {
		ctx = context.Background()
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var interrupted atomic.Bool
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

	isolated, runArgv := parseLaunchArgs(argv)

	ui := core.NewUI(stdin, stdout, stderr, nil)
	if hooks == nil {
		hooks = core.Hooks
	}
	if cmds == nil {
		cmds = core.Commands
	}
	if plugins == nil {
		plugins = core.Plugins
	}

	if hooks != core.Hooks {
		llm.Presets.RegisterHooks(hooks)
	}

	store := chat.NewStore(nil, hooks, cmds, ui)
	var initialCfg *core.Config
	if isolated {
		if err := store.SetIsolated(true); err != nil {
			ui.Fail(err)
			return 1
		}
		var cfgErr error
		initialCfg, cfgErr = core.NewConfigWithHooks("", store.Dir(), hooks)
		if cfgErr != nil {
			ui.Fail(cfgErr)
			return 1
		}
		store.Config = initialCfg
	}

	kernel := core.NewKernel(initialCfg, hooks, cmds, plugins, ui)
	llmClient := llm.NewClient(initialCfg, kernel.Hooks, nil)
	mgr := terminal.NewManager(kernel.Hooks, ui)
	toolsReg := tools.NewRegistry(kernel.Hooks)
	registerTerminalTool(toolsReg, mgr, kernel)

	ag := agent.NewAgent(store, llmClient, toolsReg, kernel.Hooks, kernel.Commands, initialCfg)
	bg := extensions.NewBackgroundExtension(mgr, kernel.Hooks, kernel, ui)
	paramsExt := extensions.NewParamsExtension(initialCfg, kernel.Hooks, ui)
	reasoningExt := extensions.NewReasoningExtension(initialCfg, kernel.Hooks, ui)
	cacheExt := extensions.NewCacheExtension(initialCfg, kernel.Hooks)
	modelExt := extensions.NewModelExtension(initialCfg, kernel.Hooks, llmClient, ui)
	cwdExt := extensions.NewCwdExtension(initialCfg, kernel.Hooks, kernel, store, ui)
	todayExt := extensions.NewTodayExtension(initialCfg, kernel.Hooks)
	titleExt := extensions.NewTitleExtension(store, ui)
	waitExt := extensions.NewWaitExtension(kernel.Hooks, kernel, ag, ui)
	cmdsExt := extensions.NewCommandsExtension(initialCfg, kernel.Hooks, kernel.Commands, kernel, store, ag, ui)

	var cleanExit atomic.Bool
	cmdsExt.ExitFunc = func() {
		cleanExit.Store(true)
		cancel()
	}
	cwdExt.ReloadFunc = func(_ context.Context) error {
		if err := kernel.Configure(nil); err != nil {
			return err
		}
		mgr.CloseAll()
		return nil
	}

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
			todayExt.Config = kernel.Config
			cmdsExt.Config = kernel.Config
			mgr.SetDir(kernel.Config.Cwd)
		}
		return nil
	})

	var streamMu sync.Mutex
	var streamedInRound bool

	kernel.Hooks.After("agent.stream", 0, func(c *core.Call) error {
		if c != nil && len(c.Args) > 0 {
			if chunk, ok := c.Args[0].(string); ok && chunk != "" {
				streamMu.Lock()
				streamedInRound = true
				streamMu.Unlock()
				ui.Write(chunk, core.WriteOptions{})
			}
		}
		return nil
	})

	kernel.Hooks.After("agent.say", 0, func(c *core.Call) error {
		var text string
		if c != nil && len(c.Args) > 0 {
			text, _ = c.Args[0].(string)
		}
		streamMu.Lock()
		wasStreamed := streamedInRound
		streamedInRound = false
		streamMu.Unlock()

		if text != "" {
			if wasStreamed {
				if !strings.HasSuffix(text, "\n") {
					ui.Write("\n", core.WriteOptions{})
				}
			} else {
				ui.Write(strings.TrimRight(text, "\n")+"\n", core.WriteOptions{})
			}
			_ = store.AppendScrollback("out", strings.TrimRight(text, "\n")+"\n")
		}
		return nil
	})

	kernel.Hooks.After("agent.turn", 50, func(c *core.Call) error {
		if c != nil && c.Err != nil && !errors.Is(c.Err, context.Canceled) {
			_ = store.AppendScrollback("err", c.Err.Error())
		}
		return nil
	})

	kernel.Hooks.After("kernel.message", 0, func(c *core.Call) error {
		if c == nil || len(c.Args) == 0 {
			return nil
		}
		text, _ := c.Args[0].(string)
		if strings.TrimSpace(text) == "" {
			return nil
		}
		streamMu.Lock()
		streamedInRound = false
		streamMu.Unlock()
		return ag.Turn(c.Context, text)
	})

	kernel.Plugins.RegisterBundled(terminal.Plugin(mgr, ui))
	kernel.Plugins.RegisterBundled(bg.Plugin())
	kernel.Plugins.RegisterBundled(paramsExt.Plugin())
	kernel.Plugins.RegisterBundled(reasoningExt.Plugin())
	kernel.Plugins.RegisterBundled(cacheExt.Plugin())
	kernel.Plugins.RegisterBundled(modelExt.Plugin())
	kernel.Plugins.RegisterBundled(store.Plugin())
	kernel.Plugins.RegisterBundled(ag.Plugin())
	kernel.Plugins.RegisterBundled(cwdExt.Plugin())
	kernel.Plugins.RegisterBundled(todayExt.Plugin())
	kernel.Plugins.RegisterBundled(titleExt.Plugin())
	kernel.Plugins.RegisterBundled(waitExt.Plugin())
	kernel.Plugins.RegisterBundled(cmdsExt.Plugin())

	defer func() {
		waitExt.Stop()
		store.End()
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

	if interrupted.Load() {
		return 130
	}
	if cleanExit.Load() {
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
	defer signal.Stop(sigCh)

	os.Exit(executeWithSignalStop(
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
	))
}
