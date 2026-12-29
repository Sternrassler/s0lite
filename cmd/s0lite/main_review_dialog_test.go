package main

import (
	"bytes"
	"context"
	"encoding/json"

	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"strings"
	"sync/atomic"

	"testing"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions/tui"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/terminal"
)

func TestExecuteReviewPluginRegistrationHelpStatuslineAndDeliveryGuard(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")
	t.Setenv("S0LITE_REVIEW_MODE", "")

	// 1. Isolierte Registries: review-Plugin, /help, /review status, Statusline und /plugins off/on prüfen.
	isoHooks := core.NewHookRegistry()
	isoCmds := core.NewCommandRegistry()
	isoPlugins := core.NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		[]string{"--help"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		isoHooks,
		isoCmds,
		isoPlugins,
	)
	if code != 0 {
		t.Fatalf("--help Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	var reviewLoaded bool
	for _, p := range isoPlugins.Loaded() {
		if p.Name == "s0lite/review" && p.Bundled {
			reviewLoaded = true
			break
		}
	}
	if !reviewLoaded {
		t.Fatalf("s0lite/review wurde in isolierter Registry nicht als Bundled-Plugin geladen: %v", isoPlugins.Loaded())
	}
	helpOut := stdout.String()
	for _, want := range []string{"review", "approve", "verify"} {
		if !strings.Contains(helpOut, want) {
			t.Fatalf("--help Ausgabe fehlt %q:\n%s", want, helpOut)
		}
	}
	if _, ok := isoCmds.Find("review"); !ok {
		t.Fatal("Befehl /review fehlt in isolierter CommandRegistry")
	}

	// 2. Globale Registries (nil, nil, nil): executeWithSignalStop bindet ebenfalls sauber über PluginRegistrar.
	func() {
		defer core.SetDefaultConfig(nil)

		stdout.Reset()
		stderr.Reset()
		code = executeWithRegistries(
			context.Background(),
			nil,
			strings.NewReader("/statusline\n/review status\n/exit\n"),
			&stdout,
			&stderr,
			nil,
			nil,
			nil,
			nil,
		)
		if code != 0 {
			t.Fatalf("globale Session Exit-Code = %d, stderr=%q", code, stderr.String())
		}
		sessOut := stdout.String()
		if !strings.Contains(sessOut, "Statusline aktiv:") || !strings.Contains(sessOut, "review") {
			t.Fatalf("Statusline fehlt \"review\":\n%s", sessOut)
		}
		if !strings.Contains(sessOut, "Review mode: assist") {
			t.Fatalf("/review status Ausgabe unerwartet:\n%s", sessOut)
		}
	}()

	// 2b. Toggle via /plugins off|on s0lite/review prüfen.
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		nil,
		strings.NewReader("/plugins off s0lite/review\n/exit\n"),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("/plugins off s0lite/review Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	offCmds := core.NewCommandRegistry()
	offPlugins := core.NewPluginRegistry()
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--help"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		offCmds,
		offPlugins,
	)
	if code != 0 {
		t.Fatalf("--help nach /plugins off Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	for _, p := range offPlugins.Loaded() {
		if p.Name == "s0lite/review" {
			t.Fatal("deaktiviertes Plugin s0lite/review wurde trotzdem geladen")
		}
	}
	if _, ok := offCmds.Find("review"); ok {
		t.Fatal("Befehl /review dürfte bei deaktiviertem Plugin nicht registriert sein")
	}

	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		nil,
		strings.NewReader("/plugins on s0lite/review\n/exit\n"),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("/plugins on s0lite/review Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	onCmds := core.NewCommandRegistry()
	onPlugins := core.NewPluginRegistry()
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--help"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		onCmds,
		onPlugins,
	)
	if code != 0 {
		t.Fatalf("--help nach /plugins on Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	reloadedReview := false
	for _, p := range onPlugins.Loaded() {
		if p.Name == "s0lite/review" {
			reloadedReview = true
			break
		}
	}
	if !reloadedReview {
		t.Fatal("wieder aktiviertes Plugin s0lite/review wurde nicht geladen")
	}
	if _, ok := onCmds.Find("review"); !ok {
		t.Fatal("Befehl /review fehlt nach /plugins on s0lite/review")
	}

	// 3. Isolierter End-to-End-Lauf mit S0LITE_REVIEW_MODE=enforce:
	//    Session 0 wechselt per cd von demo-repo-a nach demo-repo-b; anschließend
	//    blockiert der Delivery-Guard git push spezifisch wegen fehlendem Review-Run
	//    für demo-repo-b (weist die Live-Shell-cwd-Anbindung in main.go nach).
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(origWd)
	})
	initGitRepo := func(dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("git", "init")
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git init %s fehlgeschlagen: %v (%s)", dir, err, string(out))
		}
	}
	repoA := filepath.Join(base, "demo-repo-a")
	repoB := filepath.Join(base, "demo-repo-b")
	initGitRepo(repoA)
	initGitRepo(repoB)
	if err := os.Chdir(repoA); err != nil {
		t.Fatal(err)
	}

	t.Setenv("S0LITE_REVIEW_MODE", "enforce")
	var reqCount atomic.Int32
	var guardBlockMsg atomic.Value
	var sawReviewTools atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var payload struct {
			Messages []llm.Message `json:"messages"`
			Tools    []llm.ToolDef `json:"tools"`
		}
		_ = json.Unmarshal(raw, &payload)

		w.Header().Set("Content-Type", "text/event-stream")
		switch reqCount.Add(1) {
		case 1:
			foundTools := make(map[string]bool, len(payload.Tools))
			for _, td := range payload.Tools {
				foundTools[td.Function.Name] = true
			}
			if foundTools["review_scope"] && foundTools["review_run"] && foundTools["review_verify"] {
				sawReviewTools.Store(true)
			}
			cdArgs, _ := json.Marshal(map[string]any{"command": "cd '" + strings.ReplaceAll(repoB, "'", `'\''`) + "'"})
			evt, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{
					"delta": map[string]any{
						"tool_calls": []map[string]any{{
							"index": 0,
							"id":    "call_cd_1",
							"type":  "function",
							"function": map[string]any{
								"name":      "terminal",
								"arguments": string(cdArgs),
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
			_, _ = io.WriteString(w, "data: "+string(evt)+"\n\ndata: [DONE]\n\n")
			return
		case 2:
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_push_1\",\"type\":\"function\",\"function\":{\"name\":\"terminal\",\"arguments\":\"{\\\"command\\\":\\\"git push\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		for _, m := range payload.Messages {
			if m.Role == "tool" && m.ToolCallID == "call_push_1" {
				guardBlockMsg.Store(m.Text())
			}
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Push durch Guard blockiert\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	globalRoot := filepath.Join(home, "config", ".s0lite")
	if err := os.MkdirAll(globalRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgJSON, err := json.Marshal(map[string]any{
		"provider": "mock",
		"model":    "mock-model",
		"providers": map[string]any{
			"mock": map[string]any{
				"url": srv.URL,
				"key": "",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalRoot, "config.json"), cfgJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	enforceHooks := core.NewHookRegistry()
	enforceCmds := core.NewCommandRegistry()
	enforcePlugins := core.NewPluginRegistry()
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		nil,
		strings.NewReader("Bitte pushen\n"),
		&stdout,
		&stderr,
		nil,
		enforceHooks,
		enforceCmds,
		enforcePlugins,
	)
	if code != 0 {
		t.Fatalf("Enforce-Turn Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	if !sawReviewTools.Load() {
		t.Fatal("review_scope/review_run/review_verify fehlen in der lokalen Tool-Registry von main.go")
	}
	gotBlock, _ := guardBlockMsg.Load().(string)
	wantReasons := []string{"Review-Delivery-Guard", "kein Review-Run", "demo-repo-b-"}
	if runtime.GOOS == "darwin" {
		// Auf Darwin ohne /proc/<pid>/cwd liefert SessionCwd für laufende Shells fail-closed ("", false),
		// sodass der Delivery-Guard im Modus enforce deterministisch wegen fehlendem Shell-cwd blockiert (ADR 0001).
		wantReasons = []string{"Review-Delivery-Guard", "aktuelles Shell-Arbeitsverzeichnis für Session 0 fehlt"}
	}
	for _, want := range wantReasons {
		if !strings.Contains(gotBlock, want) {
			t.Fatalf("Delivery-Guard-Antwort %q enthält nicht erwarteten Blockadegrund %q", gotBlock, want)
		}
	}
	if !strings.Contains(stdout.String(), "Push durch Guard blockiert") {
		t.Fatalf("Modellantwort fehlt nach Guard-Blockade: %q", stdout.String())
	}
}

func TestMain(m *testing.M) {
	_ = os.Unsetenv("S0LITE_SESSION")
	_ = os.Unsetenv("S0LITE_REVIEW_MODE")
	os.Exit(m.Run())
}

func TestConfigureTerminalSpill(t *testing.T) {
	mgr := terminal.NewManager(nil, nil)
	defer mgr.CloseAll()

	if got := mgr.SpillThreshold(); got != terminal.DefaultSpillThresholdChars {
		t.Fatalf("default spillThreshold = %d, want %d", got, terminal.DefaultSpillThresholdChars)
	}

	t.Setenv("S0LITE_TERMINAL_SPILL_CHARS", "8000")
	configureTerminalSpill(mgr, nil, nil)
	if got := mgr.SpillThreshold(); got != 8000 {
		t.Fatalf("env override spillThreshold = %d, want 8000", got)
	}

	t.Setenv("S0LITE_TERMINAL_SPILL_CHARS", "0")
	configureTerminalSpill(mgr, nil, nil)
	if got := mgr.SpillThreshold(); got >= 0 {
		t.Fatalf("env 0 should disable spill, got %d", got)
	}
}

func TestExecuteIsolatedVersionDoesNotCreateChatDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("S0LITE_HOME", home)
	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		[]string{"--isolated", "--version"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("--isolated --version Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), core.Version) {
		t.Fatalf("--isolated --version Ausgabe = %q, erwartet %q", stdout.String(), core.Version)
	}
	if strings.Contains(stdout.String(), "Resume:") {
		t.Fatalf("--isolated --version darf keinen Resume-Hinweis drucken: %q", stdout.String())
	}
	if entries, err := os.ReadDir(filepath.Join(home, "chats")); err == nil && len(entries) > 0 {
		t.Fatalf("--isolated --version darf keinen Chat-Ordner anlegen: %v", entries)
	}
}

func TestExecuteSpillRemainsActiveAfterCwdReload(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")
	t.Setenv("S0LITE_TERMINAL_SPILL_CHARS", "")

	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(origWd)
	})

	dirA := filepath.Join(base, "dir-a")
	dirB := filepath.Join(base, "dir-b")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirB, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dirA); err != nil {
		t.Fatal(err)
	}

	extractSpillPath := func(t *testing.T, out string) string {
		t.Helper()
		const prefix = "[Output spilled to file: "
		if !strings.HasPrefix(out, prefix) {
			t.Fatalf("erwartet Spill-Header, bekam: %q", out[:min(len(out), 200)])
		}
		rest := strings.TrimPrefix(out, prefix)
		end := strings.Index(rest, " (")
		if end <= 0 {
			t.Fatalf("Spill-Pfad nicht parsbar aus: %q", out[:min(len(out), 200)])
		}
		return rest[:end]
	}

	var reqCount atomic.Int32
	var spillPath1 atomic.Value
	var spillPath2 atomic.Value
	var toolOut1 atomic.Value
	var toolOut2 atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var payload struct {
			Messages []llm.Message `json:"messages"`
		}
		_ = json.Unmarshal(raw, &payload)

		w.Header().Set("Content-Type", "text/event-stream")
		switch reqCount.Add(1) {
		case 1:
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_spill_1\",\"type\":\"function\",\"function\":{\"name\":\"terminal\",\"arguments\":\"{\\\"command\\\":\\\"printf 'FIRST-HEAD\\\\n'; seq 1 1200; printf 'FIRST-TAIL\\\\n'\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
			return
		case 2:
			for _, m := range payload.Messages {
				if m.Role == "tool" && m.ToolCallID == "call_spill_1" {
					toolOut1.Store(m.Text())
					if strings.HasPrefix(m.Text(), "[Output spilled to file: ") {
						spillPath1.Store(extractSpillPath(t, m.Text()))
					}
				}
			}
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Erste Runde fertig\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			return
		case 3:
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_spill_2\",\"type\":\"function\",\"function\":{\"name\":\"terminal\",\"arguments\":\"{\\\"command\\\":\\\"printf 'SECOND-HEAD\\\\n'; seq 1 1200; printf 'SECOND-TAIL\\\\n'\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
			return
		default:
			for _, m := range payload.Messages {
				if m.Role == "tool" && m.ToolCallID == "call_spill_2" {
					txt := m.Text()
					toolOut2.Store(txt)
					if strings.HasPrefix(txt, "[Output spilled to file: ") {
						p2 := extractSpillPath(t, txt)
						spillPath2.Store(p2)
						if data, readErr := os.ReadFile(p2); readErr != nil {
							t.Errorf("Spill-Datei nach /cwd %q nicht lesbar: %v", p2, readErr)
						} else if !strings.Contains(string(data), "SECOND-HEAD") || !strings.Contains(string(data), "SECOND-TAIL") {
							t.Errorf("Spill-Datei %q unvollständig", p2)
						}
					}
				}
			}
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Zweite Runde fertig\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			return
		}
	}))
	defer srv.Close()

	globalRoot := filepath.Join(home, "config", ".s0lite")
	if err := os.MkdirAll(globalRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgJSON, err := json.Marshal(map[string]any{
		"provider": "mock",
		"model":    "mock-model",
		"providers": map[string]any{
			"mock": map[string]any{
				"url": srv.URL,
				"key": "",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalRoot, "config.json"), cfgJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		nil,
		strings.NewReader("Erster Lauf\n/cwd "+dirB+"\nZweiter Lauf\n"),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("Exit-Code = %d, stderr=%q, stdout=%q", code, stderr.String(), stdout.String())
	}
	if gotReqs := reqCount.Load(); gotReqs != 4 {
		t.Fatalf("LLM-Anfragen = %d, erwartet 4 (stdout=%q)", gotReqs, stdout.String())
	}

	gotOut1, _ := toolOut1.Load().(string)
	if !strings.HasPrefix(gotOut1, "[Output spilled to file: ") {
		t.Fatalf("erster Terminal-Output wurde nicht gespillt: %q", gotOut1[:min(len(gotOut1), 200)])
	}
	p1, _ := spillPath1.Load().(string)
	if filepath.Base(p1) != "out-1.txt" {
		t.Fatalf("erster Spill-Dateiname = %q, erwartet out-1.txt", filepath.Base(p1))
	}

	gotOut2, _ := toolOut2.Load().(string)
	if strings.Contains(gotOut2, "[spill failed: terminal manager closed]") {
		t.Fatalf("Spill nach /cwd fälschlich geschlossen: %q", gotOut2[:min(len(gotOut2), 200)])
	}
	if !strings.HasPrefix(gotOut2, "[Output spilled to file: ") {
		t.Fatalf("zweiter Terminal-Output nach /cwd wurde nicht gespillt: %q", gotOut2[:min(len(gotOut2), 200)])
	}
	p2, _ := spillPath2.Load().(string)
	if filepath.Base(p2) != "out-1.txt" {
		t.Fatalf("zweiter Spill-Dateiname nach /cwd = %q, erwartet out-1.txt", filepath.Base(p2))
	}
	if filepath.Dir(p2) == filepath.Dir(p1) {
		t.Fatalf("erwartet neues spillDir nach /cwd, bekam erneut %q", filepath.Dir(p2))
	}
	// Shutdown-defer (mgr.CloseAll()) muss beide Spill-Verzeichnisse bereinigt haben.
	if _, err := os.Stat(filepath.Dir(p1)); !os.IsNotExist(err) {
		t.Fatalf("altes spillDir %q existiert noch nach /cwd+Shutdown: %v", filepath.Dir(p1), err)
	}
	if _, err := os.Stat(filepath.Dir(p2)); !os.IsNotExist(err) {
		t.Fatalf("zweites spillDir %q wurde im Shutdown-defer nicht bereinigt: %v", filepath.Dir(p2), err)
	}
	if !strings.Contains(stdout.String(), dirB) || !strings.Contains(stdout.String(), "Zweite Runde fertig") {
		t.Fatalf("stdout fehlt erwartete Ausgabe nach /cwd:\n%s", stdout.String())
	}
}

func TestExecuteWiresCoreUIDialogAndAskingCallbacksPreservingHooks(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()

	var capturedUI *core.UI
	hooks.Before("input.asking", -10, func(c *core.Call) error {
		if len(c.Args) > 0 {
			if u, ok := c.Args[0].(*core.UI); ok && u != nil {
				capturedUI = u
			}
		}
		return nil
	})

	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		[]string{"--provider"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		hooks,
		cmds,
		plugins,
	)
	if code != 0 {
		t.Fatalf("--provider Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	if capturedUI == nil {
		t.Fatal("input.asking wurde bei --provider nicht mit *core.UI aufgerufen")
	}
	if capturedUI.AskingFunc == nil || !capturedUI.HasRunDialogFunc() {
		t.Fatalf("main.go muss AskingFunc (%v) und RunDialogFunc (%v) auf core.UI verdrahten", capturedUI.AskingFunc != nil, capturedUI.HasRunDialogFunc())
	}

	// Hook-Dispatch-Semantik (Before/After) bleibt trotz gesetzter Callbacks erhalten.
	hookUI := core.NewUI(strings.NewReader(""), io.Discard, io.Discard, func() bool { return true })
	hookUI.IsStdinTTY = func() bool { return true }
	hookReg := core.NewHookRegistry()
	inp := tui.NewInputExtension(nil, hookReg, core.NewCommandRegistry(), nil, nil, hookUI)
	hookUI.SetAskingFunc(inp.Asking)
	hookUI.SetRunDialogFunc(inp.RunDialog)
	inp.RegisterHooks(hookReg)

	if !core.Asking(context.Background(), hookReg, hookUI) {
		t.Fatal("core.Asking hätte mit verdrahtetem AskingFunc true liefern müssen")
	}
	if core.Asking(core.WithAskingSuppressed(context.Background()), hookReg, hookUI) {
		t.Fatal("WithAskingSuppressed muss trotz verdrahteter Callbacks false liefern")
	}

	var beforeSawDialog bool
	hookReg.Before("input.run", -10, func(c *core.Call) error {
		if _, ok := c.Args[0].(*core.DialogBox); ok {
			beforeSawDialog = true
			c.SetResult("hook-intercepted")
		}
		return nil
	})
	dlg := core.NewBox()
	dlg.Label = "MainTest"
	res, cancelled, runErr := core.RunDialog(context.Background(), hookReg, hookUI, dlg)
	if runErr != nil || cancelled || res != "hook-intercepted" || !beforeSawDialog {
		t.Fatalf("Before-Hook-Dispatch auf input.run gebrochen: res=%q cancelled=%v err=%v saw=%v", res, cancelled, runErr, beforeSawDialog)
	}
}

func TestExecuteDisabledInputPluginBlocksAskingAndDialogs(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)

	globalRoot := filepath.Join(home, "config", ".s0lite")
	if err := os.MkdirAll(globalRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalRoot, "config.json"), []byte(`{"plugins":{"input":false}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()

	var capturedUI *core.UI
	hooks.Before("input.asking", -10, func(c *core.Call) error {
		if len(c.Args) > 0 {
			if u, ok := c.Args[0].(*core.UI); ok && u != nil {
				capturedUI = u
			}
		}
		return nil
	})

	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		[]string{"--provider"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		hooks,
		cmds,
		plugins,
	)
	if code != 0 {
		t.Fatalf("--provider mit plugins.input=false Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	if plugins.IsLoaded("input") {
		t.Fatal("input-Plugin hätte deaktiviert bleiben müssen")
	}
	if capturedUI == nil {
		t.Fatal("input.asking wurde bei --provider nicht mit *core.UI aufgerufen")
	}

	// Selbst bei simuliertem TTY dürfen weder core.Asking noch core.RunDialog oder tui.RunDialog
	// bei deaktiviertem input-Plugin einen TUI-Dialog starten.
	capturedUI.IsTTY = func() bool { return true }
	capturedUI.IsStdinTTY = func() bool { return true }

	if core.Asking(context.Background(), hooks, capturedUI) {
		t.Fatal("core.Asking(hooks) muss bei plugins.input=false false liefern")
	}
	if core.Asking(context.Background(), nil, capturedUI) {
		t.Fatal("core.Asking(nil) muss bei plugins.input=false false liefern")
	}

	dlg := core.NewBox()
	dlg.Label = "SecretDialog"
	dlg.Secret = true
	res, cancelled, err := core.RunDialog(context.Background(), hooks, capturedUI, dlg)
	if err != nil || !cancelled || res != "" {
		t.Fatalf("core.RunDialog(hooks) bei plugins.input=false = (%q, %v, %v), erwartet (\"\", true, nil)", res, cancelled, err)
	}
	res, cancelled, err = core.RunDialog(context.Background(), nil, capturedUI, dlg)
	if err != nil || !cancelled || res != "" {
		t.Fatalf("core.RunDialog(nil) bei plugins.input=false = (%q, %v, %v), erwartet (\"\", true, nil)", res, cancelled, err)
	}

}
