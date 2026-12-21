package terminal

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// MaxOutputChars begrenzt die laufende Terminal-Ausgabe unter Erhalt von Anfang und Ende.

const MaxOutputChars = 20000

// TimeoutHint ist der verpflichtende Zusatztext bei Terminal-Timeouts und Ablehnungen.
const TimeoutHint = "Same session, omit command. Wait by default, background=true to notify on completion, reset=true to kill session."

// BackgroundRunningMessage wird nach Ablauf der Grace-Zeit bei background=true geliefert.
const BackgroundRunningMessage = "[Running in the background. A message comes when it ends.]"

var dialogRegex = regexp.MustCompile(`(?i)(y/n|yes/no|:\s*$|\?\s*$)`)

// TimeoutProfile beschreibt die vier Timeout-Schwellen für einen Terminal-Aufruf.
type TimeoutProfile struct {
	NoOutput time.Duration
	Idle     time.Duration
	Total    time.Duration
	Dialog   time.Duration
}

// TimesConfig enthält die konfigurierbaren Timeouts für Run, Wait und Background-Grace.
type TimesConfig struct {
	Run   TimeoutProfile
	Wait  TimeoutProfile
	Grace time.Duration
}

// DefaultTimes liefert die Standard-Timeouts mit vollständiger Parität zu a0lite.
func DefaultTimes() TimesConfig {
	return TimesConfig{
		Run: TimeoutProfile{
			NoOutput: 30 * time.Second,
			Idle:     30 * time.Second,
			Total:    240 * time.Second,
			Dialog:   2 * time.Second,
		},
		Wait: TimeoutProfile{
			NoOutput: 120 * time.Second,
			Idle:     60 * time.Second,
			Total:    600 * time.Second,
			Dialog:   2 * time.Second,
		},
		Grace: 1 * time.Second,
	}
}

// Request beschreibt einen Aufruf gegen eine Terminal-Session.
type Request struct {
	Command    string
	Input      string
	Reset      bool
	Session    int
	Background bool
}

// Result beschreibt das Ergebnis eines Terminal-Aufrufs.
// OK ist true bei Exit 0, false bei !=0/Shell-Exit/Ablehnung, nil bei Timeout/Background.
type Result struct {
	Output   string
	OK       *bool
	ExitCode int
}

// SessionInfo beschreibt eine aktuell laufende Terminal-Session für /terminals.
type SessionInfo struct {
	Session    int
	Background bool
	StartedAt  time.Time
	Command    string
}

// BackgroundCompletion beschreibt eine im Hintergrund beendete Session.
type BackgroundCompletion struct {
	Session  int
	Output   string
	OK       bool
	ExitCode int
}

// BoolPtr liefert einen Zeiger auf b.
func BoolPtr(b bool) *bool {
	return &b
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func parseBoolArg(v any) (bool, error) {
	if v == nil {
		return false, nil
	}
	switch val := v.(type) {
	case bool:
		return val, nil
	case string:
		trimmed := strings.TrimSpace(val)
		if strings.EqualFold(trimmed, "true") {
			return true, nil
		}
		if trimmed == "" || strings.EqualFold(trimmed, "false") {
			return false, nil
		}
		return false, fmt.Errorf("ungültiger boolescher Wert %q", val)
	default:
		return false, fmt.Errorf("ungültiger boolescher Typ %T", v)
	}
}

func parseSessionArg(v any) (int, error) {
	if v == nil {
		return 0, nil
	}
	switch val := v.(type) {
	case int:
		return val, nil
	case int64:
		return int(val), nil
	case float64:
		if val != float64(int(val)) {
			return 0, fmt.Errorf("session muss ganzzahlig sein: %v", val)
		}
		return int(val), nil
	case json.Number:
		n, err := strconv.Atoi(strings.TrimSpace(string(val)))
		if err != nil {
			return 0, fmt.Errorf("ungültige session %q: %w", string(val), err)
		}
		return n, nil
	case string:
		trimmed := strings.TrimSpace(val)
		if trimmed == "" {
			return 0, nil
		}
		n, err := strconv.Atoi(trimmed)
		if err != nil {
			return 0, fmt.Errorf("ungültige session %q: %w", val, err)
		}
		return n, nil
	default:
		return 0, fmt.Errorf("ungültiger session-Typ %T", v)
	}
}

// ParseRequest konvertiert eine generische Tool-Argument-Map in ein Request.
func ParseRequest(args map[string]any) (Request, error) {
	var req Request
	if len(args) == 0 {
		return req, nil
	}
	if v, ok := args["command"]; ok && v != nil {
		s, isStr := v.(string)
		if !isStr {
			return req, fmt.Errorf("command muss ein String sein (%T)", v)
		}
		req.Command = s
	}
	if v, ok := args["input"]; ok && v != nil {
		s, isStr := v.(string)
		if !isStr {
			return req, fmt.Errorf("input muss ein String sein (%T)", v)
		}
		req.Input = s
	}
	if v, ok := args["reset"]; ok {
		b, err := parseBoolArg(v)
		if err != nil {
			return req, fmt.Errorf("reset: %w", err)
		}
		req.Reset = b
	}
	if v, ok := args["background"]; ok {
		b, err := parseBoolArg(v)
		if err != nil {
			return req, fmt.Errorf("background: %w", err)
		}
		req.Background = b
	}
	if v, ok := args["session"]; ok {
		n, err := parseSessionArg(v)
		if err != nil {
			return req, err
		}
		req.Session = n
	}
	return req, nil
}

// Clean entfernt ANSI-Sequenzen (CSI, OSC, APC/DCS/PM/SOS, ESC-Einzelsequenzen, 8-Bit-C1 und
// Steuerzeichen außer \n/\t) und behält bei \r-Überschreibungen pro Zeile nur den letzten Zustand.
func Clean(text string) string {
	if text == "" {
		return ""
	}
	stripped := stripANSIKeepingCR(text)
	normalized := strings.ReplaceAll(stripped, "\r\n", "\n")
	if !strings.ContainsRune(normalized, '\r') {
		return normalized
	}
	lines := strings.Split(normalized, "\n")
	for i, line := range lines {
		line = strings.TrimRight(line, "\r")
		if idx := strings.LastIndexByte(line, '\r'); idx >= 0 {
			line = line[idx+1:]
		}
		lines[i] = line
	}
	return strings.Join(lines, "\n")
}

func stripANSIKeepingCR(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			if i+1 >= len(s) {
				break
			}
			switch s[i+1] {
			case '[':
				i = skipCSI(s, i+2)
			case ']':
				i = skipStringTerminatedSeq(s, i+2, true)
			case '_':
				i = skipNestedAPCSeq(s, i+2)
			case 'P', 'X', '^':
				i = skipStringTerminatedSeq(s, i+2, false)
			default:
				j := i + 1
				for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
					j++
				}
				if j < len(s) && s[j] >= 0x30 && s[j] <= 0x7e {
					i = j + 1
				} else {
					i += 2
				}
			}
			continue
		}
		if s[i] == 0xc2 && i+1 < len(s) && s[i+1] >= 0x80 && s[i+1] <= 0x9f {
			switch s[i+1] {
			case 0x9b:
				i = skipCSI(s, i+2)
			case 0x9d:
				i = skipStringTerminatedSeq(s, i+2, true)
			case 0x9f:
				i = skipNestedAPCSeq(s, i+2)
			case 0x90, 0x98, 0x9e:
				i = skipStringTerminatedSeq(s, i+2, false)
			default:
				i += 2
			}
			continue
		}
		if (s[i] < 0x20 && s[i] != '\n' && s[i] != '\t' && s[i] != '\r') || s[i] == 0x7f {
			i++
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func skipCSI(s string, start int) int {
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

func skipStringTerminatedSeq(s string, start int, allowBEL bool) int {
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

func skipNestedAPCSeq(s string, start int) int {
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

func limitOutput(s string, maxChars int) string {
	if maxChars <= 0 {
		maxChars = MaxOutputChars
	}
	total := utf8.RuneCountInString(s)
	if total <= maxChars {
		return s
	}
	const sep = "\n...[truncated]...\n"
	sepRunes := utf8.RuneCountInString(sep)
	if maxChars <= sepRunes+2 {
		runes := []rune(s)
		return string(runes[:maxChars])
	}
	avail := maxChars - sepRunes
	headLen := avail / 2
	tailLen := avail - headLen
	runes := []rune(s)
	return string(runes[:headLen]) + sep + string(runes[len(runes)-tailLen:])
}

func isDialogOutput(cleaned string) bool {
	trimmed := strings.TrimRight(cleaned, "\n")
	if trimmed == "" {
		return false
	}
	lastLine := trimmed
	if idx := strings.LastIndexByte(trimmed, '\n'); idx >= 0 {
		lastLine = trimmed[idx+1:]
	}
	return dialogRegex.MatchString(lastLine)
}

// Shell verwaltet eine einzelne persistente PTY-Bash-Instanz inklusive Turn-Zustand.
