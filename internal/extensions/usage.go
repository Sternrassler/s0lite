package extensions

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/usage"
)

type persistedUsage struct {
	InputTokens      int64  `json:"input_tokens"`
	OutputTokens     int64  `json:"output_tokens"`
	CacheReadTokens  int64  `json:"cache_read_tokens"`
	CacheWriteTokens int64  `json:"cache_write_tokens"`
	CostUSD          string `json:"cost_usd,omitempty"`
	HasCost          bool   `json:"has_cost,omitempty"`
	UncostedCalls    int    `json:"uncosted_calls,omitempty"`
}

// UsageExtension erfasst Token-Nutzung, Cache-Aktivität, exakte USD-Kosten und
// Provider-Rate-Limits je Chat-Sitzung und stellt 5 Statusline-Items bereit:
// "input", "output", "token_cache", "cost" und "limits" (Order -3).
type UsageExtension struct {
	Config *core.Config
	Hooks  *core.HookRegistry
	Store  *chat.Store
	Now    func() time.Time

	mu                  sync.Mutex
	inputTokens         int64
	outputTokens        int64
	cacheReadTokens     int64
	cacheWriteTokens    int64
	costUSD             usage.Decimal
	hasCost             bool
	uncostedCalls       int
	reviewCostUSD       usage.Decimal
	hasReviewCost       bool
	reviewUncostedCalls int
	limits              *llm.RateLimits
	priceTable          *usage.PriceTable
	priceTableLoaded    bool
}

// NewUsageExtension erzeugt eine konfigurierte UsageExtension.
func NewUsageExtension(cfg *core.Config, hooks *core.HookRegistry, store *chat.Store) *UsageExtension {
	if hooks == nil {
		hooks = core.Hooks
	}
	ext := &UsageExtension{
		Config: cfg,
		Hooks:  hooks,
		Store:  store,
	}
	ext.SyncConfig()
	return ext
}

func (u *UsageExtension) hooks() *core.HookRegistry {
	if u != nil && u.Hooks != nil {
		return u.Hooks
	}
	return core.Hooks
}

func (u *UsageExtension) config() *core.Config {
	if u != nil && u.Config != nil {
		return u.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

func (u *UsageExtension) now() time.Time {
	if u != nil && u.Now != nil {
		return u.Now()
	}
	return time.Now()
}

// SyncConfig lädt die eingebettete Preistabelle inklusive eventueller
// Konfigurations-Overrides unter "pricing".
func (u *UsageExtension) SyncConfig() {
	if u == nil {
		return
	}
	base, err := usage.GetPriceTable()
	if err != nil {
		return
	}
	if cfg := u.config(); cfg != nil {
		if rawPricing, ok := cfg.Get("pricing"); ok && rawPricing != nil {
			if merged, mergeErr := usage.ApplyConfigOverrides(base, rawPricing); mergeErr == nil && merged != nil {
				base = merged
			}
		}
	}
	u.mu.Lock()
	u.priceTable = base
	u.priceTableLoaded = true
	u.mu.Unlock()
}

func (u *UsageExtension) ensurePriceTable() *usage.PriceTable {
	u.mu.Lock()
	loaded := u.priceTableLoaded
	tbl := u.priceTable
	u.mu.Unlock()
	if !loaded {
		u.SyncConfig()
		u.mu.Lock()
		tbl = u.priceTable
		u.mu.Unlock()
	}
	return tbl
}

func isEmptyLLMReply(resp llm.Response) bool {
	return strings.TrimSpace(resp.Message.Text()) == "" && len(resp.Message.ToolCalls) == 0
}

func responseFromAny(v any) (llm.Response, bool) {
	switch r := v.(type) {
	case llm.Response:
		return r, true
	case *llm.Response:
		if r != nil {
			return *r, true
		}
	}
	return llm.Response{}, false
}

func responseFromArgs(args []any) (llm.Response, bool) {
	for _, arg := range args {
		if r, ok := responseFromAny(arg); ok {
			return r, true
		}
	}
	return llm.Response{}, false
}

func requestFromArgs(args []any) (llm.Request, bool) {
	for _, arg := range args {
		switch v := arg.(type) {
		case llm.Request:
			return v, true
		case *llm.Request:
			if v != nil {
				return *v, true
			}
		}
	}
	return llm.Request{}, false
}

// extractUsageResponse vermeidet Doppelzählung durch das Heal-Plugin:
// Wenn heal.Extension im äußeren Call eine leere Antwort (Args[0]) durch das
// Ergebnis eines inneren Retries (Result) ersetzt hat, wurde das innere Resultat
// bereits gezählt; der äußere Call zählt dann nur noch Args[0].
func extractUsageResponse(call *core.Call) (resp llm.Response, ok bool, skipRateLimits bool) {
	if call == nil {
		return llm.Response{}, false, false
	}
	argResp, hasArg := responseFromArgs(call.Args)
	if call.Err != nil {
		if hasArg && hasAnyTokenUsage(argResp.Usage) {
			return argResp, true, false
		}
		return llm.Response{}, false, false
	}
	resResp, hasRes := responseFromAny(call.Result)
	if hasArg && hasRes && isEmptyLLMReply(argResp) && !isEmptyLLMReply(resResp) {
		// Innerer Heal-Retry wurde bereits gezählt und hat die aktuelleren RateLimits gesetzt.
		return argResp, true, resResp.RateLimits != nil
	}
	if hasRes {
		return resResp, true, false
	}
	if hasArg {
		return argResp, true, false
	}
	return llm.Response{}, false, false
}

func (u *UsageExtension) activeSelection() (providerName, modelID string) {
	cfg := u.config()
	if cfg == nil {
		return "", ""
	}
	if v, ok := cfg.Get("provider"); ok {
		if s, ok := v.(string); ok {
			providerName = strings.TrimSpace(s)
		}
	}
	if v, ok := cfg.Get("model"); ok {
		switch val := v.(type) {
		case string:
			modelID = strings.TrimSpace(val)
		case map[string]any:
			if name, ok := val["name"].(string); ok {
				modelID = strings.TrimSpace(name)
			}
		}
	}
	if modelID == "" && providerName != "" {
		if v, ok := cfg.Get("providers", providerName, "model"); ok {
			if s, ok := v.(string); ok {
				modelID = strings.TrimSpace(s)
			}
		}
	}
	return providerName, modelID
}

func hasAnyTokenUsage(tok llm.Usage) bool {
	return tok.PromptTokens > 0 ||
		tok.CompletionTokens > 0 ||
		tok.TotalTokens > 0 ||
		tok.CachedTokens > 0 ||
		tok.CacheWriteTokens > 0 ||
		tok.CacheWriteLongTokens > 0 ||
		tok.ReportedCostUSD != nil
}

func (u *UsageExtension) onLLMComplete(call *core.Call) error {
	if call == nil {
		return nil
	}
	resp, ok, skipRateLimits := extractUsageResponse(call)
	if !ok {
		return nil
	}

	req, hasReq := requestFromArgs(call.Args)
	model := strings.TrimSpace(resp.Model)
	provider := strings.TrimSpace(resp.Provider)
	serviceMode := ""
	if hasReq {
		if model == "" {
			model = strings.TrimSpace(req.Model)
		}
		if provider == "" {
			provider = strings.TrimSpace(req.Provider.Name)
		}
		if req.Body != nil {
			if sm, ok := req.Body["service_mode"].(string); ok && strings.TrimSpace(sm) != "" {
				serviceMode = strings.TrimSpace(sm)
			} else if st, ok := req.Body["service_tier"].(string); ok && strings.TrimSpace(st) != "" {
				serviceMode = strings.TrimSpace(st)
			}
		}
	}
	if provider == "" || model == "" {
		cfgProv, cfgModel := u.activeSelection()
		if provider == "" {
			provider = cfgProv
		}
		if model == "" {
			model = cfgModel
		}
	}

	var (
		costRes  usage.CostResult
		costErr  error
		hasUsage = hasAnyTokenUsage(resp.Usage)
	)
	if hasUsage {
		tbl := u.ensurePriceTable()
		now := u.now()
		onDate, _ := usage.NewDate(now.Year(), int(now.Month()), now.Day())
		uncached := resp.Usage.PromptTokens - resp.Usage.CachedTokens - resp.Usage.CacheWriteTokens - resp.Usage.CacheWriteLongTokens
		if uncached < 0 {
			uncached = 0
		}
		costRes, costErr = usage.ComputeCost(usage.TokenUsage{
			Model:           model,
			InputUncached:   uncached,
			CacheRead:       resp.Usage.CachedTokens,
			CacheWriteShort: resp.Usage.CacheWriteTokens,
			CacheWriteLong:  resp.Usage.CacheWriteLongTokens,
			Output:          resp.Usage.CompletionTokens,
			MaxRequestInput: resp.Usage.PromptTokens,
			ServiceMode:     serviceMode,
			ReportedCostUSD: resp.Usage.ReportedCostUSD,
		}, tbl, onDate)
	}

	var snapshot *persistedUsage
	u.mu.Lock()
	if hasUsage {
		u.inputTokens += int64(resp.Usage.PromptTokens)
		u.outputTokens += int64(resp.Usage.CompletionTokens)
		u.cacheReadTokens += int64(resp.Usage.CachedTokens)
		u.cacheWriteTokens += int64(resp.Usage.CacheWriteTokens + resp.Usage.CacheWriteLongTokens)
		if costErr == nil && costRes.USD != nil {
			u.costUSD = u.costUSD.Add(costRes.USDDec)
			u.hasCost = true
		} else {
			u.uncostedCalls++
		}
		cp := u.snapshotLocked()
		snapshot = &cp
	}
	if resp.RateLimits != nil && !skipRateLimits {
		rl := resp.RateLimits.Clone()
		if strings.TrimSpace(rl.Provider) == "" {
			rl.Provider = provider
		}
		if strings.TrimSpace(rl.Model) == "" {
			rl.Model = model
		}
		u.limits = rl
	}
	store := u.Store
	u.mu.Unlock()

	if snapshot != nil && store != nil {
		_ = store.Update("usage", *snapshot)
	}
	return nil
}

func (u *UsageExtension) snapshotLocked() persistedUsage {
	costStr := ""
	if u.hasCost {
		costStr = u.costUSD.String()
	}
	return persistedUsage{
		InputTokens:      u.inputTokens,
		OutputTokens:     u.outputTokens,
		CacheReadTokens:  u.cacheReadTokens,
		CacheWriteTokens: u.cacheWriteTokens,
		CostUSD:          costStr,
		HasCost:          u.hasCost,
		UncostedCalls:    u.uncostedCalls,
	}
}

func storeFromCall(call *core.Call, fallback *chat.Store) *chat.Store {
	if call != nil {
		for _, arg := range call.Args {
			if st, ok := arg.(*chat.Store); ok && st != nil {
				return st
			}
		}
	}
	return fallback
}

func decodePersistedUsage(raw any) (persistedUsage, bool) {
	if raw == nil {
		return persistedUsage{}, false
	}
	if pu, ok := raw.(persistedUsage); ok {
		return pu, true
	}
	if pu, ok := raw.(*persistedUsage); ok && pu != nil {
		return *pu, true
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return persistedUsage{}, false
	}
	var pu persistedUsage
	if err := json.Unmarshal(encoded, &pu); err != nil {
		return persistedUsage{}, false
	}
	return pu, true
}

func (u *UsageExtension) resetCountersLocked() {
	u.inputTokens = 0
	u.outputTokens = 0
	u.cacheReadTokens = 0
	u.cacheWriteTokens = 0
	u.costUSD = usage.Decimal{}
	u.hasCost = false
	u.uncostedCalls = 0
	u.reviewCostUSD = usage.Decimal{}
	u.hasReviewCost = false
	u.reviewUncostedCalls = 0
}

func (u *UsageExtension) onChatReset(call *core.Call) error {
	st := storeFromCall(call, u.Store)
	u.mu.Lock()
	if st != nil {
		u.Store = st
	}
	u.resetCountersLocked()
	u.mu.Unlock()
	if st != nil {
		_ = st.Update("usage", nil)
	}
	return nil
}

func (u *UsageExtension) onChatStart(call *core.Call) error {
	st := storeFromCall(call, u.Store)
	var restored *persistedUsage
	if st != nil {
		if meta := st.Meta(); meta != nil {
			if pu, ok := decodePersistedUsage(meta["usage"]); ok {
				restored = &pu
			}
		}
	}

	u.mu.Lock()
	if st != nil {
		u.Store = st
	}
	u.resetCountersLocked()
	if restored != nil {
		u.inputTokens = restored.InputTokens
		u.outputTokens = restored.OutputTokens
		u.cacheReadTokens = restored.CacheReadTokens
		u.cacheWriteTokens = restored.CacheWriteTokens
		u.uncostedCalls = restored.UncostedCalls
		if restored.HasCost {
			if dec, ok := usage.ParseDecimal(restored.CostUSD); ok {
				u.costUSD = dec
				u.hasCost = true
			}
		}
	}
	u.mu.Unlock()
	return nil
}

func formatCostText(hasCost bool, costUSD usage.Decimal, uncostedCalls int) string {
	if !hasCost {
		if uncostedCalls > 0 {
			return usage.FormatCostTotal(nil, uncostedCalls)
		}
		return usage.FormatCostTotal(big.NewRat(0, 1), 0)
	}
	return usage.FormatCostTotal(costUSD.Rat(), uncostedCalls)
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isDatedSnapshotTuple(year, month, day string) bool {
	if !isASCIIDigits(year) || !isASCIIDigits(month) || !isASCIIDigits(day) {
		return false
	}
	y, err1 := strconv.Atoi(year)
	m, err2 := strconv.Atoi(month)
	d, err3 := strconv.Atoi(day)
	return err1 == nil && err2 == nil && err3 == nil && y >= 1900 && y <= 2999 && m >= 1 && m <= 12 && d >= 1 && d <= 31
}

func normalizeLimitModelID(model string) string {
	s := strings.ToLower(strings.TrimSpace(model))
	if s == "" {
		return ""
	}
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		s = s[idx+1:]
	}
	// Nur eindeutig erkannte datierte Snapshot-Suffixe (-YYYY-MM-DD oder -YYYYMMDD) abstreifen.
	if len(s) > 11 && s[len(s)-11] == '-' && s[len(s)-6] == '-' && s[len(s)-3] == '-' {
		tail := s[len(s)-10:]
		if isDatedSnapshotTuple(tail[:4], tail[5:7], tail[8:10]) {
			return s[:len(s)-11]
		}
	}
	if len(s) > 9 && s[len(s)-9] == '-' {
		tail := s[len(s)-8:]
		if isDatedSnapshotTuple(tail[:4], tail[4:6], tail[6:8]) {
			return s[:len(s)-9]
		}
	}
	return s
}

func modelsCompatibleForLimits(activeModel, limitModel string) bool {
	a := strings.ToLower(strings.TrimSpace(activeModel))
	b := strings.ToLower(strings.TrimSpace(limitModel))
	if a == "" || b == "" || a == b {
		return true
	}
	return normalizeLimitModelID(a) == normalizeLimitModelID(b)
}

func limitsMatchSelection(rl *llm.RateLimits, activeProv, activeModel string) bool {
	if rl == nil {
		return false
	}
	if ap := strings.TrimSpace(activeProv); ap != "" && strings.TrimSpace(rl.Provider) != "" {
		if !strings.EqualFold(ap, strings.TrimSpace(rl.Provider)) {
			return false
		}
	}
	return modelsCompatibleForLimits(activeModel, rl.Model)
}

func formatRateLimitsItem(rl *llm.RateLimits) string {
	if rl == nil {
		return ""
	}
	var parts []string
	if rl.FiveHour != nil {
		pct := int(math.Round(rl.FiveHour.UsedPercent))
		if pct < 0 {
			pct = 0
		}
		parts = append(parts, fmt.Sprintf("5h:%d%%", pct))
	}
	if rl.Secondary != nil {
		pct := int(math.Round(rl.Secondary.UsedPercent))
		if pct < 0 {
			pct = 0
		}
		label := strings.TrimSpace(rl.SecondaryLabel)
		if label == "" {
			label = strings.TrimSpace(rl.Secondary.Label)
		}
		if label == "" {
			label = "Wk"
		}
		parts = append(parts, fmt.Sprintf("%s:%d%%", label, pct))
	}
	if len(parts) == 0 {
		return ""
	}
	return "⏱ " + strings.Join(parts, " ")
}

func (u *UsageExtension) currentRateLimits() *llm.RateLimits {
	activeProv, activeModel := u.activeSelection()
	if activeProv != "" {
		var provArg llm.Provider
		if cfg := u.config(); cfg != nil {
			if p, ok := llm.ProviderFromConfig(cfg, activeProv); ok {
				provArg = p
			} else {
				provArg = llm.Provider{Name: activeProv}
			}
		} else {
			provArg = llm.Provider{Name: activeProv}
		}
		handled := false
		if res, err := u.hooks().Invoke("llm.rate_limits", nil, provArg, activeModel, &handled); err == nil {
			if rl, ok := res.(*llm.RateLimits); ok && rl != nil && limitsMatchSelection(rl, activeProv, activeModel) {
				u.mu.Lock()
				u.limits = rl.Clone()
				u.mu.Unlock()
			} else if handled {
				u.mu.Lock()
				u.limits = nil
				u.mu.Unlock()
			}
		}
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	if !limitsMatchSelection(u.limits, activeProv, activeModel) {
		return nil
	}
	return u.limits.Clone()
}

func (u *UsageExtension) onStatuslineItems(call *core.Call) error {
	u.mu.Lock()
	inTok := u.inputTokens
	outTok := u.outputTokens
	cacheRead := u.cacheReadTokens
	cacheWrite := u.cacheWriteTokens
	costText := formatCostText(u.hasCost, u.costUSD, u.uncostedCalls)
	if u.hasReviewCost || u.reviewUncostedCalls > 0 {
		costText += "/" + formatCostText(u.hasReviewCost, u.reviewCostUSD, u.reviewUncostedCalls)
	}
	u.mu.Unlock()

	cacheText := "⟲ " + core.Number(cacheRead)
	if cacheWrite > 0 {
		cacheText += "+" + core.Number(cacheWrite)
	}
	if inTok > 0 {
		pct := (cacheRead*100 + inTok/2) / inTok
		cacheText += fmt.Sprintf(" (%d%%)", pct)
	}

	limitsText := formatRateLimitsItem(u.currentRateLimits())

	appendStatuslineItem(call, Item{Title: "input", Text: "↓ " + core.Number(inTok)})
	appendStatuslineItem(call, Item{Title: "output", Text: "↑ " + core.Number(outTok)})
	appendStatuslineItem(call, Item{Title: "token_cache", Text: cacheText})
	appendStatuslineItem(call, Item{Title: "cost", Text: "¤ " + costText})
	appendStatuslineItem(call, Item{Title: "limits", Text: limitsText})
	return nil
}

// RegisterHooks registriert llm.complete, Chat-Lifecycle-Hooks und statusline.items (Order -3).
func (u *UsageExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.After("llm.complete", 10, u.onLLMComplete)
	hooks.After("review.usage", 0, u.onReviewUsage)
	hooks.After("chat.start", 0, u.onChatStart)
	hooks.After("chat.new", 0, u.onChatReset)
	hooks.After("chat.reset", 0, u.onChatReset)
	hooks.After("statusline.items", -3, u.onStatuslineItems)
}

// Plugin liefert das gebündelte usage-Plugin für die PluginRegistry.
func (u *UsageExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "usage",
		Meta: core.PluginMeta{
			Description: "Token-, Cache-, USD-Kosten- und Rate-Limit-Anzeige für die Statuszeile",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After("llm.complete", 10, u.onLLMComplete)
			reg.After("review.usage", 0, u.onReviewUsage)
			reg.After("chat.start", 0, u.onChatStart)
			reg.After("chat.new", 0, u.onChatReset)
			reg.After("chat.reset", 0, u.onChatReset)
			reg.After("statusline.items", -3, u.onStatuslineItems)
		},
	}
}

func (u *UsageExtension) onReviewUsage(call *core.Call) error {
	if call == nil || len(call.Args) < 3 {
		return nil
	}
	model, _ := call.Args[1].(string)
	tok, ok := call.Args[2].(llm.Usage)
	if !ok || !hasAnyTokenUsage(tok) {
		return nil
	}
	tbl := u.ensurePriceTable()
	now := u.now()
	onDate, _ := usage.NewDate(now.Year(), int(now.Month()), now.Day())
	uncached := tok.PromptTokens - tok.CachedTokens - tok.CacheWriteTokens - tok.CacheWriteLongTokens
	if uncached < 0 {
		uncached = 0
	}
	costRes, costErr := usage.ComputeCost(usage.TokenUsage{
		Model:           strings.TrimSpace(model),
		InputUncached:   uncached,
		CacheRead:       tok.CachedTokens,
		CacheWriteShort: tok.CacheWriteTokens,
		CacheWriteLong:  tok.CacheWriteLongTokens,
		Output:          tok.CompletionTokens,
		MaxRequestInput: tok.PromptTokens,
		ReportedCostUSD: tok.ReportedCostUSD,
	}, tbl, onDate)

	u.mu.Lock()
	if costErr == nil && costRes.USD != nil {
		u.reviewCostUSD = u.reviewCostUSD.Add(costRes.USDDec)
		u.hasReviewCost = true
	} else {
		u.reviewUncostedCalls++
	}
	u.mu.Unlock()
	return nil
}
