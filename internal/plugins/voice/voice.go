package voice

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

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

func sanitizeTranscript(raw string) string {
	cleaned := core.SanitizeTerminalText(raw)
	var b strings.Builder
	b.Grow(len(cleaned))
	for _, r := range cleaned {
		if r == '\n' || r == '\r' || r == '\t' {
			b.WriteByte(' ')
			continue
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func truncateDisplayWidth(s string, maxCols int) string {
	if maxCols <= 0 || s == "" {
		return ""
	}
	totalWidth := 0
	for _, r := range s {
		if w := core.RuneDisplayWidth(r); w > 0 {
			totalWidth += w
		}
	}
	if totalWidth <= maxCols {
		return s
	}
	if maxCols == 1 {
		return "…"
	}
	limit := maxCols - 1
	var out strings.Builder
	out.Grow(len(s))
	used := 0
	for _, r := range s {
		w := core.RuneDisplayWidth(r)
		if w < 0 {
			w = 0
		}
		if w > 0 && used+w > limit {
			break
		}
		if w == 0 && used >= limit {
			break
		}
		out.WriteRune(r)
		used += w
	}
	out.WriteRune('…')
	return out.String()
}

func sanitizeNote(raw string) string {
	cleaned := core.SanitizeTerminalText(raw)
	var b strings.Builder
	b.Grow(len(cleaned))
	for _, r := range cleaned {
		if r == '\n' || r == '\r' || r == '\t' {
			b.WriteByte(' ')
			continue
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			continue
		}
		b.WriteRune(r)
	}
	collapsed := strings.Join(strings.Fields(b.String()), " ")
	return truncateDisplayWidth(collapsed, maxNoteCols)
}

func computePrefix(draft string) string {
	if draft == "" {
		return ""
	}
	r, _ := utf8.DecodeLastRuneInString(draft)
	if unicode.IsSpace(r) {
		return draft
	}
	return draft + " "
}

func buildTranscribeURL(baseURL, language string, beam int) (string, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("language", language)
	q.Set("beam", strconv.Itoa(beam))
	u.RawQuery = q.Encode()
	return u.String(), nil
}

type httpStatusError struct {
	code int
}

func (e httpStatusError) Error() string {
	return fmt.Sprintf("Transkriptionsdienst meldet Fehler (HTTP %d) – bitte erneut versuchen", e.code)
}

var errInvalidTranscribeResponse = errors.New("ungültige Antwort vom Transkriptionsdienst")

func formatTranscribeError(err error) string {
	if err == nil {
		return ""
	}
	var statusErr httpStatusError
	if errors.As(err, &statusErr) {
		return statusErr.Error()
	}
	if errors.Is(err, errInvalidTranscribeResponse) {
		return "Ungültige Antwort vom Transkriptionsdienst (voice.url prüfen)"
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		if errors.Is(err, context.DeadlineExceeded) || urlErr.Timeout() {
			return "Transkriptionsdienst antwortet nicht rechtzeitig (voice.url prüfen)"
		}
		return "Transkriptionsdienst nicht erreichbar (voice.url prüfen)"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "Transkription hat zu lange gedauert (Zeitlimit überschritten) – bitte erneut versuchen"
	}
	return "Transkription fehlgeschlagen: " + err.Error()
}

func formatRecorderStartError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return "Audio-Aufnahme fehlgeschlagen: ffmpeg nicht gefunden (voice.ffmpeg prüfen)"
	}
	return "Audio-Aufnahme fehlgeschlagen: " + err.Error()
}

func (e *Extension) transcribe(ctx context.Context, cfg Config, pcm []byte, beam int) (string, error) {
	targetURL, err := buildTranscribeURL(cfg.URL, cfg.Language, beam)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(pcm))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/octet-stream")

	resp, err := e.httpClient().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if readErr != nil {
		return "", readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", httpStatusError{code: resp.StatusCode}
	}
	if len(body) > maxResponseBytes {
		return "", errInvalidTranscribeResponse
	}

	var payload struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", fmt.Errorf("%w: %v", errInvalidTranscribeResponse, err)
	}
	return payload.Text, nil
}

type ffmpegRecorder struct {
	cmd        *exec.Cmd
	sigIntWait time.Duration

	mu       sync.Mutex
	buf      bytes.Buffer
	stderr   bytes.Buffer
	stopSent bool
	err      error

	stopOnce sync.Once
	done     chan struct{}
}

func startFFmpegRecorder(cfg Config, sigIntWait time.Duration) (Recorder, error) {
	args := []string{
		"-nostdin",
		"-hide_banner",
		"-loglevel", "error",
		"-f", cfg.InputFormat,
		"-i", cfg.Device,
		"-ac", "1",
		"-ar", "16000",
		"-f", "s16le",
		"-acodec", "pcm_s16le",
		"pipe:1",
	}
	cmd := exec.Command(cfg.FFmpeg, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	rec := &ffmpegRecorder{
		cmd:        cmd,
		sigIntWait: sigIntWait,
		done:       make(chan struct{}),
	}

	go func() {
		defer close(rec.done)

		var pipeWG sync.WaitGroup
		pipeWG.Add(2)

		go func() {
			defer pipeWG.Done()
			tmp := make([]byte, 4096)
			for {
				n, readErr := stdout.Read(tmp)
				if n > 0 {
					rec.mu.Lock()
					rec.buf.Write(tmp[:n])
					rec.mu.Unlock()
				}
				if readErr != nil {
					return
				}
			}
		}()

		go func() {
			defer pipeWG.Done()
			tmp := make([]byte, 1024)
			for {
				n, readErr := stderr.Read(tmp)
				if n > 0 {
					rec.mu.Lock()
					if rec.stderr.Len() < maxStderrBytes {
						rem := maxStderrBytes - rec.stderr.Len()
						if n > rem {
							n = rem
						}
						rec.stderr.Write(tmp[:n])
					}
					rec.mu.Unlock()
				}
				if readErr != nil {
					return
				}
			}
		}()

		pipeWG.Wait()
		waitErr := cmd.Wait()

		rec.mu.Lock()
		if !rec.stopSent && waitErr != nil {
			errMsg := sanitizeNote(rec.stderr.String())
			if errMsg != "" {
				rec.err = fmt.Errorf("%w (%s)", waitErr, errMsg)
			} else {
				rec.err = waitErr
			}
		}
		rec.mu.Unlock()
	}()

	return rec, nil
}

func (r *ffmpegRecorder) Snapshot() []byte {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.buf.Len() == 0 {
		return nil
	}
	cp := make([]byte, r.buf.Len())
	copy(cp, r.buf.Bytes())
	return cp
}

func (r *ffmpegRecorder) Done() <-chan struct{} {
	if r == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return r.done
}

func (r *ffmpegRecorder) Err() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

func (r *ffmpegRecorder) Stop(ctx context.Context) ([]byte, error) {
	if r == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	r.stopOnce.Do(func() {
		r.mu.Lock()
		r.stopSent = true
		r.mu.Unlock()
		if r.cmd != nil && r.cmd.Process != nil {
			if ctx.Err() != nil {
				_ = r.cmd.Process.Kill()
			} else {
				_ = r.cmd.Process.Signal(syscall.SIGINT)
			}
		}
	})

	if ctx.Err() != nil {
		if r.cmd != nil && r.cmd.Process != nil {
			_ = r.cmd.Process.Kill()
		}
		<-r.done
		return r.Snapshot(), ctx.Err()
	}

	waitDur := r.sigIntWait
	if waitDur <= 0 {
		waitDur = defaultSigIntWait
	}
	timer := time.NewTimer(waitDur)
	defer timer.Stop()

	select {
	case <-r.done:
	case <-timer.C:
		if r.cmd != nil && r.cmd.Process != nil {
			_ = r.cmd.Process.Kill()
		}
		<-r.done
	case <-ctx.Done():
		if r.cmd != nil && r.cmd.Process != nil {
			_ = r.cmd.Process.Kill()
		}
		<-r.done
		return r.Snapshot(), ctx.Err()
	}

	return r.Snapshot(), r.Err()
}

func (e *Extension) startRecorder(ctx context.Context, cfg Config) (Recorder, error) {
	if e != nil && e.NewRecorder != nil {
		return e.NewRecorder(ctx, cfg)
	}
	return startFFmpegRecorder(cfg, e.sigIntWait())
}

func killRecorder(rec Recorder) {
	if rec == nil {
		return
	}
	killCtx, killCancel := context.WithCancel(context.Background())
	killCancel()
	_, _ = rec.Stop(killCtx)
}

func (e *Extension) startRecording(box *extensions.Box, cfg Config) {
	draft := box.Text
	prefix := computePrefix(draft)

	e.mu.Lock()
	if e.stopped || e.state != stateIdle {
		e.mu.Unlock()
		return
	}
	e.sessionID++
	sid := e.sessionID
	cancelCtx, cancelFn := context.WithCancel(context.Background())
	finishCh := make(chan struct{})
	e.state = stateRecording
	e.draft = draft
	e.prefix = prefix
	e.box = box
	e.cancelFunc = cancelFn
	e.finishCh = finishCh
	e.clearErrorNoteLocked()
	e.enterGuardUntil = time.Time{}
	e.wg.Add(1)
	e.mu.Unlock()

	rec, err := e.startRecorder(cancelCtx, cfg)
	if err != nil {
		cancelFn()
		note := formatRecorderStartError(err)
		e.mu.Lock()
		if e.sessionID == sid {
			e.state = stateIdle
			e.box = nil
			e.rec = nil
			e.cancelFunc = nil
			e.finishCh = nil
			e.setErrorNoteLocked(note, false)
		}
		e.mu.Unlock()
		e.wg.Done()
		e.refresh()
		return
	}

	e.mu.Lock()
	if e.stopped || e.sessionID != sid || e.state != stateRecording {
		e.mu.Unlock()
		cancelFn()
		killRecorder(rec)
		e.wg.Done()
		return
	}
	e.rec = rec
	e.mu.Unlock()

	go e.runRecordingSession(cancelCtx, sid, rec, finishCh, box, draft, prefix, cfg)
	e.refresh()
}

func (e *Extension) runRecordingSession(
	cancelCtx context.Context,
	sid uint64,
	rec Recorder,
	finishCh <-chan struct{},
	box *extensions.Box,
	draft string,
	prefix string,
	cfg Config,
) {
	defer e.wg.Done()

	liveCtx, liveCancel := context.WithCancel(cancelCtx)
	defer liveCancel()

	var liveWG sync.WaitGroup
	liveWG.Add(1)
	go func() {
		defer liveWG.Done()
		e.runLivePollLoop(liveCtx, sid, rec, box, prefix, cfg)
	}()

	maxCh, stopMax := e.newTimer(time.Duration(cfg.MaxSeconds) * time.Second)
	defer stopMax()

	select {
	case <-cancelCtx.Done():
		liveCancel()
		liveWG.Wait()
		stopMax()
		killRecorder(rec)
		return

	case <-finishCh:
		liveCancel()
		liveWG.Wait()
		stopMax()
		if !e.isPluginActive() {
			killRecorder(rec)
			e.discardInactiveSession(sid, box, draft)
			return
		}
		e.runFinalization(sid, rec, box, draft, prefix, cfg)
		return

	case <-maxCh:
		liveCancel()
		liveWG.Wait()
		if !e.isPluginActive() {
			killRecorder(rec)
			e.discardInactiveSession(sid, box, draft)
			return
		}
		if e.transitionToFinalizingFromWatcher(sid) {
			e.refresh()
			e.runFinalization(sid, rec, box, draft, prefix, cfg)
			return
		}
		killRecorder(rec)
		return

	case <-rec.Done():
		liveCancel()
		liveWG.Wait()
		stopMax()
		if !e.isPluginActive() {
			e.discardInactiveSession(sid, box, draft)
			return
		}
		e.mu.Lock()
		alreadyFinalizing := e.sessionID == sid && e.state == stateFinalizing && !e.stopped
		e.mu.Unlock()
		if alreadyFinalizing {
			e.runFinalization(sid, rec, box, draft, prefix, cfg)
			return
		}
		msg := "Audio-Aufnahme unerwartet beendet"
		if recErr := rec.Err(); recErr != nil {
			msg = "Audio-Aufnahme fehlgeschlagen: " + recErr.Error()
		}
		e.failSession(sid, box, draft, msg)
		return
	}
}

func (e *Extension) runLivePollLoop(
	liveCtx context.Context,
	sid uint64,
	rec Recorder,
	box *extensions.Box,
	prefix string,
	cfg Config,
) {
	pollDur := time.Duration(cfg.PollMs) * time.Millisecond
	lastText := ""

	for {
		tickCh, stopTick := e.newTimer(pollDur)
		select {
		case <-liveCtx.Done():
			stopTick()
			return
		case <-tickCh:
		}

		if !e.isPluginActive() {
			e.cancelActiveSession(true)
			return
		}

		pcm := rec.Snapshot()
		if len(pcm) < MinAudioBytes {
			continue
		}

		reqCtx, reqCancel := context.WithTimeout(liveCtx, e.pollTimeout())
		rawText, err := e.transcribe(reqCtx, cfg, pcm, 1)
		reqCancel()
		if err != nil || liveCtx.Err() != nil {
			// Transiente Live-Fehler still verwerfen.
			continue
		}

		if !e.isPluginActive() {
			e.cancelActiveSession(true)
			return
		}

		clean := sanitizeTranscript(rawText)
		if clean == "" || clean == lastText {
			continue
		}

		e.mu.Lock()
		stillActive := !e.stopped && e.sessionID == sid && e.state == stateRecording && liveCtx.Err() == nil
		if stillActive {
			lastText = clean
			if box != nil {
				box.SetText(prefix + clean)
			}
		}
		e.mu.Unlock()
		if !stillActive {
			return
		}
	}
}

func (e *Extension) transitionToFinalizingFromWatcher(sid uint64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopped || e.sessionID != sid {
		return false
	}
	if e.state == stateRecording {
		e.state = stateFinalizing
		e.finishCh = nil
		return true
	}
	return e.state == stateFinalizing
}

func (e *Extension) discardInactiveSession(sid uint64, box *extensions.Box, draft string) {
	e.mu.Lock()
	if e.stopped || e.sessionID != sid {
		e.mu.Unlock()
		return
	}
	cancel := e.cancelFunc
	fc := e.finalCancel
	e.state = stateIdle
	e.sessionID++
	e.rec = nil
	e.cancelFunc = nil
	e.finalCancel = nil
	e.finishCh = nil
	e.box = nil
	e.clearErrorNoteLocked()
	e.enterGuardUntil = time.Time{}
	if box != nil {
		box.SetText(draft)
	}
	e.mu.Unlock()

	if fc != nil {
		fc()
	}
	if cancel != nil {
		cancel()
	}
	e.refresh()
}

func (e *Extension) failSession(sid uint64, box *extensions.Box, draft, reason string) {
	e.mu.Lock()
	if e.stopped || e.sessionID != sid {
		e.mu.Unlock()
		return
	}
	e.state = stateIdle
	e.rec = nil
	e.cancelFunc = nil
	e.finalCancel = nil
	e.finishCh = nil
	e.box = nil
	e.setErrorNoteLocked(reason, false)
	if box != nil {
		box.SetText(draft)
	}
	e.mu.Unlock()

	e.refresh()
}

func (e *Extension) runFinalization(
	sid uint64,
	rec Recorder,
	box *extensions.Box,
	draft string,
	prefix string,
	cfg Config,
) {
	if !e.isPluginActive() {
		killRecorder(rec)
		e.discardInactiveSession(sid, box, draft)
		return
	}

	finalCtx, finalCancel := context.WithTimeout(context.Background(), e.finalTimeout())
	defer finalCancel()

	e.mu.Lock()
	if e.stopped || e.sessionID != sid || e.state != stateFinalizing {
		e.mu.Unlock()
		killRecorder(rec)
		return
	}
	e.finalCancel = finalCancel
	e.mu.Unlock()

	pcm, stopErr := rec.Stop(finalCtx)
	if !e.isPluginActive() {
		e.discardInactiveSession(sid, box, draft)
		return
	}
	if ctxErr := finalCtx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			e.failSession(sid, box, draft, "Aufnahme konnte nicht rechtzeitig beendet werden – bitte erneut versuchen")
		}
		return
	}
	if stopErr != nil {
		e.failSession(sid, box, draft, "Audio-Aufnahme fehlgeschlagen: "+stopErr.Error())
		return
	}
	if len(pcm) < MinAudioBytes {
		e.failSession(sid, box, draft, "Aufnahme zu kurz (mindestens ca. 0,1 s Sprache nötig) – bitte länger sprechen")
		return
	}

	rawText, err := e.transcribe(finalCtx, cfg, pcm, 3)
	if !e.isPluginActive() {
		e.discardInactiveSession(sid, box, draft)
		return
	}
	if ctxErr := finalCtx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			e.failSession(sid, box, draft, "Transkription hat zu lange gedauert (Zeitlimit überschritten) – bitte erneut versuchen")
		}
		return
	}
	if err != nil {
		e.failSession(sid, box, draft, formatTranscribeError(err))
		return
	}

	clean := sanitizeTranscript(rawText)
	if clean == "" {
		e.failSession(sid, box, draft, "Keine Sprache erkannt – bitte deutlicher sprechen oder Mikrofon prüfen")
		return
	}

	if !e.isPluginActive() {
		e.discardInactiveSession(sid, box, draft)
		return
	}

	e.mu.Lock()
	if e.stopped || e.sessionID != sid || e.state != stateFinalizing {
		e.mu.Unlock()
		return
	}
	if ctxErr := finalCtx.Err(); ctxErr != nil {
		e.mu.Unlock()
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			e.failSession(sid, box, draft, "Transkription hat zu lange gedauert (Zeitlimit überschritten) – bitte erneut versuchen")
		}
		return
	}
	e.state = stateIdle
	e.rec = nil
	e.cancelFunc = nil
	e.finalCancel = nil
	e.finishCh = nil
	e.box = nil
	e.clearErrorNoteLocked()
	e.enterGuardUntil = e.now().Add(EnterGuardDuration)
	if box != nil {
		box.SetText(prefix + clean)
	}
	e.mu.Unlock()

	e.refresh()
}

func (e *Extension) triggerFinish() {
	e.mu.Lock()
	if e.state != stateRecording {
		e.mu.Unlock()
		return
	}
	e.state = stateFinalizing
	ch := e.finishCh
	e.finishCh = nil
	e.mu.Unlock()

	if ch != nil {
		close(ch)
	}
	e.refresh()
}

func (e *Extension) cancelActiveSession(restoreDraft bool) bool {
	e.mu.Lock()
	if e.state == stateIdle {
		e.mu.Unlock()
		return false
	}
	draft := e.draft
	box := e.box
	cancel := e.cancelFunc
	fc := e.finalCancel
	e.state = stateIdle
	e.sessionID++
	e.rec = nil
	e.cancelFunc = nil
	e.finalCancel = nil
	e.finishCh = nil
	e.box = nil
	e.clearErrorNoteLocked()
	e.enterGuardUntil = time.Time{}
	if restoreDraft && box != nil {
		box.SetText(draft)
	}
	e.mu.Unlock()

	if fc != nil {
		fc()
	}
	if cancel != nil {
		cancel()
	}
	e.refresh()
	return true
}

// Stop beendet alle laufenden Aufnahmen, HTTP-Requests und Hintergrund-Goroutinen sauber.
func (e *Extension) Stop() {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.stopped = true
	cancel := e.cancelFunc
	fc := e.finalCancel
	e.state = stateIdle
	e.sessionID++
	e.rec = nil
	e.cancelFunc = nil
	e.finalCancel = nil
	e.finishCh = nil
	e.box = nil
	e.clearErrorNoteLocked()
	e.enterGuardUntil = time.Time{}
	e.mu.Unlock()

	if fc != nil {
		fc()
	}
	if cancel != nil {
		cancel()
	}
	e.wg.Wait()
}

func shouldClearErrorNoteOnKey(keyName string) bool {
	switch keyName {
	case "char", "paste", "enter", "backspace", "delete",
		"ctrl+backspace", "alt+backspace", "ctrl+w",
		"ctrl+delete", "alt+d", "ctrl+c", "ctrl+d":
		return true
	default:
		return false
	}
}

func (e *Extension) onInputKey(call *core.Call) error {
	if call == nil || call.HasResult() || !e.isPluginActive() {
		return nil
	}
	if len(call.Args) < 2 {
		return nil
	}
	box, _ := call.Args[0].(*extensions.Box)
	key, _ := call.Args[1].(extensions.KeyEvent)

	if box == nil || !box.Session || box.KeysOnly {
		return nil
	}

	keyName := strings.ToLower(strings.TrimSpace(key.Name))

	e.mu.Lock()
	st := e.state
	guardUntil := e.enterGuardUntil
	stopped := e.stopped
	hasErrNote := e.errorNote != ""
	errIsConfig := e.errorNoteIsConfig
	if hasErrNote && !e.errorNoteUntil.IsZero() && !e.now().Before(e.errorNoteUntil) {
		e.clearErrorNoteLocked()
		hasErrNote = false
		errIsConfig = false
	}
	e.mu.Unlock()
	if stopped {
		return nil
	}

	switch st {
	case stateRecording:
		switch keyName {
		case "f5":
			if !key.Repeat {
				e.triggerFinish()
			}
			call.SetResult(true)
		case "enter":
			e.triggerFinish()
			call.SetResult(true)
		case "esc", "ctrl+c":
			e.cancelActiveSession(true)
			call.SetResult(true)
		}
		return nil

	case stateFinalizing:
		switch keyName {
		case "f5", "enter":
			call.SetResult(true)
		case "esc", "ctrl+c":
			e.cancelActiveSession(true)
			call.SetResult(true)
		}
		return nil

	default: // stateIdle
		if e.turnActive() {
			return nil
		}
		switch keyName {
		case "esc":
			if hasErrNote {
				vcfg, cfgErr := e.LoadConfig()
				visible := cfgErr != nil || (vcfg.Enabled && !errIsConfig)
				e.mu.Lock()
				if e.state == stateIdle && e.errorNote != "" {
					e.clearErrorNoteLocked()
				}
				e.mu.Unlock()
				if visible {
					e.refresh()
					call.SetResult(true)
				}
			}
			return nil

		case "f5":
			vcfg, cfgErr := e.LoadConfig()
			if cfgErr != nil {
				if key.Repeat {
					call.SetResult(true)
					return nil
				}
				e.mu.Lock()
				if e.state == stateIdle && !e.stopped {
					e.setErrorNoteLocked("Voice-Konfiguration ungültig: "+cfgErr.Error()+" (config.json / S0LITE_VOICE_* prüfen)", true)
				}
				e.mu.Unlock()
				e.refresh()
				call.SetResult(true)
				return nil
			}
			if !vcfg.Enabled {
				return nil
			}
			if key.Repeat {
				call.SetResult(true)
				return nil
			}
			e.startRecording(box, vcfg)
			call.SetResult(true)
			return nil

		case "enter":
			if !guardUntil.IsZero() && e.now().Before(guardUntil) {
				if vcfg, cfgErr := e.LoadConfig(); cfgErr == nil && vcfg.Enabled {
					call.SetResult(true)
					return nil
				}
			}
			if hasErrNote {
				e.mu.Lock()
				if e.state == stateIdle && e.errorNote != "" {
					e.clearErrorNoteLocked()
				}
				e.mu.Unlock()
				e.refresh()
			}
			return nil

		default:
			if hasErrNote && shouldClearErrorNoteOnKey(keyName) {
				e.mu.Lock()
				if e.state == stateIdle && e.errorNote != "" {
					e.clearErrorNoteLocked()
				}
				e.mu.Unlock()
				e.refresh()
			}
		}
		return nil
	}
}

func (e *Extension) onInputNotes(call *core.Call) error {
	if call == nil || !e.isPluginActive() {
		return nil
	}
	vcfg, cfgErr := e.LoadConfig()
	if cfgErr == nil && !vcfg.Enabled {
		return nil
	}

	e.mu.Lock()
	st := e.state
	errNote := e.errorNote
	errIsConfig := e.errorNoteIsConfig
	if errNote != "" && !e.errorNoteUntil.IsZero() && !e.now().Before(e.errorNoteUntil) {
		e.clearErrorNoteLocked()
		errNote = ""
		errIsConfig = false
	} else if st == stateIdle && errNote != "" && errIsConfig && cfgErr == nil {
		e.clearErrorNoteLocked()
		errNote = ""
		errIsConfig = false
	}
	e.mu.Unlock()

	var line string
	var color string
	switch st {
	case stateRecording:
		line = NoteRecording
		color = "highlight"
	case stateFinalizing:
		line = NoteFinalizing
		color = "muted"
	default:
		if errNote == "" {
			return nil
		}
		line = errNote
		color = "warning"
	}

	painted := e.ui().Paint(line, color, false)
	if len(call.Args) > 0 {
		if dst, ok := call.Args[0].(*[]string); ok && dst != nil {
			*dst = append(*dst, painted)
			return nil
		}
	}
	if res, ok := call.Result.([]string); ok {
		call.SetResult(append(res, painted))
	} else if !call.HasResult() {
		call.SetResult([]string{painted})
	}
	return nil
}

func (e *Extension) onKernelConfigure(_ *core.Call) error {
	vcfg, err := e.LoadConfig()
	if err == nil {
		if !vcfg.Enabled {
			e.cancelActiveSession(true)
			e.mu.Lock()
			if e.errorNote != "" {
				e.clearErrorNoteLocked()
			}
			e.mu.Unlock()
			return nil
		}
		e.mu.Lock()
		cleared := false
		if e.errorNoteIsConfig && e.errorNote != "" {
			e.clearErrorNoteLocked()
			cleared = true
		}
		e.mu.Unlock()
		if cleared {
			e.refresh()
		}
	}
	return nil
}

func (e *Extension) onChatEnd(_ *core.Call) error {
	e.mu.Lock()
	e.clearErrorNoteLocked()
	e.enterGuardUntil = time.Time{}
	e.mu.Unlock()
	e.cancelActiveSession(false)
	return nil
}

// RegisterHooks registriert alle Hooks von s0lite/voice direkt auf hooks.
func (e *Extension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.Before("input.key", -10, e.onInputKey)
	hooks.After("input.notes", 0, e.onInputNotes)
	hooks.After("kernel.configure", 0, e.onKernelConfigure)
	hooks.After("chat.end", 0, e.onChatEnd)
}

// Register registriert Hooks (und etwaige Commands) der Voice-Extension.
func (e *Extension) Register(hooks *core.HookRegistry, _ *core.CommandRegistry) {
	e.RegisterHooks(hooks)
}

// Plugin liefert das gebündelte Plugin s0lite/voice für die PluginRegistry.
func (e *Extension) Plugin() core.Plugin {
	return core.Plugin{
		Name: PluginName,
		Meta: core.PluginMeta{
			Title:       "Voice",
			Description: "Lokales Live-Sprachdiktat via F5/Enter/Esc/Ctrl+C",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			e.registeredAsPlugin.Store(true)
			reg.Before("input.key", -10, e.onInputKey)
			reg.After("input.notes", 0, e.onInputNotes)
			reg.After("kernel.configure", 0, e.onKernelConfigure)
			reg.After("chat.end", 0, e.onChatEnd)
		},
	}
}
