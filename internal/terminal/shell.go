//go:build linux

package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Sternrassler/s0lite/internal/core"
)

// MaxOutputChars begrenzt die laufende Terminal-Ausgabe unter Erhalt von Anfang und Ende.
const MaxOutputChars = 20000

// TimeoutHint ist der verpflichtende Zusatztext bei Terminal-Timeouts und Ablehnungen.
const TimeoutHint = "Same session, omit command. Wait by default, background=true to notify on completion, reset=true to kill session."

// BackgroundRunningMessage wird nach Ablauf der Grace-Zeit bei background=true geliefert.
const BackgroundRunningMessage = "[Running in the background. A message comes when it ends.]"

var dialogRegex = regexp.MustCompile(`(?i)(y/n|yes/no|:\s*$|\?\s*$)`)

// TimeoutProfile beschreibt die vier Timeout-Schwellen für einen Terminal-Aufruf.
type TimeoutProfile struct {
	NoOutput time.Duration
	Idle     time.Duration
	Total    time.Duration
	Dialog   time.Duration
}

// TimesConfig enthält die konfigurierbaren Timeouts für Run, Wait und Background-Grace.
type TimesConfig struct {
	Run   TimeoutProfile
	Wait  TimeoutProfile
	Grace time.Duration
}

// DefaultTimes liefert die Standard-Timeouts mit vollständiger Parität zu a0lite.
func DefaultTimes() TimesConfig {
	return TimesConfig{
		Run: TimeoutProfile{
			NoOutput: 30 * time.Second,
			Idle:     30 * time.Second,
			Total:    240 * time.Second,
			Dialog:   2 * time.Second,
		},
		Wait: TimeoutProfile{
			NoOutput: 120 * time.Second,
			Idle:     60 * time.Second,
			Total:    600 * time.Second,
			Dialog:   2 * time.Second,
		},
		Grace: 1 * time.Second,
	}
}

// Request beschreibt einen Aufruf gegen eine Terminal-Session.
type Request struct {
	Command    string
	Input      string
	Reset      bool
	Session    int
	Background bool
}

// Result beschreibt das Ergebnis eines Terminal-Aufrufs.
// OK ist true bei Exit 0, false bei !=0/Shell-Exit/Ablehnung, nil bei Timeout/Background.
type Result struct {
	Output   string
	OK       *bool
	ExitCode int
}

// SessionInfo beschreibt eine aktuell laufende Terminal-Session für /terminals.
type SessionInfo struct {
	Session    int
	Background bool
	StartedAt  time.Time
	Command    string
}

// BackgroundCompletion beschreibt eine im Hintergrund beendete Session.
type BackgroundCompletion struct {
	Session  int
	Output   string
	OK       bool
	ExitCode int
}

// BoolPtr liefert einen Zeiger auf b.
func BoolPtr(b bool) *bool {
	return &b
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func parseBoolArg(v any) (bool, error) {
	if v == nil {
		return false, nil
	}
	switch val := v.(type) {
	case bool:
		return val, nil
	case string:
		trimmed := strings.TrimSpace(val)
		if strings.EqualFold(trimmed, "true") {
			return true, nil
		}
		if trimmed == "" || strings.EqualFold(trimmed, "false") {
			return false, nil
		}
		return false, fmt.Errorf("ungültiger boolescher Wert %q", val)
	default:
		return false, fmt.Errorf("ungültiger boolescher Typ %T", v)
	}
}

func parseSessionArg(v any) (int, error) {
	if v == nil {
		return 0, nil
	}
	switch val := v.(type) {
	case int:
		return val, nil
	case int64:
		return int(val), nil
	case float64:
		if val != float64(int(val)) {
			return 0, fmt.Errorf("session muss ganzzahlig sein: %v", val)
		}
		return int(val), nil
	case json.Number:
		n, err := strconv.Atoi(strings.TrimSpace(string(val)))
		if err != nil {
			return 0, fmt.Errorf("ungültige session %q: %w", string(val), err)
		}
		return n, nil
	case string:
		trimmed := strings.TrimSpace(val)
		if trimmed == "" {
			return 0, nil
		}
		n, err := strconv.Atoi(trimmed)
		if err != nil {
			return 0, fmt.Errorf("ungültige session %q: %w", val, err)
		}
		return n, nil
	default:
		return 0, fmt.Errorf("ungültiger session-Typ %T", v)
	}
}

// ParseRequest konvertiert eine generische Tool-Argument-Map in ein Request.
func ParseRequest(args map[string]any) (Request, error) {
	var req Request
	if len(args) == 0 {
		return req, nil
	}
	if v, ok := args["command"]; ok && v != nil {
		s, isStr := v.(string)
		if !isStr {
			return req, fmt.Errorf("command muss ein String sein (%T)", v)
		}
		req.Command = s
	}
	if v, ok := args["input"]; ok && v != nil {
		s, isStr := v.(string)
		if !isStr {
			return req, fmt.Errorf("input muss ein String sein (%T)", v)
		}
		req.Input = s
	}
	if v, ok := args["reset"]; ok {
		b, err := parseBoolArg(v)
		if err != nil {
			return req, fmt.Errorf("reset: %w", err)
		}
		req.Reset = b
	}
	if v, ok := args["background"]; ok {
		b, err := parseBoolArg(v)
		if err != nil {
			return req, fmt.Errorf("background: %w", err)
		}
		req.Background = b
	}
	if v, ok := args["session"]; ok {
		n, err := parseSessionArg(v)
		if err != nil {
			return req, err
		}
		req.Session = n
	}
	return req, nil
}

// Clean entfernt ANSI-Sequenzen (CSI, OSC, APC/DCS/PM/SOS, ESC-Einzelsequenzen, 8-Bit-C1 und
// Steuerzeichen außer \n/\t) und behält bei \r-Überschreibungen pro Zeile nur den letzten Zustand.
func Clean(text string) string {
	if text == "" {
		return ""
	}
	stripped := stripANSIKeepingCR(text)
	normalized := strings.ReplaceAll(stripped, "\r\n", "\n")
	if !strings.ContainsRune(normalized, '\r') {
		return normalized
	}
	lines := strings.Split(normalized, "\n")
	for i, line := range lines {
		line = strings.TrimRight(line, "\r")
		if idx := strings.LastIndexByte(line, '\r'); idx >= 0 {
			line = line[idx+1:]
		}
		lines[i] = line
	}
	return strings.Join(lines, "\n")
}

func stripANSIKeepingCR(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			if i+1 >= len(s) {
				break
			}
			switch s[i+1] {
			case '[':
				i = skipCSI(s, i+2)
			case ']':
				i = skipStringTerminatedSeq(s, i+2, true)
			case '_':
				i = skipNestedAPCSeq(s, i+2)
			case 'P', 'X', '^':
				i = skipStringTerminatedSeq(s, i+2, false)
			default:
				j := i + 1
				for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
					j++
				}
				if j < len(s) && s[j] >= 0x30 && s[j] <= 0x7e {
					i = j + 1
				} else {
					i += 2
				}
			}
			continue
		}
		if s[i] == 0xc2 && i+1 < len(s) && s[i+1] >= 0x80 && s[i+1] <= 0x9f {
			switch s[i+1] {
			case 0x9b:
				i = skipCSI(s, i+2)
			case 0x9d:
				i = skipStringTerminatedSeq(s, i+2, true)
			case 0x9f:
				i = skipNestedAPCSeq(s, i+2)
			case 0x90, 0x98, 0x9e:
				i = skipStringTerminatedSeq(s, i+2, false)
			default:
				i += 2
			}
			continue
		}
		if (s[i] < 0x20 && s[i] != '\n' && s[i] != '\t' && s[i] != '\r') || s[i] == 0x7f {
			i++
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func skipCSI(s string, start int) int {
	i := start
	for i < len(s) && s[i] >= 0x30 && s[i] <= 0x3f {
		i++
	}
	for i < len(s) && s[i] >= 0x20 && s[i] <= 0x2f {
		i++
	}
	if i < len(s) && s[i] >= 0x40 && s[i] <= 0x7e {
		return i + 1
	}
	return i
}

func skipStringTerminatedSeq(s string, start int, allowBEL bool) int {
	for i := start; i < len(s); i++ {
		if allowBEL && s[i] == 0x07 {
			return i + 1
		}
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
			return i + 2
		}
		if s[i] == 0xc2 && i+1 < len(s) && s[i+1] == 0x9c {
			return i + 2
		}
	}
	return len(s)
}

func skipNestedAPCSeq(s string, start int) int {
	depth := 1
	for i := start; i < len(s); {
		if s[i] == 0x1b && i+1 < len(s) {
			switch s[i+1] {
			case '_':
				depth++
				i += 2
				continue
			case '\\':
				depth--
				i += 2
				if depth == 0 {
					return i
				}
				continue
			}
		}
		if s[i] == 0xc2 && i+1 < len(s) {
			switch s[i+1] {
			case 0x9f:
				depth++
				i += 2
				continue
			case 0x9c:
				depth--
				i += 2
				if depth == 0 {
					return i
				}
				continue
			}
		}
		i++
	}
	return len(s)
}

func limitOutput(s string, maxChars int) string {
	if maxChars <= 0 {
		maxChars = MaxOutputChars
	}
	total := utf8.RuneCountInString(s)
	if total <= maxChars {
		return s
	}
	const sep = "\n...[truncated]...\n"
	sepRunes := utf8.RuneCountInString(sep)
	if maxChars <= sepRunes+2 {
		runes := []rune(s)
		return string(runes[:maxChars])
	}
	avail := maxChars - sepRunes
	headLen := avail / 2
	tailLen := avail - headLen
	runes := []rune(s)
	return string(runes[:headLen]) + sep + string(runes[len(runes)-tailLen:])
}

func isDialogOutput(cleaned string) bool {
	trimmed := strings.TrimRight(cleaned, "\n")
	if trimmed == "" {
		return false
	}
	lastLine := trimmed
	if idx := strings.LastIndexByte(trimmed, '\n'); idx >= 0 {
		lastLine = trimmed[idx+1:]
	}
	return dialogRegex.MatchString(lastLine)
}

// Shell verwaltet eine einzelne persistente PTY-Bash-Instanz inklusive Turn-Zustand.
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
type Manager struct {
	hooks     *core.HookRegistry
	ui        *core.UI
	times     TimesConfig
	dir       string
	maxOutput int

	spillThreshold int
	closed         bool
	spillDir       string
	spillSeq       uint64
	spillDirFn     func() (string, error)

	mu     sync.Mutex
	shells map[int]*Shell
	ended  []BackgroundCompletion
}

// NewManager erzeugt einen Terminal-Manager mit Standard-Timeouts.
func NewManager(hooks *core.HookRegistry, ui *core.UI) *Manager {
	if hooks == nil {
		hooks = core.Hooks
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &Manager{
		hooks:          hooks,
		ui:             ui,
		times:          DefaultTimes(),
		maxOutput:      MaxOutputChars,
		spillThreshold: DefaultSpillThresholdChars,
		shells:         make(map[int]*Shell),
	}
}

// SetTimes konfiguriert die Timeouts (z. B. für schnelle Tests).
func (m *Manager) SetTimes(times TimesConfig) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.times = times
}

// Times liefert eine Kopie der aktiven Timeout-Konfiguration.
func (m *Manager) Times() TimesConfig {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.times
}

// SetDir setzt das Standard-Arbeitsverzeichnis für neu gestartete Shells.
func (m *Manager) SetDir(dir string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dir = dir
}

// Dir liefert das konfigurierte Standard-Arbeitsverzeichnis.
func (m *Manager) Dir() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.dir
}

var readProcCwdLink = os.Readlink

// SessionCwd ermittelt das aktuelle Arbeitsverzeichnis der gewählten Session
// über /proc/<pid>/cwd laufender Shells bzw. Manager.Dir() / os.Getwd() vor Erststart oder nach Exit.
// Voraussetzung für laufende Shells ist ein lesbares Linux-procfs (internal/terminal ist Linux-only,
// //go:build linux). Ist /proc/<pid>/cwd nicht verfügbar oder unlesbar (z. B. ohne gemountetes procfs,
// eingeschränkte Berechtigungen oder gelöschtes Zielverzeichnis), liefert SessionCwd fail-closed
// ("", false), sodass der Review-Delivery-Guard im Modus enforce Delivery-Kommandos blockiert.
func (m *Manager) SessionCwd(session int) (string, bool) {
	if m == nil {
		return "", false
	}

	m.mu.Lock()
	sh := m.shells[session]
	dir := strings.TrimSpace(m.dir)
	m.mu.Unlock()

	if sh != nil {
		sh.mu.Lock()
		pty := sh.pty
		exited := sh.exited
		retired := sh.retired
		killed := sh.killed
		sh.mu.Unlock()

		if pty != nil && !exited && !retired && !killed {
			if pty.PID <= 0 {
				return "", false
			}
			cwd, err := readProcCwdLink(fmt.Sprintf("/proc/%d/cwd", pty.PID))
			if err != nil {
				return "", false
			}
			cwd = strings.TrimSpace(cwd)
			if cwd == "" || strings.HasSuffix(cwd, " (deleted)") {
				return "", false
			}
			return filepath.Clean(cwd), true
		}
	}

	if dir != "" {
		return filepath.Clean(dir), true
	}
	if wd, err := os.Getwd(); err == nil {
		wd = strings.TrimSpace(wd)
		if wd != "" {
			return filepath.Clean(wd), true
		}
	}
	return "", false
}

// SetMaxOutput setzt das Ausgabelimit in Zeichen (Default 20000).
func (m *Manager) SetMaxOutput(maxChars int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.maxOutput = maxChars
}

// MaxOutput liefert das konfigurierte Ausgabelimit in Zeichen.
func (m *Manager) MaxOutput() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.maxOutput <= 0 {
		return MaxOutputChars
	}
	return m.maxOutput
}

func (m *Manager) getOrCreateShell(session int) *Shell {
	m.mu.Lock()
	defer m.mu.Unlock()
	if sh, ok := m.shells[session]; ok {
		return sh
	}
	sh := newShell(session, m)
	m.shells[session] = sh
	return sh
}

func (m *Manager) pushEnded(item BackgroundCompletion) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ended = append(m.ended, item)
}

// DrainEnded liefert alle beendeten Background-Sessions jeweils genau einmal.
func (m *Manager) DrainEnded() []BackgroundCompletion {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.ended) == 0 {
		return nil
	}
	out := make([]BackgroundCompletion, len(m.ended))
	copy(out, m.ended)
	m.ended = nil
	m.mu.Unlock()
	for i := range out {
		out[i].Output = m.maybeSpillOutput(out[i].Output)
	}
	m.mu.Lock()
	return out
}

// EndedCount meldet die Anzahl noch nicht abgeholter beendeter Background-Sessions.
func (m *Manager) EndedCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.ended)
}

// Call parst generische Parameter (bool/"true", int/numerischer String) und führt Execute aus.
func (m *Manager) Call(ctx context.Context, args map[string]any) Result {
	req, err := ParseRequest(args)
	if err != nil {
		return Result{
			Output:   err.Error(),
			OK:       BoolPtr(false),
			ExitCode: 1,
		}
	}
	return m.Execute(ctx, req)
}

// Execute führt ein Terminal-Request gegen die gewählte Session aus.
func (m *Manager) Execute(ctx context.Context, req Request) Result {
	res := m.executeRaw(ctx, req)
	res.Output = m.maybeSpillOutput(res.Output)
	return res
}

func (m *Manager) executeRaw(ctx context.Context, req Request) Result {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Result{
			Output:   "[Cancelled]",
			OK:       BoolPtr(false),
			ExitCode: 130,
		}
	}

	times := m.Times()
	var sh *Shell
	for {
		cand := m.getOrCreateShell(req.Session)
		select {
		case cand.turnSem <- struct{}{}:
		case <-ctx.Done():
			return Result{
				Output:   "[Cancelled]",
				OK:       BoolPtr(false),
				ExitCode: 130,
			}
		}
		m.mu.Lock()
		current := m.shells[req.Session]
		m.mu.Unlock()
		if current == cand {
			sh = cand
			defer func() { <-sh.turnSem }()
			break
		}
		<-cand.turnSem
	}

	if req.Reset {
		sh.closeInternal(true)
		if req.Command == "" && req.Input == "" {
			if err := sh.ensureStarted(ctx); err != nil {
				return Result{
					Output:   err.Error(),
					OK:       BoolPtr(false),
					ExitCode: 1,
				}
			}
			return Result{
				Output: fmt.Sprintf("Session %d reset.", req.Session),
				OK:     BoolPtr(true),
			}
		}
	}

	sh.mu.Lock()
	running := sh.running
	if running {
		if req.Input != "" {
			pty := sh.pty
			if pty == nil || pty.Master == nil {
				sh.mu.Unlock()
				return Result{
					Output:   "[session closed]",
					OK:       BoolPtr(false),
					ExitCode: 1,
				}
			}
			sh.fgWaiting = true
			if sh.notifyCh != nil {
				select {
				case <-sh.notifyCh:
				default:
				}
			}
			sh.mu.Unlock()
			payload := formatInputPayload(req.Input)
			if _, err := pty.Master.Write([]byte(payload)); err != nil {
				sh.mu.Lock()
				closed := sh.retired || sh.killed || sh.pty == nil
				sh.fgWaiting = false
				sh.mu.Unlock()
				if closed {
					return Result{
						Output:   "[session closed]",
						OK:       BoolPtr(false),
						ExitCode: 1,
					}
				}
				return Result{
					Output:   err.Error(),
					OK:       BoolPtr(false),
					ExitCode: 1,
				}
			}
			return sh.waitForCommand(ctx, times.Run, req.Background, times.Grace)
		}
		if req.Command != "" {
			sh.mu.Unlock()
			return Result{
				Output:   fmt.Sprintf("Command already running in session %d. %s", req.Session, TimeoutHint),
				OK:       BoolPtr(false),
				ExitCode: 1,
			}
		}
		sh.fgWaiting = true
		if sh.notifyCh != nil {
			select {
			case <-sh.notifyCh:
			default:
			}
		}
		sh.mu.Unlock()
		return sh.waitForCommand(ctx, times.Wait, req.Background, times.Grace)
	}

	// Keine laufende Ausführung in dieser Session.
	if req.Command == "" {
		if req.Input != "" {
			sh.mu.Unlock()
			return Result{
				Output:   fmt.Sprintf("No running command in session %d.", req.Session),
				OK:       BoolPtr(false),
				ExitCode: 1,
			}
		}
		if sh.pendingResult != nil {
			res := *sh.pendingResult
			sh.pendingResult = nil
			sh.mu.Unlock()
			return res
		}
		sh.mu.Unlock()
		return Result{
			Output: fmt.Sprintf("No running command in session %d.", req.Session),
			OK:     BoolPtr(true),
		}
	}
	sh.mu.Unlock()

	if err := sh.ensureStarted(ctx); err != nil {
		return Result{
			Output:   err.Error(),
			OK:       BoolPtr(false),
			ExitCode: 1,
		}
	}

	sh.mu.Lock()
	if sh.running {
		sh.mu.Unlock()
		return Result{
			Output:   fmt.Sprintf("Command already running in session %d. %s", req.Session, TimeoutHint),
			OK:       BoolPtr(false),
			ExitCode: 1,
		}
	}
	scriptPath := sh.scriptPath
	pty := sh.pty
	if pty == nil || pty.Master == nil || scriptPath == "" {
		sh.mu.Unlock()
		return Result{
			Output:   "Shell ist nicht bereit",
			OK:       BoolPtr(false),
			ExitCode: 1,
		}
	}

	scriptContent := req.Command
	if !strings.HasSuffix(scriptContent, "\n") {
		scriptContent += "\n"
	}
	if err := os.WriteFile(scriptPath, []byte(scriptContent), 0o600); err != nil {
		sh.mu.Unlock()
		return Result{
			Output:   fmt.Sprintf("Skript schreiben fehlgeschlagen: %v", err),
			OK:       BoolPtr(false),
			ExitCode: 1,
		}
	}

	sh.running = true
	sh.bg = false
	sh.fgWaiting = true
	sh.killed = false
	sh.cmdText = req.Command
	sh.startedAt = time.Now()
	sh.rawBuf = sh.rawBuf[:0]
	sh.deltaStart = 0
	sh.cmdResult = Result{}
	sh.pendingResult = nil
	sh.doneCh = make(chan struct{})
	sh.notifyCh = make(chan struct{}, 1)
	sh.mu.Unlock()

	line := ". " + shellQuote(scriptPath) + "\n"
	if _, err := pty.Master.Write([]byte(line)); err != nil {
		sh.mu.Lock()
		closed := sh.retired || sh.killed || sh.pty == nil
		sh.running = false
		sh.fgWaiting = false
		if sh.doneCh != nil {
			close(sh.doneCh)
			sh.doneCh = nil
		}
		sh.mu.Unlock()
		if closed {
			return Result{
				Output:   "[session closed]",
				OK:       BoolPtr(false),
				ExitCode: 1,
			}
		}
		return Result{
			Output:   fmt.Sprintf("PTY schreiben fehlgeschlagen: %v", err),
			OK:       BoolPtr(false),
			ExitCode: 1,
		}
	}

	return sh.waitForCommand(ctx, times.Run, req.Background, times.Grace)
}

// RunningSessions liefert alle aktuell laufenden Sessions aufsteigend nach Session-ID sortiert.
func (m *Manager) RunningSessions() []SessionInfo {
	m.mu.Lock()
	shells := make([]*Shell, 0, len(m.shells))
	for _, sh := range m.shells {
		shells = append(shells, sh)
	}
	m.mu.Unlock()

	var out []SessionInfo
	for _, sh := range shells {
		sh.mu.Lock()
		if sh.running {
			out = append(out, SessionInfo{
				Session:    sh.id,
				Background: sh.bg,
				StartedAt:  sh.startedAt,
				Command:    sh.cmdText,
			})
		}
		sh.mu.Unlock()
	}
	slices.SortFunc(out, func(a, b SessionInfo) int {
		if a.Session < b.Session {
			return -1
		}
		if a.Session > b.Session {
			return 1
		}
		return 0
	})
	return out
}

// RunningCount liefert die Anzahl aktuell laufender Terminal-Sessions.
func (m *Manager) RunningCount() int {
	return len(m.RunningSessions())
}

// HasBackgroundSessions meldet, ob mindestens eine Session aktuell im Hintergrund läuft.
func (m *Manager) HasBackgroundSessions() bool {
	m.mu.Lock()
	shells := make([]*Shell, 0, len(m.shells))
	for _, sh := range m.shells {
		shells = append(shells, sh)
	}
	m.mu.Unlock()

	for _, sh := range shells {
		sh.mu.Lock()
		bg := sh.running && sh.bg
		sh.mu.Unlock()
		if bg {
			return true
		}
	}
	return false
}

// Kill beendet die Session mit der angegebenen ID, sofern sie existiert, und meldet ob sie aktiv war.
func (m *Manager) Kill(session int) bool {
	m.mu.Lock()
	sh, ok := m.shells[session]
	if ok {
		delete(m.shells, session)
	}
	m.mu.Unlock()
	if !ok {
		return false
	}
	sh.mu.Lock()
	wasRunning := sh.running
	sh.mu.Unlock()
	sh.retire()
	return wasRunning
}

// CloseAll schließt alle offenen Shells, räumt Skriptdateien auf und entfernt sie aus dem Manager.
func (m *Manager) CloseAll() {
	m.mu.Lock()
	m.closed = true
	shells := make([]*Shell, 0, len(m.shells))
	for id, sh := range m.shells {
		shells = append(shells, sh)
		delete(m.shells, id)
	}
	m.mu.Unlock()

	for _, sh := range shells {
		sh.retire()
	}
	m.cleanupSpillDir()
}
