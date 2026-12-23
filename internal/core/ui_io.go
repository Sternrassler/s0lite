package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
	"unsafe"
)

func cutLine(line string, width int) string {
	if width <= 0 || line == "" {
		return line
	}
	visWidth := 0
	for i := 0; i < len(line); {
		if line[i] == 0x1b {
			end, _, _ := skipEscapeSequence(line, i)
			i = end
			continue
		}
		r, size := utf8.DecodeRuneInString(line[i:])
		visWidth += runeDisplayWidth(r)
		i += size
	}
	if visWidth <= width {
		return line
	}
	if width == 1 {
		return "…"
	}

	limit := width - 1
	var b strings.Builder
	b.Grow(len(line))
	taken := 0
	openSGR := false
	for i := 0; i < len(line); {
		if line[i] == 0x1b {
			if taken >= limit {
				break
			}
			end, isSGR, isReset := skipEscapeSequence(line, i)
			b.WriteString(line[i:end])
			if isSGR {
				openSGR = !isReset
			}
			i = end
			continue
		}
		r, size := utf8.DecodeRuneInString(line[i:])
		rw := runeDisplayWidth(r)
		if rw > 0 && taken+rw > limit {
			break
		}
		b.WriteString(line[i : i+size])
		taken += rw
		i += size
	}
	b.WriteString("…")
	if openSGR {
		b.WriteString("\x1b[0m")
	}
	return b.String()
}

type uiWinsize struct {
	Row    uint16
	Col    uint16
	Xpixel uint16
	Ypixel uint16
}

// Size ermittelt die aktuelle Terminal-Größe (Spalten, Zeilen) per TIOCGWINSZ
// mit Fallback auf COLUMNS/LINES und Standardwert 80x24.
func (u *UI) Size() (cols, rows int) {
	if u != nil && u.tty() {
		if f, ok := u.StdoutFile(); ok {
			var ws uiWinsize
			if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&ws))); errno == 0 {
				cols = int(ws.Col)
				rows = int(ws.Row)
			}
		}
	}
	if cols <= 0 {
		if raw, ok := os.LookupEnv("COLUMNS"); ok {
			if parsed, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && parsed > 0 {
				cols = parsed
			}
		}
	}
	if rows <= 0 {
		if raw, ok := os.LookupEnv("LINES"); ok {
			if parsed, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && parsed > 0 {
				rows = parsed
			}
		}
	}
	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}
	return cols, rows
}

// Columns ermittelt die aktuelle Terminal-Breite (TIOCGWINSZ, COLUMNS oder Fallback 80).
func (u *UI) Columns() int {
	cols, _ := u.Size()
	return cols
}

// Rows ermittelt die aktuelle Terminal-Höhe (TIOCGWINSZ, LINES oder Fallback 24).
func (u *UI) Rows() int {
	_, rows := u.Size()
	return rows
}

// Cut kürzt jede Zeile von text unter Erhalt von ANSI-Sequenzen auf höchstens width sichtbare Zeichen
// (bei width <= 0 wird die ermittelte Terminal-Breite genutzt) und schließt offene SGR-Farben ab.
func (u *UI) Cut(text string, width int) string {
	if width <= 0 {
		width = u.Columns()
	}
	if text == "" {
		return ""
	}
	if !strings.Contains(text, "\n") {
		return cutLine(text, width)
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = cutLine(line, width)
	}
	return strings.Join(lines, "\n")
}

// Write schreibt text gemäß opts auf Stdout. Zum Schutz vor Terminal-Escape-Injection
// wird text stets bereinigt:
//   - Bei Raw == false werden sämtliche Terminal-Steuersequenzen (inklusive SGR-Farbcodes
//     und eingebetteter Mark-/Cut-APC-Sequenzen) sowie C0-Steuerzeichen wie \r entfernt.
//   - Bei Raw == true bleiben ausschließlich sichere SGR-Farbcodes (ESC [ <0-9;>* m)
//     sowie \r erhalten; alle übrigen Steuersequenzen (insbesondere Mark-/Cut-APC,
//     verwaiste ST, OSC, nicht-SGR-CSI, DCS/SOS/PM, RIS, C1 und sonstige C0-Zeichen)
//     werden weiterhin strikt entfernt. Raw darf nur für selbst erzeugte, vertrauenswürdige
//     Ausgaben (z. B. vorab komponiertes Paint oder Fortschritt mit \r) verwendet werden,
//     niemals für nicht vertrauenswürdigen Text aus Modell-, Tool- oder Dateiausgaben.
//
// Bei Marked == true und nicht leerem Mark wird zusätzlich opts.Mark bereinigt und die
// (optional gefärbte) Ausgabe in Mark-/Cut-APC-Sequenzen eingerahmt.
func (u *UI) Write(text string, opts WriteOptions) {
	var out string
	if opts.Raw {
		out = sanitizeRawTerminalText(text)
	} else {
		out = sanitizeTerminalText(text)
	}
	if opts.Color != "" || opts.Bold {
		out = u.Paint(out, opts.Color, opts.Bold)
	}

	u.writeMu.Lock()
	defer u.writeMu.Unlock()
	u.mu.Lock()
	marked := u.Marked
	stdout := u.Stdout
	u.mu.Unlock()
	if marked || opts.Marked {
		if cleanMark := sanitizeMark(opts.Mark); cleanMark != "" {
			out = "\x1b_" + cleanMark + "\x1b\\" + out + "\x1b_\x1b\\"
		}
	}
	_, _ = io.WriteString(stdout, out)
}

// Fail gibt err bereinigt als "Error: <msg>\n" auf Stderr aus.
func (u *UI) Fail(err error) {
	if err == nil {
		return
	}
	msg := sanitizeTerminalText(err.Error())
	u.writeMu.Lock()
	defer u.writeMu.Unlock()
	u.mu.Lock()
	stderr := u.Stderr
	u.mu.Unlock()
	_, _ = fmt.Fprintf(stderr, "Error: %s\n", msg)
}

func (u *UI) hooks() *HookRegistry {
	if u != nil && u.Hooks != nil {
		return u.Hooks
	}
	return Hooks
}

// Clear leert die Terminal-Anzeige über ANSI-Steuersequenzen (nur im TTY-Modus und nicht bei TERM=dumb)
// und löst anschließend den Hook "core.ui.clear" aus.
func (u *UI) Clear() {
	if u == nil {
		return
	}
	if u.tty() && !strings.EqualFold(strings.TrimSpace(os.Getenv("TERM")), "dumb") {
		u.writeMu.Lock()
		u.mu.Lock()
		stdout := u.Stdout
		u.mu.Unlock()
		_, _ = io.WriteString(stdout, "\x1b[2J\x1b[H")
		u.writeMu.Unlock()
	}
	if h := u.hooks(); h != nil {
		_, _ = h.Invoke("core.ui.clear", nil, u)
	}
}

// EraseLines setzt im TTY-Modus (außer bei TERM=dumb) den Cursor um upLines Zeilen nach oben
// an den Zeilenanfang und löscht bis zum Bildschirmende. Gibt true zurück, wenn gelöscht wurde.
func (u *UI) EraseLines(upLines int) bool {
	if !u.tty() || strings.EqualFold(strings.TrimSpace(os.Getenv("TERM")), "dumb") {
		return false
	}
	seq := "\r\x1b[J"
	if upLines > 0 {
		seq = fmt.Sprintf("\x1b[%dA\r\x1b[J", upLines)
	}
	u.writeMu.Lock()
	defer u.writeMu.Unlock()
	u.mu.Lock()
	stdout := u.Stdout
	u.mu.Unlock()
	_, _ = io.WriteString(stdout, seq)
	return true
}

func (u *UI) resolveStdinLocked() io.Reader {
	if u.Stdin == nil {
		return nil
	}
	if isTrackedReader(u.Stdin) {
		return u.Stdin
	}
	if u.pending != nil && sameRawReader(unwrapReader(u.pending.reader), u.Stdin) {
		u.Stdin = u.pending.reader
		return u.Stdin
	}
	u.Stdin = wrapTrackedReader(u.Stdin)
	return u.Stdin
}

// Read liest eine Eingabe über eine gesetzte ReadFunc (z. B. interaktive Box)
// oder fällt andernfalls auf den zeilenweisen Plain-Line-Reader (ReadLine) zurück.
func (u *UI) Read(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	u.readMu.Lock()
	rf := u.ReadFunc
	u.readMu.Unlock()
	if rf != nil {
		return rf(ctx)
	}
	return u.ReadLine(ctx)
}

// ReadLine liest exakt eine Zeile von Stdin ohne Vorauspuffern nachfolgender Zeilen bei Pipes.
func (u *UI) ReadLine(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	u.readMu.Lock()
	stdin := u.resolveStdinLocked()
	hasPending := u.pending != nil && u.pending.reader == stdin
	u.readMu.Unlock()

	if !hasPending {
		if dr, ok := stdin.(deadlineReader); ok {
			line, handled, err := readLineWithDeadline(ctx, dr)
			if handled {
				return line, err
			}
		}
	}

	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}

		u.readMu.Lock()
		stdin = u.resolveStdinLocked()
		p := u.pending
		if p == nil || p.reader != stdin {
			ch := make(chan readResult, 1)
			r := unwrapReader(stdin)
			p = &pendingRead{reader: stdin, ch: ch}
			u.pending = p
			go func() {
				line, err := readLineByteByByte(r)
				ch <- readResult{line: line, err: err}
				close(ch)
			}()
		}
		u.readMu.Unlock()

		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case res, ok := <-p.ch:
			u.readMu.Lock()
			if u.pending == p {
				u.pending = nil
			}
			u.readMu.Unlock()
			if ok {
				return res.line, res.err
			}
		}
	}
}

func readLineWithDeadline(ctx context.Context, r interface {
	io.Reader
	SetReadDeadline(time.Time) error
}) (string, bool, error) {
	var buf []byte
	var one [1]byte

	for {
		if err := ctx.Err(); err != nil {
			_ = r.SetReadDeadline(time.Time{})
			return "", true, err
		}
		if err := r.SetReadDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
			if len(buf) == 0 {
				return "", false, nil
			}
			// Falls Deadline erst nach gelesenen Bytes scheitert, Rest ohne Deadline beenden.
			rest, err := readLineByteByByte(r)
			combined := string(buf) + rest
			if errors.Is(err, io.EOF) && len(combined) > 0 {
				return strings.TrimSuffix(combined, "\r"), true, nil
			}
			return combined, true, err
		}

		n, err := r.Read(one[:])
		if n > 0 {
			if one[0] == '\n' {
				_ = r.SetReadDeadline(time.Time{})
				return strings.TrimSuffix(string(buf), "\r"), true, nil
			}
			buf = append(buf, one[0])
		}
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				continue
			}
			_ = r.SetReadDeadline(time.Time{})
			if errors.Is(err, io.EOF) {
				if len(buf) > 0 {
					return strings.TrimSuffix(string(buf), "\r"), true, nil
				}
				return "", true, io.EOF
			}
			return "", true, err
		}
	}
}

func readLineByteByByte(r io.Reader) (string, error) {
	if r == nil {
		return "", io.EOF
	}
	var buf []byte
	var one [1]byte

	for {
		n, err := r.Read(one[:])
		if n > 0 {
			if one[0] == '\n' {
				return strings.TrimSuffix(string(buf), "\r"), nil
			}
			buf = append(buf, one[0])
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if len(buf) > 0 {
					return strings.TrimSuffix(string(buf), "\r"), nil
				}
				return "", io.EOF
			}
			return "", err
		}
	}
}

// NumberConstraint umfasst alle Ganzzahl- und Gleitkommatypen für Number.
type NumberConstraint interface {
	~int | ~int64 | ~uint64 | ~float64
}

var numberUnits = []string{"", "K", "M", "B", "T", "Q"}

var intDivisors = []uint64{
	1,
	1_000,
	1_000_000,
	1_000_000_000,
	1_000_000_000_000,
	1_000_000_000_000_000,
}

// Number formatiert große Zähler kompakt (exakt bis 999, ab 1000 K/M/B/T/Q,
// half-up, 1 Nachkommastelle unter 10, sonst ganzzahlig, Promotion bei 999.5).
func Number[T NumberConstraint](count T) string {
	switch v := any(count).(type) {
	case int:
		if v < 0 {
			return formatIntNumber(uint64(-int64(v)), true)
		}
		return formatIntNumber(uint64(v), false)
	case int64:
		if v < 0 {
			return formatIntNumber(uint64(-v), true)
		}
		return formatIntNumber(uint64(v), false)
	case uint64:
		return formatIntNumber(v, false)
	case float64:
		return formatFloatNumber(v)
	default:
		return formatFloatNumber(float64(count))
	}
}

func divRoundHalfUp(n, d uint64) uint64 {
	q := n / d
	if n%d >= d-d/2 {
		q++
	}
	return q
}

func formatIntNumber(n uint64, neg bool) string {
	sign := ""
	if neg && n > 0 {
		sign = "-"
	}
	if n < 1000 {
		return sign + strconv.FormatUint(n, 10)
	}

	idx := 1
	for idx < len(intDivisors)-1 && n >= intDivisors[idx+1] {
		idx++
	}
	div := intDivisors[idx]

	if n < 10*div {
		div10 := div / 10
		tenths := divRoundHalfUp(n, div10)
		if tenths >= 100 {
			return sign + strconv.FormatUint(tenths/10, 10) + numberUnits[idx]
		}
		return fmt.Sprintf("%s%d.%d%s", sign, tenths/10, tenths%10, numberUnits[idx])
	}

	whole := divRoundHalfUp(n, div)
	if whole >= 1000 && idx < len(numberUnits)-1 {
		return sign + "1.0" + numberUnits[idx+1]
	}
	return sign + strconv.FormatUint(whole, 10) + numberUnits[idx]
}

func formatFloatNumber(v float64) string {
	if math.IsNaN(v) {
		return "NaN"
	}
	if math.IsInf(v, 1) {
		return "Inf"
	}
	if math.IsInf(v, -1) {
		return "-Inf"
	}

	neg := v < 0
	if neg {
		v = -v
	}
	sign := ""
	if neg && v > 0 {
		sign = "-"
	}

	if v <= 1e18 && v == math.Trunc(v) {
		return formatIntNumber(uint64(v), neg)
	}

	if v < 1000 {
		r := math.Round(v)
		if r == 0 {
			return "0"
		}
		if r < 1000 {
			return sign + strconv.FormatInt(int64(r), 10)
		}
		return sign + "1.0K"
	}

	idx := 0
	val := v
	for val >= 1000 && idx < len(numberUnits)-1 {
		val /= 1000
		idx++
	}

	if val < 10 {
		tenths := math.Round(val * 10)
		if tenths >= 100 {
			return fmt.Sprintf("%s%d%s", sign, int64(tenths/10), numberUnits[idx])
		}
		return fmt.Sprintf("%s%.1f%s", sign, tenths/10, numberUnits[idx])
	}

	whole := math.Round(val)
	if whole >= 1000 && idx < len(numberUnits)-1 {
		return sign + "1.0" + numberUnits[idx+1]
	}
	return sign + strconv.FormatInt(int64(whole), 10) + numberUnits[idx]
}

// Paint formatiert text über DefaultUI.
func Paint(text, color string, bold bool) string {
	return DefaultUI.Paint(text, color, bold)
}

// Cut kürzt text über DefaultUI auf width sichtbare Zeichen.
func Cut(text string, width int) string {
	return DefaultUI.Cut(text, width)
}

// Write schreibt text über DefaultUI.
func Write(text string, opts WriteOptions) {
	DefaultUI.Write(text, opts)
}

// Fail gibt err über DefaultUI auf Stderr aus.
func Fail(err error) {
	DefaultUI.Fail(err)
}

// Clear leert das Terminal über DefaultUI.
func Clear() {
	DefaultUI.Clear()
}

// Read liest eine Zeile über DefaultUI.
func Read(ctx context.Context) (string, error) {
	return DefaultUI.Read(ctx)
}

func stdoutFileLocked(w io.Writer) (*os.File, bool) {
	for w != nil {
		if f, ok := w.(*os.File); ok {
			return f, true
		}
		uw, ok := w.(interface{ Unwrap() io.Writer })
		if !ok {
			break
		}
		w = uw.Unwrap()
	}
	return nil, false
}

// RefreshBottomBar sammelt Zeilen über den Hook "ui.bottom_lines", reserviert die
// untersten Terminalzeilen via DECSTBM-Scroll-Region und zeichnet sie fixiert.
func (u *UI) RefreshBottomBar(extraArgs ...any) bool {
	if u == nil || !u.TTY() {
		return false
	}
	var hookLines []string
	args := make([]any, 0, len(extraArgs)+1)
	args = append(args, extraArgs...)
	args = append(args, &hookLines)
	res, err := u.hooks().Invoke("ui.bottom_lines", func(c *Call) (any, error) {
		return hookLines, nil
	}, args...)
	if err != nil {
		return false
	}
	lines, _ := res.([]string)
	if len(hookLines) > len(lines) {
		lines = hookLines
	}
	cols, rows := u.Size()
	if rows < 6 || cols < 10 {
		return false
	}
	n := len(lines)
	if n > 4 {
		n = 4
	}
	if n > rows-4 {
		n = rows - 4
	}

	u.writeMu.Lock()
	defer u.writeMu.Unlock()
	u.mu.Lock()
	defer u.mu.Unlock()
	w := u.Stdout
	if f, ok := stdoutFileLocked(w); ok {
		w = f
	}
	if w == nil {
		return false
	}
	if n <= 0 {
		u.resetBottomBarLocked(w, rows)
		return false
	}

	cutLines := make([]string, n)
	for i := 0; i < n; i++ {
		cutLines[i] = u.Cut(lines[i], cols)
	}
	regionChanged := u.bottomBarRows != n || u.bottomBarCols != cols || u.bottomBarTermR != rows
	linesChanged := regionChanged || len(u.bottomBarLines) != n
	if !linesChanged {
		for i := 0; i < n; i++ {
			if u.bottomBarLines[i] != cutLines[i] {
				linesChanged = true
				break
			}
		}
	}
	if !regionChanged && !linesChanged {
		return false
	}

	scrollEnd := rows - n
	var sb strings.Builder
	delta := 0
	if regionChanged && n > u.bottomBarRows {
		delta = n - u.bottomBarRows
		fmt.Fprintf(&sb, "\x1b[%dS", delta)
	}
	sb.WriteString("\x1b7")
	if regionChanged {
		fmt.Fprintf(&sb, "\x1b[1;%dr", scrollEnd)
		if u.bottomBarTermR == rows && u.bottomBarRows > n {
			for r := rows - u.bottomBarRows + 1; r <= scrollEnd; r++ {
				fmt.Fprintf(&sb, "\x1b[%d;1H\x1b[2K", r)
			}
		}
	}
	for i := 0; i < n; i++ {
		if regionChanged || i >= len(u.bottomBarLines) || u.bottomBarLines[i] != cutLines[i] {
			fmt.Fprintf(&sb, "\x1b[%d;1H\x1b[2K", scrollEnd+1+i)
			sb.WriteString(cutLines[i])
		}
	}
	sb.WriteString("\x1b8")
	if delta > 0 {
		fmt.Fprintf(&sb, "\x1b[%dA", delta)
	}
	_, _ = io.WriteString(w, sb.String())
	u.bottomBarRows = n
	u.bottomBarCols = cols
	u.bottomBarTermR = rows
	u.bottomBarLines = cutLines
	return regionChanged
}

// RedrawBottomBar zeichnet die zuletzt berechneten Bottom-Bar-Zeilen ohne erneute
// Hook-Abfrage oder Regionsänderung neu (z. B. nach Screen.Draw/Clear).
func (u *UI) RedrawBottomBar() {
	if u == nil || !u.TTY() {
		return
	}
	_, rows := u.Size()
	if rows < 6 {
		return
	}
	u.writeMu.Lock()
	defer u.writeMu.Unlock()
	u.mu.Lock()
	defer u.mu.Unlock()
	w := u.Stdout
	if f, ok := stdoutFileLocked(w); ok {
		w = f
	}
	if w == nil || u.bottomBarRows <= 0 || len(u.bottomBarLines) == 0 {
		return
	}
	n := u.bottomBarRows
	if n > len(u.bottomBarLines) {
		n = len(u.bottomBarLines)
	}
	scrollEnd := rows - n
	var sb strings.Builder
	sb.WriteString("\x1b7")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&sb, "\x1b[%d;1H\x1b[2K", scrollEnd+1+i)
		sb.WriteString(u.bottomBarLines[i])
	}
	sb.WriteString("\x1b8")
	_, _ = io.WriteString(w, sb.String())
}

// InvalidateBottomBar erzwingt ein Neuzeichnen der Bottom-Bar beim nächsten RefreshBottomBar.
func (u *UI) InvalidateBottomBar() {
	if u == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.bottomBarLines = nil
}

func (u *UI) resetBottomBarLocked(w io.Writer, curRows int) {
	if u.bottomBarRows <= 0 {
		return
	}
	if w != nil {
		termRows := u.bottomBarTermR
		if curRows > 0 && (termRows <= 0 || termRows > curRows) {
			termRows = curRows
		}
		var sb strings.Builder
		sb.WriteString("\x1b7\x1b[r")
		if termRows > 0 {
			start := termRows - u.bottomBarRows + 1
			if start < 1 {
				start = 1
			}
			for r := start; r <= termRows; r++ {
				fmt.Fprintf(&sb, "\x1b[%d;1H\x1b[2K", r)
			}
		}
		sb.WriteString("\x1b8")
		_, _ = io.WriteString(w, sb.String())
	}
	u.bottomBarRows = 0
	u.bottomBarCols = 0
	u.bottomBarTermR = 0
	u.bottomBarLines = nil
}

// ResetBottomBar setzt eine gesetzte DECSTBM-Scroll-Region zurück und löscht
// die zuletzt reservierten Bottom-Bar-Zeilen.
func (u *UI) ResetBottomBar() {
	if u == nil || !u.TTY() {
		return
	}
	_, curRows := u.Size()
	u.writeMu.Lock()
	defer u.writeMu.Unlock()
	u.mu.Lock()
	defer u.mu.Unlock()
	rawOut := u.Stdout
	if f, ok := stdoutFileLocked(rawOut); ok {
		rawOut = f
	}
	u.resetBottomBarLocked(rawOut, curRows)
}
