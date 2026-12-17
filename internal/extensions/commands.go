package extensions

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
)

// CommandsExtension stellt die eingebauten Session-Commands bereit:
// /help (/?), /init [shared], /cleanup [<days>], /reload (/restart) und /exit (/quit).
type CommandsExtension struct {
	Config   *core.Config
	Hooks    *core.HookRegistry
	Commands *core.CommandRegistry
	Kernel   *core.Kernel
	Store    *chat.Store
	Agent    *agent.Agent
	UI       *core.UI
	Header   *HeaderExtension

	ExecFunc       func(argv0 string, argv []string, envv []string) error
	ExecutableFunc func() (string, error)
	IsTurnActive   func() bool
	ExitFunc       func()
}

// NewCommandsExtension erzeugt eine konfigurierte CommandsExtension.
func NewCommandsExtension(
	cfg *core.Config,
	hooks *core.HookRegistry,
	cmds *core.CommandRegistry,
	kernel *core.Kernel,
	store *chat.Store,
	ag *agent.Agent,
	ui *core.UI,
) *CommandsExtension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if cmds == nil {
		cmds = core.Commands
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &CommandsExtension{
		Config:   cfg,
		Hooks:    hooks,
		Commands: cmds,
		Kernel:   kernel,
		Store:    store,
		Agent:    ag,
		UI:       ui,
	}
}

func (c *CommandsExtension) hooks() *core.HookRegistry {
	if c != nil && c.Hooks != nil {
		return c.Hooks
	}
	return core.Hooks
}

func (c *CommandsExtension) commands() *core.CommandRegistry {
	if c != nil && c.Commands != nil {
		return c.Commands
	}
	return core.Commands
}

func (c *CommandsExtension) ui() *core.UI {
	if c != nil && c.UI != nil {
		return c.UI
	}
	return core.DefaultUI
}

func (c *CommandsExtension) config() *core.Config {
	if c != nil && c.Config != nil {
		return c.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

func (c *CommandsExtension) currentCwd() string {
	if cfg := c.config(); cfg != nil && strings.TrimSpace(cfg.Cwd) != "" {
		return cfg.Cwd
	}
	if wd, err := os.Getwd(); err == nil && strings.TrimSpace(wd) != "" {
		return wd
	}
	return "."
}

func isSamePath(a, b string) bool {
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	if absA, err := filepath.Abs(ca); err == nil {
		ca = filepath.Clean(absA)
	}
	if absB, err := filepath.Abs(cb); err == nil {
		cb = filepath.Clean(absB)
	}
	if ca == cb {
		return true
	}
	ra, errA := filepath.EvalSymlinks(ca)
	rb, errB := filepath.EvalSymlinks(cb)
	if errA == nil && errB == nil {
		return filepath.Clean(ra) == filepath.Clean(rb)
	}
	return false
}

func (c *CommandsExtension) writeCommandOptions(options map[string]string) {
	if len(options) == 0 {
		return
	}
	ui := c.ui()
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
		pad := strings.Repeat(" ", optWidth-len([]rune(opt)))
		ui.Write(fmt.Sprintf("  %s%s  %s\n", opt, pad, options[opt]), core.WriteOptions{})
	}
}

func (c *CommandsExtension) writeCommandDetail(cmd *core.Command) {
	ui := c.ui()
	if cmd.Description != "" {
		ui.Write(fmt.Sprintf("%s  %s\n", cmd.Name, cmd.Description), core.WriteOptions{})
	} else {
		ui.Write(cmd.Name+"\n", core.WriteOptions{})
	}
	if len(cmd.Aliases) > 0 {
		ui.Write(fmt.Sprintf("Aliase: %s\n", strings.Join(cmd.Aliases, ", ")), core.WriteOptions{})
	}
	if len(cmd.Options) > 0 {
		ui.Write("Optionen:\n", core.WriteOptions{})
		c.writeCommandOptions(cmd.Options)
	}
}

func (c *CommandsExtension) runHelpCommand(ctx context.Context, args string) (int, error) {
	ui := c.ui()
	cmdsReg := c.commands()
	fields := commandFieldArgs(ctx, args)
	if len(fields) > 0 {
		target := strings.TrimSpace(fields[0])
		if target != "" {
			cmd, found := cmdsReg.Find(target)
			if !found {
				return 1, fmt.Errorf("%w: %s", core.ErrCommandNotFound, target)
			}
			c.writeCommandDetail(cmd)
			return 0, nil
		}
	}

	ui.Write(fmt.Sprintf("s0lite %s\n\n", core.Version), core.WriteOptions{})
	ui.Write("Startoptionen:\n", core.WriteOptions{Bold: true})
	ui.Write("  --isolated             Startet einen isolierten Chat im eigenen Chat-Ordner\n", core.WriteOptions{})
	ui.Write("  --session=<id>         Leitet Befehle an eine laufende Session weiter (--session= deaktiviert)\n", core.WriteOptions{})
	ui.Write("  resume <id> [command]  Setzt einen gespeicherten Chat fort\n", core.WriteOptions{})
	ui.Write("  --version, -v          Zeigt die Version an\n", core.WriteOptions{})
	ui.Write("  --help, -h             Zeigt diese Hilfe an\n\n", core.WriteOptions{})

	ui.Write("Befehle:\n", core.WriteOptions{Bold: true})
	list := cmdsReg.ListCommands()
	labels := make([]string, len(list))
	labelWidth := 0
	for i, cmd := range list {
		label := cmd.Name
		if len(cmd.Aliases) > 0 {
			label = fmt.Sprintf("%s (%s)", cmd.Name, strings.Join(cmd.Aliases, ", "))
		}
		labels[i] = label
		if l := len([]rune(label)); l > labelWidth {
			labelWidth = l
		}
	}
	for i, cmd := range list {
		pad := strings.Repeat(" ", labelWidth-len([]rune(labels[i])))
		ui.Write(fmt.Sprintf("  %s%s  %s\n", labels[i], pad, cmd.Description), core.WriteOptions{})
		if len(cmd.Options) > 0 {
			optNames := make([]string, 0, len(cmd.Options))
			optWidth := 0
			for opt := range cmd.Options {
				optNames = append(optNames, opt)
				if l := len([]rune(opt)); l > optWidth {
					optWidth = l
				}
			}
			slices.Sort(optNames)
			for _, opt := range optNames {
				optPad := strings.Repeat(" ", optWidth-len([]rune(opt)))
				ui.Write(fmt.Sprintf("    %s%s  %s\n", opt, optPad, cmd.Options[opt]), core.WriteOptions{})
			}
		}
	}
	return 0, nil
}

func (c *CommandsExtension) runInitCommand(ctx context.Context, args string) (int, error) {
	ui := c.ui()
	fields := commandFieldArgs(ctx, args)
	cwd := c.currentCwd()

	shared := false
	if len(fields) > 0 {
		arg := strings.ToLower(strings.TrimSpace(fields[0]))
		if arg != "shared" || len(fields) > 1 {
			return 1, fmt.Errorf("Verwendung: /init [shared]")
		}
		shared = true
	}

	var targetRoot string
	if shared {
		userHome, err := os.UserHomeDir()
		if err != nil || strings.TrimSpace(userHome) == "" {
			userHome = os.Getenv("HOME")
		}
		if strings.TrimSpace(userHome) != "" && isSamePath(cwd, userHome) {
			return 1, errors.New("/init shared ist im Home-Verzeichnis nicht zulässig")
		}
		dotS0lite := filepath.Join(cwd, ".s0lite")
		if isSamePath(dotS0lite, core.Home()) {
			return 1, errors.New("/init shared ist im Home-Verzeichnis nicht zulässig")
		}
		targetRoot = dotS0lite
	} else {
		targetRoot = core.Personal(cwd)
	}

	for _, sub := range []string{"extensions", "skills"} {
		dir := filepath.Join(targetRoot, sub)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return 1, err
		}
	}

	if shared {
		if err := core.SetTrust(cwd, true); err != nil {
			return 1, err
		}
	}

	ui.Write(fmt.Sprintf("Initialisiert: %s\n", targetRoot), core.WriteOptions{})
	var hierarchy []string
	if c.Header != nil {
		if c.Header.Config == nil {
			cp := *c.Header
			cp.Config = c.config()
			hierarchy = cp.Hierarchy(false)
		} else {
			hierarchy = c.Header.Hierarchy(false)
		}
	} else {
		hierarchy = NewHeaderExtension(c.config(), c.hooks(), nil, ui, nil, nil).Hierarchy(false)
	}
	for _, line := range hierarchy {
		ui.Write("  "+line+"\n", core.WriteOptions{Color: "muted"})
	}
	return 0, nil
}

func (c *CommandsExtension) runCleanupCommand(ctx context.Context, args string) (int, error) {
	days := 7
	fields := commandFieldArgs(ctx, args)
	if len(fields) > 0 {
		parsed, err := strconv.Atoi(strings.TrimSpace(fields[0]))
		if err != nil || parsed < 0 {
			return 1, fmt.Errorf("ungültige Tagesanzahl %q", fields[0])
		}
		days = parsed
	} else if asking(ctx, c.hooks(), c.ui()) {
		box := NewBox()
		box.Label = "Cleanup inactive chats older than (days)"
		box.Text = "7"
		box.Pos = 1
		box.Validate = func(raw string) string {
			trimmed := strings.TrimSpace(raw)
			parsed, parseErr := strconv.Atoi(trimmed)
			if parseErr != nil || parsed < 0 {
				return fmt.Sprintf("Ungültige Tagesanzahl %q – ganze Zahl >= 0 eingeben (Esc zum Abbrechen)", trimmed)
			}
			return ""
		}
		entered, cancelled, err := runDialog(ctx, c.hooks(), c.ui(), box)
		if err != nil {
			return 1, err
		}
		if cancelled {
			return 0, nil
		}
		parsed, err := strconv.Atoi(strings.TrimSpace(entered))
		if err != nil || parsed < 0 {
			return 1, fmt.Errorf("ungültige Tagesanzahl %q", entered)
		}
		days = parsed
	}

	if _, err := c.hooks().InvokeContext(ctx, "commands.cleanup", nil, days); err != nil {
		return 1, err
	}
	return 0, nil
}

func envMapToSlice(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+env[k])
	}
	return out
}

func (c *CommandsExtension) turnActive() bool {
	if c.IsTurnActive != nil {
		return c.IsTurnActive()
	}
	if c.Agent != nil {
		return !c.Agent.Idle()
	}
	return false
}

func startedEnvSlice(cfg *core.Config) []string {
	var envMap map[string]string
	if cfg != nil && len(cfg.StartedEnv) > 0 {
		envMap = cfg.StartedEnv
	} else {
		envMap = core.StartedEnv
	}
	return envMapToSlice(envMap)
}

func resolveExecutableForExec(executableFunc func() (string, error), hasCustomExec bool) (string, error) {
	exeFn := os.Executable
	if executableFunc != nil {
		exeFn = executableFunc
	}
	exe, err := exeFn()
	if err != nil {
		return "", fmt.Errorf("Executable ermitteln fehlgeschlagen: %w", err)
	}
	if !hasCustomExec {
		info, statErr := os.Stat(exe)
		if statErr != nil {
			return "", fmt.Errorf("Executable %q nicht erreichbar: %w", exe, statErr)
		}
		if info.IsDir() {
			return "", fmt.Errorf("Executable %q ist ein Verzeichnis", exe)
		}
	}
	return exe, nil
}

func reloadProcess(
	ctx context.Context,
	cfg *core.Config,
	hooks *core.HookRegistry,
	store *chat.Store,
	ag *agent.Agent,
	executableFunc func() (string, error),
	execFunc func(argv0 string, argv []string, envv []string) error,
	turnActive bool,
) error {
	exe, err := resolveExecutableForExec(executableFunc, execFunc != nil)
	if err != nil {
		return err
	}

	if turnActive {
		if ag != nil {
			_ = ag.Note(ctx, "reload", "reloading process")
		} else if hooks != nil {
			_, _ = hooks.InvokeContext(ctx, "agent.note", nil, "reload", "reloading process")
		}
	}

	argv := []string{exe}
	if store != nil {
		if turnActive || len(store.Messages()) > 0 || store.Persisted() {
			if err := store.Persist(); err != nil {
				return err
			}
			argv = append(argv, "resume", store.ID())
			if turnActive {
				argv = append(argv, "continue", "reloaded")
			}
		}
		store.End()
	}

	envv := startedEnvSlice(cfg)
	execFn := syscall.Exec
	if execFunc != nil {
		execFn = execFunc
	}
	if err := execFn(exe, argv, envv); err != nil {
		if store != nil {
			store.Reopen()
		}
		return fmt.Errorf("Reload fehlgeschlagen; Sitzung wurde wiederhergestellt (beendete Hintergrund-Tasks wie Terminal-Sessions müssen bei Bedarf neu gestartet werden): %w", err)
	}
	return nil
}

// ReloadProcess startet das aktuelle Binary neu und setzt bei aktiver Sitzung den Chat fort.
func ReloadProcess(
	ctx context.Context,
	cfg *core.Config,
	hooks *core.HookRegistry,
	store *chat.Store,
	ag *agent.Agent,
	executableFunc func() (string, error),
	execFunc func(argv0 string, argv []string, envv []string) error,
	turnActive bool,
) error {
	return reloadProcess(ctx, cfg, hooks, store, ag, executableFunc, execFunc, turnActive)
}

// CommandFieldArgs zerlegt Befehlsargumente unter Erhalt der CLI-Argv-Grenzen aus ctx.
func CommandFieldArgs(ctx context.Context, args string) []string {
	return commandFieldArgs(ctx, args)
}

func (c *CommandsExtension) runReloadCommand(ctx context.Context, _ string) (int, error) {
	if err := reloadProcess(
		ctx,
		c.config(),
		c.hooks(),
		c.Store,
		c.Agent,
		c.ExecutableFunc,
		c.ExecFunc,
		c.turnActive(),
	); err != nil {
		return 1, err
	}
	return 0, nil
}

func (c *CommandsExtension) runExitCommand(ctx context.Context, _ string) (int, error) {
	if _, err := c.hooks().InvokeContext(ctx, "commands.shutdown", nil, false); err != nil {
		return 1, err
	}
	if c.ExitFunc != nil {
		c.ExitFunc()
	}
	return 0, nil
}

func (c *CommandsExtension) helpCommand() core.Command {
	return core.Command{
		Name:        "help",
		Description: "Zeigt Startoptionen und alle Befehle an (<command>)",
		Aliases:     []string{"h", "?"},
		Run:         c.runHelpCommand,
	}
}

func (c *CommandsExtension) initCommand() core.Command {
	return core.Command{
		Name:        "init",
		Description: "Legt extensions/ und skills/ an ([shared])",
		Options: map[string]string{
			"shared": "Initialisiert .s0lite/ im Projektordner und setzt Trust",
		},
		Run: c.runInitCommand,
	}
}

func (c *CommandsExtension) cleanupCommand() core.Command {
	return core.Command{
		Name:        "cleanup",
		Description: "Löscht inaktive Chats älter als <days> Tage (Standard: 7; Achtung: 0 löscht alle inaktiven Chats unwiderruflich)",
		Run:         c.runCleanupCommand,
	}
}

func (c *CommandsExtension) reloadCommand() core.Command {
	return core.Command{
		Name:        "reload",
		Description: "Startet s0lite sauber neu und setzt den aktuellen Chat fort",
		Aliases:     []string{"restart"},
		Run:         c.runReloadCommand,
	}
}

func (c *CommandsExtension) exitCommand() core.Command {
	return core.Command{
		Name:        "exit",
		Description: "Beendet die Sitzung sauber",
		Aliases:     []string{"quit"},
		Run:         c.runExitCommand,
	}
}

// RegisterCommands registriert /help (/?), /init, /cleanup, /reload (/restart) und /exit (/quit).
func (c *CommandsExtension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(c.helpCommand())
	cmds.Register(c.initCommand())
	cmds.Register(c.cleanupCommand())
	cmds.Register(c.reloadCommand())
	cmds.Register(c.exitCommand())
}

// Register registriert die Commands der CommandsExtension.
func (c *CommandsExtension) Register(_ *core.HookRegistry, cmds *core.CommandRegistry) {
	c.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte commands-Plugin für die PluginRegistry.
func (c *CommandsExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "commands",
		Meta: core.PluginMeta{
			Description: "Basis-Commands (/help, /init, /cleanup, /reload, /exit)",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.RegisterCommand(c.helpCommand())
			reg.RegisterCommand(c.initCommand())
			reg.RegisterCommand(c.cleanupCommand())
			reg.RegisterCommand(c.reloadCommand())
			reg.RegisterCommand(c.exitCommand())
		},
	}
}
