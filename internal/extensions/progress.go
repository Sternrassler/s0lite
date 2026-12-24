package extensions

import (
	"context"
	"errors"
	"fmt"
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
	waitUntil           time.Time
	waitAttempt         int
	waitReason          string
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

func (p *ProgressExtension) clearLLMWaitLocked() {
	p.waitUntil = time.Time{}
	p.waitAttempt = 0
	p.waitReason = ""
}

func formatLLMWaitReason(err error) string {
	if err == nil {
		return "Retry"
	}
	var httpErr *llm.HTTPError
	if errors.As(err, &httpErr) && httpErr != nil && httpErr.StatusCode > 0 {
		return fmt.Sprintf("HTTP %d", httpErr.StatusCode)
	}
	if errors.Is(err, llm.ErrLocalTimeout) {
		return "Timeout"
	}
	if errors.Is(err, llm.ErrUnavailable) {
		return "Unavailable"
	}
	return "Fehler"
}

func (p *ProgressExtension) activeStatusLabelLocked(now time.Time) string {
	switch p.turnState {
	case "thinking":
		return "Thinking..."
	case "writing":
		return "Writing..."
	case "waiting":
		rem := time.Duration(0)
		if !p.waitUntil.IsZero() {
			rem = p.waitUntil.Sub(now)
			if rem < 0 {
				rem = 0
			}
		}
		if p.waitAttempt > 0 && p.waitReason != "" {
			return fmt.Sprintf("Waiting %s (retry #%d: %s)...", formatProgressDuration(rem), p.waitAttempt, p.waitReason)
		}
		if p.waitAttempt > 0 {
			return fmt.Sprintf("Waiting %s (retry #%d)...", formatProgressDuration(rem), p.waitAttempt)
		}
		if rem > 0 {
			return fmt.Sprintf("Waiting %s...", formatProgressDuration(rem))
		}
		return "Waiting..."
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
	label := p.activeStatusLabelLocked(now)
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
