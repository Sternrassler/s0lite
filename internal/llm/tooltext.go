package llm

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/Sternrassler/s0lite/assets"
	"github.com/Sternrassler/s0lite/internal/core"
)

const (
	toolCallOpenTag      = "<tool_call>"
	toolCallCloseTag     = "</tool_call>"
	toolResponseOpenTag  = "<tool_response>"
	toolResponseCloseTag = "</tool_response>"
)

var toolFramingTags = []string{
	"tool_response",
	"tool_call",
}

func asciiHasPrefixFold(s, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != prefix[i] {
			return false
		}
	}
	return true
}

func matchToolFramingTag(s string) int {
	if len(s) < 3 || s[0] != '<' {
		return 0
	}
	i := 1
	if i < len(s) && s[i] == '/' {
		i++
	}
	for _, tag := range toolFramingTags {
		if asciiHasPrefixFold(s[i:], tag) {
			j := i + len(tag)
			for j < len(s) && (s[j] == ' ' || s[j] == '\t' || s[j] == '\r' || s[j] == '\n') {
				j++
			}
			if j < len(s) && s[j] == '>' {
				return j + 1
			}
		}
	}
	return 0
}

// escapeToolResponseText neutralisiert eingebettete Framing-Tags (<tool_response>,
// </tool_response>, <tool_call>, </tool_call>) in Tool-Ausgaben, damit untrusted
// Inhalte nicht aus dem <tool_response>-Block ausbrechen können.
func escapeToolResponseText(text string) string {
	if !strings.Contains(text, "<") {
		return text
	}
	var b strings.Builder
	writtenPos := 0
	scanPos := 0
	for scanPos < len(text) {
		rel := strings.IndexByte(text[scanPos:], '<')
		if rel < 0 {
			break
		}
		idx := scanPos + rel
		matchedLen := matchToolFramingTag(text[idx:])
		if matchedLen > 0 {
			if writtenPos == 0 {
				b.Grow(len(text) + 16)
			}
			b.WriteString(text[writtenPos:idx])
			b.WriteString("&lt;")
			b.WriteString(text[idx+1 : idx+matchedLen-1])
			b.WriteString("&gt;")
			writtenPos = idx + matchedLen
			scanPos = writtenPos
			continue
		}
		scanPos = idx + 1
	}
	if writtenPos == 0 {
		return text
	}
	b.WriteString(text[writtenPos:])
	return b.String()
}

var toolCallIDSeq atomic.Uint64

func generateToolCallID() string {
	n := toolCallIDSeq.Add(1)
	return fmt.Sprintf("call_%d", n)
}

func loadToolsPromptTemplate(cfg *core.Config) string {
	if cfg != nil {
		if content, err := cfg.Prompt("tools"); err == nil && strings.TrimSpace(content) != "" {
			return content
		}
	}
	if content, err := core.Prompt("tools"); err == nil && strings.TrimSpace(content) != "" {
		return content
	}
	if raw, err := assets.FS.ReadFile("prompts/tools.md"); err == nil {
		return string(raw)
	}
	return "{tools}"
}

func formatToolsSection(cfg *core.Config, tools []ToolDef) string {
	if len(tools) == 0 {
		return ""
	}
	schemas := make([]ToolDefFunction, 0, len(tools))
	for _, t := range tools {
		schemas = append(schemas, t.Function)
	}
	encoded, err := json.MarshalIndent(schemas, "", "  ")
	if err != nil {
		encoded = []byte("[]")
	}
	tmpl := strings.TrimSpace(loadToolsPromptTemplate(cfg))
	rendered := strings.ReplaceAll(tmpl, "{tools}", string(encoded))
	if strings.Contains(rendered, "<tools>") && strings.Contains(rendered, "</tools>") {
		return rendered
	}
	return "<tools>\n" + rendered + "\n</tools>"
}

func encodeToolCallBlock(tc ToolCall) string {
	payload := map[string]any{
		"name": tc.Function.Name,
	}
	rawArgs := strings.TrimSpace(tc.Function.Arguments)
	if rawArgs == "" {
		payload["arguments"] = map[string]any{}
	} else {
		var parsed any
		if err := json.Unmarshal([]byte(rawArgs), &parsed); err == nil {
			payload["arguments"] = parsed
		} else {
			payload["arguments"] = tc.Function.Arguments
		}
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		encoded = []byte(`{"name":"","arguments":{}}`)
	}
	return toolCallOpenTag + "\n" + string(encoded) + "\n" + toolCallCloseTag
}

func appendTextToMessage(msg *Message, extra string) {
	if extra == "" {
		return
	}
	switch v := msg.Content.(type) {
	case nil:
		msg.Content = extra
	case string:
		if strings.TrimSpace(v) == "" {
			msg.Content = extra
		} else {
			msg.Content = strings.TrimRight(v, "\n") + "\n\n" + extra
		}
	case []ContentPart:
		cp := make([]ContentPart, len(v), len(v)+1)
		copy(cp, v)
		cp = append(cp, ContentPart{Type: "text", Text: "\n\n" + extra})
		msg.Content = cp
	default:
		msg.Content = extra
	}
}

// Write konvertiert kanonische Nachrichten inklusive tool_calls und tool-Ergebnissen
// in das Text-Tool-Format (<tool_call>, <tool_response>) und ergänzt bei Bedarf
// die <tools>-Sektion aus prompts/tools.md (ohne Mutation der Eingabe).
func Write(messages []Message, tools []ToolDef) []Message {
	return WriteWithConfig(nil, messages, tools)
}

// WriteWithConfig arbeitet wie Write, löst prompts/tools.md jedoch über cfg auf.
func WriteWithConfig(cfg *core.Config, messages []Message, tools []ToolDef) []Message {
	copied := CloneMessages(messages)
	out := make([]Message, 0, len(copied)+1)

	for _, msg := range copied {
		switch {
		case msg.Role == "tool":
			text := escapeToolResponseText(msg.Text())
			out = append(out, Message{
				Role:    "user",
				Content: toolResponseOpenTag + "\n" + text + "\n" + toolResponseCloseTag,
				Extras:  msg.Extras,
			})
		case msg.Role == "assistant" && len(msg.ToolCalls) > 0:
			var blocks []string
			if txt := msg.Text(); txt != "" {
				blocks = append(blocks, txt)
			}
			for _, tc := range msg.ToolCalls {
				blocks = append(blocks, encodeToolCallBlock(tc))
			}
			msg.Content = strings.Join(blocks, "\n")
			msg.ToolCalls = nil
			out = append(out, msg)
		default:
			out = append(out, msg)
		}
	}

	if len(tools) > 0 {
		toolsSection := formatToolsSection(cfg, tools)
		if len(out) > 0 && out[0].Role == "system" {
			appendTextToMessage(&out[0], toolsSection)
		} else {
			out = append([]Message{{Role: "system", Content: toolsSection}}, out...)
		}
	}
	return out
}

func parseToolCallBlock(inner string) ToolCall {
	trimmed := strings.TrimSpace(inner)
	id := generateToolCallID()
	failCall := ToolCall{
		ID:   id,
		Type: "function",
		Function: ToolCallFunction{
			Name:      "",
			Arguments: trimmed,
		},
	}
	if trimmed == "" {
		return failCall
	}

	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil || obj == nil {
		return failCall
	}

	nameVal, ok := obj["name"].(string)
	name := strings.TrimSpace(nameVal)
	if !ok || name == "" {
		return failCall
	}

	var argsJSON string
	extraTop := make(map[string]any)
	for k, v := range obj {
		if k != "name" && k != "arguments" {
			extraTop[k] = v
		}
	}

	rawArgs, hasArgs := obj["arguments"]
	if hasArgs {
		switch v := rawArgs.(type) {
		case map[string]any:
			merged := make(map[string]any, len(v)+len(extraTop))
			for k, val := range extraTop {
				merged[k] = val
			}
			for k, val := range v {
				merged[k] = val
			}
			enc, err := json.Marshal(merged)
			if err != nil {
				return failCall
			}
			argsJSON = string(enc)
		case string:
			if len(extraTop) == 0 {
				if strings.TrimSpace(v) == "" {
					argsJSON = "{}"
				} else {
					argsJSON = v
				}
			} else {
				var parsed map[string]any
				if err := json.Unmarshal([]byte(v), &parsed); err == nil && parsed != nil {
					for k, val := range extraTop {
						if _, exists := parsed[k]; !exists {
							parsed[k] = val
						}
					}
					enc, err := json.Marshal(parsed)
					if err != nil {
						return failCall
					}
					argsJSON = string(enc)
				} else {
					argsJSON = v
				}
			}
		case nil:
			enc, err := json.Marshal(extraTop)
			if err != nil {
				return failCall
			}
			argsJSON = string(enc)
		default:
			enc, err := json.Marshal(v)
			if err != nil {
				return failCall
			}
			argsJSON = string(enc)
		}
	} else {
		enc, err := json.Marshal(extraTop)
		if err != nil {
			return failCall
		}
		argsJSON = string(enc)
	}

	return ToolCall{
		ID:   id,
		Type: "function",
		Function: ToolCallFunction{
			Name:      name,
			Arguments: argsJSON,
		},
	}
}

// Read extrahiert <tool_call>-Blöcke aus reply und gibt den sichtbaren Text sowie
// die geparsten ToolCalls zurück. Ungültige Blöcke liefern einen ToolCall mit leerem Namen.
func Read(reply string) (string, []ToolCall) {
	if reply == "" {
		return "", nil
	}
	var visible strings.Builder
	var calls []ToolCall
	pos := 0
	for pos < len(reply) {
		relStart := strings.Index(reply[pos:], toolCallOpenTag)
		if relStart < 0 {
			visible.WriteString(reply[pos:])
			break
		}
		start := pos + relStart
		visible.WriteString(reply[pos:start])
		afterOpen := start + len(toolCallOpenTag)

		relEnd := strings.Index(reply[afterOpen:], toolCallCloseTag)
		if relEnd < 0 {
			// Unvollständiges <tool_call> ohne schließendes Tag erzeugt Fehler-ToolCall.
			calls = append(calls, ToolCall{
				ID:   generateToolCallID(),
				Type: "function",
				Function: ToolCallFunction{
					Name:      "",
					Arguments: strings.TrimSpace(reply[afterOpen:]),
				},
			})
			break
		}
		inner := reply[afterOpen : afterOpen+relEnd]
		calls = append(calls, parseToolCallBlock(inner))
		pos = afterOpen + relEnd + len(toolCallCloseTag)
	}

	if len(calls) == 0 {
		return reply, nil
	}
	return strings.TrimSpace(visible.String()), calls
}

// StreamFilter filtert <tool_call>-Blöcke aus einem eingehenden Text-Stream,
// unterdrückt Text-Streaming ab dem Beginn von <tool_call> (auch über Chunk-Grenzen)
// und meldet vollständige Tool-Aufrufe an onCall.
type StreamFilter struct {
	onText     func(string)
	onCall     func(ToolCall)
	pending    strings.Builder
	callBuf    strings.Builder
	visibleBuf strings.Builder
	calls      []ToolCall
	suppressed bool
}

// VisibleStream erzeugt einen StreamFilter für Text-Tool-Call-Streams.
func VisibleStream(onText func(string), onCall func(ToolCall)) *StreamFilter {
	return &StreamFilter{
		onText: onText,
		onCall: onCall,
	}
}

func (f *StreamFilter) emitText(s string) {
	if s == "" {
		return
	}
	f.visibleBuf.WriteString(s)
	if f.onText != nil {
		f.onText(s)
	}
}

func (f *StreamFilter) emitCall(tc ToolCall) {
	f.calls = append(f.calls, tc)
	if f.onCall != nil {
		f.onCall(tc)
	}
}

func longestToolTagPrefixSuffix(s string) int {
	maxLen := len(toolCallOpenTag) - 1
	if len(s) < maxLen {
		maxLen = len(s)
	}
	for k := maxLen; k >= 1; k-- {
		if strings.HasSuffix(s, toolCallOpenTag[:k]) {
			return k
		}
	}
	return 0
}

func (f *StreamFilter) drainCompletedCalls() {
	for {
		buf := f.callBuf.String()
		start := strings.Index(buf, toolCallOpenTag)
		if start < 0 {
			return
		}
		afterOpen := start + len(toolCallOpenTag)
		relEnd := strings.Index(buf[afterOpen:], toolCallCloseTag)
		if relEnd < 0 {
			return
		}
		inner := buf[afterOpen : afterOpen+relEnd]
		tc := parseToolCallBlock(inner)
		rest := buf[afterOpen+relEnd+len(toolCallCloseTag):]
		f.callBuf.Reset()
		f.callBuf.WriteString(rest)
		f.emitCall(tc)
	}
}

// Write verarbeitet den nächsten Stream-Chunk.
func (f *StreamFilter) Write(chunk string) {
	if chunk == "" {
		return
	}
	if f.suppressed {
		f.callBuf.WriteString(chunk)
		f.drainCompletedCalls()
		return
	}

	s := f.pending.String() + chunk
	f.pending.Reset()

	if idx := strings.Index(s, toolCallOpenTag); idx >= 0 {
		f.emitText(s[:idx])
		f.suppressed = true
		f.callBuf.WriteString(s[idx:])
		f.drainCompletedCalls()
		return
	}

	keep := longestToolTagPrefixSuffix(s)
	if keep > 0 {
		f.emitText(s[:len(s)-keep])
		f.pending.WriteString(s[len(s)-keep:])
		return
	}
	f.emitText(s)
}

// Flush schließt den Stream ab und gibt gepufferte Reste bzw. unvollständige Tags aus.
func (f *StreamFilter) Flush() {
	if !f.suppressed {
		if f.pending.Len() > 0 {
			f.emitText(f.pending.String())
			f.pending.Reset()
		}
		return
	}
	f.drainCompletedCalls()
	buf := f.callBuf.String()
	if start := strings.Index(buf, toolCallOpenTag); start >= 0 {
		inner := buf[start+len(toolCallOpenTag):]
		f.callBuf.Reset()
		f.emitCall(ToolCall{
			ID:   generateToolCallID(),
			Type: "function",
			Function: ToolCallFunction{
				Name:      "",
				Arguments: strings.TrimSpace(inner),
			},
		})
	}
}

// Text gibt den gesamten bisher sichtbaren Text zurück.
func (f *StreamFilter) Text() string {
	return f.visibleBuf.String()
}

// Calls gibt eine Kopie aller bisher erkannten ToolCalls zurück.
func (f *StreamFilter) Calls() []ToolCall {
	return append([]ToolCall(nil), f.calls...)
}
