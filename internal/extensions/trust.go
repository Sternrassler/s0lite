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
	"github.com/Sternrassler/s0lite/internal/extensions/tui"
)

func ShortenHome(path string) string {
	clean := core.AbsClean(path)
	home := core.UserHomeDir()
	if home == "" || home == "." {
		return clean
	}
	cleanHome := core.AbsClean(home)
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
		if after, ok := strings.CutPrefix(clean, prefix); ok {
			return "~" + string(filepath.Separator) + after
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

func ResolveExtensionCwd(cfg *core.Config, kernel *core.Kernel) string {
	if cfg != nil && strings.TrimSpace(cfg.Cwd) != "" {
		return core.AbsClean(cfg.Cwd)
	}
	if kernel != nil && kernel.Config != nil && strings.TrimSpace(kernel.Config.Cwd) != "" {
		return core.AbsClean(kernel.Config.Cwd)
	}
	if wd, err := os.Getwd(); err == nil && strings.TrimSpace(wd) != "" {
		return core.AbsClean(wd)
	}
	if def, err := core.DefaultConfig(); err == nil && def != nil && strings.TrimSpace(def.Cwd) != "" {
		return core.AbsClean(def.Cwd)
	}
	return core.AbsClean(".")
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

func untrustedProjectDirs(cwd string) []string {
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
	return out
}

func isTrustedProjectSubdir(subDir, expectedBase string, isTrusted func(string) bool) bool {
	cleanSub := core.AbsClean(subDir)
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
	sessionExtensionDeps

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
	return &TrustExtension{
		sessionExtensionDeps: newSessionExtensionDeps(cfg, hooks, cmds, kernel, store, ag, ui),
	}
}

func (t *TrustExtension) currentCwd() string {
	return ResolveExtensionCwd(t.Config, t.Kernel)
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
	if after, ok := strings.CutPrefix(head, "/"); ok {
		head = after
	} else if after, ok := strings.CutPrefix(head, "--"); ok {
		head = after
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

func (t *TrustExtension) PromptChooseDialog(ctx context.Context, dirs []string) (string, error) {
	ui := t.ui()
	safeDirs := make([]string, len(dirs))
	for i, dir := range dirs {
		safeDirs[i] = core.SanitizeTerminalText(dir)
	}
	box := tui.NewBox()
	box.Label = "Untrusted project folders"
	box.Note = strings.Join(safeDirs, ", ")
	box.Choices = []tui.Choice{
		{Value: "skip", Label: "skip", Description: "Skip – run /trust to trust later", Current: true},
		{Value: "trust", Label: "trust", Description: "Trust project folders and reload"},
	}
	chosen, cancelled, err := tui.RunHookDialog(ctx, t.hooks(), ui, box)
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
	exe, err := core.ResolveExecutableForExec(t.ExecutableFunc, t.ExecFunc != nil)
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
	envv := core.StartedEnvSlice(t.config())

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

	res, chooseErr := t.hooks().InvokeContext(ctx, core.HookTrustChoose, func(callCtx context.Context, _ *core.Call) (any, error) {
		if t.ChooseFunc != nil {
			return t.ChooseFunc(callCtx, unasked)
		}
		if core.Asking(callCtx, t.hooks(), ui) {
			return t.PromptChooseDialog(callCtx, unasked)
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
	fields := core.CommandFieldArgs(ctx, args)
	_, fromArgv := core.CommandArgsFromContext(ctx)
	ui := t.ui()
	trusted := true
	switch {
	case len(fields) == 0 && !fromArgv && core.Asking(ctx, t.hooks(), ui):
		box := tui.NewBox()
		box.Label = "Trust project folders"
		box.Choices = []tui.Choice{
			{Value: "skip", Label: "skip", Description: "Cancel without changing trust", Current: true},
			{Value: "trust", Label: "trust", Description: "Trust project folders ab CWD"},
			{Value: "off", Label: "off", Description: "Take the trust back"},
		}
		chosen, cancelled, err := tui.RunHookDialog(ctx, t.hooks(), ui, box)
		if err != nil {
			return 1, err
		}
		if cancelled || chosen == "" || chosen == "skip" {
			return 0, nil
		}
		trusted = chosen != "off"
	case len(fields) == 1:
		opt := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(fields[0])), "--")
		if opt != "off" {
			return 1, errors.New("Usage: /trust [off]")
		}
		trusted = false
	case len(fields) > 1:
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
		if err := ReloadProcess(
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
	if err := ReloadProcess(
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

// Plugin liefert das gebündelte trust-Plugin für die PluginRegistry.
func (t *TrustExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "trust",
		Meta: core.PluginMeta{
			Description: "Projekt-Vertrauensprüfung beim Start und /trust-Befehl",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.Before(core.HookKernelRun, 1, t.onKernelRun)
			reg.After(core.HookKernelStart, -100, t.onKernelStart)
			reg.RegisterCommand(t.trustCommand())
		},
	}
}
