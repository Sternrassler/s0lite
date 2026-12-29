package core

import (
	"context"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"io"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Colors definiert die 15 Catppuccin-Mocha-SGR-Farbcodes.

var colors = map[string]string{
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

// ColorSGR liefert den SGR-Farbcode eines benannten Farbtons (oder "" bei unbekanntem Namen).
func ColorSGR(name string) string {
	return colors[name]
}

// InfoSection beschreibt einen benannten Abschnitt der Diagnoseausgabe (z. B. /info).
type InfoSection struct {
	Title string
	Lines []string
}

func sanitizeMark(mark string) string {
	cleaned := termtext.SanitizeTerminalText(mark)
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
	return unwrapWriterFile(w)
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
		if sgr, ok := colors[color]; ok {
			codes = append(codes, sgr)
		}
	}
	if len(codes) == 0 {
		return text
	}
	return "\x1b[" + strings.Join(codes, ";") + "m" + text + "\x1b[0m"
}

// Wrap bricht text an Wortgrenzen (Leerzeichen) auf höchstens width sichtbare Spalten um.
func (u *UI) Wrap(text string, width int) []string {
	return termtext.WrapText(text, width)
}
