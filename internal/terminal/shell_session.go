package terminal

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Sternrassler/s0lite/internal/core"
)

type Shell struct {
	id      int
	manager *Manager

	startMu sync.Mutex
	turnSem chan struct{}
	mu      sync.Mutex

	pty        *PTY
	scriptPath string
	booting    bool
	readyCh    chan struct{}
	readerDone chan struct{}
	closedCh   chan struct{}

	exited        bool
	killed        bool
	retired       bool
	running       bool
	bg            bool
	fgWaiting     bool
	cmdText       string
	startedAt     time.Time
	rawBuf        []byte
	deltaStart    int
	doneCh        chan struct{}
	notifyCh      chan struct{}
	cmdResult     Result
	pendingResult *Result
}

func newShell(id int, mgr *Manager) *Shell {
	return &Shell{
		id:      id,
		manager: mgr,
		turnSem: make(chan struct{}, 1),
	}
}

func (s *Shell) ensureStarted(ctx context.Context) error {
	s.startMu.Lock()
	defer s.startMu.Unlock()

	s.mu.Lock()
	if s.retired {
		s.mu.Unlock()
		return errors.New("[session closed]")
	}
	if s.pty != nil && !s.exited {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	// Alte Reste vor Neustart vollständig aufräumen.
	s.closeInternal(false)

	scriptFile, err := os.CreateTemp("", "s0lite-*.sh")
	if err != nil {
		return fmt.Errorf("Temporäres Skript erstellen: %w", err)
	}
	scriptPath := scriptFile.Name()
	_ = scriptFile.Close()
	_ = os.Chmod(scriptPath, 0o600)

	var hooks *core.HookRegistry
	var dir string
	if s.manager != nil {
		hooks = s.manager.hooks
		dir = s.manager.Dir()
	}

	p, err := SpawnPTY(ctx, hooks, dir)
	if err != nil {
		_ = os.Remove(scriptPath)
		return err
	}

	readyCh := make(chan struct{})
	readerDone := make(chan struct{})
	closedCh := make(chan struct{})

	s.mu.Lock()
	if s.retired {
		s.mu.Unlock()
		_ = p.Close()
		_ = os.Remove(scriptPath)
		return errors.New("[session closed]")
	}
	s.pty = p
	s.scriptPath = scriptPath
	s.booting = true
	s.readyCh = readyCh
	s.readerDone = readerDone
	s.closedCh = closedCh
	s.exited = false
	s.killed = false
	s.running = false
	s.bg = false
	s.fgWaiting = false
	s.rawBuf = s.rawBuf[:0]
	s.deltaStart = 0
	s.pendingResult = nil
	s.mu.Unlock()

	go s.readLoop(p, readyCh, readerDone)

	bootTimer := time.NewTimer(5 * time.Second)
	defer bootTimer.Stop()
	select {
	case <-readyCh:
		s.mu.Lock()
		exited := s.exited || s.retired
		s.mu.Unlock()
		if exited {
			return errors.New("Shell wurde beim Start beendet")
		}
		return nil
	case <-closedCh:
		return errors.New("[session closed]")
	case <-ctx.Done():
		s.closeInternal(true)
		return ctx.Err()
	case <-bootTimer.C:
		s.closeInternal(true)
		return errors.New("Timeout beim Warten auf initialen Shell-Prompt")
	}
}

func (s *Shell) compactRawBufLocked() {
	const maxRawBytes = 128 * 1024
	const keepHead = 32 * 1024
	const keepTail = 64 * 1024
	const sep = "\n...[truncated]...\n"
	if len(s.rawBuf) <= maxRawBytes {
		return
	}
	headEnd := keepHead
	for headEnd > 0 && !utf8.RuneStart(s.rawBuf[headEnd]) {
		headEnd--
	}
	tailStart := len(s.rawBuf) - keepTail
	for tailStart < len(s.rawBuf) && !utf8.RuneStart(s.rawBuf[tailStart]) {
		tailStart++
	}
	compacted := make([]byte, 0, headEnd+len(sep)+len(s.rawBuf)-tailStart)
	compacted = append(compacted, s.rawBuf[:headEnd]...)
	compacted = append(compacted, sep...)
	compacted = append(compacted, s.rawBuf[tailStart:]...)
	s.rawBuf = compacted
	if s.deltaStart >= tailStart {
		s.deltaStart = headEnd + len(sep) + (s.deltaStart - tailStart)
		if s.deltaStart > len(s.rawBuf) {
			s.deltaStart = len(s.rawBuf)
		}
	} else if s.deltaStart > headEnd {
		s.deltaStart = headEnd + len(sep)
	}
}

func (s *Shell) readLoop(p *PTY, readyCh, readerDone chan struct{}) {
	defer close(readerDone)
	var readyOnce sync.Once
	markReady := func() {
		readyOnce.Do(func() {
			close(readyCh)
		})
	}

	buf := make([]byte, 4096)
	for {
		n, err := p.Master.Read(buf)
		if n > 0 {
			s.handleChunk(p, buf[:n], markReady)
		}
		if err != nil {
			s.handleEOF(p, markReady)
			return
		}
	}
}

func (s *Shell) handleChunk(p *PTY, chunk []byte, markReady func()) {
	var bgDone *BackgroundCompletion

	s.mu.Lock()
	if s.pty != p {
		s.mu.Unlock()
		return
	}
	s.rawBuf = append(s.rawBuf, chunk...)
	s.compactRawBufLocked()

	if s.booting {
		cleaned := Clean(string(s.rawBuf))
		if p.MarkerRe.MatchString(cleaned) {
			s.booting = false
			s.rawBuf = s.rawBuf[:0]
			s.deltaStart = 0
			s.mu.Unlock()
			markReady()
			return
		}
		s.mu.Unlock()
		return
	}

	if s.running {
		cleaned := Clean(string(s.rawBuf))
		if loc := p.MarkerRe.FindStringSubmatchIndex(cleaned); loc != nil {
			code, _ := strconv.Atoi(cleaned[loc[2]:loc[3]])
			markerText := cleaned[loc[0]:loc[1]]
			out := s.extractOutputBeforeMarkerLocked(cleaned, loc[0], markerText)
			res := Result{
				Output:   out,
				OK:       BoolPtr(code == 0),
				ExitCode: code,
			}
			wasBG := s.bg && !s.fgWaiting && !s.killed
			wasTimeout := !s.bg && !s.fgWaiting && !s.killed
			s.running = false
			s.bg = false
			s.fgWaiting = false
			s.cmdResult = res
			if wasTimeout {
				cp := res
				s.pendingResult = &cp
			}
			s.rawBuf = s.rawBuf[:0]
			s.deltaStart = 0
			if s.doneCh != nil {
				close(s.doneCh)
				s.doneCh = nil
			}
			if wasBG {
				bgDone = &BackgroundCompletion{
					Session:  s.id,
					Output:   res.Output,
					OK:       code == 0,
					ExitCode: code,
				}
			}
		} else if s.notifyCh != nil {
			select {
			case s.notifyCh <- struct{}{}:
			default:
			}
		}
	}
	s.mu.Unlock()

	if bgDone != nil && s.manager != nil {
		s.manager.pushEnded(*bgDone)
	}
}

func (s *Shell) extractOutputBeforeMarkerLocked(fullClean string, markerIdx int, markerText string) string {
	maxOut := MaxOutputChars
	if s.manager != nil {
		maxOut = s.manager.captureMaxOutput()
	}
	if s.deltaStart == 0 {
		out := strings.TrimRight(fullClean[:markerIdx], "\n")
		return limitOutput(out, maxOut)
	}
	if s.deltaStart <= len(s.rawBuf) {
		deltaClean := Clean(string(s.rawBuf[s.deltaStart:]))
		if strings.HasSuffix(deltaClean, markerText) {
			out := strings.TrimSuffix(deltaClean, markerText)
			out = strings.TrimRight(out, "\n")
			return limitOutput(out, maxOut)
		}
	}
	return ""
}

func (s *Shell) handleEOF(p *PTY, markReady func()) {
	var bgDone *BackgroundCompletion

	s.mu.Lock()
	if s.pty != p {
		s.mu.Unlock()
		return
	}
	s.exited = true
	if s.booting {
		s.booting = false
		s.mu.Unlock()
		markReady()
		return
	}
	if s.running {
		maxOut := MaxOutputChars
		if s.manager != nil {
			maxOut = s.manager.captureMaxOutput()
		}
		var out string
		if s.deltaStart <= len(s.rawBuf) {
			out = strings.TrimRight(Clean(string(s.rawBuf[s.deltaStart:])), "\n")
			out = limitOutput(out, maxOut)
		}
		if out == "" {
			out = "[shell exited]"
		} else {
			out += "\n[shell exited]"
		}
		res := Result{
			Output:   out,
			OK:       BoolPtr(false),
			ExitCode: 1,
		}
		wasBG := s.bg && !s.fgWaiting && !s.killed
		wasTimeout := !s.bg && !s.fgWaiting && !s.killed
		s.running = false
		s.bg = false
		s.fgWaiting = false
		s.cmdResult = res
		if wasTimeout {
			cp := res
			s.pendingResult = &cp
		}
		s.rawBuf = s.rawBuf[:0]
		s.deltaStart = 0
		if s.doneCh != nil {
			close(s.doneCh)
			s.doneCh = nil
		}
		if wasBG {
			bgDone = &BackgroundCompletion{
				Session:  s.id,
				Output:   res.Output,
				OK:       false,
				ExitCode: 1,
			}
		}
	}
	s.mu.Unlock()

	if bgDone != nil && s.manager != nil {
		s.manager.pushEnded(*bgDone)
	}
}

func (s *Shell) snapshotDeltaLocked() string {
	if s.deltaStart >= len(s.rawBuf) {
		return ""
	}
	raw := string(s.rawBuf[s.deltaStart:])
	maxOut := MaxOutputChars
	if s.manager != nil {
		maxOut = s.manager.captureMaxOutput()
	}
	return limitOutput(Clean(raw), maxOut)
}

func (s *Shell) consumeDeltaLocked() string {
	if s.deltaStart >= len(s.rawBuf) {
		return ""
	}
	end := len(s.rawBuf)
	// Teilweisen Marker nicht abschneiden.
	tail := string(s.rawBuf[s.deltaStart:])
	if idx := strings.LastIndex(tail, "[s0:"); idx >= 0 {
		if !strings.ContainsRune(tail[idx:], ']') {
			end = s.deltaStart + idx
		}
	} else {
		for _, prefix := range []string{"[s0", "[s", "["} {
			if strings.HasSuffix(tail, prefix) {
				end = len(s.rawBuf) - len(prefix)
				break
			}
		}
	}
	if end <= s.deltaStart {
		return ""
	}
	raw := string(s.rawBuf[s.deltaStart:end])
	s.deltaStart = end
	maxOut := MaxOutputChars
	if s.manager != nil {
		maxOut = s.manager.captureMaxOutput()
	}
	return limitOutput(Clean(raw), maxOut)
}

// Close beendet die Shell-Prozessgruppe, schließt das PTY und löscht das temporäre Skript.
func (s *Shell) Close() {
	s.closeInternal(true)
}

func (s *Shell) retire() {
	s.mu.Lock()
	s.retired = true
	s.mu.Unlock()
	s.closeInternal(true)
}

func (s *Shell) closeInternal(killed bool) {
	s.mu.Lock()
	if killed {
		s.killed = true
	}
	pty := s.pty
	scriptPath := s.scriptPath
	readerDone := s.readerDone
	closedCh := s.closedCh
	doneCh := s.doneCh
	if s.running || doneCh != nil {
		s.cmdResult = Result{
			Output:   "[session closed]",
			OK:       BoolPtr(false),
			ExitCode: 1,
		}
	}
	s.pty = nil
	s.scriptPath = ""
	s.readerDone = nil
	s.closedCh = nil
	s.doneCh = nil
	s.running = false
	s.bg = false
	s.fgWaiting = false
	s.rawBuf = s.rawBuf[:0]
	s.deltaStart = 0
	s.pendingResult = nil
	if closedCh != nil {
		close(closedCh)
	}
	if doneCh != nil {
		close(doneCh)
	}
	s.mu.Unlock()

	if pty != nil {
		_ = pty.Close()
	}
	if readerDone != nil {
		<-readerDone
	}
	if scriptPath != "" {
		_ = os.Remove(scriptPath)
	}
}

func formatInputPayload(input string) string {
	if input == "\n" {
		return "\n"
	}
	if strings.Contains(input, "\x03") || strings.HasSuffix(input, "\n") {
		return input
	}
	return input + "\n"
}

func (s *Shell) waitForCommand(ctx context.Context, profile TimeoutProfile, background bool, grace time.Duration) Result {
	callStart := time.Now()
	lastOut := callStart
	hasNewOut := false

	for {
		s.mu.Lock()
		if !s.running {
			res := s.cmdResult
			s.fgWaiting = false
			s.mu.Unlock()
			return res
		}
		doneCh := s.doneCh
		notifyCh := s.notifyCh
		closedCh := s.closedCh
		curDelta := s.snapshotDeltaLocked()
		s.mu.Unlock()

		var nextDeadline time.Time
		reason := ""

		if background {
			nextDeadline = callStart.Add(grace)
			reason = "background"
		} else {
			if profile.Total > 0 {
				nextDeadline = callStart.Add(profile.Total)
				reason = fmt.Sprintf("total timeout %s", profile.Total)
			}
			if !hasNewOut {
				if profile.NoOutput > 0 {
					d := callStart.Add(profile.NoOutput)
					if nextDeadline.IsZero() || d.Before(nextDeadline) {
						nextDeadline = d
						reason = fmt.Sprintf("no output for %s", profile.NoOutput)
					}
				}
			} else {
				if profile.Idle > 0 {
					d := lastOut.Add(profile.Idle)
					if nextDeadline.IsZero() || d.Before(nextDeadline) {
						nextDeadline = d
						reason = fmt.Sprintf("no new output for %s", profile.Idle)
					}
				}
				if profile.Dialog > 0 && isDialogOutput(curDelta) {
					d := lastOut.Add(profile.Dialog)
					if nextDeadline.IsZero() || d.Before(nextDeadline) {
						nextDeadline = d
						reason = fmt.Sprintf("dialog prompt idle for %s", profile.Dialog)
					}
				}
			}
		}

		var timer *time.Timer
		var timerC <-chan time.Time
		if !nextDeadline.IsZero() {
			waitDur := time.Until(nextDeadline)
			if waitDur < 0 {
				waitDur = 0
			}
			timer = time.NewTimer(waitDur)
			timerC = timer.C
		}

		select {
		case <-doneCh:
			if timer != nil {
				timer.Stop()
			}
			s.mu.Lock()
			res := s.cmdResult
			s.fgWaiting = false
			s.mu.Unlock()
			return res

		case <-closedCh:
			if timer != nil {
				timer.Stop()
			}
			s.mu.Lock()
			s.fgWaiting = false
			s.mu.Unlock()
			return Result{
				Output:   "[session closed]",
				OK:       BoolPtr(false),
				ExitCode: 1,
			}

		case <-notifyCh:
			if timer != nil {
				timer.Stop()
			}
			hasNewOut = true
			lastOut = time.Now()

		case <-timerC:
			s.mu.Lock()
			if !s.running {
				res := s.cmdResult
				s.fgWaiting = false
				s.mu.Unlock()
				return res
			}
			if background {
				s.fgWaiting = false
				s.bg = true
				s.mu.Unlock()
				return Result{
					Output: BackgroundRunningMessage,
					OK:     nil,
				}
			}
			out := strings.TrimRight(s.consumeDeltaLocked(), "\n")
			s.fgWaiting = false
			s.mu.Unlock()
			note := fmt.Sprintf("[Timed out (%s). %s]", reason, TimeoutHint)
			if out != "" {
				out += "\n" + note
			} else {
				out = note
			}
			return Result{
				Output: out,
				OK:     nil,
			}

		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			s.mu.Lock()
			pty := s.pty
			s.mu.Unlock()
			if pty != nil && pty.Master != nil {
				_, _ = pty.Master.Write([]byte("\x03"))
			}
			drainTimer := time.NewTimer(350 * time.Millisecond)
			select {
			case <-doneCh:
				drainTimer.Stop()
				s.mu.Lock()
				res := s.cmdResult
				s.fgWaiting = false
				s.mu.Unlock()
				if res.Output != "" {
					res.Output += "\n[Cancelled]"
				} else {
					res.Output = "[Cancelled]"
				}
				res.OK = BoolPtr(false)
				return res
			case <-drainTimer.C:
				s.mu.Lock()
				if !s.running {
					res := s.cmdResult
					s.fgWaiting = false
					s.mu.Unlock()
					if res.Output != "" {
						res.Output += "\n[Cancelled]"
					} else {
						res.Output = "[Cancelled]"
					}
					res.OK = BoolPtr(false)
					return res
				}
				out := strings.TrimRight(s.consumeDeltaLocked(), "\n")
				s.fgWaiting = false
				s.mu.Unlock()
				if out != "" {
					out += "\n[Cancelled]"
				} else {
					out = "[Cancelled]"
				}
				return Result{
					Output:   out,
					OK:       BoolPtr(false),
					ExitCode: 130,
				}
			}
		}
	}
}

// Manager verwaltet alle Terminal-Sessions nach Session-ID und abgeschlossene Background-Ergebnisse.
