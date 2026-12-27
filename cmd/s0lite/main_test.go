package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/terminal"
	"github.com/Sternrassler/s0lite/internal/tools"
)

func TestExecuteLoadsConfigEnvPluginsHooks(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("S0LITE_TEST_CLI_ENV", "")

	globalRoot := filepath.Join(home, "config", ".s0lite")
	if err := os.MkdirAll(globalRoot, 0o700); err != nil {
		t.Fatalf("MkdirAll fehlgeschlagen: %v", err)
	}
	if err := os.WriteFile(filepath.Join(globalRoot, ".env"), []byte("S0LITE_TEST_CLI_KEY=aus-dotenv\n"), 0o600); err != nil {
		t.Fatalf(".env schreiben fehlgeschlagen: %v", err)
	}
	if err := os.WriteFile(filepath.Join(globalRoot, "config.json"), []byte(`{"cli":{"ok":true}}`), 0o600); err != nil {
		t.Fatalf("config.json schreiben fehlgeschlagen: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Unsetenv("S0LITE_TEST_CLI_KEY")
	})

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()

	pluginInited := false
	hookCalled := false
	configureHookCalled := false
	plugins.RegisterBundled(core.Plugin{
		Name: "acme/cli-plugin",
		Init: func() {
			pluginInited = true
			hooks.Before("kernel.run", 1, func(_ *core.Call) error {
				hookCalled = true
				return nil
			})
			hooks.After("kernel.configure", 1, func(_ *core.Call) error {
				configureHookCalled = true
				return nil
			})
		},
	})

	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		[]string{"--version"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		hooks,
		cmds,
		plugins,
	)

	if code != 0 {
		t.Fatalf("unerwarteter Exit-Code %d, stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), core.Version) {
		t.Fatalf("Ausgabe %q enthält nicht Version %q", stdout.String(), core.Version)
	}
	if !pluginInited {
		t.Fatal("gebündeltes Plugin wurde beim Start nicht initialisiert")
	}
	if !hookCalled {
		t.Fatal("kernel.run Hook aus Plugin.Init wurde nicht ausgelöst")
	}
	if !configureHookCalled {
		t.Fatal("kernel.configure Hook aus Plugin.Init wurde nicht ausgelöst")
	}
	if got := os.Getenv("S0LITE_TEST_CLI_KEY"); got != "aus-dotenv" {
		t.Fatalf("S0LITE_TEST_CLI_KEY = %q, erwartet %q", got, "aus-dotenv")
	}
}

func TestExecuteSIGINTExit130(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)

	pr, pw := io.Pipe()
	defer pw.Close()

	sigCh := make(chan os.Signal, 1)
	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()

	started := make(chan struct{})
	hooks.After("kernel.start", 1, func(_ *core.Call) error {
		close(started)
		return nil
	})

	done := make(chan int, 1)
	var stdout, stderr bytes.Buffer
	go func() {
		done <- executeWithRegistries(
			context.Background(),
			nil,
			pr,
			&stdout,
			&stderr,
			sigCh,
			hooks,
			cmds,
			plugins,
		)
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("Kernel-Start hat nicht rechtzeitig ausgelöst")
	}

	sigCh <- syscall.SIGINT

	select {
	case code := <-done:
		if code != 130 {
			t.Fatalf("Exit-Code = %d, erwartet 130", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("execute hat auf SIGINT nicht rechtzeitig reagiert")
	}
}

func TestExecuteUnknownCLICommandFails(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()

	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		[]string{"--versoin"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		hooks,
		cmds,
		plugins,
	)

	if code == 0 {
		t.Fatalf("unbekannter CLI-Befehl lieferte Exit-Code 0, erwartet != 0")
	}
	if !strings.Contains(stderr.String(), core.ErrCommandNotFound.Error()) {
		t.Fatalf("stderr = %q, erwartet Fehlermeldung mit %q", stderr.String(), core.ErrCommandNotFound.Error())
	}
}

func TestExecuteSIGINTCallsStopSignal(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)

	pr, pw := io.Pipe()
	defer pw.Close()

	sigCh := make(chan os.Signal, 1)
	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()

	started := make(chan struct{})
	hooks.After("kernel.start", 1, func(_ *core.Call) error {
		close(started)
		return nil
	})

	var stopCalls atomic.Int32
	done := make(chan int, 1)
	var stdout, stderr bytes.Buffer
	go func() {
		done <- executeWithSignalStop(
			context.Background(),
			nil,
			pr,
			&stdout,
			&stderr,
			sigCh,
			func() { stopCalls.Add(1) },
			hooks,
			cmds,
			plugins,
		)
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("Kernel-Start hat nicht rechtzeitig ausgelöst")
	}

	sigCh <- syscall.SIGINT

	select {
	case code := <-done:
		if code != 130 {
			t.Fatalf("Exit-Code = %d, erwartet 130", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("executeWithSignalStop hat auf SIGINT nicht rechtzeitig reagiert")
	}
	if stopCalls.Load() != 1 {
		t.Fatalf("stopSignal Aufrufe = %d, erwartet 1 (zweites SIGINT muss OS-Standard auslösen)", stopCalls.Load())
	}
}

func TestExecuteShortFlagsAndArgvPreservation(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()

	var gotRaw []string
	var gotStr string
	cmds.Register(core.Command{
		Name:        "echo",
		Description: "Test-Echo",
		Run: func(ctx context.Context, args string) (int, error) {
			gotStr = args
			if raw, ok := core.CommandArgsFromContext(ctx); ok {
				gotRaw = raw
			}
			return 0, nil
		},
	})

	var stdout, stderr bytes.Buffer
	if code := executeWithRegistries(context.Background(), []string{"-v"}, strings.NewReader(""), &stdout, &stderr, nil, hooks, cmds, plugins); code != 0 {
		t.Fatalf("-v Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), core.Version) {
		t.Fatalf("-v Ausgabe = %q, erwartet Version %q", stdout.String(), core.Version)
	}

	stdout.Reset()
	stderr.Reset()
	if code := executeWithRegistries(context.Background(), []string{"-h"}, strings.NewReader(""), &stdout, &stderr, nil, hooks, cmds, plugins); code != 0 {
		t.Fatalf("-h Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "version") || !strings.Contains(stdout.String(), "help") {
		t.Fatalf("-h Ausgabe = %q, erwartet Befehlsliste", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := executeWithRegistries(context.Background(), []string{"--echo", "a b", "c"}, strings.NewReader(""), &stdout, &stderr, nil, hooks, cmds, plugins); code != 0 {
		t.Fatalf("--echo Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	if !slices.Equal(gotRaw, []string{"a b", "c"}) {
		t.Fatalf("argv-Grenzen gingen verloren: %#v", gotRaw)
	}
	if gotStr != `"a b" c` {
		t.Fatalf("formatierte Args = %q, erwartet %q", gotStr, `"a b" c`)
	}
}

func TestExecuteNonGlobalHooksRunConfigLoadAndPresetsMerge(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)

	const presetName = "isolated-preset-test"
	llm.Presets.Register(llm.Provider{
		Name:  presetName,
		Title: "Isolated Preset",
		URL:   "https://isolated.example/v1",
	})
	t.Cleanup(func() {
		llm.Presets.Delete(presetName)
	})

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()

	var configLoadCount atomic.Int32
	hooks.After("core.config.load", 10, func(_ *core.Call) error {
		configLoadCount.Add(1)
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
	if configLoadCount.Load() == 0 {
		t.Fatal("core.config.load wurde nicht auf der nicht-globalen Hook-Registry ausgelöst")
	}
	if !strings.Contains(stdout.String(), presetName) {
		t.Fatalf("--provider Ausgabe enthält Preset %q nicht: %q", presetName, stdout.String())
	}
}

func TestExecuteAllPluginsRegisteredAndHelpListsAllCommands(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()

	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		[]string{"--help"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		hooks,
		cmds,
		plugins,
	)
	if code != 0 {
		t.Fatalf("--help Exit-Code = %d, stderr=%q", code, stderr.String())
	}

	loadedNames := make(map[string]bool)
	for _, p := range plugins.Loaded() {
		loadedNames[p.Name] = true
	}
	for _, wantPlugin := range []string{
		"terminal", "background", "params", "reasoning", "cache", "model",
		"chat", "agent", "cwd", "branch", "usage", "today", "title", "wait", "commands",
		"trust", "context", "skills", "compact", "header", "info",
		"input", "paste", "markdown", "progress", "statusline",
		"plugins", "github",
		"s0lite/acp", "s0lite/pipe",
		"s0lite/goal", "s0lite/transcript", "s0lite/image", "s0lite/heal", "s0lite/tips", "s0lite/update", "s0lite/voice", "s0lite/review",
		"s0lite/anthropic", "s0lite/gemini", "s0lite/codex", "s0lite/kimi",
	} {
		if !loadedNames[wantPlugin] {
			t.Errorf("Plugin %q wurde nicht geladen: %v", wantPlugin, plugins.Loaded())
		}
	}

	out := stdout.String()
	for _, wantCmd := range []string{
		"acp", "cleanup", "clear", "compact", "context", "continue", "cwd", "exit", "goal", "help", "image", "info", "init",
		"model", "params", "pipe", "plugins", "provider", "reasoning", "redraw", "reload",
		"resume", "review", "statusline", "terminals", "tips", "title", "transcript", "trust", "update", "verbosity", "version", "wait",
	} {
		if !strings.Contains(out, wantCmd) {
			t.Errorf("--help Ausgabe fehlt Befehl %q:\n%s", wantCmd, out)
		}
	}

	stdout.Reset()
	stderr.Reset()
	if provCode := executeWithRegistries(
		context.Background(),
		[]string{"--provider"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	); provCode != 0 {
		t.Fatalf("--provider Exit-Code = %d, stderr=%q", provCode, stderr.String())
	}
	if !strings.Contains(stdout.String(), "kimi") {
		t.Errorf("--provider Ausgabe fehlt Preset %q:\n%s", "kimi", stdout.String())
	}
}

func TestExecuteIsolatedFlagCreatesChatConfigAndEnv(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()

	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		[]string{"--isolated"},
		strings.NewReader("/exit\n"),
		&stdout,
		&stderr,
		nil,
		hooks,
		cmds,
		plugins,
	)
	if code != 0 {
		t.Fatalf("--isolated Exit-Code = %d, stderr=%q", code, stderr.String())
	}

	entries, err := os.ReadDir(filepath.Join(home, "chats"))
	if err != nil {
		t.Fatalf("chats-Verzeichnis fehlt: %v", err)
	}
	if len(entries) != 1 || !entries[0].IsDir() {
		t.Fatalf("Erwartete genau 1 isolierten Chat-Ordner, bekam %d", len(entries))
	}
	chatDir := filepath.Join(home, "chats", entries[0].Name())
	cfgRaw, err := os.ReadFile(filepath.Join(chatDir, "config.json"))
	if err != nil {
		t.Fatalf("isolierte config.json fehlt: %v", err)
	}
	if !strings.Contains(string(cfgRaw), `"isolated": true`) {
		t.Fatalf("isolierte config.json enthält keinen isolated-Marker: %s", string(cfgRaw))
	}
	if _, err := os.Stat(filepath.Join(chatDir, ".env")); err != nil {
		t.Fatalf("isolierte .env fehlt: %v", err)
	}
	if _, err := os.Stat(filepath.Join(chatDir, "meta.json")); err != nil {
		t.Fatalf("isolierte meta.json fehlt: %v", err)
	}
}

func TestExecutePipeTurnWithTerminalToolAndPersistence(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")

	var reqCount atomic.Int32
	var sawTerminalTool atomic.Bool
	var sawSections atomic.Bool
	var sawToolResult atomic.Bool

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

		for _, td := range payload.Tools {
			if td.Function.Name == "terminal" {
				sawTerminalTool.Store(true)
			}
		}
		if len(payload.Messages) > 0 && payload.Messages[0].Role == "system" {
			sys := payload.Messages[0].Text()
			if strings.Contains(sys, "<cwd>") && strings.Contains(sys, "<date>") {
				sawSections.Store(true)
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		if reqCount.Add(1) == 1 {
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_term_1\",\"type\":\"function\",\"function\":{\"name\":\"terminal\",\"arguments\":\"{\\\"command\\\":\\\"printf 'from-terminal'\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
			return
		}

		for _, m := range payload.Messages {
			if m.Role == "tool" && strings.Contains(m.Text(), "from-terminal") {
				sawToolResult.Store(true)
			}
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Ergebnis: from-terminal\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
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

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()

	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		nil,
		strings.NewReader("Bitte Terminal ausführen\n"),
		&stdout,
		&stderr,
		nil,
		hooks,
		cmds,
		plugins,
	)
	if code != 0 {
		t.Fatalf("Pipe-Turn Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	if !sawTerminalTool.Load() {
		t.Fatal("terminal-Tool wurde nicht an llm.Client.Complete übergeben")
	}
	if !sawSections.Load() {
		t.Fatal("System-Prompt enthielt keine cwd/date Sections")
	}
	if !sawToolResult.Load() {
		t.Fatal("Tool-Ergebnis 'from-terminal' wurde nicht an die 2. LLM-Runde übergeben")
	}
	if !strings.Contains(stdout.String(), "Ergebnis: from-terminal") {
		t.Fatalf("stdout fehlt Modellantwort: %q", stdout.String())
	}
	if !strings.Contains(stdout.String(), "resume ") {
		t.Fatalf("stdout fehlt Farewell Resume-Befehl: %q", stdout.String())
	}

	entries, err := os.ReadDir(filepath.Join(home, "chats"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("Erwartete 1 persistierten Chat nach Pipe-Turn: entries=%v err=%v", entries, err)
	}
	chatDir := filepath.Join(home, "chats", entries[0].Name())
	for _, f := range []string{"meta.json", "messages.jsonl", "scrollback.jsonl", "inputs.json"} {
		if _, err := os.Stat(filepath.Join(chatDir, f)); err != nil {
			t.Errorf("Persistierte Chat-Datei %s fehlt: %v", f, err)
		}
	}
}

func TestExecuteMisplacedIsolatedFlagReturnsError(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()

	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		[]string{"--version", "--isolated"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		hooks,
		cmds,
		plugins,
	)
	if code == 0 {
		t.Fatalf("nachgestelltes --isolated lieferte Exit-Code 0, erwartet != 0")
	}
	if !strings.Contains(stderr.String(), "--isolated") {
		t.Fatalf("stderr = %q, erwartet Hinweis auf --isolated", stderr.String())
	}
}

func TestExecuteSIGINTPersistedChatPrintsFarewell(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)

	pr, pw := io.Pipe()
	defer pw.Close()

	sigCh := make(chan os.Signal, 1)
	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()

	started := make(chan struct{})
	hooks.After("kernel.start", 1, func(_ *core.Call) error {
		close(started)
		return nil
	})

	done := make(chan int, 1)
	var stdout, stderr bytes.Buffer
	go func() {
		done <- executeWithRegistries(
			context.Background(),
			[]string{"--isolated"},
			pr,
			&stdout,
			&stderr,
			sigCh,
			hooks,
			cmds,
			plugins,
		)
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("Kernel-Start hat nicht rechtzeitig ausgelöst")
	}

	sigCh <- syscall.SIGINT

	select {
	case code := <-done:
		if code != 130 {
			t.Fatalf("Exit-Code = %d, erwartet 130", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("execute hat auf SIGINT nicht rechtzeitig reagiert")
	}
	if !strings.Contains(stdout.String(), "resume ") {
		t.Fatalf("Bei SIGINT für persistierten Chat fehlt Farewell Resume-Befehl: %q", stdout.String())
	}
}

func TestExecuteStreamLostRetryNoticeAndStateReset(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")

	var reqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if reqCount.Add(1) == 1 {
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"abgebrochener-teil\"}}]}\n\n")
			return
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"saubere-antwort\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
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

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()

	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		nil,
		strings.NewReader("Hallo\n"),
		&stdout,
		&stderr,
		nil,
		hooks,
		cmds,
		plugins,
	)
	if code != 0 {
		t.Fatalf("Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "Verbindung unterbrochen, neuer Versuch (1/3)") {
		t.Fatalf("stdout fehlt Retry-Hinweis: %q", out)
	}
	if !strings.Contains(out, "saubere-antwort") {
		t.Fatalf("stdout fehlt finale Antwort nach Retry: %q", out)
	}
}

func TestResetStreamedOnRetryTTYAndPipe(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("COLUMNS", "20")

	if got := core.CountWrappedLines("kurz", 20); got != 0 {
		t.Fatalf("core.CountWrappedLines(einzeilig) = %d, erwartet 0", got)
	}
	if got := core.CountWrappedLines("zeile1\nzeile2", 20); got != 1 {
		t.Fatalf("core.CountWrappedLines(zweizeilig) = %d, erwartet 1", got)
	}
	if got := core.CountWrappedLines(strings.Repeat("a", 25), 20); got != 1 {
		t.Fatalf("core.CountWrappedLines(Soft-Wrap) = %d, erwartet 1", got)
	}

	var ttyOut, ttyErr bytes.Buffer
	ttyUI := core.NewUI(strings.NewReader(""), &ttyOut, &ttyErr, func() bool { return true })
	resetStreamedOnRetry(ttyUI, "abgebrochen", true, false)
	if got := ttyOut.String(); got != "\r\x1b[J" {
		t.Fatalf("TTY-Reset einzeilig = %q, erwartet %q", got, "\r\x1b[J")
	}

	ttyOut.Reset()
	resetStreamedOnRetry(ttyUI, "teil1\nteil2", true, false)
	if got := ttyOut.String(); got != "\x1b[1A\r\x1b[J" {
		t.Fatalf("TTY-Reset mehrzeilig = %q, erwartet %q", got, "\x1b[1A\r\x1b[J")
	}

	var pipeOut, pipeErr bytes.Buffer
	pipeUI := core.NewUI(strings.NewReader(""), &pipeOut, &pipeErr, func() bool { return false })
	resetStreamedOnRetry(pipeUI, "abgebrochen", true, false)
	if got := pipeOut.String(); got != "\n" {
		t.Fatalf("Pipe-Reset = %q, erwartet %q", got, "\n")
	}
}

func TestStreamedCursorUpLinesSanitizesANSIAndMeasuresDisplayWidth(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("COLUMNS", "5")

	// ANSI-CSI/OSC/C1/CR dürfen nicht als sichtbare Spalten gezählt werden (keine falschen Soft-Wraps).
	ansiSample := "\x1b[31mrot\x1b[0m\x1b]52;c;YWJj\x07\x1b]8;;https://example.org\x1b\\ab\x1b]8;;\x1b\\\u009b32m\r"
	if got := core.CountWrappedLines(ansiSample, 5); got != 0 {
		t.Fatalf("core.CountWrappedLines(ANSI+OSC, 5) = %d, erwartet 0", got)
	}
	if got := core.CountWrappedLines("\x1b[31m123456\x1b[0m", 5); got != 1 {
		t.Fatalf("core.CountWrappedLines(ANSI Soft-Wrap, 5) = %d, erwartet 1", got)
	}

	// Breite CJK-Zeichen und Emoji belegen 2 Spalten; bei Restbreite 1 erfolgt Umbruch vor dem Zeichen.
	// "ab" (2) + "🚀" (2) = 4 <= 5 (Zeile 0); "日" (2): 4+2 > 5 -> Umbruch auf Zeile 1 (col=2);
	// "本" (2): col=4; "語" (2): 4+2 > 5 -> Umbruch auf Zeile 2 (col=2).
	if got := core.CountWrappedLines("ab🚀日本語", 5); got != 2 {
		t.Fatalf("core.CountWrappedLines(ab🚀日本語, 5) = %d, erwartet 2", got)
	}

	// Kombinierende Zeichen haben Breite 0 und erzeugen keinen Überlauf.
	if got := core.CountWrappedLines(strings.Repeat("e\u0301", 5), 5); got != 0 {
		t.Fatalf("core.CountWrappedLines(5x e\\u0301, 5) = %d, erwartet 0", got)
	}

	var ttyOut, ttyErr bytes.Buffer
	ttyUI := core.NewUI(strings.NewReader(""), &ttyOut, &ttyErr, func() bool { return true })
	// Mit Sanitizing hat "\x1b[31mabcd\x1b[0m" Breite 4 -> 0 Zeilen hoch (kein Überschreiben oberer Zeilen).
	resetStreamedOnRetry(ttyUI, "\x1b[31mabcd\x1b[0m", true, false)
	if got := ttyOut.String(); got != "\r\x1b[J" {
		t.Fatalf("TTY-Reset mit ANSI = %q, erwartet %q", got, "\r\x1b[J")
	}

	// Breite Zeichen im TTY: "日本語" bei cols=5 -> "日本" (4) + Wrap + "語" (2) -> 1 Zeile hoch.
	ttyOut.Reset()
	resetStreamedOnRetry(ttyUI, "日本語", true, false)
	if got := ttyOut.String(); got != "\x1b[1A\r\x1b[J" {
		t.Fatalf("TTY-Reset mit CJK = %q, erwartet %q", got, "\x1b[1A\r\x1b[J")
	}
}

func TestExecuteTrustInfoHeaderContextAndSkillsIntegration(t *testing.T) {
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(origWd)
	})

	base := t.TempDir()
	if realBase, err := filepath.EvalSymlinks(base); err == nil {
		base = realBase
	}
	userHome := filepath.Join(base, "user")
	s0Home := filepath.Join(base, "s0home")
	proj := filepath.Join(base, "proj")
	skillDir := filepath.Join(proj, ".s0lite", "skills", "hello")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, "AGENTS.md"), []byte("project rule\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	skillMD := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(skillMD, []byte("---\nname: hello\ndescription: greets user\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(proj); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", userHome)
	t.Setenv("S0LITE_HOME", s0Home)
	t.Setenv("NO_COLOR", "1")

	// 1. Vor trust: --info warnt auf Stderr, listet proj als Untrusted und lädt weder AGENTS.md noch Skill.
	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		[]string{"--info"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("--info vor trust Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "▲") || !strings.Contains(stderr.String(), proj) {
		t.Fatalf("Stderr-Trust-Warnung fehlt: %q", stderr.String())
	}
	infoBefore := stdout.String()
	if !strings.Contains(infoBefore, "Untrusted:") || !strings.Contains(infoBefore, proj) {
		t.Fatalf("/info vor trust fehlt Untrusted %q:\n%s", proj, infoBefore)
	}
	if strings.Contains(infoBefore, filepath.Join(proj, "AGENTS.md")) || strings.Contains(infoBefore, skillMD) {
		t.Fatalf("Unvertrautes Projekt durfte in /info nicht als Context/Skill geladen werden:\n%s", infoBefore)
	}

	// 2. CLI trust aktiviert Vertrauen für proj.
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"trust"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("trust Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	if v, err := core.Trust(proj); err != nil || v == nil || !*v {
		t.Fatalf("Trust(proj) nach CLI trust = (%v, %v), erwartet true", v, err)
	}

	// 3. In laufender Session erscheinen Header (mit Context & Skills) sowie /info ohne Untrusted-Warnung.
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		nil,
		strings.NewReader("/info\n/exit\n"),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("Session mit /info Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	sessOut := stdout.String()
	for _, want := range []string{
		"s0lite " + core.Version,
		"Skills: 0 built-in, 1 custom",
		filepath.Join(proj, "AGENTS.md"),
		skillMD,
		"trust (on)",
		"info (on)",
	} {
		if !strings.Contains(sessOut, want) {
			t.Fatalf("Session-/info-Ausgabe fehlt %q:\n%s", want, sessOut)
		}
	}
	if strings.Contains(sessOut, "▲") {
		t.Fatalf("Nach Trust darf Header keine ▲-Warnung enthalten:\n%s", sessOut)
	}

	// 4. CLI trust off entzieht Vertrauen wieder.
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"trust", "off"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("trust off Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	if v, err := core.Trust(proj); err != nil || v == nil || *v {
		t.Fatalf("Trust(proj) nach trust off = (%v, %v), erwartet false", v, err)
	}
}

func TestExecuteCompactPluginContextCommandsAndLimitRejection(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")

	var llmCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		llmCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	globalRoot := filepath.Join(home, "config", ".s0lite")
	if err := os.MkdirAll(globalRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgJSON, err := json.Marshal(map[string]any{
		"provider": "mock",
		"model":    "mock-model",
		"context": map[string]any{
			"compact": 50,
			"limit":   100,
		},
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
	hugeInput := strings.Repeat("a", 800) + "\n/context\n/exit\n"
	code := executeWithRegistries(
		context.Background(),
		nil,
		strings.NewReader(hugeInput),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	if llmCalls.Load() != 0 {
		t.Fatalf("Bei c.Err != nil nach kernel.message Before-Hook durfte ag.Turn/LLM nicht laufen (calls=%d)", llmCalls.Load())
	}
	if !strings.Contains(stderr.String(), "Kontextlimit") {
		t.Fatalf("stderr fehlt Kontextlimit-Ablehnung: %q", stderr.String())
	}
	if !strings.Contains(stdout.String(), "compacts at 50 · limit 100") {
		t.Fatalf("stdout fehlt /context-Ausgabe: %q", stdout.String())
	}
}

func TestExecuteRegistersInputAndPastePluginsWithNonTTYFallback(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("HOME", filepath.Join(t.TempDir(), "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()

	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		nil,
		strings.NewReader("/info\n/exit\n"),
		&stdout,
		&stderr,
		nil,
		hooks,
		cmds,
		plugins,
	)
	if code != 0 {
		t.Fatalf("Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{"input (on)", "paste (on)", "markdown (on)", "progress (on)", "statusline (on)"} {
		if !strings.Contains(out, want) {
			t.Fatalf("/info fehlt Plugin %q:\n%s", want, out)
		}
	}
}

func TestExecutePipeTurnNoDoubleOutputAndNoMarks(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hallo Welt\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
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
		strings.NewReader("Sag Hallo\n"),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("Pipe-Turn Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	out := stdout.String()
	if strings.Count(out, "Hallo Welt") != 1 {
		t.Fatalf("Pipe-Turn Doppel- oder Fehlausgabe (%d mal): %q", strings.Count(out, "Hallo Welt"), out)
	}
	if strings.Contains(out, "\x1b_md") {
		t.Fatalf("Pipe-Turn darf keine APC-Marks ausgeben: %q", out)
	}
}

func TestExecuteDisabledProgressUsesFallbackWriterWithoutDoubleOutput(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")

	var reqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if reqCount.Add(1) == 1 {
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"abgebrochen\"}}]}\n\n")
			return
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Antwort ohne Progress\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	globalRoot := filepath.Join(home, "config", ".s0lite")
	if err := os.MkdirAll(globalRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgJSON, err := json.Marshal(map[string]any{
		"provider": "mock",
		"model":    "mock-model",
		"plugins": map[string]any{
			"progress": false,
		},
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
		strings.NewReader("Hallo\n"),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("Fallback-Turn Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "Verbindung unterbrochen, neuer Versuch (1/3)") {
		t.Fatalf("Fallback bei deaktiviertem progress fehlt Retry-Meldung: %q", out)
	}
	if strings.Count(out, "Antwort ohne Progress") != 1 {
		t.Fatalf("Fallback bei deaktiviertem progress muss Antwort genau 1x ausgeben: %q", out)
	}
}

func TestExecutePluginsLifecycleIntegration(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")

	globalPlug := filepath.Join(core.Personal("/"), "plugins", "acme", "integ")
	if err := os.MkdirAll(filepath.Join(globalPlug, "skills", "integ_skill"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalPlug, "plugin.json"), []byte(`{"name":"acme/integ","title":"Integration","version":"0.2.0","description":"Demo plugin"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalPlug, "skills", "integ_skill", "SKILL.md"), []byte("---\nname: integ-skill\ndescription: skill from integ plugin\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalPlug, "config.json"), []byte(`{"providers":{"integprov":{"title":"Integ Provider","url":"https://integ.example/v1"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Session-Start lädt Disk-Plugin inkl. Skill & Provider-Preset, /plugins list und /plugin off/on funktionieren.
	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		nil,
		strings.NewReader("/plugins list\n/provider\n/info\n/plugin off acme/integ\n/plugin on acme/integ\n/exit\n"),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("Session Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"plugins (on)",
		"github (on)",
		"acme/integ  on  0.2.0  Integration · Demo plugin",
		"integprov",
		"integ-skill",
		"acme/integ: off",
		"acme/integ: on",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("Integration-Ausgabe fehlt %q:\n%s", want, out)
		}
	}

	// 2. Bundled-Plugin kann per CLI nicht gelöscht werden (Exit 1).
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"plugins", "remove", "github"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 1 {
		t.Fatalf("plugins remove github Exit-Code = %d, erwartet 1", code)
	}

	// 3. Globales Disk-Plugin lässt sich sauber entfernen.
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"plugins", "remove", "acme/integ"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("plugins remove acme/integ Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	if _, err := os.Stat(globalPlug); !os.IsNotExist(err) {
		t.Fatalf("Globales Plugin %s wurde nicht entfernt", globalPlug)
	}
}

func TestExecuteProviderPluginsToggleOnOffAndHooks(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-toggle")
	t.Setenv("GEMINI_API_KEY", "AIza-toggle")

	// 1. Alle 3 Provider-Plugins sind als Bundled registriert und liefern ihre Presets via core.config.load.
	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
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
	provOut := stdout.String()
	for _, want := range []string{"anthropic (Anthropic API)", "gemini (Google Gemini)", "codex (OpenAI Codex)"} {
		if !strings.Contains(provOut, want) {
			t.Fatalf("--provider fehlt Preset %q:\n%s", want, provOut)
		}
	}
	for _, wantBundled := range []string{"s0lite/anthropic", "s0lite/gemini", "s0lite/codex"} {
		found := false
		for _, pl := range plugins.Loaded() {
			if pl.Name == wantBundled && pl.Bundled {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("Bundled-Plugin %q nicht geladen", wantBundled)
		}
	}

	// 2. /plugins off deaktiviert Presets und alle Hooks (llm.api, llm.models, llm.auth, llm.fetch).
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		nil,
		strings.NewReader("/plugins off s0lite/anthropic\n/plugins off s0lite/gemini\n/plugins off s0lite/codex\n/exit\n"),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("/plugins off Session Exit-Code = %d, stderr=%q", code, stderr.String())
	}

	offHooks := core.NewHookRegistry()
	offCmds := core.NewCommandRegistry()
	offPlugins := core.NewPluginRegistry()
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--provider"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		offHooks,
		offCmds,
		offPlugins,
	)
	if code != 0 {
		t.Fatalf("--provider nach off Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	provOffOut := stdout.String()
	for _, unwanted := range []string{"anthropic (Anthropic API)", "gemini (Google Gemini)", "codex (OpenAI Codex)"} {
		if strings.Contains(provOffOut, unwanted) {
			t.Fatalf("Deaktiviertes Preset %q darf nicht mehr in --provider erscheinen:\n%s", unwanted, provOffOut)
		}
	}

	// Auch API-Dispatch, Models und Auth sind deaktiviert.
	var sawXAPIKey, sawGoogKey, sawModelsLimitQuery atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "" {
			sawXAPIKey.Store(true)
		}
		if r.Header.Get("x-goog-api-key") != "" {
			sawGoogKey.Store(true)
		}
		if r.URL.RawQuery == "limit=1000" {
			sawModelsLimitQuery.Store(true)
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"fallback"}]}`)
	}))
	defer srv.Close()

	offClient := llm.NewClient(nil, offHooks, srv.Client())
	for _, apiName := range []string{"anthropic", "gemini", "codex"} {
		if _, err := offClient.Complete(context.Background(), llm.Request{
			Provider: llm.Provider{Name: "p-" + apiName, URL: srv.URL, Key: "", HasKey: true, API: apiName},
			Model:    "m",
			Messages: []llm.Message{{Role: "user", Content: "hi"}},
		}); err == nil || !strings.Contains(err.Error(), "unbekannte Provider-API") {
			t.Fatalf("Deaktivierte API %q hätte fehlschlagen müssen, bekam %v", apiName, err)
		}
	}
	_, _ = offClient.Models(context.Background(), llm.Provider{Name: "ant", URL: srv.URL, Key: "$ANTHROPIC_API_KEY", API: "anthropic"})
	_, _ = offClient.Models(context.Background(), llm.Provider{Name: "gem", URL: srv.URL, Key: "$GEMINI_API_KEY", API: "gemini"})
	if sawXAPIKey.Load() || sawGoogKey.Load() || sawModelsLimitQuery.Load() {
		t.Fatalf("Deaktivierte Auth-/Models-Hooks dürfen nicht greifen: x-api-key=%v goog=%v query=%v", sawXAPIKey.Load(), sawGoogKey.Load(), sawModelsLimitQuery.Load())
	}

	// 3. /plugins on aktiviert Presets, API-Dispatch und Hooks wieder.
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		nil,
		strings.NewReader("/plugins on s0lite/anthropic\n/plugins on s0lite/gemini\n/plugins on s0lite/codex\n/exit\n"),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("/plugins on Session Exit-Code = %d, stderr=%q", code, stderr.String())
	}

	onHooks := core.NewHookRegistry()
	onCmds := core.NewCommandRegistry()
	onPlugins := core.NewPluginRegistry()
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--provider"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		onHooks,
		onCmds,
		onPlugins,
	)
	if code != 0 {
		t.Fatalf("--provider nach on Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	provOnOut := stdout.String()
	for _, want := range []string{"anthropic (Anthropic API)", "gemini (Google Gemini)", "codex (OpenAI Codex)"} {
		if !strings.Contains(provOnOut, want) {
			t.Fatalf("--provider nach /plugins on fehlt %q:\n%s", want, provOnOut)
		}
	}

	onClient := llm.NewClient(nil, onHooks, srv.Client())
	if _, err := onClient.Models(context.Background(), llm.Provider{Name: "ant", URL: srv.URL, Key: "$ANTHROPIC_API_KEY", API: "anthropic"}); err != nil {
		t.Fatalf("Anthropic Models nach /plugins on Fehler: %v", err)
	}
	if !sawXAPIKey.Load() || !sawModelsLimitQuery.Load() {
		t.Fatalf("Reaktivierte Anthropic-Hooks nicht ausgelöst: x-api-key=%v query=%v", sawXAPIKey.Load(), sawModelsLimitQuery.Load())
	}
}

func TestExecuteSteerAndSessionPluginsForwardingAndIsolatedMessage(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("S0LITE_SESSION", "")
	t.Setenv("S0LITE", "")
	t.Setenv("NO_COLOR", "1")
	t.Cleanup(func() {
		_ = os.RemoveAll(core.SessionSocketDir())
	})

	// 1. Plugins 'steer' und 'session' sind gebündelt registriert; --help dokumentiert --session=<id> und Befehle.
	helpHooks := core.NewHookRegistry()
	helpCmds := core.NewCommandRegistry()
	helpPlugins := core.NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		[]string{"--help"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		helpHooks,
		helpCmds,
		helpPlugins,
	)
	if code != 0 {
		t.Fatalf("--help Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	loaded := make(map[string]bool)
	for _, p := range helpPlugins.Loaded() {
		loaded[p.Name] = true
	}
	for _, wantPlugin := range []string{"steer", "session"} {
		if !loaded[wantPlugin] {
			t.Fatalf("Gebündeltes Plugin %q nicht geladen", wantPlugin)
		}
	}
	helpOut := stdout.String()
	for _, want := range []string{"--session=<id>", "message", "pause", "sessions", "stop"} {
		if !strings.Contains(helpOut, want) {
			t.Fatalf("--help fehlt %q:\n%s", want, helpOut)
		}
	}

	// Nachgestelltes --session=<id> bleibt fehlerhaft.
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--version", "--session=abc123"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code == 0 || !strings.Contains(stderr.String(), "--session=abc123") {
		t.Fatalf("nachgestelltes --session=abc123: code=%d stderr=%q", code, stderr.String())
	}

	// 2. Laufende Session im Hintergrund starten und Weiterleitung per --session=<id>,
	// S0LITE_SESSION sowie Deaktivierung via --session= testen.
	pr, pw := io.Pipe()
	defer pw.Close()

	sessHooks := core.NewHookRegistry()
	sessCmds := core.NewCommandRegistry()
	sessPlugins := core.NewPluginRegistry()

	readyCh := make(chan string, 1)
	sessHooks.After("kernel.start", 10, func(_ *core.Call) error {
		readyCh <- os.Getenv("S0LITE_SESSION")
		return nil
	})
	sessCmds.Register(core.Command{
		Name:        "ping-session",
		Description: "Test-Antwort aus laufender Session",
		Run: func(_ context.Context, args string) (int, error) {
			return 0, nil
		},
	})

	sessDone := make(chan int, 1)
	var sessOut, sessErr bytes.Buffer
	go func() {
		sessDone <- executeWithRegistries(
			context.Background(),
			nil,
			pr,
			&sessOut,
			&sessErr,
			nil,
			sessHooks,
			sessCmds,
			sessPlugins,
		)
	}()

	var activeSessionID string
	select {
	case activeSessionID = <-readyCh:
	case <-time.After(2 * time.Second):
		t.Fatal("Hintergrund-Session startete nicht rechtzeitig")
	}
	if activeSessionID == "" {
		t.Fatal("S0LITE_SESSION wurde beim Session-Start nicht gesetzt")
	}

	// Explizites --session=<id> leitet /sessions an laufende Session weiter.
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--session=" + activeSessionID, "sessions"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 || !strings.Contains(stdout.String(), activeSessionID) {
		t.Fatalf("--session=<id> sessions: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}

	// Weiterleitung über S0LITE_SESSION-Environment (ohne explizites --session=).
	t.Setenv("S0LITE_SESSION", activeSessionID)
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"version"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 || !strings.Contains(stdout.String(), core.Version) {
		t.Fatalf("S0LITE_SESSION Weiterleitung version: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}

	// --session= deaktiviert Weiterleitung trotz gesetztem S0LITE_SESSION (auch bei ungültiger S0LITE_SESSION).
	t.Setenv("S0LITE_SESSION", "nicht-existierend")
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--session=", "--version"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 || !strings.Contains(stdout.String(), core.Version) {
		t.Fatalf("--session= --version hätte lokal laufen müssen: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}

	// Laufende Session sauber beenden via --session=<id> exit.
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--session=" + activeSessionID, "exit"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("--session=<id> exit: code=%d err=%q", code, stderr.String())
	}
	select {
	case sCode := <-sessDone:
		if sCode != 0 {
			t.Fatalf("Beendete Session Exit-Code = %d, stderr=%q", sCode, sessErr.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Hintergrund-Session beendete nach remote /exit nicht rechtzeitig")
	}

	// 3. Standalone 's0lite --isolated message <text>' umgeht S0LITE_SESSION und wartet strikt auf Turn-Abschluss.
	var turnFinished atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		time.Sleep(40 * time.Millisecond)
		turnFinished.Store(true)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Standalone-Antwort\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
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

	// Auch bei gesetztem ungültigem S0LITE_SESSION darf --isolated nicht weiterleiten.
	t.Setenv("S0LITE_SESSION", "nicht-existierend")
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--isolated", "message", "Hallo standalone"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("--isolated message Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	if !turnFinished.Load() {
		t.Fatal("--isolated message kehrte vor Abschluss des Turns zurück")
	}
	if !strings.Contains(stdout.String(), "Standalone-Antwort") {
		t.Fatalf("--isolated message Ausgabe fehlt Antwort: %q", stdout.String())
	}
}

func TestExecuteACPAndPipeCheckAndIsolatedResumeNoOrphanDir(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("S0LITE_SESSION", "nicht-existierend")
	t.Setenv("NO_COLOR", "1")
	t.Cleanup(func() {
		_ = os.RemoveAll(core.SessionSocketDir())
	})

	// 0. s0lite/acp und s0lite/pipe sind als Bundled-Plugins geladen und in --help sichtbar.
	helpPlugins := core.NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		[]string{"--session=", "--help"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		helpPlugins,
	)
	if code != 0 {
		t.Fatalf("--session= --help Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	loadedPlugins := make(map[string]bool)
	for _, p := range helpPlugins.Loaded() {
		loadedPlugins[p.Name] = true
	}
	for _, wantPlugin := range []string{"s0lite/acp", "s0lite/pipe"} {
		if !loadedPlugins[wantPlugin] {
			t.Fatalf("Bundled-Plugin %q nicht geladen", wantPlugin)
		}
	}
	helpOut := stdout.String()
	for _, wantCmd := range []string{"acp", "pipe"} {
		if !strings.Contains(helpOut, wantCmd) {
			t.Fatalf("--help fehlt Befehl %q:\n%s", wantCmd, helpOut)
		}
	}

	// 1. --session= pipe --check gibt "s0lite pipe 1" aus und legt keinen Chat-Ordner an.
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--session=", "pipe", "--check"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("--session= pipe --check Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "s0lite pipe 1" {
		t.Fatalf("--session= pipe --check Ausgabe = %q, erwartet %q", stdout.String(), "s0lite pipe 1")
	}
	if entries, err := os.ReadDir(filepath.Join(home, "chats")); err == nil && len(entries) > 0 {
		t.Fatalf("pipe --check darf keinen Chat-Ordner anlegen: %v", entries)
	}

	// 2. --isolated resume <unbekannt> legt keinen verwaisten Chat-Ordner an.
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--isolated", "resume", "missing123", "version"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code == 0 {
		t.Fatal("--isolated resume missing123 hätte fehlschlagen müssen")
	}
	if entries, err := os.ReadDir(filepath.Join(home, "chats")); err == nil && len(entries) > 0 {
		t.Fatalf("fehlgeschlagenes --isolated resume darf keinen verwaisten Chat-Ordner anlegen: %v", entries)
	}

	// 3. Vorhandenen isolierten Chat erzeugen und mit --isolated resume <id> pipe wiederaufnehmen:
	// Es darf exakt 1 Chat-Ordner existieren (kein verwaister temporärer Chat-Ordner).
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--isolated", "pipe"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("--isolated pipe Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	entries, err := os.ReadDir(filepath.Join(home, "chats"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("erwartete exakt 1 Chat-Ordner nach --isolated pipe, bekam %v (err=%v)", entries, err)
	}
	chatID := entries[0].Name()

	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--isolated", "resume", chatID, "pipe"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("--isolated resume %s pipe Exit-Code = %d, stderr=%q", chatID, code, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"`+chatID+`"`) {
		t.Fatalf("--isolated resume pipe Ausgabe enthält nicht Chat-ID %q: %q", chatID, stdout.String())
	}
	entriesAfter, err := os.ReadDir(filepath.Join(home, "chats"))
	if err != nil || len(entriesAfter) != 1 || entriesAfter[0].Name() != chatID {
		t.Fatalf("--isolated resume legte verwaisten Chat-Ordner an: %v (err=%v)", entriesAfter, err)
	}
}

func TestExecuteUtilityPluginsToggleOnOff(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")

	utilityPlugins := []string{
		"s0lite/goal",
		"s0lite/transcript",
		"s0lite/image",
		"s0lite/heal",
		"s0lite/tips",
		"s0lite/update",
		"s0lite/voice",
	}

	var offScript strings.Builder
	for _, name := range utilityPlugins {
		offScript.WriteString("/plugins off ")
		offScript.WriteString(name)
		offScript.WriteByte('\n')
	}
	offScript.WriteString("/exit\n")

	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		nil,
		strings.NewReader(offScript.String()),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("/plugins off Session Exit-Code = %d, stderr=%q", code, stderr.String())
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
	loadedOff := make(map[string]bool)
	for _, p := range offPlugins.Loaded() {
		loadedOff[p.Name] = true
	}
	for _, name := range utilityPlugins {
		if loadedOff[name] {
			t.Fatalf("deaktiviertes Plugin %q wurde trotzdem geladen", name)
		}
	}
	for _, cmd := range []string{"goal", "transcript", "image", "tips", "update"} {
		if _, ok := offCmds.Find(cmd); ok {
			t.Fatalf("Befehl /%s dürfte bei deaktiviertem Plugin nicht registriert sein", cmd)
		}
	}

	var onScript strings.Builder
	for _, name := range utilityPlugins {
		onScript.WriteString("/plugins on ")
		onScript.WriteString(name)
		onScript.WriteByte('\n')
	}
	onScript.WriteString("/exit\n")

	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		nil,
		strings.NewReader(onScript.String()),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("/plugins on Session Exit-Code = %d, stderr=%q", code, stderr.String())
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
	loadedOn := make(map[string]bool)
	for _, p := range onPlugins.Loaded() {
		loadedOn[p.Name] = true
	}
	for _, name := range utilityPlugins {
		if !loadedOn[name] {
			t.Fatalf("wieder aktiviertes Plugin %q wurde nicht geladen", name)
		}
	}
	for _, cmd := range []string{"goal", "transcript", "image", "tips", "update"} {
		if _, ok := onCmds.Find(cmd); !ok {
			t.Fatalf("Befehl /%s fehlt nach /plugins on", cmd)
		}
	}
}

func TestExecuteBranchAndUsagePluginsStatuslineIntegration(t *testing.T) {
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(origWd)
	})

	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Setenv("NO_COLOR", "1")

	repoDir := filepath.Join(base, "user", "demo-repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(repoDir); err != nil {
		t.Fatal(err)
	}

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()

	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		nil,
		strings.NewReader("/statusline\n/exit\n"),
		&stdout,
		&stderr,
		nil,
		hooks,
		cmds,
		plugins,
	)
	if code != 0 {
		t.Fatalf("Exit-Code = %d, stderr=%q", code, stderr.String())
	}

	loaded := make(map[string]bool)
	for _, p := range plugins.Loaded() {
		loaded[p.Name] = true
	}
	if !loaded["branch"] || !loaded["usage"] {
		t.Fatalf("Erwartete Plugins branch und usage nicht geladen: %v", plugins.Loaded())
	}

	out := stdout.String()
	wantLine := "Statusline aktiv: cwd branch model context input output token_cache cost limits wait terminals review title goal"
	if !strings.Contains(out, wantLine) {
		t.Fatalf("Statusline-Ausgabe fehlt erwartete Reihenfolge %q:\n%s", wantLine, out)
	}

	var above []string
	if _, err := hooks.Invoke("ui.bottom_lines", nil, nil, &above); err != nil {
		t.Fatalf("input.above Fehler: %v", err)
	}
	rendered := strings.Join(above, " ")
	for _, want := range []string{"~/demo-repo", "⌥ main", "↓ 0", "↑ 0", "⟲ 0", "¤ 0,00 $", "rev:assist"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("gerenderte Statuszeile fehlt %q:\n%s", want, rendered)
		}
	}
}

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
		origHooks := core.Hooks
		origCmds := core.Commands
		origPlugins := core.Plugins
		origTools := tools.DefaultRegistry
		core.Hooks = core.NewHookRegistry()
		core.Commands = core.NewCommandRegistry()
		core.Plugins = core.NewPluginRegistry()
		tools.DefaultRegistry = tools.NewRegistry(core.Hooks)
		llm.Presets.RegisterHooks(core.Hooks)
		defer func() {
			core.Hooks = origHooks
			core.Commands = origCmds
			core.Plugins = origPlugins
			tools.DefaultRegistry = origTools
			core.SetDefaultConfig(nil)
		}()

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
	inp := extensions.NewInputExtension(nil, hookReg, core.NewCommandRegistry(), nil, nil, hookUI)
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
	if isPluginLoaded(plugins, "input") {
		t.Fatal("input-Plugin hätte deaktiviert bleiben müssen")
	}
	if capturedUI == nil {
		t.Fatal("input.asking wurde bei --provider nicht mit *core.UI aufgerufen")
	}

	// Selbst bei simuliertem TTY dürfen weder core.Asking noch core.RunDialog oder extensions.RunDialog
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

func executeWithRegistries(
	ctx context.Context,
	argv []string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	sigCh <-chan os.Signal,
	hooks *core.HookRegistry,
	cmds *core.CommandRegistry,
	plugins *core.PluginRegistry,
) int {
	return executeWithSignalStop(ctx, argv, stdin, stdout, stderr, sigCh, nil, hooks, cmds, plugins)
}

func TestParseLaunchArgsMaxSteps(t *testing.T) {
	t.Run("valid values and combinations", func(t *testing.T) {
		cases := []struct {
			name     string
			argv     []string
			wantSet  bool
			wantVal  int
			wantIso  bool
			wantRest []string
		}{
			{
				name:     "positive",
				argv:     []string{"--max-steps=500", "help"},
				wantSet:  true,
				wantVal:  500,
				wantRest: []string{"help"},
			},
			{
				name:     "single dash zero unlimited",
				argv:     []string{"-max-steps=0"},
				wantSet:  true,
				wantVal:  0,
				wantRest: []string{},
			},
			{
				name:     "negative unlimited with isolated",
				argv:     []string{"--isolated", "--max-steps=-1", "message", "hi"},
				wantSet:  true,
				wantVal:  -1,
				wantIso:  true,
				wantRest: []string{"message", "hi"},
			},
			{
				name:     "combined with empty session disable",
				argv:     []string{"--session=", "--max-steps=25", "version"},
				wantSet:  true,
				wantVal:  25,
				wantRest: []string{"version"},
			},
			{
				name:     "after double dash treated as command arg",
				argv:     []string{"message", "--", "--max-steps=10"},
				wantSet:  false,
				wantVal:  0,
				wantRest: []string{"message", "--", "--max-steps=10"},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				opts, err := parseLaunchArgs(tc.argv)
				if err != nil {
					t.Fatalf("parseLaunchArgs(%v) Fehler: %v", tc.argv, err)
				}
				if opts.maxStepsSet != tc.wantSet || opts.maxSteps != tc.wantVal || opts.isolated != tc.wantIso {
					t.Fatalf("opts = %+v, erwartet set=%v val=%d iso=%v", opts, tc.wantSet, tc.wantVal, tc.wantIso)
				}
				if !slices.Equal(opts.rest, tc.wantRest) {
					t.Fatalf("rest = %v, erwartet %v", opts.rest, tc.wantRest)
				}
			})
		}
	})

	t.Run("invalid invocations", func(t *testing.T) {
		cases := []struct {
			name    string
			argv    []string
			wantErr string
		}{
			{name: "bare --max-steps", argv: []string{"--max-steps", "10"}, wantErr: "--max-steps=<n>"},
			{name: "bare -max-steps", argv: []string{"-max-steps"}, wantErr: "--max-steps=<n>"},
			{name: "empty value", argv: []string{"--max-steps="}, wantErr: "ganze Zahl"},
			{name: "non-integer", argv: []string{"--max-steps=abc"}, wantErr: "ganze Zahl"},
			{name: "float", argv: []string{"--max-steps=2.5"}, wantErr: "ganze Zahl"},
			{name: "trailing after command", argv: []string{"message", "hi", "--max-steps=10"}, wantErr: "muss vor Befehlen angegeben werden"},
			{name: "combined with non-empty session", argv: []string{"--max-steps=10", "--session=abc", "message", "hi"}, wantErr: "nicht kombiniert werden"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := parseLaunchArgs(tc.argv)
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("parseLaunchArgs(%v) Fehler = %v, erwartet Teilstring %q", tc.argv, err, tc.wantErr)
				}
			})
		}
	})
}

func TestExecuteCLIMaxStepsPrecedenceAndEnforcement(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")
	t.Setenv("S0LITE_SESSION", "")

	var reqCount atomic.Int32
	var stopAfter atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		n := reqCount.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if limit := stopAfter.Load(); limit > 0 && n > limit {
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		_, _ = fmt.Fprintf(
			w,
			"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_%d\",\"type\":\"function\",\"function\":{\"name\":\"terminal\",\"arguments\":\"{\\\"command\\\":\\\"printf ok\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n",
			n,
		)
	}))
	defer srv.Close()

	globalRoot := filepath.Join(home, "config", ".s0lite")
	if err := os.MkdirAll(globalRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgJSON, err := json.Marshal(map[string]any{
		"provider": "mock",
		"model":    "mock-model",
		"agent": map[string]any{
			"maxSteps": 10,
		},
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

	t.Run("--max-steps=2 overrides env and config", func(t *testing.T) {
		t.Setenv("S0LITE_MAX_STEPS", "10")
		reqCount.Store(0)
		stopAfter.Store(0)

		var stdout, stderr bytes.Buffer
		hooks := core.NewHookRegistry()
		cmds := core.NewCommandRegistry()
		plugins := core.NewPluginRegistry()

		code := executeWithRegistries(
			context.Background(),
			[]string{"--max-steps=2"},
			strings.NewReader("loop bitte\n"),
			&stdout,
			&stderr,
			nil,
			hooks,
			cmds,
			plugins,
		)
		if code != 0 {
			t.Fatalf("Pipe-Session Exit-Code = %d, erwartet 0 (Fehler wird pro Turn gemeldet), stderr=%q", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "Maximale Agent-Schrittzahl erreicht (2)") {
			t.Fatalf("erwartet Schrittzahl-Fehler (2) auf stderr, bekam %q", stderr.String())
		}
		if reqCount.Load() != 2 {
			t.Fatalf("erwartet 2 LLM-Requests, bekam %d", reqCount.Load())
		}
	})

	t.Run("--max-steps=0 overrides env=1 to unlimited", func(t *testing.T) {
		t.Setenv("S0LITE_MAX_STEPS", "1")
		reqCount.Store(0)
		stopAfter.Store(2)

		var stdout, stderr bytes.Buffer
		hooks := core.NewHookRegistry()
		cmds := core.NewCommandRegistry()
		plugins := core.NewPluginRegistry()

		code := executeWithRegistries(
			context.Background(),
			[]string{"--max-steps=0"},
			strings.NewReader("unbegrenzt bitte\n"),
			&stdout,
			&stderr,
			nil,
			hooks,
			cmds,
			plugins,
		)
		if code != 0 {
			t.Fatalf("erwartet Exit-Code 0 bei --max-steps=0, bekam %d stderr=%q", code, stderr.String())
		}
		if reqCount.Load() != 3 {
			t.Fatalf("erwartet 3 LLM-Requests, bekam %d", reqCount.Load())
		}
		if !strings.Contains(stdout.String(), "done") {
			t.Fatalf("erwartet finale Antwort 'done' auf stdout, bekam %q", stdout.String())
		}
	})
}
