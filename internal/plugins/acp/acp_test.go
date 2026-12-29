package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/extensions/session"
	"github.com/Sternrassler/s0lite/internal/extensions/tui"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/terminal"
	"github.com/Sternrassler/s0lite/internal/tools"
)

func TestMain(m *testing.M) {
	if os.Getenv("S0LITE_ACP_TEST_HELPER") == "1" {
		os.Exit(runACPTestWorkerCLI(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

func isTestResumeWithID(argv []string) bool {
	if len(argv) < 2 {
		return false
	}
	head := strings.ToLower(strings.TrimLeft(strings.TrimSpace(argv[0]), "-/"))
	return head == "resume" && strings.TrimSpace(argv[1]) != ""
}

func runACPTestWorkerCLI(argv []string, stdin io.Reader, stdout, stderr io.Writer) int {
	startS0Sess, startS0SessSet := os.LookupEnv("S0LITE_SESSION")

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	ui := core.NewUI(stdin, stdout, stderr, nil)
	ui.Hooks = hooks

	isolated := false
	i := 0
	for i < len(argv) && argv[i] == "--isolated" {
		isolated = true
		i++
	}
	rest := argv[i:]

	store := chat.NewStore(nil, hooks, cmds, ui)
	var initialCfg *core.Config
	if isolated && !isTestResumeWithID(rest) {
		if err := store.SetIsolated(true); err != nil {
			ui.Fail(err)
			return 1
		}
		var cfgErr error
		initialCfg, cfgErr = core.NewConfigWithHooks("", store.Dir(), hooks)
		if cfgErr != nil {
			ui.Fail(cfgErr)
			return 1
		}
		store.Config = initialCfg
	}

	kernel := core.NewKernel(initialCfg, hooks, cmds, plugins, ui)
	client := llm.NewClient(initialCfg, hooks, nil)
	mgr := terminal.NewManager(hooks, ui)
	toolsReg := tools.NewRegistry(hooks)
	toolsReg.Register(tools.Tool{
		Name:        "terminal",
		Description: "shell",
		Run: func(ctx context.Context, args map[string]any) (tools.Result, error) {
			res := mgr.Call(ctx, args)
			return tools.Result{Text: res.Output, OK: res.OK}, nil
		},
	})

	ag := agent.NewAgent(store, client, toolsReg, hooks, cmds, initialCfg)
	reasonExt := extensions.NewReasoningExtension(initialCfg, hooks, ui)
	modelExt := extensions.NewModelExtension(initialCfg, hooks, client, ui)
	cwdExt := extensions.NewCwdExtension(initialCfg, hooks, kernel, store, ui)
	todayExt := extensions.NewTodayExtension(initialCfg, hooks)
	inpExt := tui.NewInputExtension(initialCfg, hooks, cmds, kernel, store, ui)
	progExt := tui.NewProgressExtension(initialCfg, hooks, store, client, inpExt, ui)
	sessExt := session.NewSessionExtension(initialCfg, hooks, cmds, kernel, store, inpExt, ui)
	sessExt.DisableForward = true
	steerExt := session.NewSteerExtension(initialCfg, hooks, cmds, kernel, store, ag, inpExt, sessExt, ui)
	acpExt := NewExtension(initialCfg, hooks, cmds, kernel, store, sessExt, ui)

	hooks.After("kernel.configure", -50, func(_ *core.Call) error {
		if kernel.Config != nil {
			client.Config = kernel.Config
			reasonExt.Config = kernel.Config
			modelExt.Config = kernel.Config
			store.Config = kernel.Config
			ag.Config = kernel.Config
			cwdExt.Config = kernel.Config
			todayExt.Config = kernel.Config
			inpExt.Config = kernel.Config
			progExt.Config = kernel.Config
			sessExt.Config = kernel.Config
			steerExt.Config = kernel.Config
			acpExt.Config = kernel.Config
			mgr.SetDir(kernel.Config.Cwd)
		}
		return nil
	})

	hooks.After("kernel.message", 0, func(c *core.Call) error {
		if c == nil || c.Err != nil || len(c.Args) == 0 {
			return nil
		}
		text, _ := c.Args[0].(string)
		if strings.TrimSpace(text) == "" {
			return nil
		}
		if os.Getenv("S0LITE_ACP_TEST_FD1_NOISE") == "1" {
			_, _ = fmt.Fprintln(os.Stdout, "worker-fd1-noise")
		}
		return ag.Turn(c.Context, text)
	})

	if probePath := os.Getenv("S0LITE_ACP_TEST_ENV_OUT"); probePath != "" {
		// Vor acpExt.onSessionReceive (Priorität 0) atomar schreiben, damit die Datei
		// garantiert existiert, bevor session/new auf dem Socket beantwortet wird.
		hooks.Before(core.HookSessionReceive, -10, func(_ *core.Call) error {
			wd, _ := os.Getwd()
			raw, err := json.Marshal(map[string]any{
				"cwd":                     wd,
				"session":                 store.ID(),
				"startS0liteSessionEnv":   startS0Sess,
				"startS0liteSessionIsSet": startS0SessSet,
				"s0liteSessionEnv":        os.Getenv("S0LITE_SESSION"),
				"fromStartedEnv":          os.Getenv("ACP_STARTED_MARKER"),
				"fromDotEnv":              os.Getenv("ACP_DOTENV_LEAK"),
			})
			if err == nil {
				_ = core.AtomicWriteFileFixedMode(probePath, raw, 0o600)
			}
			return nil
		})
	}

	plugins.RegisterBundled(terminal.Plugin(mgr, ui))
	plugins.RegisterBundled(reasonExt.Plugin())
	plugins.RegisterBundled(modelExt.Plugin())
	plugins.RegisterBundled(store.Plugin())
	plugins.RegisterBundled(ag.Plugin())
	plugins.RegisterBundled(cwdExt.Plugin())
	plugins.RegisterBundled(todayExt.Plugin())
	plugins.RegisterBundled(inpExt.Plugin())
	plugins.RegisterBundled(progExt.Plugin())
	plugins.RegisterBundled(sessExt.Plugin())
	plugins.RegisterBundled(steerExt.Plugin())
	plugins.RegisterBundled(acpExt.Plugin())

	defer func() {
		steerExt.Stop()
		store.End()
		sessExt.Close()
		mgr.CloseAll()
	}()

	code, err := kernel.Run(context.Background(), rest)
	if err != nil {
		ui.Fail(err)
		if code == 0 {
			return 1
		}
		return code
	}
	if code == 0 {
		store.End()
		store.Farewell()
	}
	return code
}

func TestACPTTYRejectionAndFD1Isolation(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()

	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return true })
	ui.IsStdinTTY = func() bool { return false }
	ui.Hooks = hooks

	ext := NewExtension(nil, hooks, cmds, nil, nil, nil, ui)
	plugins.RegisterBundled(ext.Plugin())
	kernel := core.NewKernel(nil, hooks, cmds, plugins, ui)

	// Stdout-TTY wird abgelehnt.
	code, err := kernel.Run(context.Background(), []string{"acp"})
	if err == nil || code == 0 {
		t.Fatalf("acp mit Stdout-TTY hätte fehlschlagen müssen: (%d, %v)", code, err)
	}

	// Stdin-TTY wird abgelehnt.
	ui.IsTTY = func() bool { return false }
	ui.IsStdinTTY = func() bool { return true }
	code, err = kernel.Run(context.Background(), []string{"acp"})
	if err == nil || code == 0 {
		t.Fatalf("acp mit Stdin-TTY hätte fehlschlagen müssen: (%d, %v)", code, err)
	}

	// FD-1-auf-stderr-Umleitung bei echtem Pipe-UI verifizieren.
	origOut := os.Stdout
	origErr := os.Stderr
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = outW
	os.Stderr = errW
	t.Cleanup(func() {
		os.Stdout = origOut
		os.Stderr = origErr
		_ = outR.Close()
		_ = errR.Close()
	})

	isoUI := core.NewUI(strings.NewReader(""), os.Stdout, os.Stderr, func() bool { return false })
	protoOut, restoreFD := core.IsolateProtocolStdout(isoUI)
	isoUI.Write("ui-stdout-to-stderr\n", core.WriteOptions{})
	_, _ = fmt.Fprintln(os.Stdout, "fd1-to-stderr")
	_, _ = io.WriteString(protoOut, "{\"jsonrpc\":\"2.0\"}\n")
	restoreFD()
	_ = outW.Close()
	_ = errW.Close()

	gotOut, _ := io.ReadAll(outR)
	gotErr, _ := io.ReadAll(errR)
	if string(gotOut) != "{\"jsonrpc\":\"2.0\"}\n" {
		t.Fatalf("protoOut = %q, erwartet reine JSON-RPC-Zeile", string(gotOut))
	}
	if !strings.Contains(string(gotErr), "ui-stdout-to-stderr") || !strings.Contains(string(gotErr), "fd1-to-stderr") {
		t.Fatalf("stderr fehlten umgeleitete Ausgaben: %q", string(gotErr))
	}
}

func TestACPWorkerAnswerFallbackPromptConcurrencyAndHooks(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")
	t.Cleanup(func() {
		_ = os.RemoveAll(core.SessionSocketDir())
	})

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	inR, inW := io.Pipe()
	defer func() { _ = inW.Close() }()
	outR, outW := io.Pipe()
	var stderr bytes.Buffer
	ui := core.NewUI(inR, outW, &stderr, func() bool { return false })
	ui.IsStdinTTY = func() bool { return false }
	ui.Hooks = hooks

	store := chat.NewStore(nil, hooks, cmds, ui)
	if err := store.SetIsolated(true); err != nil {
		t.Fatal(err)
	}
	cfg, err := core.NewConfigWithHooks(base, store.Dir(), hooks)
	if err != nil {
		t.Fatal(err)
	}
	store.Config = cfg

	kernel := core.NewKernel(cfg, hooks, cmds, plugins, ui)
	client := llm.NewClient(cfg, hooks, nil)
	toolsReg := tools.NewRegistry(hooks)
	ag := agent.NewAgent(store, client, toolsReg, hooks, cmds, cfg)
	inpExt := tui.NewInputExtension(cfg, hooks, cmds, kernel, store, ui)
	progExt := tui.NewProgressExtension(cfg, hooks, store, client, inpExt, ui)
	sessExt := session.NewSessionExtension(cfg, hooks, cmds, kernel, store, inpExt, ui)
	sessExt.DisableForward = true
	ext := NewExtension(cfg, hooks, cmds, kernel, store, sessExt, ui)

	plugins.RegisterBundled(store.Plugin())
	plugins.RegisterBundled(ag.Plugin())
	plugins.RegisterBundled(inpExt.Plugin())
	plugins.RegisterBundled(progExt.Plugin())
	plugins.RegisterBundled(sessExt.Plugin())
	plugins.RegisterBundled(ext.Plugin())

	// Kontrollierter kernel.message-Hook zur Prüfung von Nebenläufigkeit und progress.begin-Skip.
	promptGate := make(chan struct{})
	promptEntered := make(chan struct{})
	hooks.After("kernel.message", 0, func(c *core.Call) error {
		close(promptEntered)
		<-promptGate
		return ag.Work("test", func() error {
			_, _ = hooks.InvokeContext(c.Context, "agent.stream", nil, "chunk-1")
			return nil
		})
	})

	var progressBeginResult atomic.Value
	hooks.After("progress.begin", 100, func(c *core.Call) error {
		progressBeginResult.Store(c.Result)
		return nil
	})

	workerDone := make(chan error, 1)
	go func() {
		defer func() { _ = outW.Close() }()
		_, runErr := kernel.Run(context.Background(), []string{"acp", "worker"})
		workerDone <- runErr
	}()

	reader := bufio.NewReader(outR)
	idLine, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("Worker Chat-ID lesen fehlgeschlagen: %v", err)
	}
	chatID := strings.TrimSpace(idLine)
	if chatID != store.ID() {
		t.Fatalf("Worker Chat-ID = %q, erwartet %q", chatID, store.ID())
	}

	sendSocket := func(rawMsg string) []map[string]any {
		sockPath, err := core.SessionSocketPath(chatID)
		if err != nil {
			t.Fatal(err)
		}
		conn, err := net.DialTimeout("unix", sockPath, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		_, _ = io.WriteString(conn, `{"type":"acp","message":`+rawMsg+`}`+"\n")
		var res []map[string]any
		sc := bufio.NewScanner(conn)
		for sc.Scan() {
			var obj map[string]any
			if err := json.Unmarshal(sc.Bytes(), &obj); err == nil {
				if _, isRPC := obj["jsonrpc"]; isRPC {
					res = append(res, obj)
				}
			}
		}
		return res
	}

	// 1. Offene Rückfrage wird über kernel.Answer(ctx, text, true) beantwortet.
	ansCh := make(chan string, 1)
	kernel.SetAnswerChannel(ansCh)
	ansRes := sendSocket(`{"jsonrpc":"2.0","id":1,"method":"session/prompt","params":{"sessionId":"` + chatID + `","prompt":[{"type":"text","text":"jawohl"}]}}`)
	kernel.SetAnswerChannel(nil)
	select {
	case got := <-ansCh:
		if got != "jawohl" {
			t.Fatalf("kernel.Answer lieferte %q, erwartet %q", got, "jawohl")
		}
	default:
		t.Fatal("kernel.Answer hat keine Antwort an answerCh geliefert")
	}
	if len(ansRes) != 1 || ansRes[0]["result"].(map[string]any)["stopReason"] != "end_turn" {
		t.Fatalf("unerwartete Answer-Antwort: %#v", ansRes)
	}

	// 3. Maximal ein Prompt gleichzeitig pro Session.
	firstDone := make(chan []map[string]any, 1)
	go func() {
		firstDone <- sendSocket(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"` + chatID + `","prompt":[{"type":"text","text":"eins"}]}}`)
	}()
	select {
	case <-promptEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("erster Prompt erreichte kernel.message nicht")
	}

	secondRes := sendSocket(`{"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{"sessionId":"` + chatID + `","prompt":[{"type":"text","text":"zwei"}]}}`)
	if len(secondRes) != 1 || secondRes[0]["error"] == nil {
		t.Fatalf("zweiter paralleler Prompt hätte abgelehnt werden müssen: %#v", secondRes)
	}

	close(promptGate)
	firstRes := <-firstDone
	if len(firstRes) < 2 {
		t.Fatalf("erster Prompt erwartete session/update + Antwort, bekam %#v", firstRes)
	}
	if v, ok := progressBeginResult.Load().(bool); !ok || v {
		t.Fatalf("progress.begin wurde im ACP-Worker nicht geskippt (result=%v)", progressBeginResult.Load())
	}

	// 4. chat.change wird im Worker abgelehnt (/clear, /new, /resume).
	for i, cmdText := range []string{"/clear", "/new", "/resume " + chatID} {
		chgRes := sendSocket(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"session/prompt","params":{"sessionId":%q,"prompt":[{"type":"text","text":%q}]}}`, 10+i, chatID, cmdText))
		if len(chgRes) != 1 || chgRes[0]["error"] == nil {
			t.Fatalf("%s hätte durch chat.change-Hook abgelehnt werden müssen: %#v", cmdText, chgRes)
		}
		if store.ID() != chatID {
			t.Fatalf("Store-ID wurde trotz abgelehntem %s verändert: %q != %q", cmdText, store.ID(), chatID)
		}
	}

	_ = inW.Close()
	if err := <-workerDone; err != nil {
		t.Fatalf("Worker-Ende fehlgeschlagen: %v, stderr=%s", err, stderr.String())
	}
}

func TestACPE2ERouterWorkerHandshakeToolsSetOptionCancelResumeAndEOF(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "s0home")
	userHome := filepath.Join(base, "user")
	workCwd := filepath.Join(base, "workspace")
	if err := os.MkdirAll(workCwd, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", userHome)
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")
	t.Setenv("S0LITE_ACP_TEST_HELPER", "1")
	t.Setenv("S0LITE_ACP_TEST_FD1_NOISE", "1")
	envProbePath := filepath.Join(base, "worker-env-probe.json")
	t.Setenv("S0LITE_ACP_TEST_ENV_OUT", envProbePath)
	t.Setenv("ACP_STARTED_MARKER", "from-started-env")
	t.Setenv("S0LITE_SESSION", "parent-session-should-be-stripped")
	t.Cleanup(func() {
		_ = os.RemoveAll(core.SessionSocketDir())
	})

	// Globale .env anlegen, die ACP_STARTED_MARKER NICHT überschreiben darf (StartedEnv-Vorrang)
	// und eine Variable für child .env prüfen.
	globalRoot := filepath.Join(home, "config", ".s0lite")
	if err := os.MkdirAll(globalRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var llmModels []string
	var llmCallCount int
	slowStarted := make(chan struct{})
	slowGate := make(chan struct{})
	eofPromptStarted := make(chan struct{})
	eofPromptGate := make(chan struct{})
	cancelObserved := make(chan struct{})
	var closeSlowOnce, closeEOFOnce, closeCancelOnce sync.Once
	closeSlow := func() {
		closeSlowOnce.Do(func() {
			close(slowGate)
		})
	}
	closeEOF := func() {
		closeEOFOnce.Do(func() {
			close(eofPromptGate)
		})
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var payload struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(raw, &payload)

		mu.Lock()
		llmCallCount++
		callNo := llmCallCount
		llmModels = append(llmModels, payload.Model)
		mu.Unlock()

		var lastUser string
		for _, m := range payload.Messages {
			if m.Role == "user" {
				if s, ok := m.Content.(string); ok {
					lastUser = s
				}
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		if strings.Contains(lastUser, "slow-cancel") {
			close(slowStarted)
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"warte...\"}}]}\n\n")
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			select {
			case <-r.Context().Done():
				closeCancelOnce.Do(func() {
					close(cancelObserved)
				})
			case <-slowGate:
			}
			return
		}

		if strings.Contains(lastUser, "eof-finish") {
			close(eofPromptStarted)
			select {
			case <-eofPromptGate:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"nach-eof-fertig\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			return
		}

		if callNo == 1 {
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Laufe Tools \"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c_ok\",\"type\":\"function\",\"function\":{\"name\":\"terminal\",\"arguments\":\"{\\\"command\\\":\\\"printf 'ok-tool'\\\"}\"}},{\"index\":1,\"id\":\"c_fail\",\"type\":\"function\",\"function\":{\"name\":\"terminal\",\"arguments\":\"{\\\"command\\\":\\\"echo boom && exit 1\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Alles erledigt.\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	defer closeSlow()
	defer closeEOF()

	cfgBytes, err := json.Marshal(map[string]any{
		"provider": "mock",
		"model":    "model-a",
		"providers": map[string]any{
			"mock": map[string]any{
				"url": srv.URL,
				"key": "",
				"models": map[string]any{
					"model-a": map[string]any{},
					"model-b": map[string]any{},
				},
			},
			"alt": map[string]any{
				"url": srv.URL,
				"key": "",
				"models": map[string]any{
					"model-c": map[string]any{},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalRoot, "config.json"), cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Nach Setenv frische Config mit aktualisiertem StartedEnv erzeugen.
	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	routerCfg, err := core.NewConfigWithHooks(base, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalRoot, ".env"), []byte("ACP_STARTED_MARKER=overridden-by-dotenv\nACP_DOTENV_LEAK=from-dotenv\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var stderr bytes.Buffer
	ui := core.NewUI(inR, outW, &stderr, func() bool { return false })
	ui.IsStdinTTY = func() bool { return false }
	ui.Hooks = hooks

	ext := NewExtension(routerCfg, hooks, cmds, nil, nil, nil, ui)
	ext.ExecutableFunc = os.Executable
	plugins.RegisterBundled(ext.Plugin())
	kernel := core.NewKernel(routerCfg, hooks, cmds, plugins, ui)

	routerDone := make(chan int, 1)
	var routerErr error
	go func() {
		defer func() { _ = outW.Close() }()
		var code int
		code, routerErr = kernel.Run(context.Background(), []string{"acp"})
		routerDone <- code
	}()

	// Hilfsreader für strikte JSON-RPC-2.0-Zeilen auf stdout.
	msgCh := make(chan map[string]any, 64)
	readErrCh := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var obj map[string]any
			if err := json.Unmarshal(sc.Bytes(), &obj); err != nil {
				readErrCh <- fmt.Errorf("nicht-JSON-RPC-Ausgabe auf stdout %q: %w", sc.Text(), err)
				return
			}
			if obj["jsonrpc"] != "2.0" {
				readErrCh <- fmt.Errorf("Ausgabe ohne jsonrpc 2.0 auf stdout: %#v", obj)
				return
			}
			msgCh <- obj
		}
		if err := sc.Err(); err != nil && !errors.Is(err, io.EOF) {
			readErrCh <- err
		}
		close(msgCh)
	}()

	readUntilID := func(wantID int) (resp map[string]any, updates []map[string]any) {
		timeout := time.After(5 * time.Second)
		for {
			select {
			case err := <-readErrCh:
				t.Fatal(err)
			case obj, ok := <-msgCh:
				if !ok {
					t.Fatalf("stdout geschlossen vor Antwort für id=%d (stderr=%s)", wantID, stderr.String())
				}
				if method, _ := obj["method"].(string); method == "session/update" {
					updates = append(updates, obj)
					continue
				}
				if idVal, ok := obj["id"].(float64); ok && int(idVal) == wantID {
					return obj, updates
				}
			case <-timeout:
				t.Fatalf("Timeout beim Warten auf Antwort id=%d (stderr=%s)", wantID, stderr.String())
			}
		}
	}

	writeRPC := func(obj any) {
		data, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, '\n')
		if _, err := inW.Write(data); err != nil {
			t.Fatal(err)
		}
	}

	// 1. initialize direkt vom Router.
	writeRPC(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": 1},
	})
	initResp, _ := readUntilID(1)
	initRes := initResp["result"].(map[string]any)
	if int(initRes["protocolVersion"].(float64)) != 1 {
		t.Fatalf("initialize protocolVersion = %#v, erwartet 1", initRes["protocolVersion"])
	}

	// 2. session/new spawnt Worker in workCwd mit StartedEnv ohne S0LITE_SESSION.
	writeRPC(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "session/new",
		"params":  map[string]any{"cwd": workCwd},
	})
	newResp, _ := readUntilID(2)
	if newResp["error"] != nil {
		t.Fatalf("session/new fehlgeschlagen: %#v", newResp["error"])
	}
	newRes := newResp["result"].(map[string]any)
	sessionID, _ := newRes["sessionId"].(string)
	if sessionID == "" {
		t.Fatalf("session/new lieferte keine sessionId: %#v", newRes)
	}

	// Im Worker erfasste Umgebung (cwd & StartedEnv ohne S0LITE_SESSION) prüfen.
	envRaw, err := os.ReadFile(envProbePath)
	if err != nil {
		t.Fatalf("Worker-Env-Probe nicht geschrieben: %v", err)
	}
	var envRes map[string]any
	if err := json.Unmarshal(envRaw, &envRes); err != nil {
		t.Fatalf("Worker-Env-Probe ungültig: %v", err)
	}
	if envRes["cwd"] != workCwd {
		t.Fatalf("Worker cwd = %q, erwartet %q", envRes["cwd"], workCwd)
	}
	if envRes["startS0liteSessionIsSet"] != false {
		t.Fatalf("S0LITE_SESSION hätte beim Worker-Start entfernt werden müssen: %#v", envRes)
	}
	if envRes["s0liteSessionEnv"] != sessionID {
		t.Fatalf("Worker S0LITE_SESSION nach Claim = %#v, erwartet eigene Session-ID %q", envRes["s0liteSessionEnv"], sessionID)
	}
	if envRes["fromStartedEnv"] != "from-started-env" {
		t.Fatalf("Worker hat StartedEnv nicht korrekt übernommen: %#v", envRes)
	}

	// 3. session/set_config_option für model als <provider>/<model-id>.
	writeRPC(map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "session/set_config_option",
		"params": map[string]any{
			"sessionId": sessionID,
			"configId":  "model",
			"value":     "alt/model-c",
		},
	})
	optResp, _ := readUntilID(4)
	if optResp["error"] != nil {
		t.Fatalf("set_config_option fehlgeschlagen: %#v", optResp["error"])
	}
	opts := optResp["result"].(map[string]any)["configOptions"].([]any)
	if opts[0].(map[string]any)["currentValue"] != "alt/model-c" {
		t.Fatalf("set_config_option currentValue = %#v, erwartet alt/model-c", opts[0])
	}

	// Ungültiges Modellformat / unbekannter Provider / unbekannte Option werden abgelehnt.
	for i, badParams := range []map[string]any{
		{"sessionId": sessionID, "configId": "model", "value": "ohne-slash"},
		{"sessionId": sessionID, "configId": "model", "value": "unknownprov/m1"},
		{"sessionId": sessionID, "configId": "unknown_opt", "value": "alt/model-c"},
	} {
		reqID := 40 + i
		writeRPC(map[string]any{
			"jsonrpc": "2.0",
			"id":      reqID,
			"method":  "session/set_config_option",
			"params":  badParams,
		})
		badResp, _ := readUntilID(reqID)
		if badResp["error"] == nil {
			t.Fatalf("set_config_option(%v) hätte Fehler liefern müssen: %#v", badParams, badResp)
		}
	}

	// 4. session/prompt mit Streaming-Chunk + erfolgreichem und fehlgeschlagenem Tool-Call.
	writeRPC(map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "session/prompt",
		"params": map[string]any{
			"sessionId": sessionID,
			"prompt":    []map[string]any{{"type": "text", "text": "Bitte zwei Tools ausführen"}},
		},
	})
	promptResp, updates := readUntilID(5)
	if promptResp["error"] != nil {
		t.Fatalf("session/prompt fehlgeschlagen: %#v", promptResp["error"])
	}
	if promptResp["result"].(map[string]any)["stopReason"] != "end_turn" {
		t.Fatalf("stopReason = %#v, erwartet end_turn", promptResp["result"])
	}

	var sawChunk, sawInProgress, sawCompleted, sawFailed bool
	for _, u := range updates {
		upd := u["params"].(map[string]any)["update"].(map[string]any)
		switch upd["sessionUpdate"] {
		case "agent_message_chunk":
			sawChunk = true
		case "tool_call":
			if upd["status"] == "in_progress" {
				sawInProgress = true
			}
		case "tool_call_update":
			if upd["status"] == "completed" {
				sawCompleted = true
			}
			if upd["status"] == "failed" {
				sawFailed = true
			}
		}
	}
	if !sawChunk || !sawInProgress || !sawCompleted || !sawFailed {
		t.Fatalf("fehlende session/update Events: chunk=%v in_progress=%v completed=%v failed=%v; updates=%#v",
			sawChunk, sawInProgress, sawCompleted, sawFailed, updates)
	}
	mu.Lock()
	usedModels := append([]string(nil), llmModels...)
	mu.Unlock()
	if len(usedModels) == 0 || usedModels[0] != "model-c" {
		t.Fatalf("gesetztes Modell model-c wurde nicht verwendet: %v", usedModels)
	}

	// 5. session/cancel bricht laufenden Prompt über kernel.CancelTurn() ab.
	writeRPC(map[string]any{
		"jsonrpc": "2.0",
		"id":      6,
		"method":  "session/prompt",
		"params": map[string]any{
			"sessionId": sessionID,
			"prompt":    []map[string]any{{"type": "text", "text": "slow-cancel"}},
		},
	})
	select {
	case <-slowStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("slow-cancel Anfrage erreichte Mock-LLM nicht")
	}
	writeRPC(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/cancel",
		"params":  map[string]any{"sessionId": sessionID},
	})
	cancelResp, _ := readUntilID(6)
	if cancelResp["error"] != nil {
		t.Fatalf("abgebrochener Prompt gab error statt cancelled zurück: %#v", cancelResp)
	}
	if cancelResp["result"].(map[string]any)["stopReason"] != "cancelled" {
		t.Fatalf("stopReason nach session/cancel = %#v, erwartet cancelled", cancelResp["result"])
	}
	select {
	case <-cancelObserved:
	case <-time.After(2 * time.Second):
		t.Fatal("Mock-LLM-HTTP-Request wurde durch session/cancel nicht abgebrochen")
	}

	// 6. Zweiten Worker starten und session/prompt + sofortigen Client-EOF testen,
	// sowie anschließend in neuem Router session/resume auf sessionID verifizieren.
	writeRPC(map[string]any{
		"jsonrpc": "2.0",
		"id":      7,
		"method":  "session/prompt",
		"params": map[string]any{
			"sessionId": sessionID,
			"prompt":    []map[string]any{{"type": "text", "text": "eof-finish"}},
		},
	})
	select {
	case <-eofPromptStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("eof-finish Anfrage erreichte Mock-LLM nicht")
	}

	// Client-EOF während laufendem Request senden!
	_ = inW.Close()
	// Erst kurz warten, dann laufenden LLM-Request freigeben: Router muss Request noch abschließen.
	time.Sleep(40 * time.Millisecond)
	closeEOF()

	eofResp, eofUpdates := readUntilID(7)
	if eofResp["result"].(map[string]any)["stopReason"] != "end_turn" {
		t.Fatalf("Prompt bei Client-EOF unerwartet: %#v", eofResp)
	}
	if len(eofUpdates) == 0 {
		t.Fatal("session/update für laufenden Prompt bei Client-EOF fehlte")
	}

	exitCode := <-routerDone
	if exitCode != 0 || routerErr != nil {
		t.Fatalf("Router nach Client-EOF = (%d, %v), stderr=%s", exitCode, routerErr, stderr.String())
	}
	if !strings.Contains(stderr.String(), "worker-fd1-noise") {
		t.Fatalf("Worker FD-1-Ausgabe fehlte auf Router-stderr: %q", stderr.String())
	}

	// Worker-Socket muss nach sauberem Beenden aller Worker entfernt sein.
	sockPath, _ := core.SessionSocketPath(sessionID)
	if _, err := os.Lstat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("Worker-Socket %q nach Router-EOF nicht aufgeräumt: %v", sockPath, err)
	}

	// 7. session/resume im neuen Router nimmt gespeicherte SessionID wieder auf.
	inR2, inW2 := io.Pipe()
	outR2, outW2 := io.Pipe()
	var stderr2 bytes.Buffer
	ui2 := core.NewUI(inR2, outW2, &stderr2, func() bool { return false })
	ui2.IsStdinTTY = func() bool { return false }
	hooks2 := core.NewHookRegistry()
	ui2.Hooks = hooks2
	ext2 := NewExtension(routerCfg, hooks2, core.NewCommandRegistry(), nil, nil, nil, ui2)
	ext2.ExecutableFunc = os.Executable
	plugins2 := core.NewPluginRegistry()
	plugins2.RegisterBundled(ext2.Plugin())
	kernel2 := core.NewKernel(routerCfg, hooks2, core.NewCommandRegistry(), plugins2, ui2)

	done2 := make(chan int, 1)
	go func() {
		defer func() { _ = outW2.Close() }()
		c, _ := kernel2.Run(context.Background(), []string{"acp"})
		done2 <- c
	}()

	resumePayload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "session/resume",
		"params": map[string]any{
			"sessionId": sessionID,
			"cwd":       workCwd,
		},
	})
	_, _ = inW2.Write(append(resumePayload, '\n'))
	_ = inW2.Close()

	resRaw, _ := io.ReadAll(outR2)
	<-done2
	var resumeResp map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(resRaw), &resumeResp); err != nil {
		t.Fatalf("session/resume Antwort ungültig %q: %v (stderr=%s)", string(resRaw), err, stderr2.String())
	}
	if resumeResp["error"] != nil {
		t.Fatalf("session/resume fehlgeschlagen: %#v", resumeResp["error"])
	}
	resObj := resumeResp["result"].(map[string]any)
	if resObj["sessionId"] != sessionID {
		t.Fatalf("session/resume sessionId = %#v, erwartet %q", resObj["sessionId"], sessionID)
	}
	resOpts := resObj["configOptions"].([]any)
	if resOpts[0].(map[string]any)["currentValue"] != "alt/model-c" {
		t.Fatalf("resumed session behielt Modellauswahl nicht: %#v", resOpts[0])
	}
}
