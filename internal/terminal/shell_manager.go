package terminal

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
)

type Manager struct {
	hooks     *core.HookRegistry
	ui        *core.UI
	times     TimesConfig
	dir       string
	maxOutput int

	spillThreshold int
	closed         bool
	spillDir       string
	spillBucket    *spillBucket
	spillSeq       uint64
	spillDirFn     func() (string, error)
	spillWriteFn   func(string, []byte, os.FileMode) error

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

// ResetSession schließt alle offenen Shells der beendeten Chat-Session und bereinigt
// das aktuelle Spill-Verzeichnis, lässt den Manager jedoch für Folgesessions (/new, /resume) nutzbar.
func (m *Manager) ResetSession() {
	m.closeShells(false)
}

// CloseAll schließt alle offenen Shells, räumt Skriptdateien auf und markiert den Manager dauerhaft als geschlossen.
func (m *Manager) CloseAll() {
	m.closeShells(true)
}

func (m *Manager) closeShells(permanent bool) {
	m.mu.Lock()
	if permanent {
		m.closed = true
	}
	oldSpillDir, spillWait := m.detachSpillDirLocked()
	m.spillSeq = 0
	shells := make([]*Shell, 0, len(m.shells))
	for id, sh := range m.shells {
		shells = append(shells, sh)
		delete(m.shells, id)
	}
	m.mu.Unlock()

	for _, sh := range shells {
		sh.retire()
	}
	if spillWait != nil {
		<-spillWait
	}
	if oldSpillDir != "" {
		_ = os.RemoveAll(oldSpillDir)
	}
}
