package voice

import (
	"context"
	"encoding/json"

	"fmt"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"

	"sync/atomic"
	"syscall"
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
	testutil.WaitFor(t, 2*time.Second, "Initial-PCM von Helper", func() bool {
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
	testutil.WaitFor(t, 2*time.Second, "PCM vor SIGKILL-Fallback", func() bool {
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
	defer func() { _ = pr.Close() }()
	defer func() { _ = pw.Close() }()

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
	inp := tui.NewInputExtension(cfg, hooks, cmds, kernel, store, ui)
	steer := session.NewSteerExtension(cfg, hooks, cmds, kernel, store, ag, inp, nil, ui)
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

	box := tui.NewBox()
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
	testutil.WaitFor(t, 2*time.Second, "Live-Transkript im Render-Output", func() bool {
		return liveCount.Load() >= 1 && strings.Contains(out.String(), "Notiz live wort")
	})

	// Kitty F5 Repeat (:2) und Release (:3) stören die Aufnahme nicht.
	_, _ = io.WriteString(pw, "\x1b[15;1:2~\x1b[15;1:3~")
	time.Sleep(20 * time.Millisecond)

	// Enter beendet Aufnahme -> final text erscheint, ohne direkt abzusenden.
	_, _ = io.WriteString(pw, "\r")
	testutil.WaitFor(t, 2*time.Second, "Final-Text im Render-Output", func() bool {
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

	triggerShortError := func(box *tui.Box) {
		t.Helper()
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5"}, 80)
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "enter"}, 80)
		testutil.WaitFor(t, 2*time.Second, "Fehlerhinweis gesetzt", func() bool {
			h.ext.mu.Lock()
			st := h.ext.state
			h.ext.mu.Unlock()
			return st == stateIdle && len(h.inp.Notes()) > 0
		})
	}

	// 1. Esc im Leerlauf verwirft den Fehlerhinweis.
	box := tui.NewBox()
	box.Session = true
	box.Text = "text"
	triggerShortError(box)
	done, _, err := h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "esc"}, 80)
	if err != nil || done {
		t.Fatalf("Esc zum Schließen des Hinweises = (done=%v, err=%v)", done, err)
	}
	if notes := h.inp.Notes(); len(notes) != 0 {
		t.Fatalf("Fehlerhinweis nach Esc nicht gelöscht: %v", notes)
	}

	// 2. Nächste Texteingabe löscht den Fehlerhinweis ohne die Taste zu schlucken.
	triggerShortError(box)
	done, _, err = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "char", Rune: '!'}, 80)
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
	done, res, err := h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "enter"}, 80)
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
	_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5"}, 80)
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

		box := tui.NewBox()
		box.Session = true
		box.Text = "timeout-draft"

		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5"}, 80)
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "enter"}, 80)

		testutil.WaitFor(t, 2*time.Second, "stateIdle nach Finalisierungs-Timeout", func() bool {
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
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5", Repeat: true}, 80)
		if box.Text != "timeout-draft" {
			t.Fatalf("Draft nach Finalisierungs-Timeout nicht wiederhergestellt: %q", box.Text)
		}

		// Nach dem Timeout muss ein neuer F5-Start sofort wieder funktionieren.
		h.ext.FinalTimeout = 2 * time.Second
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5"}, 80)
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "enter"}, 80)
		testutil.WaitFor(t, 2*time.Second, "zweiter Versuch nach Timeout", func() bool {
			h.ext.mu.Lock()
			st := h.ext.state
			h.ext.mu.Unlock()
			return beam3Hits.Load() == 2 && st == stateIdle
		})
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5", Repeat: true}, 80)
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

		box := tui.NewBox()
		box.Session = true
		box.Text = "stop-timeout-draft"

		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5"}, 80)
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "enter"}, 80)

		testutil.WaitFor(t, 2*time.Second, "stateIdle nach Recorder-Stop-Timeout", func() bool {
			h.ext.mu.Lock()
			st := h.ext.state
			h.ext.mu.Unlock()
			return st == stateIdle && len(h.inp.Notes()) > 0
		})
		notes := strings.Join(h.inp.Notes(), "\n")
		if !strings.Contains(notes, "nicht rechtzeitig beendet") {
			t.Fatalf("Recorder-Stop-Timeout-Hinweis unerwartet: %q", notes)
		}
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5", Repeat: true}, 80)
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

			box := tui.NewBox()
			box.Session = true
			box.Text = "race-draft"

			_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5"}, 80)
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
				_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "esc"}, 80)
			} else {
				stopDone = make(chan struct{})
				go func() {
					h.ext.Stop()
					close(stopDone)
				}()
				testutil.WaitFor(t, 2*time.Second, "Stop() markiert stopped=true", func() bool {
					h.ext.mu.Lock()
					s := h.ext.stopped
					h.ext.mu.Unlock()
					return s
				})
			}

			close(releasePoll)

			testutil.WaitFor(t, 2*time.Second, "Recorder trotz maxSeconds/Abbruch-Rennen gestoppt", func() bool {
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

		box := tui.NewBox()
		box.Session = true
		box.Text = "mein-entwurf"

		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5"}, 80)
		timers.firePoll(t)
		select {
		case <-pollStarted:
		case <-time.After(2 * time.Second):
			t.Fatalf("Iteration %d: Live-Poll nicht gestartet", i)
		}
		// Gleichzeitiger Abbruch per Esc während der Live-Poll-Antwort.
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "esc"}, 80)
		testutil.WaitFor(t, 2*time.Second, "Recorder nach Esc gestoppt", func() bool {
			return rec.stopped.Load()
		})
		// Pending-Text synchronisieren (z. B. nächstes Event / Render).
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "right"}, 80)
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

		box := tui.NewBox()
		box.Session = true
		box.Text = "bleibt-entwurf"

		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5"}, 80)

		// Plugin während laufender Aufnahme per /plugins off deaktivieren.
		if err := h.cfg.Save(map[string]any{"plugins": map[string]any{PluginName: false}}, true); err != nil {
			t.Fatal(err)
		}
		h.plugins.Load(h.cfg.Cwd, h.cfg)

		timers.firePoll(t)
		testutil.WaitFor(t, 2*time.Second, "Session nach Plugin-Deaktivierung abgebrochen", func() bool {
			h.ext.mu.Lock()
			st := h.ext.state
			h.ext.mu.Unlock()
			return st == stateIdle && rec.stopped.Load()
		})
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "right"}, 80)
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

		box := tui.NewBox()
		box.Session = true
		box.Text = "final-entwurf"

		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5"}, 80)
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "enter"}, 80)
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

		testutil.WaitFor(t, 2*time.Second, "Finalisierung nach Plugin-Deaktivierung verworfen", func() bool {
			h.ext.mu.Lock()
			st := h.ext.state
			h.ext.mu.Unlock()
			return st == stateIdle
		})
		_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "right"}, 80)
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

	box := tui.NewBox()
	box.Session = true
	box.Text = "entwurf"
	turnRunning.Store(true)
	_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5"}, 80)
	if startCount.Load() != 0 {
		t.Fatal("Bei laufendem Turn darf im Leerlauf keine Aufnahme starten")
	}

	// 2. Startet ein Turn während aktiver Aufnahme, bricht Esc die Aufnahme trotzdem ab.
	turnRunning.Store(false)
	_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5"}, 80)
	rec1 := curRec
	turnRunning.Store(true)
	done, _, err := h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "esc"}, 80)
	if err != nil || done {
		t.Fatalf("Esc während Aufnahme + aktivem Turn = (done=%v, err=%v)", done, err)
	}
	testutil.WaitFor(t, 2*time.Second, "Recorder bei Esc während aktivem Turn gestoppt", func() bool {
		return rec1.stopped.Load()
	})
	if box.Text != "entwurf" {
		t.Fatalf("Draft nicht wiederhergestellt: %q", box.Text)
	}

	// 3. Startet ein Turn während aktiver Finalisierung, bricht Ctrl+C die Finalisierung trotzdem ab.
	turnRunning.Store(false)
	_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5"}, 80)
	_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "enter"}, 80)
	select {
	case <-finalStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("beam=3 Finalisierung nicht gestartet")
	}
	turnRunning.Store(true)
	done, _, err = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "ctrl+c"}, 80)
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
	if cols := termtext.Cells(gotCJK); cols > maxNoteCols {
		t.Fatalf("CJK-Hinweis überschreitet Display-Breite: got %d, max %d", cols, maxNoteCols)
	}

	// Emojis (je 2 Spalten) werden ebenfalls nach Display-Breite gekürzt.
	emojis := strings.Repeat("🎤", 120)
	gotEmoji := sanitizeNote(emojis)
	if !strings.HasSuffix(gotEmoji, "…") {
		t.Fatalf("Langer Emoji-Hinweis muss mit Auslassungspunkten enden: %q", gotEmoji)
	}
	if cols := termtext.Cells(gotEmoji); cols > maxNoteCols {
		t.Fatalf("Emoji-Hinweis überschreitet Display-Breite: got %d, max %d", cols, maxNoteCols)
	}

	// Randfälle für truncateDisplayWidth.
	if got := truncateDisplayWidth("漢漢", 3); got != "漢…" || termtext.Cells(got) > 3 {
		t.Fatalf("truncateDisplayWidth(漢漢, 3) = %q (cols=%d)", got, termtext.Cells(got))
	}
	if got := truncateDisplayWidth("漢漢", 2); got != "…" || termtext.Cells(got) > 2 {
		t.Fatalf("truncateDisplayWidth(漢漢, 2) = %q (cols=%d)", got, termtext.Cells(got))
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
	if cols := termtext.Cells(clean); cols > maxNoteCols {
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
