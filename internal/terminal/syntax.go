package terminal

import (
	"strings"

	"github.com/Sternrassler/s0lite/internal/core"
)

func isEnvAssignWord(word string) bool {
	eq := strings.IndexByte(word, '=')
	if eq <= 0 {
		return false
	}
	name := word[:eq]
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

func scanQuoted(s string, start int, quote byte) int {
	i := start + 1
	for i < len(s) {
		if quote != '\'' && s[i] == '\\' && i+1 < len(s) {
			i += 2
			continue
		}
		if s[i] == quote {
			return i + 1
		}
		i++
	}
	return len(s)
}

func isOperatorStart(s string, i int) (op string, nextExpectCmd bool, ok bool) {
	if i+1 < len(s) {
		two := s[i : i+2]
		switch two {
		case "&&", "||":
			return two, true, true
		case ">>", "<<":
			return two, false, true
		}
	}
	switch s[i] {
	case '|', ';', '(', '&':
		return s[i : i+1], true, true
	case ')', '>', '<':
		return s[i : i+1], false, true
	default:
		return "", false, false
	}
}

// Highlight färbt eine Shell-Step-Zeile per UI.Paint:
// blue für Kommandos nach Start/|/;/&&/(, purple für Optionen, green für Strings, muted für Rest.
func Highlight(ui *core.UI, cmd string) string {
	if ui == nil {
		ui = core.DefaultUI
	}
	if cmd == "" {
		return ""
	}

	var b strings.Builder
	b.Grow(len(cmd) * 2)
	expectCmd := true
	afterEnvEq := false

	for i := 0; i < len(cmd); {
		ch := cmd[i]
		if ch == ' ' || ch == '\t' || ch == '\r' {
			afterEnvEq = false
			b.WriteByte(ch)
			i++
			continue
		}
		if ch == '\n' {
			afterEnvEq = false
			b.WriteByte('\n')
			expectCmd = true
			i++
			continue
		}
		if ch == '#' {
			afterEnvEq = false
			j := i
			for j < len(cmd) && cmd[j] != '\n' {
				j++
			}
			b.WriteString(ui.Paint(cmd[i:j], "muted", false))
			i = j
			continue
		}
		if op, nextCmd, isOp := isOperatorStart(cmd, i); isOp {
			afterEnvEq = false
			b.WriteString(ui.Paint(op, "muted", false))
			expectCmd = nextCmd
			i += len(op)
			continue
		}
		if ch == '\'' || ch == '"' || ch == '`' {
			end := scanQuoted(cmd, i, ch)
			b.WriteString(ui.Paint(cmd[i:end], "green", false))
			if !afterEnvEq {
				expectCmd = false
			}
			afterEnvEq = false
			i = end
			continue
		}

		j := i
		for j < len(cmd) {
			c := cmd[j]
			if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\'' || c == '"' || c == '`' {
				break
			}
			if _, _, isOp := isOperatorStart(cmd, j); isOp {
				break
			}
			j++
		}
		word := cmd[i:j]
		afterEnvEq = false
		if expectCmd && isEnvAssignWord(word) {
			b.WriteString(ui.Paint(word, "muted", false))
			if strings.HasSuffix(word, "=") {
				afterEnvEq = true
			}
		} else if expectCmd {
			b.WriteString(ui.Paint(word, "blue", false))
			expectCmd = false
		} else if strings.HasPrefix(word, "-") {
			b.WriteString(ui.Paint(word, "purple", false))
		} else {
			b.WriteString(ui.Paint(word, "muted", false))
		}
		i = j
	}
	return b.String()
}
