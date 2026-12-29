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

type shell struct {
	id      int
	manager *Manager

	startMu sync.Mutex
	turnSem chan struct{}
	mu      sync.Mutex

	pty        *terminalPTY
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

func newShell(id int, mgr *Manager) *shell {
	return &shell{
		id:      id,
		manager: mgr,
		turnSem: make(chan struct{}, 1),
	}
}

func (s *shell) ensureStarted(ctx context.Context) error {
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

	p, err := spawnPTY(ctx, hooks, dir)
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

func (s *shell) compactRawBufLocked() {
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
		s.deltaStart = min(headEnd+len(sep)+(s.deltaStart-tailStart), len(s.rawBuf))
	} else if s.deltaStart > headEnd {
		s.deltaStart = headEnd + len(sep)
	}
}

func (s *shell) readLoop(p *terminalPTY, readyCh, readerDone chan struct{}) {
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

func (s *shell) handleChunk(p *terminalPTY, chunk []byte, markReady func()) {
	var bgDone *BackgroundCompletion

	s.mu.Lock()
	if s.pty != p {
		s.mu.Unlock()
		return
	}
	s.rawBuf = append(s.rawBuf, chunk...)
	s.compactRawBufLocked()

	if s.booting {
		cleaned := clean(string(s.rawBuf))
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
		cleaned := clean(string(s.rawBuf))
		if loc := p.MarkerRe.FindStringSubmatchIndex(cleaned); loc != nil {
			code, _ := strconv.Atoi(cleaned[loc[2]:loc[3]])
			markerText := cleaned[loc[0]:loc[1]]
			out := s.extractOutputBeforeMarkerLocked(cleaned, loc[0], markerText)
			res := Result{
				Output:   out,
				OK:       new(code == 0),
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

func (s *shell) extractOutputBeforeMarkerLocked(fullClean string, markerIdx int, markerText string) string {
	maxOut := MaxOutputChars
	if s.manager != nil {
		maxOut = s.manager.captureMaxOutput()
	}
	if s.deltaStart == 0 {
		out := strings.TrimRight(fullClean[:markerIdx], "\n")
		return limitOutput(out, maxOut)
	}
	if s.deltaStart <= len(s.rawBuf) {
		deltaClean := clean(string(s.rawBuf[s.deltaStart:]))
		if before, ok := strings.CutSuffix(deltaClean, markerText); ok {
			out := before
			out = strings.TrimRight(out, "\n")
			return limitOutput(out, maxOut)
		}
	}
	return ""
}

func (s *shell) handleEOF(p *terminalPTY, markReady func()) {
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
			out = strings.TrimRight(clean(string(s.rawBuf[s.deltaStart:])), "\n")
			out = limitOutput(out, maxOut)
		}
		if out == "" {
			out = "[shell exited]"
		} else {
			out += "\n[shell exited]"
		}
		res := Result{
			Output:   out,
			OK:       new(false),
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

func (s *shell) snapshotDeltaLocked() string {
	if s.deltaStart >= len(s.rawBuf) {
		return ""
	}
	raw := string(s.rawBuf[s.deltaStart:])
	maxOut := MaxOutputChars
	if s.manager != nil {
		maxOut = s.manager.captureMaxOutput()
	}
	return limitOutput(clean(raw), maxOut)
}

func (s *shell) consumeDeltaLocked() string {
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
	return limitOutput(clean(raw), maxOut)
}

// Close beendet die Shell-Prozessgruppe, schließt das PTY und löscht das temporäre Skript.
func (s *shell) Close() {
	s.closeInternal(true)
}

func (s *shell) retire() {
	s.mu.Lock()
	s.retired = true
	s.mu.Unlock()
	s.closeInternal(true)
}

func (s *shell) closeInternal(killed bool) {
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
			OK:       new(false),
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

func (s *shell) waitForCommand(ctx context.Context, profile TimeoutProfile, background bool, grace time.Duration) Result {
	callStart := time.Now()
	lastOut := callStart
	hasNewOut := false

	for {
		doneCh, notifyCh, closedCh, curDelta, finished, res := s.pollWaitState()
		if finished {
			return res
		}

		nextDeadline, reason := computeWaitDeadline(callStart, lastOut, hasNewOut, curDelta, profile, background, grace)
		var timer *time.Timer
		var timerC <-chan time.Time
		if !nextDeadline.IsZero() {
			waitDur := max(time.Until(nextDeadline), 0)
			timer = time.NewTimer(waitDur)
			timerC = timer.C
		}

		select {
		case <-doneCh:
			stopTimer(timer)
			return s.finishWaitResult()

		case <-closedCh:
			stopTimer(timer)
			s.clearFgWaiting()
			return Result{Output: "[session closed]", OK: new(false), ExitCode: 1}

		case <-notifyCh:
			stopTimer(timer)
			hasNewOut = true
			lastOut = time.Now()

		case <-timerC:
			return s.handleWaitTimeout(background, reason)

		case <-ctx.Done():
			stopTimer(timer)
			return s.handleWaitCancel(doneCh)
		}
	}
}

func stopTimer(t *time.Timer) {
	if t != nil {
		t.Stop()
	}
}

func (s *shell) pollWaitState() (<-chan struct{}, <-chan struct{}, <-chan struct{}, string, bool, Result) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running {
		res := s.cmdResult
		s.fgWaiting = false
		return nil, nil, nil, "", true, res
	}
	return s.doneCh, s.notifyCh, s.closedCh, s.snapshotDeltaLocked(), false, Result{}
}

func (s *shell) finishWaitResult() Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	res := s.cmdResult
	s.fgWaiting = false
	return res
}

func (s *shell) clearFgWaiting() {
	s.mu.Lock()
	s.fgWaiting = false
	s.mu.Unlock()
}

func earlierDeadline(cur time.Time, curReason string, cand time.Time, candReason string) (time.Time, string) {
	if cur.IsZero() || cand.Before(cur) {
		return cand, candReason
	}
	return cur, curReason
}

func computeWaitDeadline(callStart, lastOut time.Time, hasNewOut bool, curDelta string, profile TimeoutProfile, background bool, grace time.Duration) (time.Time, string) {
	if background {
		return callStart.Add(grace), "background"
	}
	var nextDeadline time.Time
	reason := ""
	if profile.Total > 0 {
		nextDeadline = callStart.Add(profile.Total)
		reason = fmt.Sprintf("total timeout %s", profile.Total)
	}
	if !hasNewOut {
		if profile.NoOutput > 0 {
			nextDeadline, reason = earlierDeadline(nextDeadline, reason, callStart.Add(profile.NoOutput), fmt.Sprintf("no output for %s", profile.NoOutput))
		}
		return nextDeadline, reason
	}
	if profile.Idle > 0 {
		nextDeadline, reason = earlierDeadline(nextDeadline, reason, lastOut.Add(profile.Idle), fmt.Sprintf("no new output for %s", profile.Idle))
	}
	if profile.Dialog > 0 && isDialogOutput(curDelta) {
		nextDeadline, reason = earlierDeadline(nextDeadline, reason, lastOut.Add(profile.Dialog), fmt.Sprintf("dialog prompt idle for %s", profile.Dialog))
	}
	return nextDeadline, reason
}

func (s *shell) handleWaitTimeout(background bool, reason string) Result {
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
		return Result{Output: BackgroundRunningMessage, OK: nil}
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
	return Result{Output: out, OK: nil}
}

func appendCancelledNote(out string) string {
	if out != "" {
		return out + "\n[Cancelled]"
	}
	return "[Cancelled]"
}

func (s *shell) handleWaitCancel(doneCh <-chan struct{}) Result {
	s.mu.Lock()
	pty := s.pty
	s.mu.Unlock()
	if pty != nil && pty.Master != nil {
		_, _ = pty.Master.Write([]byte("\x03"))
	}
	drainTimer := time.NewTimer(350 * time.Millisecond)
	defer drainTimer.Stop()
	select {
	case <-doneCh:
		res := s.finishWaitResult()
		res.Output = appendCancelledNote(res.Output)
		res.OK = new(false)
		return res
	case <-drainTimer.C:
		s.mu.Lock()
		if !s.running {
			res := s.cmdResult
			s.fgWaiting = false
			s.mu.Unlock()
			res.Output = appendCancelledNote(res.Output)
			res.OK = new(false)
			return res
		}
		out := strings.TrimRight(s.consumeDeltaLocked(), "\n")
		s.fgWaiting = false
		s.mu.Unlock()
		return Result{Output: appendCancelledNote(out), OK: new(false), ExitCode: 130}
	}
}

// Manager verwaltet alle Terminal-Sessions nach Session-ID und abgeschlossene Background-Ergebnisse.
