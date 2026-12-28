package integration

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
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
	"github.com/Sternrassler/s0lite/internal/extensions/compact"
	"github.com/Sternrassler/s0lite/internal/extensions/session"
	"github.com/Sternrassler/s0lite/internal/extensions/tui"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/plugins/acp"
	"github.com/Sternrassler/s0lite/internal/plugins/anthropic"
	"github.com/Sternrassler/s0lite/internal/plugins/codex"
	"github.com/Sternrassler/s0lite/internal/plugins/gemini"
	"github.com/Sternrassler/s0lite/internal/plugins/goal"
	"github.com/Sternrassler/s0lite/internal/plugins/heal"
	"github.com/Sternrassler/s0lite/internal/plugins/image"
	"github.com/Sternrassler/s0lite/internal/plugins/pipe"
	"github.com/Sternrassler/s0lite/internal/plugins/router"
	"github.com/Sternrassler/s0lite/internal/plugins/tips"
	"github.com/Sternrassler/s0lite/internal/plugins/transcript"
	"github.com/Sternrassler/s0lite/internal/plugins/update"
	"github.com/Sternrassler/s0lite/internal/plugins/voice"
	"github.com/Sternrassler/s0lite/internal/terminal"
	"github.com/Sternrassler/s0lite/internal/tools"
)

type parityStack struct {
	hooks      *core.HookRegistry
	cmds       *core.CommandRegistry
	plugins    *core.PluginRegistry
	cfg        *core.Config
	ui         *core.UI
	stdout     *bytes.Buffer
	stderr     *bytes.Buffer
	store      *chat.Store
	kernel     *core.Kernel
	client     *llm.Client
	mgr        *terminal.Manager
	tools      *tools.Registry
	agent      *agent.Agent
	bg         *session.BackgroundExtension
	context    *extensions.ContextExtension
	skills     *extensions.SkillsExtension
	compact    *compact.CompactExtension
	header     *extensions.HeaderExtension
	info       *extensions.InfoExtension
	input      *tui.InputExtension
	statusline *extensions.StatuslineExtension
	pluginsExt *extensions.PluginsExtension
	session    *session.SessionExtension
	steer      *session.SteerExtension
	trust      *extensions.TrustExtension
	goal       *goal.Extension
	transcript *transcript.Extension
	update     *update.Extension
	voice      *voice.Extension
	router     *router.Extension
}

func newParityStack(t *testing.T, workDir, mockURL string) *parityStack {
	t.Helper()

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()

	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	ui := core.NewUI(strings.NewReader(""), stdout, stderr, func() bool { return false })
	ui.IsStdinTTY = func() bool { return false }
	ui.Hooks = hooks

	cfg, err := core.NewConfigWithHooks(workDir, "", hooks)
	if err != nil {
		t.Fatalf("NewConfigWithHooks fehlgeschlagen: %v", err)
	}
	if mockURL != "" {
		globalRoot := core.Personal("/")
		if mkErr := os.MkdirAll(globalRoot, 0o700); mkErr != nil {
			t.Fatal(mkErr)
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
		if err := cfg.Reload(); err != nil {
			t.Fatal(err)
		}
	}

	store := chat.NewStore(cfg, hooks, cmds, ui)
	kernel := core.NewKernel(cfg, hooks, cmds, plugins, ui)
	client := llm.NewClient(cfg, hooks, nil)
	mgr := terminal.NewManager(hooks, ui)
	toolsReg := tools.NewRegistry(hooks)
	toolsReg.Register(tools.Tool{
		Name:        "terminal",
		Description: "persistent bash per session",
		Run: func(ctx context.Context, args map[string]any) (tools.Result, error) {
			res := mgr.Call(ctx, args)
			return tools.Result{Text: res.Output, OK: res.OK}, nil
		},
	})

	ag := agent.NewAgent(store, client, toolsReg, hooks, cmds, cfg)
	bg := session.NewBackgroundExtension(mgr, hooks, kernel, ui)
	paramsExt := extensions.NewParamsExtension(cfg, hooks, ui)
	reasonExt := extensions.NewReasoningExtension(cfg, hooks, ui)
	cacheExt := compact.NewCacheExtension(cfg, hooks)
	modelExt := extensions.NewModelExtension(cfg, hooks, client, ui)
	cwdExt := extensions.NewCwdExtension(cfg, hooks, kernel, store, ui)
	todayExt := extensions.NewTodayExtension(cfg, hooks)
	titleExt := session.NewTitleExtension(store, ui)
	waitExt := session.NewWaitExtension(hooks, kernel, ag, ui)
	cmdsExt := extensions.NewCommandsExtension(cfg, hooks, cmds, kernel, store, ag, ui)
	trustExt := extensions.NewTrustExtension(cfg, hooks, cmds, kernel, store, ag, ui)
	ctxExt := extensions.NewContextExtension(cfg, hooks)
	skillsExt := extensions.NewSkillsExtension(cfg, hooks, plugins)
	compactExt := compact.NewCompactExtension(cfg, hooks, store, client, ag, ui, ctxExt, skillsExt)
	headerExt := extensions.NewHeaderExtension(cfg, hooks, plugins, ui, ctxExt, skillsExt)
	infoExt := extensions.NewInfoExtension(cfg, hooks, plugins, store, client, ui, headerExt, ctxExt, skillsExt, modelExt)
	inpExt := tui.NewInputExtension(cfg, hooks, cmds, kernel, store, ui)
	pasteExt := extensions.NewPasteExtension(cfg, hooks, store, ag, ui)
	mdExt := tui.NewMarkdownExtension(hooks, ui)
	progExt := tui.NewProgressExtension(cfg, hooks, store, client, inpExt, ui)
	statusExt := extensions.NewStatuslineExtension(cfg, hooks, ui)
	pluginsExt := extensions.NewPluginsExtension(cfg, hooks, cmds, plugins, kernel, ag, ui, skillsExt)
	ghExt := extensions.NewGitHubExtension(hooks, ui)
	sessExt := session.NewSessionExtension(cfg, hooks, cmds, kernel, store, inpExt, ui)
	sessExt.DisableForward = true
	steerExt := session.NewSteerExtension(cfg, hooks, cmds, kernel, store, ag, inpExt, sessExt, ui)
	acpExt := acp.NewExtension(cfg, hooks, cmds, kernel, store, sessExt, ui)
	pipeExt := pipe.NewExtension(cfg, hooks, cmds, kernel, store, sessExt, ui)
	goalExt := goal.NewExtension(cfg, hooks, kernel, store, ag, inpExt, waitExt, steerExt, ui)
	transExt := transcript.NewExtension(cfg, hooks, store, inpExt, ui)
	imgExt := image.NewExtension(cfg, hooks, store, ag, client, ui)
	healExt := heal.NewExtension(cfg, hooks, client)
	tipsExt := tips.NewExtension(cfg, hooks, plugins, ui)
	updExt := update.NewExtension(cfg, hooks, kernel, store, ag, inpExt, ui)
	voiceExt := voice.NewExtension(cfg, hooks, kernel, ag, inpExt, ui)
	routerExt := router.NewExtension(cfg, hooks, kernel, ag, toolsReg, inpExt, ui)
	cmdsExt.Header = headerExt

	hooks.After("kernel.configure", -50, func(_ *core.Call) error {
		if kernel.Config != nil {
			client.Config = kernel.Config
			paramsExt.Config = kernel.Config
			reasonExt.Config = kernel.Config
			cacheExt.Config = kernel.Config
			modelExt.Config = kernel.Config
			store.Config = kernel.Config
			ag.Config = kernel.Config
			cwdExt.Config = kernel.Config
			todayExt.Config = kernel.Config
			cmdsExt.Config = kernel.Config
			trustExt.Config = kernel.Config
			ctxExt.Config = kernel.Config
			skillsExt.Config = kernel.Config
			compactExt.Config = kernel.Config
			headerExt.Config = kernel.Config
			infoExt.Config = kernel.Config
			inpExt.Config = kernel.Config
			pasteExt.Config = kernel.Config
			progExt.Config = kernel.Config
			statusExt.Config = kernel.Config
			pluginsExt.Config = kernel.Config
			sessExt.Config = kernel.Config
			steerExt.Config = kernel.Config
			acpExt.Config = kernel.Config
			pipeExt.Config = kernel.Config
			goalExt.Config = kernel.Config
			transExt.Config = kernel.Config
			imgExt.Config = kernel.Config
			healExt.Config = kernel.Config
			tipsExt.Config = kernel.Config
			updExt.Config = kernel.Config
			voiceExt.Config = kernel.Config
			routerExt.Config = kernel.Config
			routerExt.Sync()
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
		return ag.Turn(c.Context, text)
	})

	plugins.RegisterBundled(terminal.Plugin(mgr, ui))
	plugins.RegisterBundled(bg.Plugin())
	plugins.RegisterBundled(paramsExt.Plugin())
	plugins.RegisterBundled(reasonExt.Plugin())
	plugins.RegisterBundled(cacheExt.Plugin())
	plugins.RegisterBundled(modelExt.Plugin())
	plugins.RegisterBundled(store.Plugin())
	plugins.RegisterBundled(ag.Plugin())
	plugins.RegisterBundled(cwdExt.Plugin())
	plugins.RegisterBundled(todayExt.Plugin())
	plugins.RegisterBundled(titleExt.Plugin())
	plugins.RegisterBundled(waitExt.Plugin())
	plugins.RegisterBundled(cmdsExt.Plugin())
	plugins.RegisterBundled(trustExt.Plugin())
	plugins.RegisterBundled(ctxExt.Plugin())
	plugins.RegisterBundled(skillsExt.Plugin())
	plugins.RegisterBundled(compactExt.Plugin())
	plugins.RegisterBundled(headerExt.Plugin())
	plugins.RegisterBundled(infoExt.Plugin())
	plugins.RegisterBundled(inpExt.Plugin())
	plugins.RegisterBundled(pasteExt.Plugin())
	plugins.RegisterBundled(mdExt.Plugin())
	plugins.RegisterBundled(progExt.Plugin())
	plugins.RegisterBundled(statusExt.Plugin())
	plugins.RegisterBundled(pluginsExt.Plugin())
	plugins.RegisterBundled(ghExt.Plugin())
	plugins.RegisterBundled(steerExt.Plugin())
	plugins.RegisterBundled(sessExt.Plugin())
	plugins.RegisterBundled(acpExt.Plugin())
	plugins.RegisterBundled(pipeExt.Plugin())
	plugins.RegisterBundled(goalExt.Plugin())
	plugins.RegisterBundled(transExt.Plugin())
	plugins.RegisterBundled(imgExt.Plugin())
	plugins.RegisterBundled(healExt.Plugin())
	plugins.RegisterBundled(tipsExt.Plugin())
	plugins.RegisterBundled(updExt.Plugin())
	plugins.RegisterBundled(voiceExt.Plugin())
	plugins.RegisterBundled(anthropic.Plugin())
	plugins.RegisterBundled(gemini.Plugin())
	plugins.RegisterBundled(codex.Plugin())
	plugins.RegisterBundled(routerExt.Plugin())

	t.Cleanup(func() {
		voiceExt.Stop()
		updExt.Stop()
		goalExt.Stop()
		steerExt.Stop()
		waitExt.Stop()
		store.End()
		sessExt.Close()
		bg.Stop()
		mgr.CloseAll()
	})

	return &parityStack{
		hooks:      hooks,
		cmds:       cmds,
		plugins:    plugins,
		cfg:        cfg,
		ui:         ui,
		stdout:     stdout,
		stderr:     stderr,
		store:      store,
		kernel:     kernel,
		client:     client,
		mgr:        mgr,
		tools:      toolsReg,
		agent:      ag,
		bg:         bg,
		context:    ctxExt,
		skills:     skillsExt,
		compact:    compactExt,
		header:     headerExt,
		info:       infoExt,
		input:      inpExt,
		statusline: statusExt,
		pluginsExt: pluginsExt,
		session:    sessExt,
		steer:      steerExt,
		trust:      trustExt,
		goal:       goalExt,
		transcript: transExt,
		update:     updExt,
		voice:      voiceExt,
		router:     routerExt,
	}
}

func writeSSEText(w http.ResponseWriter, content string, reasoning string, promptTokens, completionTokens, cachedTokens int) {
	w.Header().Set("Content-Type", "text/event-stream")
	if reasoning != "" {
		chunk, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{
				{"delta": map[string]any{"role": "assistant", "reasoning_content": reasoning}},
			},
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
	}
	chunk, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{
			{"delta": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"},
		},
		"usage": map[string]any{
			"prompt_tokens":     promptTokens,
			"completion_tokens": completionTokens,
			"total_tokens":      promptTokens + completionTokens,
			"prompt_tokens_details": map[string]any{
				"cached_tokens": cachedTokens,
			},
		},
	})
	_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
}

func findRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if info, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil && !info.IsDir() {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod im Verzeichnisbaum nicht gefunden")
		}
		dir = parent
	}
}

func TestParityBootTrustConfigHierarchyEnvAgentsSkillsAndRenew(t *testing.T) {
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(origWd)
	})

	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	userHome := filepath.Join(base, "user")
	projDir := filepath.Join(base, "workspace", "proj")
	subDir := filepath.Join(projDir, "sub")
	if err := os.MkdirAll(filepath.Join(projDir, ".s0lite", "skills", "deploy"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(userHome, 0o755); err != nil {
		t.Fatal(err)
	}

	// Cleanup vor t.Setenv registrieren (LIFO): nach Wiederherstellung der Prozess-Umgebung
	// wird core.StartedEnv wieder auf den ursprünglichen Prozesszustand zurückgesetzt.
	t.Cleanup(func() {
		core.CaptureStartedEnv()
	})
	t.Setenv("HOME", userHome)
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")
	t.Setenv("PARITY_PRESET_ENV", "from-process")
	_ = os.Unsetenv("PARITY_GLOBAL_ENV")
	_ = os.Unsetenv("PARITY_PROJ_ENV")
	core.CaptureStartedEnv()
	t.Cleanup(func() {
		_ = os.Unsetenv("PARITY_GLOBAL_ENV")
		_ = os.Unsetenv("PARITY_PROJ_ENV")
		_ = os.RemoveAll(core.SessionSocketDir())
	})

	if err := os.Chdir(subDir); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var capturedPayloads []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		capturedPayloads = append(capturedPayloads, body)
		n := len(capturedPayloads)
		mu.Unlock()
		writeSSEText(w, fmt.Sprintf("antwort-%d", n), "", 50, 10, 0)
	}))
	defer srv.Close()

	// Globale Konfiguration + .env + AGENTS.md.
	globalRoot := core.Personal("/")
	if err := os.MkdirAll(globalRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	globalCfg, _ := json.Marshal(map[string]any{
		"provider": "mock",
		"model":    "mock-model",
		"providers": map[string]any{
			"mock": map[string]any{"url": srv.URL, "key": ""},
		},
		"shared_key":  "from-global",
		"global_only": true,
	})
	if err := os.WriteFile(filepath.Join(globalRoot, "config.json"), globalCfg, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalRoot, ".env"), []byte("PARITY_GLOBAL_ENV=global-val\nPARITY_PRESET_ENV=from-dotenv\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalRoot, "AGENTS.md"), []byte("Global instructions\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Projektlokales .s0lite (zuerst untrusted!) + AGENTS.md + Skill.
	if err := os.WriteFile(filepath.Join(projDir, ".s0lite", "config.json"), []byte(`{"shared_key":"from-project","proj_only":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, ".s0lite", ".env"), []byte("PARITY_PROJ_ENV=proj-val\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "AGENTS.md"), []byte("Project instructions v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, ".s0lite", "skills", "deploy", "SKILL.md"), []byte("---\nname: deploy\ndescription: Deploy helper\n---\nRun deploy.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Persönlicher Projekt-Root überschreibt shared_key des Projekt-Roots.
	personalSub := core.Personal(subDir)
	if err := os.MkdirAll(personalSub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(personalSub, "config.json"), []byte(`{"shared_key":"from-personal"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	st := newParityStack(t, subDir, "")
	st.trust.ReloadFunc = func(_ context.Context) error {
		if err := st.kernel.Configure(nil); err != nil {
			return err
		}
		st.skills.Discover()
		return nil
	}

	// 1. Boot ohne Trust: Projekt-Config/.env/AGENTS.md/Skills müssen blockiert bleiben.
	if code, err := st.kernel.Run(context.Background(), []string{"version"}); err != nil || code != 0 {
		t.Fatalf("Boot vor Trust fehlgeschlagen (%d, %v)", code, err)
	}
	if !strings.Contains(st.stderr.String(), "Untrusted:") {
		t.Fatalf("erwartete Untrusted-Warnung auf stderr, bekam %q", st.stderr.String())
	}
	if _, exists := st.kernel.Config.Get("proj_only"); exists {
		t.Fatal("untrusted Projekt-config.json darf nicht geladen werden")
	}
	if got := os.Getenv("PARITY_PROJ_ENV"); got != "" {
		t.Fatalf("untrusted Projekt-.env darf nicht geladen werden: %q", got)
	}
	if got := os.Getenv("PARITY_GLOBAL_ENV"); got != "global-val" {
		t.Fatalf("PARITY_GLOBAL_ENV = %q, erwartet global-val", got)
	}
	if got := os.Getenv("PARITY_PRESET_ENV"); got != "from-process" {
		t.Fatalf("StartedEnv darf nicht von .env überschrieben werden: %q", got)
	}
	if len(st.skills.Skills()) != 0 {
		t.Fatalf("untrusted Skills dürfen nicht erkannt werden: %#v", st.skills.Skills())
	}

	// 2. /trust aktiviert Projekt-Root und lädt Hierarchie + .env + Skills nach.
	if code, err := st.cmds.Run(context.Background(), "/trust"); err != nil || code != 0 {
		t.Fatalf("/trust fehlgeschlagen (%d, %v)", code, err)
	}
	trusted, err := core.Trust(projDir)
	if err != nil || trusted == nil || !*trusted {
		t.Fatalf("Trust nach /trust = (%v, %v), erwartet true", trusted, err)
	}
	if projOnly, ok := st.kernel.Config.Get("proj_only"); !ok || projOnly != true {
		t.Fatalf("proj_only nach Trust fehlt: (%v, %v)", projOnly, ok)
	}
	if sharedKey, _ := st.kernel.Config.Get("shared_key"); sharedKey != "from-personal" {
		t.Fatalf("Config-Hierarchie Vorrang verletzt: shared_key=%v, erwartet from-personal", sharedKey)
	}
	if got := os.Getenv("PARITY_PROJ_ENV"); got != "proj-val" {
		t.Fatalf("PARITY_PROJ_ENV nach Trust = %q, erwartet proj-val", got)
	}

	// 3. Turn 1: System-Prompt enthält cwd, date, AGENTS.md (context) und Skills.
	if err := st.agent.Turn(context.Background(), "Erste Frage"); err != nil {
		t.Fatalf("Turn 1 fehlgeschlagen: %v", err)
	}
	msgsAfterTurn1 := st.store.Messages()
	if len(msgsAfterTurn1) < 3 || msgsAfterTurn1[0].Role != "system" {
		t.Fatalf("System-Prompt nach Turn 1 fehlt: %#v", msgsAfterTurn1)
	}
	initialSystem := msgsAfterTurn1[0].Text()
	for _, want := range []string{"Global instructions", "Project instructions v1", subDir, "deploy | Deploy helper"} {
		if !strings.Contains(initialSystem, want) {
			t.Fatalf("System-Prompt fehlt %q:\n%s", want, initialSystem)
		}
	}

	// 4. AGENTS.md und Skills ändern -> Turn 2 löst Renew aus, ohne messages[0] zu verändern.
	if err := os.WriteFile(filepath.Join(projDir, "AGENTS.md"), []byte("Project instructions v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projDir, ".s0lite", "skills", "lint"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, ".s0lite", "skills", "lint", "SKILL.md"), []byte("---\nname: lint\ndescription: Lint check\n---\nRun lint.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st.skills.Discover()

	if err := st.agent.Turn(context.Background(), "Zweite Frage"); err != nil {
		t.Fatalf("Turn 2 fehlgeschlagen: %v", err)
	}
	msgsAfterTurn2 := st.store.Messages()
	if msgsAfterTurn2[0].Text() != initialSystem {
		t.Fatal("messages[0] System-Prompt darf durch Renew nicht mutiert werden")
	}

	mu.Lock()
	secondReqMsgs, _ := capturedPayloads[1]["messages"].([]any)
	mu.Unlock()
	rawSecond, _ := json.Marshal(secondReqMsgs)
	secondText := string(rawSecond)
	if !strings.Contains(secondText, "The context section of your system prompt changed") ||
		!strings.Contains(secondText, "Project instructions v2") ||
		!strings.Contains(secondText, "The skills section of your system prompt changed") ||
		!strings.Contains(secondText, "lint | Lint check") {
		t.Fatalf("Renew hat geänderte Sections nicht im 2. Request aktualisiert:\n%s", secondText)
	}
}

func TestParityParallelTerminalPTYCallsAndBackgroundJob(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Setenv("NO_COLOR", "1")
	t.Cleanup(func() {
		_ = os.RemoveAll(core.SessionSocketDir())
	})

	var round atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch round.Add(1) {
		case 1:
			// Parallele PTY-Aufrufe in Session 1 und Session 2 (Session 1 dauert länger als Session 2).
			chunk, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{
					{
						"delta": map[string]any{
							"role": "assistant",
							"tool_calls": []map[string]any{
								{
									"index": 0,
									"id":    "call_pty_1",
									"type":  "function",
									"function": map[string]any{
										"name":      "terminal",
										"arguments": `{"command":"sleep 0.08 && printf pty-one-ok","session":1}`,
									},
								},
								{
									"index": 1,
									"id":    "call_pty_2",
									"type":  "function",
									"function": map[string]any{
										"name":      "terminal",
										"arguments": `{"command":"printf pty-two-ok","session":2}`,
									},
								},
							},
						},
						"finish_reason": "tool_calls",
					},
				},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
		case 2:
			// Background-PTY-Call in Session 3.
			chunk, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{
					{
						"delta": map[string]any{
							"role": "assistant",
							"tool_calls": []map[string]any{
								{
									"index": 0,
									"id":    "call_pty_bg",
									"type":  "function",
									"function": map[string]any{
										"name":      "terminal",
										"arguments": `{"command":"sleep 0.4 && printf bg-finished-ok","session":3,"background":true}`,
									},
								},
							},
						},
						"finish_reason": "tool_calls",
					},
				},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
		default:
			writeSSEText(w, "pty-und-bg-gestartet", "", 80, 20, 0)
		}
	}))
	defer srv.Close()

	st := newParityStack(t, base, srv.URL)
	times := terminal.DefaultTimes()
	times.Grace = 40 * time.Millisecond
	st.mgr.SetTimes(times)
	st.bg.PollInterval = 25 * time.Millisecond
	st.plugins.Load(base, st.cfg)

	answerCh := make(chan string, 4)
	st.kernel.SetAnswerChannel(answerCh)

	if err := st.agent.Turn(context.Background(), "Führe parallele PTYs und einen Background-Job aus"); err != nil {
		t.Fatalf("Agent-Turn fehlgeschlagen: %v", err)
	}

	msgs := st.store.Messages()
	var toolIDs []string
	var toolOutputs []string
	for _, m := range msgs {
		if m.Role == "tool" {
			toolIDs = append(toolIDs, m.ToolCallID)
			toolOutputs = append(toolOutputs, m.Text())
		}
	}
	if len(toolIDs) != 3 || toolIDs[0] != "call_pty_1" || toolIDs[1] != "call_pty_2" || toolIDs[2] != "call_pty_bg" {
		t.Fatalf("Reihenfolge der Tool-Antworten unerwartet: ids=%v outputs=%v", toolIDs, toolOutputs)
	}
	if !strings.Contains(toolOutputs[0], "pty-one-ok") || !strings.Contains(toolOutputs[1], "pty-two-ok") {
		t.Fatalf("Parallele PTY-Ausgaben unerwartet: %v", toolOutputs[:2])
	}
	if !strings.Contains(toolOutputs[2], terminal.BackgroundRunningMessage) {
		t.Fatalf("Background-PTY hätte Running-Hinweis liefern müssen: %q", toolOutputs[2])
	}

	// Auf Background-Job-Benachrichtigung via kernel.Answer warten.
	select {
	case note := <-answerCh:
		if !strings.Contains(note, "[system] Background session 3 has finished") || !strings.Contains(note, "bg-finished-ok") {
			t.Fatalf("Background-Job-Benachrichtigung unerwartet: %q", note)
		}
	case <-time.After(5 * time.Second):
		st.bg.Stop()
		t.Fatalf("Timeout beim Warten auf Background-Job-Benachrichtigung; stdout=%q", st.stdout.String())
	}
	st.bg.Stop()
	if !strings.Contains(st.stdout.String(), "[system] Background session 3 has finished") {
		t.Fatalf("UI-Ausgabe fehlt Background-Abschlusszeile: %q", st.stdout.String())
	}
}

func TestParityChatSaveResumeCompactContextTranscriptGoalAndInfo(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")
	t.Cleanup(func() {
		_ = os.RemoveAll(core.SessionSocketDir())
	})

	var reqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		if reqCount.Add(1) == 1 {
			writeSSEText(w, "Wichtiger Fakt: 42", "Ich überlege kurz.", 240, 60, 120)
			return
		}
		writeSSEText(w, "Kompakte Zusammenfassung: Fakt 42 behalten.", "", 100, 20, 0)
	}))
	defer srv.Close()

	st := newParityStack(t, base, srv.URL)
	st.plugins.Load(base, st.cfg)

	// 1. Turn ausführen -> Chat-Save auf Festplatte.
	if err := st.agent.Turn(context.Background(), "Merke dir Fakt 42"); err != nil {
		t.Fatalf("Turn fehlgeschlagen: %v", err)
	}
	origID := st.store.ID()
	chatDir := filepath.Join(home, "chats", origID)
	for _, fname := range []string{"messages.jsonl", "meta.json", "scrollback.jsonl"} {
		if _, err := os.Stat(filepath.Join(chatDir, fname)); err != nil {
			t.Fatalf("persistierte Chat-Datei %s fehlt: %v", fname, err)
		}
	}

	// 2. /title setzen und /context prüfen + Limits aktualisieren.
	if code, err := st.cmds.Run(context.Background(), "/title Paritätstest"); err != nil || code != 0 {
		t.Fatalf("/title Fehler (%d, %v)", code, err)
	}
	st.stdout.Reset()
	if code, err := st.cmds.Run(context.Background(), "/context"); err != nil || code != 0 {
		t.Fatalf("/context Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(st.stdout.String(), "Estimated context window breakdown:") {
		t.Fatalf("/context Breakdown fehlt: %q", st.stdout.String())
	}
	st.stdout.Reset()
	if code, err := st.cmds.Run(context.Background(), "/context 120000 180000"); err != nil || code != 0 {
		t.Fatalf("/context Limits Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(st.stdout.String(), "120K") || !strings.Contains(st.stdout.String(), "180K") {
		t.Fatalf("/context Limits Ausgabe unerwartet: %q", st.stdout.String())
	}

	// 3. /transcript (Non-TTY) enthält User, Thinking und Assistant mit Zeitstempel.
	st.stdout.Reset()
	if code, err := st.cmds.Run(context.Background(), "/transcript"); err != nil || code != 0 {
		t.Fatalf("/transcript Fehler (%d, %v)", code, err)
	}
	trOut := st.stdout.String()
	for _, want := range []string{"User", "Merke dir Fakt 42", "Thinking", "Ich überlege kurz.", "Assistant", "Wichtiger Fakt: 42"} {
		if !strings.Contains(trOut, want) {
			t.Fatalf("/transcript Ausgabe fehlt %q:\n%s", want, trOut)
		}
	}

	// 4. /compact kompaktiert Konversation über Mock-LLM.
	st.stdout.Reset()
	if code, err := st.cmds.Run(context.Background(), "/compact Fakt 42 behalten"); err != nil || code != 0 {
		t.Fatalf("/compact Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(st.stdout.String(), "Context compacted") {
		t.Fatalf("/compact Ausgabe unerwartet: %q", st.stdout.String())
	}
	compactedMsgs := st.store.Messages()
	if len(compactedMsgs) != 2 || !strings.Contains(compactedMsgs[1].Text(), "Kompakte Zusammenfassung") {
		t.Fatalf("Nachrichten nach /compact unerwartet: %#v", compactedMsgs)
	}

	// 5. /goal Lifecycle + Statusline-Item (ohne Hintergrund-LLM-Turn gegen den nachfolgenden /clear-Check).
	st.goal.TriggerFunc = func(context.Context, string) error { return nil }
	if code, err := st.cmds.Run(context.Background(), "/goal Parität abschließen"); err != nil || code != 0 {
		t.Fatalf("/goal set Fehler (%d, %v)", code, err)
	}
	if g, ok := st.goal.Goal(); !ok || g.State != goal.StateActive {
		t.Fatalf("Goal nach set = (%#v, %v)", g, ok)
	}
	if !strings.Contains(st.goal.StatusItem(), "◎ Parität abschließen") {
		t.Fatalf("Goal StatusItem unerwartet: %q", st.goal.StatusItem())
	}
	if code, err := st.cmds.Run(context.Background(), "/goal pause"); err != nil || code != 0 {
		t.Fatalf("/goal pause Fehler (%d, %v)", code, err)
	}
	if code, err := st.cmds.Run(context.Background(), "/goal resume"); err != nil || code != 0 {
		t.Fatalf("/goal resume Fehler (%d, %v)", code, err)
	}
	if code, err := st.cmds.Run(context.Background(), "/goal finish"); err != nil || code != 0 {
		t.Fatalf("/goal finish Fehler (%d, %v)", code, err)
	}
	if g, _ := st.goal.Goal(); g.State != goal.StateFinished {
		t.Fatalf("Goal nach finish = %#v", g)
	}

	// 6. /info liefert alle Diagnose-Abschnitte inkl. s0lite/update.
	st.stdout.Reset()
	if code, err := st.cmds.Run(context.Background(), "/info"); err != nil || code != 0 {
		t.Fatalf("/info Fehler (%d, %v)", code, err)
	}
	infoOut := st.stdout.String()
	for _, want := range []string{"System:", "Session:", "Model:", "Config roots:", "Plugins:", "s0lite/update (on)"} {
		if !strings.Contains(infoOut, want) {
			t.Fatalf("/info Ausgabe fehlt %q:\n%s", want, infoOut)
		}
	}

	// 7. /clear + /resume (Liste) + /resume <id> stellt den gespeicherten Chat wieder her.
	if code, err := st.cmds.Run(context.Background(), "/clear"); err != nil || code != 0 {
		t.Fatalf("/clear Fehler (%d, %v)", code, err)
	}
	if st.store.ID() == origID {
		t.Fatal("/clear hätte eine neue Chat-ID anlegen müssen")
	}
	st.stdout.Reset()
	if code, err := st.cmds.Run(context.Background(), "/resume"); err != nil || code != 0 {
		t.Fatalf("/resume list Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(st.stdout.String(), origID) || !strings.Contains(st.stdout.String(), "Paritätstest") {
		t.Fatalf("/resume Liste fehlt Chat %s / Titel:\n%s", origID, st.stdout.String())
	}
	if code, err := st.cmds.Run(context.Background(), "/resume "+origID); err != nil || code != 0 {
		t.Fatalf("/resume <id> Fehler (%d, %v)", code, err)
	}
	if st.store.ID() != origID || st.store.Title() != "Paritätstest" {
		t.Fatalf("Wiederhergestellter Chat = (%q, %q), erwartet (%q, %q)", st.store.ID(), st.store.Title(), origID, "Paritätstest")
	}
}

func TestParitySessionSocketIPC(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Setenv("NO_COLOR", "1")
	t.Cleanup(func() {
		_ = os.RemoveAll(core.SessionSocketDir())
	})

	var recMu sync.Mutex
	var receivedContent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body["messages"])
		recMu.Lock()
		receivedContent = string(raw)
		recMu.Unlock()
		writeSSEText(w, "ipc-turn-ok", "", 40, 10, 0)
	}))
	defer srv.Close()

	st := newParityStack(t, base, srv.URL)
	st.plugins.Load(base, st.cfg)
	if err := st.kernel.Start(context.Background()); err != nil {
		t.Fatalf("kernel.Start Fehler: %v", err)
	}

	sessionID := st.store.ID()
	st.stdout.Reset()
	if code, err := st.cmds.Run(context.Background(), "/sessions"); err != nil || code != 0 {
		t.Fatalf("/sessions Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(st.stdout.String(), sessionID) {
		t.Fatalf("/sessions fehlt %q: %q", sessionID, st.stdout.String())
	}

	// Remote /info über Session-Socket-IPC (--session-Pfad).
	var ipcOut bytes.Buffer
	ipcUI := core.NewUI(strings.NewReader(""), &ipcOut, &bytes.Buffer{}, func() bool { return false })
	code, err := session.ForwardSessionCommand(context.Background(), sessionID, []string{"info"}, ipcUI)
	if err != nil || code != 0 {
		t.Fatalf("ForwardSessionCommand(info) Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(ipcOut.String(), "Chat ID: "+sessionID) {
		t.Fatalf("IPC /info Ausgabe fehlt Chat-ID: %q", ipcOut.String())
	}

	// Remote /message über Session-Socket-IPC muss ExternalMessagePrefix voranstellen.
	ipcOut.Reset()
	code, err = session.ForwardSessionCommand(context.Background(), sessionID, []string{"/message", "Hallo per IPC"}, ipcUI)
	if err != nil || code != 0 {
		t.Fatalf("ForwardSessionCommand(/message) Fehler (%d, %v)", code, err)
	}
	recMu.Lock()
	gotReceived := receivedContent
	recMu.Unlock()
	if !strings.Contains(gotReceived, session.ExternalMessagePrefix) || !strings.Contains(gotReceived, "Hallo per IPC") {
		t.Fatalf("IPC /message wurde nicht korrekt an Mock-LLM übermittelt: %q", gotReceived)
	}
}

func TestParityGoModZeroDepsSingleBinaryBuildACPAndPipeRoundtrip(t *testing.T) {
	repoRoot := findRepoRoot(t)

	// 1. Prüfung auf 0 externe Dependencies in go.mod (und go list -m all).
	goModRaw, err := os.ReadFile(filepath.Join(repoRoot, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(goModRaw), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "require") {
			t.Fatalf("go.mod darf keine externen Dependencies enthalten, fand: %q", trimmed)
		}
	}
	listCmd := exec.Command("go", "list", "-m", "all")
	listCmd.Dir = repoRoot
	listOut, err := listCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -m all fehlgeschlagen: %v\n%s", err, string(listOut))
	}
	mods := strings.Fields(strings.TrimSpace(string(listOut)))
	if len(mods) != 1 || mods[0] != "github.com/Sternrassler/s0lite" {
		t.Fatalf("erwartete exakt 1 Modul ohne externe Dependencies, bekam %v", mods)
	}

	// 2. Single-Binary-Build ./cmd/s0lite.
	buildDir := t.TempDir()
	binPath := filepath.Join(buildDir, "s0lite")
	buildCmd := exec.Command("go", "build", "-o", binPath, "./cmd/s0lite")
	buildCmd.Dir = repoRoot
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build ./cmd/s0lite fehlgeschlagen: %v\n%s", err, string(out))
	}
	info, err := os.Stat(binPath)
	if err != nil || info.IsDir() || info.Size() == 0 {
		t.Fatalf("erzeugtes Single-Binary ungültig: info=%v err=%v", info, err)
	}

	// Mock-LLM für reale Binär-Roundtrips (Pipe + ACP).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		writeSSEText(w, "roundtrip-ok", "", 30, 10, 0)
	}))
	defer srv.Close()

	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	userHome := filepath.Join(base, "user")
	globalRoot := filepath.Join(home, "config", ".s0lite")
	if err := os.MkdirAll(globalRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(userHome, 0o755); err != nil {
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

	t.Setenv("HOME", userHome)
	t.Setenv("S0LITE_HOME", home)
	t.Cleanup(func() {
		_ = os.RemoveAll(core.SessionSocketDir())
	})

	baseEnv := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + userHome,
		"S0LITE_HOME=" + home,
		"NO_COLOR=1",
	}

	pipeWorkDir := filepath.Join(base, "pipe-work")
	if err := os.MkdirAll(pipeWorkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(base, "acp-work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 3. Single-Binary Pipe-Roundtrip.
	checkCmd := exec.Command(binPath, "--session=", "pipe", "--check")
	checkCmd.Dir = pipeWorkDir
	checkCmd.Env = baseEnv
	checkOut, err := checkCmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(checkOut)) != pipe.CheckBanner {
		t.Fatalf("Binary pipe --check = (%q, %v), erwartet %q", string(checkOut), err, pipe.CheckBanner)
	}

	pipeCmd := exec.Command(binPath, "--isolated", "pipe")
	pipeCmd.Dir = pipeWorkDir
	pipeCmd.Env = baseEnv
	pipeCmd.Stdin = strings.NewReader("{\"command\":\"/context\"}\n{\"message\":\"Hallo Pipe\"}\n")
	var pipeOut, pipeErr bytes.Buffer
	pipeCmd.Stdout = &pipeOut
	pipeCmd.Stderr = &pipeErr
	if err := pipeCmd.Run(); err != nil {
		t.Fatalf("Binary Pipe-Roundtrip fehlgeschlagen: %v\nstderr=%s", err, pipeErr.String())
	}
	pipeLines := strings.Split(strings.TrimSpace(pipeOut.String()), "\n")
	if len(pipeLines) < 4 {
		t.Fatalf("zu wenige Pipe-JSONL-Zeilen: %q", pipeOut.String())
	}
	if !strings.Contains(pipeOut.String(), `"session"`) ||
		!strings.Contains(pipeOut.String(), `"code":0`) ||
		!strings.Contains(pipeOut.String(), `"roundtrip-ok"`) ||
		!strings.Contains(pipeOut.String(), `"done":true`) {
		t.Fatalf("Pipe-Roundtrip Ausgabe unvollständig:\n%s", pipeOut.String())
	}

	// 4. Single-Binary ACP-Roundtrip (initialize -> session/new -> session/prompt).
	acpCtx, acpCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer acpCancel()

	acpCmd := exec.CommandContext(acpCtx, binPath, "acp")
	acpCmd.Dir = workDir
	acpCmd.Env = baseEnv
	acpIn, err := acpCmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	acpOut, err := acpCmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var acpErrBuf bytes.Buffer
	acpCmd.Stderr = &acpErrBuf
	if err := acpCmd.Start(); err != nil {
		t.Fatalf("Binary ACP Start fehlgeschlagen: %v", err)
	}

	msgCh := make(chan map[string]any, 64)
	scanErrCh := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(acpOut)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var obj map[string]any
			if err := json.Unmarshal(sc.Bytes(), &obj); err != nil {
				scanErrCh <- fmt.Errorf("ungültige ACP-Ausgabe %q: %w", sc.Text(), err)
				return
			}
			msgCh <- obj
		}
		if err := sc.Err(); err != nil {
			scanErrCh <- err
		}
		close(msgCh)
	}()

	sendRPC := func(obj any) {
		data, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := acpIn.Write(append(data, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	waitRPC := func(wantID int) (map[string]any, []map[string]any) {
		var updates []map[string]any
		timer := time.NewTimer(10 * time.Second)
		defer timer.Stop()
		for {
			select {
			case sErr := <-scanErrCh:
				t.Fatal(sErr)
			case obj, ok := <-msgCh:
				if !ok {
					t.Fatalf("ACP stdout geschlossen vor Antwort id=%d (stderr=%s)", wantID, acpErrBuf.String())
				}
				if method, _ := obj["method"].(string); method == "session/update" {
					updates = append(updates, obj)
					continue
				}
				if idVal, ok := obj["id"].(float64); ok && int(idVal) == wantID {
					return obj, updates
				}
			case <-timer.C:
				t.Fatalf("ACP Timeout bei Antwort id=%d (stderr=%s)", wantID, acpErrBuf.String())
			}
		}
	}

	sendRPC(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": acp.ProtocolVersion},
	})
	initResp, _ := waitRPC(1)
	if initResp["error"] != nil {
		t.Fatalf("ACP initialize Fehler: %#v", initResp["error"])
	}

	sendRPC(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "session/new",
		"params":  map[string]any{"cwd": workDir},
	})
	newResp, _ := waitRPC(2)
	if newResp["error"] != nil {
		t.Fatalf("ACP session/new Fehler: %#v", newResp["error"])
	}
	sessID, _ := newResp["result"].(map[string]any)["sessionId"].(string)
	if sessID == "" {
		t.Fatalf("ACP session/new lieferte keine sessionId: %#v", newResp)
	}

	sendRPC(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "session/prompt",
		"params": map[string]any{
			"sessionId": sessID,
			"prompt":    []map[string]any{{"type": "text", "text": "Hallo ACP"}},
		},
	})
	promptResp, updates := waitRPC(3)
	if promptResp["error"] != nil {
		t.Fatalf("ACP session/prompt Fehler: %#v", promptResp["error"])
	}
	rawUpdates, _ := json.Marshal(updates)
	if !strings.Contains(string(rawUpdates), "roundtrip-ok") {
		t.Fatalf("ACP session/update fehlt erwartete Antwort: %s", string(rawUpdates))
	}

	_ = acpIn.Close()
	if err := acpCmd.Wait(); err != nil {
		t.Fatalf("Binary ACP Wait fehlgeschlagen: %v\nstderr=%s", err, acpErrBuf.String())
	}
}

func TestParityRouterTierSwitchGuardsAndStatusline(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")
	t.Cleanup(func() {
		_ = os.RemoveAll(core.SessionSocketDir())
	})

	var mu sync.Mutex
	var payloads []map[string]any
	var round atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		payloads = append(payloads, body)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		if round.Add(1) == 1 {
			chunk, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{
					{
						"delta": map[string]any{
							"role": "assistant",
							"tool_calls": []map[string]any{
								{
									"index": 0,
									"id":    "call_switch_1",
									"type":  "function",
									"function": map[string]any{
										"name":      "switch_model_tier",
										"arguments": `{"tier":"deep","reason":"komplexe Analyse"}`,
									},
								},
							},
						},
						"finish_reason": "tool_calls",
					},
				},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
			return
		}
		writeSSEText(w, "router-parity-ok", "", 50, 12, 0)
	}))
	defer srv.Close()

	globalRoot := core.Personal("/")
	if err := os.MkdirAll(globalRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(globalRoot, "config.json")
	initialCfgObj := map[string]any{
		"provider": "mock",
		"model":    "mock-base",
		"providers": map[string]any{
			"mock": map[string]any{
				"url": srv.URL,
				"key": "",
				"models": map[string]any{
					"mock-deep": map[string]any{
						"body": map[string]any{
							"temperature": 0.2,
						},
					},
				},
			},
		},
		"router": map[string]any{
			"autoReset": true,
			"resetTier": "fast",
			"tiers": map[string]any{
				"mock": map[string]any{
					"fast": map[string]any{
						"model":       "mock-fast",
						"reasoning":   "low",
						"description": "Schnelle Antworten",
					},
					"deep": map[string]any{
						"model":       "mock-deep",
						"reasoning":   "high",
						"description": "Tiefe Analyse",
					},
				},
			},
			"rules": []map[string]any{
				{
					"tier":   "fast",
					"match":  `(?i)kurz`,
					"reason": "Kurze Anfrage",
				},
			},
		},
	}
	origCfgBytes, err := json.MarshalIndent(initialCfgObj, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, origCfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	st := newParityStack(t, base, "")
	if err := st.kernel.Configure(nil); err != nil {
		t.Fatalf("kernel.Configure fehlgeschlagen: %v", err)
	}

	// /info zeigt s0lite/router (on) (bundled)
	st.stdout.Reset()
	if code, err := st.cmds.Run(context.Background(), "/info"); err != nil || code != 0 {
		t.Fatalf("/info Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(st.stdout.String(), "s0lite/router (on) (bundled)") {
		t.Fatalf("/info fehlt s0lite/router:\n%s", st.stdout.String())
	}

	// Turn startet über Regel auf "fast", wechselt per switch_model_tier im selben Turn auf "deep".
	if err := st.agent.Turn(context.Background(), "Bitte kurz prüfen"); err != nil {
		t.Fatalf("Turn fehlgeschlagen: %v", err)
	}

	mu.Lock()
	gotPayloads := append([]map[string]any(nil), payloads...)
	mu.Unlock()
	if len(gotPayloads) != 2 {
		t.Fatalf("erwartete 2 LLM-Requests im Multi-Step-Turn, bekam %d", len(gotPayloads))
	}
	if gotPayloads[0]["model"] != "mock-fast" || gotPayloads[0]["reasoning_effort"] != "low" {
		t.Fatalf("Step 1 unerwartet: %#v", gotPayloads[0])
	}
	if gotPayloads[1]["model"] != "mock-deep" || gotPayloads[1]["reasoning_effort"] != "high" || gotPayloads[1]["temperature"] != 0.2 {
		t.Fatalf("Step 2 nach switch_model_tier unerwartet: %#v", gotPayloads[1])
	}

	// Auto-Reset nach Turn-Ende auf resetTier ("fast").
	curAfter, err := extensions.NewModelExtension(st.kernel.Config, st.hooks, st.client, st.ui).Current(context.Background())
	if err != nil {
		t.Fatalf("Current nach Turn Fehler: %v", err)
	}
	if curAfter.Model != "mock-fast" {
		t.Fatalf("erwartete Auto-Reset auf mock-fast, bekam %q", curAfter.Model)
	}

	// Separate Statuszeile über ui.bottom_lines nach StatuslineExtension.
	var above []string
	if res, err := st.hooks.Invoke("ui.bottom_lines", func(c *core.Call) (any, error) { return above, nil }, &above); err != nil {
		t.Fatalf("ui.bottom_lines Fehler: %v", err)
	} else if out, ok := res.([]string); ok && len(out) > len(above) {
		above = out
	}
	if len(above) < 1 {
		t.Fatalf("erwartete mindestens 1 ui.bottom_lines-Zeile (Statusline inkl. Router), bekam %#v", above)
	}
	if !strings.Contains(strings.Join(above, "\n"), "⇄") {
		t.Fatalf("Router-Item ⇄ in ui.bottom_lines erwartet: %#v", above)
	}

	// config.json auf Platte darf durch Routing und switch_model_tier nicht mutiert worden sein.
	afterCfgBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(origCfgBytes, afterCfgBytes) {
		t.Fatalf("config.json wurde unerlaubt verändert:\nvorher:\n%s\nnachher:\n%s", string(origCfgBytes), string(afterCfgBytes))
	}
}
