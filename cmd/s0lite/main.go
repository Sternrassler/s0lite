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

	"github.com/Sternrassler/s0lite/assets"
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
	"github.com/Sternrassler/s0lite/internal/plugins/pipe"
	"github.com/Sternrassler/s0lite/internal/plugins/review"
	"github.com/Sternrassler/s0lite/internal/plugins/router"
	"github.com/Sternrassler/s0lite/internal/plugins/tips"
	"github.com/Sternrassler/s0lite/internal/plugins/transcript"
	"github.com/Sternrassler/s0lite/internal/plugins/update"
	"github.com/Sternrassler/s0lite/internal/plugins/voice"
	"github.com/Sternrassler/s0lite/internal/plugins/websearch"
	"github.com/Sternrassler/s0lite/internal/terminal"
	"github.com/Sternrassler/s0lite/internal/tools"
)

type launchOptions struct {
	isolated   bool
	sessionID  string
	sessionSet bool
	rest       []string
}

func isLaunchFlag(arg string) bool {
	if arg == "--isolated" || arg == "-isolated" {
		return true
	}
	if arg == "--session" || arg == "-session" {
		return true
	}
	if strings.HasPrefix(arg, "--session=") || strings.HasPrefix(arg, "-session=") {
		return true
	}
	return false
}

func parseLaunchArgs(argv []string) (launchOptions, error) {
	var opts launchOptions
	i := 0
	for i < len(argv) {
		arg := argv[i]
		switch {
		case arg == "--isolated" || arg == "-isolated":
			opts.isolated = true
			i++
		case strings.HasPrefix(arg, "--session="):
			opts.sessionSet = true
			opts.sessionID = strings.TrimSpace(strings.TrimPrefix(arg, "--session="))
			i++
		case strings.HasPrefix(arg, "-session="):
			opts.sessionSet = true
			opts.sessionID = strings.TrimSpace(strings.TrimPrefix(arg, "-session="))
			i++
		case arg == "--session" || arg == "-session":
			return launchOptions{}, fmt.Errorf("Startoption %q erwartet die Form --session=<id>", arg)
		default:
			goto doneFlags
		}
	}
doneFlags:
	opts.rest = argv[i:]
	for _, arg := range opts.rest {
		if arg == "--" {
			break
		}
		if isLaunchFlag(arg) {
			return launchOptions{}, fmt.Errorf("Startoption %q muss vor Befehlen angegeben werden", arg)
		}
	}
	if opts.isolated && opts.sessionSet && opts.sessionID != "" {
		return launchOptions{}, errors.New("Startoptionen --isolated und --session=<id> können nicht kombiniert werden")
	}
	return opts, nil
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

func isResumeWithID(argv []string) bool {
	if len(argv) < 2 {
		return false
	}
	head := strings.ToLower(strings.TrimLeft(strings.TrimSpace(argv[0]), "-/"))
	if head != "resume" {
		return false
	}
	return strings.TrimSpace(argv[1]) != ""
}

// streamedCursorUpLines berechnet anhand des bereinigten Anzeigetexts und der
// Terminal-Spaltenbreite (inkl. Doppelbreiten- und Kombinationszeichen), wie viele
// Zeilen der Cursor vor einem Retry im TTY-Modus nach oben bewegt werden muss.
func streamedCursorUpLines(text string, cols int) int {
	if cols <= 0 {
		cols = 80
	}
	cleaned := core.SanitizeTerminalText(text)
	lines := 0
	col := 0
	for _, r := range cleaned {
		if r == '\n' {
			lines++
			col = 0
			continue
		}
		if r == '\t' {
			nextTab := ((col / 8) + 1) * 8
			if nextTab > cols {
				lines++
				col = 0
			} else {
				col = nextTab
			}
			continue
		}
		rw := core.RuneDisplayWidth(r)
		if rw == 0 {
			continue
		}
		if col > 0 && col+rw > cols {
			lines++
			col = 0
		}
		col += rw
	}
	return lines
}

// resetStreamedOnRetry verwirft eine nach ErrStreamLost abgebrochene Teilantwort.
// Im TTY-Modus werden die gestreamten Zeilen per EraseLines gelöscht (konstruktionsbedingt
// maximal bis zum oberen Rand des sichtbaren Viewports).
// Im Nicht-TTY-/Pipe-Modus können bereits geflushte Bytes nicht rückwirkend gelöscht
// werden; die abgebrochene Teilantwort bleibt dort technisch bedingt in stdout stehen
// und wird lediglich per Zeilenumbruch vom Retry-Hinweis getrennt (weiterhin auf stdout,
// damit Pipe-Konsumenten den Ablauf im selben Ausgabestrom erhalten).
func resetStreamedOnRetry(ui *core.UI, partial string, wasStreamed, endedNL bool) {
	if ui == nil || !wasStreamed {
		return
	}
	cleaned := core.SanitizeTerminalText(partial)
	if cleaned == "" {
		return
	}
	if ui.EraseLines(streamedCursorUpLines(cleaned, ui.Columns())) {
		return
	}
	if !endedNL && !strings.HasSuffix(cleaned, "\n") {
		ui.Write("\n", core.WriteOptions{})
	}
}

func isPluginLoaded(plugins *core.PluginRegistry, name string) bool {
	if plugins == nil {
		return false
	}
	for _, p := range plugins.Loaded() {
		if p.Name == name {
			return true
		}
	}
	return false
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

func configureTerminalSpill(mgr *terminal.Manager, cfg *core.Config, ui *core.UI) {
	if mgr == nil {
		return
	}
	if raw := strings.TrimSpace(os.Getenv("S0LITE_TERMINAL_SPILL_CHARS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			if ui != nil {
				_, stderr := ui.Writers()
				fmt.Fprintf(stderr, "Warnung: Ungültiger S0LITE_TERMINAL_SPILL_CHARS=%q: %v\n", raw, err)
			}
			return
		}
		if n <= 0 {
			mgr.SetSpillThreshold(-1)
		} else {
			mgr.SetSpillThreshold(n)
		}
		return
	}
	if cfg == nil {
		return
	}
	if val, ok := cfg.Get("terminal", "spillChars"); ok {
		var n int
		switch v := val.(type) {
		case float64:
			n = int(v)
		case int:
			n = v
		case int64:
			n = int(v)
		default:
			if ui != nil {
				_, stderr := ui.Writers()
				fmt.Fprintf(stderr, "Warnung: Ungültiger config-Wert terminal.spillChars=%v\n", val)
			}
			return
		}
		if n <= 0 {
			mgr.SetSpillThreshold(-1)
		} else {
			mgr.SetSpillThreshold(n)
		}
	}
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

	ui := core.NewUI(stdin, stdout, stderr, nil)
	launchOpts, argErr := parseLaunchArgs(argv)
	if argErr != nil {
		ui.Fail(argErr)
		return 1
	}
	isolated := launchOpts.isolated
	runArgv := launchOpts.rest

	targetSession := ""
	if !isolated {
		if launchOpts.sessionSet {
			targetSession = launchOpts.sessionID
		} else if len(runArgv) > 0 {
			targetSession = strings.TrimSpace(os.Getenv("S0LITE_SESSION"))
		}
	}
	if targetSession != "" {
		if len(runArgv) == 0 {
			ui.Fail(errors.New("--session=<id> erfordert einen Befehl"))
			return 1
		}
		code, fwdErr := extensions.ForwardSessionCommand(runCtx, targetSession, runArgv, ui)
		if fwdErr != nil {
			ui.Fail(fwdErr)
			if code == 0 {
				return 1
			}
			return code
		}
		return code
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

	store := chat.NewStore(nil, hooks, cmds, ui)
	var initialCfg *core.Config
	if isolated && !isResumeWithID(runArgv) {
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
	tipsExt := tips.NewExtension(initialCfg, kernel.Hooks, kernel.Plugins, ui)
	updateExt := update.NewExtension(initialCfg, kernel.Hooks, kernel, store, ag, inputExt, ui)
	voiceExt := voice.NewExtension(initialCfg, kernel.Hooks, kernel, ag, inputExt, ui)
	websearchExt := websearch.NewExtension(initialCfg, kernel.Hooks, toolsReg, ui)
	routerExt := router.NewExtension(initialCfg, kernel.Hooks, kernel, ag, toolsReg, inputExt, ui)
	reviewExt := review.NewExtension(initialCfg, kernel.Hooks, kernel, store, ag, llmClient, toolsReg, inputExt, ui)
	reviewExt.TerminalCwdFunc = mgr.SessionCwd
	reviewExt.TerminalBusyFunc = func() bool { return mgr.RunningCount() > 0 }
	mcpExt := mcpplugin.NewExtension(initialCfg, kernel.Hooks, kernel.Commands, ui)
	if err := mcpExt.Start(); err != nil {
		_, stderr := ui.Writers()
		fmt.Fprintf(stderr, "Warnung: MCP-Bridge konnte nicht gestartet werden: %v\n", err)
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer closeCancel()
		_ = mcpExt.Close(closeCtx)
	}()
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
		mgr.CloseAll()
		if len(sessions) > 0 {
			ids := make([]string, len(sessions))
			for i, s := range sessions {
				ids[i] = strconv.Itoa(s.Session)
			}
			ui.Write(fmt.Sprintf("Geschlossene Terminal-Sessions: %s\n", strings.Join(ids, ", ")), core.WriteOptions{Color: "muted"})
		}
		return nil
	}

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
			if err := kernel.Config.Reload(); err != nil {
				return err
			}
		}
		return nil
	})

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

	// Minimaler Fallback-Writer für Streaming/Retry/Antwortausgabe, ausschließlich
	// aktiv wenn das gebündelte Plugin "progress" deaktiviert oder nicht geladen ist.
	// Bei aktivem Plugin "progress" übernimmt ProgressExtension (inkl. #13-Skip via progress.begin).
	var (
		fallbackStreamMu      sync.Mutex
		fallbackStreamed      strings.Builder
		fallbackWasStreamed   bool
		fallbackStreamEndedNL bool
	)

	kernel.Hooks.After("agent.stream", 20, func(c *core.Call) error {
		if isPluginLoaded(kernel.Plugins, "progress") {
			return nil
		}
		if c == nil || len(c.Args) == 0 {
			return nil
		}
		chunk, _ := c.Args[0].(string)
		if chunk == "" {
			return nil
		}
		if cleaned := core.SanitizeTerminalText(chunk); cleaned != "" {
			fallbackStreamMu.Lock()
			fallbackStreamed.WriteString(cleaned)
			fallbackWasStreamed = true
			fallbackStreamEndedNL = strings.HasSuffix(cleaned, "\n")
			fallbackStreamMu.Unlock()
		}
		ui.Write(chunk, core.WriteOptions{})
		return nil
	})

	kernel.Hooks.After("agent.state", 20, func(c *core.Call) error {
		if isPluginLoaded(kernel.Plugins, "progress") {
			return nil
		}
		if c == nil || len(c.Args) == 0 {
			return nil
		}
		state, _ := c.Args[0].(string)
		switch state {
		case "retry":
			fallbackStreamMu.Lock()
			partial := fallbackStreamed.String()
			wasStreamed := fallbackWasStreamed
			endedNL := fallbackStreamEndedNL
			fallbackStreamed.Reset()
			fallbackWasStreamed = false
			fallbackStreamEndedNL = false
			fallbackStreamMu.Unlock()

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
			fallbackStreamMu.Lock()
			wasStreamed := fallbackWasStreamed
			endedNL := fallbackStreamEndedNL
			fallbackStreamed.Reset()
			fallbackWasStreamed = false
			fallbackStreamEndedNL = false
			fallbackStreamMu.Unlock()
			if wasStreamed && !endedNL {
				ui.Write("\n", core.WriteOptions{})
			}
		}
		return nil
	})

	kernel.Hooks.After("agent.say", 10, func(c *core.Call) error {
		var text string
		if c != nil && len(c.Args) > 0 {
			text, _ = c.Args[0].(string)
		}
		if !isPluginLoaded(kernel.Plugins, "progress") {
			fallbackStreamMu.Lock()
			wasStreamed := fallbackWasStreamed
			endedNL := fallbackStreamEndedNL
			fallbackStreamed.Reset()
			fallbackWasStreamed = false
			fallbackStreamEndedNL = false
			fallbackStreamMu.Unlock()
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

	if interrupted.Load() {
		store.End()
		store.Farewell()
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
