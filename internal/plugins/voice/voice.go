package voice

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/core"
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
	Input        core.InputPort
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
	box               core.InputBoxPort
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
	inp core.InputPort,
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

func (e *Extension) config() *core.Config {
	if e == nil {
		return core.ResolveConfig(nil, nil)
	}
	return core.ResolveConfig(e.Config, e.Kernel)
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
	e.errorNoteUntil = core.Now(e.Now).Add(ttl)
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
	if !e.errorNoteUntil.IsZero() && core.Now(e.Now).Before(e.errorNoteUntil) {
		e.mu.Unlock()
		return
	}
	e.clearErrorNoteLocked()
	e.mu.Unlock()
	e.refresh()
}

func (e *Extension) isPluginActive() bool {
	return e != nil && core.IsPluginActive(e.registeredAsPlugin.Load(), e.Kernel.PluginRegistry(), PluginName)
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

func applyVoiceStringOption(cfg *core.Config, envKey, field string, dst *string) error {
	if envKey != "" {
		if envVal := strings.TrimSpace(os.Getenv(envKey)); envVal != "" {
			v, err := parseNonEmptyString(envVal, field)
			if err != nil {
				return err
			}
			*dst = v
			return nil
		}
	}
	if cfg == nil {
		return nil
	}
	if val, ok := cfg.Get("voice", field); ok && val != nil {
		v, err := parseNonEmptyString(val, field)
		if err != nil {
			return err
		}
		*dst = v
	}
	return nil
}

func applyVoicePositiveIntOption(cfg *core.Config, field string, dst *int) error {
	if cfg == nil {
		return nil
	}
	if val, ok := cfg.Get("voice", field); ok && val != nil {
		n, err := parsePositiveInt(val, field)
		if err != nil {
			return err
		}
		*dst = n
	}
	return nil
}

func parsePositiveInt(val any, field string) (int, error) {
	n, ok := core.ParseIntValue(val)
	if !ok {
		return 0, fmt.Errorf("voice.%s muss eine positive Ganzzahl sein (%v)", field, val)
	}
	if n <= 0 {
		return 0, fmt.Errorf("voice.%s muss > 0 sein (bekam %d)", field, n)
	}
	return n, nil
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

	if err := applyVoiceStringOption(cfg, "S0LITE_VOICE_LANGUAGE", "language", &out.Language); err != nil {
		return out, err
	}
	if err := applyVoiceStringOption(cfg, "", "ffmpeg", &out.FFmpeg); err != nil {
		return out, err
	}
	if err := applyVoiceStringOption(cfg, "", "inputFormat", &out.InputFormat); err != nil {
		return out, err
	}
	if err := applyVoiceStringOption(cfg, "S0LITE_VOICE_DEVICE", "device", &out.Device); err != nil {
		return out, err
	}
	if err := applyVoicePositiveIntOption(cfg, "maxSeconds", &out.MaxSeconds); err != nil {
		return out, err
	}
	if err := applyVoicePositiveIntOption(cfg, "pollMs", &out.PollMs); err != nil {
		return out, err
	}

	return out, nil
}
