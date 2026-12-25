package extensions

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
)

func userHomeDir() string {
	if h, err := os.UserHomeDir(); err == nil && strings.TrimSpace(h) != "" {
		return filepath.Clean(h)
	}
	if h := strings.TrimSpace(os.Getenv("HOME")); h != "" {
		return filepath.Clean(h)
	}
	return ""
}

func absCleanPath(path string) string {
	if strings.TrimSpace(path) == "" {
		if wd, err := os.Getwd(); err == nil {
			return filepath.Clean(wd)
		}
		return "."
	}
	if abs, err := filepath.Abs(path); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(path)
}

func shortenHome(path string) string {
	clean := absCleanPath(path)
	home := userHomeDir()
	if home == "" {
		return clean
	}
	cleanHome := absCleanPath(home)
	candidates := []string{cleanHome}
	if realHome, err := filepath.EvalSymlinks(cleanHome); err == nil {
		realHome = filepath.Clean(realHome)
		if realHome != "" && realHome != cleanHome {
			candidates = append(candidates, realHome)
		}
	}
	for _, candidate := range candidates {
		if clean == candidate {
			return "~"
		}
		prefix := candidate
		if !strings.HasSuffix(prefix, string(filepath.Separator)) {
			prefix += string(filepath.Separator)
		}
		if strings.HasPrefix(clean, prefix) {
			return "~" + string(filepath.Separator) + strings.TrimPrefix(clean, prefix)
		}
	}
	return clean
}

func isExistingDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func isExistingFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func resolveExtensionCwd(cfg *core.Config, kernel *core.Kernel) string {
	if cfg != nil && strings.TrimSpace(cfg.Cwd) != "" {
		return absCleanPath(cfg.Cwd)
	}
	if kernel != nil && kernel.Config != nil && strings.TrimSpace(kernel.Config.Cwd) != "" {
		return absCleanPath(kernel.Config.Cwd)
	}
	if wd, err := os.Getwd(); err == nil && strings.TrimSpace(wd) != "" {
		return absCleanPath(wd)
	}
	if def, err := core.DefaultConfig(); err == nil && def != nil && strings.TrimSpace(def.Cwd) != "" {
		return absCleanPath(def.Cwd)
	}
	return absCleanPath(".")
}

func newLazyTrustChecker() func(dir string) bool {
	cache := make(map[string]bool)
	return func(dir string) bool {
		clean := absCleanPath(dir)
		if v, ok := cache[clean]; ok {
			return v
		}
		status, err := core.Trust(clean)
		trusted := err == nil && status != nil && *status
		cache[clean] = trusted
		return trusted
	}
}

func unaskedProjectDirs(cwd string) ([]string, error) {
	projects := core.Projects(cwd)
	var out []string
	for _, dir := range projects {
		status, err := core.Trust(dir)
		if err != nil {
			return nil, err
		}
		if status == nil {
			out = append(out, dir)
		}
	}
	return out, nil
}

func untrustedProjectDirs(cwd string) ([]string, error) {
	projects := core.Projects(cwd)
	var out []string
	for _, dir := range projects {
		status, err := core.Trust(dir)
		if err != nil {
			out = append(out, dir)
			continue
		}
		if status == nil || !*status {
			out = append(out, dir)
		}
	}
	return out, nil
}

func isTrustedProjectSubdir(subDir, expectedBase string, isTrusted func(string) bool) bool {
	cleanSub := absCleanPath(subDir)
	if !isExistingDir(cleanSub) {
		return false
	}
	if !isTrusted(filepath.Dir(cleanSub)) {
		return false
	}
	resolved, err := filepath.EvalSymlinks(cleanSub)
	if err != nil {
		return false
	}
	canon := filepath.Clean(resolved)
	if filepath.Base(canon) != expectedBase || !isExistingDir(canon) {
		return false
	}
	return isTrusted(filepath.Dir(canon))
}

// TrustExtension prüft über den Before-Hook auf "kernel.run" (Order 1) unvertraute
// Projektordner aus core.Projects(cwd) und stellt den Befehl /trust [off] bereit.
type TrustExtension struct {
	Config   *core.Config
	Hooks    *core.HookRegistry
	Commands *core.CommandRegistry
	Kernel   *core.Kernel
	Store    *chat.Store
	Agent    *agent.Agent
	UI       *core.UI

	OrigArgs        []string
	ChooseFunc      func(ctx context.Context, dirs []string) (string, error)
	ExecFunc        func(argv0 string, argv []string, envv []string) error
	ExecutableFunc  func() (string, error)
	CommandPathFunc func() string
	ReloadFunc      func(ctx context.Context) error
	IsTurnActive    func() bool

	inSession atomic.Bool
}

// NewTrustExtension erzeugt eine konfigurierte TrustExtension.
func NewTrustExtension(
	cfg *core.Config,
	hooks *core.HookRegistry,
	cmds *core.CommandRegistry,
	kernel *core.Kernel,
	store *chat.Store,
	ag *agent.Agent,
	ui *core.UI,
) *TrustExtension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if cmds == nil {
		cmds = core.Commands
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &TrustExtension{
		Config:   cfg,
		Hooks:    hooks,
		Commands: cmds,
		Kernel:   kernel,
		Store:    store,
		Agent:    ag,
		UI:       ui,
	}
}

func (t *TrustExtension) hooks() *core.HookRegistry {
	if t != nil && t.Hooks != nil {
		return t.Hooks
	}
	return core.Hooks
}

func (t *TrustExtension) commands() *core.CommandRegistry {
	if t != nil && t.Commands != nil {
		return t.Commands
	}
	if t != nil && t.Kernel != nil && t.Kernel.Commands != nil {
		return t.Kernel.Commands
	}
	return core.Commands
}

func (t *TrustExtension) ui() *core.UI {
	if t != nil && t.UI != nil {
		return t.UI
	}
	return core.DefaultUI
}

func (t *TrustExtension) config() *core.Config {
	if t != nil && t.Config != nil {
		return t.Config
	}
	if t != nil && t.Kernel != nil && t.Kernel.Config != nil {
		return t.Kernel.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

func (t *TrustExtension) currentCwd() string {
	return resolveExtensionCwd(t.Config, t.Kernel)
}

func (t *TrustExtension) commandPath() string {
	if t != nil && t.CommandPathFunc != nil {
		return t.CommandPathFunc()
	}
	return core.CommandPath()
}

func (t *TrustExtension) turnActive() bool {
	if t != nil && t.IsTurnActive != nil {
		return t.IsTurnActive()
	}
	if t != nil && t.Agent != nil {
		return !t.Agent.Idle()
	}
	return false
}

func isTrustCommandArgv(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	head := strings.TrimSpace(argv[0])
	if strings.HasPrefix(head, "/") {
		head = strings.TrimPrefix(head, "/")
	} else if strings.HasPrefix(head, "--") {
		head = strings.TrimPrefix(head, "--")
	} else if strings.HasPrefix(head, "-") && len(head) > 1 {
		head = strings.TrimPrefix(head, "-")
	}
	return strings.EqualFold(strings.TrimSpace(head), "trust")
}

func parseTrustChoiceInput(answer string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "trust", "t", "y", "yes", "j", "ja":
		return "trust", true
	case "skip", "s", "n", "no", "nein", "":
		return "skip", true
	default:
		return "", false
	}
}

func parseTrustAnswer(answer string) bool {
	choice, ok := parseTrustChoiceInput(answer)
	return ok && choice == "trust"
}

func isTrustChoice(res any) bool {
	switch v := res.(type) {
	case bool:
		return v
	case string:
		return parseTrustAnswer(v)
	default:
		return false
	}
}

func (t *TrustExtension) promptChooseDialog(ctx context.Context, dirs []string) (string, error) {
	ui := t.ui()
	safeDirs := make([]string, len(dirs))
	for i, dir := range dirs {
		safeDirs[i] = core.SanitizeTerminalText(dir)
	}
	box := NewBox()
	box.Label = "Untrusted project folders"
	box.Note = strings.Join(safeDirs, ", ")
	box.Choices = []Choice{
		{Value: "skip", Label: "skip", Description: "Skip – run /trust to trust later", Current: true},
		{Value: "trust", Label: "trust", Description: "Trust project folders and reload"},
	}
	chosen, cancelled, err := runDialog(ctx, t.hooks(), ui, box)
	if err != nil {
		return "", err
	}
	if cancelled || chosen != "trust" {
		ui.Write("Skipped – run /trust to trust later\n", core.WriteOptions{Color: "muted"})
		return "skip", nil
	}
	return "trust", nil
}

func (t *TrustExtension) promptChooseStdin(ctx context.Context, dirs []string) (string, error) {
	ui := t.ui()
	ui.Write("Untrusted project folders:\n", core.WriteOptions{Color: "warning"})
	for _, dir := range dirs {
		ui.Write("  "+core.SanitizeTerminalText(dir)+"\n", core.WriteOptions{})
	}
	for {
		ui.Write("Choose [trust/skip]: ", core.WriteOptions{Color: "highlight"})

		line, err := ui.Read(ctx)
		if err != nil {
			if errors.Is(err, io.EOF) {
				ui.Write("Skipped – run /trust to trust later\n", core.WriteOptions{Color: "muted"})
				return "skip", nil
			}
			return "", err
		}
		choice, ok := parseTrustChoiceInput(line)
		if !ok {
			ui.Write("Invalid choice. Please enter 'trust' or 'skip'.\n", core.WriteOptions{Color: "warning"})
			continue
		}
		if choice == "skip" {
			ui.Write("Skipped – run /trust to trust later\n", core.WriteOptions{Color: "muted"})
		}
		return choice, nil
	}
}

func (t *TrustExtension) restartWithOriginalArgs(argv []string) error {
	exe, err := resolveExecutableForExec(t.ExecutableFunc, t.ExecFunc != nil)
	if err != nil {
		return err
	}

	var origArgs []string
	if t.OrigArgs != nil {
		origArgs = append([]string(nil), t.OrigArgs...)
	} else if len(argv) > 0 {
		origArgs = append([]string(nil), argv...)
	}
	execArgv := append([]string{exe}, origArgs...)
	envv := startedEnvSlice(t.config())

	execFn := syscall.Exec
	if t.ExecFunc != nil {
		execFn = t.ExecFunc
	}
	if err := execFn(exe, execArgv, envv); err != nil {
		return fmt.Errorf("Restart after trust failed: %w", err)
	}
	return nil
}

func (t *TrustExtension) onKernelStart(_ *core.Call) error {
	t.inSession.Store(true)
	return nil
}

func (t *TrustExtension) onKernelRun(call *core.Call) error {
	var argv []string
	ctx := context.Background()
	if call != nil {
		if call.Context != nil {
			ctx = call.Context
		}
		if len(call.Args) > 0 {
			if passed, ok := call.Args[0].([]string); ok {
				argv = passed
			}
		}
	}
	if isTrustCommandArgv(argv) {
		return nil
	}

	unasked, err := unaskedProjectDirs(t.currentCwd())
	if err != nil {
		return err
	}
	if len(unasked) == 0 {
		return nil
	}

	ui := t.ui()
	interactive := ui != nil && ui.IsTTY != nil && ui.IsTTY()
	if !interactive {
		safeDirs := make([]string, len(unasked))
		for i, dir := range unasked {
			safeDirs[i] = core.SanitizeTerminalText(dir)
		}
		var stderr io.Writer = os.Stderr
		if ui != nil && ui.Stderr != nil {
			stderr = ui.Stderr
		}
		_, _ = fmt.Fprintf(
			stderr,
			"▲ Untrusted: %s (run: %s trust)\n",
			strings.Join(safeDirs, ", "),
			core.SanitizeTerminalText(t.commandPath()),
		)
		return nil
	}

	res, chooseErr := t.hooks().InvokeContext(ctx, "trust.choose", func(callCtx context.Context, _ *core.Call) (any, error) {
		if t.ChooseFunc != nil {
			return t.ChooseFunc(callCtx, unasked)
		}
		if asking(callCtx, t.hooks(), ui) {
			return t.promptChooseDialog(callCtx, unasked)
		}
		return t.promptChooseStdin(callCtx, unasked)
	}, unasked)
	if chooseErr != nil {
		return chooseErr
	}
	if !isTrustChoice(res) {
		return nil
	}

	for _, dir := range unasked {
		if err := core.SetTrust(dir, true); err != nil {
			return err
		}
	}
	if err := t.restartWithOriginalArgs(argv); err != nil {
		return err
	}
	if call != nil {
		call.SetResult(0)
	}
	return nil
}

func (t *TrustExtension) runTrustCommand(ctx context.Context, args string) (int, error) {
	fields := commandFieldArgs(ctx, args)
	_, fromArgv := core.CommandArgsFromContext(ctx)
	ui := t.ui()
	trusted := true
	if len(fields) == 0 && !fromArgv && asking(ctx, t.hooks(), ui) {
		box := NewBox()
		box.Label = "Trust project folders"
		box.Choices = []Choice{
			{Value: "skip", Label: "skip", Description: "Cancel without changing trust", Current: true},
			{Value: "trust", Label: "trust", Description: "Trust project folders ab CWD"},
			{Value: "off", Label: "off", Description: "Take the trust back"},
		}
		chosen, cancelled, err := runDialog(ctx, t.hooks(), ui, box)
		if err != nil {
			return 1, err
		}
		if cancelled || chosen == "" || chosen == "skip" {
			return 0, nil
		}
		trusted = chosen != "off"
	} else if len(fields) == 1 {
		opt := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(fields[0])), "--")
		if opt != "off" {
			return 1, errors.New("Usage: /trust [off]")
		}
		trusted = false
	} else if len(fields) > 1 {
		return 1, errors.New("Usage: /trust [off]")
	}

	cwd := t.currentCwd()
	projects := core.Projects(cwd)
	if len(projects) == 0 {
		ui.Write("No project folders found\n", core.WriteOptions{})
		return 0, nil
	}

	for _, dir := range projects {
		if err := core.SetTrust(dir, trusted); err != nil {
			return 1, err
		}
	}

	safeProjects := make([]string, len(projects))
	for i, dir := range projects {
		safeProjects[i] = core.SanitizeTerminalText(dir)
	}
	if trusted {
		ui.Write(fmt.Sprintf("Trusted: %s\n", strings.Join(safeProjects, ", ")), core.WriteOptions{})
	} else {
		ui.Write(fmt.Sprintf("Untrusted: %s\n", strings.Join(safeProjects, ", ")), core.WriteOptions{})
	}

	if fromArgv && !t.inSession.Load() {
		return 0, nil
	}

	if t.ReloadFunc != nil {
		if err := t.ReloadFunc(ctx); err != nil {
			return 1, err
		}
		return 0, nil
	}
	if t.ExecFunc != nil {
		if err := reloadProcess(
			ctx,
			t.config(),
			t.hooks(),
			t.Store,
			t.Agent,
			t.ExecutableFunc,
			t.ExecFunc,
			t.turnActive(),
		); err != nil {
			return 1, err
		}
		return 0, nil
	}
	if cmds := t.commands(); cmds != nil {
		if _, ok := cmds.Find("reload"); ok {
			return cmds.Run(ctx, "/reload")
		}
	}
	if err := reloadProcess(
		ctx,
		t.config(),
		t.hooks(),
		t.Store,
		t.Agent,
		t.ExecutableFunc,
		nil,
		t.turnActive(),
	); err != nil {
		return 1, err
	}
	return 0, nil
}

func (t *TrustExtension) trustCommand() core.Command {
	return core.Command{
		Name:        "trust",
		Description: "Vertraut Projektordnern ab CWD aufwärts oder entzieht Vertrauen ([off])",
		Options: map[string]string{
			"off": "Take the trust back",
		},
		Run: t.runTrustCommand,
	}
}

// RegisterHooks registriert die Hooks "kernel.run" (Before, Order 1) und "kernel.start".
func (t *TrustExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.Before("kernel.run", 1, t.onKernelRun)
	hooks.After("kernel.start", -100, t.onKernelStart)
}

// RegisterCommands registriert /trust in cmds.
func (t *TrustExtension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(t.trustCommand())
}

// Register registriert Hooks und Commands der TrustExtension.
func (t *TrustExtension) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	t.RegisterHooks(hooks)
	t.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte trust-Plugin für die PluginRegistry.
func (t *TrustExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "trust",
		Meta: core.PluginMeta{
			Description: "Projekt-Vertrauensprüfung beim Start und /trust-Befehl",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.Before("kernel.run", 1, t.onKernelRun)
			reg.After("kernel.start", -100, t.onKernelStart)
			reg.RegisterCommand(t.trustCommand())
		},
	}
}
