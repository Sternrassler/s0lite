package core

import (
	"encoding/json"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

func cloneTrueKeys(m map[string]bool) map[string]bool {
	cp := make(map[string]bool, len(m))
	for k, v := range m {
		if v {
			cp[k] = true
		}
	}
	return cp
}

// unwrapWriterFile entpackt verschachtelte io.Writer-Wrapper bis zu einer zugrundeliegenden *os.File.
func unwrapWriterFile(w io.Writer) (*os.File, bool) {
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

// IsolateProtocolStdout trennt einen strukturierten Protokoll-Stream (ACP/Pipe) von normalen
// UI-Stdout-Ausgaben, indem bei realem Stdout-File der FD dupliziert und Stdout auf Stderr umgeleitet wird.
func IsolateProtocolStdout(u *UI) (protoOut io.Writer, restoreFD func()) {
	origOut, origErr := u.Writers()
	if origOut == nil {
		origOut = os.Stdout
	}
	if origErr == nil {
		origErr = os.Stderr
	}
	protoOut = origOut
	restoreFD = func() {}

	if outFile, ok := u.StdoutFile(); ok && outFile == os.Stdout {
		errFD := int(os.Stderr.Fd())
		if errFile, errOk := unwrapWriterFile(origErr); errOk {
			errFD = int(errFile.Fd())
		}
		if file, restore, redirected := redirectStdoutFD(int(outFile.Fd()), errFD); redirected {
			protoOut = file
			restoreFD = restore
		}
	}

	u.SwapWriters(origErr, nil)
	return protoOut, restoreFD
}

func redirectStdoutFD(outFD, errFD int) (*os.File, func(), bool) {
	if errFD == outFD {
		return nil, nil, false
	}
	dupFD, err := syscall.Dup(outFD)
	if err != nil {
		return nil, nil, false
	}
	syscall.CloseOnExec(dupFD)
	protoFile := os.NewFile(uintptr(dupFD), "protocol-stdout")
	if err := coreDupFD(errFD, outFD); err != nil {
		_ = protoFile.Close()
		return nil, nil, false
	}
	return protoFile, func() {
		_ = coreDupFD(dupFD, outFD)
		_ = protoFile.Close()
	}, true
}

// MatchGlobSegments vergleicht Pfadsegmente gegen Glob-Segmente inklusive "**".
func MatchGlobSegments(patSegs, tgtSegs []string) bool {
	if len(patSegs) == 0 {
		return len(tgtSegs) == 0
	}
	if patSegs[0] == "**" {
		for len(patSegs) > 1 && patSegs[1] == "**" {
			patSegs = patSegs[1:]
		}
		if len(patSegs) == 1 {
			return true
		}
		for i := 0; i <= len(tgtSegs); i++ {
			if MatchGlobSegments(patSegs[1:], tgtSegs[i:]) {
				return true
			}
		}
		return false
	}
	if len(tgtSegs) == 0 {
		return false
	}
	ok, err := path.Match(patSegs[0], tgtSegs[0])
	if err != nil || !ok {
		return false
	}
	return MatchGlobSegments(patSegs[1:], tgtSegs[1:])
}

// IsASCIIDigits prüft, ob s nicht leer ist und ausschließlich aus ASCII-Ziffern besteht.
func IsASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// FormatElapsed formatiert eine Zeitspanne kompakt als "12s", "3m05s" oder "1h04m".
func FormatElapsed(d time.Duration) string {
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

// ExpandHomePath ersetzt ein führendes "~" oder "~/" durch das Benutzer-Home-Verzeichnis.
func ExpandHomePath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "~" || strings.HasPrefix(trimmed, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if trimmed == "~" {
				return home
			}
			return filepath.Join(home, trimmed[2:])
		}
	}
	return trimmed
}

// CountWrappedLines berechnet bei gegebener Terminal-Spaltenbreite die Anzahl der Zeilenumbrüche
// nach SanitizeTerminalText (inkl. Tabs und breiten/kombinierenden Runen).
func CountWrappedLines(text string, cols int) int {
	if cols <= 0 {
		cols = 80
	}
	cleaned := termtext.SanitizeTerminalText(text)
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
		rw := termtext.RuneDisplayWidth(r)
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

// ParseIntValue konvertiert int, int64, ganzzahlige float64 oder json.Number sicher in int.
func ParseIntValue(val any) (int, bool) {
	switch v := val.(type) {
	case int:
		return v, true
	case int64:
		if v < math.MinInt || v > math.MaxInt {
			return 0, false
		}
		return int(v), true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, false
		}
		if v < math.MinInt || v > math.MaxInt {
			return 0, false
		}
		return int(v), true
	case json.Number:
		n, err := v.Int64()
		if err != nil || n < math.MinInt || n > math.MaxInt {
			return 0, false
		}
		return int(n), true
	default:
		return 0, false
	}
}

// ParsePositiveInt konvertiert eine positive Ganzzahl (int, int64, ganzzahlige float64 oder json.Number).
func ParsePositiveInt(val any) (int, bool) {
	n, ok := ParseIntValue(val)
	return n, ok && n > 0
}

// CoerceStringSlice normalisiert Hook-Rueckgaben ([]string oder nicht-leerer string) auf []string.
func CoerceStringSlice(v any) []string {
	switch val := v.(type) {
	case nil:
		return nil
	case []string:
		return append([]string(nil), val...)
	case string:
		if val == "" {
			return nil
		}
		return []string{val}
	default:
		return nil
	}
}

// TruncateRunes kuerzt s auf hoechstens maxRunes Runen und haengt bei Kuerzung "…" an.
func TruncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	if maxRunes == 1 {
		return "…"
	}
	return string(runes[:maxRunes-1]) + "…"
}

// PositiveIntFromAny extrahiert einen positiven Integer aus dynamischen JSON-/Config-Werten.
func PositiveIntFromAny(v any) int {
	switch val := v.(type) {
	case int:
		if val > 0 {
			return val
		}
	case int64:
		if val > 0 && val <= math.MaxInt {
			return int(val)
		}
	case float64:
		if val > 0 && val <= math.MaxInt {
			return int(val)
		}
	case json.Number:
		if n, err := val.Int64(); err == nil && n > 0 && n <= math.MaxInt {
			return int(n)
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && n > 0 {
			return n
		}
	}
	return 0
}
