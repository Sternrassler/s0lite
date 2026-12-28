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
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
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
	inp     *extensions.InputExtension
	steer   *extensions.SteerExtension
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
	inp := extensions.NewInputExtension(cfg, hooks, cmds, kernel, store, ui)
	steer := extensions.NewSteerExtension(cfg, hooks, cmds, kernel, store, ag, inp, nil, ui)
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

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("Timeout beim Warten auf %s", desc)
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
			box := extensions.NewBox()
			box.Session = true
			done, _, keyErr := sub.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5"}, 80)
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
	box := extensions.NewBox()
	box.Session = true
	box.Text = "Hallo"

	done, _, err := h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5"}, 80)
	if err != nil || done {
		t.Fatalf("F5 Start = (done=%v, err=%v)", done, err)
	}
	if notes := strings.Join(h.inp.Notes(), "\n"); !strings.Contains(notes, NoteRecording) {
		t.Fatalf("Live-Statusnotiz fehlt: %q", notes)
	}

	// F5-Key-Repeat während Aufnahme wird konsumiert und ignoriert.
	done, _, err = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5", Repeat: true}, 80)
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
	waitForCondition(t, 2*time.Second, "erster beam=1 Hit", func() bool { return beam1Hits.Load() >= 1 })
	_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5", Repeat: true}, 80)
	if box.Text != "Hallo" {
		t.Fatalf("Transienter Live-Fehler darf Draft nicht verändern: %q", box.Text)
	}

	// Zweiter Poll liefert bereinigtes Live-Transkript -> box.SetText("Hallo live-2").
	liveReturnErr.Store(false)
	timers.firePoll(t)
	waitForCondition(t, 2*time.Second, "Live-Text im Box-Puffer", func() bool {
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5", Repeat: true}, 80)
		return box.Text == "Hallo live-2"
	})

	// 2. Enter beendet Aufnahme -> NoteFinalizing + beam=3 + Enter-Guard (400 ms).
	done, _, err = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "enter"}, 80)
	if err != nil || done {
		t.Fatalf("Enter zum Beenden der Aufnahme darf nicht direkt absenden: done=%v err=%v", done, err)
	}
	waitForCondition(t, 2*time.Second, "beam=3 Abschluss", func() bool {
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
	done, res, err := h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "enter"}, 80)
	if err != nil || done || res != "" {
		t.Fatalf("Enter innerhalb 400ms Enter-Guard = (done=%v, res=%q, err=%v), erwartet blockiert", done, res, err)
	}
	if box.Text != "Hallo fertig transkribiert !" {
		t.Fatalf("Finaler Text unerwartet: %q", box.Text)
	}

	// Nach >= 400 ms sendet Enter normal ab.
	clk.Advance(200 * time.Millisecond)
	done, res, err = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "enter"}, 80)
	if err != nil || !done || res != "Hallo fertig transkribiert !" {
		t.Fatalf("Enter nach 400ms Enter-Guard = (done=%v, res=%q, err=%v)", done, res, err)
	}

	// 3. Stopp per F5 (kein Repeat) und Prefix mit abschließendem Leerzeichen ("Hallo ").
	box2 := extensions.NewBox()
	box2.Session = true
	box2.Text = "Hallo "
	_, _, _ = h.inp.ProcessKey(context.Background(), box2, extensions.KeyEvent{Name: "f5"}, 80)
	rec.Append(make([]byte, 3200))

	// F5 während Finalisierung wird konsumiert und ignoriert; gleichzeitig Statusnotiz prüfen.
	finalGate := make(chan struct{})
	rec.stopHook = func(_ context.Context) {
		<-finalGate
	}
	_, _, _ = h.inp.ProcessKey(context.Background(), box2, extensions.KeyEvent{Name: "f5"}, 80)
	if notes := strings.Join(h.inp.Notes(), "\n"); !strings.Contains(notes, NoteFinalizing) {
		t.Fatalf("Abschluss-Statusnotiz fehlt: %q", notes)
	}
	done, _, err = h.inp.ProcessKey(context.Background(), box2, extensions.KeyEvent{Name: "f5"}, 80)
	if err != nil || done {
		t.Fatalf("F5 während Finalisierung hätte ignoriert werden müssen: done=%v err=%v", done, err)
	}
	done, _, err = h.inp.ProcessKey(context.Background(), box2, extensions.KeyEvent{Name: "enter"}, 80)
	if err != nil || done {
		t.Fatalf("Enter während Finalisierung hätte ignoriert werden müssen: done=%v err=%v", done, err)
	}
	close(finalGate)
	waitForCondition(t, 2*time.Second, "F5-Finalisierung fertig", func() bool {
		h.ext.mu.Lock()
		st := h.ext.state
		h.ext.mu.Unlock()
		return beam3Hits.Load() == 2 && st == stateIdle
	})
	clk.Advance(500 * time.Millisecond)
	done, res, err = h.inp.ProcessKey(context.Background(), box2, extensions.KeyEvent{Name: "enter"}, 80)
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

	box := extensions.NewBox()
	box.Session = true
	_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5"}, 80)

	timers.fireMax(t)
	waitForCondition(t, 2*time.Second, "maxSeconds Finalisierung", func() bool {
		h.ext.mu.Lock()
		st := h.ext.state
		h.ext.mu.Unlock()
		return st == stateIdle && rec.stopped.Load()
	})
	clk.Advance(500 * time.Millisecond)
	done, res, err := h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "enter"}, 80)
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

			box := extensions.NewBox()
			box.Session = true
			box.Text = "ursprung"

			_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5"}, 80)
			// Live-Poll ändert Box-Text auf "ursprung zwischenstand"
			timers.firePoll(t)
			waitForCondition(t, 2*time.Second, "Live-Update vor Abbruch", func() bool {
				_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5", Repeat: true}, 80)
				return box.Text == "ursprung zwischenstand"
			})

			if tc.phase == "finalizing" {
				_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "enter"}, 80)
				select {
				case <-httpStarted:
				case <-time.After(2 * time.Second):
					t.Fatal("beam=3 Request nicht gestartet")
				}
			}

			done, _, err := h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: tc.cancelKey}, 80)
			if err != nil || done {
				t.Fatalf("Abbruch mit %s = (done=%v, err=%v), erwartet (false, nil)", tc.cancelKey, done, err)
			}
			if box.Text != "ursprung" {
				t.Fatalf("Draft nicht wiederhergestellt: got %q, erwartet %q", box.Text, "ursprung")
			}
			if notes := h.inp.Notes(); len(notes) != 0 {
				t.Fatalf("Statusnotiz nach Abbruch nicht entfernt: %v", notes)
			}
			waitForCondition(t, 2*time.Second, "Recorder gestoppt nach Abbruch", func() bool {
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

		box := extensions.NewBox()
		box.Session = true
		box.Text = "entwurf"
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5"}, 80)
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "enter"}, 80)

		waitForCondition(t, 2*time.Second, "Fehlerhinweis nach HTTP 500", func() bool {
			h.ext.mu.Lock()
			st := h.ext.state
			h.ext.mu.Unlock()
			return st == stateIdle && len(h.inp.Notes()) > 0
		})
		notes := strings.Join(h.inp.Notes(), "\n")
		if !strings.Contains(notes, "HTTP 500") {
			t.Fatalf("HTTP-500-Hinweis unerwartet: %q", notes)
		}
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5", Repeat: true}, 80)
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

		box := extensions.NewBox()
		box.Session = true
		box.Text = "netz-draft"
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5"}, 80)
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "enter"}, 80)

		waitForCondition(t, 2*time.Second, "Netzwerkfehler-Hinweis", func() bool {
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
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5", Repeat: true}, 80)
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
		box := extensions.NewBox()
		box.Session = true
		box.Text = "kurz-draft"
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5"}, 80)
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "enter"}, 80)

		waitForCondition(t, 2*time.Second, "Hinweis bei zu kurzem Audio", func() bool {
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
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5", Repeat: true}, 80)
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

		box := extensions.NewBox()
		box.Session = true
		box.Text = "leer-draft"
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5"}, 80)
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "enter"}, 80)

		waitForCondition(t, 2*time.Second, "Hinweis bei leerem Transkript", func() bool {
			h.ext.mu.Lock()
			st := h.ext.state
			h.ext.mu.Unlock()
			return st == stateIdle && len(h.inp.Notes()) > 0
		})
		notes := strings.Join(h.inp.Notes(), "\n")
		if !strings.Contains(notes, "Keine Sprache erkannt") || !strings.Contains(notes, "sprechen") {
			t.Fatalf("Leer-Transkript-Hinweis unerwartet: %q", notes)
		}
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5", Repeat: true}, 80)
		if box.Text != "leer-draft" {
			t.Fatalf("Draft nach leerem Transkript nicht wiederhergestellt: %q", box.Text)
		}
	})

	// 4. Fehlender Recorder (Start-Fehler) und abgestürzter Recorder
	t.Run("missing_and_crashed_recorder", func(t *testing.T) {
		h := setupVoiceHarness(t, false)
		_ = h.cfg.Save(map[string]any{"voice": map[string]any{"ffmpeg": "/nonexistent/ffmpeg-binary"}}, false)

		box := extensions.NewBox()
		box.Session = true
		box.Text = "bleibt"
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5"}, 80)
		missingNotes := strings.Join(h.inp.Notes(), "\n")
		if box.Text != "bleibt" || !strings.Contains(missingNotes, "ffmpeg") || !strings.Contains(missingNotes, "voice.ffmpeg") {
			t.Fatalf("Fehlendes ffmpeg muss Draft bewahren und Hinweis zeigen: text=%q notes=%q", box.Text, missingNotes)
		}

		_ = h.cfg.Save(map[string]any{"voice": map[string]any{}}, false)
		rec := newMockRecorder(make([]byte, 4000))
		h.ext.NewRecorder = func(_ context.Context, _ Config) (Recorder, error) {
			return rec, nil
		}
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5"}, 80)
		rec.Crash(errors.New("abgestürzt\x1b]52;c;YWJj\x07"))

		waitForCondition(t, 2*time.Second, "Hinweis nach Recorder-Absturz", func() bool {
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
		box := extensions.NewBox()
		box.Session = true
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5"}, 80)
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

	dlg := extensions.NewBox()
	dlg.Session = true
	dlg.KeysOnly = true
	_, _, _ = h.inp.ProcessKey(context.Background(), dlg, extensions.KeyEvent{Name: "f5"}, 80)
	if recStarted.Load() != 0 {
		t.Fatal("KeysOnly-Dialog darf keine Aufnahme starten")
	}

	nonSess := extensions.NewBox()
	nonSess.Session = false
	_, _, _ = h.inp.ProcessKey(context.Background(), nonSess, extensions.KeyEvent{Name: "f5"}, 80)
	if recStarted.Load() != 0 {
		t.Fatal("Nicht-Session-Box darf keine Aufnahme starten")
	}

	// 2. Laufender Turn (Agent.Idle()==false bzw. Kernel.Busy()==true) lässt F5 an steer durch.
	h.steer.EnqueueQueued("queued-item")
	sessBox := extensions.NewBox()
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
	_, _, _ = h.inp.ProcessKey(context.Background(), sessBox, extensions.KeyEvent{Name: "f5"}, 80)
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
	_, _, _ = h.inp.ProcessKey(context.Background(), sessBox, extensions.KeyEvent{Name: "f5"}, 80)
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
	_, _, _ = h.inp.ProcessKey(context.Background(), sessBox, extensions.KeyEvent{Name: "f5"}, 80)
	if recStarted.Load() != 0 || sessBox.Text != "cfg-disabled" {
		t.Fatalf("Bei voice.enabled=false hätte steer F5 übernehmen müssen: rec=%d text=%q", recStarted.Load(), sessBox.Text)
	}

	_ = h.cfg.Save(map[string]any{"voice": map[string]any{"enabled": true}}, false)
	t.Setenv("S0LITE_VOICE_ENABLED", "off")
	sessBox.Text = ""
	h.steer.EnqueueQueued("env-disabled")
	_, _, _ = h.inp.ProcessKey(context.Background(), sessBox, extensions.KeyEvent{Name: "f5"}, 80)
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
	_, _, _ = h.inp.ProcessKey(context.Background(), sessBox, extensions.KeyEvent{Name: "f5"}, 80)
	if recStarted.Load() != 0 || sessBox.Text != "plugin-off" {
		t.Fatalf("Bei deaktiviertem Plugin s0lite/voice hätte steer F5 übernehmen müssen: rec=%d text=%q", recStarted.Load(), sessBox.Text)
	}
}

func TestVoiceFFmpegRecorderRealProcessSIGINTAndSIGKILLFallback(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(t.TempDir(), "fake-ffmpeg.sh")
	script := fmt.Sprintf("#!/bin/sh\nexec %q -test.run=^TestVoiceHelperProcess$ -- \"$@\"\n", exe)
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GO_WANT_VOICE_HELPER", "1")
	baseCfg := Config{
		Enabled:     true,
		URL:         DefaultURL,
		Language:    DefaultLanguage,
		FFmpeg:      wrapper,
		InputFormat: "pulse",
		Device:      "default",
		MaxSeconds:  10,
		PollMs:      100,
	}

	// 1. Sauberes Stop per SIGINT inkl. geflushter Abschlussbytes.
	t.Setenv("GO_VOICE_HELPER_MODE", "clean")
	recClean, err := startFFmpegRecorder(baseCfg, 1500*time.Millisecond)
	if err != nil {
		t.Fatalf("startFFmpegRecorder(clean) Fehler: %v", err)
	}
	waitForCondition(t, 2*time.Second, "Initial-PCM von Helper", func() bool {
		return len(recClean.Snapshot()) >= 3600
	})
	pcm, err := recClean.Stop(context.Background())
	if err != nil {
		t.Fatalf("Stop(clean) Fehler: %v", err)
	}
	if len(pcm) != 4000 {
		t.Fatalf("Stop(clean) PCM-Länge = %d, erwartet 4000", len(pcm))
	}

	// 2. SIGKILL-Fallback wenn SIGINT ignoriert wird.
	t.Setenv("GO_VOICE_HELPER_MODE", "ignore_sigint")
	recKill, err := startFFmpegRecorder(baseCfg, 40*time.Millisecond)
	if err != nil {
		t.Fatalf("startFFmpegRecorder(ignore_sigint) Fehler: %v", err)
	}
	waitForCondition(t, 2*time.Second, "PCM vor SIGKILL-Fallback", func() bool {
		return len(recKill.Snapshot()) >= 3600
	})
	pcmKill, err := recKill.Stop(context.Background())
	if err != nil {
		t.Fatalf("Stop(ignore_sigint) Fehler: %v", err)
	}
	if len(pcmKill) < 3600 {
		t.Fatalf("Stop(ignore_sigint) PCM-Länge = %d, erwartet >= 3600", len(pcmKill))
	}

	// 3. Absturz mit ANSI-Sequenzen in stderr liefert bereinigten Fehler.
	t.Setenv("GO_VOICE_HELPER_MODE", "crash")
	recCrash, err := startFFmpegRecorder(baseCfg, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("startFFmpegRecorder(crash) Fehler: %v", err)
	}
	select {
	case <-recCrash.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("crashed recorder beendete nicht rechtzeitig")
	}
	if recCrash.Err() == nil {
		t.Fatal("crashed recorder hätte Fehler melden müssen")
	}
	if strings.Contains(recCrash.Err().Error(), "\x1b") || !strings.Contains(recCrash.Err().Error(), "boom") {
		t.Fatalf("Fehler des abgestürzten Recorders unerwartet: %q", recCrash.Err().Error())
	}
}

func TestVoiceEndToEndInputRunWithPipeAndSteerPriority(t *testing.T) {
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()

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

	var liveCount atomic.Int32
	var finalCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		if r.URL.Query().Get("beam") == "1" {
			liveCount.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"text": "live wort"})
			return
		}
		finalCount.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"text": "fertiger text"})
	}))
	defer srv.Close()

	if err := cfg.Save(map[string]any{
		"voice": map[string]any{"url": srv.URL, "pollMs": 20},
	}, false); err != nil {
		t.Fatal(err)
	}

	out := &syncBuffer{}
	ui := core.NewUI(pr, out, io.Discard, func() bool { return true })
	ui.IsStdinTTY = func() bool { return true }
	ui.Hooks = hooks

	kernel := core.NewKernel(cfg, hooks, cmds, plugins, ui)
	store := chat.NewStore(cfg, hooks, cmds, ui)
	ag := agent.NewAgent(store, llm.NewClient(cfg, hooks, nil), tools.NewRegistry(hooks), hooks, cmds, cfg)
	inp := extensions.NewInputExtension(cfg, hooks, cmds, kernel, store, ui)
	steer := extensions.NewSteerExtension(cfg, hooks, cmds, kernel, store, ag, inp, nil, ui)
	ext := NewExtension(cfg, hooks, kernel, ag, inp, ui)
	ext.HTTPClient = srv.Client()

	clk := newFakeClock(time.Unix(1700000000, 0))
	ext.Now = clk.Now
	ext.NewRecorder = func(_ context.Context, _ Config) (Recorder, error) {
		return newMockRecorder(make([]byte, 4000)), nil
	}

	plugins.RegisterBundled(store.Plugin())
	plugins.RegisterBundled(ag.Plugin())
	plugins.RegisterBundled(inp.Plugin())
	plugins.RegisterBundled(steer.Plugin())
	plugins.RegisterBundled(ext.Plugin())
	plugins.Load(base, cfg)
	t.Cleanup(func() {
		ext.Stop()
		steer.Stop()
		store.End()
	})

	// Auch wenn steer etwas in Queued hat, hat s0lite/voice Vorrang auf F5.
	steer.EnqueueQueued("darf-nicht-recallen")

	box := extensions.NewBox()
	box.Session = true

	runResCh := make(chan string, 1)
	runErrCh := make(chan error, 1)
	go func() {
		res, runErr := inp.Run(context.Background(), box)
		runResCh <- res
		runErrCh <- runErr
	}()

	// Entwurf "Notiz" tippen, dann F5 senden -> Live-Note + Live-Transkript.
	_, _ = io.WriteString(pw, "Notiz\x1b[15~")
	waitForCondition(t, 2*time.Second, "Live-Transkript im Render-Output", func() bool {
		return liveCount.Load() >= 1 && strings.Contains(out.String(), "Notiz live wort")
	})

	// Kitty F5 Repeat (:2) und Release (:3) stören die Aufnahme nicht.
	_, _ = io.WriteString(pw, "\x1b[15;1:2~\x1b[15;1:3~")
	time.Sleep(20 * time.Millisecond)

	// Enter beendet Aufnahme -> final text erscheint, ohne direkt abzusenden.
	_, _ = io.WriteString(pw, "\r")
	waitForCondition(t, 2*time.Second, "Final-Text im Render-Output", func() bool {
		return finalCount.Load() == 1 && strings.Contains(out.String(), "Notiz fertiger text")
	})

	// Enter innerhalb 400ms wird durch Enter-Guard blockiert.
	clk.Advance(100 * time.Millisecond)
	_, _ = io.WriteString(pw, "\r")
	time.Sleep(30 * time.Millisecond)
	select {
	case unexpected := <-runResCh:
		t.Fatalf("Enter-Guard hätte direktes Absenden blockieren müssen, bekam %q", unexpected)
	default:
	}

	// Nach >400ms sendet Enter ab.
	clk.Advance(400 * time.Millisecond)
	_, _ = io.WriteString(pw, "\r")
	select {
	case runErr := <-runErrCh:
		if runErr != nil {
			t.Fatalf("InputExtension.Run Fehler: %v", runErr)
		}
		got := <-runResCh
		if got != "Notiz fertiger text" {
			t.Fatalf("Abgesendeter Text = %q, erwartet %q", got, "Notiz fertiger text")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("InputExtension.Run endete nach Enter nicht rechtzeitig")
	}
	if !slices.Equal(steer.Queued(), []string{"darf-nicht-recallen"}) {
		t.Fatalf("steer.Queued wurde unerwartet verändert: %v", steer.Queued())
	}
}

func notifyVoiceSIGINT(ch chan<- os.Signal) {
	signal.Notify(ch, syscall.SIGINT)
}

func TestVoiceErrorNoteLifecycle(t *testing.T) {
	h := setupVoiceHarness(t, false)
	clk := newFakeClock(time.Unix(1700000000, 0))
	h.ext.Now = clk.Now
	h.ext.ErrorNoteTTL = 5 * time.Second
	h.ext.NewRecorder = func(_ context.Context, _ Config) (Recorder, error) {
		return newMockRecorder(make([]byte, 1000)), nil
	}

	triggerShortError := func(box *extensions.Box) {
		t.Helper()
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5"}, 80)
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "enter"}, 80)
		waitForCondition(t, 2*time.Second, "Fehlerhinweis gesetzt", func() bool {
			h.ext.mu.Lock()
			st := h.ext.state
			h.ext.mu.Unlock()
			return st == stateIdle && len(h.inp.Notes()) > 0
		})
	}

	// 1. Esc im Leerlauf verwirft den Fehlerhinweis.
	box := extensions.NewBox()
	box.Session = true
	box.Text = "text"
	triggerShortError(box)
	done, _, err := h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "esc"}, 80)
	if err != nil || done {
		t.Fatalf("Esc zum Schließen des Hinweises = (done=%v, err=%v)", done, err)
	}
	if notes := h.inp.Notes(); len(notes) != 0 {
		t.Fatalf("Fehlerhinweis nach Esc nicht gelöscht: %v", notes)
	}

	// 2. Nächste Texteingabe löscht den Fehlerhinweis ohne die Taste zu schlucken.
	triggerShortError(box)
	done, _, err = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "char", Rune: '!'}, 80)
	if err != nil || done {
		t.Fatalf("Tippen bei Fehlerhinweis = (done=%v, err=%v)", done, err)
	}
	if box.Text != "text!" {
		t.Fatalf("Eingabezeichen wurde verschluckt: got %q, erwartet %q", box.Text, "text!")
	}
	if notes := h.inp.Notes(); len(notes) != 0 {
		t.Fatalf("Fehlerhinweis nach Texteingabe nicht gelöscht: %v", notes)
	}

	// 3. Absenden per Enter löscht den Fehlerhinweis ohne Enter zu blockieren.
	triggerShortError(box)
	done, res, err := h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "enter"}, 80)
	if err != nil || !done || res != "text!" {
		t.Fatalf("Enter bei Fehlerhinweis = (done=%v, res=%q, err=%v)", done, res, err)
	}
	if notes := h.inp.Notes(); len(notes) != 0 {
		t.Fatalf("Fehlerhinweis nach Enter-Submit nicht gelöscht: %v", notes)
	}

	// 4. Zeitlicher Ablauf (TTL) blendet den Fehlerhinweis automatisch aus.
	triggerShortError(box)
	clk.Advance(4 * time.Second)
	if len(h.inp.Notes()) == 0 {
		t.Fatal("Fehlerhinweis darf vor Ablauf der TTL nicht verschwinden")
	}
	clk.Advance(1 * time.Second)
	if notes := h.inp.Notes(); len(notes) != 0 {
		t.Fatalf("Fehlerhinweis nach Ablauf der TTL noch sichtbar: %v", notes)
	}

	// 5. Konfigurationsfehler-Hinweis verschwindet automatisch, sobald Konfiguration korrigiert wurde.
	if err := h.cfg.Save(map[string]any{"voice": map[string]any{"url": "ftp://invalid"}}, false); err != nil {
		t.Fatal(err)
	}
	_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5"}, 80)
	if notes := strings.Join(h.inp.Notes(), "\n"); !strings.Contains(notes, "Voice-Konfiguration ungültig") {
		t.Fatalf("Konfigurationsfehler-Hinweis fehlt: %q", notes)
	}
	if err := h.cfg.Save(map[string]any{"voice": map[string]any{"url": "http://127.0.0.1:8178/transcribe"}}, false); err != nil {
		t.Fatal(err)
	}
	if notes := h.inp.Notes(); len(notes) != 0 {
		t.Fatalf("Konfigurationsfehler-Hinweis blieb trotz korrigierter Konfiguration stehen: %v", notes)
	}
}

func TestVoiceFinalizationTimeoutRestoresDraftAndResetsState(t *testing.T) {
	t.Run("transcribe_timeout", func(t *testing.T) {
		h := setupVoiceHarness(t, false)
		h.ext.FinalTimeout = 40 * time.Millisecond

		var beam3Hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			if r.URL.Query().Get("beam") == "3" && beam3Hits.Add(1) == 1 {
				<-r.Context().Done()
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"text": "zweiter versuch"})
		}))
		defer srv.Close()

		_ = h.cfg.Save(map[string]any{"voice": map[string]any{"url": srv.URL}}, false)
		h.ext.HTTPClient = srv.Client()
		h.ext.NewRecorder = func(_ context.Context, _ Config) (Recorder, error) {
			return newMockRecorder(make([]byte, 4000)), nil
		}

		box := extensions.NewBox()
		box.Session = true
		box.Text = "timeout-draft"

		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5"}, 80)
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "enter"}, 80)

		waitForCondition(t, 2*time.Second, "stateIdle nach Finalisierungs-Timeout", func() bool {
			h.ext.mu.Lock()
			st := h.ext.state
			h.ext.mu.Unlock()
			return st == stateIdle && len(h.inp.Notes()) > 0
		})
		notes := strings.Join(h.inp.Notes(), "\n")
		if strings.Contains(notes, NoteFinalizing) {
			t.Fatalf("Finalisierungs-Status blieb nach Timeout stehen: %q", notes)
		}
		if !strings.Contains(notes, "Zeitlimit überschritten") {
			t.Fatalf("Timeout-Hinweis unerwartet: %q", notes)
		}
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5", Repeat: true}, 80)
		if box.Text != "timeout-draft" {
			t.Fatalf("Draft nach Finalisierungs-Timeout nicht wiederhergestellt: %q", box.Text)
		}

		// Nach dem Timeout muss ein neuer F5-Start sofort wieder funktionieren.
		h.ext.FinalTimeout = 2 * time.Second
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5"}, 80)
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "enter"}, 80)
		waitForCondition(t, 2*time.Second, "zweiter Versuch nach Timeout", func() bool {
			h.ext.mu.Lock()
			st := h.ext.state
			h.ext.mu.Unlock()
			return beam3Hits.Load() == 2 && st == stateIdle
		})
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5", Repeat: true}, 80)
		if box.Text != "timeout-draft zweiter versuch" {
			t.Fatalf("Zweiter Versuch nach Timeout unerwartet: %q", box.Text)
		}
	})

	t.Run("recorder_stop_timeout", func(t *testing.T) {
		h := setupVoiceHarness(t, false)
		h.ext.FinalTimeout = 40 * time.Millisecond

		rec := newMockRecorder(make([]byte, 4000))
		rec.stopHook = func(ctx context.Context) {
			<-ctx.Done()
		}
		h.ext.NewRecorder = func(_ context.Context, _ Config) (Recorder, error) {
			return rec, nil
		}

		box := extensions.NewBox()
		box.Session = true
		box.Text = "stop-timeout-draft"

		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5"}, 80)
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "enter"}, 80)

		waitForCondition(t, 2*time.Second, "stateIdle nach Recorder-Stop-Timeout", func() bool {
			h.ext.mu.Lock()
			st := h.ext.state
			h.ext.mu.Unlock()
			return st == stateIdle && len(h.inp.Notes()) > 0
		})
		notes := strings.Join(h.inp.Notes(), "\n")
		if !strings.Contains(notes, "nicht rechtzeitig beendet") {
			t.Fatalf("Recorder-Stop-Timeout-Hinweis unerwartet: %q", notes)
		}
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5", Repeat: true}, 80)
		if box.Text != "stop-timeout-draft" {
			t.Fatalf("Draft nach Recorder-Stop-Timeout nicht wiederhergestellt: %q", box.Text)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestVoiceMaxSecondsRaceWithCancelAndStopStopsRecorder(t *testing.T) {
	for _, mode := range []string{"esc", "stop"} {
		t.Run(mode, func(t *testing.T) {
			h := setupVoiceHarness(t, false)
			timers := newControllableTimers()
			h.ext.NewTimer = timers.NewTimer

			pollEntered := make(chan struct{})
			liveCanceledInMax := make(chan struct{})
			releasePoll := make(chan struct{})
			var beam3Hits atomic.Int32

			_ = h.cfg.Save(map[string]any{"voice": map[string]any{"url": "http://127.0.0.1:8178/transcribe"}}, false)
			h.ext.HTTPClient = &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					_, _ = io.ReadAll(r.Body)
					if r.URL.Query().Get("beam") == "1" {
						close(pollEntered)
						<-r.Context().Done()
						close(liveCanceledInMax)
						<-releasePoll
						return nil, r.Context().Err()
					}
					beam3Hits.Add(1)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(`{"text":"darf-nicht-laufen"}`)),
					}, nil
				}),
			}

			rec := newMockRecorder(make([]byte, 4000))
			h.ext.NewRecorder = func(_ context.Context, _ Config) (Recorder, error) {
				return rec, nil
			}

			box := extensions.NewBox()
			box.Session = true
			box.Text = "race-draft"

			_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5"}, 80)
			timers.firePoll(t)
			select {
			case <-pollEntered:
			case <-time.After(2 * time.Second):
				t.Fatal("Live-Poll wurde nicht gestartet")
			}

			// maxSeconds feuert -> runRecordingSession betritt case <-maxCh und wartet in liveWG.Wait().
			timers.fireMax(t)
			select {
			case <-liveCanceledInMax:
			case <-time.After(2 * time.Second):
				t.Fatal("case <-maxCh hat liveCtx nicht abgebrochen")
			}

			// Während runRecordingSession in case <-maxCh auf liveWG.Wait() blockiert, bricht Esc oder Stop() ab.
			var stopDone chan struct{}
			if mode == "esc" {
				_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "esc"}, 80)
			} else {
				stopDone = make(chan struct{})
				go func() {
					h.ext.Stop()
					close(stopDone)
				}()
				waitForCondition(t, 2*time.Second, "Stop() markiert stopped=true", func() bool {
					h.ext.mu.Lock()
					s := h.ext.stopped
					h.ext.mu.Unlock()
					return s
				})
			}

			close(releasePoll)

			waitForCondition(t, 2*time.Second, "Recorder trotz maxSeconds/Abbruch-Rennen gestoppt", func() bool {
				return rec.stopped.Load()
			})
			if stopDone != nil {
				select {
				case <-stopDone:
				case <-time.After(2 * time.Second):
					t.Fatal("Stop() beendete nicht rechtzeitig")
				}
			}
			if beam3Hits.Load() != 0 {
				t.Fatalf("Nach Abbruch durfte keine Finalisierung laufen (beam3=%d)", beam3Hits.Load())
			}
		})
	}
}

func TestVoiceLivePollCancelRacePreservesDraft(t *testing.T) {
	h := setupVoiceHarness(t, false)
	timers := newControllableTimers()
	h.ext.NewTimer = timers.NewTimer

	pollStarted := make(chan struct{}, 1)
	_ = h.cfg.Save(map[string]any{"voice": map[string]any{"url": "http://127.0.0.1:8178/transcribe"}}, false)
	h.ext.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			_, _ = io.ReadAll(r.Body)
			select {
			case pollStarted <- struct{}{}:
			default:
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"text":"live-ueberschreibung"}`)),
			}, nil
		}),
	}

	for i := range 25 {
		timers.reset()
		select {
		case <-pollStarted:
		default:
		}
		rec := newMockRecorder(make([]byte, 4000))
		h.ext.NewRecorder = func(_ context.Context, _ Config) (Recorder, error) {
			return rec, nil
		}

		box := extensions.NewBox()
		box.Session = true
		box.Text = "mein-entwurf"

		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5"}, 80)
		timers.firePoll(t)
		select {
		case <-pollStarted:
		case <-time.After(2 * time.Second):
			t.Fatalf("Iteration %d: Live-Poll nicht gestartet", i)
		}
		// Gleichzeitiger Abbruch per Esc während der Live-Poll-Antwort.
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "esc"}, 80)
		waitForCondition(t, 2*time.Second, "Recorder nach Esc gestoppt", func() bool {
			return rec.stopped.Load()
		})
		// Pending-Text synchronisieren (z. B. nächstes Event / Render).
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "right"}, 80)
		if box.Text != "mein-entwurf" {
			t.Fatalf("Iteration %d: Live-Poll hat wiederhergestellten Entwurf überschrieben: got %q", i, box.Text)
		}
	}
}

func TestVoiceDeactivatePluginDuringActiveSession(t *testing.T) {
	t.Run("deactivate_during_recording", func(t *testing.T) {
		h := setupVoiceHarness(t, true)
		timers := newControllableTimers()
		h.ext.NewTimer = timers.NewTimer

		var beam3Hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			if r.URL.Query().Get("beam") == "3" {
				beam3Hits.Add(1)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"text": "darf-nicht-erscheinen"})
		}))
		defer srv.Close()

		_ = h.cfg.Save(map[string]any{"voice": map[string]any{"url": srv.URL}}, false)
		h.ext.HTTPClient = srv.Client()

		rec := newMockRecorder(make([]byte, 4000))
		h.ext.NewRecorder = func(_ context.Context, _ Config) (Recorder, error) {
			return rec, nil
		}

		box := extensions.NewBox()
		box.Session = true
		box.Text = "bleibt-entwurf"

		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5"}, 80)

		// Plugin während laufender Aufnahme per /plugins off deaktivieren.
		if err := h.cfg.Save(map[string]any{"plugins": map[string]any{PluginName: false}}, true); err != nil {
			t.Fatal(err)
		}
		h.plugins.Load(h.cfg.Cwd, h.cfg)

		timers.firePoll(t)
		waitForCondition(t, 2*time.Second, "Session nach Plugin-Deaktivierung abgebrochen", func() bool {
			h.ext.mu.Lock()
			st := h.ext.state
			h.ext.mu.Unlock()
			return st == stateIdle && rec.stopped.Load()
		})
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "right"}, 80)
		if box.Text != "bleibt-entwurf" {
			t.Fatalf("Box-Text nach Plugin-Deaktivierung unerwartet: %q", box.Text)
		}
		if beam3Hits.Load() != 0 {
			t.Fatalf("Nach Plugin-Deaktivierung durfte keine Finalisierung laufen (beam3=%d)", beam3Hits.Load())
		}
	})

	t.Run("deactivate_during_finalizing", func(t *testing.T) {
		h := setupVoiceHarness(t, true)
		finalEntered := make(chan struct{})
		releaseFinal := make(chan struct{})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			if r.URL.Query().Get("beam") == "3" {
				close(finalEntered)
				<-releaseFinal
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"text": "soll-verworfen-werden"})
		}))
		defer srv.Close()

		_ = h.cfg.Save(map[string]any{"voice": map[string]any{"url": srv.URL}}, false)
		h.ext.HTTPClient = srv.Client()
		h.ext.NewRecorder = func(_ context.Context, _ Config) (Recorder, error) {
			return newMockRecorder(make([]byte, 4000)), nil
		}

		box := extensions.NewBox()
		box.Session = true
		box.Text = "final-entwurf"

		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5"}, 80)
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "enter"}, 80)
		select {
		case <-finalEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("beam=3 Finalisierung nicht gestartet")
		}

		// Plugin während laufender Finalisierung deaktivieren.
		if err := h.cfg.Save(map[string]any{"plugins": map[string]any{PluginName: false}}, true); err != nil {
			t.Fatal(err)
		}
		h.plugins.Load(h.cfg.Cwd, h.cfg)
		close(releaseFinal)

		waitForCondition(t, 2*time.Second, "Finalisierung nach Plugin-Deaktivierung verworfen", func() bool {
			h.ext.mu.Lock()
			st := h.ext.state
			h.ext.mu.Unlock()
			return st == stateIdle
		})
		_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "right"}, 80)
		if box.Text != "final-entwurf" {
			t.Fatalf("Final-Transkript durfte nach Plugin-Deaktivierung nicht übernommen werden: %q", box.Text)
		}
	})
}

func TestVoiceActiveSessionAbortableDuringTurn(t *testing.T) {
	h := setupVoiceHarness(t, false)
	var turnRunning atomic.Bool
	h.ext.IsTurnActive = func() bool { return turnRunning.Load() }

	finalStarted := make(chan struct{})
	finalCanceled := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		if r.URL.Query().Get("beam") == "3" {
			close(finalStarted)
			<-r.Context().Done()
			close(finalCanceled)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"text": "live"})
	}))
	defer srv.Close()

	_ = h.cfg.Save(map[string]any{"voice": map[string]any{"url": srv.URL}}, false)
	h.ext.HTTPClient = srv.Client()

	// 1. Laufender Turn im Leerlauf verhindert F5-Start weiterhin.
	var startCount atomic.Int32
	var curRec *mockRecorder
	h.ext.NewRecorder = func(_ context.Context, _ Config) (Recorder, error) {
		startCount.Add(1)
		curRec = newMockRecorder(make([]byte, 4000))
		return curRec, nil
	}

	box := extensions.NewBox()
	box.Session = true
	box.Text = "entwurf"
	turnRunning.Store(true)
	_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5"}, 80)
	if startCount.Load() != 0 {
		t.Fatal("Bei laufendem Turn darf im Leerlauf keine Aufnahme starten")
	}

	// 2. Startet ein Turn während aktiver Aufnahme, bricht Esc die Aufnahme trotzdem ab.
	turnRunning.Store(false)
	_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5"}, 80)
	rec1 := curRec
	turnRunning.Store(true)
	done, _, err := h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "esc"}, 80)
	if err != nil || done {
		t.Fatalf("Esc während Aufnahme + aktivem Turn = (done=%v, err=%v)", done, err)
	}
	waitForCondition(t, 2*time.Second, "Recorder bei Esc während aktivem Turn gestoppt", func() bool {
		return rec1.stopped.Load()
	})
	if box.Text != "entwurf" {
		t.Fatalf("Draft nicht wiederhergestellt: %q", box.Text)
	}

	// 3. Startet ein Turn während aktiver Finalisierung, bricht Ctrl+C die Finalisierung trotzdem ab.
	turnRunning.Store(false)
	_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "f5"}, 80)
	_, _, _ = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "enter"}, 80)
	select {
	case <-finalStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("beam=3 Finalisierung nicht gestartet")
	}
	turnRunning.Store(true)
	done, _, err = h.inp.ProcessKey(context.Background(), box, extensions.KeyEvent{Name: "ctrl+c"}, 80)
	if err != nil || done {
		t.Fatalf("Ctrl+C während Finalisierung + aktivem Turn = (done=%v, err=%v)", done, err)
	}
	select {
	case <-finalCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("Finalisierungs-HTTP-Request wurde bei Ctrl+C während aktivem Turn nicht abgebrochen")
	}
	if box.Text != "entwurf" {
		t.Fatalf("Draft nach Ctrl+C während aktivem Turn nicht wiederhergestellt: %q", box.Text)
	}
}

func TestVoiceSanitizeNoteDisplayWidth(t *testing.T) {
	// CJK-Zeichen (je 2 Spalten) werden nach Terminal-Anzeigebreite gekürzt, nicht nach Runenanzahl.
	cjk := strings.Repeat("漢", 120) // 120 Runen, 240 Spalten
	gotCJK := sanitizeNote(cjk)
	if !strings.HasSuffix(gotCJK, "…") {
		t.Fatalf("Langer CJK-Hinweis muss mit Auslassungspunkten enden: %q", gotCJK)
	}
	if cols := core.Cells(gotCJK); cols > maxNoteCols {
		t.Fatalf("CJK-Hinweis überschreitet Display-Breite: got %d, max %d", cols, maxNoteCols)
	}

	// Emojis (je 2 Spalten) werden ebenfalls nach Display-Breite gekürzt.
	emojis := strings.Repeat("🎤", 120)
	gotEmoji := sanitizeNote(emojis)
	if !strings.HasSuffix(gotEmoji, "…") {
		t.Fatalf("Langer Emoji-Hinweis muss mit Auslassungspunkten enden: %q", gotEmoji)
	}
	if cols := core.Cells(gotEmoji); cols > maxNoteCols {
		t.Fatalf("Emoji-Hinweis überschreitet Display-Breite: got %d, max %d", cols, maxNoteCols)
	}

	// Randfälle für truncateDisplayWidth.
	if got := truncateDisplayWidth("漢漢", 3); got != "漢…" || core.Cells(got) > 3 {
		t.Fatalf("truncateDisplayWidth(漢漢, 3) = %q (cols=%d)", got, core.Cells(got))
	}
	if got := truncateDisplayWidth("漢漢", 2); got != "…" || core.Cells(got) > 2 {
		t.Fatalf("truncateDisplayWidth(漢漢, 2) = %q (cols=%d)", got, core.Cells(got))
	}
	if got := truncateDisplayWidth("漢漢", 1); got != "…" {
		t.Fatalf("truncateDisplayWidth(漢漢, 1) = %q", got)
	}

	// Steuerzeichen und Zeilenumbrüche werden weiterhin zuverlässig bereinigt.
	dirty := "\x1b[31mFehler\x07\n\t" + strings.Repeat("a", 300)
	clean := sanitizeNote(dirty)
	if strings.ContainsAny(clean, "\x1b\x07\n\t") {
		t.Fatalf("sanitizeNote enthält Steuerzeichen: %q", clean)
	}
	if cols := core.Cells(clean); cols > maxNoteCols {
		t.Fatalf("ASCII-Hinweis überschreitet Display-Breite: got %d, max %d", cols, maxNoteCols)
	}
}

func TestVoiceHTTPClientHasTimeoutAndBlocksHTTPSDowngrade(t *testing.T) {
	ext := &Extension{}
	c := ext.httpClient()
	if c == nil {
		t.Fatal("httpClient() lieferte nil")
	}
	if c.Timeout <= 0 {
		t.Fatalf("httpClient().Timeout = %s, erwartet > 0", c.Timeout)
	}
	if c.CheckRedirect == nil {
		t.Fatal("httpClient().CheckRedirect ist nil")
	}

	httpsReq, err := http.NewRequest(http.MethodGet, "https://api.example.com/transcribe", nil)
	if err != nil {
		t.Fatal(err)
	}
	httpReq, err := http.NewRequest(http.MethodGet, "http://api.example.com/transcribe", nil)
	if err != nil {
		t.Fatal(err)
	}
	httpsTarget, err := http.NewRequest(http.MethodGet, "https://cdn.example.com/transcribe", nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := c.CheckRedirect(httpReq, []*http.Request{httpsReq}); err == nil {
		t.Fatal("HTTPS->HTTP Weiterleitung hätte abgelehnt werden müssen")
	}
	if err := c.CheckRedirect(httpsTarget, []*http.Request{httpsReq}); err != nil {
		t.Fatalf("HTTPS->HTTPS Weiterleitung unerwartet abgelehnt: %v", err)
	}
	fiveHops := []*http.Request{httpsReq, httpsReq, httpsReq, httpsReq, httpsReq}
	if err := c.CheckRedirect(httpsTarget, fiveHops); err == nil {
		t.Fatal("Redirect-Limit (5 Hops) hätte greifen müssen")
	}
}
