package extensions

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/terminal"
	"github.com/Sternrassler/s0lite/internal/tools"
)

const (
	// SLOW ist die Dauerschwelle, ab der Steps ihre Laufzeit anzeigen.
	SLOW = 10 * time.Second
	// PEEK ist die maximale Anzahl angezeigter Output-Zeilen im verbosity-Modus "preview".
	PEEK = 5
	// StreamFlushInterval ist das 10-Hz-Intervall (100 ms) für Streaming-Flush und Animation.
	StreamFlushInterval = 100 * time.Millisecond
	// GlowPeriod ist die Taktperiode (1.6 s) für den Herzschlag-Glow laufender Steps.
	GlowPeriod = 1600 * time.Millisecond
)

// ErrPaused kennzeichnet einen pausierten Turn für den Ausgang "‖ Paused".
var ErrPaused = errors.New("Turn pausiert")

var validVerbosityLevels = []string{"minimal", "compact", "default", "preview"}

type progressStepEntry struct {
	step      *tools.Step
	tool      string
	title     string
	startedAt time.Time
	finished  bool
	duration  time.Duration
	ok        *bool
	output    string
	groupIdx  int
	groupSize int
	groupID   uint64
	verbosity string
}

func copyBoolPtr(b *bool) *bool {
	if b == nil {
		return nil
	}
	v := *b
	return &v
}

func (e *progressStepEntry) stepSnapshot(overrideOK *bool) *tools.Step {
	if e == nil {
		return nil
	}
	okVal := copyBoolPtr(e.ok)
	if overrideOK != nil {
		okVal = copyBoolPtr(overrideOK)
	}
	return &tools.Step{
		Tool:     e.tool,
		Title:    e.title,
		OK:       okVal,
		Duration: e.duration,
		Output:   e.output,
	}
}

// ProgressExtension steuert die Turn- und Step-Fortschrittsdarstellung rein über Hooks
// (skipbar vor "progress.begin") sowie Streaming-Pufferung und /verbosity.
type ProgressExtension struct {
	Config       *core.Config
	Hooks        *core.HookRegistry
	Store        *chat.Store
	Client       *llm.Client
	Input        *InputExtension
	UI           *core.UI
	Now          func() time.Time
	TickInterval time.Duration

	writeMu sync.Mutex
	mu      sync.Mutex

	workDepth           int
	skipped             bool
	turnActive          bool
	turnStart           time.Time
	turnState           string
	paused              bool
	finishWritten       bool
	modelName           string
	requests            int
	inTokens            int
	outTokens           int
	tickCount           int
	streamBuf           strings.Builder
	streamedInRound     bool
	streamEndedNL       bool
	flushedLinesInRound int

	pendingGroupSize int
	pendingGroupNext int
	groupSeq         uint64

	steps           []*progressStepEntry
	stepByPtr       map[*tools.Step]*progressStepEntry
	compactStartIdx int
	mdRenderer      *MarkdownExtension

	tickCancel context.CancelFunc
	tickDone   chan struct{}
}

// NewProgressExtension erzeugt eine konfigurierte ProgressExtension.
func NewProgressExtension(
	cfg *core.Config,
	hooks *core.HookRegistry,
	store *chat.Store,
	client *llm.Client,
	inp *InputExtension,
	ui *core.UI,
) *ProgressExtension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &ProgressExtension{
		Config:       cfg,
		Hooks:        hooks,
		Store:        store,
		Client:       client,
		Input:        inp,
		UI:           ui,
		Now:          time.Now,
		TickInterval: StreamFlushInterval,
		stepByPtr:    make(map[*tools.Step]*progressStepEntry),
		mdRenderer:   NewMarkdownExtension(hooks, ui),
	}
}

func (p *ProgressExtension) hooks() *core.HookRegistry {
	if p != nil && p.Hooks != nil {
		return p.Hooks
	}
	return core.Hooks
}

func (p *ProgressExtension) ui() *core.UI {
	if p != nil && p.UI != nil {
		return p.UI
	}
	return core.DefaultUI
}

func (p *ProgressExtension) config() *core.Config {
	if p != nil && p.Config != nil {
		return p.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

func (p *ProgressExtension) now() time.Time {
	if p != nil && p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *ProgressExtension) tickInterval() time.Duration {
	if p != nil && p.TickInterval > 0 {
		return p.TickInterval
	}
	return StreamFlushInterval
}

// Verbosity liefert die konfigurierte Verbosity-Stufe ("minimal", "compact", "default", "preview").
func (p *ProgressExtension) Verbosity() string {
	cfg := p.config()
	if cfg != nil {
		if v, ok := cfg.Get("verbosity"); ok {
			if s, ok := v.(string); ok {
				norm := strings.ToLower(strings.TrimSpace(s))
				if slices.Contains(validVerbosityLevels, norm) {
					return norm
				}
			}
		}
	}
	return "default"
}

func formatProgressDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	secs := int(d.Seconds())
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	if secs < 3600 {
		return fmt.Sprintf("%dm%02ds", secs/60, secs%60)
	}
	return fmt.Sprintf("%dh%02dm", secs/3600, (secs%3600)/60)
}

func shortProgressModel(model string) string {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return ""
	}
	if idx := strings.LastIndex(trimmed, "/"); idx >= 0 && idx+1 < len(trimmed) {
		return trimmed[idx+1:]
	}
	return trimmed
}

// Shine versieht text mit einem wandernden Glanz-Effekt in bold "highlight".
func (p *ProgressExtension) Shine(text string, tick int) string {
	u := p.ui()
	if text == "" || !uiColorsEnabled(u) {
		return text
	}
	rs := []rune(text)
	n := len(rs)
	if n == 0 {
		return ""
	}
	pos := tick % (n + 4)
	var b strings.Builder
	b.Grow(len(text) * 4)
	for i, r := range rs {
		ch := string(r)
		if i >= pos-2 && i <= pos {
			b.WriteString(u.Paint(ch, "highlight", true))
		} else {
			b.WriteString(u.Paint(ch, "muted", false))
		}
	}
	return b.String()
}

// GlowHex rendert das Step-Symbol "⬢" für laufende Steps in "blue" mit 1.6s-Herzschlag-Glow.
func (p *ProgressExtension) GlowHex(elapsed time.Duration) string {
	u := p.ui()
	if !uiColorsEnabled(u) {
		return "⬢"
	}
	if elapsed <= 0 {
		return u.Paint("⬢", "blue", false)
	}
	phase := float64(elapsed%GlowPeriod) / float64(GlowPeriod)
	pulse := 0.5 * (1.0 - math.Cos(2.0*math.Pi*phase))
	r := 137 + int(math.Round(pulse*60))
	g := 180 + int(math.Round(pulse*55))
	b := 250 + int(math.Round(pulse*5))
	return fmt.Sprintf("\x1b[38;2;%d;%d;%dm⬢\x1b[0m", r, g, b)
}

func (p *ProgressExtension) stepHex(running bool, elapsed time.Duration, ok *bool) string {
	u := p.ui()
	if running {
		return p.GlowHex(elapsed)
	}
	if ok == nil {
		return u.Paint("⬢", "highlight", false)
	}
	if *ok {
		return u.Paint("⬢", "success", false)
	}
	return u.Paint("⬢", "error", false)
}

// Group liefert für eine parallele Gruppe der Größe count die "muted"-Klammern
// ('┌', '│', '└') jeweils mit führendem Backspace.
func (p *ProgressExtension) Group(count int) []string {
	if count <= 1 {
		return nil
	}
	u := p.ui()
	brackets := make([]string, count)
	for i := 0; i < count; i++ {
		var sym string
		switch {
		case i == 0:
			sym = "┌"
		case i == count-1:
			sym = "└"
		default:
			sym = "│"
		}
		brackets[i] = "\b" + u.Paint(sym, "muted", false)
	}
	return brackets
}

// GroupBracket liefert die Klammer für Position index innerhalb einer Gruppe der Größe count.
func (p *ProgressExtension) GroupBracket(index, count int) string {
	if count <= 1 || index < 0 || index >= count {
		return ""
	}
	var sym string
	switch {
	case index == 0:
		sym = "┌"
	case index == count-1:
		sym = "└"
	default:
		sym = "│"
	}
	return "\b" + p.ui().Paint(sym, "muted", false)
}

func (p *ProgressExtension) tintStepTitle(step *tools.Step) string {
	u := p.ui()
	if step == nil {
		return ""
	}
	res, err := p.hooks().Invoke("progress.tint", func(_ *core.Call) (any, error) {
		clean := core.SanitizeTerminalText(strings.ReplaceAll(step.Title, "\n", " "))
		if step.Tool == "terminal" {
			return terminal.Highlight(u, clean), nil
		}
		return u.Paint(clean, "muted", false), nil
	}, step, u)
	if err == nil {
		if s, ok := res.(string); ok {
			return s
		}
	}
	clean := core.SanitizeTerminalText(strings.ReplaceAll(step.Title, "\n", " "))
	return u.Paint(clean, "muted", false)
}

// Row formatiert eine einzelne Step-Zeile mit "⬢", "progress.tint", UI.Cut,
// optionaler Gruppenklammer und Laufzeit ab SLOW = 10s.
func (p *ProgressExtension) Row(step *tools.Step, running bool, elapsed time.Duration, groupBracket string, width int) string {
	u := p.ui()
	if width <= 0 {
		width = u.Columns()
	}
	if width <= 0 {
		width = 80
	}
	var okPtr *bool
	if !running && step != nil {
		okPtr = step.OK
	}
	hex := p.stepHex(running, elapsed, okPtr)
	tinted := p.tintStepTitle(step)

	prefix := "  " + groupBracket
	durSuffix := ""
	if !running && elapsed >= SLOW {
		durSuffix = " " + u.Paint(formatProgressDuration(elapsed), "muted", false)
	}
	maxTitleW := max(1, width-Cells(prefix)-Cells(hex+" ")-Cells(durSuffix))
	cutTitle := u.Cut(tinted, maxTitleW)
	return u.Cut(prefix+hex+" "+cutTitle+durSuffix, width)
}

func formatStepPreviewLines(u *core.UI, output string, groupIdx, groupSize, width int) []string {
	clean := core.SanitizeTerminalText(strings.ReplaceAll(strings.ReplaceAll(output, "\r\n", "\n"), "\r", "\n"))
	rawLines := strings.Split(clean, "\n")
	for len(rawLines) > 0 && strings.TrimSpace(rawLines[len(rawLines)-1]) == "" {
		rawLines = rawLines[:len(rawLines)-1]
	}
	if len(rawLines) == 0 {
		return nil
	}
	if width <= 0 {
		width = u.Columns()
	}
	if width <= 0 {
		width = 80
	}

	groupPad := "  "
	if groupSize > 1 && groupIdx < groupSize-1 {
		groupPad = " " + u.Paint("│", "muted", false)
	}

	limit := min(len(rawLines), PEEK)
	out := make([]string, 0, limit+1)
	for i := 0; i < limit; i++ {
		var prefix string
		if i == 0 {
			prefix = groupPad + u.Paint("└", "muted", false) + " "
		} else {
			prefix = groupPad + "  "
		}
		avail := max(1, width-Cells(prefix))
		line := u.Cut(rawLines[i], avail)
		out = append(out, u.Cut(prefix+u.Paint(line, "muted", false), width))
	}
	if len(rawLines) > PEEK {
		out = append(out, u.Cut(groupPad+"  "+u.Paint("…", "muted", false), width))
	}
	return out
}

func collapseBackspaceForScrollback(line string) string {
	// UI.Write entfernt \b (0x08); "  \b" wird zu " ", damit Gruppenklammern bündig bleiben.
	return strings.ReplaceAll(line, "  \b", " ")
}

func (p *ProgressExtension) activeStatusLabelLocked() string {
	switch p.turnState {
	case "thinking":
		return "Thinking..."
	case "writing":
		return "Writing..."
	default:
		return "Working..."
	}
}

func (p *ProgressExtension) resolveModelNameLocked() string {
	if p.modelName != "" {
		return p.modelName
	}
	if cfg := p.config(); cfg != nil {
		_, mod := activeProviderAndModel(cfg)
		if mod != "" {
			return mod
		}
	}
	return ""
}

// Line formatiert die laufende Turn-Statuszeile mit Shine-Effekt, Modellname,
// Laufzeit, Requests ('↻') und Tokens ('↓'/'↑' via core.Number).
func (p *ProgressExtension) Line(now time.Time) string {
	u := p.ui()
	p.mu.Lock()
	label := p.activeStatusLabelLocked()
	tick := p.tickCount
	model := shortProgressModel(p.resolveModelNameLocked())
	start := p.turnStart
	reqs := p.requests
	inTok := p.inTokens
	outTok := p.outTokens
	p.mu.Unlock()

	if start.IsZero() {
		start = now
	}
	elapsed := now.Sub(start)

	parts := []string{p.Shine(label, tick)}
	if model != "" {
		parts = append(parts, u.Paint(core.SanitizeTerminalText(model), "muted", false))
	}
	parts = append(parts, u.Paint(formatProgressDuration(elapsed), "muted", false))
	if reqs > 0 {
		parts = append(parts, u.Paint(fmt.Sprintf("↻ %d", reqs), "muted", false))
	}
	if inTok > 0 || outTok > 0 {
		parts = append(parts, u.Paint(fmt.Sprintf("↓%s ↑%s", core.Number(inTok), core.Number(outTok)), "muted", false))
	}
	return u.Cut(strings.Join(parts, "  "), 0)
}

// FinishLine formatiert die abschließende Turn-Statuszeile mit HH:MM und Ausgang
// ('✔ Done', '■ Interrupted', '▲ Failed' oder '‖ Paused').
func (p *ProgressExtension) FinishLine(now time.Time, err error) string {
	u := p.ui()
	p.mu.Lock()
	model := shortProgressModel(p.resolveModelNameLocked())
	start := p.turnStart
	reqs := p.requests
	inTok := p.inTokens
	outTok := p.outTokens
	paused := p.paused
	p.mu.Unlock()

	if start.IsZero() {
		start = now
	}
	elapsed := now.Sub(start)

	var outcome string
	switch {
	case errors.Is(err, context.Canceled):
		outcome = u.Paint("■ Interrupted", "primary", false)
	case errors.Is(err, ErrPaused) || paused:
		outcome = u.Paint("‖ Paused", "primary", false)
	case err != nil:
		outcome = u.Paint("▲ Failed", "error", false)
	default:
		outcome = u.Paint("✔ Done", "primary", false)
	}

	parts := []string{
		outcome,
		u.Paint(now.Format("15:04"), "muted", false),
	}
	if model != "" {
		parts = append(parts, u.Paint(core.SanitizeTerminalText(model), "muted", false))
	}
	parts = append(parts, u.Paint(formatProgressDuration(elapsed), "muted", false))
	if reqs > 0 {
		parts = append(parts, u.Paint(fmt.Sprintf("↻ %d", reqs), "muted", false))
	}
	if inTok > 0 || outTok > 0 {
		parts = append(parts, u.Paint(fmt.Sprintf("↓%s ↑%s", core.Number(inTok), core.Number(outTok)), "muted", false))
	}
	return u.Cut(strings.Join(parts, "  "), 0)
}

func (p *ProgressExtension) compactLineLocked(now time.Time, width int) string {
	u := p.ui()
	if p.compactStartIdx >= len(p.steps) {
		return ""
	}
	slice := p.steps[p.compactStartIdx:]
	var b strings.Builder
	var prevGroup uint64
	for idx, st := range slice {
		if idx > 0 {
			if st.groupSize > 1 && st.groupID != 0 && st.groupID == prevGroup {
				b.WriteString(u.Paint("─", "muted", false))
			} else {
				b.WriteByte(' ')
			}
		}
		dur := st.duration
		if !st.finished {
			dur = now.Sub(st.startedAt)
		}
		b.WriteString(p.stepHex(!st.finished, dur, st.ok))
		if st.finished && dur >= SLOW {
			b.WriteString(u.Paint(formatProgressDuration(dur), "muted", false))
		}
		prevGroup = st.groupID
	}
	return u.Cut("  "+b.String(), width)
}

// CompactLine liefert die kompakte Symbolzeile ("⬢ ⬢13s ⬢─⬢15s─⬢") für den laufenden Turn.
func (p *ProgressExtension) CompactLine(width int) string {
	if width <= 0 {
		width = p.ui().Columns()
	}
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.compactLineLocked(now, width)
}

// splitStableMarkdown trennt buf in sofort flushbare abgeschlossene Markdown-Zeilen (stable)
// und zurückzuhaltende angebrochene Zeilen, offene Code-Fences oder offene Tabellen (pending).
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

func (p *ProgressExtension) onAgentState(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	state, _ := call.Args[0].(string)

	if state == "retry" {
		var attempt, maxAttempts int
		if len(call.Args) > 1 {
			attempt, _ = call.Args[1].(int)
		}
		if len(call.Args) > 2 {
			maxAttempts, _ = call.Args[2].(int)
		}

		p.writeMu.Lock()
		p.mu.Lock()
		if p.skipped {
			p.mu.Unlock()
			p.writeMu.Unlock()
			return nil
		}
		wasStreamed := p.streamedInRound
		endedNL := p.streamEndedNL
		flushedLines := p.flushedLinesInRound
		p.streamBuf.Reset()
		p.streamedInRound = false
		p.streamEndedNL = false
		p.flushedLinesInRound = 0
		p.turnState = "thinking"
		p.mu.Unlock()

		tty := p.ui().TTY()
		if tty {
			if p.Input != nil {
				p.Input.ClearLive()
			}
			if scr := p.activeScreen(); scr != nil {
				scr.Clear()
			}
			if flushedLines > 0 {
				// EraseLines nutzt relative Cursor-Bewegung (\x1b[NA); Zeilen, die bei sehr
				// langen Teilantworten bereits aus dem sichtbaren Terminal-Viewport gescrollt
				// sind, können bauartbedingt nicht rückwirkend gelöscht werden.
				p.ui().EraseLines(flushedLines)
			}
		} else if wasStreamed && !endedNL {
			p.ui().Write("\n", core.WriteOptions{})
		}
		if attempt > 0 && maxAttempts > 0 {
			p.ui().Write(fmt.Sprintf("Verbindung unterbrochen, neuer Versuch (%d/%d)\n", attempt, maxAttempts), core.WriteOptions{Color: "warning"})
		} else {
			p.ui().Write("Verbindung unterbrochen, neuer Versuch\n", core.WriteOptions{Color: "warning"})
		}
		if p.Input != nil && tty {
			p.updateLive("")
		}
		p.writeMu.Unlock()
		return nil
	}

	p.mu.Lock()
	if p.skipped {
		p.mu.Unlock()
		return nil
	}
	switch state {
	case "thinking":
		p.turnState = "thinking"
		p.mu.Unlock()
		if p.ui().TTY() {
			p.updateLive(p.pendingStreamText())
		}
		return nil

	case "tools", "working":
		p.turnState = "working"
		p.mu.Unlock()
		if p.ui().TTY() {
			p.updateLive(p.pendingStreamText())
		}
		return nil

	case "paused":
		p.paused = true
		p.mu.Unlock()
		return nil

	case "":
		wasStreamed := p.streamedInRound
		endedNL := p.streamEndedNL
		p.streamedInRound = false
		p.streamEndedNL = false
		p.mu.Unlock()
		if !p.ui().TTY() && wasStreamed && !endedNL {
			p.ui().Write("\n", core.WriteOptions{})
		}
		return nil

	default:
		p.turnState = "working"
		p.mu.Unlock()
		if p.ui().TTY() {
			p.updateLive(p.pendingStreamText())
		}
		return nil
	}
}

func (p *ProgressExtension) pendingStreamText() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.streamBuf.String()
}

// onAgentStream sammelt Stream-Chunks für TTY-Flush oder schreibt in Pipes direkt.
// Ist der Turn per Before("progress.begin") übersprungen (p.skipped == true),
// unterdrückt ProgressExtension bewusst jede Ausgabe, sodass ACP-/Pipe-Bridges (#13)
// die Stream-Verarbeitung exklusiv übernehmen können.
func (p *ProgressExtension) onAgentStream(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	chunk, _ := call.Args[0].(string)
	if chunk == "" {
		return nil
	}

	p.mu.Lock()
	if p.skipped {
		p.mu.Unlock()
		return nil
	}
	p.turnState = "writing"
	tty := p.ui().TTY()
	if tty {
		normalized := strings.ReplaceAll(strings.ReplaceAll(chunk, "\r\n", "\n"), "\r", "\n")
		p.streamBuf.WriteString(normalized)
		p.streamedInRound = true
		p.streamEndedNL = strings.HasSuffix(normalized, "\n")
		p.mu.Unlock()
		return nil
	}
	if cleaned := core.SanitizeTerminalText(chunk); cleaned != "" {
		p.streamedInRound = true
		p.streamEndedNL = strings.HasSuffix(cleaned, "\n")
	}
	p.mu.Unlock()

	p.ui().Write(chunk, core.WriteOptions{})
	return nil
}

func (p *ProgressExtension) onAgentCount(call *core.Call) error {
	usage, ok := extractUsageFromCountCall(call)
	if !ok {
		return nil
	}
	p.mu.Lock()
	if !p.skipped {
		p.inTokens += usage.PromptTokens
		p.outTokens += usage.CompletionTokens
	}
	p.mu.Unlock()
	return nil
}

func (p *ProgressExtension) onLLMCalling(call *core.Call) error {
	var model string
	if call != nil && len(call.Args) > 0 {
		switch req := call.Args[0].(type) {
		case llm.Request:
			model = req.Model
		case *llm.Request:
			if req != nil {
				model = req.Model
			}
		}
	}
	p.mu.Lock()
	if p.skipped {
		p.mu.Unlock()
		return nil
	}
	p.requests++
	if strings.TrimSpace(model) != "" {
		p.modelName = strings.TrimSpace(model)
	}
	p.turnState = "thinking"
	tty := p.ui().TTY()
	pending := p.streamBuf.String()
	p.mu.Unlock()

	if tty {
		p.updateLive(pending)
	}
	return nil
}

func (p *ProgressExtension) onAgentSay(call *core.Call) error {
	var text string
	if call != nil && len(call.Args) > 0 {
		text, _ = call.Args[0].(string)
	}

	p.writeMu.Lock()
	defer p.writeMu.Unlock()

	p.mu.Lock()
	if p.skipped {
		p.mu.Unlock()
		return nil
	}
	tty := p.ui().TTY()
	wasStreamed := p.streamedInRound
	endedNL := p.streamEndedNL
	remaining := p.streamBuf.String()
	p.streamBuf.Reset()
	p.streamedInRound = false
	p.streamEndedNL = false
	p.flushedLinesInRound = 0

	// Falls noch eine offene kompakte Zeile von vorherigen Steps aussteht, zuerst ausgeben.
	var compactLine string
	if tty {
		for _, st := range p.steps[p.compactStartIdx:] {
			if st.verbosity == "compact" {
				compactLine = p.compactLineLocked(p.now(), p.ui().Columns())
				p.compactStartIdx = len(p.steps)
				break
			}
		}
	}
	p.mu.Unlock()

	if tty {
		if compactLine != "" {
			p.writeScrollbackLine(compactLine)
		}
		if wasStreamed {
			if remaining != "" {
				if !strings.HasSuffix(remaining, "\n") {
					remaining += "\n"
				}
				p.writeScrollbackText(remaining, true)
			}
		} else if text != "" {
			p.writeScrollbackText(strings.TrimRight(text, "\n")+"\n", true)
		}
		p.updateLive("")
		return nil
	}

	if text != "" {
		if wasStreamed {
			if !endedNL && !strings.HasSuffix(text, "\n") {
				p.ui().Write("\n", core.WriteOptions{})
			}
		} else {
			p.ui().Write(strings.TrimRight(text, "\n")+"\n", core.WriteOptions{})
		}
	}
	return nil
}

func (p *ProgressExtension) onToolsGroup(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	count, ok := call.Args[0].(int)
	if !ok {
		return nil
	}
	p.mu.Lock()
	if !p.skipped {
		p.pendingGroupSize = count
		p.pendingGroupNext = 0
		p.groupSeq++
	}
	p.mu.Unlock()
	return nil
}

func (p *ProgressExtension) onToolsStart(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	step, ok := call.Args[0].(*tools.Step)
	if !ok || step == nil {
		return nil
	}
	if step.Tool == "terminal" && step.Title == step.Tool && len(call.Args) > 2 {
		if args, ok := call.Args[2].(map[string]any); ok {
			if cmd, ok := args["command"].(string); ok && strings.TrimSpace(cmd) != "" {
				step.Title = strings.Join(strings.Fields(cmd), " ")
			}
		}
	}

	verbosity := p.Verbosity()

	p.mu.Lock()
	if p.skipped {
		p.mu.Unlock()
		return nil
	}
	p.turnState = "working"
	groupIdx := 0
	groupSize := 1
	var groupID uint64
	if p.pendingGroupSize > 0 {
		groupIdx = p.pendingGroupNext
		groupSize = p.pendingGroupSize
		groupID = p.groupSeq
		p.pendingGroupNext++
		if p.pendingGroupNext >= p.pendingGroupSize {
			p.pendingGroupSize = 0
		}
	}
	entry := &progressStepEntry{
		step:      step,
		tool:      step.Tool,
		title:     step.Title,
		startedAt: p.now(),
		groupIdx:  groupIdx,
		groupSize: groupSize,
		groupID:   groupID,
		verbosity: verbosity,
	}
	if p.stepByPtr == nil {
		p.stepByPtr = make(map[*tools.Step]*progressStepEntry)
	}
	p.steps = append(p.steps, entry)
	p.stepByPtr[step] = entry
	tty := p.ui().TTY()
	pending := p.streamBuf.String()
	p.mu.Unlock()

	if tty {
		p.updateLive(pending)
	}
	return nil
}

func (p *ProgressExtension) onToolsFinish(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	step, ok := call.Args[0].(*tools.Step)
	if !ok || step == nil {
		return nil
	}

	now := p.now()
	width := p.ui().Columns()
	if width <= 0 {
		width = 80
	}

	p.writeMu.Lock()
	defer p.writeMu.Unlock()

	p.mu.Lock()
	if p.skipped {
		p.mu.Unlock()
		return nil
	}
	entry := p.stepByPtr[step]
	if entry == nil {
		entry = &progressStepEntry{
			step:      step,
			tool:      step.Tool,
			title:     step.Title,
			startedAt: now,
			groupSize: 1,
			verbosity: p.Verbosity(),
		}
		p.steps = append(p.steps, entry)
		p.stepByPtr[step] = entry
	}
	entry.finished = true
	entry.tool = step.Tool
	entry.title = step.Title
	if step.Duration > 0 {
		entry.duration = step.Duration
	} else {
		entry.duration = now.Sub(entry.startedAt)
	}
	entry.ok = copyBoolPtr(step.OK)
	entry.output = step.Output

	tty := p.ui().TTY()
	verbosity := entry.verbosity
	var snap *tools.Step
	var dur time.Duration
	var groupIdx, groupSize int
	var outText string
	if tty && (verbosity == "default" || verbosity == "preview") {
		snap = entry.stepSnapshot(nil)
		dur = entry.duration
		groupIdx = entry.groupIdx
		groupSize = entry.groupSize
		outText = entry.output
	}
	pending := p.streamBuf.String()
	p.mu.Unlock()

	if tty {
		if snap != nil {
			bracket := p.GroupBracket(groupIdx, groupSize)
			p.writeScrollbackLine(p.Row(snap, false, dur, bracket, width))
			if verbosity == "preview" && outText != "" {
				for _, pl := range formatStepPreviewLines(p.ui(), outText, groupIdx, groupSize, width) {
					p.writeScrollbackLine(pl)
				}
			}
		}
		p.updateLive(pending)
	}
	return nil
}

func (p *ProgressExtension) verbosityCommand() core.Command {
	return core.Command{
		Name:        "verbosity",
		Description: "Setzt oder wählt die Step-Anzeigestufe (minimal, compact, default, preview)",
		Aliases:     []string{"verbose"},
		Options: map[string]string{
			"minimal": "Nur Turn-Statuszeile ohne Steps",
			"compact": "Kompakte Symbolzeile pro Turn",
			"default": "Eine Zeile pro Step",
			"preview": "Step-Zeile plus bis zu 5 Ausgabezeilen",
		},
		Run: p.runVerbosityCommand,
	}
}

func (p *ProgressExtension) runVerbosityCommand(ctx context.Context, args string) (int, error) {
	cfg := p.config()
	if cfg == nil {
		return 1, errors.New("keine Konfiguration verfügbar")
	}
	ui := p.ui()
	fields := commandFieldArgs(ctx, args)

	if len(fields) == 0 {
		cur := p.Verbosity()
		if asking(ctx, p.hooks(), ui) {
			opts := p.verbosityCommand().Options
			choices := make([]Choice, len(validVerbosityLevels))
			for i, lvl := range validVerbosityLevels {
				choices[i] = Choice{
					Value:       lvl,
					Label:       lvl,
					Description: opts[lvl],
					Current:     lvl == cur,
				}
			}
			box := NewBox()
			box.Label = "Verbosity"
			box.Choices = choices
			selected, cancelled, err := runDialog(ctx, p.hooks(), ui, box)
			if err != nil {
				return 1, err
			}
			if cancelled || strings.TrimSpace(selected) == "" {
				return 0, nil
			}
			fields = []string{selected}
		} else {
			ui.Write(fmt.Sprintf("Verbosity: %s (Optionen: %s)\n", cur, strings.Join(validVerbosityLevels, ", ")), core.WriteOptions{})
			return 0, nil
		}
	}

	level := strings.ToLower(strings.TrimSpace(fields[0]))
	if !slices.Contains(validVerbosityLevels, level) {
		return 1, fmt.Errorf("ungültige Verbosity-Stufe %q (erlaubt: %s)", fields[0], strings.Join(validVerbosityLevels, ", "))
	}
	if err := cfg.Save(map[string]any{"verbosity": level}, true); err != nil {
		return 1, err
	}
	ui.Write(fmt.Sprintf("Verbosity: %s\n", level), core.WriteOptions{})
	return 0, nil
}

// RegisterHooks registriert alle Turn-/Step-Hooks der ProgressExtension.
func (p *ProgressExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.Wrap("agent.work", 0, p.wrapWork)
	hooks.After("agent.state", 0, p.onAgentState)
	hooks.After("agent.stream", 0, p.onAgentStream)
	hooks.After("agent.count", 0, p.onAgentCount)
	hooks.After("agent.say", 0, p.onAgentSay)
	hooks.Before("llm.calling", 0, p.onLLMCalling)
	hooks.After("tools.group", 0, p.onToolsGroup)
	hooks.After("tools.start", 0, p.onToolsStart)
	hooks.After("tools.finish", 0, p.onToolsFinish)
}

// RegisterCommands registriert /verbosity (Alias /verbose) in cmds.
func (p *ProgressExtension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(p.verbosityCommand())
}

// Register registriert Hooks und Commands der ProgressExtension.
func (p *ProgressExtension) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	p.RegisterHooks(hooks)
	p.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte progress-Plugin für die PluginRegistry.
func (p *ProgressExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "progress",
		Meta: core.PluginMeta{
			Description: "Animierter Turn-/Step-Fortschritt, Streaming-Markdown-Flush und /verbosity",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.Wrap("agent.work", 0, p.wrapWork)
			reg.After("agent.state", 0, p.onAgentState)
			reg.After("agent.stream", 0, p.onAgentStream)
			reg.After("agent.count", 0, p.onAgentCount)
			reg.After("agent.say", 0, p.onAgentSay)
			reg.Before("llm.calling", 0, p.onLLMCalling)
			reg.After("tools.group", 0, p.onToolsGroup)
			reg.After("tools.start", 0, p.onToolsStart)
			reg.After("tools.finish", 0, p.onToolsFinish)
			reg.RegisterCommand(p.verbosityCommand())
		},
	}
}
