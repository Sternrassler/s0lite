package extensions

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func canonicalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestBranchExtensionReadsBranchDetachedWorktreeAndGuardsSymlinks(t *testing.T) {
	base := canonicalTempDir(t)

	// 1. Außerhalb Git-Repo -> leer.
	nonRepo := filepath.Join(base, "no-repo")
	if err := os.MkdirAll(nonRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := readGitBranch(nonRepo); got != "" {
		t.Fatalf("Außerhalb Repo erwartet '', bekam %q", got)
	}

	// 2. Normales Repo mit Unterverzeichnis und ref: refs/heads/feat/statusline.
	repo := filepath.Join(base, "repo")
	sub := filepath.Join(repo, "a", "b")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".git", "HEAD"), []byte("ref: refs/heads/feat/statusline\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readGitBranch(sub); got != "feat/statusline" {
		t.Fatalf("Branch aus Unterverzeichnis = %q, erwartet feat/statusline", got)
	}

	// 3. Detached HEAD -> 7-stelliger Kurz-SHA.
	sha := "0123456789abcdef0123456789abcdef01234567"
	if err := os.WriteFile(filepath.Join(repo, ".git", "HEAD"), []byte(sha+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readGitBranch(sub); got != "0123456" {
		t.Fatalf("Detached HEAD = %q, erwartet 0123456", got)
	}

	// 4. Worktree via .git-Datei (gitdir: ...).
	wt := filepath.Join(base, "worktree")
	wtGitDir := filepath.Join(repo, ".git", "worktrees", "wt1")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtGitDir, "HEAD"), []byte("ref: refs/heads/wt-branch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: ../repo/.git/worktrees/wt1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readGitBranch(wt); got != "wt-branch" {
		t.Fatalf("Worktree Branch = %q, erwartet wt-branch", got)
	}

	// 5. Symlink auf .git/HEAD wird per O_NOFOLLOW abgelehnt.
	symRepo := filepath.Join(base, "symrepo")
	if err := os.MkdirAll(filepath.Join(symRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	secretTarget := filepath.Join(base, "target.txt")
	if err := os.WriteFile(secretTarget, []byte("ref: refs/heads/evil\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretTarget, filepath.Join(symRepo, ".git", "HEAD")); err != nil {
		t.Fatal(err)
	}
	if got := readGitBranch(symRepo); got != "" {
		t.Fatalf("Symlink-HEAD muss abgelehnt werden, bekam %q", got)
	}

	// 5b. Zwischen-Symlink im Worktree-gitdir-Pfad (relativ und absolut) wird abgelehnt.
	realGitTarget := filepath.Join(base, "outside-gitdir")
	if err := os.MkdirAll(realGitTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realGitTarget, "HEAD"), []byte("ref: refs/heads/escaped\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	midLink := filepath.Join(base, "midlink")
	if err := os.Symlink(realGitTarget, midLink); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(realGitTarget, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realGitTarget, "nested", "HEAD"), []byte("ref: refs/heads/escaped-nested\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wtMidSymRel := filepath.Join(base, "wt-midsym-rel")
	if err := os.MkdirAll(wtMidSymRel, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtMidSymRel, ".git"), []byte("gitdir: ../midlink/nested\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readGitBranch(wtMidSymRel); got != "" {
		t.Fatalf("Relativer Zwischen-Symlink im gitdir-Pfad muss abgelehnt werden, bekam %q", got)
	}
	wtMidSymAbs := filepath.Join(base, "wt-midsym-abs")
	if err := os.MkdirAll(wtMidSymAbs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtMidSymAbs, ".git"), []byte("gitdir: "+filepath.Join(midLink, "nested")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readGitBranch(wtMidSymAbs); got != "" {
		t.Fatalf("Absoluter Zwischen-Symlink im gitdir-Pfad muss abgelehnt werden, bekam %q", got)
	}

	// 6. Statusline-Hook integration.
	hooks := core.NewHookRegistry()
	cfg, err := core.NewConfigWithHooks(wt, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	origWd, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(origWd) })
	if err := os.Chdir(wt); err != nil {
		t.Fatal(err)
	}
	ext := NewBranchExtension(cfg, hooks)
	testutil.InitPlugin(ext.Plugin(), hooks, nil)

	var items []Item
	if _, err := hooks.Invoke("statusline.items", nil, &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Title != "branch" || items[0].Text != "⌥ wt-branch" {
		t.Fatalf("Statusline-Item unerwartet: %#v", items)
	}
}

func TestBranchRejectsSymlinkInCommonPrefix(t *testing.T) {
	base := canonicalTempDir(t)
	realRoot := filepath.Join(base, "real")
	realWt := filepath.Join(realRoot, "worktree")
	realGitDir := filepath.Join(realRoot, "gitdir")
	if err := os.MkdirAll(realWt, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(realGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realGitDir, "HEAD"), []byte("ref: refs/heads/prefix-escape\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	prefixLink := filepath.Join(base, "link")
	if err := os.Symlink(realRoot, prefixLink); err != nil {
		t.Fatal(err)
	}
	// Worktree unter /.../link/worktree verweist via gitdir auf /.../link/gitdir (gemeinsamer Symlink-Präfix).
	if err := os.WriteFile(filepath.Join(realWt, ".git"), []byte("gitdir: "+filepath.Join(prefixLink, "gitdir")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readGitBranch(filepath.Join(prefixLink, "worktree")); got != "" {
		t.Fatalf("Symlink im gemeinsamen Präfix muss abgelehnt werden, bekam %q", got)
	}
	if got := readGitBranch(realWt); got != "" {
		t.Fatalf("Absolutes gitdir über Symlink-Präfix muss auch aus realem Worktree abgelehnt werden, bekam %q", got)
	}

	// Gültiges absolutes gitdir ohne Symlinks funktioniert weiterhin.
	validWt := filepath.Join(base, "valid-wt")
	if err := os.MkdirAll(validWt, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(validWt, ".git"), []byte("gitdir: "+realGitDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readGitBranch(validWt); got != "prefix-escape" {
		t.Fatalf("Gültiger absoluter gitdir-Pfad = %q, erwartet prefix-escape", got)
	}
}

func TestBranchRejectsFIFOAndRelativeSymlinkAndResolvesTrustedWorkdir(t *testing.T) {
	base := canonicalTempDir(t)

	// 1. Named Pipe (FIFO) als .git im übergeordneten Verzeichnis darf nicht blockieren.
	fifoParent := filepath.Join(base, "fifo-parent")
	fifoSub := filepath.Join(fifoParent, "sub")
	if err := os.MkdirAll(fifoSub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(fifoParent, ".git"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan string, 1)
	go func() {
		done <- readGitBranch(fifoSub)
	}()
	select {
	case got := <-done:
		if got != "" {
			t.Fatalf("FIFO-.git muss '' liefern, bekam %q", got)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("readGitBranch blockiert durch FIFO-.git")
	}

	// 2. Named Pipe (FIFO) als .git/HEAD darf nicht blockieren.
	fifoHeadRepo := filepath.Join(base, "fifo-head")
	if err := os.MkdirAll(filepath.Join(fifoHeadRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(fifoHeadRepo, ".git", "HEAD"), 0o600); err != nil {
		t.Fatal(err)
	}
	doneHead := make(chan string, 1)
	go func() {
		doneHead <- readGitBranch(fifoHeadRepo)
	}()
	select {
	case got := <-doneHead:
		if got != "" {
			t.Fatalf("FIFO-HEAD muss '' liefern, bekam %q", got)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("readGitBranch blockiert durch FIFO-HEAD")
	}

	// 3. Relativer Symlink innerhalb desselben Repo-Roots (.git/HEAD -> target) wird abgelehnt.
	relSymRepo := filepath.Join(base, "rel-sym-repo")
	if err := os.MkdirAll(filepath.Join(relSymRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(relSymRepo, ".git", "REAL_HEAD"), []byte("ref: refs/heads/evil-rel\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("REAL_HEAD", filepath.Join(relSymRepo, ".git", "HEAD")); err != nil {
		t.Fatal(err)
	}
	if got := readGitBranch(relSymRepo); got != "" {
		t.Fatalf("Relativer Symlink auf HEAD muss abgelehnt werden, bekam %q", got)
	}

	// 4. Reftable-Platzhalter refs/heads/.invalid liefert "".
	reftableRepo := filepath.Join(base, "reftable-repo")
	if err := os.MkdirAll(filepath.Join(reftableRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reftableRepo, ".git", "HEAD"), []byte("ref: refs/heads/.invalid\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readGitBranch(reftableRepo); got != "" {
		t.Fatalf("Reftable .invalid muss '' liefern, bekam %q", got)
	}

	// 5. Vertrauenswürdiges Arbeitsverzeichnis über Symlink-Pfad (z. B. ~/code -> /data/code):
	// CurrentBranch löst das Arbeitsverzeichnis per EvalSymlinks auf und liest den echten Branch,
	// statt an einem Dotfiles-Repo im Elternverzeichnis hängenzubleiben.
	outerHome := filepath.Join(base, "outer-home")
	if err := os.MkdirAll(filepath.Join(outerHome, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outerHome, ".git", "HEAD"), []byte("ref: refs/heads/dotfiles\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	realProject := filepath.Join(base, "data", "myproj")
	if err := os.MkdirAll(filepath.Join(realProject, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realProject, ".git", "HEAD"), []byte("ref: refs/heads/main-real\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	homeProjLink := filepath.Join(outerHome, "code")
	if err := os.Symlink(realProject, homeProjLink); err != nil {
		t.Fatal(err)
	}
	cfg, err := core.NewConfig(homeProjLink, "")
	if err != nil {
		t.Fatal(err)
	}
	origWd, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(origWd) })
	if err := os.Chdir(homeProjLink); err != nil {
		t.Fatal(err)
	}
	ext := NewBranchExtension(cfg, nil)
	if got := ext.CurrentBranch(); got != "main-real" {
		t.Fatalf("CurrentBranch im Symlink-Arbeitsverzeichnis = %q, erwartet main-real", got)
	}
}
