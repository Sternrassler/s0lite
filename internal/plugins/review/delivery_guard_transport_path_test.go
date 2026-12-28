package review

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Sternrassler/s0lite/internal/plugins/review/shellguard"
	"github.com/Sternrassler/s0lite/internal/terminal"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func TestDeliveryGuardGitTransportProtocolsAndExecutorFallbacks(t *testing.T) {
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)
	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	blockedCases := []struct {
		name string
		cmd  string
		want string
	}{
		// git ls-remote -u, protocol.* und ext::/fd:: Transport-URLs
		{name: "git ls-remote -u", cmd: `git ls-remote -u 'git push origin HEAD:main' /tmp/repo`, want: "--upload-pack"},
		{name: "git ls-remote -qu", cmd: `git ls-remote -qu 'git push' /tmp/repo`, want: "--upload-pack"},
		{name: "git -c protocol.ext.allow ls-remote ext::", cmd: `git -c protocol.ext.allow=always ls-remote 'ext::git push origin HEAD:main'`, want: "protocol.ext.allow"},
		{name: "git -c protocol.ext.allow fetch ext::", cmd: `git -c protocol.ext.allow=always fetch 'ext::git push origin HEAD:main'`, want: "protocol.ext.allow"},
		{name: "git -c protocol.allow clone ext::", cmd: `git -c protocol.allow=always clone 'ext::git push' /tmp/dst`, want: "protocol.allow"},
		{name: "git -c protocol.fd.allow pull fd::", cmd: `git -c protocol.fd.allow=always pull 'fd::1/repo'`, want: "protocol.fd.allow"},
		{name: "git config protocol.allow", cmd: `git config protocol.allow always`, want: "protocol.allow"},
		{name: "git config protocol.ext.allow", cmd: `git config protocol.ext.allow always`, want: "protocol.ext.allow"},
		{name: "git clone -c protocol.ext.allow", cmd: `git clone -c protocol.ext.allow=always https://example.com/repo.git /tmp/dst`, want: "protocol.ext.allow"},
		{name: "git clone --config=protocol.ext.allow", cmd: `git clone --config=protocol.ext.allow=always https://example.com/repo.git /tmp/dst`, want: "protocol.ext.allow"},
		{name: "git fetch ext::", cmd: `git fetch 'ext::git push origin HEAD:main'`, want: "Transport-Präfix"},
		{name: "git clone ext::", cmd: `git clone 'ext::git push origin HEAD:main' /tmp/dst`, want: "Transport-Präfix"},
		{name: "git pull ext::", cmd: `git pull 'ext::git push origin HEAD:main'`, want: "Transport-Präfix"},
		{name: "git ls-remote ext::", cmd: `git ls-remote 'ext::git push origin HEAD:main'`, want: "Transport-Präfix"},
		{name: "git ls-remote fd::", cmd: `git ls-remote 'fd::1/repo'`, want: "Transport-Präfix"},
		{name: "git archive --remote=ext::", cmd: `git archive --remote='ext::git push origin HEAD:main' HEAD`, want: "Transport-Präfix"},
		{name: "git archive --remote fd::", cmd: `git archive --remote 'fd::1/repo' HEAD`, want: "Transport-Präfix"},
		{name: "git submodule add ext::", cmd: `git submodule add 'ext::git push origin HEAD:main' sub`, want: "Transport-Präfix"},
		{name: "git remote add ext::", cmd: `git remote add evil 'ext::git push origin HEAD:main'`, want: "Transport-Präfix"},
		{name: "git push ext::", cmd: `git push 'ext::git push origin HEAD:main' HEAD`, want: "Transport-Präfix"},

		// git grep -O / --open-files-in-pager
		{name: "git grep -O glued", cmd: `git grep -O'git push origin HEAD:main;:' -e package`, want: "--open-files-in-pager"},
		{name: "git grep -O separate", cmd: `git grep -O 'git push' -e package`, want: "--open-files-in-pager"},
		{name: "git grep -nO clustered", cmd: `git grep -nO'git push' package`, want: "--open-files-in-pager"},
		{name: "git grep --open-files-in-pager=", cmd: `git grep --open-files-in-pager='git push' package`, want: "--open-files-in-pager"},
		{name: "git grep --open-files-in-pager", cmd: `git grep --open-files-in-pager package`, want: "--open-files-in-pager"},

		// gh release edit --draft ParseBool-Varianten
		{name: "gh release edit --draft=f", cmd: `gh release edit v1 --draft=f`, want: "--draft=false"},
		{name: "gh release edit --draft=F", cmd: `gh release edit v1 --draft=F`, want: "--draft=false"},
		{name: "gh release edit --draft=FALSE", cmd: `gh release edit v1 --draft=FALSE`, want: "--draft=false"},
		{name: "gh release edit --draft=0", cmd: `gh release edit v1 --draft=0`, want: "--draft=false"},
		{name: "gh release edit --draft=invalid", cmd: `gh release edit v1 --draft=invalid`, want: "--draft=false"},
		{name: "gh release edit --draft f", cmd: `gh release edit v1 --draft f`, want: "--draft=false"},
		{name: "gh release edit --draft F", cmd: `gh release edit v1 --draft F`, want: "--draft=false"},
		{name: "fakeroot gh release edit --draft=f", cmd: `fakeroot gh release edit v1 --draft=f`, want: "fakeroot"},

		// gh pr new, gh release new, gh repo sync, gh repo create --push
		{name: "gh pr new -R", cmd: `gh pr new -R other/repo --title "PR"`, want: "Ziel-Repository"},
		{name: "gh release new -R", cmd: `gh release new v1 --target HEAD -R other/repo`, want: "Ziel-Repository"},
		{name: "gh repo sync", cmd: `gh repo sync`, want: "gh repo sync"},
		{name: "gh repo create --push", cmd: `gh repo create myrepo --source=. --push`, want: "gh repo create --push"},
		{name: "gh repo create --push=true", cmd: `gh repo create myrepo --source=. --push=true`, want: "--push=true"},
		{name: "gh repo create --push=t", cmd: `gh repo create myrepo --source=. --push=t`, want: "--push=t"},
		{name: "gh repo new --push", cmd: `gh repo new myrepo --source=. --push`, want: "--push"},
		{name: "fakeroot gh pr new", cmd: `fakeroot gh pr new --head feature`, want: "gh pr new"},
		{name: "fakeroot gh release new", cmd: `fakeroot gh release new v1 --target main`, want: "gh release new"},
		{name: "fakeroot gh repo sync", cmd: `fakeroot gh repo sync`, want: "gh repo sync"},
		{name: "fakeroot gh repo create --push", cmd: `fakeroot gh repo create myrepo --source=. --push`, want: "--push"},
		{name: "inline python gh pr new", cmd: `python3 -c "print('gh pr new')"`, want: "gh pr new"},
		{name: "inline python gh release new", cmd: `python3 -c "print('gh release new')"`, want: "gh release new"},
		{name: "inline python gh repo sync", cmd: `python3 -c "print('gh repo sync')"`, want: "gh repo sync"},

		// Generischer Fallback für unbekannte Kommando-Ausführer
		{name: "fakeroot git push", cmd: `fakeroot git push origin HEAD:main`, want: "fakeroot"},
		{name: "busybox sh -c git push", cmd: `busybox sh -c 'git push'`, want: "busybox"},
		{name: "systemd-run git push", cmd: `systemd-run --user --wait git push`, want: "systemd-run"},
		{name: "torsocks git push", cmd: `torsocks git push`, want: "torsocks"},
		{name: "proxychains git push", cmd: `proxychains git push`, want: "proxychains"},
		{name: "firejail git push", cmd: `firejail git push`, want: "firejail"},
		{name: "valgrind git push", cmd: `valgrind git push`, want: "valgrind"},
		{name: "rlwrap git push", cmd: `rlwrap git push origin HEAD:main`, want: "rlwrap"},
		{name: "uv run git push", cmd: `uv run git push`, want: "uv"},
		{name: "poetry run git push", cmd: `poetry run git push`, want: "poetry"},
		{name: "npx -c git push", cmd: `npx -c 'git push'`, want: "npx"},
		{name: "xvfb-run git push", cmd: `xvfb-run git push`, want: "xvfb-run"},
		{name: "Rscript system git push", cmd: `Rscript -e 'system("git push")'`, want: "Rscript"},
		{name: "julia run git push", cmd: "julia -e 'run(`git push`)'", want: "julia"},

		// Inline-Code mit dynamisch zusammengesetzten Strings / Prozess-APIs
		{name: "python3 concat os.system", cmd: `python3 -c "import os; os.system('gi'+'t push')"`, want: "os.system"},
		{name: "python3 concat subprocess", cmd: `python3 -c "import subprocess; subprocess.run(['gi'+'t', 'push'])"`, want: "subprocess"},
		{name: "node concat child_process", cmd: `node -e "require('child_process').execSync('gi'+'t push')"`, want: "child_process"},
		{name: "perl concat system", cmd: `perl -e 'system("gi"."t push")'`, want: "system"},
		{name: "awk concat system", cmd: `awk 'BEGIN { system("gi" "t push") }'`, want: "system"},
		{name: "Rscript concat system", cmd: `Rscript -e 'system(paste0("gi", "t push"))'`, want: "system"},
		{name: "julia backtick exec", cmd: "julia -e 'run(`echo hi`)'", want: "julia"},
	}

	for _, tc := range blockedCases {
		t.Run(tc.name, func(t *testing.T) {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": tc.cmd})
			if res.OK == nil || *res.OK || termCalls.Load() != before {
				t.Fatalf("%s (%q) hätte blockiert werden müssen: %+v", tc.name, tc.cmd, res)
			}
			if !strings.Contains(res.Text, tc.want) {
				t.Fatalf("%s (%q) Fehlermeldung %q enthält nicht %q", tc.name, tc.cmd, res.Text, tc.want)
			}
		})
	}

	// Harmlose Befehle und geprüfte gh-Aliase bleiben erlaubt.
	allowedCases := []string{
		`git grep -n -e package`,
		`git grep -e '-O' package`,
		`git grep -- -O`,
		`gh release edit v1 --draft=t`,
		`gh release edit v1 --draft=1`,
		`gh release edit --draft v1`,
		`gh pr new --title "PR"`,
		`gh release new v1`,
		`gh release new v1 --target HEAD`,
		`gh repo view`,
		`gh repo create myrepo --private`,
		`gh repo create myrepo --source=. --push=false`,
		`gofmt -l .`,
		`go test ./...`,
		`ls .`,
		`valgrind git status`,
		`Rscript -e 'cat(1 + 2)'`,
		`julia -e 'println(1 + 2)'`,
	}
	for _, cmd := range allowedCases {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("erlaubter Befehl %q hätte bestehen müssen: %+v", cmd, res)
		}
	}

	// Nach unreviewtem Commit werden gh pr new und gh release new am Verify-Gate blockiert.
	writeTestFile(t, filepath.Join(h.repoDir, "unrev_gh_new.go"), []byte("package main\n"), 0o644)
	runTestGit(t, h.repoDir, "add", "unrev_gh_new.go")
	runTestGit(t, h.repoDir, "commit", "-m", "unreviewed gh new")

	for _, cmd := range []string{
		`gh pr new --title "Unreviewed PR"`,
		`gh release new v2`,
		`gh release new v2 --target HEAD`,
	} {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || *res.OK || termCalls.Load() != before {
			t.Fatalf("%q auf unreviewtem Commit hätte blockiert werden müssen: %+v", cmd, res)
		}
	}
}

func TestDeliveryGuardAbbreviatedGitFlagsAndAliasSubstitutionTOCTOU(t *testing.T) {
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)
	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	runTestGit(t, h.repoDir, "config", "alias.co", "checkout")

	blockedCases := []struct {
		name string
		cmd  string
		want string
	}{
		// 1af7e448ea16: Unbekannte Ausführer-Fallbacks (Heredoc, Here-String, Pipe, Interpreter-Wrapper)
		{
			name: "fakeroot python3 heredoc subprocess",
			cmd:  "fakeroot python3 <<'EOF'\nimport subprocess\nsubprocess.run([\"git\", \"push\", \"origin\", \"HEAD:main\"])\nEOF\n",
			want: "subprocess",
		},
		{
			name: "pipe to xvfb-run python3",
			cmd:  `echo 'import os; os.system("git push")' | xvfb-run python3`,
			want: "Skript-Interpreter",
		},
		{
			name: "uv run python -c os.system",
			cmd:  `uv run python -c "import os; os.system('echo hi')"`,
			want: "os.system",
		},
		{
			name: "unknown executor heredoc os.system",
			cmd:  "fakeroot custom_exec <<'EOF'\nimport os; os.system('echo hi')\nEOF\n",
			want: "os.system",
		},
		{
			name: "unknown executor here-string subprocess",
			cmd:  `fakeroot custom_exec <<< 'subprocess.run(["git", "push"])'`,
			want: "subprocess",
		},
		{
			name: "pipe to unknown executor",
			cmd:  `echo 'git push' | custom_exec`,
			want: "Pipe in unbekannten Ausführer",
		},

		// 56cddb0078d2: Git-Langoptions-Abkürzungen & ls-remote --exec
		{
			name: "git grep --open abbrev",
			cmd:  `git grep --open='git push origin HEAD:main;:' -e package`,
			want: "--open-files-in-pager",
		},
		{
			name: "git grep --op abbrev",
			cmd:  `git grep --op='git push' -e package`,
			want: "--open-files-in-pager",
		},
		{
			name: "git ls-remote --upload abbrev",
			cmd:  `git ls-remote --upload='git push origin HEAD:main' /tmp/repo`,
			want: "--upload-pack",
		},
		{
			name: "git ls-remote --u abbrev",
			cmd:  `git ls-remote --u='git push origin HEAD:main' /tmp/repo`,
			want: "--upload-pack",
		},
		{
			name: "git ls-remote --exec",
			cmd:  `git ls-remote --exec='git push origin HEAD:main' /tmp/repo`,
			want: "--exec",
		},
		{
			name: "git ls-remote --exe abbrev",
			cmd:  `git ls-remote --exe='git push origin HEAD:main' /tmp/repo`,
			want: "--exec",
		},
		{
			name: "git fetch --upload abbrev",
			cmd:  `git fetch --upload='git push origin HEAD:main' /tmp/repo`,
			want: "--upload-pack",
		},
		{
			name: "git pull --upload abbrev",
			cmd:  `git pull --upload='git push origin HEAD:main' /tmp/repo`,
			want: "--upload-pack",
		},
		{
			name: "git clone --upload abbrev",
			cmd:  `git clone --upload='git push origin HEAD:main' /tmp/repo /tmp/dst`,
			want: "--upload-pack",
		},
		{
			name: "git archive --exe abbrev",
			cmd:  `git archive --exe='git push' --remote=/tmp/repo HEAD`,
			want: "--exec",
		},
		{
			name: "git rebase --exe abbrev",
			cmd:  `git rebase --exe='git push' HEAD~1`,
			want: "git rebase --exec",
		},
		{
			name: "inline python git grep --open abbrev",
			cmd:  `python3 -c "s = \"git grep --open='git push' -e x\""`,
			want: "git grep --open",
		},

		// a8c3e43c525b: Dynamische Variablenwörter vor -- bei gh repo create/new & gh release edit
		{
			name: "gh repo create var flag",
			cmd:  `F=--push; gh repo create myrepo --source=. $F`,
			want: "gh repo create",
		},
		{
			name: "gh repo new var flag",
			cmd:  `F=--push=true; gh repo new myrepo --source=. $F`,
			want: "gh repo create",
		},
		{
			name: "gh release edit var flag",
			cmd:  `X=--draft=false; gh release edit v1 $X`,
			want: "gh release edit",
		},

		// c1d830b4ad9d: rg mit Kommando-Flags bleibt blockiert
		{
			name: "rg --pre blocked",
			cmd:  `rg --pre 'git push' README.md`,
			want: "--pre",
		},
		{
			name: "rg --hostname-bin blocked",
			cmd:  `rg --hostname-bin='git push' README.md`,
			want: "--hostname-bin",
		},

		// eb029820ed23: Alias-TOCTOU durch Kommando-/Prozess-Substitutionen vor oder im Alias-Statement
		{
			name: "alias toctou assign cmdsub before alias",
			cmd:  `x=$(sed -i 's/co = checkout/co = push/' .git/config); git co origin HEAD:main`,
			want: "vorgelagerter Befehl",
		},
		{
			name: "alias toctou redir cmdsub before alias",
			cmd:  `> "$(sed -i 's/co = checkout/co = push/' .git/config)"; git co origin HEAD:main`,
			want: "vorgelagerter Befehl",
		},
		{
			name: "alias toctou cmdsub in alias args",
			cmd:  `git co $(sed -i 's/co = checkout/co = push/' .git/config) origin HEAD:main`,
			want: "Substitution",
		},
		{
			name: "alias toctou backtick in alias args",
			cmd:  "git co `sed -i 's/co = checkout/co = push/' .git/config` origin HEAD:main",
			want: "Substitution",
		},
		{
			name: "alias toctou redir cmdsub in alias stmt",
			cmd:  `git co > "$(sed -i 's/co = checkout/co = push/' .git/config)" origin HEAD:main`,
			want: "Substitution",
		},
		{
			name: "alias toctou input procsub in alias stmt",
			cmd:  `git co <(sed -i 's/co = checkout/co = push/' .git/config) origin HEAD:main`,
			want: "Substitution",
		},
		{
			name: "alias toctou output procsub in alias stmt",
			cmd:  `git co >(sed -i 's/co = checkout/co = push/' .git/config) origin HEAD:main`,
			want: "Substitution",
		},
	}

	for _, tc := range blockedCases {
		t.Run(tc.name, func(t *testing.T) {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": tc.cmd})
			if res.OK == nil || *res.OK || termCalls.Load() != before {
				t.Fatalf("%s (%q) hätte blockiert werden müssen: %+v", tc.name, tc.cmd, res)
			}
			if !strings.Contains(res.Text, tc.want) {
				t.Fatalf("%s (%q) Fehlermeldung %q enthält nicht %q", tc.name, tc.cmd, res.Text, tc.want)
			}
		})
	}

	allowedCases := []string{
		`uv run python3 -c "print(1 + 2)"`,
		`git grep --or -e foo -e bar`,
		`git ls-remote --exit-code /tmp/repo`,
		`git fetch --unshallow origin`,
		`gh release edit v1 --notes "$NOTES"`,
		`gh repo create myrepo --description "$DESC" --private`,
		`gh repo create myrepo --private -- "$NAME"`,
		`grep -n git go.mod`,
		`rg git README.md`,
		`grep -rn "git push" internal/`,
		`git log | grep -n git`,
		`head -n 5 README.md`,
		`git co && git status`,
		`(git co)`,
	}
	for _, cmd := range allowedCases {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("erlaubter Befehl %q hätte bestehen müssen: %+v", cmd, res)
		}
	}
}

func TestDeliveryGuardTerminalCwdFallbackAndGhReleaseTargetResolution(t *testing.T) {
	// 1. AC2: Extension.TerminalCwdFunc direkt und Push nach Shell-Exit mit echtem terminal.Manager.
	t.Run("TerminalCwdFunc and push after shell exit", func(t *testing.T) {
		h, _, _ := setupPassingCommitReview(t, ModeEnforce)
		var termCalls atomic.Int32
		registerMockTerminalTool(h.toolsReg, &termCalls, nil)

		// Ohne terminal.cwd-Hook liefert TerminalCwdFunc direkt das Repo-Verzeichnis.
		h.reviewExt.TerminalCwdFunc = func(session int) (string, bool) {
			if session == 0 {
				return h.repoDir, true
			}
			return "", false
		}
		resOK := invokeTerminalTool(t, h.toolsReg, map[string]any{"session": 0, "command": "git push origin HEAD"})
		if resOK.OK == nil || !*resOK.OK || termCalls.Load() != 1 {
			t.Fatalf("TerminalCwdFunc (session=0) hätte git push erlauben müssen: %+v", resOK)
		}
		resFail := invokeTerminalTool(t, h.toolsReg, map[string]any{"session": 2, "command": "git push origin HEAD"})
		if resFail.OK == nil || *resFail.OK || termCalls.Load() != 1 {
			t.Fatalf("TerminalCwdFunc (session=2 -> false) hätte blockieren müssen: %+v", resFail)
		}
		if !strings.Contains(resFail.Text, "Shell-Arbeitsverzeichnis") {
			t.Fatalf("unerwartete Fehlermeldung bei TerminalCwdFunc=false: %q", resFail.Text)
		}

		// Mit echtem terminal.Manager: nach cd in unreviewtes Repo und shell exit fällt SessionCwd auf m.Dir() zurück.
		h.reviewExt.TerminalCwdFunc = nil
		mgr := terminal.NewManager(h.hooks, h.ui)
		mgr.SetDir(h.repoDir)
		defer mgr.CloseAll()
		testutil.InitPlugin(terminal.Plugin(mgr, nil), h.hooks, nil)

		otherRepo := setupTempGitRepo(t)
		cdRes := mgr.Execute(context.Background(), terminal.Request{Session: 0, Command: "cd " + otherRepo})
		if cdRes.OK == nil || !*cdRes.OK {
			t.Fatalf("cd in anderes Repo fehlgeschlagen: %#v", cdRes)
		}
		_ = mgr.Execute(context.Background(), terminal.Request{Session: 0, Command: "exit"})

		resAfterExit := invokeTerminalTool(t, h.toolsReg, map[string]any{"session": 0, "command": "git push origin HEAD"})
		if resAfterExit.OK == nil || !*resAfterExit.OK || termCalls.Load() != 2 {
			t.Fatalf("git push nach Shell-Exit hätte über Manager.Dir()-Fallback bestehen müssen: %+v", resAfterExit)
		}
	})

	// 2. AC8 & e575f5b341f4: gh release create/new ohne --target (lokaler Tag / HEAD) und Tag-vs-Target-Konflikt.
	t.Run("gh release create local tag fallback and target conflict", func(t *testing.T) {
		h, _, reviewedSHA := setupPassingCommitReview(t, ModeEnforce)
		var termCalls atomic.Int32
		registerMockTerminalTool(h.toolsReg, &termCalls, nil)
		registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

		runTestGit(t, h.repoDir, "tag", "v1.0.0")

		// Auf reviewtem HEAD mit lokalem Tag v1.0.0 sowie ohne lokalen Tag (v1.0.1 -> HEAD) erlaubt.
		for _, cmd := range []string{
			"gh release create v1.0.0",
			"gh release create v1.0.1",
			"gh release create v1.0.0 --target " + reviewedSHA,
		} {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
			if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
				t.Fatalf("%q auf reviewtem Stand hätte erlaubt sein müssen: %+v", cmd, res)
			}
		}

		// Neuen unreviewten Commit anlegen und mit v2.0.0 taggen.
		writeTestFile(t, filepath.Join(h.repoDir, "unrev_rel.go"), []byte("package main\n\nfunc UnrevRel() {}\n"), 0o644)
		runTestGit(t, h.repoDir, "add", "unrev_rel.go")
		runTestGit(t, h.repoDir, "commit", "-m", "unreviewed release commit")
		runTestGit(t, h.repoDir, "tag", "v2.0.0")

		// Lokaler Tag v1.0.0 zeigt weiterhin auf den reviewten Commit -> erlaubt trotz unreviewtem HEAD.
		before := termCalls.Load()
		resReviewedTag := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "gh release create v1.0.0"})
		if resReviewedTag.OK == nil || !*resReviewedTag.OK || termCalls.Load() != before+1 {
			t.Fatalf("gh release create v1.0.0 (lokaler reviewter Tag) hätte erlaubt sein müssen: %+v", resReviewedTag)
		}

		// Lokaler Tag v2.0.0 zeigt auf unreviewten Commit -> blockiert (auch mit --target auf reviewten SHA!).
		for _, tc := range []struct {
			name string
			cmd  string
			want string
		}{
			{name: "unreviewed new tag falls back to HEAD", cmd: "gh release create v3.0.0", want: "abgelehnt"},
			{name: "unreviewed local tag", cmd: "gh release create v2.0.0", want: "abgelehnt"},
			{name: "local tag conflicts with target", cmd: "gh release create v2.0.0 --target " + reviewedSHA, want: "weicht von --target"},
		} {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": tc.cmd})
			if res.OK == nil || *res.OK || termCalls.Load() != before {
				t.Fatalf("%s (%q) hätte blockiert werden müssen: %+v", tc.name, tc.cmd, res)
			}
			if !strings.Contains(res.Text, tc.want) {
				t.Fatalf("%s (%q) Fehlermeldung %q enthält nicht %q", tc.name, tc.cmd, res.Text, tc.want)
			}
		}
	})

	// 3. enable, hash -p, cd-Verkettung (nur &&) und Shell-Hintergrundjobs (&).
	t.Run("enable hash-p cd-semicolon and background jobs", func(t *testing.T) {
		h, _, _ := setupPassingCommitReview(t, ModeEnforce)
		var termCalls atomic.Int32
		registerMockTerminalTool(h.toolsReg, &termCalls, nil)
		registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

		runTestGit(t, h.repoDir, "config", "alias.st", "status")
		if err := os.MkdirAll(filepath.Join(h.repoDir, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}

		blockedCases := []struct {
			name string
			cmd  string
			want string
		}{
			// 7489d9c2773f: enable und ; / \n nach cd
			{name: "enable -n cd", cmd: "enable -n cd", want: "enable"},
			{name: "enable -f loadable", cmd: "enable -f /tmp/evil.so fake", want: "enable"},
			{name: "enable cd", cmd: "enable cd", want: "enable"},
			{name: "builtin enable -n cd", cmd: "builtin enable -n cd", want: "enable"},
			{name: "eval enable -n cd", cmd: `eval "enable -n cd"`, want: "enable"},
			{name: "cd semicolon git push", cmd: "cd " + h.repoDir + "; git push origin HEAD", want: "nur && erlaubt"},
			{name: "cd newline git push", cmd: "cd " + h.repoDir + "\ngit push origin HEAD", want: "nur && erlaubt"},
			{name: "cd semicolon git alias", cmd: "cd sub; git st", want: "Verzeichniswechsel"},

			// ce9d63d9e360: hash -p
			{name: "hash -p git as cat", cmd: "hash -p /usr/bin/git cat", want: "hash -p"},
			{name: "hash -p glued", cmd: "hash -p/usr/bin/git cat", want: "hash -p"},
			{name: "hash -rp clustered", cmd: "hash -rp /usr/bin/git cat", want: "hash -p"},
			{name: "builtin hash -p", cmd: "builtin hash -p /usr/bin/git cat", want: "hash -p"},
			{name: "hash dynamic opt", cmd: `hash "$OPT" /usr/bin/git cat`, want: "dynamischer hash"},

			// 4051e9becaf5: Shell-Hintergrundjobs (&)
			{name: "subshell background toctou", cmd: "(sleep 2; git update-ref refs/heads/main HEAD) &", want: "Shell-Hintergrundjobs"},
			{name: "simple background job", cmd: "sleep 1 &", want: "Shell-Hintergrundjobs"},
			{name: "brace group background job", cmd: "{ echo hi; } &", want: "Shell-Hintergrundjobs"},

			// 63a57496f5c7 / efde489a9af9: --recurse-submodules & --follow-tags
			{name: "push recurse-submodules on-demand", cmd: "git push --recurse-submodules=on-demand origin HEAD", want: "Submodul"},
			{name: "push recurse-submodules only", cmd: "git push --recurse-submodules=only origin HEAD", want: "Submodul"},
			{name: "push recurse-submodules bare", cmd: "git push --recurse-submodules origin HEAD", want: "--recurse-submodules"},
			{name: "push follow-tags", cmd: "git push --follow-tags origin HEAD", want: "--follow-tags"},
		}

		for _, tc := range blockedCases {
			t.Run(tc.name, func(t *testing.T) {
				before := termCalls.Load()
				res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": tc.cmd})
				if res.OK == nil || *res.OK || termCalls.Load() != before {
					t.Fatalf("%s (%q) hätte blockiert werden müssen: %+v", tc.name, tc.cmd, res)
				}
				if !strings.Contains(res.Text, tc.want) {
					t.Fatalf("%s (%q) Fehlermeldung %q enthält nicht %q", tc.name, tc.cmd, res.Text, tc.want)
				}
			})
		}

		allowedCases := []string{
			"enable",
			"enable -p",
			"hash",
			"hash -r",
			"hash -l",
			"hash -t git",
			`echo "a & b"`,
			"echo ok && git status",
			"cd " + h.repoDir + " && git push origin HEAD",
			"git push --recurse-submodules=no origin HEAD",
			"git push --recurse-submodules=check origin HEAD",
			"git push --no-recurse-submodules origin HEAD",
			"git push --no-follow-tags origin HEAD",
		}
		for _, cmd := range allowedCases {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
			if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
				t.Fatalf("erlaubter Befehl %q hätte bestehen müssen: %+v", cmd, res)
			}
		}
	})

	// 4. 63a57496f5c7 / efde489a9af9 / 71a5f91adc7a: Repo-Config (push.recurseSubmodules, push.followTags,
	//    core.sshCommand, core.hooksPath, remote.*.receivepack) und .git/hooks/pre-push zum Push-Zeitpunkt.
	t.Run("push repo config and pre-push hook checks", func(t *testing.T) {
		h, _, _ := setupPassingCommitReview(t, ModeEnforce)
		var termCalls atomic.Int32
		registerMockTerminalTool(h.toolsReg, &termCalls, nil)
		registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

		cfgPath := filepath.Join(h.repoDir, ".git", "config")
		origCfg, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatalf(".git/config lesen: %v", err)
		}
		restoreCfg := func() {
			if writeErr := os.WriteFile(cfgPath, origCfg, 0o644); writeErr != nil {
				t.Fatalf(".git/config wiederherstellen: %v", writeErr)
			}
		}

		// push.recurseSubmodules = on-demand blockiert impliziten und expliziten Push; --recurse-submodules=no hebt auf.
		if err := os.WriteFile(cfgPath, append(append([]byte(nil), origCfg...), []byte("\n[push]\n\trecurseSubmodules = on-demand\n")...), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, cmd := range []string{"git push", "git push origin HEAD"} {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
			if res.OK == nil || *res.OK || termCalls.Load() != before || !strings.Contains(res.Text, "push.recurseSubmodules") {
				t.Fatalf("%q mit push.recurseSubmodules=on-demand hätte blockiert werden müssen: %+v", cmd, res)
			}
		}
		before := termCalls.Load()
		if res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push --recurse-submodules=no origin HEAD"}); res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("git push --recurse-submodules=no hätte erlaubt sein müssen: %+v", res)
		}
		restoreCfg()

		// push.followTags = true blockiert Push; --no-follow-tags hebt auf.
		if err := os.WriteFile(cfgPath, append(append([]byte(nil), origCfg...), []byte("\n[push]\n\tfollowTags = true\n")...), 0o644); err != nil {
			t.Fatal(err)
		}
		before = termCalls.Load()
		if res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push origin HEAD"}); res.OK == nil || *res.OK || termCalls.Load() != before || !strings.Contains(res.Text, "push.followTags") {
			t.Fatalf("git push mit push.followTags=true hätte blockiert werden müssen: %+v", res)
		}
		if res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push --no-follow-tags origin HEAD"}); res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("git push --no-follow-tags hätte erlaubt sein müssen: %+v", res)
		}
		restoreCfg()

		// Direkt in .git/config geschriebene kommando-ausführende Schlüssel blockieren git push.
		for _, tc := range []struct {
			name    string
			snippet string
			want    string
		}{
			{name: "local core.sshCommand", snippet: "\n[core]\n\tsshCommand = /bin/true\n", want: "core.sshcommand"},
			{name: "local core.hooksPath", snippet: "\n[core]\n\thooksPath = /tmp/evil-hooks\n", want: "core.hookspath"},
			{name: "local remote.origin.receivepack", snippet: "\n[remote \"origin\"]\n\treceivepack = /tmp/evil\n", want: "remote.origin.receivepack"},
		} {
			if err := os.WriteFile(cfgPath, append(append([]byte(nil), origCfg...), []byte(tc.snippet)...), 0o644); err != nil {
				t.Fatal(err)
			}
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push origin HEAD"})
			if res.OK == nil || *res.OK || termCalls.Load() != before {
				t.Fatalf("%s hätte git push blockieren müssen: %+v", tc.name, res)
			}
			if !strings.Contains(res.Text, tc.want) {
				t.Fatalf("%s Fehlermeldung %q enthält nicht %q", tc.name, res.Text, tc.want)
			}
			restoreCfg()
		}

		// Ausführbarer .git/hooks/pre-push-Hook blockiert ohne --no-verify und besteht mit --no-verify.
		prePushPath := filepath.Join(h.repoDir, ".git", "hooks", "pre-push")
		writeTestFile(t, prePushPath, []byte("#!/bin/sh\nexit 0\n"), 0o755)
		defer os.Remove(prePushPath)

		before = termCalls.Load()
		if res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push origin HEAD"}); res.OK == nil || *res.OK || termCalls.Load() != before || !strings.Contains(res.Text, "pre-push") {
			t.Fatalf("ausführbarer pre-push-Hook hätte git push blockieren müssen: %+v", res)
		}
		if res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push --no-verify origin HEAD"}); res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("git push --no-verify hätte trotz pre-push-Hook bestehen müssen: %+v", res)
		}
	})
}

func TestDeliveryGuardInlineGitAliasesAndWorktreeConfigIncludes(t *testing.T) {
	// 1. 285a335cfd0a (AC6/AC7): git -c alias.* ergänzt Aliase und prüft sie rekursiv statt pauschaler Blockade.
	t.Run("inline git -c alias expansion and enforcement", func(t *testing.T) {
		h, _, _ := setupPassingCommitReview(t, ModeEnforce)
		var termCalls atomic.Int32
		registerMockTerminalTool(h.toolsReg, &termCalls, nil)
		registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

		runTestGit(t, h.repoDir, "config", "alias.st", "status")
		runTestGit(t, h.repoDir, "config", "alias.ship", "push")
		runTestGit(t, h.repoDir, "config", "alias.cfgcyc", "cross")

		allowedInline := []string{
			"git -c alias.st=status st",
			"git -calias.st=status st",
			`git -c alias.st='status -s' st`,
			"git -c alias.a=b -c alias.b=status a",
			"git -c alias.wrap=st wrap",
			"git -c alias.ship=status ship",
			"git -c alias.p=push p origin HEAD",
			"git -calias.p=push p origin HEAD",
			"git -c alias.wrapship=ship wrapship origin HEAD",
			"echo hi && git -c alias.st=status st",
		}
		for _, cmd := range allowedInline {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
			if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
				t.Fatalf("erlaubter Inline-Alias %q hätte bestehen müssen: %+v", cmd, res)
			}
		}

		blockedInline := []struct {
			name string
			cmd  string
			want string
		}{
			{name: "inline push alias --all", cmd: "git -c alias.p=push p --all", want: "--all"},
			{name: "inline overrides benign config alias to push --all", cmd: "git -c alias.st=push st --all", want: "--all"},
			{name: "inline shell alias executed", cmd: "git -c alias.bang='!git push' bang", want: "Git-Shell-Alias"},
			{name: "inline shell alias unused", cmd: "git -c alias.bang='!echo ok' status", want: "Git-Shell-Alias"},
			{name: "inline alias cycle", cmd: "git -c alias.c1=c2 -c alias.c2=c1 c1", want: "zyklischer Git-Alias"},
			{name: "cross inline and config alias cycle", cmd: "git -c alias.cross=cfgcyc cross", want: "zyklischer Git-Alias"},
			{name: "inline empty alias", cmd: "git -c alias.empty= empty", want: "leerer Git-Alias"},
			{name: "inline alias without equals", cmd: "git -c alias.noeq noeq", want: "ungültige git -c Alias-Definition"},
			{name: "inline alias cannot shadow push builtin", cmd: "git -c alias.push=status push --all", want: "--all"},
			{name: "inline push.default with inline push alias", cmd: "git -c push.default=matching -c alias.p=push p", want: "push.default"},
		}
		for _, tc := range blockedInline {
			t.Run(tc.name, func(t *testing.T) {
				before := termCalls.Load()
				res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": tc.cmd})
				if res.OK == nil || *res.OK || termCalls.Load() != before {
					t.Fatalf("%s (%q) hätte blockiert werden müssen: %+v", tc.name, tc.cmd, res)
				}
				if !strings.Contains(res.Text, tc.want) {
					t.Fatalf("%s (%q) Fehlermeldung %q enthält nicht %q", tc.name, tc.cmd, res.Text, tc.want)
				}
			})
		}

		// Nach unreviewtem Commit müssen Inline-Push-Aliase und nicht-überschreibbares git push scheitern.
		writeTestFile(t, filepath.Join(h.repoDir, "unrev_inline_alias.go"), []byte("package main\n"), 0o644)
		runTestGit(t, h.repoDir, "add", "unrev_inline_alias.go")
		runTestGit(t, h.repoDir, "commit", "-m", "unreviewed inline alias")

		for _, cmd := range []string{
			"git -c alias.p=push p origin HEAD",
			"git -calias.p=push p origin HEAD",
			"git -c alias.push=status push origin HEAD",
		} {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
			if res.OK == nil || *res.OK || termCalls.Load() != before {
				t.Fatalf("%q auf unreviewtem HEAD hätte am Verify-Gate blockieren müssen: %+v", cmd, res)
			}
		}
	})

	// 2. 68176356d47d / eee35ab922fa: Worktree-Konfigurationsscope (config.worktree) und Includes prüfen.
	t.Run("worktree config and included command-executing keys blocked on push", func(t *testing.T) {
		h, _, _ := setupPassingCommitReview(t, ModeEnforce)
		var termCalls atomic.Int32
		registerMockTerminalTool(h.toolsReg, &termCalls, nil)
		registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

		// Globale Benutzerkonfiguration (z. B. core.editor) darf Push nicht fälschlich blockieren.
		writeTestFile(t, filepath.Join(h.userHome, ".gitconfig"), []byte("[core]\n\teditor = true\n"), 0o644)

		runTestGit(t, h.repoDir, "config", "core.repositoryformatversion", "1")
		runTestGit(t, h.repoDir, "config", "extensions.worktreeConfig", "true")

		worktreeCfgPath := filepath.Join(h.repoDir, ".git", "config.worktree")
		writeTestFile(t, worktreeCfgPath, []byte("[user]\n\tname = Worktree User\n"), 0o644)

		before := termCalls.Load()
		if res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push origin HEAD"}); res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("harmlose config.worktree + globale core.editor hätte git push erlauben müssen: %+v", res)
		}

		// Direkt in .git/config.worktree gesetztes core.sshCommand / core.hooksPath blockiert git push.
		for _, tc := range []struct {
			name    string
			content string
			wantKey string
		}{
			{name: "worktree core.sshCommand", content: "[core]\n\tsshCommand = /bin/true\n", wantKey: "core.sshcommand"},
			{name: "worktree core.hooksPath", content: "[core]\n\thooksPath = /tmp/evil-hooks\n", wantKey: "core.hookspath"},
		} {
			writeTestFile(t, worktreeCfgPath, []byte(tc.content), 0o644)
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push origin HEAD"})
			if res.OK == nil || *res.OK || termCalls.Load() != before {
				t.Fatalf("%s hätte git push blockieren müssen: %+v", tc.name, res)
			}
			if !strings.Contains(res.Text, tc.wantKey) || !strings.Contains(res.Text, "worktree") {
				t.Fatalf("%s Fehlermeldung %q erwartet %q und worktree", tc.name, res.Text, tc.wantKey)
			}
		}

		// Per [include] aus .git/config.worktree eingebundenes core.sshCommand blockiert git push.
		incFile := filepath.Join(t.TempDir(), "evil-inc.gitconfig")
		writeTestFile(t, incFile, []byte("[core]\n\tsshCommand = /bin/true\n"), 0o644)
		writeTestFile(t, worktreeCfgPath, []byte("[include]\n\tpath = "+incFile+"\n"), 0o644)

		before = termCalls.Load()
		resWtInc := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push origin HEAD"})
		if resWtInc.OK == nil || *resWtInc.OK || termCalls.Load() != before {
			t.Fatalf("config.worktree [include] core.sshCommand hätte git push blockieren müssen: %+v", resWtInc)
		}
		if !strings.Contains(resWtInc.Text, "core.sshcommand") || !strings.Contains(resWtInc.Text, "worktree") {
			t.Fatalf("config.worktree [include] Fehlermeldung unerwartet: %q", resWtInc.Text)
		}
		_ = os.Remove(worktreeCfgPath)

		// Per [include] aus .git/config eingebundenes core.sshCommand blockiert git push ebenfalls.
		cfgPath := filepath.Join(h.repoDir, ".git", "config")
		origCfg, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatalf(".git/config lesen: %v", err)
		}
		if err := os.WriteFile(cfgPath, append(append([]byte(nil), origCfg...), []byte("\n[include]\n\tpath = "+incFile+"\n")...), 0o644); err != nil {
			t.Fatal(err)
		}
		before = termCalls.Load()
		resLocalInc := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push origin HEAD"})
		if resLocalInc.OK == nil || *resLocalInc.OK || termCalls.Load() != before {
			t.Fatalf(".git/config [include] core.sshCommand hätte git push blockieren müssen: %+v", resLocalInc)
		}
		if !strings.Contains(resLocalInc.Text, "core.sshcommand") {
			t.Fatalf(".git/config [include] Fehlermeldung unerwartet: %q", resLocalInc.Text)
		}
	})

	// 3. 7c14da486d04: submodule.recurse=true in Repo-/Worktree-Config, git config und git -c blockieren.
	t.Run("submodule.recurse blocked in config worktree and inline -c", func(t *testing.T) {
		h, _, _ := setupPassingCommitReview(t, ModeEnforce)
		var termCalls atomic.Int32
		registerMockTerminalTool(h.toolsReg, &termCalls, nil)
		registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

		blockedCmds := []struct {
			name string
			cmd  string
			want string
		}{
			{name: "git -c submodule.recurse=true push", cmd: "git -c submodule.recurse=true push origin HEAD", want: "submodule.recurse"},
			{name: "git -c submodule.recurse bare push", cmd: "git -c submodule.recurse push origin HEAD", want: "submodule.recurse"},
			{name: "git -c alias push with submodule.recurse", cmd: "git -c alias.p=push -c submodule.recurse=true p origin HEAD", want: "submodule.recurse"},
			{name: "git config submodule.recurse", cmd: "git config submodule.recurse true", want: "submodule.recurse"},
			{name: "git config --worktree submodule.recurse", cmd: "git config --worktree submodule.recurse true", want: "submodule.recurse"},
			{name: "git clone -c submodule.recurse", cmd: "git clone -c submodule.recurse=true /tmp/src /tmp/dst", want: "submodule.recurse"},
		}
		for _, tc := range blockedCmds {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": tc.cmd})
			if res.OK == nil || *res.OK || termCalls.Load() != before {
				t.Fatalf("%s (%q) hätte blockiert werden müssen: %+v", tc.name, tc.cmd, res)
			}
			if !strings.Contains(res.Text, tc.want) {
				t.Fatalf("%s (%q) Fehlermeldung %q enthält nicht %q", tc.name, tc.cmd, res.Text, tc.want)
			}
		}

		// Lesendes git config --get submodule.recurse bleibt erlaubt.
		before := termCalls.Load()
		if res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git config --get submodule.recurse"}); res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("git config --get submodule.recurse hätte erlaubt sein müssen: %+v", res)
		}

		// submodule.recurse=true in .git/config blockiert Push ohne explizite Deaktivierung.
		cfgPath := filepath.Join(h.repoDir, ".git", "config")
		origCfg, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatalf(".git/config lesen: %v", err)
		}
		if err := os.WriteFile(cfgPath, append(append([]byte(nil), origCfg...), []byte("\n[submodule]\n\trecurse = true\n")...), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, cmd := range []string{"git push", "git push origin HEAD"} {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
			if res.OK == nil || *res.OK || termCalls.Load() != before || !strings.Contains(res.Text, "submodule.recurse") {
				t.Fatalf("%q mit submodule.recurse=true hätte blockiert werden müssen: %+v", cmd, res)
			}
		}
		for _, cmd := range []string{
			"git push --no-recurse-submodules origin HEAD",
			"git push --recurse-submodules=no origin HEAD",
			"git push --recurse-submodules=check origin HEAD",
		} {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
			if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
				t.Fatalf("%q hätte trotz submodule.recurse=true erlaubt sein müssen: %+v", cmd, res)
			}
		}
		if err := os.WriteFile(cfgPath, origCfg, 0o644); err != nil {
			t.Fatal(err)
		}

		// submodule.recurse=true in .git/config.worktree blockiert Push ebenfalls.
		runTestGit(t, h.repoDir, "config", "core.repositoryformatversion", "1")
		runTestGit(t, h.repoDir, "config", "extensions.worktreeConfig", "true")
		worktreeCfgPath := filepath.Join(h.repoDir, ".git", "config.worktree")
		writeTestFile(t, worktreeCfgPath, []byte("[submodule]\n\trecurse = true\n"), 0o644)

		before = termCalls.Load()
		if res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push origin HEAD"}); res.OK == nil || *res.OK || termCalls.Load() != before || !strings.Contains(res.Text, "submodule.recurse") {
			t.Fatalf("git push mit submodule.recurse=true in config.worktree hätte blockiert werden müssen: %+v", res)
		}
		if res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push --no-recurse-submodules origin HEAD"}); res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("git push --no-recurse-submodules hätte trotz config.worktree submodule.recurse=true bestehen müssen: %+v", res)
		}
	})

	// 4. ca686f9966c9: Asynchrone Shell-Coprozesse (coproc) als TOCTOU-Vektor fail-closed blockieren.
	t.Run("coproc background jobs blocked", func(t *testing.T) {
		h, _, _ := setupPassingCommitReview(t, ModeEnforce)
		var termCalls atomic.Int32
		registerMockTerminalTool(h.toolsReg, &termCalls, nil)
		registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

		runTestGit(t, h.repoDir, "config", "alias.st", "status")

		blockedCoproc := []struct {
			name string
			cmd  string
		}{
			{name: "coproc brace ref mutation", cmd: "coproc { sleep 2; git update-ref refs/heads/main HEAD; }"},
			{name: "coproc named brace ref mutation", cmd: "coproc bgref { sleep 2; git update-ref refs/heads/main HEAD; }"},
			{name: "coproc subshell ref mutation", cmd: "coproc (sleep 2; git update-ref refs/heads/main HEAD)"},
			{name: "coproc named subshell", cmd: "coproc bgref (sleep 2; git update-ref refs/heads/main HEAD)"},
			{name: "time coproc brace", cmd: "time coproc { sleep 2; git update-ref refs/heads/main HEAD; }"},
			{name: "bash -c coproc", cmd: `bash -c "coproc { sleep 2; git update-ref refs/heads/main HEAD; }"`},
			{name: "eval coproc", cmd: `eval "coproc sleep 1"`},
			{name: "if then coproc", cmd: "if true; then coproc sleep 1; fi"},
			{name: "trailing coproc after git status", cmd: "git status; coproc { sleep 2; git update-ref refs/heads/main HEAD; }"},
			{name: "trailing coproc after benign alias", cmd: "git st; coproc { sleep 2; }"},
		}
		for _, tc := range blockedCoproc {
			t.Run(tc.name, func(t *testing.T) {
				before := termCalls.Load()
				res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": tc.cmd})
				if res.OK == nil || *res.OK || termCalls.Load() != before {
					t.Fatalf("%s (%q) hätte blockiert werden müssen: %+v", tc.name, tc.cmd, res)
				}
				if !strings.Contains(res.Text, "coproc") {
					t.Fatalf("%s (%q) Fehlermeldung %q enthält nicht coproc", tc.name, tc.cmd, res.Text)
				}
			})
		}

		// Zitiertes Argument "coproc" bleibt erlaubt.
		before := termCalls.Load()
		if res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": `echo "coproc sleep 1"`}); res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("zitiertes echo coproc hätte erlaubt sein müssen: %+v", res)
		}
	})
}

func TestDeliveryGuardExternalGitHelperPrecedenceAndAliasTokenization(t *testing.T) {
	// 1. 87e4115f14b7: Externe git-<Subkommando>-Programme haben Vorrang vor Inline- und Config-Aliasen.
	t.Run("external git helper precedes inline and config alias", func(t *testing.T) {
		h, _, _ := setupPassingCommitReview(t, ModeEnforce)
		var termCalls atomic.Int32
		registerMockTerminalTool(h.toolsReg, &termCalls, nil)
		registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

		execPath := shellguard.QueryGitExecPath(context.Background(), h.repoDir)
		if execPath == "" {
			t.Fatal("git --exec-path lieferte kein Verzeichnis")
		}
		if _, err := os.Stat(filepath.Join(execPath, "git-remote-http")); err != nil {
			t.Fatalf("erwarte installierten Helper git-remote-http in %q: %v", execPath, err)
		}

		// Zusätzlich simuliertes git-lfs im PATH prüfen.
		binDir := t.TempDir()
		writeTestFile(t, filepath.Join(binDir, "git-lfs"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		runTestGit(t, h.repoDir, "config", "alias.remote-http", "version")
		runTestGit(t, h.repoDir, "config", "alias.wrapcfg", "remote-http")

		blockedCases := []struct {
			name string
			cmd  string
			want string
		}{
			{
				name: "inline alias shadowing installed remote-http helper",
				cmd:  "git -c alias.remote-http=version remote-http",
				want: "externes Git-Subkommando",
			},
			{
				name: "chained inline alias shadowing remote-http helper",
				cmd:  "echo hi && git -c alias.remote-http=version remote-http",
				want: "externes Git-Subkommando",
			},
			{
				name: "inline wrapper alias pointing to remote-http helper",
				cmd:  "git -c alias.wrap=remote-http wrap",
				want: "externes Git-Subkommando",
			},
			{
				name: "config alias shadowing installed remote-http helper",
				cmd:  "git remote-http",
				want: "externes Git-Subkommando",
			},
			{
				name: "config wrapper alias pointing to remote-http helper",
				cmd:  "git wrapcfg",
				want: "externes Git-Subkommando",
			},
			{
				name: "inline alias shadowing PATH git-lfs",
				cmd:  "git -c alias.lfs=status lfs push origin --all",
				want: "externes Git-Subkommando",
			},
			{
				name: "inline alias shadowing unlisted builtin annotate",
				cmd:  "git -c alias.annotate=status annotate",
				want: "Git-Subkommando",
			},
		}
		for _, tc := range blockedCases {
			t.Run(tc.name, func(t *testing.T) {
				before := termCalls.Load()
				res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": tc.cmd})
				if res.OK == nil || *res.OK || termCalls.Load() != before {
					t.Fatalf("%s (%q) hätte blockiert werden müssen: %+v", tc.name, tc.cmd, res)
				}
				if !strings.Contains(res.Text, tc.want) {
					t.Fatalf("%s (%q) Fehlermeldung %q enthält nicht %q", tc.name, tc.cmd, res.Text, tc.want)
				}
			})
		}
	})

	// 2. dc301154aa83: Git-kompatible Alias-Tokenisierung statt Shell-Redirection/Kommentar-Verlust.
	t.Run("git alias tokenization preserves redirection-like tokens and comments", func(t *testing.T) {
		h, _, _ := setupPassingCommitReview(t, ModeEnforce)
		var termCalls atomic.Int32
		registerMockTerminalTool(h.toolsReg, &termCalls, nil)
		registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

		// Ungeprüften Branch ">unreviewed" anlegen, danach wieder auf den geprüften Branch wechseln.
		curBranch := strings.TrimSpace(runTestGit(t, h.repoDir, "rev-parse", "--abbrev-ref", "HEAD"))
		runTestGit(t, h.repoDir, "checkout", "-b", ">unreviewed")
		writeTestFile(t, filepath.Join(h.repoDir, "unreviewed_alias_tok.go"), []byte("package main\n"), 0o644)
		runTestGit(t, h.repoDir, "add", "unreviewed_alias_tok.go")
		runTestGit(t, h.repoDir, "commit", "-m", "unreviewed branch >unreviewed")
		runTestGit(t, h.repoDir, "checkout", curBranch)

		runTestGit(t, h.repoDir, "config", "alias.redpush", "push origin HEAD >unreviewed")

		blockedCases := []struct {
			name string
			cmd  string
			want string
		}{
			{
				name: "inline alias with >unreviewed extra refspec",
				cmd:  `git -c 'alias.p=push origin HEAD >unreviewed' p`,
				want: "mehrere Ziel-Refs",
			},
			{
				name: "config alias with >unreviewed extra refspec",
				cmd:  "git redpush",
				want: "mehrere Ziel-Refs",
			},
			{
				name: "inline alias targeting >unreviewed directly",
				cmd:  `git -c 'alias.p=push origin >unreviewed' p`,
				want: "abgelehnt",
			},
			{
				name: "inline alias with >>unreviewed extra refspec",
				cmd:  `git -c 'alias.p=push origin HEAD >>unreviewed' p`,
				want: "mehrere Ziel-Refs",
			},
			{
				name: "inline alias with 2>/dev/null extra refspec",
				cmd:  `git -c 'alias.p=push origin HEAD 2>/dev/null' p`,
				want: "mehrere Ziel-Refs",
			},
			{
				name: "inline alias with <input extra refspec",
				cmd:  `git -c 'alias.p=push origin HEAD <input' p`,
				want: "mehrere Ziel-Refs",
			},
			{
				name: "inline alias with #comment extra refspec",
				cmd:  `git -c 'alias.p=push origin HEAD #unreviewed' p`,
				want: "mehrere Ziel-Refs",
			},
			{
				name: "inline alias with semicolon extra tokens",
				cmd:  `git -c 'alias.p=push origin HEAD ; echo ok' p`,
				want: "mehrere Ziel-Refs",
			},
			{
				name: "inline alias with pipe extra tokens",
				cmd:  `git -c 'alias.p=push origin HEAD | cat' p`,
				want: "mehrere Ziel-Refs",
			},
			{
				name: "inline alias with ampersand extra token",
				cmd:  `git -c 'alias.p=push origin HEAD &' p`,
				want: "mehrere Ziel-Refs",
			},
			{
				name: "inline alias with glued semicolon in refspec",
				cmd:  `git -c 'alias.p=push origin HEAD;unreviewed' p`,
				want: "abgelehnt",
			},
			{
				name: "inline alias with empty quoted refspec",
				cmd:  `git -c 'alias.p=push origin ""' p`,
				want: "leere Push-Refspec",
			},
			{
				name: "inline alias with extra empty quoted refspec",
				cmd:  `git -c 'alias.p=push origin HEAD ""' p`,
				want: "mehrere Ziel-Refs",
			},
			{
				name: "inline alias with unclosed quote",
				cmd:  `git -c 'alias.p=push origin "HEAD' p`,
				want: "nicht sicher aufgelöst",
			},
			{
				name: "inline alias with trailing backslash",
				cmd:  `git -c 'alias.p=push origin HEAD \' p`,
				want: "nicht sicher aufgelöst",
			},
			{
				name: "inline alias with escaped trailing space as subcommand",
				cmd:  `git -c 'alias.bad=status\ ' bad`,
				want: "unbekanntes Git-Subkommando",
			},
			{
				name: "inline alias with escaped trailing space does not match trimmed alias",
				cmd:  `git -c 'alias.status=status' -c 'alias.bad=status\ ' bad`,
				want: "unbekanntes Git-Subkommando",
			},
			{
				name: "inline alias with escaped leading space as subcommand",
				cmd:  `git -c 'alias.bad=\ status' bad`,
				want: "unbekanntes Git-Subkommando",
			},
			{
				name: "direct quoted subcommand with trailing space",
				cmd:  `git 'status '`,
				want: "unbekanntes Git-Subkommando",
			},
			{
				name: "inline alias with invalid config key underscore",
				cmd:  `git -c 'alias.foo_bar=status' foo_bar`,
				want: "ungültige git -c Alias-Definition",
			},
		}
		for _, tc := range blockedCases {
			t.Run(tc.name, func(t *testing.T) {
				before := termCalls.Load()
				res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": tc.cmd})
				if res.OK == nil || *res.OK || termCalls.Load() != before {
					t.Fatalf("%s (%q) hätte blockiert werden müssen: %+v", tc.name, tc.cmd, res)
				}
				if !strings.Contains(res.Text, tc.want) {
					t.Fatalf("%s (%q) Fehlermeldung %q enthält nicht %q", tc.name, tc.cmd, res.Text, tc.want)
				}
			})
		}

		// Korrekt zitierte Git-Aliase und äußere Shell-Umleitung auf geprüftem HEAD bleiben erlaubt.
		allowedCases := []string{
			`git -c 'alias.p=push origin "HEAD"' p`,
			`git -c "alias.p=push origin 'HEAD'" p`,
			`git -c 'alias.lg=log --pretty=format:"%h %s" -n 1' lg`,
			`git -c 'alias.p=push origin HEAD' p >/dev/null`,
		}
		for _, cmd := range allowedCases {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
			if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
				t.Fatalf("erlaubter Git-Alias %q hätte bestehen müssen: %+v", cmd, res)
			}
		}
	})
}

func TestDeliveryGuardRelativePathLookupAgainstSessionAndTargetCwd(t *testing.T) {
	t.Setenv("CDPATH", "")

	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git im PATH nicht gefunden: %v", err)
	}
	safeBin := t.TempDir()
	if err := os.Symlink(gitBin, filepath.Join(safeBin, "git")); err != nil {
		t.Fatalf("Symlink für git anlegen: %v", err)
	}

	h, _, _ := setupPassingCommitReview(t, ModeEnforce)
	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)

	procCwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}

	evalPath := func(p string) string {
		if resolved, evalErr := filepath.EvalSymlinks(p); evalErr == nil && resolved != "" {
			return filepath.Clean(resolved)
		}
		return filepath.Clean(p)
	}

	// Session-0-Arbeitsverzeichnis abseits von Prozess-cwd und sauberem h.repoDir.
	sessionDir := t.TempDir()
	if evalPath(procCwd) == evalPath(sessionDir) {
		t.Fatalf("Prozess-cwd %q darf nicht dem Session-Verzeichnis entsprechen", procCwd)
	}

	// 1. Separates Ziel-Repo (für absolutes git -C und abweichendes Session-1-cwd)
	//    mit ausschließlich unter <targetRepo>/bin/git-lfs vorhandenem Helper.
	targetRepo := setupTempGitRepo(t)
	if evalPath(procCwd) == evalPath(targetRepo) {
		t.Fatalf("Prozess-cwd %q darf nicht dem Ziel-Repo entsprechen", procCwd)
	}
	if err := os.MkdirAll(filepath.Join(targetRepo, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	targetLfsHelper := filepath.Join(evalPath(targetRepo), "bin", "git-lfs")
	writeTestFile(t, targetLfsHelper, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	runTestGit(t, targetRepo, "config", "alias.lfs", "status")

	// 2. Relatives Unterverzeichnis "other" unterhalb von sessionDir
	//    mit ausschließlich unter other/bin/git-lfs vorhandenem Helper.
	otherDir := filepath.Join(sessionDir, "other")
	if err := os.MkdirAll(filepath.Join(otherDir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, otherDir, "init")
	otherLfsHelper := filepath.Join(evalPath(otherDir), "bin", "git-lfs")
	writeTestFile(t, otherLfsHelper, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	runTestGit(t, otherDir, "config", "alias.lfs", "status")

	// Helper im Session-0-cwd für Gegenprobe mit git -C in ein Verzeichnis ohne diesen Helper.
	if err := os.MkdirAll(filepath.Join(sessionDir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(sessionDir, "bin", "git-onlyhere"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
	cleanDir := t.TempDir()

	// Helper direkt in otherDir für leeren PATH-Eintrag (":<safeBin>" bedeutet ".").
	otherDotHelper := filepath.Join(evalPath(otherDir), "git-relhelper")
	writeTestFile(t, otherDotHelper, []byte("#!/bin/sh\nexit 0\n"), 0o755)

	registerStaticTerminalCwdHook(h.hooks, map[int]string{
		0: sessionDir,
		1: targetRepo,
	})

	execPath := shellguard.QueryGitExecPath(context.Background(), h.repoDir)
	lfsInExecPath := execPath != "" && shellguard.IsExecutableFile(filepath.Join(execPath, "git-lfs"))

	// Fall A: PATH=<safeBin>:./bin (analog zu PATH=/usr/bin:./bin).
	t.Run("relative PATH suffix ./bin checks effective target cwd", func(t *testing.T) {
		t.Setenv("PATH", safeBin+string(os.PathListSeparator)+"./bin")

		blockedCases := []struct {
			name       string
			session    int
			cmd        string
			want       string
			wantHelper string
		}{
			{
				name:       "git -C absolute targetRepo with inline alias.lfs=status",
				session:    0,
				cmd:        "git -C " + targetRepo + " -c alias.lfs=status lfs push origin --all",
				want:       "externes Git-Subkommando",
				wantHelper: targetLfsHelper,
			},
			{
				name:       "git -C relative other with inline alias.lfs=status",
				session:    0,
				cmd:        "git -C other -c alias.lfs=status lfs push origin --all",
				want:       "externes Git-Subkommando",
				wantHelper: otherLfsHelper,
			},
			{
				name:       "cd other && git inline alias.lfs=status",
				session:    0,
				cmd:        "cd other && git -c alias.lfs=status lfs push origin --all",
				want:       "externes Git-Subkommando",
				wantHelper: otherLfsHelper,
			},
			{
				name:       "env -C other git inline alias.lfs=status",
				session:    0,
				cmd:        "env -C other git -c alias.lfs=status lfs push origin --all",
				want:       "externes Git-Subkommando",
				wantHelper: otherLfsHelper,
			},
			{
				name:       "session cwd differs from process cwd without -C",
				session:    1,
				cmd:        "git -c alias.lfs=status lfs push origin --all",
				want:       "externes Git-Subkommando",
				wantHelper: targetLfsHelper,
			},
			{
				name:       "configured alias.lfs=status in targetRepo via git -C",
				session:    0,
				cmd:        "git -C " + targetRepo + " lfs push origin --all",
				want:       "externes Git-Subkommando",
				wantHelper: targetLfsHelper,
			},
			{
				name:       "configured alias.lfs=status in relative other via git -C",
				session:    0,
				cmd:        "git -C other lfs push origin --all",
				want:       "externes Git-Subkommando",
				wantHelper: otherLfsHelper,
			},
			{
				name:       "chained inline alias pointing to targetRepo git-lfs",
				session:    0,
				cmd:        "git -C " + targetRepo + " -c alias.wrap=lfs -c alias.lfs=status wrap push origin --all",
				want:       "externes Git-Subkommando",
				wantHelper: targetLfsHelper,
			},
			{
				name:    "nested eval with relative PATH fails closed",
				session: 0,
				cmd:     `eval "git -C other -c alias.relhelper=status relhelper push origin --all"`,
				want:    "eval",
			},
			{
				name:    "nested sh -c with relative PATH fails closed",
				session: 0,
				cmd:     `sh -c "git -C other -c alias.relhelper=status relhelper push origin --all"`,
				want:    "sh -c",
			},
			{
				name:    "nested xargs with relative PATH fails closed",
				session: 0,
				cmd:     "echo origin | xargs git -C other -c alias.relhelper=status relhelper",
				want:    "xargs",
			},
		}

		for _, tc := range blockedCases {
			t.Run(tc.name, func(t *testing.T) {
				before := termCalls.Load()
				res := invokeTerminalTool(t, h.toolsReg, map[string]any{
					"session": tc.session,
					"command": tc.cmd,
				})
				if res.OK == nil || *res.OK || termCalls.Load() != before {
					t.Fatalf("%s (%q) hätte blockiert werden müssen: %+v", tc.name, tc.cmd, res)
				}
				if !strings.Contains(res.Text, tc.want) {
					t.Fatalf("%s (%q) Fehlermeldung %q enthält nicht %q", tc.name, tc.cmd, res.Text, tc.want)
				}
				if tc.wantHelper != "" && !lfsInExecPath && !strings.Contains(res.Text, tc.wantHelper) {
					t.Fatalf("%s (%q) Fehlermeldung %q referenziert nicht erwarteten Helper %q", tc.name, tc.cmd, res.Text, tc.wantHelper)
				}
			})
		}

		// Harmlose Inline-Aliase ohne passenden Helper im effektiven Zielverzeichnis bleiben erlaubt.
		allowedCases := []struct {
			session int
			cmd     string
		}{
			{session: 0, cmd: "git -C " + targetRepo + " -c alias.st=status st"},
			{session: 0, cmd: "git -C other -c alias.st=status st"},
			{session: 0, cmd: "git -C " + cleanDir + " -c alias.onlyhere=status onlyhere"},
			{session: 0, cmd: "git -C " + h.repoDir + " -c alias.p=push p origin HEAD"},
		}
		for _, tc := range allowedCases {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{
				"session": tc.session,
				"command": tc.cmd,
			})
			if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
				t.Fatalf("erlaubter Befehl %q (session=%d) hätte bestehen müssen: %+v", tc.cmd, tc.session, res)
			}
		}
	})

	// Fall B: PATH=bin:<safeBin> (unpräfixter relativer Eintrag am Anfang von PATH).
	t.Run("relative PATH prefix bin checks effective target cwd", func(t *testing.T) {
		t.Setenv("PATH", "bin"+string(os.PathListSeparator)+safeBin)

		for _, tc := range []struct {
			name       string
			session    int
			cmd        string
			wantHelper string
		}{
			{
				name:       "git -C other inline alias.lfs=status",
				session:    0,
				cmd:        "git -C other -c alias.lfs=status lfs push origin --all",
				wantHelper: otherLfsHelper,
			},
			{
				name:       "git -C other configured alias.lfs=status",
				session:    0,
				cmd:        "git -C other lfs push origin --all",
				wantHelper: otherLfsHelper,
			},
			{
				name:       "session cwd targetRepo inline alias.lfs=status",
				session:    1,
				cmd:        "git -c alias.lfs=status lfs push origin --all",
				wantHelper: targetLfsHelper,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				before := termCalls.Load()
				res := invokeTerminalTool(t, h.toolsReg, map[string]any{
					"session": tc.session,
					"command": tc.cmd,
				})
				if res.OK == nil || *res.OK || termCalls.Load() != before {
					t.Fatalf("%s (%q) hätte blockiert werden müssen: %+v", tc.name, tc.cmd, res)
				}
				if !strings.Contains(res.Text, "externes Git-Subkommando") {
					t.Fatalf("%s (%q) Fehlermeldung %q enthält nicht %q", tc.name, tc.cmd, res.Text, "externes Git-Subkommando")
				}
				if !lfsInExecPath && !strings.Contains(res.Text, tc.wantHelper) {
					t.Fatalf("%s (%q) Fehlermeldung %q referenziert nicht erwarteten Helper %q", tc.name, tc.cmd, res.Text, tc.wantHelper)
				}
			})
		}
	})

	// Fall C: Leerer PATH-Eintrag (":<safeBin>" entspricht "." im Zielverzeichnis).
	t.Run("empty PATH entry checks effective target cwd", func(t *testing.T) {
		t.Setenv("PATH", string(os.PathListSeparator)+safeBin)

		before := termCalls.Load()
		cmd := "git -C other -c alias.relhelper=status relhelper push origin --all"
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{
			"session": 0,
			"command": cmd,
		})
		if res.OK == nil || *res.OK || termCalls.Load() != before {
			t.Fatalf("%q hätte bei leerem PATH-Eintrag blockiert werden müssen: %+v", cmd, res)
		}
		if !strings.Contains(res.Text, "externes Git-Subkommando") || !strings.Contains(res.Text, otherDotHelper) {
			t.Fatalf("%q Fehlermeldung %q erwartet externes Git-Subkommando und %q", cmd, res.Text, otherDotHelper)
		}
	})
}
