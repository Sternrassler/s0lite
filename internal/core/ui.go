package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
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

// stripControlSequences entfernt Terminal-Steuersequenzen (CSI, OSC, DCS, PM, SOS,
// verschachtelte/unvollständige APC, 2-Byte-/nF-ESC-Sequenzen, 8-Bit-C1-Steuerzeichen
// in UTF-8 sowie C0-Steuerzeichen außer \n und \t und DEL), um Escape-Injection und
// Layout-Verfälschungen in der Terminal-Ausgabe zu verhindern.
func needsControlSequenceStrip(s string, allowCR bool) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if (b < 0x20 && b != '\n' && b != '\t' && (!allowCR || b != '\r')) || b == 0x7f || b == 0xc2 {
			return true
		}
	}
	return false
}

func isSafeSGRSequence(seq string) bool {
	if len(seq) < 3 || seq[0] != 0x1b || seq[1] != '[' || seq[len(seq)-1] != 'm' {
		return false
	}
	for i := 2; i < len(seq)-1; i++ {
		ch := seq[i]
		if (ch < '0' || ch > '9') && ch != ';' {
			return false
		}
	}
	return true
}

func stripControlSequences(s string) string {
	return stripControlSequencesWithOptions(s, false)
}

func stripControlSequencesWithOptions(s string, allowSGRAndCR bool) string {
	if !needsControlSequenceStrip(s, allowSGRAndCR) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			if i+1 >= len(s) {
				break
			}
			next := s[i+1]
			switch next {
			case '[':
				// CSI: ESC [ <params 0x30-0x3f>* <intermediates 0x20-0x2f>* <final 0x40-0x7e>
				end := skipCSIPayload(s, i+2)
				if allowSGRAndCR && isSafeSGRSequence(s[i:end]) {
					b.WriteString(s[i:end])
				}
				i = end
				continue
			case ']':
				// OSC: ESC ] ... (BEL | ST | 8-Bit ST)
				i = skipStringTerminated(s, i+2, true)
				continue
			case '_':
				// APC inkl. verschachtelter/unvollständiger Sequenzen: ESC _ ... ST
				i = skipNestedAPC(s, i+2)
				continue
			case 'P', 'X', '^':
				// DCS, SOS, PM: ESC <ch> ... (ST | 8-Bit ST)
				i = skipStringTerminated(s, i+2, false)
				continue
			default:
				// nF- oder 2-Byte-ESC-Sequenz (inkl. verwaistem ST ESC \): ESC (0x20-0x2f)* (0x30-0x7e)
				j := i + 1
				for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
					j++
				}
				if j < len(s) && s[j] >= 0x30 && s[j] <= 0x7e {
					i = j + 1
				} else {
					i += 2
				}
				continue
			}
		}
		// 8-Bit C1-Steuerzeichen in UTF-8: U+0080..U+009F -> 0xC2 0x80..0x9F
		if s[i] == 0xc2 && i+1 < len(s) && s[i+1] >= 0x80 && s[i+1] <= 0x9f {
			switch s[i+1] {
			case 0x9b:
				i = skipCSIPayload(s, i+2)
			case 0x9d:
				i = skipStringTerminated(s, i+2, true)
			case 0x9f:
				i = skipNestedAPC(s, i+2)
			case 0x90, 0x98, 0x9e:
				i = skipStringTerminated(s, i+2, false)
			default:
				i += 2
			}
			continue
		}
		if (s[i] < 0x20 && s[i] != '\n' && s[i] != '\t' && (!allowSGRAndCR || s[i] != '\r')) || s[i] == 0x7f {
			i++
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func skipNestedAPC(s string, start int) int {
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

func skipCSIPayload(s string, start int) int {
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

func skipStringTerminated(s string, start int, allowBEL bool) int {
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

func sanitizeTerminalText(s string) string {
	return stripControlSequences(s)
}

// SanitizeTerminalText entfernt Terminal-Steuersequenzen (CSI, OSC, DCS, PM, SOS,
// APC, ESC-Sequenzen, C1- sowie unsichere C0-Steuerzeichen außer \n und \t).
func SanitizeTerminalText(s string) string {
	return sanitizeTerminalText(s)
}

func sanitizeRawTerminalText(s string) string {
	return stripControlSequencesWithOptions(s, true)
}

func sanitizeMark(mark string) string {
	cleaned := sanitizeTerminalText(mark)
	var b strings.Builder
	b.Grow(len(cleaned))
	for i := 0; i < len(cleaned); i++ {
		ch := cleaned[i]
		if ch < 0x20 || ch == 0x7f {
			continue
		}
		b.WriteByte(ch)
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

type deadlineReader interface {
	io.Reader
	SetReadDeadline(time.Time) error
}

var nextTrackedReaderID atomic.Uint64

type trackedReader struct {
	id uint64
	r  io.Reader
}

func (t *trackedReader) Read(p []byte) (int, error) {
	return t.r.Read(p)
}

type trackedDeadlineReader struct {
	trackedReader
	dr deadlineReader
}

func (t *trackedDeadlineReader) SetReadDeadline(dl time.Time) error {
	return t.dr.SetReadDeadline(dl)
}

func wrapTrackedReader(r io.Reader) io.Reader {
	if r == nil || isTrackedReader(r) {
		return r
	}
	id := nextTrackedReaderID.Add(1)
	if dr, ok := r.(deadlineReader); ok {
		return &trackedDeadlineReader{
			trackedReader: trackedReader{id: id, r: r},
			dr:            dr,
		}
	}
	return &trackedReader{id: id, r: r}
}

func isTrackedReader(r io.Reader) bool {
	switch r.(type) {
	case *trackedReader, *trackedDeadlineReader:
		return true
	default:
		return false
	}
}

func unwrapReader(r io.Reader) io.Reader {
	switch v := r.(type) {
	case *trackedReader:
		return v.r
	case *trackedDeadlineReader:
		return v.r
	default:
		return r
	}
}

func sameRawReader(a, b io.Reader) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return sameReaderValue(reflect.ValueOf(a), reflect.ValueOf(b))
}

func sameReaderValue(va, vb reflect.Value) bool {
	if !va.IsValid() || !vb.IsValid() {
		return va.IsValid() == vb.IsValid()
	}
	if va.Type() != vb.Type() {
		return false
	}
	if va.Comparable() && vb.Comparable() {
		return va.Equal(vb)
	}
	switch va.Kind() {
	case reflect.Slice:
		return va.IsNil() == vb.IsNil() && va.Len() == vb.Len() && va.Cap() == vb.Cap() && va.Pointer() == vb.Pointer()
	case reflect.Map:
		return va.IsNil() == vb.IsNil() && va.Pointer() == vb.Pointer()
	case reflect.Interface:
		if va.IsNil() || vb.IsNil() {
			return va.IsNil() == vb.IsNil()
		}
		return sameReaderValue(va.Elem(), vb.Elem())
	case reflect.Struct:
		for i := 0; i < va.NumField(); i++ {
			if !sameReaderValue(va.Field(i), vb.Field(i)) {
				return false
			}
		}
		return true
	case reflect.Array:
		for i := 0; i < va.Len(); i++ {
			if !sameReaderValue(va.Index(i), vb.Index(i)) {
				return false
			}
		}
		return true
	case reflect.Func:
		return va.IsNil() && vb.IsNil()
	default:
		return false
	}
}

// WriteOptions steuert Farben, Fettschrift, Mark/Cut-Sequenzen und die optionale
// SGR-/\r-Durchlassoption bei UI.Write.
//
// Sicherheitshinweis zu Raw: Raw == true lässt ausschließlich sichere SGR-Farbcodes
// (ESC [ <0-9;>* m) sowie \r passieren und entfernt weiterhin sämtliche übrigen
// Steuersequenzen (APC/Mark/Cut inkl. ST, OSC, nicht-SGR-CSI, DCS/SOS/PM, RIS,
// 8-Bit-C1 und sonstige C0-Zeichen). Raw darf dennoch nur für vertrauenswürdige,
// selbst erzeugte Ausgaben (z. B. vorab komponiertes Paint oder Fortschritt mit \r)
// genutzt werden — niemals für LLM-, Tool- oder Dateiinhalte.
type WriteOptions struct {
	Color  string
	Bold   bool
	Marked bool
	Mark   string
	Raw    bool
}

// UI kapselt Terminal-Ein- und Ausgabe mit injizierbaren Streams für Tests.
type UI struct {
	mu              sync.Mutex
	writeMu         sync.Mutex
	readMu          sync.Mutex
	pending         *pendingRead
	Stdin           io.Reader
	Stdout          io.Writer
	Stderr          io.Writer
	IsTTY           func() bool
	IsStdinTTY      func() bool
	Marked          bool
	ReadFunc        func(ctx context.Context) (string, error)
	InputActiveFunc func() bool
	Hooks           *HookRegistry
	bottomBarRows   int
	bottomBarCols   int
	bottomBarTermR  int
	bottomBarLines  []string
}

// DefaultUI ist die globale Standard-Terminal-UI über os.Stdin/os.Stdout/os.Stderr.
var DefaultUI = NewUI(os.Stdin, os.Stdout, os.Stderr, nil)

// NewUI erzeugt eine UI-Instanz mit konfigurierbaren Streams und optionaler TTY-Prüfung.
func NewUI(stdin io.Reader, stdout, stderr io.Writer, isTTY func() bool) *UI {
	if stdin == nil {
		stdin = os.Stdin
	}
	stdin = wrapTrackedReader(stdin)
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
			f, ok := u.StdoutFile()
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

// StdoutFile liefert das zugrundeliegende *os.File von Stdout, sofern vorhanden.
func (u *UI) StdoutFile() (*os.File, bool) {
	if u == nil {
		return nil, false
	}
	u.mu.Lock()
	w := u.Stdout
	u.mu.Unlock()
	for w != nil {
		if f, ok := w.(*os.File); ok {
			return f, true
		}
		unwrapper, ok := w.(interface{ Unwrap() io.Writer })
		if !ok {
			return nil, false
		}
		next := unwrapper.Unwrap()
		if next == w {
			return nil, false
		}
		w = next
	}
	return nil, false
}

// Writers liefert die aktuellen Ausgabe-Streams (Stdout, Stderr) threadsicher.
func (u *UI) Writers() (stdout, stderr io.Writer) {
	if u == nil {
		return nil, nil
	}
	u.mu.Lock()
	stdout, stderr = u.Stdout, u.Stderr
	u.mu.Unlock()
	return stdout, stderr
}

// SwapWriters ersetzt Stdout und/oder Stderr (sofern nicht nil) unter dem UI-Mutex
// und gibt die vorherigen Writer zurück.
func (u *UI) SwapWriters(stdout, stderr io.Writer) (prevStdout, prevStderr io.Writer) {
	if u == nil {
		return nil, nil
	}
	u.mu.Lock()
	prevStdout, prevStderr = u.Stdout, u.Stderr
	if stdout != nil {
		u.Stdout = stdout
	}
	if stderr != nil {
		u.Stderr = stderr
	}
	u.mu.Unlock()
	return prevStdout, prevStderr
}

// WrapWriters führt wrap atomar unter dem UI-Mutex mit den aktuellen Writers aus
// und übernimmt die zurückgegebenen (nicht-nil) Writer als neues Stdout/Stderr.
func (u *UI) WrapWriters(wrap func(stdout, stderr io.Writer) (newStdout, newStderr io.Writer)) {
	if u == nil || wrap == nil {
		return
	}
	u.mu.Lock()
	newOut, newErr := wrap(u.Stdout, u.Stderr)
	if newOut != nil {
		u.Stdout = newOut
	}
	if newErr != nil {
		u.Stderr = newErr
	}
	u.mu.Unlock()
}

// SetMarked setzt das Marked-Flag threadsicher unter dem UI-Mutex.
func (u *UI) SetMarked(marked bool) {
	if u == nil {
		return
	}
	u.mu.Lock()
	u.Marked = marked
	u.mu.Unlock()
}

// StdinFile liefert das zugrundeliegende *os.File von Stdin, sofern vorhanden.
func (u *UI) StdinFile() (*os.File, bool) {
	if u == nil {
		return nil, false
	}
	u.readMu.Lock()
	r := u.Stdin
	u.readMu.Unlock()
	for r != nil {
		unwrapped := unwrapReader(r)
		if f, ok := unwrapped.(*os.File); ok {
			return f, true
		}
		if unwrapped != r {
			r = unwrapped
			continue
		}
		unwrapper, ok := r.(interface{ Unwrap() io.Reader })
		if !ok {
			return nil, false
		}
		next := unwrapper.Unwrap()
		if next == r {
			return nil, false
		}
		r = next
	}
	return nil, false
}

// StdinIsTTY prüft, ob Stdin an ein interaktives Terminal gebunden ist.
func (u *UI) StdinIsTTY() bool {
	if u == nil {
		return false
	}
	if u.IsStdinTTY != nil {
		return u.IsStdinTTY()
	}
	f, ok := u.StdinFile()
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}

// SetReadFunc setzt eine benutzerdefinierte Eingabe-Funktion (z. B. durch input.go) threadsicher.
func (u *UI) SetReadFunc(fn func(ctx context.Context) (string, error)) {
	if u == nil {
		return
	}
	u.readMu.Lock()
	u.ReadFunc = fn
	u.readMu.Unlock()
}

// HasReadFunc meldet, ob UI.Read durch eine benutzerdefinierte ReadFunc übernommen wurde.
func (u *UI) HasReadFunc() bool {
	if u == nil {
		return false
	}
	u.readMu.Lock()
	has := u.ReadFunc != nil
	u.readMu.Unlock()
	return has
}

// SetInputActiveFunc setzt eine benutzerdefinierte Prüfung für InputActive threadsicher.
func (u *UI) SetInputActiveFunc(fn func() bool) {
	if u == nil {
		return
	}
	u.readMu.Lock()
	u.InputActiveFunc = fn
	u.readMu.Unlock()
}

// InputActive meldet, ob eine interaktive Input-UI (z. B. Marked oder ReadFunc) aktiv ist.
func (u *UI) InputActive() bool {
	if u == nil {
		return false
	}
	u.readMu.Lock()
	fn := u.InputActiveFunc
	u.readMu.Unlock()
	if fn != nil {
		return fn()
	}
	u.mu.Lock()
	marked := u.Marked
	u.mu.Unlock()
	return marked || u.HasReadFunc()
}

// SetStdin ersetzt den Eingabe-Stream threadsicher und verpackt ihn mit stabiler Pointer-Identität.
func (u *UI) SetStdin(r io.Reader) {
	if r == nil {
		r = os.Stdin
	}
	u.readMu.Lock()
	u.Stdin = wrapTrackedReader(r)
	u.readMu.Unlock()
}

func (u *UI) tty() bool {
	if u != nil && u.IsTTY != nil {
		return u.IsTTY()
	}
	return false
}

// TTY meldet, ob Stdout an ein interaktives Terminal gebunden ist.
func (u *UI) TTY() bool {
	return u.tty()
}

func (u *UI) colorEnabled() bool {
	if !u.tty() {
		return false
	}
	if noColor, ok := os.LookupEnv("NO_COLOR"); ok && noColor != "" {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("TERM")), "dumb") {
		return false
	}
	return true
}

// Paint formatiert text mit der angegebenen Farbe und optional Fett, jedoch nur bei
// aktivem TTY-Stdout und ohne NO_COLOR bzw. TERM=dumb.
func (u *UI) Paint(text, color string, bold bool) string {
	if !u.colorEnabled() {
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

func skipEscapeSequence(s string, start int) (end int, isSGR bool, isResetSGR bool) {
	if start+1 >= len(s) {
		return len(s), false, false
	}
	switch s[start+1] {
	case '[':
		end = skipCSIPayload(s, start+2)
		if end > start+2 && s[end-1] == 'm' {
			seq := s[start:end]
			return end, true, seq == "\x1b[0m" || seq == "\x1b[m"
		}
		return end, false, false
	case ']':
		return skipStringTerminated(s, start+2, true), false, false
	case '_':
		return skipNestedAPC(s, start+2), false, false
	case 'P', 'X', '^':
		return skipStringTerminated(s, start+2, false), false, false
	default:
		j := start + 1
		for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
			j++
		}
		if j < len(s) && s[j] >= 0x30 && s[j] <= 0x7e {
			return j + 1, false, false
		}
		return start + 2, false, false
	}
}

// RuneDisplayWidth liefert die Terminal-Spaltenbreite eines Runes (0, 1 oder 2).
func RuneDisplayWidth(r rune) int {
	return runeDisplayWidth(r)
}

func runeDisplayWidth(r rune) int {
	if r < 0x20 || (r >= 0x7f && r < 0xa0) {
		return 0
	}
	if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
		return 0
	}
	if (r >= 0x1160 && r <= 0x11ff) || (r >= 0xd7b0 && r <= 0xd7ff) {
		return 0
	}
	if isWideRune(r) {
		return 2
	}
	return 1
}

func isWideRune(r rune) bool {
	return (r >= 0x1100 && r <= 0x115f) ||
		r == 0x2329 || r == 0x232a ||
		(r >= 0x231a && r <= 0x231b) ||
		(r >= 0x23e9 && r <= 0x23ec) ||
		r == 0x23f0 || r == 0x23f3 ||
		(r >= 0x25fd && r <= 0x25fe) ||
		(r >= 0x2614 && r <= 0x2615) ||
		(r >= 0x2648 && r <= 0x2653) ||
		r == 0x267f || r == 0x2693 || r == 0x26a1 ||
		(r >= 0x26aa && r <= 0x26ab) ||
		(r >= 0x26bd && r <= 0x26be) ||
		(r >= 0x26c4 && r <= 0x26c5) ||
		r == 0x26ce || r == 0x26d4 || r == 0x26ea ||
		(r >= 0x26f2 && r <= 0x26f3) ||
		r == 0x26f5 || r == 0x26fa || r == 0x26fd ||
		r == 0x2705 || (r >= 0x270a && r <= 0x270b) ||
		r == 0x2728 || r == 0x274c || r == 0x274e ||
		(r >= 0x2753 && r <= 0x2755) || r == 0x2757 ||
		(r >= 0x2795 && r <= 0x2797) || r == 0x27b0 || r == 0x27bf ||
		(r >= 0x2b1b && r <= 0x2b1c) || r == 0x2b50 || r == 0x2b55 ||
		(r >= 0x2e80 && r <= 0xa4cf && r != 0x303f) ||
		(r >= 0xa960 && r <= 0xa97c) ||
		(r >= 0xac00 && r <= 0xd7a3) ||
		(r >= 0xf900 && r <= 0xfaff) ||
		(r >= 0xfe10 && r <= 0xfe19) ||
		(r >= 0xfe30 && r <= 0xfe6f) ||
		(r >= 0xff00 && r <= 0xff60) ||
		(r >= 0xffe0 && r <= 0xffe6) ||
		(r >= 0x16fe0 && r <= 0x16fe4) ||
		(r >= 0x17000 && r <= 0x187f7) ||
		(r >= 0x18800 && r <= 0x18cd5) ||
		(r >= 0x18d00 && r <= 0x18d08) ||
		(r >= 0x1aff0 && r <= 0x1aff3) ||
		(r >= 0x1aff5 && r <= 0x1affb) ||
		(r >= 0x1affd && r <= 0x1affe) ||
		(r >= 0x1b000 && r <= 0x1b122) ||
		(r >= 0x1b132 && r <= 0x1b167) ||
		(r >= 0x1b170 && r <= 0x1b2fb) ||
		r == 0x1f004 || r == 0x1f0cf || r == 0x1f18e ||
		(r >= 0x1f191 && r <= 0x1f19a) ||
		(r >= 0x1f200 && r <= 0x1f251) ||
		(r >= 0x1f300 && r <= 0x1f64f) ||
		(r >= 0x1f680 && r <= 0x1f6ff) ||
		(r >= 0x1f7e0 && r <= 0x1f7eb) ||
		(r >= 0x1f900 && r <= 0x1f9ff) ||
		(r >= 0x1fa70 && r <= 0x1faff) ||
		(r >= 0x20000 && r <= 0x2fffd) ||
		(r >= 0x30000 && r <= 0x3fffd)
}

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
		if u.bottomBarRows > 0 {
			_, _ = io.WriteString(w, "\x1b7\x1b[r\x1b8")
			u.bottomBarRows = 0
			u.bottomBarCols = 0
			u.bottomBarTermR = 0
			u.bottomBarLines = nil
		}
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

// ResetBottomBar setzt eine gesetzte DECSTBM-Scroll-Region zurück.
func (u *UI) ResetBottomBar() {
	if u == nil || !u.TTY() {
		return
	}
	u.writeMu.Lock()
	defer u.writeMu.Unlock()
	u.mu.Lock()
	defer u.mu.Unlock()
	rawOut := u.Stdout
	if f, ok := stdoutFileLocked(rawOut); ok {
		rawOut = f
	}
	if u.bottomBarRows > 0 && rawOut != nil {
		_, _ = io.WriteString(rawOut, "\x1b7\x1b[r\x1b8")
		u.bottomBarRows = 0
		u.bottomBarCols = 0
		u.bottomBarTermR = 0
		u.bottomBarLines = nil
	}
}
