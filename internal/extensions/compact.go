package extensions

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strings"
	"sync"

	"github.com/Sternrassler/s0lite/assets"
	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

const (
	// DefaultContextCompact ist der Standard-Schwellwert für automatische Kompaktierung.
	DefaultContextCompact = 150000
	// DefaultContextLimit ist das Standard-Kontextlimit für eingehende Nachrichten.
	DefaultContextLimit = 200000
	// DefaultToolWarnThreshold ist der Standard-Schwellwert für die weiche Tool-Aufruf-Bremse je Turn.
	DefaultToolWarnThreshold = 10
	defaultToolWarnMessage   = "context tip: many tool calls in this turn — filter outputs, offload intermediate results to a temp file, or consider /compact"

	defaultCompactionPrompt         = "summarize our conversation as handoff: work continues from your summary alone, without the conversation\n\nreply with summary only"
	defaultCompactionSummaryPrompt  = "Summary of our conversation so far:\n\n{summary}"
	defaultCompactionContinuePrompt = "conversation was compacted mid-task: continue the work from the summary, don't restart or re-ask"
)

// ContextBreakdownItem beschreibt eine Kategorie im /context-Breakdown.
type ContextBreakdownItem struct {
	Label  string
	Tokens int
}

// CompactExtension verwaltet Kontext-Schwellwerte, Token-Schätzung, manuelle und
// automatische Kompaktierung (/compact, /context) sowie das Statusline-Item "context".
type CompactExtension struct {
	Config  *core.Config
	Hooks   *core.HookRegistry
	Store   *chat.Store
	Client  *llm.Client
	Agent   *agent.Agent
	UI      *core.UI
	Context *ContextExtension
	Skills  *SkillsExtension

	mu               sync.RWMutex
	hasUsage         bool
	lastTokens       int
	countedMsgs      int
	deltaMsgs        []llm.Message
	toolCallsInTurn  int
	toolWarnedInTurn bool
}

// NewCompactExtension erzeugt eine konfigurierte CompactExtension.
func NewCompactExtension(
	cfg *core.Config,
	hooks *core.HookRegistry,
	store *chat.Store,
	client *llm.Client,
	ag *agent.Agent,
	ui *core.UI,
	ctxExt *ContextExtension,
	skillsExt *SkillsExtension,
) *CompactExtension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &CompactExtension{
		Config:  cfg,
		Hooks:   hooks,
		Store:   store,
		Client:  client,
		Agent:   ag,
		UI:      ui,
		Context: ctxExt,
		Skills:  skillsExt,
	}
}

func (c *CompactExtension) hooks() *core.HookRegistry {
	if c != nil && c.Hooks != nil {
		return c.Hooks
	}
	return core.Hooks
}

func (c *CompactExtension) ui() *core.UI {
	if c != nil && c.UI != nil {
		return c.UI
	}
	return core.DefaultUI
}

func (c *CompactExtension) config() *core.Config {
	if c != nil && c.Config != nil {
		return c.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

func (c *CompactExtension) client() *llm.Client {
	if c != nil && c.Client != nil {
		return c.Client
	}
	if c != nil && c.Agent != nil && c.Agent.Client != nil {
		return c.Agent.Client
	}
	return llm.DefaultClient
}

func (c *CompactExtension) contextExt() *ContextExtension {
	if c != nil && c.Context != nil {
		if c.Context.Config == nil {
			return NewContextExtension(c.config(), c.Context.Hooks)
		}
		return c.Context
	}
	return NewContextExtension(c.config(), c.hooks())
}

func (c *CompactExtension) skillsExt() *SkillsExtension {
	if c != nil && c.Skills != nil {
		if c.Skills.Config == nil {
			ext := NewSkillsExtension(c.config(), c.Skills.Hooks, c.Skills.Plugins)
			c.Skills.mu.RLock()
			if c.Skills.discovered {
				ext.discovered = true
				ext.lastCwd = c.Skills.lastCwd
				ext.skills = append([]Skill(nil), c.Skills.skills...)
			}
			c.Skills.mu.RUnlock()
			return ext
		}
		return c.Skills
	}
	return NewSkillsExtension(c.config(), c.hooks(), nil)
}

func (c *CompactExtension) currentCwd() string {
	return resolveExtensionCwd(c.config(), nil)
}

func (c *CompactExtension) loadPrompt(name, fallback string) string {
	if cfg := c.config(); cfg != nil {
		if content, err := cfg.Prompt(name); err == nil && strings.TrimSpace(content) != "" {
			return content
		}
	}
	if content, err := core.Prompt(name); err == nil && strings.TrimSpace(content) != "" {
		return content
	}
	if raw, err := assets.FS.ReadFile("prompts/" + name + ".md"); err == nil && strings.TrimSpace(string(raw)) != "" {
		return string(raw)
	}
	return fallback
}

func parseConfigTokenInt(v any) (int, bool) {
	switch val := v.(type) {
	case int:
		return val, val > 0
	case int64:
		if val <= 0 || val > int64(math.MaxInt) {
			return 0, false
		}
		return int(val), true
	case uint64:
		if val == 0 || val > uint64(math.MaxInt) {
			return 0, false
		}
		return int(val), true
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 || val > float64(math.MaxInt) {
			return 0, false
		}
		return int(math.Round(val)), true
	case json.Number:
		if n, err := val.Int64(); err == nil && n > 0 && n <= int64(math.MaxInt) {
			return int(n), true
		}
		if f, err := val.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f > 0 && f <= float64(math.MaxInt) {
			return int(math.Round(f)), true
		}
		return 0, false
	case string:
		n, err := parseTokenLimit(val)
		return n, err == nil && n > 0
	default:
		return 0, false
	}
}

// Limits liefert die konfigurierten oder Standardwerte für context.compact (150000)
// und context.limit (200000) unabhängig vom Modell.
func (c *CompactExtension) Limits() (compact, limit int) {
	compact = DefaultContextCompact
	limit = DefaultContextLimit

	cfg := c.config()
	if cfg == nil {
		return compact, limit
	}
	if v, ok := cfg.Get("context", "compact"); ok {
		if n, valid := parseConfigTokenInt(v); valid {
			compact = n
		}
	}
	if v, ok := cfg.Get("context", "limit"); ok {
		if n, valid := parseConfigTokenInt(v); valid {
			limit = n
		}
	}
	return compact, limit
}

var base64DataURIRe = regexp.MustCompile(`(?i)data:[^\s"'<>),\]` + "`" + `]*;base64,[A-Za-z0-9+/=_-]*`)

func estimateTextChars(s string) int {
	if len(s) == 0 {
		return 0
	}
	matches := base64DataURIRe.FindAllStringIndex(s, -1)
	if len(matches) == 0 {
		return len(s)
	}
	total := len(s)
	for _, m := range matches {
		total -= m[1] - m[0]
	}
	if total < 0 {
		return 0
	}
	return total
}

func estimateMessageChars(m llm.Message) int {
	chars := 0

	switch v := m.Content.(type) {
	case nil:
	case string:
		chars += estimateTextChars(v)
	case llm.ContentPart:
		if v.Type != "image_url" && v.ImageURL == nil {
			chars += estimateTextChars(v.Text)
		}
	case *llm.ContentPart:
		if v != nil && v.Type != "image_url" && v.ImageURL == nil {
			chars += estimateTextChars(v.Text)
		}
	default:
		parts := m.Parts()
		if len(parts) > 0 {
			for _, p := range parts {
				if p.Type == "image_url" {
					continue
				}
				if p.ImageURL != nil && strings.TrimSpace(p.Text) == "" {
					continue
				}
				chars += estimateTextChars(p.Text)
			}
		} else {
			chars += estimateTextChars(m.Text())
		}
	}

	for _, tc := range m.ToolCalls {
		chars += len(tc.Function.Name) + estimateTextChars(tc.Function.Arguments)
	}
	return chars
}

func estimateMessagesBase(messages []llm.Message) int {
	totalChars := 0
	for _, m := range messages {
		totalChars += estimateMessageChars(m)
	}
	return totalChars / 4
}

func hookResultToInt(res any) (int, bool) {
	switch v := res.(type) {
	case int:
		return v, true
	case int64:
		if v > int64(math.MaxInt) {
			return math.MaxInt, true
		}
		if v < 0 {
			return 0, true
		}
		return int(v), true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false
		}
		return int(math.Round(v)), true
	default:
		return 0, false
	}
}

// Estimate schätzt die Token-Anzahl über len(chars)/4 für Textinhalte und Tool-Calls
// ohne Base64-Bilddaten und erlaubt Erweiterungen über den Hook "compact.estimate".
func (c *CompactExtension) Estimate(messages []llm.Message) int {
	base := estimateMessagesBase(messages)
	if c == nil {
		return base
	}
	hooks := c.hooks()
	if hooks == nil {
		return base
	}
	res, err := hooks.Invoke("compact.estimate", func(_ *core.Call) (any, error) {
		return base, nil
	}, messages)
	if err != nil {
		return base
	}
	if n, ok := hookResultToInt(res); ok {
		if n < 0 {
			return 0
		}
		return n
	}
	return base
}

func (c *CompactExtension) resetUsage() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.hasUsage = false
	c.lastTokens = 0
	c.countedMsgs = 0
	c.deltaMsgs = nil
	c.mu.Unlock()
}

// Size kombiniert den letzten agent.count-TotalTokens-Wert mit der Estimate-Schätzung
// danach angehängter Nachrichten; ohne Provider-Zählung wird komplett geschätzt.
func (c *CompactExtension) Size() int {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	hasUsage := c.hasUsage
	lastTokens := c.lastTokens
	countedMsgs := c.countedMsgs
	delta := llm.CloneMessages(c.deltaMsgs)
	c.mu.RUnlock()

	if c.Store != nil {
		msgs := c.Store.Messages()
		if hasUsage && countedMsgs <= len(msgs) {
			return lastTokens + c.Estimate(msgs[countedMsgs:])
		}
		return c.Estimate(msgs)
	}
	if hasUsage {
		return lastTokens + c.Estimate(delta)
	}
	return c.Estimate(delta)
}

// StatusItem liefert den formatierten Statusline-Eintrag "⊞ <size>".
func (c *CompactExtension) StatusItem() string {
	size := c.Size()
	_, limit := c.Limits()
	if limit > 0 {
		pct := (size*100 + limit/2) / limit
		return fmt.Sprintf("⊞ %s (%d%%)", core.Number(size), pct)
	}
	return fmt.Sprintf("⊞ %s", core.Number(size))
}

func extractUsageFromCountCall(call *core.Call) (llm.Usage, bool) {
	if call == nil || len(call.Args) == 0 {
		return llm.Usage{}, false
	}
	switch v := call.Args[0].(type) {
	case llm.Usage:
		return v, true
	case *llm.Usage:
		if v != nil {
			return *v, true
		}
	case llm.Response:
		return v.Usage, true
	case *llm.Response:
		if v != nil {
			return v.Usage, true
		}
	}
	return llm.Usage{}, false
}

func extractKeptMessages(call *core.Call) []llm.Message {
	if call == nil {
		return nil
	}
	switch res := call.Result.(type) {
	case []llm.Message:
		return res
	case llm.Message:
		return []llm.Message{res}
	}
	if len(call.Args) > 0 {
		switch arg := call.Args[0].(type) {
		case []llm.Message:
			return arg
		case llm.Message:
			return []llm.Message{arg}
		case *llm.Message:
			if arg != nil {
				return []llm.Message{*arg}
			}
		}
	}
	return nil
}

func (c *CompactExtension) onAgentCount(call *core.Call) error {
	usage, ok := extractUsageFromCountCall(call)
	if !ok || usage.TotalTokens <= 0 {
		return nil
	}
	var msgCount int
	if c.Store != nil {
		msgCount = len(c.Store.Messages())
	}
	c.mu.Lock()
	c.hasUsage = true
	c.lastTokens = usage.TotalTokens
	c.countedMsgs = msgCount
	c.deltaMsgs = nil
	c.mu.Unlock()
	return nil
}

func (c *CompactExtension) onAgentKeep(call *core.Call) error {
	if call != nil && call.Err != nil {
		return nil
	}
	if c.Store == nil {
		if kept := extractKeptMessages(call); len(kept) > 0 {
			c.mu.Lock()
			c.deltaMsgs = append(c.deltaMsgs, llm.CloneMessages(kept)...)
			c.mu.Unlock()
		}
	}
	return nil
}

func (c *CompactExtension) onResetUsage(_ *core.Call) error {
	c.resetUsage()
	return nil
}

func (c *CompactExtension) onStatusline(call *core.Call) error {
	if call == nil {
		return nil
	}
	item := c.StatusItem()
	if call.Extras != nil {
		call.Extras["context"] = item
	}
	if len(call.Args) > 0 {
		if m, ok := call.Args[0].(map[string]string); ok && m != nil {
			m["context"] = item
		}
	}
	switch res := call.Result.(type) {
	case map[string]string:
		if res != nil {
			res["context"] = item
		}
	case []string:
		call.SetResult(append(res, item))
	default:
		if !call.HasResult() {
			call.SetResult(item)
		}
	}
	return nil
}

// SummaryContext formatiert die User-Nachricht nach einer Compaction über
// core.Prompt("compaction-summary") und den erweiterbaren Hook "compact.summary".
