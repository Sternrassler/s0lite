package extensions

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/redact"
)

const (
	// DefaultAnchorEnabled aktiviert den deterministischen Faktenanker nach /compact standardmäßig.
	DefaultAnchorEnabled = true
	// DefaultAnchorMessages ist die Standardanzahl jüngster User-Nachrichten im Faktenanker.
	DefaultAnchorMessages = 4

	anchorMetaKey             = "anchor_initial_task"
	anchorInitialTaskMaxRunes = 600
	anchorRecentMsgMaxRunes   = 300
	anchorGitMaxBytes         = 2048
	anchorGitMaxLines         = 20
	anchorGitTimeout          = 2 * time.Second
	anchorTruncatedMarker     = "… (truncated)"
)

var anchorTagRE = regexp.MustCompile(`(?i)</?anchor\b`)

// AnchorConfig liest context.anchor und context.anchor_messages gemäß Defaulting-Vertrag:
// fehlende Schlüssel nutzen Defaults; explizites false oder 0 bleibt erhalten.
func (c *CompactExtension) AnchorConfig() (enabled bool, recentCount int) {
	enabled = DefaultAnchorEnabled
	recentCount = DefaultAnchorMessages

	cfg := c.config()
	if cfg == nil {
		return enabled, recentCount
	}
	if raw, ok := cfg.Get("context", "anchor"); ok {
		if b, ok := raw.(bool); ok {
			enabled = b
		}
	}
	if raw, ok := cfg.Get("context", "anchor_messages"); ok {
		if n, ok := asInt(raw); ok {
			if n < 0 {
				recentCount = 0
			} else {
				recentCount = n
			}
		}
	}
	return enabled, recentCount
}

func asInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	default:
		return 0, false
	}
}

func escapeAnchorTags(s string) string {
	return anchorTagRE.ReplaceAllStringFunc(s, func(match string) string {
		return "&lt;" + match[1:]
	})
}

func truncateRunes(s string, maxRunes int) string {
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

// sanitizeAnchorText hält die strikte Reihenfolge ein:
// 1. Redaktion (vor jeder Kürzung), 2. Escaping von <anchor>/</anchor>, 3. Runes-Kürzung.
func sanitizeAnchorText(s string, maxRunes int) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	redacted := redact.Text(trimmed)
	escaped := escapeAnchorTags(redacted)
	return truncateRunes(escaped, maxRunes)
}

// limitedPrefixWriter speichert höchstens limit Bytes und verwirft den Rest ohne Blockieren,
// damit ein Kindprozess nicht an einer vollen Pipe hängen bleibt.
type limitedPrefixWriter struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (w *limitedPrefixWriter) Write(p []byte) (int, error) {
	total := len(p)
	if w.buf.Len() < w.limit {
		rem := w.limit - w.buf.Len()
		if len(p) > rem {
			w.buf.Write(p[:rem])
			w.overflow = true
		} else {
			w.buf.Write(p)
		}
	} else if len(p) > 0 {
		w.overflow = true
	}
	return total, nil
}

func runGitLimited(ctx context.Context, dir string, args ...string) (out string, truncated bool, ok bool) {
	runCtx, cancel := context.WithTimeout(ctx, anchorGitTimeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, "git", args...)
	cmd.Dir = dir
	stdout := &limitedPrefixWriter{limit: anchorGitMaxBytes}
	cmd.Stdout = stdout
	if err := cmd.Run(); err != nil {
		return "", false, false
	}

	raw := stdout.buf.Bytes()
	if stdout.overflow {
		truncated = true
		if idx := bytes.LastIndexByte(raw, '\n'); idx >= 0 {
			raw = raw[:idx]
		} else {
			// Einzelzeile überschreitet das Byte-Limit: vollständig verwerfen.
			return "", true, true
		}
	}
	return string(raw), truncated, true
}

func formatGitOutput(raw string, byteTruncated bool) string {
	redacted := redact.Text(raw)
	escaped := escapeAnchorTags(redacted)
	trimmed := strings.TrimRight(escaped, "\r\n")

	lines := []string{}
	if trimmed != "" {
		lines = strings.Split(trimmed, "\n")
	}
	truncated := byteTruncated
	if len(lines) > anchorGitMaxLines {
		lines = lines[:anchorGitMaxLines]
		truncated = true
	}
	if truncated {
		lines = append(lines, anchorTruncatedMarker)
	}
	return strings.Join(lines, "\n")
}

func (c *CompactExtension) collectGitSnapshot(ctx context.Context) string {
	dir := ""
	if cfg := c.config(); cfg != nil {
		dir = strings.TrimSpace(cfg.Cwd)
	}
	if dir == "" {
		if wd, err := os.Getwd(); err == nil {
			dir = wd
		}
	}
	if dir == "" {
		return ""
	}

	branchRaw, _, ok := runGitLimited(ctx, dir, "rev-parse", "--abbrev-ref", "HEAD")
	if !ok {
		return ""
	}
	branch := strings.TrimSpace(redact.Text(branchRaw))
	branch = escapeAnchorTags(branch)
	if branch == "" {
		return ""
	}

	var b strings.Builder
	b.WriteString("branch: ")
	b.WriteString(branch)

	statusRaw, statusTrunc, statusOK := runGitLimited(ctx, dir, "status", "--short")
	if statusOK {
		statusFmt := formatGitOutput(statusRaw, statusTrunc)
		if statusFmt != "" {
			b.WriteString("\nstatus:\n")
			b.WriteString(statusFmt)
		}
	}
	return b.String()
}

func (c *CompactExtension) buildCompactionAnchor(ctx context.Context, origMsgs []llm.Message) (block string, initialTask string) {
	enabled, recentLimit := c.AnchorConfig()
	if !enabled {
		return "", ""
	}

	initialIdx := -1
	if c.Store != nil {
		if meta := c.Store.Meta(); meta != nil {
			if existing, ok := meta[anchorMetaKey].(string); ok && strings.TrimSpace(existing) != "" {
				initialTask = existing
			}
		}
	}
	if initialTask == "" {
		for i, m := range origMsgs {
			if m.Role != "user" {
				continue
			}
			txt := sanitizeAnchorText(m.Text(), anchorInitialTaskMaxRunes)
			if txt != "" {
				initialTask = txt
				initialIdx = i
				break
			}
		}
	}

	var recent []string
	if recentLimit > 0 {
		for i := len(origMsgs) - 1; i >= 0 && len(recent) < recentLimit; i-- {
			if i == initialIdx {
				continue
			}
			m := origMsgs[i]
			if m.Role != "user" {
				continue
			}
			txt := sanitizeAnchorText(m.Text(), anchorRecentMsgMaxRunes)
			if txt != "" {
				recent = append(recent, txt)
			}
		}
		for i, j := 0, len(recent)-1; i < j; i, j = i+1, j-1 {
			recent[i], recent[j] = recent[j], recent[i]
		}
	}

	gitSnap := c.collectGitSnapshot(ctx)

	if initialTask == "" && len(recent) == 0 && gitSnap == "" {
		return "", ""
	}

	var b strings.Builder
	b.WriteString("<anchor>\n")
	if initialTask != "" {
		b.WriteString("initial_task: ")
		b.WriteString(initialTask)
		b.WriteByte('\n')
	}
	if len(recent) > 0 {
		b.WriteString("recent_user_messages:\n")
		for _, msg := range recent {
			b.WriteString("- ")
			b.WriteString(msg)
			b.WriteByte('\n')
		}
	}
	if gitSnap != "" {
		b.WriteString("git:\n")
		b.WriteString(gitSnap)
		b.WriteByte('\n')
	}
	b.WriteString("</anchor>")
	return b.String(), initialTask
}
