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

	"path/filepath"

	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"

	"github.com/Sternrassler/s0lite/internal/llm"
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
		InitWith: func(reg *core.PluginRegistrar) {
			pluginInited = true
			reg.Before("kernel.run", 1, func(_ *core.Call) error {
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
	defer func() { _ = pw.Close() }()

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
	defer func() { _ = pw.Close() }()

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
	hooks := core.NewHookRegistry()
	hooks.After(core.HookCoreConfigLoad, 0, func(c *core.Call) error {
		return llm.MergePresetOnConfigLoad(c, nil, llm.Provider{
			Name:  presetName,
			Title: "Isolated Preset",
			URL:   "https://isolated.example/v1",
		})
	})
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
	defer func() { _ = pw.Close() }()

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
