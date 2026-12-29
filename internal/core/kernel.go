package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type turnCanceledError struct {
	err error
}

func (e turnCanceledError) Error() string { return e.err.Error() }
func (e turnCanceledError) Unwrap() error { return e.err }

// IsTurnCanceled meldet, ob err aus einem gezielten CancelTurn()-Abbruch stammt.
func IsTurnCanceled(err error) bool {
	var tcErr turnCanceledError
	return errors.As(err, &tcErr)
}

type silentTurnError interface {
	TurnSilent() bool
}

func isSilentTurnError(err error) bool {
	var se silentTurnError
	return errors.As(err, &se) && se.TurnSilent()
}

// Kernel koordiniert Konfiguration, Plugins, Hooks, Commands und Terminal-UI
// über eine vollständig hookbare Dispatch-Kette.
type Kernel struct {
	Config   *Config
	Hooks    *HookRegistry
	Commands *CommandRegistry
	Plugins  *PluginRegistry
	UI       *UI
	Args     []string

	mu            sync.Mutex
	bootstrapped  bool
	bootstrapping bool
	bootstrapDone chan struct{}
	busy          atomic.Bool
	nextHandleID  uint64
	activeHandles map[uint64]context.CancelFunc
	answerCh      chan string
	messages      []string
}

// NewKernel erzeugt eine Kernel-Instanz und registriert Standardbefehle.
func NewKernel(cfg *Config, hooks *HookRegistry, cmds *CommandRegistry, plugins *PluginRegistry, ui *UI) *Kernel {
	if hooks == nil {
		hooks = NewHookRegistry()
	}
	if cmds == nil {
		cmds = NewCommandRegistry()
	}
	if plugins == nil {
		plugins = NewPluginRegistry()
	}
	if ui == nil {
		ui = DefaultUI
	}
	k := &Kernel{
		Config:   cfg,
		Hooks:    hooks,
		Commands: cmds,
		Plugins:  plugins,
		UI:       ui,
	}
	k.Plugins.Bind(k.Hooks, k.Commands)
	k.registerBuiltinCommands()
	return k
}

// PluginRegistry liefert k.Plugins oder nil bei nil-Kernel.
func (k *Kernel) PluginRegistry() *PluginRegistry {
	if k == nil {
		return nil
	}
	return k.Plugins
}

// ResolveUI liefert ui oder fällt auf DefaultUI zurück.
func ResolveUI(ui *UI) *UI {
	if ui != nil {
		return ui
	}
	return DefaultUI
}

// ResolveHooks liefert hooks, sonst kernel.Hooks, sonst nil.
func ResolveHooks(hooks *HookRegistry, kernel *Kernel) *HookRegistry {
	if hooks != nil {
		return hooks
	}
	if kernel != nil && kernel.Hooks != nil {
		return kernel.Hooks
	}
	return nil
}

// EnsureHooks liefert hooks oder eine neue HookRegistry, falls hooks nil ist.
func EnsureHooks(hooks *HookRegistry) *HookRegistry {
	if hooks != nil {
		return hooks
	}
	return NewHookRegistry()
}

// ResolvePlugins liefert plugins, sonst kernel.Plugins, sonst nil.
func ResolvePlugins(plugins *PluginRegistry, kernel *Kernel) *PluginRegistry {
	if plugins != nil {
		return plugins
	}
	if kernel != nil && kernel.Plugins != nil {
		return kernel.Plugins
	}
	return nil
}

// ResolveCommands liefert cmds, sonst kernel.Commands, sonst nil.
func ResolveCommands(cmds *CommandRegistry, kernel *Kernel) *CommandRegistry {
	if cmds != nil {
		return cmds
	}
	if kernel != nil && kernel.Commands != nil {
		return kernel.Commands
	}
	return nil
}

// ResolveConfig liefert cfg, sonst kernel.Config, sonst DefaultConfig().
func ResolveConfig(cfg *Config, kernel *Kernel) *Config {
	if cfg != nil {
		return cfg
	}
	if kernel != nil && kernel.Config != nil {
		return kernel.Config
	}
	def, _ := DefaultConfig()
	return def
}

// Now liefert fn() oder time.Now(), falls fn nil ist.
func Now(fn func() time.Time) time.Time {
	if fn != nil {
		return fn()
	}
	return time.Now()
}

func (k *Kernel) registerBuiltinCommands() {
	if _, ok := k.Commands.Find("version"); !ok {
		k.Commands.Register(Command{
			Name:        "version",
			Description: "Zeigt die s0lite-Version an",
			Aliases:     []string{"v"},
			Run: func(_ context.Context, _ string) (int, error) {
				k.UI.Write("s0lite "+Version+"\n", WriteOptions{})
				return 0, nil
			},
		})
	}
	if _, ok := k.Commands.Find("help"); !ok {
		k.Commands.Register(Command{
			Name:        "help",
			Description: "Listet verfügbare Befehle auf oder zeigt Detailhilfe zu einem Befehl",
			Aliases:     []string{"h", "?"},
			Run:         k.runHelpCommand,
		})
	}
}

func (k *Kernel) runHelpCommand(ctx context.Context, args string) (int, error) {
	if target := resolveHelpTarget(ctx, args); target != "" {
		cmd, found := k.Commands.Find(target)
		if !found {
			token := parseCommandToken(target)
			if token == "" {
				token = target
			}
			return 1, k.Commands.commandNotFoundError(token, commandSlashFromContext(ctx))
		}
		k.writeCommandDetail(cmd)
		return 0, nil
	}

	cmds := k.Commands.ListCommands()
	nameWidth := 0
	for _, cmd := range cmds {
		if l := len([]rune(cmd.Name)); l > nameWidth {
			nameWidth = l
		}
	}
	for _, cmd := range cmds {
		padding := strings.Repeat(" ", nameWidth-len([]rune(cmd.Name)))
		k.UI.Write(fmt.Sprintf("%s%s  %s\n", cmd.Name, padding, cmd.Description), WriteOptions{})
		k.writeCommandOptions(cmd.Options)
	}
	return 0, nil
}

func resolveHelpTarget(ctx context.Context, args string) string {
	if rawArgs, ok := CommandArgsFromContext(ctx); ok {
		if len(rawArgs) > 0 {
			return strings.TrimSpace(rawArgs[0])
		}
		return ""
	}
	if fields := strings.Fields(args); len(fields) > 0 {
		return fields[0]
	}
	return ""
}

func (k *Kernel) writeCommandOptions(options map[string]string) {
	if len(options) == 0 {
		return
	}
	optNames := make([]string, 0, len(options))
	optWidth := 0
	for opt := range options {
		optNames = append(optNames, opt)
		if l := len([]rune(opt)); l > optWidth {
			optWidth = l
		}
	}
	slices.Sort(optNames)
	for _, opt := range optNames {
		optPad := strings.Repeat(" ", optWidth-len([]rune(opt)))
		k.UI.Write(fmt.Sprintf("  %s%s  %s\n", opt, optPad, options[opt]), WriteOptions{})
	}
}

func (k *Kernel) writeCommandDetail(cmd *Command) {
	if cmd.Description != "" {
		k.UI.Write(fmt.Sprintf("%s  %s\n", cmd.Name, cmd.Description), WriteOptions{})
	} else {
		k.UI.Write(cmd.Name+"\n", WriteOptions{})
	}
	if len(cmd.Aliases) > 0 {
		k.UI.Write(fmt.Sprintf("Aliase: %s\n", strings.Join(cmd.Aliases, ", ")), WriteOptions{})
	}
	if len(cmd.Options) > 0 {
		k.UI.Write("Optionen:\n", WriteOptions{})
		k.writeCommandOptions(cmd.Options)
	}
}

func (k *Kernel) bootstrapPlugins() (bool, error) {
	for {
		k.mu.Lock()
		if k.bootstrapped {
			k.mu.Unlock()
			return false, nil
		}
		if k.bootstrapping {
			done := k.bootstrapDone
			k.mu.Unlock()
			<-done
			k.mu.Lock()
			ok := k.bootstrapped
			k.mu.Unlock()
			if ok {
				return true, nil
			}
			continue
		}
		k.bootstrapping = true
		done := make(chan struct{})
		k.bootstrapDone = done
		cfg := k.Config
		k.mu.Unlock()

		var loadErr error
		completed := false
		func() {
			defer func() {
				if !completed {
					k.mu.Lock()
					k.bootstrapping = false
					k.bootstrapDone = nil
					close(done)
					k.mu.Unlock()
				}
			}()

			if cfg == nil {
				var loaded *Config
				loaded, loadErr = NewConfigWithHooks("", "", k.Hooks)
				if loadErr == nil {
					k.mu.Lock()
					if k.Config == nil {
						k.Config = loaded
					}
					cfg = k.Config
					k.mu.Unlock()
				}
			} else {
				cfg.bindHookRegistryIfUnset(k.Hooks)
				loadErr = cfg.Reload()
			}

			if loadErr == nil {
				cfg.SetPluginRegistry(k.Plugins)
				loadErr = cfg.ApplyEnv()
			}
			if loadErr == nil {
				SetDefaultConfig(cfg)
				k.Plugins.Load(cfg.Cwd, cfg)
			}

			k.mu.Lock()
			completed = true
			if loadErr == nil {
				k.bootstrapped = true
			}
			k.bootstrapping = false
			k.bootstrapDone = nil
			close(done)
			k.mu.Unlock()
		}()

		if loadErr != nil {
			return false, loadErr
		}
		return true, nil
	}
}

func (k *Kernel) configure(argv []string, skipReload bool) error {
	_, err := k.Hooks.Invoke(HookKernelConfigure, func(c *Call) (any, error) {
		args := argv
		if len(c.Args) > 0 {
			if passed, ok := c.Args[0].([]string); ok {
				args = passed
			}
		}
		k.mu.Lock()
		k.Args = append([]string(nil), args...)
		cfg := k.Config
		k.mu.Unlock()

		switch {
		case cfg == nil:
			loaded, err := NewConfigWithHooks("", "", k.Hooks)
			if err != nil {
				return nil, err
			}
			k.mu.Lock()
			k.Config = loaded
			cfg = loaded
			k.mu.Unlock()
		case !skipReload:
			cfg.bindHookRegistryIfUnset(k.Hooks)
			if err := cfg.Reload(); err != nil {
				return nil, err
			}
		default:
			cfg.bindHookRegistryIfUnset(k.Hooks)
		}
		cfg.SetPluginRegistry(k.Plugins)
		if err := cfg.ApplyEnv(); err != nil {
			return nil, err
		}
		SetDefaultConfig(cfg)
		k.Plugins.Load(cfg.Cwd, cfg)
		return nil, nil
	}, argv)
	return err
}

// Configure lädt bzw. aktualisiert Konfiguration, .env und Plugins über den Hook "kernel.configure".
func (k *Kernel) Configure(argv []string) error {
	bootstrappedNow, err := k.bootstrapPlugins()
	if err != nil {
		return err
	}
	return k.configure(argv, bootstrappedNow)
}

// Run führt den Lebenszyklus Configure -> Command/Session über den Hook "kernel.run" aus.
func (k *Kernel) Run(ctx context.Context, argv []string) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	bootstrappedNow, err := k.bootstrapPlugins()
	if err != nil {
		return 1, err
	}
	res, err := k.Hooks.InvokeContext(ctx, HookKernelRun, func(callCtx context.Context, c *Call) (any, error) {
		args := argv
		if len(c.Args) > 0 {
			if passed, ok := c.Args[0].([]string); ok {
				args = passed
			}
		}
		if err := k.configure(args, bootstrappedNow); err != nil {
			return 1, err
		}
		if len(args) > 0 {
			code, runErr := k.Commands.RunArgv(callCtx, args)
			return code, runErr
		}
		if err := k.Session(callCtx); err != nil {
			if errors.Is(err, context.Canceled) {
				return 130, err
			}
			return 1, err
		}
		return 0, nil
	}, argv)

	if code, ok := res.(int); ok {
		return code, err
	}
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return 130, err
		}
		return 1, err
	}
	return 0, nil
}

// Session startet die Sitzung und liest Zeilen von Stdin über den Hook "kernel.session".
func (k *Kernel) Session(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	_, err := k.Hooks.InvokeContext(ctx, HookKernelSession, func(callCtx context.Context, _ *Call) (any, error) {
		return nil, k.runSessionLoop(callCtx)
	})
	return err
}

func (k *Kernel) runSessionLoop(callCtx context.Context) error {
	if err := k.Start(callCtx); err != nil {
		return err
	}
	interactive := k.UI != nil && k.UI.tty()
	inputUI := k.UI != nil && k.UI.InputActive()
	if interactive && !inputUI {
		k.UI.Write(fmt.Sprintf("s0lite %s (/help für Befehle, Strg+D oder Strg+C zum Beenden)\n", Version), WriteOptions{Color: "muted"})
	}
	var turnWG sync.WaitGroup
	defer func() {
		k.CancelTurn()
		turnWG.Wait()
	}()
	for {
		if err := callCtx.Err(); err != nil {
			return err
		}
		inputUI = k.UI != nil && k.UI.InputActive()
		if interactive && !inputUI {
			k.UI.Write("> ", WriteOptions{Color: "highlight"})
		}
		line, readErr := k.UI.Read(callCtx)
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				if interactive && !inputUI {
					k.UI.Write("\n", WriteOptions{})
				}
				return nil
			}
			return readErr
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		if inputUI && !k.isSyncSessionCommand(line) {
			k.launchAsyncSessionTurn(callCtx, &turnWG, line)
			continue
		}
		if err := k.runSyncSessionLine(callCtx, line, interactive, inputUI); err != nil {
			return err
		}
	}
}

func (k *Kernel) launchAsyncSessionTurn(callCtx context.Context, turnWG *sync.WaitGroup, line string) {
	turnCtx, finish, wasCanceled := k.beginTurn(callCtx)
	turnWG.Add(1)
	go func(input string) {
		defer turnWG.Done()
		defer finish()
		if err := k.Handle(turnCtx, input); err != nil {
			if callCtx.Err() != nil || IsTurnCanceled(err) || (wasCanceled() && errors.Is(err, context.Canceled)) || isSilentTurnError(err) {
				return
			}
			k.UI.Fail(err)
		}
	}(line)
}

func (k *Kernel) runSyncSessionLine(callCtx context.Context, line string, interactive, inputUI bool) error {
	err := k.Handle(callCtx, line)
	if err == nil {
		return nil
	}
	if callCtx.Err() != nil {
		return callCtx.Err()
	}
	if IsTurnCanceled(err) {
		if interactive && !inputUI {
			k.UI.Write("Turn abgebrochen\n", WriteOptions{Color: "muted"})
		}
		return nil
	}
	if !isSilentTurnError(err) {
		k.UI.Fail(err)
	}
	return nil
}

// Start initialisiert eine Sitzung über den Hook "kernel.start".
func (k *Kernel) Start(ctx context.Context) error {
	return k.invokeLifecycleHook(ctx, HookKernelStart)
}

func (k *Kernel) invokeLifecycleHook(ctx context.Context, hookName string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	_, err := k.Hooks.InvokeContext(ctx, hookName, func(_ context.Context, _ *Call) (any, error) {
		return nil, nil
	})
	return err
}

// SetAnswerChannel setzt den Kanal zur Auslieferung interaktiver Antworten.
func (k *Kernel) SetAnswerChannel(ch chan string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.answerCh = ch
}

// Answer liefert eine Antwort an eine wartende Rückfrage oder gibt bei strict ohne Empfänger einen Fehler zurück.
func (k *Kernel) Answer(ctx context.Context, text string, strict bool) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := k.Hooks.InvokeContext(ctx, HookKernelAnswer, func(callCtx context.Context, c *Call) (any, error) {
		val := text
		isStrict := strict
		if len(c.Args) > 0 {
			if s, ok := c.Args[0].(string); ok {
				val = s
			}
		}
		if len(c.Args) > 1 {
			if b, ok := c.Args[1].(bool); ok {
				isStrict = b
			}
		}

		k.mu.Lock()
		ch := k.answerCh
		k.mu.Unlock()

		if ch != nil {
			select {
			case ch <- val:
				if err := k.Answered(callCtx); err != nil {
					return val, err
				}
				return val, nil
			case <-callCtx.Done():
				return "", callCtx.Err()
			}
		}
		if isStrict {
			return "", errors.New("keine offene Rückfrage")
		}
		return val, nil
	}, text, strict)
	if s, ok := res.(string); ok {
		return s, err
	}
	return "", err
}

// Busy meldet über den Hook "kernel.busy", ob aktuell ein Turn läuft.
func (k *Kernel) Busy() bool {
	res, _ := k.Hooks.Invoke(HookKernelBusy, func(_ *Call) (any, error) {
		return k.busy.Load(), nil
	})
	b, _ := res.(bool)
	return b
}

// CancelTurn bricht alle laufenden Turns über den Hook "kernel.cancel_turn" ab.
func (k *Kernel) CancelTurn() {
	_, _ = k.Hooks.Invoke(HookKernelCancelTurn, func(_ *Call) (any, error) {
		k.mu.Lock()
		cancels := make([]context.CancelFunc, 0, len(k.activeHandles))
		for _, fn := range k.activeHandles {
			if fn != nil {
				cancels = append(cancels, fn)
			}
		}
		k.mu.Unlock()
		for _, fn := range cancels {
			fn()
		}
		return nil, nil
	})
}

// Attempt versucht über den Hook "kernel.attempt", text als Befehl auszuführen.
func (k *Kernel) Attempt(ctx context.Context, text string) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := k.Hooks.InvokeContext(ctx, HookKernelAttempt, func(callCtx context.Context, c *Call) (any, error) {
		input := text
		if len(c.Args) > 0 {
			if s, ok := c.Args[0].(string); ok {
				input = s
			}
		}
		trimmed := strings.TrimSpace(input)
		if !strings.HasPrefix(trimmed, "/") {
			return false, nil
		}
		head := trimmed
		rest := ""
		if idx := strings.IndexAny(trimmed, " \t\n\r"); idx >= 0 {
			head = trimmed[:idx]
			rest = strings.TrimSpace(trimmed[idx+1:])
		}
		candidate := head[1:]
		if candidate == "" {
			return false, nil
		}
		if _, ok := k.Commands.Find(head); !ok {
			if strings.Contains(candidate, "/") || rest != "" {
				return false, nil
			}
			if _, statErr := os.Stat(head); statErr == nil {
				return false, nil
			}
			_, runErr := k.Commands.Run(callCtx, trimmed)
			return true, runErr
		}
		code, runErr := k.Commands.Run(callCtx, trimmed)
		if runErr != nil {
			return true, runErr
		}
		if code != 0 {
			return true, fmt.Errorf("Befehl mit Exit-Code %d beendet", code)
		}
		return true, nil
	}, text)
	handled, _ := res.(bool)
	return handled, err
}

// Answered signalisiert den Abschluss einer Rückfrage über den Hook "kernel.answered".
func (k *Kernel) Answered(ctx context.Context) error {
	return k.invokeLifecycleHook(ctx, HookKernelAnswered)
}

func (k *Kernel) isSyncSessionCommand(line string) bool {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "/") {
		return false
	}
	head := trimmed
	rest := ""
	if idx := strings.IndexAny(trimmed, " \t\n\r"); idx >= 0 {
		head = trimmed[:idx]
		rest = strings.TrimSpace(trimmed[idx+1:])
	}
	candidate := head[1:]
	if candidate == "" {
		return false
	}
	if cmd, ok := k.Commands.Find(head); ok {
		return !strings.EqualFold(cmd.Name, "continue")
	}
	if strings.Contains(candidate, "/") || rest != "" {
		return false
	}
	if _, statErr := os.Stat(head); statErr == nil {
		return false
	}
	return true
}

func (k *Kernel) beginTurn(ctx context.Context) (context.Context, func(), func() bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	var canceled atomic.Bool
	turnCtx, cancel := context.WithCancel(ctx)
	cancelFn := func() {
		canceled.Store(true)
		cancel()
	}
	k.mu.Lock()
	if k.activeHandles == nil {
		k.activeHandles = make(map[uint64]context.CancelFunc)
	}
	k.nextHandleID++
	handleID := k.nextHandleID
	k.activeHandles[handleID] = cancelFn
	k.busy.Store(true)
	k.mu.Unlock()

	var once sync.Once
	finish := func() {
		once.Do(func() {
			cancel()
			k.mu.Lock()
			delete(k.activeHandles, handleID)
			k.busy.Store(len(k.activeHandles) > 0)
			k.mu.Unlock()
		})
	}
	return turnCtx, finish, canceled.Load
}

// WithTurn führt fn als abbrechbaren Turn (Busy() == true, CancelTurn()) aus.
func (k *Kernel) WithTurn(ctx context.Context, fn func(context.Context) error) error {
	if fn == nil {
		return nil
	}
	if k == nil {
		if ctx == nil {
			ctx = context.Background()
		}
		return fn(ctx)
	}
	turnCtx, finish, wasCanceled := k.beginTurn(ctx)
	defer finish()
	err := fn(turnCtx)
	if err != nil && wasCanceled() && errors.Is(err, context.Canceled) {
		return turnCanceledError{err: err}
	}
	return err
}

// Handle verarbeitet eine Eingabe über Attempt (Befehl) oder Message (Freitext) via "kernel.handle".
func (k *Kernel) Handle(ctx context.Context, text string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var wasCanceled func() bool
	_, err := k.Hooks.InvokeContext(ctx, HookKernelHandle, func(callCtx context.Context, c *Call) (any, error) {
		input := text
		if len(c.Args) > 0 {
			if s, ok := c.Args[0].(string); ok {
				input = s
			}
		}

		handled, err := k.Attempt(callCtx, input)
		if err != nil {
			return nil, err
		}
		if handled {
			return nil, nil
		}

		turnCtx, finish, canceledFn := k.beginTurn(callCtx)
		wasCanceled = canceledFn
		defer finish()

		return nil, k.Message(turnCtx, input)
	}, text)
	if err != nil && wasCanceled != nil && wasCanceled() && errors.Is(err, context.Canceled) {
		return turnCanceledError{err: err}
	}
	return err
}

// Message verarbeitet eine Benutzer-Nachricht über den Hook "kernel.message".
func (k *Kernel) Message(ctx context.Context, text string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	_, err := k.Hooks.InvokeContext(ctx, HookKernelMessage, func(_ context.Context, c *Call) (any, error) {
		input := text
		if len(c.Args) > 0 {
			if s, ok := c.Args[0].(string); ok {
				input = s
			}
		}
		k.mu.Lock()
		k.messages = append(k.messages, input)
		k.mu.Unlock()
		return nil, nil
	}, text)
	return err
}
