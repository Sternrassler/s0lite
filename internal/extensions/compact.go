package extensions

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"regexp"
	"slices"
	"strconv"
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

	mu          sync.RWMutex
	hasUsage    bool
	lastTokens  int
	countedMsgs int
	deltaMsgs   []llm.Message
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
func (c *CompactExtension) SummaryContext(ctx context.Context, text string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	tmpl := strings.TrimRight(c.loadPrompt("compaction-summary", defaultCompactionSummaryPrompt), "\r\n")
	rendered := strings.ReplaceAll(tmpl, "{summary}", strings.TrimSpace(text))
	hooks := c.hooks()
	if hooks == nil {
		return rendered, nil
	}
	res, err := hooks.InvokeContext(ctx, "compact.summary", func(_ context.Context, _ *core.Call) (any, error) {
		return rendered, nil
	}, text)
	if err != nil {
		return "", err
	}
	if s, ok := res.(string); ok {
		return s, nil
	}
	return rendered, nil
}

// Summary formatiert die User-Nachricht nach einer Compaction über
// compaction-summary und den Hook "compact.summary".
func (c *CompactExtension) Summary(text string) string {
	out, err := c.SummaryContext(context.Background(), text)
	if err != nil {
		tmpl := strings.TrimRight(c.loadPrompt("compaction-summary", defaultCompactionSummaryPrompt), "\r\n")
		return strings.ReplaceAll(tmpl, "{summary}", strings.TrimSpace(text))
	}
	return out
}

// Compact fasst die laufende Konversation über das LLM zusammen, baut System-Prompt
// (falls vorhanden) und Summary-Nachricht neu auf und archiviert über agent.Restart.
// Bei Fehler oder Abbruch bleibt die Konversation unverändert.
func (c *CompactExtension) Compact(ctx context.Context, instructions string) error {
	if c == nil || c.Agent == nil || c.Store == nil {
		return errors.New("Agent oder Store darf nicht nil sein")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	wasWorking := !c.Agent.Idle()
	return c.Agent.Work("compact", func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		origMsgs := c.Store.Messages()
		if len(origMsgs) == 0 {
			return nil
		}

		c.Agent.State(ctx, "Compacting")
		defer func() {
			if wasWorking {
				c.Agent.State(context.Background(), "working")
			} else {
				c.Agent.State(context.Background(), "")
			}
		}()

		beforeTokens := c.Size()

		promptText := strings.TrimRight(c.loadPrompt("compaction", defaultCompactionPrompt), "\r\n")
		if trimmedInstr := strings.TrimSpace(instructions); trimmedInstr != "" {
			promptText += "\n\n" + trimmedInstr
		}

		reqMsgs := make([]llm.Message, 0, len(origMsgs)+1)
		reqMsgs = append(reqMsgs, origMsgs...)
		reqMsgs = append(reqMsgs, llm.Message{
			Role:    "user",
			Content: promptText,
		})

		resp, err := c.client().Complete(ctx, llm.Request{
			Messages: reqMsgs,
		})
		if err != nil {
			return err
		}

		c.mu.RLock()
		prevHasUsage := c.hasUsage
		prevLastTokens := c.lastTokens
		prevCountedMsgs := c.countedMsgs
		prevDeltaMsgs := llm.CloneMessages(c.deltaMsgs)
		c.mu.RUnlock()

		compacted := false
		defer func() {
			if !compacted {
				c.mu.Lock()
				c.hasUsage = prevHasUsage
				c.lastTokens = prevLastTokens
				c.countedMsgs = prevCountedMsgs
				c.deltaMsgs = prevDeltaMsgs
				c.mu.Unlock()
			}
		}()

		c.Agent.Count(ctx, resp.Usage)

		summaryRaw := strings.TrimSpace(resp.Message.Text())
		if summaryRaw == "" {
			return errors.New("Compaction lieferte keine Zusammenfassung")
		}

		hasSystem := slices.ContainsFunc(origMsgs, func(m llm.Message) bool {
			return m.Role == "system"
		})

		newMsgs := make([]llm.Message, 0, 2)
		var checksums map[string]string
		if hasSystem {
			sysText, cs, err := c.Agent.BuildSystemPrompt(ctx)
			if err != nil {
				return err
			}
			checksums = cs
			newMsgs = append(newMsgs, llm.Message{
				Role:    "system",
				Content: sysText,
			})
		}

		summaryMsg, err := c.SummaryContext(ctx, summaryRaw)
		if err != nil {
			return err
		}
		newMsgs = append(newMsgs, llm.Message{
			Role:    "user",
			Content: summaryMsg,
		})

		if err := c.Agent.Restart(ctx, newMsgs); err != nil {
			return err
		}
		compacted = true
		if hasSystem {
			_ = c.Store.Update("sections", checksums)
		}
		c.resetUsage()
		if hooks := c.hooks(); hooks != nil {
			_, _ = hooks.InvokeContext(ctx, "compaction.finish", nil, c.Store)
		}

		afterTokens := c.Size()
		c.ui().Write(
			fmt.Sprintf("Context compacted %s to %s tokens\n", core.Number(beforeTokens), core.Number(afterTokens)),
			core.WriteOptions{Color: "muted"},
		)
		return nil
	})
}

func injectAgentMoreMessage(call *core.Call, msg string) {
	if call == nil || strings.TrimSpace(msg) == "" {
		return
	}
	injectedToSink := false
	for _, arg := range call.Args {
		switch target := arg.(type) {
		case *[]string:
			if target != nil {
				*target = append(*target, msg)
				injectedToSink = true
			}
		case func(string):
			if target != nil {
				target(msg)
				injectedToSink = true
			}
		}
	}
	if call.Extras != nil {
		if fn, ok := call.Extras["inject"].(func(string)); ok && fn != nil {
			fn(msg)
			injectedToSink = true
		}
		if dst, ok := call.Extras["messages"].(*[]string); ok && dst != nil {
			*dst = append(*dst, msg)
			injectedToSink = true
		} else if existing, ok := call.Extras["messages"].([]string); ok {
			call.Extras["messages"] = append(existing, msg)
		} else {
			call.Extras["messages"] = []string{msg}
		}
	}
	switch res := call.Result.(type) {
	case []string:
		call.SetResult(append(res, msg))
	case bool:
		call.SetResult(true)
	default:
		if !injectedToSink && !call.HasResult() {
			call.SetResult([]string{msg})
		}
	}
}

func (c *CompactExtension) onAgentMore(call *core.Call) error {
	if call == nil || call.Err != nil {
		return nil
	}
	compact, _ := c.Limits()
	if c.Size() < compact {
		return nil
	}
	ctx := call.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.Compact(ctx, ""); err != nil {
		return fmt.Errorf("automatische Kompaktierung fehlgeschlagen: %w", err)
	}

	hasToolCalls := false
	if len(call.Args) > 1 {
		switch tcs := call.Args[1].(type) {
		case []llm.ToolCall:
			hasToolCalls = len(tcs) > 0
		case bool:
			hasToolCalls = tcs
		}
	}
	if hasToolCalls {
		contPrompt := strings.TrimSpace(c.loadPrompt("compaction-continue", defaultCompactionContinuePrompt))
		injectAgentMoreMessage(call, contPrompt)
	}
	return nil
}

func (c *CompactExtension) onKernelMessage(call *core.Call) error {
	if call == nil || call.Err != nil || len(call.Args) == 0 {
		return nil
	}
	text, _ := call.Args[0].(string)
	if strings.TrimSpace(text) == "" {
		return nil
	}
	msgTokens := c.Estimate([]llm.Message{{Role: "user", Content: text}})
	_, limit := c.Limits()
	if c.Size()+msgTokens < limit {
		return nil
	}

	ctx := call.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if c.Store != nil && len(c.Store.Messages()) > 0 {
		if err := c.Compact(ctx, ""); err != nil {
			return fmt.Errorf("Vorab-Kompaktierung fehlgeschlagen: %w", err)
		}
	}

	if afterSize := c.Size(); afterSize+msgTokens >= limit {
		return fmt.Errorf(
			"Nachricht überschreitet das Kontextlimit (%s + %s >= %s Tokens); bitte Nachricht kürzen oder Limit mit /context <compact> <limit> anpassen",
			core.Number(afterSize),
			core.Number(msgTokens),
			core.Number(limit),
		)
	}
	return nil
}

func parseTokenLimit(raw string) (int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, fmt.Errorf("ungültiger Token-Wert %q", raw)
	}

	mult := 1.0
	numPart := trimmed
	last := trimmed[len(trimmed)-1]
	switch last {
	case 'k', 'K':
		mult = 1000
		numPart = strings.TrimSpace(trimmed[:len(trimmed)-1])
	case 'm', 'M':
		mult = 1000000
		numPart = strings.TrimSpace(trimmed[:len(trimmed)-1])
	}
	if numPart == "" {
		return 0, fmt.Errorf("ungültiger Token-Wert %q", raw)
	}

	val, err := strconv.ParseFloat(numPart, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 {
		return 0, fmt.Errorf("ungültiger Token-Wert %q", raw)
	}
	scaled := math.Round(val * mult)
	if scaled <= 0 || scaled > float64(math.MaxInt) {
		return 0, fmt.Errorf("Token-Wert %q außerhalb des gültigen Bereichs", raw)
	}
	return int(scaled), nil
}

func calcContextPercent(tokens, limit int) int {
	if limit <= 0 || tokens <= 0 {
		return 0
	}
	return (tokens*100 + limit/2) / limit
}

// Breakdown ermittelt die geschätzte Kontext-Aufteilung (einzelne AGENTS.md-Dateien,
// Skills, System prompt, Conversation) absteigend sortiert nach Token-Größe.
func (c *CompactExtension) Breakdown(ctx context.Context) []ContextBreakdownItem {
	if ctx == nil {
		ctx = context.Background()
	}
	cwd := c.currentCwd()
	var items []ContextBreakdownItem

	agentsTokens := 0
	ctxExt := c.contextExt()
	for _, path := range ctxExt.Files(cwd) {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		content := strings.TrimRight(string(raw), "\r\n")
		block := fmt.Sprintf("<file path=\"%s\">\n%s\n</file>", path, content)
		tok := c.Estimate([]llm.Message{{Role: "system", Content: block}})
		agentsTokens += tok
		items = append(items, ContextBreakdownItem{
			Label:  shortenHome(path),
			Tokens: tok,
		})
	}

	skillsTokens := 0
	skillsExt := c.skillsExt()
	if listing := skillsExt.Listing(); strings.TrimSpace(listing) != "" {
		tmpl := strings.TrimRight(skillsExt.loadPromptTemplate(), "\r\n")
		rendered := strings.ReplaceAll(tmpl, "{skills}", listing)
		skillsTokens = c.Estimate([]llm.Message{{Role: "system", Content: agent.FormatSection("skills", rendered)}})
		items = append(items, ContextBreakdownItem{
			Label:  "Skills",
			Tokens: skillsTokens,
		})
	}

	var storedSysMsgs []llm.Message
	var convMsgs []llm.Message
	if c.Store != nil {
		for _, m := range c.Store.Messages() {
			if m.Role == "system" {
				storedSysMsgs = append(storedSysMsgs, m)
			} else {
				convMsgs = append(convMsgs, m)
			}
		}
	}

	sysPromptTokens := 0
	if len(storedSysMsgs) > 0 {
		totalSys := c.Estimate(storedSysMsgs)
		if totalSys > agentsTokens+skillsTokens {
			sysPromptTokens = totalSys - agentsTokens - skillsTokens
		}
	} else {
		var b strings.Builder
		b.WriteString(strings.TrimRight(c.loadPrompt("system", ""), "\r\n"))
		if c.Agent != nil {
			for _, sec := range c.Agent.Sections(ctx) {
				if sec.Name == "context" || sec.Name == "skills" {
					continue
				}
				b.WriteString("\n\n")
				b.WriteString(agent.FormatSection(sec.Name, sec.Text))
			}
		}
		sysPromptTokens = c.Estimate([]llm.Message{{Role: "system", Content: b.String()}})
	}
	items = append(items, ContextBreakdownItem{
		Label:  "System prompt",
		Tokens: sysPromptTokens,
	})

	convTokens := c.Estimate(convMsgs)
	items = append(items, ContextBreakdownItem{
		Label:  "Conversation",
		Tokens: convTokens,
	})

	slices.SortStableFunc(items, func(a, b ContextBreakdownItem) int {
		return cmp.Compare(b.Tokens, a.Tokens)
	})
	return items
}

func (c *CompactExtension) collectReportLines(ctx context.Context) ([]string, error) {
	hooks := c.hooks()
	if hooks == nil {
		return nil, nil
	}
	var lines []string
	res, err := hooks.InvokeContext(ctx, "compact.report", func(_ context.Context, _ *core.Call) (any, error) {
		return &lines, nil
	}, &lines)
	if err != nil {
		return nil, err
	}
	switch extra := res.(type) {
	case []string:
		if len(lines) == 0 && len(extra) > 0 {
			lines = append(lines, extra...)
		}
	case string:
		if strings.TrimSpace(extra) != "" && len(lines) == 0 {
			lines = append(lines, strings.Split(strings.TrimRight(extra, "\r\n"), "\n")...)
		}
	}
	return lines, nil
}

func (c *CompactExtension) runCompactCommand(ctx context.Context, args string) (int, error) {
	if c != nil && c.Agent != nil && c.Store != nil && len(c.Store.Messages()) == 0 {
		c.ui().Write("Nothing to compact\n", core.WriteOptions{Color: "muted"})
		return 0, nil
	}
	var instructions string
	if raw, ok := core.CommandArgsFromContext(ctx); ok {
		instructions = strings.TrimSpace(strings.Join(raw, " "))
	} else {
		instructions = strings.TrimSpace(args)
	}
	if err := c.Compact(ctx, instructions); err != nil {
		return 1, err
	}
	return 0, nil
}

func (c *CompactExtension) runContextCommand(ctx context.Context, args string) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ui := c.ui()
	fields := commandFieldArgs(ctx, args)

	if len(fields) == 2 {
		compactVal, err := parseTokenLimit(fields[0])
		if err != nil {
			return 1, err
		}
		limitVal, err := parseTokenLimit(fields[1])
		if err != nil {
			return 1, err
		}
		if compactVal >= limitVal {
			return 1, fmt.Errorf("compact (%s) muss kleiner als limit (%s) sein", fields[0], fields[1])
		}

		cfg := c.config()
		if cfg == nil {
			return 1, errors.New("keine Konfiguration verfügbar")
		}
		if err := cfg.Save(map[string]any{
			"context": map[string]any{
				"compact": compactVal,
				"limit":   limitVal,
			},
		}, true); err != nil {
			return 1, err
		}

		compactStr := core.Number(compactVal)
		limitStr := core.Number(limitVal)
		ui.Write(fmt.Sprintf("Context limits: compacts at %s · limit %s\n", compactStr, limitStr), core.WriteOptions{})

		noteText := fmt.Sprintf("compacts at %s, limit %s", compactStr, limitStr)
		if c.Agent != nil {
			_ = c.Agent.Note(ctx, "context", noteText)
		} else if hooks := c.hooks(); hooks != nil {
			_, _ = hooks.InvokeContext(ctx, "agent.note", nil, "context", noteText)
		}
		return 0, nil
	}

	if len(fields) != 0 {
		return 1, errors.New("Verwendung: /context [<compact at> <limit>]")
	}

	used := c.Size()
	compact, limit := c.Limits()
	ui.Write(
		fmt.Sprintf("%s used · compacts at %s · limit %s\n", core.Number(used), core.Number(compact), core.Number(limit)),
		core.WriteOptions{},
	)

	items := c.Breakdown(ctx)
	ui.Write("Estimated context window breakdown:\n", core.WriteOptions{})
	for _, item := range items {
		pct := calcContextPercent(item.Tokens, limit)
		ui.Write(
			fmt.Sprintf("  %3d%% ~%s  %s\n", pct, core.Number(item.Tokens), core.SanitizeTerminalText(item.Label)),
			core.WriteOptions{},
		)
	}

	reportLines, err := c.collectReportLines(ctx)
	if err != nil {
		return 1, err
	}
	if len(reportLines) > 0 {
		ui.Write("\n", core.WriteOptions{})
		for _, line := range reportLines {
			ui.Write(core.SanitizeTerminalText(strings.TrimRight(line, "\r\n"))+"\n", core.WriteOptions{})
		}
	}
	return 0, nil
}

func (c *CompactExtension) compactCommand() core.Command {
	return core.Command{
		Name:        "compact",
		Description: "Kompaktiert den Konversationsverlauf ([what to keep])",
		Run:         c.runCompactCommand,
	}
}

func (c *CompactExtension) contextCommand() core.Command {
	return core.Command{
		Name:        "context",
		Description: "Zeigt Kontextnutzung und Breakdown oder setzt Limits (<compact> <limit>)",
		Run:         c.runContextCommand,
	}
}

func (c *CompactExtension) onStatuslineItems(call *core.Call) error {
	appendStatuslineItem(call, Item{
		Title: "context",
		Text:  c.StatusItem(),
	})
	return nil
}

// RegisterHooks registriert alle Lebenszyklus-, Auto-Compaction- und Statusline-Hooks.
func (c *CompactExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.After("agent.count", 0, c.onAgentCount)
	hooks.After("agent.keep", 0, c.onAgentKeep)
	for _, name := range []string{
		"chat.start",
		"chat.new",
		"agent.restart",
		"compaction.finish",
	} {
		hooks.After(name, 0, c.onResetUsage)
	}
	hooks.After("agent.more", -1, c.onAgentMore)
	hooks.Before("kernel.message", 0, c.onKernelMessage)
	hooks.After("statusline", -3, c.onStatusline)
	hooks.After("statusline.items", -3, c.onStatuslineItems)
}

// RegisterCommands registriert /compact und /context in cmds.
func (c *CompactExtension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(c.compactCommand())
	cmds.Register(c.contextCommand())
}

// Register registriert Hooks und Commands der CompactExtension.
func (c *CompactExtension) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	c.RegisterHooks(hooks)
	c.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte compact-Plugin für die PluginRegistry.
func (c *CompactExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "compact",
		Meta: core.PluginMeta{
			Description: "Kontext-Kompaktierung (/compact, /context), Token-Schätzung und Auto-Compaction",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After("agent.count", 0, c.onAgentCount)
			reg.After("agent.keep", 0, c.onAgentKeep)
			for _, name := range []string{
				"chat.start",
				"chat.new",
				"agent.restart",
				"compaction.finish",
			} {
				reg.After(name, 0, c.onResetUsage)
			}
			reg.After("agent.more", -1, c.onAgentMore)
			reg.Before("kernel.message", 0, c.onKernelMessage)
			reg.After("statusline", -3, c.onStatusline)
			reg.After("statusline.items", -3, c.onStatuslineItems)
			reg.RegisterCommand(c.compactCommand())
			reg.RegisterCommand(c.contextCommand())
		},
	}
}
