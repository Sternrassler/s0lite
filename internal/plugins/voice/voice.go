package voice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
)

const (
	// PluginName ist der kanonische Name des gebündelten Voice-Plugins.
	PluginName = "s0lite/voice"

	// DefaultEnabled aktiviert das Diktat standardmäßig.
	DefaultEnabled = true
	// DefaultURL ist der Standard-Transkriptionsendpunkt.
	DefaultURL = "http://127.0.0.1:8178/transcribe"
	// DefaultLanguage ist die Standard-Sprache für die Transkription.
	DefaultLanguage = "de"
	// DefaultFFmpeg ist der Standardpfad zu ffmpeg.
	DefaultFFmpeg = "/usr/bin/ffmpeg"
	// DefaultInputFormat ist das Standard-Eingabeformat für ffmpeg.
	DefaultInputFormat = "pulse"
	// DefaultDevice ist das Standard-Audiogerät für ffmpeg.
	DefaultDevice = "default"
	// DefaultMaxSeconds begrenzt eine Aufnahme standardmäßig auf 120 Sekunden.
	DefaultMaxSeconds = 120
	// DefaultPollMs legt das Standard-Polling-Intervall für Live-Transkription fest.
	DefaultPollMs = 650

	// MinAudioBytes entspricht mindestens 100 ms PCM (16000 Hz * 2 Byte * 0.1 s).
	MinAudioBytes = 3200
	// EnterGuardDuration verhindert versehentliches Absenden direkt nach Diktat-Abschluss.
	EnterGuardDuration = 400 * time.Millisecond

	// NoteRecording wird während aktiver Live-Aufnahme über input.notes angezeigt.
	NoteRecording = "● Aufnahme läuft (Live) · Enter übernimmt · Esc verwirft"
	// NoteFinalizing wird während des finalen Transkriptionslaufs angezeigt.
	NoteFinalizing = "Diktat wird abgeschlossen …"

	defaultSigIntWait   = 1500 * time.Millisecond
	defaultPollTimeout  = 10 * time.Second
	defaultFinalTimeout = 30 * time.Second
	defaultErrorNoteTTL = 8 * time.Second
	maxResponseBytes    = 1 << 20
	maxStderrBytes      = 4096
	maxNoteCols         = 160
)

// Config enthält die aufgelöste und validierte Voice-Konfiguration.
type Config struct {
	Enabled     bool
	URL         string
	Language    string
	FFmpeg      string
	InputFormat string
	Device      string
	MaxSeconds  int
	PollMs      int
}

// Recorder kapselt eine laufende Audio-Aufnahme (16000 Hz, Mono, s16le PCM).
type Recorder interface {
	// Snapshot liefert die bisher aufgenommenen PCM-Bytes als Kopie.
	Snapshot() []byte
	// Stop beendet die Aufnahme sauber (SIGINT, Fallback SIGKILL) und liefert das finale PCM.
	Stop(ctx context.Context) ([]byte, error)
	// Done wird geschlossen, sobald der Recorder beendet wurde.
	Done() <-chan struct{}
	// Err liefert einen etwaigen Fehler nach einem unerwarteten Recorder-Ende.
	Err() error
}

// RecorderFactory erzeugt und startet eine Recorder-Instanz für cfg.
type RecorderFactory func(ctx context.Context, cfg Config) (Recorder, error)

// TimerFactory erzeugt einen einmaligen Timer (Signal-Kanal und Stop-Funktion).
type TimerFactory func(d time.Duration) (<-chan time.Time, func() bool)

type dictState int

const (
	stateIdle dictState = iota
	stateRecording
	stateFinalizing
)

// Extension implementiert das gebündelte Voice-Diktat-Plugin s0lite/voice.
type Extension struct {
	Config       *core.Config
	Hooks        *core.HookRegistry
	Kernel       *core.Kernel
	Agent        *agent.Agent
	Input        *extensions.InputExtension
	UI           *core.UI
	HTTPClient   *http.Client
	NewRecorder  RecorderFactory
	Now          func() time.Time
	NewTimer     TimerFactory
	SigIntWait   time.Duration
	PollTimeout  time.Duration
	FinalTimeout time.Duration
	ErrorNoteTTL time.Duration
	IsTurnActive func() bool

	registeredAsPlugin atomic.Bool

	mu                sync.Mutex
	stopped           bool
	state             dictState
	sessionID         uint64
	draft             string
	prefix            string
	box               *extensions.Box
	rec               Recorder
	cancelFunc        context.CancelFunc
	finalCancel       context.CancelFunc
	finishCh          chan struct{}
	errorNote         string
	errorNoteUntil    time.Time
	errorNoteIsConfig bool
	errorNoteGen      uint64
	errorNoteTimer    *time.Timer
	enterGuardUntil   time.Time
	wg                sync.WaitGroup
}

// NewExtension erzeugt eine konfigurierte Voice-Extension.
func NewExtension(
	cfg *core.Config,
	hooks *core.HookRegistry,
	kernel *core.Kernel,
	ag *agent.Agent,
	inp *extensions.InputExtension,
	ui *core.UI,
) *Extension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &Extension{
		Config: cfg,
		Hooks:  hooks,
		Kernel: kernel,
		Agent:  ag,
		Input:  inp,
		UI:     ui,
	}
}

func (e *Extension) hooks() *core.HookRegistry {
	if e != nil && e.Hooks != nil {
		return e.Hooks
	}
	return core.Hooks
}

func (e *Extension) ui() *core.UI {
	if e != nil && e.UI != nil {
		return e.UI
	}
	return core.DefaultUI
}

func (e *Extension) config() *core.Config {
	if e != nil && e.Config != nil {
		return e.Config
	}
	if e != nil && e.Kernel != nil && e.Kernel.Config != nil {
		return e.Kernel.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

func (e *Extension) now() time.Time {
	if e != nil && e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e *Extension) newTimer(d time.Duration) (<-chan time.Time, func() bool) {
	if e != nil && e.NewTimer != nil {
		return e.NewTimer(d)
	}
	t := time.NewTimer(d)
	return t.C, t.Stop
}

func (e *Extension) httpClient() *http.Client {
	if e != nil && e.HTTPClient != nil {
		return e.HTTPClient
	}
	timeout := e.finalTimeout() + 5*time.Second
	if timeout <= 0 {
		timeout = defaultFinalTimeout + 5*time.Second
	}
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("zu viele HTTP-Weiterleitungen")
			}
			if len(via) > 0 && strings.EqualFold(via[0].URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
				return errors.New("Weiterleitung von HTTPS auf unsicheres Protokoll abgelehnt")
			}
			return nil
		},
	}
}

func (e *Extension) pollTimeout() time.Duration {
	if e != nil && e.PollTimeout > 0 {
		return e.PollTimeout
	}
	return defaultPollTimeout
}

func (e *Extension) finalTimeout() time.Duration {
	if e != nil && e.FinalTimeout > 0 {
		return e.FinalTimeout
	}
	return defaultFinalTimeout
}

func (e *Extension) sigIntWait() time.Duration {
	if e != nil && e.SigIntWait > 0 {
		return e.SigIntWait
	}
	return defaultSigIntWait
}

func (e *Extension) errorNoteTTL() time.Duration {
	if e != nil && e.ErrorNoteTTL > 0 {
		return e.ErrorNoteTTL
	}
	return defaultErrorNoteTTL
}

func (e *Extension) clearErrorNoteLocked() {
	e.errorNote = ""
	e.errorNoteUntil = time.Time{}
	e.errorNoteIsConfig = false
	e.errorNoteGen++
	if e.errorNoteTimer != nil {
		e.errorNoteTimer.Stop()
		e.errorNoteTimer = nil
	}
}

func (e *Extension) setErrorNoteLocked(note string, isConfig bool) {
	clean := sanitizeNote(note)
	if clean == "" {
		e.clearErrorNoteLocked()
		return
	}
	e.errorNoteGen++
	gen := e.errorNoteGen
	ttl := e.errorNoteTTL()
	e.errorNote = clean
	e.errorNoteIsConfig = isConfig
	e.errorNoteUntil = e.now().Add(ttl)
	if e.errorNoteTimer != nil {
		e.errorNoteTimer.Stop()
		e.errorNoteTimer = nil
	}
	if e.Now == nil && !e.stopped {
		e.errorNoteTimer = time.AfterFunc(ttl, func() {
			e.expireErrorNote(gen)
		})
	}
}

func (e *Extension) expireErrorNote(gen uint64) {
	e.mu.Lock()
	if e.stopped || e.errorNoteGen != gen || e.errorNote == "" {
		e.mu.Unlock()
		return
	}
	if !e.errorNoteUntil.IsZero() && e.now().Before(e.errorNoteUntil) {
		e.mu.Unlock()
		return
	}
	e.clearErrorNoteLocked()
	e.mu.Unlock()
	e.refresh()
}

func (e *Extension) isPluginActive() bool {
	if e == nil {
		return false
	}
	if !e.registeredAsPlugin.Load() {
		return true
	}
	if e.Kernel == nil || e.Kernel.Plugins == nil {
		return true
	}
	for _, p := range e.Kernel.Plugins.Loaded() {
		if p.Name == PluginName {
			return true
		}
	}
	return false
}

func (e *Extension) turnActive() bool {
	if e == nil {
		return false
	}
	if e.IsTurnActive != nil {
		return e.IsTurnActive()
	}
	if e.Agent != nil && !e.Agent.Idle() {
		return true
	}
	if e.Kernel != nil && e.Kernel.Busy() {
		return true
	}
	return false
}

func (e *Extension) refresh() {
	if e != nil && e.Input != nil {
		e.Input.Refresh()
	}
}

func parseVoiceBool(val any) (bool, error) {
	switch v := val.(type) {
	case bool:
		return v, nil
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "1", "on":
			return true, nil
		case "false", "0", "off":
			return false, nil
		default:
			return false, fmt.Errorf("ungültiger voice.enabled-Wert %q", v)
		}
	default:
		return false, fmt.Errorf("ungültiger voice.enabled-Wert (%T)", val)
	}
}

func parsePositiveInt(val any, field string) (int, error) {
	switch v := val.(type) {
	case int:
		if v <= 0 {
			return 0, fmt.Errorf("voice.%s muss > 0 sein (bekam %d)", field, v)
		}
		return v, nil
	case int64:
		if v <= 0 || v > math.MaxInt {
			return 0, fmt.Errorf("voice.%s muss > 0 sein (bekam %d)", field, v)
		}
		return int(v), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v || v <= 0 || v > float64(math.MaxInt) {
			return 0, fmt.Errorf("voice.%s muss eine positive Ganzzahl sein (bekam %v)", field, v)
		}
		return int(v), nil
	case json.Number:
		n, err := v.Int64()
		if err != nil || n <= 0 || n > math.MaxInt {
			return 0, fmt.Errorf("voice.%s muss eine positive Ganzzahl sein (bekam %q)", field, v.String())
		}
		return int(n), nil
	default:
		return 0, fmt.Errorf("voice.%s muss eine positive Ganzzahl sein (%T)", field, val)
	}
}

func parseNonEmptyString(val any, field string) (string, error) {
	s, ok := val.(string)
	if !ok {
		return "", fmt.Errorf("voice.%s muss eine Zeichenkette sein (%T)", field, val)
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "", fmt.Errorf("voice.%s darf nicht leer sein", field)
	}
	if strings.ContainsAny(trimmed, "\r\n\t\x00") {
		return "", fmt.Errorf("voice.%s enthält unzulässige Steuerzeichen", field)
	}
	return trimmed, nil
}

func validateVoiceURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("voice.url darf nicht leer sein")
	}
	if strings.ContainsAny(trimmed, " \r\n\t\x00") {
		return "", fmt.Errorf("ungültige voice.url %q", raw)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("ungültige voice.url %q: %w", raw, err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") || parsed.Host == "" {
		return "", fmt.Errorf("voice.url %q muss ein gültiges HTTP(S)-Schema mit Host besitzen", raw)
	}
	return trimmed, nil
}

// LoadConfig lädt die Voice-Konfiguration aus core.Config ("voice") und wendet Env-Overrides an.
func (e *Extension) LoadConfig() (Config, error) {
	out := Config{
		Enabled:     DefaultEnabled,
		URL:         DefaultURL,
		Language:    DefaultLanguage,
		FFmpeg:      DefaultFFmpeg,
		InputFormat: DefaultInputFormat,
		Device:      DefaultDevice,
		MaxSeconds:  DefaultMaxSeconds,
		PollMs:      DefaultPollMs,
	}

	cfg := e.config()
	if cfg != nil {
		if rawVoice, ok := cfg.Get("voice"); ok && rawVoice != nil {
			if _, isMap := rawVoice.(map[string]any); !isMap {
				return out, fmt.Errorf("ungültige voice-Konfiguration (%T)", rawVoice)
			}
		}
	}

	if envEnabled := strings.TrimSpace(os.Getenv("S0LITE_VOICE_ENABLED")); envEnabled != "" {
		enabled, err := parseVoiceBool(envEnabled)
		if err != nil {
			return out, err
		}
		out.Enabled = enabled
	} else if cfg != nil {
		if val, ok := cfg.Get("voice", "enabled"); ok && val != nil {
			enabled, err := parseVoiceBool(val)
			if err != nil {
				return out, err
			}
			out.Enabled = enabled
		}
	}

	if !out.Enabled {
		return out, nil
	}

	if envURL := strings.TrimSpace(os.Getenv("S0LITE_VOICE_URL")); envURL != "" {
		validURL, err := validateVoiceURL(envURL)
		if err != nil {
			return out, err
		}
		out.URL = validURL
	} else if cfg != nil {
		if val, ok := cfg.Get("voice", "url"); ok && val != nil {
			s, err := parseNonEmptyString(val, "url")
			if err != nil {
				return out, err
			}
			validURL, err := validateVoiceURL(s)
			if err != nil {
				return out, err
			}
			out.URL = validURL
		}
	}

	if envLang := strings.TrimSpace(os.Getenv("S0LITE_VOICE_LANGUAGE")); envLang != "" {
		lang, err := parseNonEmptyString(envLang, "language")
		if err != nil {
			return out, err
		}
		out.Language = lang
	} else if cfg != nil {
		if val, ok := cfg.Get("voice", "language"); ok && val != nil {
			lang, err := parseNonEmptyString(val, "language")
			if err != nil {
				return out, err
			}
			out.Language = lang
		}
	}

	if cfg != nil {
		if val, ok := cfg.Get("voice", "ffmpeg"); ok && val != nil {
			ff, err := parseNonEmptyString(val, "ffmpeg")
			if err != nil {
				return out, err
			}
			out.FFmpeg = ff
		}
		if val, ok := cfg.Get("voice", "inputFormat"); ok && val != nil {
			inf, err := parseNonEmptyString(val, "inputFormat")
			if err != nil {
				return out, err
			}
			out.InputFormat = inf
		}
	}

	if envDev := strings.TrimSpace(os.Getenv("S0LITE_VOICE_DEVICE")); envDev != "" {
		dev, err := parseNonEmptyString(envDev, "device")
		if err != nil {
			return out, err
		}
		out.Device = dev
	} else if cfg != nil {
		if val, ok := cfg.Get("voice", "device"); ok && val != nil {
			dev, err := parseNonEmptyString(val, "device")
			if err != nil {
				return out, err
			}
			out.Device = dev
		}
	}

	if cfg != nil {
		if val, ok := cfg.Get("voice", "maxSeconds"); ok && val != nil {
			n, err := parsePositiveInt(val, "maxSeconds")
			if err != nil {
				return out, err
			}
			out.MaxSeconds = n
		}
		if val, ok := cfg.Get("voice", "pollMs"); ok && val != nil {
			n, err := parsePositiveInt(val, "pollMs")
			if err != nil {
				return out, err
			}
			out.PollMs = n
		}
	}

	return out, nil
}
