package core

import (
	"context"
	"io"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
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
	for i := range len(s) {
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
				end := SkipCSIPayload(s, i+2)
				if allowSGRAndCR && isSafeSGRSequence(s[i:end]) {
					b.WriteString(s[i:end])
				}
				i = end
				continue
			case ']':
				// OSC: ESC ] ... (BEL | ST | 8-Bit ST)
				i = SkipStringTerminated(s, i+2, true)
				continue
			case '_':
				// APC inkl. verschachtelter/unvollständiger Sequenzen: ESC _ ... ST
				i = SkipNestedAPC(s, i+2)
				continue
			case 'P', 'X', '^':
				// DCS, SOS, PM: ESC <ch> ... (ST | 8-Bit ST)
				i = SkipStringTerminated(s, i+2, false)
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
				i = SkipCSIPayload(s, i+2)
			case 0x9d:
				i = SkipStringTerminated(s, i+2, true)
			case 0x9f:
				i = SkipNestedAPC(s, i+2)
			case 0x90, 0x98, 0x9e:
				i = SkipStringTerminated(s, i+2, false)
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

func SkipNestedAPC(s string, start int) int {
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

func SkipCSIPayload(s string, start int) int {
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

func SkipStringTerminated(s string, start int, allowBEL bool) int {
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

// SanitizeSingleLine entfernt Terminal-Steuersequenzen und ersetzt Zeilenumbrüche
// sowie Tabs durch Leerzeichen, sodass der Text sicher einzeilig darstellbar bleibt.
func SanitizeSingleLine(s string) string {
	cleaned := SanitizeTerminalText(s)
	cleaned = strings.ReplaceAll(cleaned, "\n", " ")
	cleaned = strings.ReplaceAll(cleaned, "\t", " ")
	return cleaned
}

func sanitizeRawTerminalText(s string) string {
	return stripControlSequencesWithOptions(s, true)
}

func sanitizeMark(mark string) string {
	cleaned := sanitizeTerminalText(mark)
	var b strings.Builder
	b.Grow(len(cleaned))
	for i := range len(cleaned) {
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
		for i := range va.NumField() {
			if !sameReaderValue(va.Field(i), vb.Field(i)) {
				return false
			}
		}
		return true
	case reflect.Array:
		for i := range va.Len() {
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
	AskingFunc      func() bool
	RunDialogFunc   func(ctx context.Context, box *DialogBox) (string, error)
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

// SetAskingFunc setzt den optionalen Asking-Callback threadsicher.
func (u *UI) SetAskingFunc(fn func() bool) {
	if u == nil {
		return
	}
	u.readMu.Lock()
	u.AskingFunc = fn
	u.readMu.Unlock()
}

func (u *UI) askingFunc() func() bool {
	if u == nil {
		return nil
	}
	u.readMu.Lock()
	fn := u.AskingFunc
	u.readMu.Unlock()
	return fn
}

// SetRunDialogFunc setzt den optionalen Dialog-Ausführungs-Callback threadsicher.
func (u *UI) SetRunDialogFunc(fn func(ctx context.Context, box *DialogBox) (string, error)) {
	if u == nil {
		return
	}
	u.readMu.Lock()
	u.RunDialogFunc = fn
	u.readMu.Unlock()
}

// HasRunDialogFunc meldet, ob ein benutzerdefinierter Dialog-Callback gesetzt ist.
func (u *UI) HasRunDialogFunc() bool {
	if u == nil {
		return false
	}
	u.readMu.Lock()
	has := u.RunDialogFunc != nil
	u.readMu.Unlock()
	return has
}

// RunDialog führt box über den gesetzten RunDialogFunc-Callback aus.
func (u *UI) RunDialog(ctx context.Context, box *DialogBox) (string, error) {
	if u == nil || box == nil {
		return "", ErrDialogCancelled
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	u.readMu.Lock()
	fn := u.RunDialogFunc
	u.readMu.Unlock()
	if fn == nil {
		return "", ErrDialogCancelled
	}
	return fn(ctx, box)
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
		end = SkipCSIPayload(s, start+2)
		if end > start+2 && s[end-1] == 'm' {
			seq := s[start:end]
			return end, true, seq == "\x1b[0m" || seq == "\x1b[m"
		}
		return end, false, false
	case ']':
		return SkipStringTerminated(s, start+2, true), false, false
	case '_':
		return SkipNestedAPC(s, start+2), false, false
	case 'P', 'X', '^':
		return SkipStringTerminated(s, start+2, false), false, false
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

var wideRuneTable = &unicode.RangeTable{
	R16: []unicode.Range16{
		{Lo: 0x1100, Hi: 0x115f, Stride: 1},
		{Lo: 0x231a, Hi: 0x231b, Stride: 1},
		{Lo: 0x2329, Hi: 0x232a, Stride: 1},
		{Lo: 0x23e9, Hi: 0x23ec, Stride: 1},
		{Lo: 0x23f0, Hi: 0x23f0, Stride: 1},
		{Lo: 0x23f3, Hi: 0x23f3, Stride: 1},
		{Lo: 0x25fd, Hi: 0x25fe, Stride: 1},
		{Lo: 0x2614, Hi: 0x2615, Stride: 1},
		{Lo: 0x2648, Hi: 0x2653, Stride: 1},
		{Lo: 0x267f, Hi: 0x267f, Stride: 1},
		{Lo: 0x2693, Hi: 0x2693, Stride: 1},
		{Lo: 0x26a1, Hi: 0x26a1, Stride: 1},
		{Lo: 0x26aa, Hi: 0x26ab, Stride: 1},
		{Lo: 0x26bd, Hi: 0x26be, Stride: 1},
		{Lo: 0x26c4, Hi: 0x26c5, Stride: 1},
		{Lo: 0x26ce, Hi: 0x26ce, Stride: 1},
		{Lo: 0x26d4, Hi: 0x26d4, Stride: 1},
		{Lo: 0x26ea, Hi: 0x26ea, Stride: 1},
		{Lo: 0x26f2, Hi: 0x26f3, Stride: 1},
		{Lo: 0x26f5, Hi: 0x26f5, Stride: 1},
		{Lo: 0x26fa, Hi: 0x26fa, Stride: 1},
		{Lo: 0x26fd, Hi: 0x26fd, Stride: 1},
		{Lo: 0x2705, Hi: 0x2705, Stride: 1},
		{Lo: 0x270a, Hi: 0x270b, Stride: 1},
		{Lo: 0x2728, Hi: 0x2728, Stride: 1},
		{Lo: 0x274c, Hi: 0x274c, Stride: 1},
		{Lo: 0x274e, Hi: 0x274e, Stride: 1},
		{Lo: 0x2753, Hi: 0x2755, Stride: 1},
		{Lo: 0x2757, Hi: 0x2757, Stride: 1},
		{Lo: 0x2795, Hi: 0x2797, Stride: 1},
		{Lo: 0x27b0, Hi: 0x27b0, Stride: 1},
		{Lo: 0x27bf, Hi: 0x27bf, Stride: 1},
		{Lo: 0x2b1b, Hi: 0x2b1c, Stride: 1},
		{Lo: 0x2b50, Hi: 0x2b50, Stride: 1},
		{Lo: 0x2b55, Hi: 0x2b55, Stride: 1},
		{Lo: 0x2e80, Hi: 0x303e, Stride: 1},
		{Lo: 0x3040, Hi: 0xa4cf, Stride: 1},
		{Lo: 0xa960, Hi: 0xa97c, Stride: 1},
		{Lo: 0xac00, Hi: 0xd7a3, Stride: 1},
		{Lo: 0xf900, Hi: 0xfaff, Stride: 1},
		{Lo: 0xfe10, Hi: 0xfe19, Stride: 1},
		{Lo: 0xfe30, Hi: 0xfe6f, Stride: 1},
		{Lo: 0xff00, Hi: 0xff60, Stride: 1},
		{Lo: 0xffe0, Hi: 0xffe6, Stride: 1},
	},
	R32: []unicode.Range32{
		{Lo: 0x16fe0, Hi: 0x16fe4, Stride: 1},
		{Lo: 0x17000, Hi: 0x187f7, Stride: 1},
		{Lo: 0x18800, Hi: 0x18cd5, Stride: 1},
		{Lo: 0x18d00, Hi: 0x18d08, Stride: 1},
		{Lo: 0x1aff0, Hi: 0x1aff3, Stride: 1},
		{Lo: 0x1aff5, Hi: 0x1affb, Stride: 1},
		{Lo: 0x1affd, Hi: 0x1affe, Stride: 1},
		{Lo: 0x1b000, Hi: 0x1b122, Stride: 1},
		{Lo: 0x1b132, Hi: 0x1b167, Stride: 1},
		{Lo: 0x1b170, Hi: 0x1b2fb, Stride: 1},
		{Lo: 0x1f004, Hi: 0x1f004, Stride: 1},
		{Lo: 0x1f0cf, Hi: 0x1f0cf, Stride: 1},
		{Lo: 0x1f18e, Hi: 0x1f18e, Stride: 1},
		{Lo: 0x1f191, Hi: 0x1f19a, Stride: 1},
		{Lo: 0x1f200, Hi: 0x1f251, Stride: 1},
		{Lo: 0x1f300, Hi: 0x1f64f, Stride: 1},
		{Lo: 0x1f680, Hi: 0x1f6ff, Stride: 1},
		{Lo: 0x1f7e0, Hi: 0x1f7eb, Stride: 1},
		{Lo: 0x1f900, Hi: 0x1f9ff, Stride: 1},
		{Lo: 0x1fa70, Hi: 0x1faff, Stride: 1},
		{Lo: 0x20000, Hi: 0x2fffd, Stride: 1},
		{Lo: 0x30000, Hi: 0x3fffd, Stride: 1},
	},
}

func isWideRune(r rune) bool {
	return unicode.Is(wideRuneTable, r)
}
