package shellguard

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sternrassler/s0lite/internal/testutil"
)

func TestAnalyzeTerminalCommandMatrix(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		cmd          string
		wantDelivery bool
		wantBlock    bool
		wantGitPush  bool
		wantGhDeliv  bool
	}{
		// Read-only commands
		{name: "read-only git status", cmd: "git status --short", wantDelivery: false},
		{name: "read-only git log", cmd: "git log -n 5 --oneline", wantDelivery: false},
		{name: "read-only gh pr view", cmd: "gh pr view 42 --json state", wantDelivery: false},
		{name: "read-only gh api get", cmd: "gh api repos/acme/app/pulls/1", wantDelivery: false},
		{name: "quoted delivery in echo", cmd: `echo "git push origin main && gh pr merge"`, wantDelivery: false},
		{name: "heredoc body ignored as data", cmd: "cat <<'EOF'\ngit push origin main\ngh release create v1.0.0\nEOF", wantDelivery: false},
		{name: "commented out delivery", cmd: "git status # git push origin main", wantDelivery: false},

		// Direct & wrapped delivery commands
		{name: "git push", cmd: "git push origin main", wantDelivery: true, wantGitPush: true},
		{name: "git -C subdir push", cmd: "git -C sub push origin HEAD:main", wantDelivery: true, wantGitPush: true},
		{name: "bash -c read-only allowed", cmd: `bash -c "git status --short"`, wantDelivery: false},
		{name: "command wrapper git push", cmd: "command git push origin main", wantDelivery: true, wantGitPush: true},
		{name: "env benign var git push", cmd: "env LC_ALL=C git push origin main", wantDelivery: true, wantGitPush: true},
		{name: "gh pr create current branch", cmd: `gh pr create --title "t" --body "b"`, wantDelivery: true, wantGhDeliv: true},
		{name: "gh pr merge current branch", cmd: "gh pr merge --squash", wantDelivery: true, wantGhDeliv: true},
		{name: "gh release create", cmd: "gh release create v0.3.8 --notes ok", wantDelivery: true, wantGhDeliv: true},

		// Fail-closed blocks on indirect/unverifiable delivery
		{name: "ansi-c quoted command blocked", cmd: "$'git' $'push' origin main", wantBlock: true},
		{name: "bash -c delivery blocked", cmd: `bash -c "git push origin main"`, wantBlock: true},
		{name: "sh -lc delivery blocked", cmd: `sh -lc 'gh pr create --title "t" --body "b"'`, wantBlock: true},
		{name: "gh pr merge explicit target blocked", cmd: "gh pr merge 17 --squash", wantBlock: true},
		{name: "gh api post mutation blocked", cmd: "gh api -X POST repos/acme/app/releases", wantBlock: true},

		// Fail-closed blocks
		{name: "unterminated single quote", cmd: "echo 'git push", wantBlock: true},
		{name: "unterminated double quote", cmd: `git commit -m "open`, wantBlock: true},
		{name: "dynamic command substitution command name", cmd: "$(echo git) push origin main", wantBlock: true},
		{name: "dynamic backtick subcommand", cmd: "git `echo push` origin main", wantBlock: true},
		{name: "env GIT_DIR override on push", cmd: "GIT_DIR=/tmp/evil git push origin main", wantBlock: true},
		{name: "shell alias definition blocked", cmd: "alias gp='git push'", wantBlock: true},
		{name: "chained double delivery blocked", cmd: "git push origin main && gh pr create --fill", wantBlock: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			intent, blockReason := AnalyzeTerminalCommand(tc.cmd)
			if tc.wantBlock {
				if blockReason == "" {
					t.Fatalf("expected fail-closed blockReason for %q, got empty (intent=%+v)", tc.cmd, intent)
				}
				return
			}
			if blockReason != "" {
				t.Fatalf("unexpected blockReason for %q: %s", tc.cmd, blockReason)
			}
			if (intent != nil) != tc.wantDelivery {
				t.Fatalf("delivery=%v, want %v for %q (intent=%+v)", intent != nil, tc.wantDelivery, tc.cmd, intent)
			}
			if intent != nil {
				if intent.IsGitPush != tc.wantGitPush {
					t.Fatalf("IsGitPush=%v, want %v", intent.IsGitPush, tc.wantGitPush)
				}
				if intent.IsGhDelivery != tc.wantGhDeliv {
					t.Fatalf("IsGhDelivery=%v, want %v", intent.IsGhDelivery, tc.wantGhDeliv)
				}
			}
		})
	}
}

func TestHasRelativeCdAndApplyPhysicalDirChanges(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	sub := filepath.Join(base, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	intent := &DeliveryIntent{
		DirChanges: []DirChange{{Path: "sub", IsCd: true}},
	}
	if !HasRelativeCd(intent) {
		t.Fatal("expected HasRelativeCd=true")
	}
	resolved, errMsg := applyPhysicalDirChanges(base, intent.DirChanges, "git push")
	if errMsg != "" {
		t.Fatalf("unexpected error: %s", errMsg)
	}
	if filepath.Base(resolved) != "sub" {
		t.Fatalf("resolved=%q, want suffix sub", resolved)
	}

	_, missingErr := applyPhysicalDirChanges(base, []DirChange{{Path: "does-not-exist", IsCd: true}}, "git push")
	if missingErr == "" {
		t.Fatal("expected error for non-existent directory")
	}
}

func TestResolvePendingDeliveryIntentGitAliases(t *testing.T) {
	t.Parallel()

	repo := testutil.CanonicalTempDir(t)
	testutil.RunGit(t, repo, nil, "init", "-b", "main")
	testutil.RunGit(t, repo, nil, "config", "alias.st", "status")
	testutil.RunGit(t, repo, nil, "config", "alias.ship", "push origin main")

	stIntent, block := AnalyzeTerminalCommand("git st")
	if block != "" {
		t.Fatalf("unexpected block for git st: %s", block)
	}
	if stIntent != nil {
		resolved, _, isDeliv, errMsg := ResolvePendingDeliveryIntent(context.Background(), repo, stIntent)
		if errMsg != "" || isDeliv || resolved != nil {
			t.Fatalf("expected benign git st alias to resolve to non-delivery, got isDeliv=%v err=%q resolved=%+v", isDeliv, errMsg, resolved)
		}
	}

	shipIntent, block := AnalyzeTerminalCommand("git ship")
	if block != "" || shipIntent == nil {
		t.Fatalf("expected pending alias intent for git ship, got intent=%+v block=%q", shipIntent, block)
	}
	resolved, cwd, isDeliv, errMsg := ResolvePendingDeliveryIntent(context.Background(), repo, shipIntent)
	if errMsg != "" || !isDeliv || resolved == nil || !resolved.IsGitPush {
		t.Fatalf("expected git ship alias to resolve to git push delivery, got isDeliv=%v err=%q resolved=%+v", isDeliv, errMsg, resolved)
	}
	if !strings.EqualFold(filepath.Clean(cwd), filepath.Clean(repo)) {
		t.Fatalf("resolved cwd=%q, want %q", cwd, repo)
	}
}
