package voice

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"io"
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
	"github.com/Sternrassler/s0lite/internal/extensions/session"
	"github.com/Sternrassler/s0lite/internal/extensions/tui"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/testutil"
	"github.com/Sternrassler/s0lite/internal/tools"
)

func TestVoiceHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_VOICE_HELPER") != "1" {
		return
	}
	mode := os.Getenv("GO_VOICE_HELPER_MODE")
	switch mode {
	case "clean":
		sigCh := make(chan os.Signal, 1)
		// os/signal fängt SIGINT ab, damit noch finale Bytes geschrieben werden können.
		notifyVoiceSIGINT(sigCh)
		_, _ = os.Stdout.Write(bytes.Repeat([]byte{0x11}, 3600))
		<-sigCh
		_, _ = os.Stdout.Write(bytes.Repeat([]byte{0x22}, 400))
		os.Exit(0)
	case "ignore_sigint":
		sigCh := make(chan os.Signal, 4)
		notifyVoiceSIGINT(sigCh)
		_, _ = os.Stdout.Write(bytes.Repeat([]byte{0x33}, 3600))
		for {
			time.Sleep(50 * time.Millisecond)
		}
	case "crash":
		_, _ = os.Stderr.WriteString("\x1b[31mboom\x07\x1b]52;c;YWJj\x07\n")
		os.Exit(1)
	default:
		os.Exit(2)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type fakeClock struct {
	mu  sync.Mutex
	cur time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{cur: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cur
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.cur = c.cur.Add(d)
	c.mu.Unlock()
}

type controllableTimers struct {
	mu      sync.Mutex
	pollChs []chan time.Time
	maxChs  []chan time.Time
	pollReq chan struct{}
	maxReq  chan struct{}
}

func newControllableTimers() *controllableTimers {
	return &controllableTimers{
		pollReq: make(chan struct{}, 32),
		maxReq:  make(chan struct{}, 8),
	}
}

func (ct *controllableTimers) NewTimer(d time.Duration) (<-chan time.Time, func() bool) {
	ch := make(chan time.Time, 1)
	ct.mu.Lock()
	if d >= 5*time.Second {
		ct.maxChs = append(ct.maxChs, ch)
		ct.mu.Unlock()
		select {
		case ct.maxReq <- struct{}{}:
		default:
		}
	} else {
		ct.pollChs = append(ct.pollChs, ch)
		ct.mu.Unlock()
		select {
		case ct.pollReq <- struct{}{}:
		default:
		}
	}
	return ch, func() bool { return true }
}

func (ct *controllableTimers) reset() {
	ct.mu.Lock()
	ct.pollChs = nil
	ct.maxChs = nil
	ct.mu.Unlock()
}

func (ct *controllableTimers) firePoll(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		ct.mu.Lock()
		if len(ct.pollChs) > 0 {
			ch := ct.pollChs[0]
			ct.pollChs = ct.pollChs[1:]
			ct.mu.Unlock()
			select {
			case ch <- time.Now():
			default:
			}
			return
		}
		ct.mu.Unlock()
		select {
		case <-ct.pollReq:
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatal("kein Poll-Timer registriert")
}

func (ct *controllableTimers) fireMax(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		ct.mu.Lock()
		if len(ct.maxChs) > 0 {
			ch := ct.maxChs[0]
			ct.maxChs = ct.maxChs[1:]
			ct.mu.Unlock()
			select {
			case ch <- time.Now():
			default:
			}
			return
		}
		ct.mu.Unlock()
		select {
		case <-ct.maxReq:
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatal("kein MaxSeconds-Timer registriert")
}

type mockRecorder struct {
	mu       sync.Mutex
	data     []byte
	done     chan struct{}
	err      error
	stopErr  error
	stopHook func(ctx context.Context)
	stopped  atomic.Bool
}

func newMockRecorder(initial []byte) *mockRecorder {
	cp := append([]byte(nil), initial...)
	return &mockRecorder{
		data: cp,
		done: make(chan struct{}),
	}
}

func (m *mockRecorder) Append(b []byte) {
	m.mu.Lock()
	m.data = append(m.data, b...)
	m.mu.Unlock()
}

func (m *mockRecorder) Crash(err error) {
	m.mu.Lock()
	m.err = err
	select {
	case <-m.done:
	default:
		close(m.done)
	}
	m.mu.Unlock()
}

func (m *mockRecorder) Snapshot() []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]byte(nil), m.data...)
}

func (m *mockRecorder) Stop(ctx context.Context) ([]byte, error) {
	m.stopped.Store(true)
	if m.stopHook != nil {
		m.stopHook(ctx)
	}
	m.mu.Lock()
	select {
	case <-m.done:
	default:
		close(m.done)
	}
	cp := append([]byte(nil), m.data...)
	err := m.stopErr
	m.mu.Unlock()
	return cp, err
}

func (m *mockRecorder) Done() <-chan struct{} {
	return m.done
}

func (m *mockRecorder) Err() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.err
}

type voiceTestHarness struct {
	cfg     *core.Config
	hooks   *core.HookRegistry
	cmds    *core.CommandRegistry
	plugins *core.PluginRegistry
	ui      *core.UI
	stdout  *syncBuffer
	stderr  *syncBuffer
	kernel  *core.Kernel
	store   *chat.Store
	ag      *agent.Agent
	inp     *tui.InputExtension
	steer   *session.SteerExtension
	ext     *Extension
}

func setupVoiceHarness(t *testing.T, withPlugin bool) *voiceTestHarness {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Setenv("NO_COLOR", "1")
	t.Setenv("S0LITE_VOICE_URL", "")
	t.Setenv("S0LITE_VOICE_LANGUAGE", "")
	t.Setenv("S0LITE_VOICE_DEVICE", "")
	t.Setenv("S0LITE_VOICE_ENABLED", "")

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	cfg, err := core.NewConfigWithHooks(base, "", hooks)
	if err != nil {
		t.Fatal(err)
	}

	stdout := &syncBuffer{}
	stderr := &syncBuffer{}
	ui := core.NewUI(strings.NewReader(""), stdout, stderr, func() bool { return false })
	ui.IsStdinTTY = func() bool { return false }
	ui.Hooks = hooks

	kernel := core.NewKernel(cfg, hooks, cmds, plugins, ui)
	store := chat.NewStore(cfg, hooks, cmds, ui)
	client := llm.NewClient(cfg, hooks, nil)
	toolsReg := tools.NewRegistry(hooks)
	ag := agent.NewAgent(store, client, toolsReg, hooks, cmds, cfg)
	inp := tui.NewInputExtension(cfg, hooks, cmds, kernel, store, ui)
	steer := session.NewSteerExtension(cfg, hooks, cmds, kernel, store, ag, inp, nil, ui)
	ext := NewExtension(cfg, hooks, kernel, ag, inp, ui)

	if withPlugin {
		plugins.RegisterBundled(store.Plugin())
		plugins.RegisterBundled(ag.Plugin())
		plugins.RegisterBundled(inp.Plugin())
		plugins.RegisterBundled(steer.Plugin())
		plugins.RegisterBundled(ext.Plugin())
		plugins.Load(base, cfg)
	} else {
		store.Register(hooks, cmds)
		ag.Register(hooks, cmds)
		inp.RegisterHooks(hooks)
		kernel.Plugins = nil
		steer.Plugins = nil
		steer.Register(hooks, cmds)
		testutil.InitPlugin(ext.Plugin(), hooks, nil)
	}

	t.Cleanup(func() {
		ext.Stop()
		steer.Stop()
		store.End()
	})

	return &voiceTestHarness{
		cfg:     cfg,
		hooks:   hooks,
		cmds:    cmds,
		plugins: plugins,
		ui:      ui,
		stdout:  stdout,
		stderr:  stderr,
		kernel:  kernel,
		store:   store,
		ag:      ag,
		inp:     inp,
		steer:   steer,
		ext:     ext,
	}
}

func TestVoiceConfigDefaultsEnvOverridesAndValidation(t *testing.T) {
	h := setupVoiceHarness(t, false)

	// 1. Defaults prüfen.
	cfg, err := h.ext.LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig Default Fehler: %v", err)
	}
	if !cfg.Enabled ||
		cfg.URL != "http://127.0.0.1:8178/transcribe" ||
		cfg.Language != "de" ||
		cfg.FFmpeg != "/usr/bin/ffmpeg" ||
		cfg.InputFormat != "pulse" ||
		cfg.Device != "default" ||
		cfg.MaxSeconds != 120 ||
		cfg.PollMs != 650 {
		t.Fatalf("Default-Konfiguration unerwartet: %+v", cfg)
	}

	// 2. config.json Werte unter "voice" lesen.
	if err := h.cfg.Save(map[string]any{
		"voice": map[string]any{
			"enabled":     true,
			"url":         "https://voice.example.local/api",
			"language":    "en",
			"ffmpeg":      "/opt/bin/ffmpeg",
			"inputFormat": "alsa",
			"device":      "hw:1,0",
			"maxSeconds":  45,
			"pollMs":      300,
		},
	}, false); err != nil {
		t.Fatal(err)
	}
	cfg, err = h.ext.LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig aus config.json Fehler: %v", err)
	}
	if !cfg.Enabled || cfg.URL != "https://voice.example.local/api" || cfg.Language != "en" ||
		cfg.FFmpeg != "/opt/bin/ffmpeg" || cfg.InputFormat != "alsa" || cfg.Device != "hw:1,0" ||
		cfg.MaxSeconds != 45 || cfg.PollMs != 300 {
		t.Fatalf("config.json Werte unerwartet: %+v", cfg)
	}

	// 3. Env-Overrides überschreiben config.json deterministisch.
	t.Setenv("S0LITE_VOICE_URL", "http://127.0.0.1:9001/v1")
	t.Setenv("S0LITE_VOICE_LANGUAGE", "fr")
	t.Setenv("S0LITE_VOICE_DEVICE", "mic-usb")
	t.Setenv("S0LITE_VOICE_ENABLED", "on")
	cfg, err = h.ext.LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig mit Env-Overrides Fehler: %v", err)
	}
	if !cfg.Enabled || cfg.URL != "http://127.0.0.1:9001/v1" || cfg.Language != "fr" || cfg.Device != "mic-usb" {
		t.Fatalf("Env-Overrides wurden nicht angewendet: %+v", cfg)
	}

	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"true", true},
		{"1", true},
		{"on", true},
		{"false", false},
		{"0", false},
		{"off", false},
	} {
		t.Setenv("S0LITE_VOICE_ENABLED", tc.raw)
		c, cErr := h.ext.LoadConfig()
		if cErr != nil || c.Enabled != tc.want {
			t.Fatalf("S0LITE_VOICE_ENABLED=%q -> (%v, %v), erwartet (%v, nil)", tc.raw, c.Enabled, cErr, tc.want)
		}
	}
	t.Setenv("S0LITE_VOICE_URL", "")
	t.Setenv("S0LITE_VOICE_LANGUAGE", "")
	t.Setenv("S0LITE_VOICE_DEVICE", "")
	t.Setenv("S0LITE_VOICE_ENABLED", "")

	// 4. Ungültige Konfigurationen starten keine Aufnahme und zeigen bereinigten Hinweis über input.notes.
	var recorderCalls atomic.Int32
	h.ext.NewRecorder = func(_ context.Context, _ Config) (Recorder, error) {
		recorderCalls.Add(1)
		return nil, errors.New("darf nicht gestartet werden")
	}

	invalidCases := []struct {
		name  string
		voice any
		env   map[string]string
	}{
		{name: "bad_scheme", voice: map[string]any{"url": "ftp://127.0.0.1/transcribe\x1b[31m"}},
		{name: "missing_scheme", voice: map[string]any{"url": "127.0.0.1:8178/transcribe"}},
		{name: "bad_enabled", voice: map[string]any{"enabled": "maybe\x1b]52;c;YWJj\x07"}},
		{name: "bad_env_enabled", voice: map[string]any{"enabled": true}, env: map[string]string{"S0LITE_VOICE_ENABLED": "kaputt"}},
		{name: "zero_max_seconds", voice: map[string]any{"maxSeconds": 0}},
		{name: "negative_poll_ms", voice: map[string]any{"pollMs": -10}},
		{name: "non_map_voice", voice: "invalid"},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			sub := setupVoiceHarness(t, false)
			var subCalls atomic.Int32
			sub.ext.NewRecorder = func(_ context.Context, _ Config) (Recorder, error) {
				subCalls.Add(1)
				return nil, errors.New("darf nicht gestartet werden")
			}
			if err := sub.cfg.Save(map[string]any{"voice": tc.voice}, false); err != nil {
				t.Fatal(err)
			}
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if _, cfgErr := sub.ext.LoadConfig(); cfgErr == nil {
				t.Fatalf("LoadConfig hätte für %s einen Fehler liefern müssen", tc.name)
			}
			box := tui.NewBox()
			box.Session = true
			done, _, keyErr := sub.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5"}, 80)
			if keyErr != nil || done {
				t.Fatalf("ProcessKey(F5) bei ungültiger Config = (done=%v, err=%v)", done, keyErr)
			}
			if subCalls.Load() != 0 || recorderCalls.Load() != 0 {
				t.Fatalf("Recorder durfte bei ungültiger Config nicht gestartet werden")
			}
			notes := strings.Join(sub.inp.Notes(), "\n")
			if notes == "" {
				t.Fatal("Fehlerhinweis fehlt in input.notes")
			}
			if strings.Contains(notes, "\x1b") || strings.Contains(notes, "\x07") {
				t.Fatalf("input.notes enthält unbereinigte Steuerzeichen: %q", notes)
			}
		})
	}
}

func TestVoiceStartLivePollingStopF5AndEnterWithGuardAndDraftPrefix(t *testing.T) {
	h := setupVoiceHarness(t, false)
	clk := newFakeClock(time.Unix(1700000000, 0))
	timers := newControllableTimers()
	h.ext.Now = clk.Now
	h.ext.NewTimer = timers.NewTimer

	var beam1Hits atomic.Int32
	var beam3Hits atomic.Int32
	var liveReturnErr atomic.Bool
	liveReturnErr.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/octet-stream" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if r.URL.Query().Get("language") != "de" {
			http.Error(w, "bad lang", http.StatusBadRequest)
			return
		}
		_, _ = io.ReadAll(r.Body)
		switch r.URL.Query().Get("beam") {
		case "1":
			n := beam1Hits.Add(1)
			if liveReturnErr.Load() {
				http.Error(w, "transient", http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"text": fmt.Sprintf("  live\x1b[31m-%d\x07\n", n),
			})
		case "3":
			beam3Hits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"text": "  fertig\x1b]52;c;YWJj\x07\x00 transkribiert\t!  ",
			})
		default:
			http.Error(w, "bad beam", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	if err := h.cfg.Save(map[string]any{
		"voice": map[string]any{"url": srv.URL + "/transcribe"},
	}, false); err != nil {
		t.Fatal(err)
	}
	h.ext.HTTPClient = srv.Client()

	var rec *mockRecorder
	h.ext.NewRecorder = func(_ context.Context, _ Config) (Recorder, error) {
		rec = newMockRecorder(make([]byte, 1000)) // anfangs < 3200 Bytes
		return rec, nil
	}

	// 1. Draft ohne abschließendes Leerzeichen -> prefix = "Hallo "
	box := tui.NewBox()
	box.Session = true
	box.Text = "Hallo"

	done, _, err := h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5"}, 80)
	if err != nil || done {
		t.Fatalf("F5 Start = (done=%v, err=%v)", done, err)
	}
	if notes := strings.Join(h.inp.Notes(), "\n"); !strings.Contains(notes, NoteRecording) {
		t.Fatalf("Live-Statusnotiz fehlt: %q", notes)
	}

	// F5-Key-Repeat während Aufnahme wird konsumiert und ignoriert.
	done, _, err = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5", Repeat: true}, 80)
	if err != nil || done {
		t.Fatalf("F5 Repeat während Aufnahme = (done=%v, err=%v)", done, err)
	}

	// Unter 3200 Bytes kein Live-HTTP-Poll.
	timers.firePoll(t)
	time.Sleep(15 * time.Millisecond)
	if beam1Hits.Load() != 0 {
		t.Fatalf("Bei < 3200 Bytes durfte beam=1 nicht gepollt werden (hits=%d)", beam1Hits.Load())
	}

	// Ab >= 3200 Bytes: erster Poll liefert transienten 503 -> still verworfen.
	rec.Append(make([]byte, 2500))
	timers.firePoll(t)
	testutil.WaitFor(t, 2*time.Second, "erster beam=1 Hit", func() bool { return beam1Hits.Load() >= 1 })
	_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5", Repeat: true}, 80)
	if box.Text != "Hallo" {
		t.Fatalf("Transienter Live-Fehler darf Draft nicht verändern: %q", box.Text)
	}

	// Zweiter Poll liefert bereinigtes Live-Transkript -> box.SetText("Hallo live-2").
	liveReturnErr.Store(false)
	timers.firePoll(t)
	testutil.WaitFor(t, 2*time.Second, "Live-Text im Box-Puffer", func() bool {
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5", Repeat: true}, 80)
		return box.Text == "Hallo live-2"
	})

	// 2. Enter beendet Aufnahme -> NoteFinalizing + beam=3 + Enter-Guard (400 ms).
	done, _, err = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "enter"}, 80)
	if err != nil || done {
		t.Fatalf("Enter zum Beenden der Aufnahme darf nicht direkt absenden: done=%v err=%v", done, err)
	}
	testutil.WaitFor(t, 2*time.Second, "beam=3 Abschluss", func() bool {
		h.ext.mu.Lock()
		st := h.ext.state
		h.ext.mu.Unlock()
		return beam3Hits.Load() == 1 && st == stateIdle
	})
	if !rec.stopped.Load() {
		t.Fatal("Recorder wurde beim Abschluss nicht gestoppt")
	}

	// Innerhalb 400 ms wird Enter konsumiert (kein Auto-Submit).
	clk.Advance(200 * time.Millisecond)
	done, res, err := h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "enter"}, 80)
	if err != nil || done || res != "" {
		t.Fatalf("Enter innerhalb 400ms Enter-Guard = (done=%v, res=%q, err=%v), erwartet blockiert", done, res, err)
	}
	if box.Text != "Hallo fertig transkribiert !" {
		t.Fatalf("Finaler Text unerwartet: %q", box.Text)
	}

	// Nach >= 400 ms sendet Enter normal ab.
	clk.Advance(200 * time.Millisecond)
	done, res, err = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "enter"}, 80)
	if err != nil || !done || res != "Hallo fertig transkribiert !" {
		t.Fatalf("Enter nach 400ms Enter-Guard = (done=%v, res=%q, err=%v)", done, res, err)
	}

	// 3. Stopp per F5 (kein Repeat) und Prefix mit abschließendem Leerzeichen ("Hallo ").
	box2 := tui.NewBox()
	box2.Session = true
	box2.Text = "Hallo "
	_, _, _ = h.inp.ProcessKey(context.Background(), box2, tui.KeyEvent{Name: "f5"}, 80)
	rec.Append(make([]byte, 3200))

	// F5 während Finalisierung wird konsumiert und ignoriert; gleichzeitig Statusnotiz prüfen.
	finalGate := make(chan struct{})
	rec.stopHook = func(_ context.Context) {
		<-finalGate
	}
	_, _, _ = h.inp.ProcessKey(context.Background(), box2, tui.KeyEvent{Name: "f5"}, 80)
	if notes := strings.Join(h.inp.Notes(), "\n"); !strings.Contains(notes, NoteFinalizing) {
		t.Fatalf("Abschluss-Statusnotiz fehlt: %q", notes)
	}
	done, _, err = h.inp.ProcessKey(context.Background(), box2, tui.KeyEvent{Name: "f5"}, 80)
	if err != nil || done {
		t.Fatalf("F5 während Finalisierung hätte ignoriert werden müssen: done=%v err=%v", done, err)
	}
	done, _, err = h.inp.ProcessKey(context.Background(), box2, tui.KeyEvent{Name: "enter"}, 80)
	if err != nil || done {
		t.Fatalf("Enter während Finalisierung hätte ignoriert werden müssen: done=%v err=%v", done, err)
	}
	close(finalGate)
	testutil.WaitFor(t, 2*time.Second, "F5-Finalisierung fertig", func() bool {
		h.ext.mu.Lock()
		st := h.ext.state
		h.ext.mu.Unlock()
		return beam3Hits.Load() == 2 && st == stateIdle
	})
	clk.Advance(500 * time.Millisecond)
	done, res, err = h.inp.ProcessKey(context.Background(), box2, tui.KeyEvent{Name: "enter"}, 80)
	if err != nil || !done || res != "Hallo fertig transkribiert !" {
		t.Fatalf("Prefix mit Leerzeichen nach F5-Stopp = (%v, %q, %v)", done, res, err)
	}
}

func TestVoiceMaxSecondsExpiry(t *testing.T) {
	h := setupVoiceHarness(t, false)
	clk := newFakeClock(time.Unix(1700000000, 0))
	timers := newControllableTimers()
	h.ext.Now = clk.Now
	h.ext.NewTimer = timers.NewTimer

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		_ = json.NewEncoder(w).Encode(map[string]any{"text": "zeitlimit erreicht"})
	}))
	defer srv.Close()

	_ = h.cfg.Save(map[string]any{"voice": map[string]any{"url": srv.URL}}, false)
	h.ext.HTTPClient = srv.Client()
	rec := newMockRecorder(make([]byte, 4000))
	h.ext.NewRecorder = func(_ context.Context, _ Config) (Recorder, error) {
		return rec, nil
	}

	box := tui.NewBox()
	box.Session = true
	_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5"}, 80)

	timers.fireMax(t)
	testutil.WaitFor(t, 2*time.Second, "maxSeconds Finalisierung", func() bool {
		h.ext.mu.Lock()
		st := h.ext.state
		h.ext.mu.Unlock()
		return st == stateIdle && rec.stopped.Load()
	})
	clk.Advance(500 * time.Millisecond)
	done, res, err := h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "enter"}, 80)
	if err != nil || !done || res != "zeitlimit erreicht" {
		t.Fatalf("Ergebnis nach maxSeconds = (%v, %q, %v)", done, res, err)
	}
}

func TestVoiceCancelEscAndCtrlCDuringRecordingAndFinalizing(t *testing.T) {
	for _, tc := range []struct {
		name      string
		phase     string
		cancelKey string
	}{
		{name: "esc_recording", phase: "recording", cancelKey: "esc"},
		{name: "ctrlc_recording", phase: "recording", cancelKey: "ctrl+c"},
		{name: "esc_finalizing", phase: "finalizing", cancelKey: "esc"},
		{name: "ctrlc_finalizing", phase: "finalizing", cancelKey: "ctrl+c"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setupVoiceHarness(t, false)
			timers := newControllableTimers()
			h.ext.NewTimer = timers.NewTimer

			httpStarted := make(chan struct{})
			httpCanceled := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				if r.URL.Query().Get("beam") == "1" {
					_ = json.NewEncoder(w).Encode(map[string]any{"text": "zwischenstand"})
					return
				}
				close(httpStarted)
				<-r.Context().Done()
				close(httpCanceled)
			}))
			defer srv.Close()

			_ = h.cfg.Save(map[string]any{"voice": map[string]any{"url": srv.URL}}, false)
			h.ext.HTTPClient = srv.Client()

			rec := newMockRecorder(make([]byte, 4000))
			h.ext.NewRecorder = func(_ context.Context, _ Config) (Recorder, error) {
				return rec, nil
			}

			box := tui.NewBox()
			box.Session = true
			box.Text = "ursprung"

			_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5"}, 80)
			// Live-Poll ändert Box-Text auf "ursprung zwischenstand"
			timers.firePoll(t)
			testutil.WaitFor(t, 2*time.Second, "Live-Update vor Abbruch", func() bool {
				_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5", Repeat: true}, 80)
				return box.Text == "ursprung zwischenstand"
			})

			if tc.phase == "finalizing" {
				_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "enter"}, 80)
				select {
				case <-httpStarted:
				case <-time.After(2 * time.Second):
					t.Fatal("beam=3 Request nicht gestartet")
				}
			}

			done, _, err := h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: tc.cancelKey}, 80)
			if err != nil || done {
				t.Fatalf("Abbruch mit %s = (done=%v, err=%v), erwartet (false, nil)", tc.cancelKey, done, err)
			}
			if box.Text != "ursprung" {
				t.Fatalf("Draft nicht wiederhergestellt: got %q, erwartet %q", box.Text, "ursprung")
			}
			if notes := h.inp.Notes(); len(notes) != 0 {
				t.Fatalf("Statusnotiz nach Abbruch nicht entfernt: %v", notes)
			}
			testutil.WaitFor(t, 2*time.Second, "Recorder gestoppt nach Abbruch", func() bool {
				return rec.stopped.Load()
			})
			if tc.phase == "finalizing" {
				select {
				case <-httpCanceled:
				case <-time.After(2 * time.Second):
					t.Fatal("laufender HTTP-Request wurde per Context nicht sofort abgebrochen")
				}
			}
		})
	}
}

func TestVoiceErrorsShortAudioEmptyTranscriptCrashAndStopCleanup(t *testing.T) {
	// 1. HTTP-Fehler im finalen Durchlauf (beam=3)
	t.Run("final_http_error", func(t *testing.T) {
		h := setupVoiceHarness(t, false)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "kaputt", http.StatusInternalServerError)
		}))
		defer srv.Close()
		_ = h.cfg.Save(map[string]any{"voice": map[string]any{"url": srv.URL}}, false)
		h.ext.HTTPClient = srv.Client()
		h.ext.NewRecorder = func(_ context.Context, _ Config) (Recorder, error) {
			return newMockRecorder(make([]byte, 4000)), nil
		}

		box := tui.NewBox()
		box.Session = true
		box.Text = "entwurf"
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5"}, 80)
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "enter"}, 80)

		testutil.WaitFor(t, 2*time.Second, "Fehlerhinweis nach HTTP 500", func() bool {
			h.ext.mu.Lock()
			st := h.ext.state
			h.ext.mu.Unlock()
			return st == stateIdle && len(h.inp.Notes()) > 0
		})
		notes := strings.Join(h.inp.Notes(), "\n")
		if !strings.Contains(notes, "HTTP 500") {
			t.Fatalf("HTTP-500-Hinweis unerwartet: %q", notes)
		}
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5", Repeat: true}, 80)
		if box.Text != "entwurf" {
			t.Fatalf("Draft nach HTTP-Fehler nicht wiederhergestellt: %q", box.Text)
		}
	})

	// 1b. Nicht erreichbarer Transkriptionsdienst liefert verständlichen Hinweis ohne rohe Go-Fehlermeldung
	t.Run("network_unreachable", func(t *testing.T) {
		h := setupVoiceHarness(t, false)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		closedURL := srv.URL
		srv.Close()
		_ = h.cfg.Save(map[string]any{"voice": map[string]any{"url": closedURL}}, false)
		h.ext.NewRecorder = func(_ context.Context, _ Config) (Recorder, error) {
			return newMockRecorder(make([]byte, 4000)), nil
		}

		box := tui.NewBox()
		box.Session = true
		box.Text = "netz-draft"
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5"}, 80)
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "enter"}, 80)

		testutil.WaitFor(t, 2*time.Second, "Netzwerkfehler-Hinweis", func() bool {
			h.ext.mu.Lock()
			st := h.ext.state
			h.ext.mu.Unlock()
			return st == stateIdle && len(h.inp.Notes()) > 0
		})
		notes := strings.Join(h.inp.Notes(), "\n")
		if !strings.Contains(notes, "Transkriptionsdienst nicht erreichbar") || !strings.Contains(notes, "voice.url") {
			t.Fatalf("Netzwerk-Hinweis unerwartet: %q", notes)
		}
		if strings.Contains(notes, "dial tcp") || strings.Contains(notes, "Post ") {
			t.Fatalf("Netzwerk-Hinweis enthält rohe Go-Fehlermeldung: %q", notes)
		}
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5", Repeat: true}, 80)
		if box.Text != "netz-draft" {
			t.Fatalf("Draft nach Netzwerkfehler nicht wiederhergestellt: %q", box.Text)
		}
	})

	// 2. Zu kurzes Audio (< 3200 Bytes)
	t.Run("short_audio", func(t *testing.T) {
		h := setupVoiceHarness(t, false)
		h.ext.NewRecorder = func(_ context.Context, _ Config) (Recorder, error) {
			return newMockRecorder(make([]byte, 1000)), nil
		}
		box := tui.NewBox()
		box.Session = true
		box.Text = "kurz-draft"
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5"}, 80)
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "enter"}, 80)

		testutil.WaitFor(t, 2*time.Second, "Hinweis bei zu kurzem Audio", func() bool {
			h.ext.mu.Lock()
			st := h.ext.state
			h.ext.mu.Unlock()
			return st == stateIdle && len(h.inp.Notes()) > 0
		})
		notes := strings.Join(h.inp.Notes(), "\n")
		if !strings.Contains(notes, "Aufnahme zu kurz") || !strings.Contains(notes, "länger sprechen") {
			t.Fatalf("Kurz-Audio-Hinweis unerwartet: %q", notes)
		}
		if strings.Contains(notes, "3200 Bytes") {
			t.Fatalf("Kurz-Audio-Hinweis soll keine technische Byte-Angabe enthalten: %q", notes)
		}
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5", Repeat: true}, 80)
		if box.Text != "kurz-draft" {
			t.Fatalf("Draft nach kurzem Audio nicht wiederhergestellt: %q", box.Text)
		}
	})

	// 3. Leerer bereinigter Text nach Steuerzeichenentfernung
	t.Run("empty_sanitized_text", func(t *testing.T) {
		h := setupVoiceHarness(t, false)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"text": "\x1b[31m\x07\n\t \x00"})
		}))
		defer srv.Close()
		_ = h.cfg.Save(map[string]any{"voice": map[string]any{"url": srv.URL}}, false)
		h.ext.HTTPClient = srv.Client()
		h.ext.NewRecorder = func(_ context.Context, _ Config) (Recorder, error) {
			return newMockRecorder(make([]byte, 4000)), nil
		}

		box := tui.NewBox()
		box.Session = true
		box.Text = "leer-draft"
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5"}, 80)
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "enter"}, 80)

		testutil.WaitFor(t, 2*time.Second, "Hinweis bei leerem Transkript", func() bool {
			h.ext.mu.Lock()
			st := h.ext.state
			h.ext.mu.Unlock()
			return st == stateIdle && len(h.inp.Notes()) > 0
		})
		notes := strings.Join(h.inp.Notes(), "\n")
		if !strings.Contains(notes, "Keine Sprache erkannt") || !strings.Contains(notes, "sprechen") {
			t.Fatalf("Leer-Transkript-Hinweis unerwartet: %q", notes)
		}
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5", Repeat: true}, 80)
		if box.Text != "leer-draft" {
			t.Fatalf("Draft nach leerem Transkript nicht wiederhergestellt: %q", box.Text)
		}
	})

	// 4. Fehlender Recorder (Start-Fehler) und abgestürzter Recorder
	t.Run("missing_and_crashed_recorder", func(t *testing.T) {
		h := setupVoiceHarness(t, false)
		_ = h.cfg.Save(map[string]any{"voice": map[string]any{"ffmpeg": "/nonexistent/ffmpeg-binary"}}, false)

		box := tui.NewBox()
		box.Session = true
		box.Text = "bleibt"
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5"}, 80)
		missingNotes := strings.Join(h.inp.Notes(), "\n")
		if box.Text != "bleibt" || !strings.Contains(missingNotes, "ffmpeg") || !strings.Contains(missingNotes, "voice.ffmpeg") {
			t.Fatalf("Fehlendes ffmpeg muss Draft bewahren und Hinweis zeigen: text=%q notes=%q", box.Text, missingNotes)
		}

		_ = h.cfg.Save(map[string]any{"voice": map[string]any{}}, false)
		rec := newMockRecorder(make([]byte, 4000))
		h.ext.NewRecorder = func(_ context.Context, _ Config) (Recorder, error) {
			return rec, nil
		}
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5"}, 80)
		rec.Crash(errors.New("abgestürzt\x1b]52;c;YWJj\x07"))

		testutil.WaitFor(t, 2*time.Second, "Hinweis nach Recorder-Absturz", func() bool {
			notes := strings.Join(h.inp.Notes(), "\n")
			return strings.Contains(notes, "abgestürzt")
		})
		notes := strings.Join(h.inp.Notes(), "\n")
		if strings.Contains(notes, "\x1b") || strings.Contains(notes, "\x07") {
			t.Fatalf("Absturz-Hinweis unbereinigt: %q", notes)
		}
	})

	// 5. Stop()-Cleanup beendet laufende Aufnahme und Goroutinen sauber
	t.Run("stop_cleanup", func(t *testing.T) {
		h := setupVoiceHarness(t, false)
		rec := newMockRecorder(make([]byte, 4000))
		h.ext.NewRecorder = func(_ context.Context, _ Config) (Recorder, error) {
			return rec, nil
		}
		box := tui.NewBox()
		box.Session = true
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5"}, 80)
		h.ext.Stop()
		if !rec.stopped.Load() {
			t.Fatal("Stop() muss laufenden Recorder beenden")
		}
	})
}

func TestVoiceContextGuardsAndDeactivation(t *testing.T) {
	// 1. KeysOnly-Dialoge und Nicht-Session-Boxen bleiben unberührt.
	h := setupVoiceHarness(t, true)
	var recStarted atomic.Int32
	h.ext.NewRecorder = func(_ context.Context, _ Config) (Recorder, error) {
		recStarted.Add(1)
		return newMockRecorder(nil), nil
	}

	dlg := tui.NewBox()
	dlg.Session = true
	dlg.KeysOnly = true
	_, _, _ = h.inp.ProcessKey(context.Background(), dlg, tui.KeyEvent{Name: "f5"}, 80)
	if recStarted.Load() != 0 {
		t.Fatal("KeysOnly-Dialog darf keine Aufnahme starten")
	}

	nonSess := tui.NewBox()
	nonSess.Session = false
	_, _, _ = h.inp.ProcessKey(context.Background(), nonSess, tui.KeyEvent{Name: "f5"}, 80)
	if recStarted.Load() != 0 {
		t.Fatal("Nicht-Session-Box darf keine Aufnahme starten")
	}

	// 2. Laufender Turn (Agent.Idle()==false bzw. Kernel.Busy()==true) lässt F5 an steer durch.
	h.steer.EnqueueQueued("queued-item")
	sessBox := tui.NewBox()
	sessBox.Session = true

	// Kernel.Busy() == true
	entered := make(chan struct{})
	release := make(chan struct{})
	go func() {
		_ = h.kernel.WithTurn(context.Background(), func(_ context.Context) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	_, _, _ = h.inp.ProcessKey(context.Background(), sessBox, tui.KeyEvent{Name: "f5"}, 80)
	close(release)
	if recStarted.Load() != 0 {
		t.Fatal("Bei Kernel.Busy()==true darf Voice nicht starten")
	}
	if sessBox.Text != "queued-item" {
		t.Fatalf("Bei laufendem Turn hätte F5 an steer (Queued recall) gehen müssen, got %q", sessBox.Text)
	}

	// Agent.Idle() == false
	sessBox.Text = ""
	h.steer.EnqueueQueued("agent-busy-queued")
	agEntered := make(chan struct{})
	agRelease := make(chan struct{})
	go func() {
		_ = h.ag.Work("turn", func() error {
			close(agEntered)
			<-agRelease
			return nil
		})
	}()
	<-agEntered
	_, _, _ = h.inp.ProcessKey(context.Background(), sessBox, tui.KeyEvent{Name: "f5"}, 80)
	close(agRelease)
	if recStarted.Load() != 0 {
		t.Fatal("Bei !Agent.Idle() darf Voice nicht starten")
	}
	if sessBox.Text != "agent-busy-queued" {
		t.Fatalf("Bei !Agent.Idle() hätte F5 an steer gehen müssen, got %q", sessBox.Text)
	}

	// 3. voice.enabled=false (Config & Env) lässt F5 unberührt und an steer durch.
	sessBox.Text = ""
	h.steer.EnqueueQueued("cfg-disabled")
	_ = h.cfg.Save(map[string]any{"voice": map[string]any{"enabled": false}}, false)
	_, _, _ = h.inp.ProcessKey(context.Background(), sessBox, tui.KeyEvent{Name: "f5"}, 80)
	if recStarted.Load() != 0 || sessBox.Text != "cfg-disabled" {
		t.Fatalf("Bei voice.enabled=false hätte steer F5 übernehmen müssen: rec=%d text=%q", recStarted.Load(), sessBox.Text)
	}

	_ = h.cfg.Save(map[string]any{"voice": map[string]any{"enabled": true}}, false)
	t.Setenv("S0LITE_VOICE_ENABLED", "off")
	sessBox.Text = ""
	h.steer.EnqueueQueued("env-disabled")
	_, _, _ = h.inp.ProcessKey(context.Background(), sessBox, tui.KeyEvent{Name: "f5"}, 80)
	if recStarted.Load() != 0 || sessBox.Text != "env-disabled" {
		t.Fatalf("Bei S0LITE_VOICE_ENABLED=off hätte steer F5 übernehmen müssen: rec=%d text=%q", recStarted.Load(), sessBox.Text)
	}
	t.Setenv("S0LITE_VOICE_ENABLED", "")

	// 4. /plugins off s0lite/voice deaktiviert Voice.
	if err := h.cfg.Save(map[string]any{"plugins": map[string]any{PluginName: false}}, true); err != nil {
		t.Fatal(err)
	}
	h.plugins.Load(h.cfg.Cwd, h.cfg)
	sessBox.Text = ""
	h.steer.EnqueueQueued("plugin-off")
	_, _, _ = h.inp.ProcessKey(context.Background(), sessBox, tui.KeyEvent{Name: "f5"}, 80)
	if recStarted.Load() != 0 || sessBox.Text != "plugin-off" {
		t.Fatalf("Bei deaktiviertem Plugin s0lite/voice hätte steer F5 übernehmen müssen: rec=%d text=%q", recStarted.Load(), sessBox.Text)
	}
}
