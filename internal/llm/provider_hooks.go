package llm

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
)

// StreamBufferBudget überwacht die gepufferte Byte-Menge eines Streaming-Laufs gegen MaxStreamBufferBytes.
type StreamBufferBudget struct {
	bytes int
}

// Add erhöht das gepufferte Volumen um n Bytes und prüft das globale Limit.
func (b *StreamBufferBudget) Add(n int) error {
	b.bytes += n
	return checkBufferLimit(b.bytes)
}

// HandleAuthHook entpackt die kanonischen Argumente des llm.auth-Hooks für Provider-Adapter,
// ruft apply nur auf, wenn match Provider und Request akzeptiert, und setzt bei Erfolg req als Hook-Ergebnis.
func HandleAuthHook(
	call *core.Call,
	match func(Provider, *http.Request) bool,
	apply func(context.Context, *http.Request, Provider, string) error,
) error {
	if call == nil || len(call.Args) < 2 {
		return nil
	}
	req, ok := call.Args[0].(*http.Request)
	if !ok || req == nil {
		return nil
	}
	prov, ok := call.Args[1].(Provider)
	if !ok || !match(prov, req) {
		return nil
	}
	var resolvedKey string
	if len(call.Args) > 2 {
		resolvedKey, _ = call.Args[2].(string)
	}
	ctx := call.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if err := apply(ctx, req, prov, resolvedKey); err != nil {
		return err
	}
	call.SetResult(req)
	return nil
}

// HandleAuthReadyHook entpackt die kanonischen Argumente des llm.auth_ready-Hooks
// für Provider-Adapter und ruft check nur auf, wenn match den Provider akzeptiert.
func HandleAuthReadyHook(
	call *core.Call,
	match func(Provider) bool,
	check func(Provider, *Client) AuthReadiness,
) error {
	if call == nil || len(call.Args) < 1 {
		return nil
	}
	var handled *bool
	if len(call.Args) > 1 {
		handled, _ = call.Args[1].(*bool)
	}
	if handled != nil && *handled {
		return nil
	}
	prov, ok := call.Args[0].(Provider)
	if !ok || !match(prov) {
		return nil
	}
	var out *AuthReadiness
	if len(call.Args) > 2 {
		out, _ = call.Args[2].(*AuthReadiness)
	}
	var client *Client
	if len(call.Args) > 3 {
		client, _ = call.Args[3].(*Client)
	}

	res := check(prov, client)
	if handled != nil {
		*handled = true
	}
	if out != nil {
		*out = res
	}
	call.SetResult(res)
	return nil
}

// HandleModelsHook entpackt llm.models für Provider-Adapter.
func HandleModelsHook(
	call *core.Call,
	match func(Provider) bool,
	fetch func(context.Context, *Client, Provider) ([]string, error),
) error {
	if call == nil || len(call.Args) < 1 {
		return nil
	}
	prov, ok := call.Args[0].(Provider)
	if !ok || !match(prov) {
		return nil
	}
	var client *Client
	if len(call.Args) > 1 {
		client, _ = call.Args[1].(*Client)
	}
	if client == nil {
		client = DefaultClient
	}
	ids, err := fetch(call.Context, client, prov)
	if err != nil {
		return err
	}
	call.SetResult(ids)
	return nil
}

// HandleAPIHook entpackt llm.api für Provider-Adapter.
func HandleAPIHook(call *core.Call, apiName string, complete APIFunc) error {
	if call == nil || len(call.Args) < 1 {
		return nil
	}
	got, _ := call.Args[0].(string)
	if strings.TrimSpace(got) != apiName {
		return nil
	}
	call.SetResult(complete)
	return nil
}

// RateLimitCache speichert provider- und modellspezifische RateLimits thread-sicher
// und liefert den passenden Hook-Handler für llm.rate_limits.
type RateLimitCache struct {
	mu      sync.RWMutex
	entries map[string]*RateLimits
}

func rateLimitCacheKey(providerName, model string) string {
	return strings.ToLower(strings.TrimSpace(providerName)) + "\x00" + strings.ToLower(strings.TrimSpace(model))
}

// Put speichert eine geklonte Kopie von rl im Cache.
func (c *RateLimitCache) Put(rl *RateLimits) {
	if c == nil || rl == nil {
		return
	}
	key := rateLimitCacheKey(rl.Provider, rl.Model)
	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[string]*RateLimits)
	}
	c.entries[key] = rl.Clone()
	c.mu.Unlock()
}

// Get liefert eine geklonte Kopie der gecachten RateLimits oder nil.
func (c *RateLimitCache) Get(providerName, model string) *RateLimits {
	if c == nil {
		return nil
	}
	key := rateLimitCacheKey(providerName, model)
	c.mu.RLock()
	rl := c.entries[key]
	c.mu.RUnlock()
	if rl == nil {
		return nil
	}
	return rl.Clone()
}

// PopulateAndPut ergänzt Evidence-Metadaten auf rl und speichert sowohl das
// aufgelöste Antwort-Modell als auch (falls abweichend) req.Model als Alias.
func (c *RateLimitCache) PopulateAndPut(
	rl *RateLimits,
	evidenceSource string,
	endpointSuffix string,
	req Request,
	resp *http.Response,
	client *Client,
	model string,
	authHash string,
	nowFn func() time.Time,
) {
	if c == nil || rl == nil {
		return
	}
	if model != "" {
		rl.Model = model
	}
	endpointURL := strings.TrimRight(strings.TrimSpace(req.Provider.URL), "/") + endpointSuffix
	if resp != nil && resp.Request != nil && resp.Request.URL != nil {
		endpointURL = resp.Request.URL.String()
	}
	observedAt := core.Now(nowFn)
	if nowFn == nil && client != nil && client.Now != nil {
		observedAt = client.Now()
	}
	rl.PopulateEvidence(
		observedAt,
		DefaultRateLimitMaxAgeSeconds,
		evidenceSource,
		endpointURL,
		authHash,
		rl.Model,
	)
	c.Put(rl)
	if reqModel := strings.TrimSpace(req.Model); reqModel != "" && !strings.EqualFold(reqModel, rl.Model) {
		alias := rl.Clone()
		alias.Model = reqModel
		if alias.Evidence != nil {
			alias.Evidence.Model = reqModel
		}
		c.Put(alias)
	}
}

// HandleHook beantwortet llm.rate_limits aus dem Cache für Adapter mit passendem apiName/presetName.
func (c *RateLimitCache) HandleHook(call *core.Call, apiName, presetName string) error {
	if c == nil || call == nil || len(call.Args) == 0 {
		return nil
	}
	var provName string
	switch v := call.Args[0].(type) {
	case Provider:
		if v.EffectiveAPI() != apiName && !strings.EqualFold(strings.TrimSpace(v.Name), presetName) {
			return nil
		}
		provName = v.Name
	case string:
		if !strings.EqualFold(strings.TrimSpace(v), presetName) {
			return nil
		}
		provName = v
	default:
		return nil
	}
	model := ""
	if len(call.Args) > 1 {
		model, _ = call.Args[1].(string)
	}
	if cached := c.Get(provName, model); cached != nil {
		if len(call.Args) > 2 {
			if handled, ok := call.Args[2].(*bool); ok && handled != nil {
				*handled = true
			}
		}
		call.SetResult(cached)
	}
	return nil
}

// ExtractUsageFromCall liest llm.Usage aus dem ersten Hook-Argument (Usage, *Usage, Response, *Response).
func ExtractUsageFromCall(call *core.Call) (Usage, bool) {
	if call == nil || len(call.Args) == 0 {
		return Usage{}, false
	}
	switch v := call.Args[0].(type) {
	case Usage:
		return v, true
	case *Usage:
		if v != nil {
			return *v, true
		}
	case Response:
		return v.Usage, true
	case *Response:
		if v != nil {
			return v.Usage, true
		}
	}
	return Usage{}, false
}

// ShortModelName kuerzt einen qualifizierten Modellnamen ("provider/model") auf das letzte Segment.
func ShortModelName(model string) string {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return ""
	}
	if idx := strings.LastIndex(trimmed, "/"); idx >= 0 && idx+1 < len(trimmed) {
		return trimmed[idx+1:]
	}
	return trimmed
}
