package voice

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
)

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
	if h := e.hooks(); h != nil {
		_, _ = h.Invoke("stats.record", nil, "plugin", PluginName, true, time.Duration(0))
	}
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
