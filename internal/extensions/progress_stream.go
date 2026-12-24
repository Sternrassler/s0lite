package extensions

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/tools"
)

func splitStableMarkdown(buf string) (stable, pending string) {
	if buf == "" {
		return "", ""
	}
	lastNL := strings.LastIndexByte(buf, '\n')
	if lastNL < 0 {
		return "", buf
	}
	completePart := buf[:lastNL+1]
	incompleteTail := buf[lastNL+1:]
	lines := strings.Split(completePart[:len(completePart)-1], "\n")

	inFence := false
	var fenceChar byte
	fenceLen := 0
	fenceStartLine := -1

	inTable := false
	tableStartLine := -1

	for i, l := range lines {
		if inFence {
			if isFenceClose(l, fenceChar, fenceLen) {
				inFence = false
				fenceStartLine = -1
			}
			continue
		}
		if fc, fl, ok := parseFenceOpen(l); ok {
			inFence = true
			fenceChar = fc
			fenceLen = fl
			fenceStartLine = i
			inTable = false
			tableStartLine = -1
			continue
		}
		if strings.TrimSpace(l) != "" && isTableRow(l) {
			if !inTable {
				inTable = true
				tableStartLine = i
			}
			continue
		}
		inTable = false
		tableStartLine = -1
	}

	holdFromLine := len(lines)
	if inFence && fenceStartLine >= 0 && fenceStartLine < holdFromLine {
		holdFromLine = fenceStartLine
	} else if inTable && tableStartLine >= 0 && tableStartLine < holdFromLine {
		holdFromLine = tableStartLine
	}

	if holdFromLine == 0 {
		return "", buf
	}
	if holdFromLine == len(lines) {
		return completePart, incompleteTail
	}
	stable = strings.Join(lines[:holdFromLine], "\n") + "\n"
	pending = strings.Join(lines[holdFromLine:], "\n") + "\n" + incompleteTail
	return stable, pending
}

func countProgressCursorUpLines(text string, cols int) int {
	if cols <= 0 {
		cols = 80
	}
	cleaned := core.SanitizeTerminalText(text)
	lines := 0
	col := 0
	for _, r := range cleaned {
		if r == '\n' {
			lines++
			col = 0
			continue
		}
		if r == '\t' {
			nextTab := ((col / 8) + 1) * 8
			if nextTab > cols {
				lines++
				col = 0
			} else {
				col = nextTab
			}
			continue
		}
		rw := core.RuneDisplayWidth(r)
		if rw == 0 {
			continue
		}
		if col > 0 && col+rw > cols {
			lines++
			col = 0
		}
		col += rw
	}
	return lines
}

func (p *ProgressExtension) stdoutScreen() *Screen {
	u := p.ui()
	if u == nil {
		return nil
	}
	w, _ := u.Writers()
	for w != nil {
		if scr, ok := w.(*Screen); ok {
			return scr
		}
		unwrapper, ok := w.(interface{ Unwrap() io.Writer })
		if !ok {
			break
		}
		next := unwrapper.Unwrap()
		if next == w {
			break
		}
		w = next
	}
	return nil
}

func (p *ProgressExtension) activeScreen() *Screen {
	if scr := p.stdoutScreen(); scr != nil {
		return scr
	}
	if p != nil && p.Input != nil {
		p.Input.mu.Lock()
		scr := p.Input.screen
		p.Input.mu.Unlock()
		return scr
	}
	return nil
}

func (p *ProgressExtension) screenLayoutFunc() func(string, string) string {
	scr := p.stdoutScreen()
	if scr == nil {
		return nil
	}
	scr.mu.Lock()
	fn := scr.onLayout
	scr.mu.Unlock()
	return fn
}

func (p *ProgressExtension) writeScrollbackTextAndCount(text string, markMD bool) int {
	if text == "" {
		return 0
	}
	u := p.ui()
	if markMD && u.TTY() {
		cols := u.Columns()
		if cols <= 0 {
			cols = 80
		}
		if layoutFn := p.screenLayoutFunc(); layoutFn != nil {
			rendered := layoutFn(text, "md")
			u.Write(text, core.WriteOptions{Mark: "md", Marked: true})
			return countProgressCursorUpLines(rendered, cols)
		}
		// Ohne gebundenen Screen mit onLayout keine rohen APC-Marks emittieren;
		// der bereinigte Klartext stimmt dann 1:1 mit der gezählten Zeilenhöhe überein.
		u.Write(text, core.WriteOptions{})
		return countProgressCursorUpLines(text, cols)
	}
	u.Write(text, core.WriteOptions{})
	return 0
}

func (p *ProgressExtension) writeScrollbackText(text string, markMD bool) {
	_ = p.writeScrollbackTextAndCount(text, markMD)
}

func (p *ProgressExtension) writeScrollbackLine(rawLine string) {
	if rawLine == "" {
		return
	}
	u := p.ui()
	if u.TTY() {
		u.Write(collapseBackspaceForScrollback(rawLine)+"\n", core.WriteOptions{Raw: true})
	}
}

type liveStepSnapshot struct {
	step      *tools.Step
	startedAt time.Time
	groupIdx  int
	groupSize int
}

func isSafeLiveSGR(seq string) bool {
	if len(seq) < 3 || seq[0] != 0x1b || seq[1] != '[' || seq[len(seq)-1] != 'm' {
		return false
	}
	for i := 2; i < len(seq)-1; i++ {
		if (seq[i] < '0' || seq[i] > '9') && seq[i] != ';' {
			return false
		}
	}
	return true
}

func sanitizeLiveHookRow(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			end := scanEscape(s, i)
			seq := s[i:end]
			if isSafeLiveSGR(seq) {
				b.WriteString(seq)
			}
			i = end
			continue
		}
		if s[i] == 0xc2 && i+1 < len(s) && s[i+1] >= 0x80 && s[i+1] <= 0x9f {
			i = scanC1(s, i)
			continue
		}
		if s[i] == '\t' {
			b.WriteByte(' ')
			i++
			continue
		}
		if s[i] < 0x20 || s[i] == 0x7f {
			i++
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func (p *ProgressExtension) updateLive(pendingMD string) {
	if p.Input == nil || !p.ui().TTY() {
		return
	}
	now := p.now()
	u := p.ui()
	width := u.Columns()
	if width <= 0 {
		width = 80
	}

	p.mu.Lock()
	active := p.turnActive && !p.skipped
	var compactLine string
	var runningSnaps []liveStepSnapshot
	mdRenderer := p.mdRenderer
	if active {
		if pendingMD != "" && mdRenderer == nil {
			mdRenderer = NewMarkdownExtension(p.hooks(), u)
			p.mdRenderer = mdRenderer
		}
		for _, st := range p.steps[p.compactStartIdx:] {
			if st.verbosity == "compact" {
				compactLine = p.compactLineLocked(now, width)
				break
			}
		}
		for _, st := range p.steps {
			if !st.finished && (st.verbosity == "default" || st.verbosity == "preview") {
				runningSnaps = append(runningSnaps, liveStepSnapshot{
					step:      st.stepSnapshot(nil),
					startedAt: st.startedAt,
					groupIdx:  st.groupIdx,
					groupSize: st.groupSize,
				})
			}
		}
	}
	p.mu.Unlock()

	if !active {
		p.Input.ClearLive()
		return
	}

	var lines []string
	if pendingMD != "" {
		rendered := mdRenderer.Render(pendingMD, width)
		rendered = strings.TrimSuffix(rendered, "\n")
		if rendered != "" {
			lines = append(lines, strings.Split(rendered, "\n")...)
		}
	}
	if compactLine != "" {
		lines = append(lines, compactLine)
	}
	for _, rs := range runningSnaps {
		bracket := p.GroupBracket(rs.groupIdx, rs.groupSize)
		lines = append(lines, p.Row(rs.step, true, now.Sub(rs.startedAt), bracket, width))
	}

	turnLine := p.Line(now)
	if turnLine != "" {
		lines = append(lines, turnLine)
	}

	var extraRows []string
	res, err := p.hooks().Invoke("progress.rows", func(_ *core.Call) (any, error) {
		return &extraRows, nil
	}, &extraRows, now, width)
	if err == nil {
		if len(extraRows) == 0 {
			extraRows = coerceStringSlice(res)
		}
		for _, row := range extraRows {
			cleaned := sanitizeLiveHookRow(row)
			if strings.TrimSpace(cleaned) != "" {
				lines = append(lines, cleaned)
			}
		}
	}
	p.Input.SetLive(lines)
}

// FlushStream flusht abgeschlossene Markdown-Zeilen mit Mark "md" in den Scrollback
// und aktualisiert InputExtension.Live mit zurückgehaltenen Inhalten sowie Statuszeile.
func (p *ProgressExtension) FlushStream() {
	if p == nil {
		return
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()

	p.mu.Lock()
	if !p.turnActive || p.skipped {
		p.mu.Unlock()
		return
	}
	p.tickCount++
	tty := p.ui().TTY()
	var stable, pending string
	if tty && p.streamBuf.Len() > 0 {
		stable, pending = splitStableMarkdown(p.streamBuf.String())
		if stable != "" {
			p.streamBuf.Reset()
			p.streamBuf.WriteString(pending)
		}
	}
	p.mu.Unlock()

	if tty && stable != "" {
		writtenLines := p.writeScrollbackTextAndCount(stable, true)
		if writtenLines > 0 {
			p.mu.Lock()
			p.flushedLinesInRound += writtenLines
			p.mu.Unlock()
		}
	}
	if tty {
		p.updateLive(pending)
	}
}

func (p *ProgressExtension) startTickerLocked() {
	if !p.ui().TTY() || p.tickCancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	p.tickCancel = cancel
	p.tickDone = done
	interval := p.tickInterval()

	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				p.FlushStream()
			}
		}
	}()
}

func (p *ProgressExtension) stopTicker() {
	p.mu.Lock()
	cancel := p.tickCancel
	done := p.tickDone
	p.tickCancel = nil
	p.tickDone = nil
	p.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (p *ProgressExtension) shouldBegin(job string) bool {
	res, err := p.hooks().Invoke("progress.begin", func(_ *core.Call) (any, error) {
		return true, nil
	}, job)
	if err != nil {
		return false
	}
	allowed, ok := res.(bool)
	return ok && allowed
}

func (p *ProgressExtension) onWorkBegin(call *core.Call) error {
	job := "work"
	if call != nil && len(call.Args) > 0 {
		if s, ok := call.Args[0].(string); ok && s != "" {
			job = s
		}
	}

	p.mu.Lock()
	p.workDepth++
	if p.workDepth > 1 {
		p.mu.Unlock()
		return nil
	}
	p.mu.Unlock()

	committed := false
	defer func() {
		if !committed {
			p.stopTicker()
			p.mu.Lock()
			if p.workDepth > 0 {
				p.workDepth--
			}
			if p.workDepth == 0 {
				p.turnActive = false
				p.skipped = false
			}
			p.mu.Unlock()
		}
	}()

	allowed := p.shouldBegin(job)

	p.mu.Lock()
	p.skipped = !allowed
	p.turnActive = true
	p.turnStart = p.now()
	p.turnState = "working"
	p.clearLLMWaitLocked()
	p.paused = false
	p.finishWritten = false
	p.modelName = ""
	p.requests = 0
	p.inTokens = 0
	p.outTokens = 0
	p.tickCount = 0
	p.streamBuf.Reset()
	p.streamedInRound = false
	p.streamEndedNL = false
	p.flushedLinesInRound = 0
	p.pendingGroupSize = 0
	p.pendingGroupNext = 0
	p.steps = nil
	p.stepByPtr = make(map[*tools.Step]*progressStepEntry)
	p.compactStartIdx = 0
	if allowed {
		p.startTickerLocked()
	}
	p.mu.Unlock()

	if allowed && p.ui().TTY() {
		p.updateLive("")
	}
	committed = true
	return nil
}

func (p *ProgressExtension) wrapWork(call *core.Call, next func() error) error {
	if err := p.onWorkBegin(call); err != nil {
		return err
	}
	finished := false
	defer func() {
		if !finished {
			endCall := &core.Call{Err: errors.New("panic in agent.work hook")}
			if call != nil && call.Err != nil {
				endCall.Err = call.Err
			}
			_ = p.onWorkEnd(endCall)
		}
	}()
	runErr := next()
	finished = true
	if call != nil {
		call.Err = runErr
		_ = p.onWorkEnd(call)
	} else {
		_ = p.onWorkEnd(&core.Call{Err: runErr})
	}
	return runErr
}

func (p *ProgressExtension) onWorkEnd(call *core.Call) error {
	var turnErr error
	if call != nil {
		turnErr = call.Err
	}

	p.mu.Lock()
	if p.workDepth <= 0 {
		p.mu.Unlock()
		return nil
	}
	p.workDepth--
	if p.workDepth > 0 {
		p.mu.Unlock()
		return nil
	}
	skipped := p.skipped
	p.mu.Unlock()

	p.stopTicker()

	if skipped {
		p.mu.Lock()
		p.turnActive = false
		p.skipped = false
		p.mu.Unlock()
		return nil
	}

	p.writeMu.Lock()
	defer p.writeMu.Unlock()

	now := p.now()
	tty := p.ui().TTY()
	width := p.ui().Columns()
	if width <= 0 {
		width = 80
	}

	// Laufende Steps bei Abbruch/Ende sauber abschließen
	type unfinishedSnapshot struct {
		step      *tools.Step
		duration  time.Duration
		groupIdx  int
		groupSize int
		verbosity string
		output    string
	}
	var unfinishedSnaps []unfinishedSnapshot
	p.mu.Lock()
	for _, st := range p.steps {
		if st.finished {
			continue
		}
		st.finished = true
		if st.duration == 0 {
			st.duration = now.Sub(st.startedAt)
		}
		if errors.Is(turnErr, context.Canceled) {
			st.ok = tools.BoolPtr(false)
		}
		if tty && (st.verbosity == "default" || st.verbosity == "preview") {
			unfinishedSnaps = append(unfinishedSnaps, unfinishedSnapshot{
				step:      st.stepSnapshot(nil),
				duration:  st.duration,
				groupIdx:  st.groupIdx,
				groupSize: st.groupSize,
				verbosity: st.verbosity,
				output:    st.output,
			})
		}
	}

	var compactToWrite string
	if tty {
		for _, st := range p.steps[p.compactStartIdx:] {
			if st.verbosity == "compact" {
				compactToWrite = p.compactLineLocked(now, width)
				p.compactStartIdx = len(p.steps)
				break
			}
		}
	}

	flushedLines := p.flushedLinesInRound
	p.flushedLinesInRound = 0
	remainingStream := p.streamBuf.String()
	p.streamBuf.Reset()
	streamLost := errors.Is(turnErr, llm.ErrStreamLost)
	if streamLost {
		remainingStream = ""
	}
	needPipeNL := !tty && p.streamedInRound && !p.streamEndedNL
	p.streamedInRound = false
	p.streamEndedNL = false

	shouldWriteFinish := tty && !p.finishWritten
	if shouldWriteFinish {
		p.finishWritten = true
	}
	p.mu.Unlock()

	if p.Input != nil && tty {
		p.Input.ClearLive()
	}

	if tty {
		if scr := p.activeScreen(); scr != nil {
			scr.Clear()
		}
		if streamLost && flushedLines > 0 {
			// EraseLines nutzt relative Cursor-Bewegung (\x1b[NA); Zeilen, die bei sehr
			// langen Teilantworten bereits aus dem sichtbaren Terminal-Viewport gescrollt
			// sind, können bauartbedingt nicht rückwirkend gelöscht werden.
			p.ui().EraseLines(flushedLines)
		}
		if compactToWrite != "" {
			p.writeScrollbackLine(compactToWrite)
		}
		for _, us := range unfinishedSnaps {
			bracket := p.GroupBracket(us.groupIdx, us.groupSize)
			p.writeScrollbackLine(p.Row(us.step, false, us.duration, bracket, width))
			if us.verbosity == "preview" && us.output != "" {
				for _, pl := range formatStepPreviewLines(p.ui(), us.output, us.groupIdx, us.groupSize, width) {
					p.writeScrollbackLine(pl)
				}
			}
		}
		if remainingStream != "" {
			if !strings.HasSuffix(remainingStream, "\n") {
				remainingStream += "\n"
			}
			p.writeScrollbackText(remainingStream, true)
		}
		if shouldWriteFinish {
			p.writeScrollbackLine(p.FinishLine(now, turnErr))
		}
	} else if needPipeNL {
		p.ui().Write("\n", core.WriteOptions{})
	}

	p.mu.Lock()
	p.turnActive = false
	p.mu.Unlock()
	return nil
}
