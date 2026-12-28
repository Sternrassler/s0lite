package session

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/Sternrassler/s0lite/internal/core"
)

const maxGitFileBytes = 4096

// BranchExtension zeigt den aktuellen Git-Branch (oder Kurz-SHA bei detached HEAD)
// als Statusline-core.StatusItem "branch" (Order -5) ohne externen git-Subprozess an.
type BranchExtension struct {
	Config *core.Config
	Hooks  *core.HookRegistry
}

// NewBranchExtension erzeugt eine konfigurierte BranchExtension.
func NewBranchExtension(cfg *core.Config, hooks *core.HookRegistry) *BranchExtension {
	if hooks == nil {
		hooks = core.NewHookRegistry()
	}
	return &BranchExtension{
		Config: cfg,
		Hooks:  hooks,
	}
}

func (b *BranchExtension) config() *core.Config {
	if b != nil && b.Config != nil {
		return b.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

func resolveTrustedWorkDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil && strings.TrimSpace(resolved) != "" {
		return resolved
	}
	return dir
}

func (b *BranchExtension) currentDir() string {
	if wd, err := os.Getwd(); err == nil && strings.TrimSpace(wd) != "" {
		return resolveTrustedWorkDir(wd)
	}
	if cfg := b.config(); cfg != nil && strings.TrimSpace(cfg.Cwd) != "" {
		return resolveTrustedWorkDir(cfg.Cwd)
	}
	return ""
}

// CurrentBranch liest den aktuellen Git-Branch (oder 7-stelligen Kurz-SHA bei detached HEAD)
// sicher ohne Symlink-Verfolgung aus .git/HEAD aus. Außerhalb eines Repos liefert sie "".
func (b *BranchExtension) CurrentBranch() string {
	return readGitBranch(b.currentDir())
}

func (b *BranchExtension) onStatuslineItems(call *core.Call) error {
	text := ""
	if branch := b.CurrentBranch(); branch != "" {
		text = "⌥ " + branch
	}
	core.AppendStatusItem(call, core.StatusItem{
		Title: "branch",
		Text:  text,
	})
	return nil
}

// Plugin liefert das gebündelte branch-Plugin für die PluginRegistry.
func (b *BranchExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "branch",
		Meta: core.PluginMeta{
			Description: "Aktueller Git-Branch für die Statuszeile",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After(core.HookStatuslineItems, -5, b.onStatuslineItems)
		},
	}
}

func readRegularFileFromRoot(root *os.Root, name string, maxBytes int64) ([]byte, bool) {
	if root == nil {
		return nil, false
	}
	// Vorab per Lstat prüfen (verhindert Symlink- und FIFO-Öffnen) und mit O_NONBLOCK öffnen,
	// damit eine Named Pipe (FIFO) im TOCTOU-Fenster die UI nicht blockiert.
	lfi, err := root.Lstat(name)
	if err != nil || lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() || lfi.Size() > maxBytes {
		return nil, false
	}
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxBytes {
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || int64(len(raw)) > maxBytes {
		return nil, false
	}
	return raw, true
}

func hasControlRune(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func isGitHex(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func parseSingleLineGitFile(raw []byte) (string, bool) {
	if bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
		return "", false
	}
	var nonEmpty []string
	for line := range strings.SplitSeq(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			nonEmpty = append(nonEmpty, trimmed)
		}
	}
	if len(nonEmpty) != 1 || hasControlRune(nonEmpty[0]) {
		return "", false
	}
	return nonEmpty[0], true
}

func splitAbsPathComponents(absPath string) (string, []string) {
	cleaned := filepath.Clean(absPath)
	vol := filepath.VolumeName(cleaned)
	rest := strings.TrimPrefix(cleaned, vol)
	sep := string(filepath.Separator)
	root := vol + sep
	trimmed := strings.TrimPrefix(rest, sep)
	if trimmed == "" {
		return root, nil
	}
	return root, strings.Split(trimmed, sep)
}

func closeRootStack(stack []*os.Root) {
	for _, s := range slices.Backward(stack) {
		if s != nil {
			_ = s.Close()
		}
	}
}

func closeIntermediateRoots(stack []*os.Root) *os.Root {
	if len(stack) == 0 {
		return nil
	}
	leaf := stack[len(stack)-1]
	for i := len(stack) - 2; i >= 0; i-- {
		if stack[i] != nil {
			_ = stack[i].Close()
		}
	}
	return leaf
}

func openChildDirNofollow(parent *os.Root, name string) (*os.Root, bool) {
	if parent == nil || name == "" || name == "." || name == ".." {
		return nil, false
	}
	// Vorab per Lstat prüfen, sodass auch relative Symlinks innerhalb desselben Eltern-Roots
	// strikt abgelehnt werden.
	fi, err := parent.Lstat(name)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return nil, false
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, false
	}
	return child, true
}

// openRootChain öffnet jede Pfadkomponente ab der Dateisystemwurzel per Lstat + os.Root.OpenRoot
// ohne jegliche Symlink-Verfolgung (auch keine relativen Symlinks innerhalb eines Roots).
func openRootChain(absDir string) ([]*os.Root, bool) {
	rootVol, parts := splitAbsPathComponents(absDir)
	r0, err := os.OpenRoot(rootVol)
	if err != nil {
		return nil, false
	}
	stack := []*os.Root{r0}
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		next, ok := openChildDirNofollow(stack[len(stack)-1], part)
		if !ok {
			closeRootStack(stack)
			return nil, false
		}
		stack = append(stack, next)
	}
	return stack, true
}

func openRelativeDirRootNofollow(baseDir, rawTarget string) (*os.Root, bool) {
	stack, ok := openRootChain(baseDir)
	if !ok {
		return nil, false
	}
	for part := range strings.SplitSeq(filepath.ToSlash(rawTarget), "/") {
		switch part {
		case "", ".":
			continue
		case "..":
			if len(stack) <= 1 {
				closeRootStack(stack)
				return nil, false
			}
			_ = stack[len(stack)-1].Close()
			stack = stack[:len(stack)-1]
		default:
			next, ok := openChildDirNofollow(stack[len(stack)-1], part)
			if !ok {
				closeRootStack(stack)
				return nil, false
			}
			stack = append(stack, next)
		}
	}
	return closeIntermediateRoots(stack), true
}

func openAbsDirRootNofollow(absTarget string) (*os.Root, bool) {
	stack, ok := openRootChain(absTarget)
	if !ok {
		return nil, false
	}
	return closeIntermediateRoots(stack), true
}

func openGitDirRootNofollow(startDir string) *os.Root {
	dir := strings.TrimSpace(startDir)
	if dir == "" {
		return nil
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil
	}
	dir = filepath.Clean(absDir)

	for {
		stack, ok := openRootChain(dir)
		if !ok {
			// Pfad enthält einen Symlink oder ist nicht sicher erreichbar -> nicht nach oben
			// weiterklettern (verhindert falschen Repo-Fund z. B. in $HOME).
			return nil
		}
		dirRoot := stack[len(stack)-1]
		if gitSub, ok := openChildDirNofollow(dirRoot, ".git"); ok {
			closeRootStack(stack)
			return gitSub
		}
		raw, isFile := readRegularFileFromRoot(dirRoot, ".git", maxGitFileBytes)
		closeRootStack(stack)
		if isFile {
			line, ok := parseSingleLineGitFile(raw)
			if !ok || !strings.HasPrefix(line, "gitdir:") {
				return nil
			}
			target := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
			if target == "" {
				return nil
			}
			if filepath.IsAbs(target) {
				resolved, ok := openAbsDirRootNofollow(target)
				if !ok {
					return nil
				}
				return resolved
			}
			resolved, ok := openRelativeDirRootNofollow(dir, target)
			if !ok {
				return nil
			}
			return resolved
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
		dir = parent
	}
}

func readGitBranch(startDir string) string {
	gitRoot := openGitDirRootNofollow(startDir)
	if gitRoot == nil {
		return ""
	}
	defer func() { _ = gitRoot.Close() }()
	raw, ok := readRegularFileFromRoot(gitRoot, "HEAD", maxGitFileBytes)
	if !ok {
		return ""
	}
	line, ok := parseSingleLineGitFile(raw)
	if !ok {
		return ""
	}
	if after, ok0 := strings.CutPrefix(line, "ref:"); ok0 {
		refTarget := strings.TrimSpace(after)
		if refTarget == "" {
			return ""
		}
		if refTarget == "refs/heads/.invalid" {
			return ""
		}
		if after, ok0 := strings.CutPrefix(refTarget, "refs/heads/"); ok0 {
			return after
		}
		return strings.TrimPrefix(refTarget, "refs/")
	}
	if isGitHex(line) {
		return line[:7]
	}
	return ""
}
