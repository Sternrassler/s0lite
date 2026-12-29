package pipe

import (
	"bufio"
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
	"strings"
	"sync"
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
	if os.Getenv("S0LITE_PIPE_TEST_SUBPROC") == "1" {
		os.Exit(runPipeSubprocessHelper())
	}
	os.Exit(m.Run())
}

func runPipeSubprocessHelper() int {
	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	ui := core.NewUI(os.Stdin, os.Stdout, os.Stderr, nil)
	ui.Hooks = hooks

	cfg, err := core.NewConfigWithHooks("", "", hooks)
	if err != nil {
		ui.Fail(err)
		return 1
	}
	store := chat.NewStore(cfg, hooks, cmds, ui)
	if err := store.SetIsolated(true); err != nil {
		ui.Fail(err)
		return 1
	}
	cfg.LocalDir = store.Dir()
	_ = cfg.Reload()
	store.Config = cfg

	kernel := core.NewKernel(cfg, hooks, cmds, plugins, ui)
	client := llm.NewClient(cfg, hooks, nil)
	toolsReg := tools.NewRegistry(hooks)
	ag := agent.NewAgent(store, client, toolsReg, hooks, cmds, cfg)
	modelExt := extensions.NewModelExtension(cfg, hooks, client, ui)
	pipeExt := NewExtension(cfg, hooks, cmds, kernel, store, nil, ui)
	plugins.RegisterBundled(modelExt.Plugin())
	plugins.RegisterBundled(store.Plugin())
	plugins.RegisterBundled(ag.Plugin())
	plugins.RegisterBundled(pipeExt.Plugin())

	hooks.After("kernel.message", 0, func(c *core.Call) error {
		if c == nil || c.Err != nil || len(c.Args) == 0 {
			return nil
		}
		text, _ := c.Args[0].(string)
		// Schreibe direkt auf FD 1 (os.Stdout), um FD-1-Umleitung nach stderr zu verifizieren.
		_, _ = fmt.Fprintln(os.Stdout, "fd1-noise-should-go-to-stderr")
		return ag.Turn(c.Context, text)
	})

	code, runErr := kernel.Run(context.Background(), []string{"pipe"})
	if runErr != nil {
		ui.Fail(runErr)
		if code == 0 {
			return 1
		}
		return code
	}
	store.End()
	store.Farewell()
	return code
}

type pipeHarness struct {
	home    string
	hooks   *core.HookRegistry
	cmds    *core.CommandRegistry
	plugins *core.PluginRegistry
	cfg     *core.Config
	store   *chat.Store
	kernel  *core.Kernel
	client  *llm.Client
	tools   *tools.Registry
	agent   *agent.Agent
	session *session.SessionExtension
	steer   *session.SteerExtension
	pipe    *Extension
	ui      *core.UI
}

func newPipeHarness(t *testing.T, stdin io.Reader, stdout, stderr io.Writer, mockURL string) *pipeHarness {
	t.Helper()
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")
	t.Setenv("S0LITE_SESSION", "")
	t.Cleanup(func() {
		_ = os.RemoveAll(core.SessionSocketDir())
	})

	if mockURL != "" {
		globalRoot := filepath.Join(home, "config", ".s0lite")
		if err := os.MkdirAll(globalRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		cfgBytes, err := json.Marshal(map[string]any{
			"provider": "mock",
			"model":    "mock-model",
			"providers": map[string]any{
				"mock": map[string]any{
					"url": mockURL,
					"key": "",
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(globalRoot, "config.json"), cfgBytes, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	ui := core.NewUI(stdin, stdout, stderr, func() bool { return false })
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

	ag := agent.NewAgent(store, client, toolsReg, hooks, cmds, cfg)
	paramsExt := extensions.NewParamsExtension(cfg, hooks, ui)
	reasonExt := extensions.NewReasoningExtension(cfg, hooks, ui)
	modelExt := extensions.NewModelExtension(cfg, hooks, client, ui)
	inpExt := tui.NewInputExtension(cfg, hooks, cmds, kernel, store, ui)
	progExt := tui.NewProgressExtension(cfg, hooks, store, client, inpExt, ui)
	sessExt := session.NewSessionExtension(cfg, hooks, cmds, kernel, store, inpExt, ui)
	sessExt.DisableForward = true
	steerExt := session.NewSteerExtension(cfg, hooks, cmds, kernel, store, ag, inpExt, sessExt, ui)
	pipeExt := NewExtension(cfg, hooks, cmds, kernel, store, sessExt, ui)

	hooks.After("kernel.message", 0, func(c *core.Call) error {
		if c == nil || c.Err != nil || len(c.Args) == 0 {
			return nil
		}
		text, _ := c.Args[0].(string)
		if strings.TrimSpace(text) == "" {
			return nil
		}
		return ag.Turn(c.Context, text)
	})

	plugins.RegisterBundled(terminal.Plugin(mgr, ui))
	plugins.RegisterBundled(paramsExt.Plugin())
	plugins.RegisterBundled(reasonExt.Plugin())
	plugins.RegisterBundled(modelExt.Plugin())
	plugins.RegisterBundled(store.Plugin())
	plugins.RegisterBundled(ag.Plugin())
	plugins.RegisterBundled(inpExt.Plugin())
	plugins.RegisterBundled(progExt.Plugin())
	plugins.RegisterBundled(sessExt.Plugin())
	plugins.RegisterBundled(steerExt.Plugin())
	plugins.RegisterBundled(pipeExt.Plugin())

	t.Cleanup(func() {
		steerExt.Stop()
		store.End()
		sessExt.Close()
		mgr.CloseAll()
	})

	return &pipeHarness{
		home:    home,
		hooks:   hooks,
		cmds:    cmds,
		plugins: plugins,
		cfg:     cfg,
		store:   store,
		kernel:  kernel,
		client:  client,
		tools:   toolsReg,
		agent:   ag,
		session: sessExt,
		steer:   steerExt,
		pipe:    pipeExt,
		ui:      ui,
	}
}

func parseJSONLines(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
			t.Fatalf("ungültige JSONL-Zeile %q: %v", trimmed, err)
		}
		out = append(out, obj)
	}
	return out
}

func TestPipeCheckAndTTYRejection(t *testing.T) {
	var stdout, stderr bytes.Buffer
	h := newPipeHarness(t, strings.NewReader(""), &stdout, &stderr, "")

	code, err := h.kernel.Run(context.Background(), []string{"pipe", "--check"})
	if err != nil || code != 0 {
		t.Fatalf("pipe --check = (%d, %v)", code, err)
	}
	if strings.TrimSpace(stdout.String()) != CheckBanner {
		t.Fatalf("pipe --check Ausgabe = %q, erwartet %q", stdout.String(), CheckBanner)
	}

	// TTY auf stdout wird abgelehnt.
	stdout.Reset()
	stderr.Reset()
	h.ui.IsTTY = func() bool { return true }
	code, err = h.kernel.Run(context.Background(), []string{"pipe"})
	if err == nil || code == 0 {
		t.Fatalf("pipe mit Stdout-TTY hätte fehlschlagen müssen: (%d, %v)", code, err)
	}

	// TTY auf stdin wird abgelehnt.
	h.ui.IsTTY = func() bool { return false }
	h.ui.IsStdinTTY = func() bool { return true }
	code, err = h.kernel.Run(context.Background(), []string{"pipe"})
	if err == nil || code == 0 {
		t.Fatalf("pipe mit Stdin-TTY hätte fehlschlagen müssen: (%d, %v)", code, err)
	}
}

func TestPipeSubprocessIsolatesFD1ToStderr(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	userHome := filepath.Join(base, "user")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"sauber\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	globalRoot := filepath.Join(home, "config", ".s0lite")
	if err := os.MkdirAll(globalRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgBytes, _ := json.Marshal(map[string]any{
		"provider": "mock",
		"model":    "mock-model",
		"providers": map[string]any{
			"mock": map[string]any{"url": srv.URL, "key": ""},
		},
	})
	if err := os.WriteFile(filepath.Join(globalRoot, "config.json"), cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(),
		"S0LITE_PIPE_TEST_SUBPROC=1",
		"HOME="+userHome,
		"S0LITE_HOME="+home,
		"NO_COLOR=1",
	)
	cmd.Stdin = strings.NewReader(`{"message":"hallo"}` + "\n")
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf

	if err := cmd.Run(); err != nil {
		t.Fatalf("Subprocess fehlgeschlagen: %v, stderr=%s", err, errBuf.String())
	}

	if strings.Contains(outBuf.String(), "fd1-noise-should-go-to-stderr") {
		t.Fatalf("FD-1-Ausgabe hat stdout verschmutzt: %q", outBuf.String())
	}
	if !strings.Contains(errBuf.String(), "fd1-noise-should-go-to-stderr") {
		t.Fatalf("FD-1-Ausgabe fehlte auf stderr: %q", errBuf.String())
	}
	if strings.Contains(outBuf.String(), "Resume:") {
		t.Fatalf("Farewell hat stdout verschmutzt: %q", outBuf.String())
	}

	events := parseJSONLines(t, outBuf.String())
	if len(events) < 3 {
		t.Fatalf("erwartete >= 3 JSONL-Events, bekam %#v", events)
	}
	if _, ok := events[0]["session"].(string); !ok {
		t.Fatalf("erstes Event muss session enthalten: %#v", events[0])
	}
	if done, _ := events[len(events)-1]["done"].(bool); !done {
		t.Fatalf("letztes Event muss done:true sein: %#v", events[len(events)-1])
	}
}

func TestPipeE2EStreamingToolReasoningSteerStopAndEOF(t *testing.T) {
	// 1. E2E: /reasoning vor Turn, Tool-Aufruf + /message Steering während Turn,
	// Duplicate-Message-Ablehnung und sauberer Abschluss bei stdin-EOF.
	var mu sync.Mutex
	var round int
	var sawReasoningHigh bool
	var sawSteeredMsg bool

	turnRound1Started := make(chan struct{})
	releaseRound1 := make(chan struct{})
	var closeReleaseOnce sync.Once
	closeRelease := func() {
		closeReleaseOnce.Do(func() {
			close(releaseRound1)
		})
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)

		mu.Lock()
		round++
		curRound := round
		if re, ok := payload["reasoning_effort"].(string); ok && re == "high" {
			sawReasoningHigh = true
		}
		if msgs, ok := payload["messages"].([]any); ok {
			for _, m := range msgs {
				if mm, ok := m.(map[string]any); ok {
					if content, ok := mm["content"].(string); ok && strings.Contains(content, "bitte sofort steuern") {
						sawSteeredMsg = true
					}
				}
			}
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		if curRound == 1 {
			close(turnRound1Started)
			select {
			case <-releaseRound1:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Starte \"},\"finish_reason\":null}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"terminal\",\"arguments\":\"{\\\"command\\\":\\\"echo pipe-tool-ok\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Fertig.\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	defer closeRelease()

	inR, inW := io.Pipe()
	defer func() { _ = inW.Close() }()
	outR, outW := io.Pipe()
	var stderr bytes.Buffer
	h := newPipeHarness(t, inR, outW, &stderr, srv.URL)

	runDone := make(chan struct{})
	var runCode int
	var runErr error
	go func() {
		defer close(runDone)
		defer func() { _ = outW.Close() }()
		runCode, runErr = h.kernel.Run(context.Background(), []string{"pipe"})
	}()

	reader := bufio.NewReader(outR)
	readEvent := func() map[string]any {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("JSONL lesen fehlgeschlagen: %v", err)
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("JSONL ungültig %q: %v", line, err)
		}
		return obj
	}

	first := readEvent()
	if sessID, _ := first["session"].(string); sessID != h.store.ID() {
		t.Fatalf("initial session = %q, erwartet %q", sessID, h.store.ID())
	}

	// Kommando vor Turn: /reasoning high
	_, _ = io.WriteString(inW, `{"command":"/reasoning high"}`+"\n")
	rcpt := readEvent()
	if code, ok := rcpt["code"].(float64); !ok || int(code) != 0 {
		t.Fatalf("/reasoning high Quittung = %#v, erwartet code 0", rcpt)
	}

	// Einmalige message starten
	_, _ = io.WriteString(inW, `{"message":"Bitte ausführen"}`+"\n")
	select {
	case <-turnRound1Started:
	case <-time.After(3 * time.Second):
		t.Fatal("Turn-Runde 1 startete nicht rechtzeitig")
	}

	// Zweite message während laufendem Turn wird abgelehnt.
	_, _ = io.WriteString(inW, `{"message":"zweite"}`+"\n")
	dupRcpt := readEvent()
	if code, ok := dupRcpt["code"].(float64); !ok || int(code) == 0 {
		t.Fatalf("zweite message hätte Fehlerquittung liefern müssen: %#v", dupRcpt)
	}

	// Paralleles /message Steering während laufendem Turn.
	_, _ = io.WriteString(inW, `{"command":"/message bitte sofort steuern"}`+"\n")
	steerRcpt := readEvent()
	if code, ok := steerRcpt["code"].(float64); !ok || int(code) != 0 {
		t.Fatalf("/message Steering Quittung = %#v, erwartet code 0", steerRcpt)
	}

	// stdin EOF während Turn noch läuft -> Turn muss sauber zu Ende laufen!
	_ = inW.Close()
	closeRelease()

	var events []map[string]any
	for {
		line, err := reader.ReadString('\n')
		if len(strings.TrimSpace(line)) > 0 {
			var obj map[string]any
			if jErr := json.Unmarshal([]byte(line), &obj); jErr != nil {
				t.Fatalf("JSONL ungültig %q: %v", line, jErr)
			}
			events = append(events, obj)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Lesefehler: %v", err)
		}
	}

	<-runDone
	if runErr != nil || runCode != 0 {
		t.Fatalf("pipe Run = (%d, %v), stderr=%s", runCode, runErr, stderr.String())
	}

	var sawDelta, sawAssistant, sawTool, sawDone bool
	for _, ev := range events {
		if _, ok := ev["delta"]; ok {
			sawDelta = true
		}
		if _, ok := ev["assistant"]; ok {
			sawAssistant = true
		}
		if toolVal, ok := ev["tool"].(string); ok && strings.Contains(toolVal, "echo pipe-tool-ok") {
			sawTool = true
		}
		if done, ok := ev["done"].(bool); ok && done {
			sawDone = true
		}
	}
	if !sawDelta || !sawAssistant || !sawTool || !sawDone {
		t.Fatalf("fehlende Events: delta=%v assistant=%v tool=%v done=%v; events=%#v",
			sawDelta, sawAssistant, sawTool, sawDone, events)
	}
	if !sawReasoningHigh {
		t.Fatal("Mock-LLM hat reasoning_effort=high nicht erhalten")
	}
	if !sawSteeredMsg {
		t.Fatal("Mock-LLM hat gesteuerten /message-Text nicht in Folgerunde erhalten")
	}
}

func TestPipeE2EStopCommandAndErrorTermination(t *testing.T) {
	reqStarted := make(chan struct{})
	serverCanceled := make(chan struct{})
	serverStop := make(chan struct{})
	var canceledOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(reqStarted)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"teil\"}}]}\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-r.Context().Done():
			canceledOnce.Do(func() {
				close(serverCanceled)
			})
		case <-serverStop:
		}
	}))
	defer srv.Close()
	defer close(serverStop)

	inR, inW := io.Pipe()
	defer func() { _ = inW.Close() }()
	outR, outW := io.Pipe()
	var stderr bytes.Buffer
	h := newPipeHarness(t, inR, outW, &stderr, srv.URL)

	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		defer func() { _ = outW.Close() }()
		_, _ = h.kernel.Run(context.Background(), []string{"pipe"})
	}()

	reader := bufio.NewReader(outR)
	// initial session
	if _, err := reader.ReadString('\n'); err != nil {
		t.Fatal(err)
	}

	_, _ = io.WriteString(inW, `{"message":"langlaufender turn"}`+"\n")
	select {
	case <-reqStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("Mock-LLM Anfrage startete nicht rechtzeitig")
	}

	_, _ = io.WriteString(inW, `{"command":"/stop"}`+"\n")

	var sawStopCode0, sawError bool
	for {
		line, err := reader.ReadString('\n')
		if len(strings.TrimSpace(line)) > 0 {
			var obj map[string]any
			if jErr := json.Unmarshal([]byte(line), &obj); jErr != nil {
				t.Fatalf("JSONL ungültig %q: %v", line, jErr)
			}
			if code, ok := obj["code"].(float64); ok && int(code) == 0 {
				sawStopCode0 = true
			}
			if errMsg, ok := obj["error"].(string); ok && errMsg != "" {
				sawError = true
			}
			if done, ok := obj["done"].(bool); ok && done {
				t.Fatalf("abgebrochener Turn darf nicht done:true senden: %#v", obj)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Lesefehler: %v", err)
		}
	}

	<-runDone
	if !sawStopCode0 || !sawError {
		t.Fatalf("erwartete /stop Quittung code=0 und Terminierung mit error: stopCode0=%v error=%v", sawStopCode0, sawError)
	}
	select {
	case <-serverCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("HTTP-Request zum Mock-LLM wurde durch /stop nicht abgebrochen")
	}
}
