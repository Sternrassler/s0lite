package kimi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/internal/auth"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

const (
	defaultUsageTTL     = 60 * time.Second
	usageFetchTimeout   = 5 * time.Second
	maxUsageResponseLen = 1024 * 1024
)

type usageCacheEntry struct {
	limits          *llm.RateLimits
	fetchedAt       time.Time
	lastAttempt     time.Time
	inFlight        bool
	targetURL       string
	authFingerprint string
}

type flexFloat struct {
	val   float64
	valid bool
}

func (f *flexFloat) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return nil
		}
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return nil
		}
		f.val = v
		f.valid = true
		return nil
	}
	v, err := strconv.ParseFloat(trimmed, 64)
	if err != nil {
		return nil
	}
	f.val = v
	f.valid = true
	return nil
}

func (a *kimiAdapter) usageTTL() time.Duration {
	if a != nil && a.UsageTTL > 0 {
		return a.UsageTTL
	}
	return defaultUsageTTL
}

func usageCacheKey(providerName, model string) string {
	return strings.ToLower(strings.TrimSpace(providerName)) + "\x00" + strings.ToLower(strings.TrimSpace(model))
}

func (a *kimiAdapter) resolveProvider(name string) llm.Provider {
	cfg := a.config()
	if cfg != nil && strings.TrimSpace(name) != "" {
		if prov, ok := llm.ProviderFromConfig(cfg, name); ok {
			return prov
		}
	}
	p := preset()
	if strings.TrimSpace(name) != "" {
		p.Name = strings.TrimSpace(name)
	}
	return p
}

func (a *kimiAdapter) hasExplicitAPIKey(prov llm.Provider, cfg *core.Config) bool {
	keyExpr := strings.TrimSpace(prov.EffectiveKey())
	if keyExpr == "" {
		return false
	}
	if after, ok := strings.CutPrefix(keyExpr, "$"); ok {
		envName := strings.TrimSpace(after)
		return envName != "" && auth.ReadEnvKey(cfg, envName) != ""
	}
	return true
}

func (a *kimiAdapter) resolveUsagesURL(prov llm.Provider) (*url.URL, bool) {
	if a != nil && strings.TrimSpace(a.UsagesURL) != "" {
		u, err := url.Parse(strings.TrimSpace(a.UsagesURL))
		if err != nil || u == nil || u.Scheme == "" || u.Host == "" {
			return nil, false
		}
		return u, true
	}
	base := strings.TrimSpace(prov.URL)
	if base == "" {
		base = DefaultURL
	}
	raw := strings.TrimRight(base, "/") + "/usages"
	u, err := url.Parse(raw)
	if err != nil || auth.ValidateOAuthTargetURL(u, isKimiAPIURL, "Kimi", "*.kimi.com, *.moonshot.ai oder *.moonshot.cn") != nil {
		return nil, false
	}
	return u, true
}

func (a *kimiAdapter) canFetchUsages(prov llm.Provider, cfg *core.Config) (*url.URL, bool) {
	u, ok := a.resolveUsagesURL(prov)
	if !ok {
		return nil, false
	}
	toks := auth.ReadEnvTokens(cfg, tokenSpec)
	switch auth.EffectiveAuthMode(prov.Name, prov.Extras, cfg) {
	case authModeOAuth:
		if toks.AccessToken == "" && toks.RefreshToken == "" {
			return nil, false
		}
		return u, true
	case authModeAPIKey, "apikey", "api_key":
		return nil, false
	}
	if a.hasExplicitAPIKey(prov, cfg) {
		return nil, false
	}
	if _, _, hasHdr := llm.ResolveProviderAuthHeader(cfg, prov.Headers, "authorization"); hasHdr {
		return nil, false
	}
	if toks.AccessToken == "" && toks.RefreshToken == "" {
		return nil, false
	}
	if a.UsagesURL == "" && !isKimiAPIURL(u) {
		return nil, false
	}
	return u, true
}

func (a *kimiAdapter) usageAuthContext(prov llm.Provider, cfg *core.Config) (*url.URL, string, bool) {
	targetURL, ok := a.canFetchUsages(prov, cfg)
	if !ok || targetURL == nil {
		return nil, "", false
	}
	toks := auth.ReadEnvTokens(cfg, tokenSpec)
	sum := sha256.Sum256([]byte(
		auth.EffectiveAuthMode(prov.Name, prov.Extras, cfg) + "\x00" +
			targetURL.String() + "\x00" +
			toks.AccessToken + "\x00" +
			toks.RefreshToken,
	))
	return targetURL, hex.EncodeToString(sum[:]), true
}

func (a *kimiAdapter) invalidateUsageCache(providerName string) {
	prefix := strings.ToLower(strings.TrimSpace(providerName)) + "\x00"
	a.usageMu.Lock()
	defer a.usageMu.Unlock()
	for k := range a.usageCache {
		if strings.HasPrefix(k, prefix) {
			delete(a.usageCache, k)
		}
	}
}

func (a *kimiAdapter) onLLMComplete(call *core.Call) error {
	if call == nil || call.Err != nil {
		return nil
	}
	resp, ok := call.Result.(llm.Response)
	if !ok {
		return nil
	}
	if !strings.EqualFold(strings.TrimSpace(resp.Provider), PresetName) {
		return nil
	}
	prov := a.resolveProvider(resp.Provider)
	if len(call.Args) > 1 {
		if req, ok := call.Args[1].(llm.Request); ok && strings.EqualFold(strings.TrimSpace(req.Provider.Name), PresetName) {
			prov = req.Provider
		}
	}
	if cached := a.cachedRateLimits(prov, resp.Model, a.config()); cached != nil && resp.RateLimits == nil {
		resp.RateLimits = cached
		call.SetResult(resp)
	}
	a.triggerUsageRefresh(prov, resp.Model)
	return nil
}

func (a *kimiAdapter) onRateLimits(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	var prov llm.Provider
	switch v := call.Args[0].(type) {
	case llm.Provider:
		prov = v
	case string:
		prov = a.resolveProvider(v)
	default:
		return nil
	}
	if !strings.EqualFold(strings.TrimSpace(prov.Name), PresetName) {
		return nil
	}
	if len(call.Args) > 2 {
		if handled, ok := call.Args[2].(*bool); ok && handled != nil {
			*handled = true
		}
	}
	model := ""
	if len(call.Args) > 1 {
		model, _ = call.Args[1].(string)
	}
	if cached := a.cachedRateLimits(prov, model, a.config()); cached != nil {
		call.SetResult(cached)
	}
	a.triggerUsageRefresh(prov, model)
	return nil
}

func (a *kimiAdapter) cachedRateLimits(prov llm.Provider, model string, cfg *core.Config) *llm.RateLimits {
	targetURL, fp, ok := a.usageAuthContext(prov, cfg)
	if !ok {
		a.invalidateUsageCache(prov.Name)
		return nil
	}
	key := usageCacheKey(prov.Name, model)

	a.usageMu.Lock()
	defer a.usageMu.Unlock()
	if a.usageCache == nil {
		return nil
	}
	entry := a.usageCache[key]
	if entry == nil || entry.limits == nil {
		return nil
	}
	// Bei unverändertem Auth-Kontext und Endpunkt gilt stale-while-revalidate:
	// Abgelaufene Werte bleiben sichtbar, bis der asynchrone Refresh abgeschlossen ist.
	if entry.authFingerprint != fp || entry.targetURL != targetURL.String() {
		delete(a.usageCache, key)
		return nil
	}
	cp := entry.limits.Clone()
	if strings.TrimSpace(cp.Provider) == "" && strings.TrimSpace(prov.Name) != "" {
		cp.Provider = prov.Name
	}
	if strings.TrimSpace(cp.Model) == "" && strings.TrimSpace(model) != "" {
		cp.Model = model
		if cp.Evidence != nil && strings.TrimSpace(cp.Evidence.Model) == "" {
			cp.Evidence.Model = model
		}
	}
	return cp
}

func (a *kimiAdapter) triggerUsageRefresh(prov llm.Provider, model string) {
	cfg := a.config()
	targetURL, fp, ok := a.usageAuthContext(prov, cfg)
	if !ok {
		a.invalidateUsageCache(prov.Name)
		return
	}

	now := core.Now(a.Now)
	ttl := a.usageTTL()
	key := usageCacheKey(prov.Name, model)
	targetURLStr := targetURL.String()

	a.usageMu.Lock()
	if a.usageCache == nil {
		a.usageCache = make(map[string]*usageCacheEntry)
	}
	entry := a.usageCache[key]
	if entry == nil {
		entry = &usageCacheEntry{}
		a.usageCache[key] = entry
	}
	sameContext := entry.authFingerprint == fp && entry.targetURL == targetURLStr
	fresh := sameContext && !entry.fetchedAt.IsZero() && now.Sub(entry.fetchedAt) < ttl
	attemptedRecently := sameContext && !entry.lastAttempt.IsZero() && now.Sub(entry.lastAttempt) < ttl
	if fresh || attemptedRecently || entry.inFlight {
		a.usageMu.Unlock()
		return
	}
	entry.inFlight = true
	entry.lastAttempt = now
	entry.targetURL = targetURLStr
	entry.authFingerprint = fp
	a.usageMu.Unlock()

	go func() {
		defer func() {
			a.usageMu.Lock()
			if cur := a.usageCache[key]; cur != nil {
				cur.inFlight = false
			}
			a.usageMu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), usageFetchTimeout)
		defer cancel()
		limits, err := a.fetchUsages(ctx, cfg, targetURL, prov.Name, model)
		if err != nil || limits == nil {
			return
		}
		curCfg := a.config()
		curURL, curFP, curOK := a.usageAuthContext(prov, curCfg)
		if !curOK || curFP != fp || curURL.String() != targetURLStr {
			return
		}
		fetchedAt := core.Now(a.Now)
		provForHash := prov
		if strings.TrimSpace(provForHash.URL) == "" {
			provForHash.URL = DefaultURL
		}
		provForHash.Normalize()
		toks := auth.ReadEnvTokens(curCfg, tokenSpec)
		authHash := llm.BuildProviderEnvOAuthContextHash(provForHash, toks.AccessToken, toks.RefreshToken)
		stored := limits.Clone()
		stored.PopulateEvidence(
			fetchedAt,
			llm.DefaultRateLimitMaxAgeSeconds,
			"kimi-usages",
			targetURLStr,
			authHash,
			model,
		)
		a.usageMu.Lock()
		if a.usageCache == nil {
			a.usageCache = make(map[string]*usageCacheEntry)
		}
		cur := a.usageCache[key]
		if cur == nil {
			cur = &usageCacheEntry{}
			a.usageCache[key] = cur
		}
		cur.limits = stored
		cur.fetchedAt = fetchedAt
		cur.targetURL = targetURLStr
		cur.authFingerprint = fp
		a.usageMu.Unlock()
	}()
}

func (a *kimiAdapter) usageHTTPClient(initialURL *url.URL) *http.Client {
	var customHTTP *http.Client
	if a != nil {
		customHTTP = a.HTTPClient
	}
	base := auth.DefaultHTTPClient(30*time.Second, customHTTP)
	cloned := *base
	prevCheck := base.CheckRedirect
	enforceOAuthHosts := a == nil || strings.TrimSpace(a.UsagesURL) == ""

	cloned.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if prevCheck != nil {
			if err := prevCheck(req, via); err != nil {
				return err
			}
		}
		if len(via) >= 10 {
			return errors.New("zu viele Redirects beim /usages-Abruf")
		}
		if req == nil || req.URL == nil {
			return errors.New("ungültiges Redirect-Ziel")
		}
		if initialURL != nil {
			if !strings.EqualFold(req.URL.Host, initialURL.Host) {
				return errors.New("Cross-Host-Redirect beim /usages-Abruf abgelehnt")
			}
			if strings.EqualFold(initialURL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
				return errors.New("Schema-Downgrade beim /usages-Abruf abgelehnt")
			}
		}
		if enforceOAuthHosts {
			if err := auth.ValidateOAuthTargetURL(req.URL, isKimiAPIURL, "Kimi", "*.kimi.com, *.moonshot.ai oder *.moonshot.cn"); err != nil {
				return err
			}
		}
		return nil
	}
	return &cloned
}

func (a *kimiAdapter) fetchUsages(ctx context.Context, cfg *core.Config, targetURL *url.URL, providerName, model string) (*llm.RateLimits, error) {
	if targetURL == nil {
		return nil, nil
	}
	if a.UsagesURL == "" {
		if err := auth.ValidateOAuthTargetURL(targetURL, isKimiAPIURL, "Kimi", "*.kimi.com, *.moonshot.ai oder *.moonshot.cn"); err != nil {
			return nil, err
		}
	}
	token, err := a.ensureFreshToken(ctx, cfg)
	if err != nil || strings.TrimSpace(token) == "" {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "kimi-code-statusline")

	resp, err := a.usageHTTPClient(targetURL).Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 {
		return nil, nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxUsageResponseLen))
	if err != nil {
		return nil, err
	}
	return parseKimiUsages(raw, providerName, model), nil
}

func parseKimiReset(raw string) int64 {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0
	}
	if n, err := strconv.ParseInt(trimmed, 10, 64); err == nil && n > 0 {
		return n
	}
	if t, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return t.Unix()
	}
	if t, err := time.Parse(time.RFC3339, trimmed); err == nil {
		return t.Unix()
	}
	return 0
}

func parseKimiUsages(raw []byte, providerName, model string) *llm.RateLimits {
	var data struct {
		Limits []struct {
			Window struct {
				Duration int    `json:"duration"`
				TimeUnit string `json:"timeUnit"`
			} `json:"window"`
			Detail struct {
				Limit     flexFloat `json:"limit"`
				Used      flexFloat `json:"used"`
				ResetTime string    `json:"resetTime"`
			} `json:"detail"`
		} `json:"limits"`
		Usages struct {
			Limit5h *struct {
				UsedRatio *flexFloat `json:"used_ratio"`
				ResetTime string     `json:"reset_time"`
			} `json:"limit_5h"`
			LimitMonthTotal *struct {
				UsedRatio *flexFloat `json:"used_ratio"`
				Used      *flexFloat `json:"used"`
				Limit     *flexFloat `json:"limit"`
				ResetTime string     `json:"reset_time"`
			} `json:"limit_month_total"`
		} `json:"usages"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil
	}

	var fiveHour *llm.RateLimitWindow
	for _, item := range data.Limits {
		if item.Window.Duration == 300 && item.Window.TimeUnit == "TIME_UNIT_MINUTE" {
			if item.Detail.Limit.valid && item.Detail.Limit.val > 0 && item.Detail.Used.valid {
				pct := (item.Detail.Used.val / item.Detail.Limit.val) * 100.0
				if pct < 0 {
					pct = 0
				}
				fiveHour = &llm.RateLimitWindow{
					UsedPercent:   pct,
					WindowMinutes: 300,
					ResetAt:       parseKimiReset(item.Detail.ResetTime),
					Label:         "5h",
				}
				break
			}
		}
	}
	if fiveHour == nil && data.Usages.Limit5h != nil && data.Usages.Limit5h.UsedRatio != nil && data.Usages.Limit5h.UsedRatio.valid {
		pct := data.Usages.Limit5h.UsedRatio.val * 100.0
		if pct < 0 {
			pct = 0
		}
		fiveHour = &llm.RateLimitWindow{
			UsedPercent:   pct,
			WindowMinutes: 300,
			ResetAt:       parseKimiReset(data.Usages.Limit5h.ResetTime),
			Label:         "5h",
		}
	}

	var secondary *llm.RateLimitWindow
	if m := data.Usages.LimitMonthTotal; m != nil {
		var pct float64
		var have bool
		if m.UsedRatio != nil && m.UsedRatio.valid {
			pct = m.UsedRatio.val * 100.0
			have = true
		} else if m.Used != nil && m.Limit != nil && m.Limit.valid && m.Limit.val > 0 && m.Used.valid {
			pct = (m.Used.val / m.Limit.val) * 100.0
			have = true
		}
		if have {
			if pct < 0 {
				pct = 0
			}
			secondary = &llm.RateLimitWindow{
				UsedPercent:   pct,
				WindowMinutes: 30 * 24 * 60,
				ResetAt:       parseKimiReset(m.ResetTime),
				Label:         "30d",
			}
		}
	}

	if fiveHour == nil && secondary == nil {
		return nil
	}
	secLabel := ""
	if secondary != nil {
		secLabel = "30d"
	}
	return &llm.RateLimits{
		Provider:       providerName,
		Model:          model,
		FiveHour:       fiveHour,
		Secondary:      secondary,
		SecondaryLabel: secLabel,
	}
}
