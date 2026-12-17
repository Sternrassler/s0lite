package extensions

import (
	"fmt"
	"strings"
	"sync"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

// CacheStats beschreibt die erfasste Prompt-Cache-Statistik ab dem 2. Request.
type CacheStats struct {
	Requests    int `json:"requests"`
	Known       int `json:"known"`
	Cached      int `json:"cached"`
	Last        int `json:"last"`
	LastKnown   int `json:"last_known"`
	LastPercent int `json:"last_percent"`
	Percent     int `json:"percent"`
}

// CacheExtension verfolgt Prompt-Cache-Treffer über den Hook llm.complete ab dem 2. Request,
// setzt bei neuem Chat bzw. Compaction zurück (nicht bei Modellwechsel) und liefert
// Daten für /context sowie optional die Statusline ("↺ <pct>%", Standard: off).
type CacheExtension struct {
	Config           *core.Config
	Hooks            *core.HookRegistry
	ShowInStatusline bool

	mu          sync.RWMutex
	requests    int
	known       int
	cached      int
	last        int
	lastKnown   int
	lastPercent int
}

// NewCacheExtension erzeugt eine konfigurierte CacheExtension.
func NewCacheExtension(cfg *core.Config, hooks *core.HookRegistry) *CacheExtension {
	if hooks == nil {
		hooks = core.Hooks
	}
	return &CacheExtension{
		Config: cfg,
		Hooks:  hooks,
	}
}

func (c *CacheExtension) config() *core.Config {
	if c != nil && c.Config != nil {
		return c.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

func calcCachePercent(cached, known int) int {
	if known <= 0 || cached <= 0 {
		return 0
	}
	pct := (cached*100 + known/2) / known
	if pct > 100 {
		return 100
	}
	return pct
}

// Record erfasst Usage eines abgeschlossenen LLM-Requests.
// Das Tracking von known, cached und last greift ab dem 2. Request.
func (c *CacheExtension) Record(usage llm.Usage) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests++
	if c.requests < 2 {
		return
	}
	c.known += usage.PromptTokens
	c.cached += usage.CachedTokens
	c.last = usage.CachedTokens
	c.lastKnown = usage.PromptTokens
	c.lastPercent = calcCachePercent(usage.CachedTokens, usage.PromptTokens)
}

// Reset setzt alle Cache-Zähler zurück (für neuen Chat oder Compaction).
func (c *CacheExtension) Reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = 0
	c.known = 0
	c.cached = 0
	c.last = 0
	c.lastKnown = 0
	c.lastPercent = 0
}

// Stats liefert einen Snapshot der aktuellen Cache-Statistik.
func (c *CacheExtension) Stats() CacheStats {
	if c == nil {
		return CacheStats{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return CacheStats{
		Requests:    c.requests,
		Known:       c.known,
		Cached:      c.cached,
		Last:        c.last,
		LastKnown:   c.lastKnown,
		LastPercent: c.lastPercent,
		Percent:     calcCachePercent(c.cached, c.known),
	}
}

func (c *CacheExtension) statuslineEnabled() bool {
	if c == nil {
		return false
	}
	if c.ShowInStatusline {
		return true
	}
	cfg := c.config()
	if cfg == nil {
		return false
	}
	if v, ok := cfg.Get("statusline", "cache"); ok {
		if b, ok := v.(bool); ok {
			return b
		}
	}
	if v, ok := cfg.Get("cache", "statusline"); ok {
		if b, ok := v.(bool); ok {
			return b
		}
	}
	if v, ok := cfg.Get("statusline"); ok {
		switch items := v.(type) {
		case []any:
			for _, item := range items {
				if s, ok := item.(string); ok && strings.EqualFold(strings.TrimSpace(s), "cache") {
					return true
				}
			}
		case []string:
			for _, item := range items {
				if strings.EqualFold(strings.TrimSpace(item), "cache") {
					return true
				}
			}
		}
	}
	return false
}

// StatusItem liefert "↺ <pct>%" wenn das Statusline-Item aktiviert ist und Daten vorliegen,
// ansonsten "" (Standard: off).
func (c *CacheExtension) StatusItem() string {
	if !c.statuslineEnabled() {
		return ""
	}
	st := c.Stats()
	if st.Known <= 0 {
		return ""
	}
	return fmt.Sprintf("↺ %d%%", st.Percent)
}

func extractUsageFromCall(call *core.Call) (llm.Usage, bool) {
	if call == nil {
		return llm.Usage{}, false
	}
	switch r := call.Result.(type) {
	case llm.Response:
		return r.Usage, true
	case *llm.Response:
		if r != nil {
			return r.Usage, true
		}
	case llm.Usage:
		return r, true
	}
	for _, arg := range call.Args {
		switch a := arg.(type) {
		case llm.Response:
			return a.Usage, true
		case *llm.Response:
			if a != nil {
				return a.Usage, true
			}
		case llm.Usage:
			return a, true
		}
	}
	return llm.Usage{}, false
}

func (c *CacheExtension) onLLMComplete(call *core.Call) error {
	if call == nil || call.Err != nil {
		return nil
	}
	if usage, ok := extractUsageFromCall(call); ok {
		c.Record(usage)
	}
	return nil
}

func (c *CacheExtension) onReset(_ *core.Call) error {
	c.Reset()
	return nil
}

func (c *CacheExtension) onCompactReport(call *core.Call) error {
	if call == nil {
		return nil
	}
	st := c.Stats()
	if st.Known <= 0 {
		return nil
	}
	lines := []string{
		"Prompt cache hits, of the tokens the provider had seen before:",
		fmt.Sprintf("  Last request  %d%% %s of %s", st.LastPercent, core.Number(st.Last), core.Number(st.LastKnown)),
		fmt.Sprintf("  Conversation  %d%% %s of %s", st.Percent, core.Number(st.Cached), core.Number(st.Known)),
	}
	appendedToSink := false
	for _, arg := range call.Args {
		if dst, ok := arg.(*[]string); ok && dst != nil {
			*dst = append(*dst, lines...)
			appendedToSink = true
		}
	}
	if !appendedToSink {
		switch res := call.Result.(type) {
		case *[]string:
			if res != nil {
				*res = append(*res, lines...)
			}
		case []string:
			call.SetResult(append(res, lines...))
		case string:
			joined := strings.Join(lines, "\n")
			if strings.TrimSpace(res) == "" {
				call.SetResult(joined)
			} else {
				call.SetResult(strings.TrimRight(res, "\r\n") + "\n\n" + joined)
			}
		default:
			if !call.HasResult() {
				call.SetResult(lines)
			}
		}
	}
	return nil
}

func (c *CacheExtension) onStatusline(call *core.Call) error {
	if call == nil {
		return nil
	}
	item := c.StatusItem()
	if call.Extras != nil {
		if item != "" {
			call.Extras["cache"] = item
		} else {
			delete(call.Extras, "cache")
		}
	}
	if len(call.Args) > 0 {
		if m, ok := call.Args[0].(map[string]string); ok && m != nil {
			if item != "" {
				m["cache"] = item
			} else {
				delete(m, "cache")
			}
		}
	}
	switch res := call.Result.(type) {
	case map[string]string:
		if res != nil {
			if item != "" {
				res["cache"] = item
			} else {
				delete(res, "cache")
			}
		}
	case []string:
		if item != "" {
			call.SetResult(append(res, item))
		}
	default:
		if !call.HasResult() && item != "" {
			call.SetResult(item)
		}
	}
	return nil
}

func (c *CacheExtension) onContextInfo(call *core.Call) error {
	if call == nil {
		return nil
	}
	st := c.Stats()
	if call.Extras != nil {
		call.Extras["cache"] = st
	}
	if len(call.Args) > 0 {
		if m, ok := call.Args[0].(map[string]any); ok && m != nil {
			m["cache"] = st
		}
	}
	if !call.HasResult() {
		call.SetResult(st)
	}
	return nil
}

func (c *CacheExtension) onStatuslineItems(call *core.Call) error {
	st := c.Stats()
	text := ""
	if st.Known > 0 {
		text = fmt.Sprintf("↺ %d%%", st.Percent)
	}
	appendStatuslineItem(call, Item{
		Title: "cache",
		Text:  text,
		Off:   !c.statuslineEnabled(),
	})
	return nil
}

// RegisterHooks registriert die Hooks llm.complete, Reset-Hooks (Chat/Compaction),
// statusline, statusline.items und context.info.
func (c *CacheExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.After("llm.complete", 10, c.onLLMComplete)
	for _, name := range []string{
		"chat.start",
		"chat.new",
		"chat.reset",
		"compaction.finish",
		"compaction.after",
		"agent.compact",
	} {
		hooks.After(name, 0, c.onReset)
	}
	hooks.After("statusline", 0, c.onStatusline)
	hooks.After("statusline.items", -1, c.onStatuslineItems)
	hooks.After("context.info", 0, c.onContextInfo)
	hooks.After("compact.report", 0, c.onCompactReport)
}

// Plugin liefert das gebündelte cache-Plugin für die PluginRegistry.
func (c *CacheExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "cache",
		Meta: core.PluginMeta{
			Description: "Prompt-Cache-Tracking für /context und Statusline",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After("llm.complete", 10, c.onLLMComplete)
			for _, name := range []string{
				"chat.start",
				"chat.new",
				"chat.reset",
				"compaction.finish",
				"compaction.after",
				"agent.compact",
			} {
				reg.After(name, 0, c.onReset)
			}
			reg.After("statusline", 0, c.onStatusline)
			reg.After("statusline.items", -1, c.onStatuslineItems)
			reg.After("context.info", 0, c.onContextInfo)
			reg.After("compact.report", 0, c.onCompactReport)
		},
	}
}
