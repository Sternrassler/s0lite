package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"
)

// Colors definiert die 15 Catppuccin-Mocha-SGR-Farbcodes.
var Colors = map[string]string{
	"primary":   "39",
	"highlight": "38;2;180;190;254",
	"muted":     "2",
	"success":   "38;2;166;227;161",
	"error":     "38;2;243;139;168",
	"warning":   "33",
	"red":       "38;2;243;139;168",
	"orange":    "38;2;250;179;135",
	"yellow":    "38;2;249;226;175",
	"green":     "38;2;166;227;161",
	"blue":      "38;2;137;180;250",
	"purple":    "38;2;203;166;247",
	"rule":      "38;2;88;91;112",
	"userbg":    "48;2;52;57;70",
	"bar":       "48;5;243",
}

// stripAPC entfernt sämtliche APC-Sequenzen (\x1b_ ... \x1b\\), einschließlich
// verschachtelter, unvollständiger (nicht terminierter) Sequenzen sowie verwaister
// String-Terminatoren (\x1b\\).
func stripAPC(s string) string {
	if !strings.Contains(s, "\x1b") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	depth := 0
	for i := 0; i < len(s); {
		if s[i] == 0x1b && i+1 < len(s) {
			switch s[i+1] {
			case '_':
				depth++
				i += 2
				continue
			case '\\':
				if depth > 0 {
					depth--
				}
				i += 2
				continue
			}
		}
		if depth == 0 {
			b.WriteByte(s[i])
		}
		i++
	}
	return b.String()
}

type readResult struct {
	line string
	err  error
}

type pendingRead struct {
	reader io.Reader
	ch     chan readResult
}

func sameReader(a, b io.Reader) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	va := reflect.ValueOf(a)
	vb := reflect.ValueOf(b)
	if va.Type() != vb.Type() {
		return false
	}
	if va.Comparable() && vb.Comparable() {
		return a == b
	}
	switch va.Kind() {
	case reflect.Slice:
		return va.IsNil() == vb.IsNil() && va.Len() == vb.Len() && va.Cap() == vb.Cap() && va.Pointer() == vb.Pointer()
	case reflect.Map:
		return va.IsNil() == vb.IsNil() && va.Pointer() == vb.Pointer()
	default:
		return sameNonComparableIface(a, b)
	}
}

func sameNonComparableIface(a, b io.Reader) bool {
	aw := *(*[2]uintptr)(unsafe.Pointer(&a))
	bw := *(*[2]uintptr)(unsafe.Pointer(&b))
	runtime.KeepAlive(a)
	runtime.KeepAlive(b)
	return aw == bw
}

// WriteOptions steuert Farben, Fettschrift und Mark/Cut-Sequenzen bei UI.Write.
type WriteOptions struct {
	Color  string
	Bold   bool
	Marked bool
	Mark   string
}

// UI kapselt Terminal-Ein- und Ausgabe mit injizierbaren Streams für Tests.
type UI struct {
	mu      sync.Mutex
	readMu  sync.Mutex
	pending *pendingRead
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
	IsTTY   func() bool
}

// DefaultUI ist die globale Standard-Terminal-UI über os.Stdin/os.Stdout/os.Stderr.
var DefaultUI = NewUI(os.Stdin, os.Stdout, os.Stderr, nil)

// NewUI erzeugt eine UI-Instanz mit konfigurierbaren Streams und optionaler TTY-Prüfung.
func NewUI(stdin io.Reader, stdout, stderr io.Writer, isTTY func() bool) *UI {
	if stdin == nil {
		stdin = os.Stdin
	}
	if stdout == nil {
		stdout = os.Stdout
	}
	if stderr == nil {
		stderr = os.Stderr
	}
	u := &UI{
		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
		IsTTY:  isTTY,
	}
	if u.IsTTY == nil {
		u.IsTTY = func() bool {
			f, ok := u.Stdout.(*os.File)
			if !ok {
				return false
			}
			info, err := f.Stat()
			if err != nil {
				return false
			}
			return (info.Mode() & os.ModeCharDevice) != 0
		}
	}
	return u
}

func (u *UI) tty() bool {
	if u != nil && u.IsTTY != nil {
		return u.IsTTY()
	}
	return false
}

// Paint formatiert text mit der angegebenen Farbe und optional Fett, jedoch nur bei TTY-Stdout.
func (u *UI) Paint(text, color string, bold bool) string {
	if !u.tty() {
		return text
	}
	var codes []string
	if bold {
		codes = append(codes, "1")
	}
	if color != "" {
		if sgr, ok := Colors[color]; ok {
			codes = append(codes, sgr)
		}
	}
	if len(codes) == 0 {
		return text
	}
	return "\x1b[" + strings.Join(codes, ";") + "m" + text + "\x1b[0m"
}

// Write schreibt text gemäß opts auf Stdout. Mark-/Cut-Sequenzen werden bei Marked == false entfernt.
func (u *UI) Write(text string, opts WriteOptions) {
	out := text
	if opts.Marked {
		if opts.Mark != "" {
			out = "\x1b_" + opts.Mark + "\x1b\\" + out + "\x1b_\x1b\\"
		}
	} else {
		out = stripAPC(out)
	}

	if opts.Color != "" || opts.Bold {
		out = u.Paint(out, opts.Color, opts.Bold)
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	_, _ = io.WriteString(u.Stdout, out)
}

// Fail gibt err als "Error: <msg>\n" auf Stderr aus.
func (u *UI) Fail(err error) {
	if err == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	_, _ = fmt.Fprintf(u.Stderr, "Error: %s\n", err.Error())
}

// Clear leert die Terminal-Anzeige über ANSI-Steuersequenzen (nur im TTY-Modus).
func (u *UI) Clear() {
	if !u.tty() {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	_, _ = io.WriteString(u.Stdout, "\x1b[2J\x1b[H")
}

// Read liest exakt eine Zeile von Stdin ohne Vorauspuffern nachfolgender Zeilen bei Pipes.
func (u *UI) Read(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	type deadlineReader interface {
		io.Reader
		SetReadDeadline(time.Time) error
	}

	u.readMu.Lock()
	stdin := u.Stdin
	hasPending := u.pending != nil && sameReader(u.pending.reader, stdin)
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
		stdin = u.Stdin
		p := u.pending
		if p == nil || !sameReader(p.reader, stdin) {
			ch := make(chan readResult, 1)
			r := stdin
			p = &pendingRead{reader: r, ch: ch}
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
