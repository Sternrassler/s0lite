package extensions

import (
	"cmp"
	"context"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
)

func sameReader(a, b io.Reader) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb || !ta.Comparable() {
		return false
	}
	return a == b
}

func newStdinPump(r io.Reader) *stdinPump {
	p := &stdinPump{
		r:     r,
		reqCh: make(chan struct{}, 1),
		resCh: make(chan readChunk, 1),
	}
	go func() {
		defer close(p.resCh)
		if r == nil {
			return
		}
		buf := make([]byte, 256)
		for range p.reqCh {
			n, err := r.Read(buf)
			var cp []byte
			if n > 0 {
				cp = make([]byte, n)
				copy(cp, buf[:n])
			}
			p.resCh <- readChunk{data: cp, err: err}
			if err != nil {
				return
			}
		}
	}()
	return p
}

func (p *stdinPump) requestRead() {
	p.mu.Lock()
	if !p.inFlight && !p.closed {
		p.inFlight = true
		p.reqCh <- struct{}{}
	}
	p.mu.Unlock()
}

func (p *stdinPump) markReceived(err error) {
	p.mu.Lock()
	p.inFlight = false
	if err != nil {
		p.closed = true
	}
	p.mu.Unlock()
}

func (p *stdinPump) isClosed() bool {
	p.mu.Lock()
	c := p.closed
	p.mu.Unlock()
	return c
}

func (p *stdinPump) hasLeftover() bool {
	p.mu.Lock()
	has := len(p.leftover) > 0
	p.mu.Unlock()
	return has
}

func (p *stdinPump) takeLeftover() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.leftover) == 0 {
		return nil
	}
	out := p.leftover
	p.leftover = nil
	return out
}

func (p *stdinPump) putLeftover(data []byte) {
	if len(data) == 0 {
		return
	}
	p.mu.Lock()
	p.leftover = append(append([]byte(nil), data...), p.leftover...)
	p.mu.Unlock()
}

func (i *InputExtension) getPump(r io.Reader) *stdinPump {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.pump != nil && (!i.pump.isClosed() || i.pump.hasLeftover()) && sameReader(i.pump.r, r) {
		return i.pump
	}
	i.pump = newStdinPump(r)
	return i.pump
}

func initBoxSelection(box *Box) {
	box.ensureInit()
	box.syncPendingChoices()
	if choices, _ := box.Snapshot(); len(choices) > 0 && box.menuIdx == 0 {
		for idx, ch := range choices {
			if ch.Current {
				box.menuIdx = idx
				break
			}
		}
	}
}

func (i *InputExtension) acquireRawMode(u *core.UI, scr *Screen) func() {
	f, ok := u.StdinFile()
	if !ok || !u.StdinIsTTY() {
		return nil
	}
	enableFn := enableRawMode
	if i.rawModeEnable != nil {
		enableFn = i.rawModeEnable
	}
	restoreTermFn := restoreTermios
	if i.rawModeRestore != nil {
		restoreTermFn = i.rawModeRestore
	}
	i.mu.Lock()
	if i.rawModeDepth > 0 {
		i.rawModeDepth++
		i.mu.Unlock()
		return func() {
			i.mu.Lock()
			if i.rawModeDepth > 0 {
				i.rawModeDepth--
			}
			i.mu.Unlock()
		}
	}
	i.mu.Unlock()
	st, err := enableFn(f.Fd())
	if err != nil {
		return nil
	}
	i.mu.Lock()
	i.rawModeDepth++
	i.mu.Unlock()
	if !isDumbTerm() {
		scr.WriteRaw(termRawEnableSeq)
	}
	return func() {
		i.mu.Lock()
		shouldRestore := false
		if i.rawModeDepth > 0 {
			i.rawModeDepth--
			shouldRestore = i.rawModeDepth == 0
		}
		i.mu.Unlock()
		if shouldRestore {
			if !isDumbTerm() {
				scr.WriteRaw(termRawDisableSeq)
			}
			_ = restoreTermFn(f.Fd(), st)
		}
	}
}

func (i *InputExtension) activateBox(box *Box, cols, rows int) func() {
	i.mu.Lock()
	prevActiveBox := i.activeBox
	i.activeBox = box
	i.lastCols = cols
	i.lastRows = rows
	i.mu.Unlock()
	return func() {
		i.mu.Lock()
		if i.activeBox == box {
			i.activeBox = prevActiveBox
		}
		i.mu.Unlock()
	}
}

type inputRunSession struct {
	ext      *InputExtension
	ctx      context.Context
	box      *Box
	u        *core.UI
	scr      *Screen
	pump     *stdinPump
	pending  []byte
	escTimer *time.Timer
	escC     <-chan time.Time
}

func (s *inputRunSession) drawCurrent() {
	if s.u != nil && s.u.RefreshBottomBar(s.box) && s.scr.DrawnLines() > 0 {
		s.scr.Clear()
	}
	c, r := s.u.Size()
	s.scr.Draw(s.ext.renderAllLines(s.box, c, r), false)
	if s.u != nil {
		s.u.RedrawBottomBar()
	}
}

func (s *inputRunSession) stopEscTimer() {
	if s.escTimer != nil {
		s.escTimer.Stop()
		s.escTimer = nil
		s.escC = nil
	}
}

func (s *inputRunSession) armEscTimer() {
	s.escTimer = time.NewTimer(30 * time.Millisecond)
	s.escC = s.escTimer.C
}

func (s *inputRunSession) finishKeyResult(res string, err error, cols int) (string, error) {
	if err != nil {
		s.scr.Clear()
		if s.u != nil {
			s.u.InvalidateBottomBar()
			s.u.RefreshBottomBar(s.box)
		}
		if !s.box.Session && errors.Is(err, ErrDialogCancelled) {
			s.scr.DiscardTrace()
		}
		return "", err
	}
	if s.box.Session {
		finalLines := s.ext.renderBoxLines(s.box, cols, true)
		if strings.HasPrefix(strings.TrimSpace(res), "/") {
			s.scr.Clear()
			s.scr.SetTrace(finalLines)
		} else {
			s.scr.Draw(finalLines, true)
		}
	} else {
		s.scr.Clear()
	}
	if s.u != nil {
		s.u.InvalidateBottomBar()
		s.u.RefreshBottomBar(s.box)
	}
	return res, nil
}

func (s *inputRunSession) handleEvents(events []KeyEvent) (bool, string, error) {
	c, _ := s.u.Size()
	queue := events
	for len(queue) > 0 {
		ev := queue[0]
		var remBytes []byte
		for _, remEv := range queue[1:] {
			remBytes = append(remBytes, remEv.Raw...)
		}
		remBytes = append(remBytes, s.pending...)
		s.pending = nil
		queue = nil
		s.pump.putLeftover(remBytes)

		done, res, err := s.ext.ProcessKey(s.ctx, s.box, ev, c)
		if done {
			finalRes, finalErr := s.finishKeyResult(res, err, c)
			return true, finalRes, finalErr
		}

		if leftover := s.pump.takeLeftover(); len(leftover) > 0 {
			nextEvents, n := ParseKeys(leftover, false)
			s.pending = leftover[n:]
			queue = nextEvents
		}
	}
	s.drawCurrent()
	return false, "", nil
}

func (s *inputRunSession) consumePending(flush bool) (bool, string, error) {
	events, n := ParseKeys(s.pending, flush)
	s.pending = s.pending[n:]
	if len(events) > 0 {
		if done, res, err := s.handleEvents(events); done {
			return true, res, err
		}
	}
	if len(s.pending) > 0 {
		s.armEscTimer()
	}
	return false, "", nil
}

func (s *inputRunSession) flushAndExit(exitErr error) (bool, string, error) {
	if len(s.pending) > 0 {
		events, _ := ParseKeys(s.pending, true)
		s.pending = nil
		if done, res, err := s.handleEvents(events); done {
			return true, res, err
		}
	}
	s.scr.Clear()
	return true, "", exitErr
}

func (s *inputRunSession) handleReadChunk(chunk readChunk, ok bool) (bool, string, error) {
	s.stopEscTimer()
	if !ok {
		s.pump.markReceived(io.EOF)
		return s.flushAndExit(io.EOF)
	}
	s.pump.markReceived(chunk.err)
	if len(chunk.data) > 0 {
		s.pending = append(s.pending, chunk.data...)
		if done, res, err := s.consumePending(false); done {
			return true, res, err
		}
	}
	if chunk.err != nil {
		return s.flushAndExit(chunk.err)
	}
	s.pump.requestRead()
	return false, "", nil
}

// Run führt einen universellen interaktiven Dialog für box aus.
func (i *InputExtension) Run(ctx context.Context, box *Box) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if box == nil {
		return "", nil
	}
	initBoxSelection(box)

	u := i.ui()
	scr := i.Screen()
	if box.Session {
		scr.DiscardTrace()
	}

	if restoreFn := i.acquireRawMode(u, scr); restoreFn != nil {
		defer restoreFn()
	}

	cols, rows := u.Size()
	defer i.activateBox(box, cols, rows)()

	stopWinch := i.startResizeWatcher(ctx, scr.DrawnLines)
	defer stopWinch()

	if u != nil {
		u.RefreshBottomBar(box)
	}

	sess := &inputRunSession{
		ext:  i,
		ctx:  ctx,
		box:  box,
		u:    u,
		scr:  scr,
		pump: i.getPump(u.Stdin),
	}
	defer sess.stopEscTimer()

	sess.drawCurrent()

	if leftover := sess.pump.takeLeftover(); len(leftover) > 0 {
		sess.pending = append(sess.pending, leftover...)
		if done, res, err := sess.consumePending(false); done {
			return res, err
		}
	}

	var coreRefreshCh <-chan struct{}
	if box.coreBox != nil {
		coreRefreshCh = box.coreBox.RefreshNotify()
		box.syncCoreBox()
	}

	sess.pump.requestRead()

	for {
		select {
		case <-ctx.Done():
			sess.pump.putLeftover(sess.pending)
			scr.Clear()
			if !box.Session {
				scr.DiscardTrace()
			}
			return "", ctx.Err()

		case <-i.refreshCh:
			sess.drawCurrent()

		case <-box.refreshCh:
			sess.drawCurrent()

		case <-coreRefreshCh:
			box.syncCoreBox()
			sess.drawCurrent()

		case <-sess.escC:
			sess.escTimer = nil
			sess.escC = nil
			if len(sess.pending) > 0 {
				if done, res, err := sess.consumePending(true); done {
					return res, err
				}
				sess.pump.requestRead()
			}

		case chunk, ok := <-sess.pump.resCh:
			if done, res, err := sess.handleReadChunk(chunk, ok); done {
				return res, err
			}
		}
	}
}

// Read übernimmt UI.Read im TTY-Modus als interaktive Session-Box
// und fällt bei Non-TTY-Stdin oder Non-TTY-Stdout automatisch auf den Plain-Line-Reader zurück.
func (i *InputExtension) Read(ctx context.Context) (string, error) {
	u := i.ui()
	if u == nil {
		return "", io.EOF
	}
	if !u.TTY() || !u.StdinIsTTY() {
		return u.ReadLine(ctx)
	}
	box := NewBox()
	box.Session = true
	i.mu.Lock()
	if i.hasPrefill {
		box.Text = i.prefillText
		box.Pos = utf8.RuneCountInString(box.Text)
		i.prefillText = ""
		i.hasPrefill = false
	}
	i.mu.Unlock()
	return i.Run(ctx, box)
}

func (i *InputExtension) install() {
	if i == nil {
		return
	}
	u := i.ui()
	if u == nil {
		return
	}
	u.SetMarked(true)
	u.SetReadFunc(i.Read)
	u.SetInputActiveFunc(func() bool {
		return u.TTY() && u.StdinIsTTY()
	})

	i.installMu.Lock()
	defer i.installMu.Unlock()

	i.mu.Lock()
	alreadyInstalled := i.installed
	i.mu.Unlock()
	if alreadyInstalled || !u.TTY() || !u.StdinIsTTY() {
		return
	}

	var origStdout, origStderr io.Writer
	var scr *Screen
	u.WrapWriters(func(stdout, stderr io.Writer) (io.Writer, io.Writer) {
		origStdout = stdout
		origStderr = stderr
		scr = NewScreen(stdout)
		scr.onRedraw = i.Refresh
		scr.onLayout = i.layoutForScreen
		var newStderr io.Writer
		if stderr != nil {
			newStderr = &stderrTraceWriter{screen: scr, errOut: stderr}
		}
		return scr, newStderr
	})

	i.mu.Lock()
	i.origStdout = origStdout
	i.origStderr = origStderr
	i.screen = scr
	i.installed = true
	i.mu.Unlock()
}

func (i *InputExtension) uninstall() {
	if i == nil {
		return
	}
	i.installMu.Lock()
	defer i.installMu.Unlock()

	i.mu.Lock()
	winchStop := i.winchStop
	i.winchStop = nil
	scr := i.screen
	wasInstalled := i.installed
	origStdout := i.origStdout
	origStderr := i.origStderr
	if wasInstalled {
		i.origStdout = nil
		i.origStderr = nil
		i.installed = false
	}
	i.mu.Unlock()

	if winchStop != nil {
		winchStop()
	}
	if scr != nil {
		scr.DiscardTrace()
		scr.Clear()
	}
	u := i.ui()
	if u != nil {
		u.SetInputActiveFunc(nil)
		if wasInstalled {
			u.SwapWriters(origStdout, origStderr)
		}
	}
}

func (i *InputExtension) onKernelStart(_ *core.Call) error {
	i.install()
	return nil
}

func (i *InputExtension) wrapKernelSession(_ *core.Call, next func() error) error {
	defer i.uninstall()
	return next()
}

// RunDialog führt eine *core.DialogBox (bzw. *core.Box) über InputExtension.Run aus.
func (i *InputExtension) RunDialog(ctx context.Context, box *core.DialogBox) (string, error) {
	if i == nil || box == nil {
		return "", nil
	}
	return i.Run(ctx, boxFromCoreDialog(box))
}

func (i *InputExtension) onAsking(call *core.Call) error {
	if call == nil {
		return nil
	}
	if core.IsAskingSuppressed(call.Context) {
		call.Result = false
		return nil
	}
	call.Result = i.Asking()
	return nil
}

func (i *InputExtension) onRun(call *core.Call) error {
	if call == nil || call.HasResult() {
		return nil
	}
	if len(call.Args) == 0 {
		return nil
	}
	ctx := call.Context
	if ctx == nil {
		ctx = context.Background()
	}
	switch b := call.Args[0].(type) {
	case *Box:
		if b == nil {
			return nil
		}
		res, err := i.Run(ctx, b)
		call.SetResult(res)
		return err
	case *core.DialogBox:
		if b == nil {
			return nil
		}
		res, err := i.RunDialog(ctx, b)
		call.SetResult(res)
		return err
	default:
		return nil
	}
}

func (i *InputExtension) onChatChoose(call *core.Call) error {
	if call == nil || !i.Asking() {
		return nil
	}
	var chats []chat.ChatSummary
	if len(call.Args) > 0 {
		if list, ok := call.Args[0].([]chat.ChatSummary); ok {
			chats = list
		}
	}
	if len(chats) == 0 {
		return nil
	}
	slices.SortFunc(chats, func(a, b chat.ChatSummary) int {
		if c := cmp.Compare(b.Updated.UnixNano(), a.Updated.UnixNano()); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	now := time.Now()
	if i.Store != nil && i.Store.Now != nil {
		now = i.Store.Now()
	}
	choices := make([]Choice, len(chats))
	for idx, c := range chats {
		lbl := strings.TrimSpace(c.Title)
		if lbl == "" {
			lbl = strings.TrimSpace(c.LastInput)
		}
		if lbl == "" {
			lbl = c.Cwd
		}
		lbl = core.SanitizeTerminalText(strings.ReplaceAll(lbl, "\n", " "))
		choices[idx] = Choice{
			Value:       c.ID,
			Label:       sanitizeSingleLine(c.ID),
			Description: chat.Age(now.Sub(c.Updated)) + "  " + lbl,
		}
	}
	box := NewBox()
	box.Label = "Resume chat"
	box.Choices = choices

	ctx := call.Context
	if ctx == nil {
		ctx = context.Background()
	}
	chosen, err := i.Run(ctx, box)
	if err != nil {
		if errors.Is(err, ErrDialogCancelled) {
			if len(call.Args) > 1 {
				if ab, ok := call.Args[1].(*bool); ok && ab != nil {
					*ab = true
				}
			}
			call.SetResult("")
			return nil
		}
		return err
	}
	call.SetResult(chosen)
	return nil
}

// RegisterHooks registriert die Hooks der InputExtension.
func (i *InputExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.After("kernel.start", -1, i.onKernelStart)
	hooks.Wrap("kernel.session", -1, i.wrapKernelSession)
	hooks.After("input.asking", 0, i.onAsking)
	hooks.Before("input.run", 0, i.onRun)
	hooks.Before("chat.choose", 0, i.onChatChoose)
}

// Register registriert Hooks der InputExtension.
func (i *InputExtension) Register(hooks *core.HookRegistry, _ *core.CommandRegistry) {
	i.RegisterHooks(hooks)
}

// Plugin liefert das gebündelte input-Plugin für die PluginRegistry.
func (i *InputExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "input",
		Meta: core.PluginMeta{
			Description: "Interaktive Scrollback-only Terminal-UI, Dialoge, History und Completions",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After("kernel.start", -1, i.onKernelStart)
			reg.Wrap("kernel.session", -1, i.wrapKernelSession)
			reg.After("input.asking", 0, i.onAsking)
			reg.Before("input.run", 0, i.onRun)
			reg.Before("chat.choose", 0, i.onChatChoose)
		},
	}
}

// Dialog-Hilfsfunktionen für andere Extensions (delegieren an internal/core
// für Abwärtskompatibilität bestehender Extensions-Aufrufer).

// WithAskingSuppressed markiert ctx so, dass interaktive Rückfragen (input.asking) deaktiviert sind.
func WithAskingSuppressed(ctx context.Context) context.Context {
	return core.WithAskingSuppressed(ctx)
}

func asking(ctx context.Context, hooks *core.HookRegistry, ui *core.UI) bool {
	return core.Asking(ctx, hooks, ui)
}

func runDialog(ctx context.Context, hooks *core.HookRegistry, ui *core.UI, box *Box) (string, bool, error) {
	if box == nil {
		return "", false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	box.ensureInit()
	if hooks == nil {
		if ui != nil && ui.HasRunDialogFunc() {
			res, err := ui.RunDialog(ctx, box.toCoreDialog())
			if err != nil {
				if errors.Is(err, ErrDialogCancelled) || errors.Is(err, io.EOF) {
					return "", true, nil
				}
				return "", false, err
			}
			return res, false, nil
		}
		return "", false, nil
	}
	res, err := hooks.InvokeContext(ctx, "input.run", func(_ context.Context, _ *core.Call) (any, error) {
		return "", ErrDialogCancelled
	}, box, ui)
	if err != nil {
		if errors.Is(err, ErrDialogCancelled) || errors.Is(err, io.EOF) {
			return "", true, nil
		}
		return "", false, err
	}
	s, _ := res.(string)
	return s, false, nil
}

// RunDialog führt box über den Hook "input.run" aus und liefert (Ergebnis, Abgebrochen, Fehler).
func RunDialog(ctx context.Context, hooks *core.HookRegistry, ui *core.UI, box *Box) (string, bool, error) {
	return runDialog(ctx, hooks, ui, box)
}
