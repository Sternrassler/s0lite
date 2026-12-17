package llm

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
)

// ImageURL beschreibt eine Bild-URL (inklusive optionalem Detailgrad) in einem ContentPart.
type ImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

// ContentPart repräsentiert einen multimodalen Nachrichtenbestandteil ("text" oder "image_url").
type ContentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *ImageURL `json:"image_url,omitempty"`
}

// ToolCallFunction beschreibt Funktionsname und JSON-kodierte Argumente eines Tool-Aufrufs.
type ToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolCall repräsentiert einen einzelnen Tool-Aufruf des Modells.
type ToolCall struct {
	ID       string           `json:"id,omitempty"`
	Type     string           `json:"type,omitempty"`
	Function ToolCallFunction `json:"function"`
}

// Message repräsentiert eine kanonische Chat-Nachricht (Chat-Completions-kompatibel).
type Message struct {
	Role       string         `json:"role"`
	Content    any            `json:"content,omitempty"`
	ToolCalls  []ToolCall     `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	Name       string         `json:"name,omitempty"`
	Extras     map[string]any `json:"_extras,omitempty"`
}

// UnmarshalJSON decodiert Content entweder als string oder als []ContentPart.
func (m *Message) UnmarshalJSON(data []byte) error {
	type messageAlias struct {
		Role       string          `json:"role"`
		Content    json.RawMessage `json:"content,omitempty"`
		ToolCalls  []ToolCall      `json:"tool_calls,omitempty"`
		ToolCallID string          `json:"tool_call_id,omitempty"`
		Name       string          `json:"name,omitempty"`
		Extras     map[string]any  `json:"_extras,omitempty"`
	}
	var raw messageAlias
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	m.Role = raw.Role
	m.ToolCalls = raw.ToolCalls
	m.ToolCallID = raw.ToolCallID
	m.Name = raw.Name
	m.Extras = raw.Extras
	m.Content = nil

	trimmed := strings.TrimSpace(string(raw.Content))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var s string
		if err := json.Unmarshal(raw.Content, &s); err != nil {
			return err
		}
		m.Content = s
		return nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var parts []ContentPart
		if err := json.Unmarshal(raw.Content, &parts); err == nil {
			m.Content = parts
			return nil
		}
	}
	var generic any
	if err := json.Unmarshal(raw.Content, &generic); err != nil {
		return err
	}
	m.Content = generic
	return nil
}

// Text liefert den gesamten Textinhalt einer Nachricht.
func (m Message) Text() string {
	switch v := m.Content.(type) {
	case nil:
		return ""
	case string:
		return v
	case []ContentPart:
		var b strings.Builder
		for _, p := range v {
			if p.Type == "text" || p.Text != "" {
				b.WriteString(p.Text)
			}
		}
		return b.String()
	case []any:
		var b strings.Builder
		for _, item := range v {
			if pm, ok := item.(map[string]any); ok {
				if txt, ok := pm["text"].(string); ok {
					b.WriteString(txt)
				}
			}
		}
		return b.String()
	default:
		return ""
	}
}

// Parts liefert den Inhalt einer Nachricht als ContentPart-Slice.
func (m Message) Parts() []ContentPart {
	switch v := m.Content.(type) {
	case nil:
		return nil
	case string:
		if v == "" {
			return nil
		}
		return []ContentPart{{Type: "text", Text: v}}
	case []ContentPart:
		out := make([]ContentPart, len(v))
		for i, p := range v {
			out[i] = cloneContentPart(p)
		}
		return out
	case []any:
		out := make([]ContentPart, 0, len(v))
		for _, item := range v {
			if pm, ok := item.(map[string]any); ok {
				var cp ContentPart
				cp.Type, _ = pm["type"].(string)
				cp.Text, _ = pm["text"].(string)
				if img, ok := pm["image_url"].(map[string]any); ok {
					u, _ := img["url"].(string)
					d, _ := img["detail"].(string)
					cp.ImageURL = &ImageURL{URL: u, Detail: d}
				}
				out = append(out, cp)
			}
		}
		return out
	default:
		return nil
	}
}

func cloneContentPart(p ContentPart) ContentPart {
	cp := p
	if p.ImageURL != nil {
		img := *p.ImageURL
		cp.ImageURL = &img
	}
	return cp
}

// CloneAnyValue erstellt eine tiefe Kopie beliebiger JSON-/Konfigurationswerte.
func CloneAnyValue(v any) any {
	return cloneAnyValue(v)
}

func cloneAnyValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, item := range val {
			out[k] = cloneAnyValue(item)
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = cloneAnyValue(item)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(val))
		for i, item := range val {
			if item != nil {
				out[i] = cloneAnyValue(item).(map[string]any)
			}
		}
		return out
	case []ContentPart:
		out := make([]ContentPart, len(val))
		for i, p := range val {
			out[i] = cloneContentPart(p)
		}
		return out
	case []string:
		if val == nil {
			return []string(nil)
		}
		return slices.Clone(val)
	default:
		return val
	}
}

// CloneMessages erstellt eine tiefe Kopie der übergebenen Nachrichten inklusive Extras.
func CloneMessages(messages []Message) []Message {
	if messages == nil {
		return nil
	}
	out := make([]Message, len(messages))
	for i, m := range messages {
		cp := m
		cp.Content = cloneAnyValue(m.Content)
		if m.ToolCalls != nil {
			cp.ToolCalls = append([]ToolCall(nil), m.ToolCalls...)
		}
		if m.Extras != nil {
			cp.Extras = cloneAnyValue(m.Extras).(map[string]any)
		}
		out[i] = cp
	}
	return out
}

// Plain gibt eine tiefe Kopie von messages ohne _extras zurück, ohne die Eingabe zu mutieren.
func Plain(messages []Message) []Message {
	if messages == nil {
		return nil
	}
	out := CloneMessages(messages)
	for i := range out {
		out[i].Extras = nil
	}
	return out
}

// Usage beschreibt die Token-Nutzung einer LLM-Antwort.
type Usage struct {
	PromptTokens         int      `json:"prompt_tokens,omitempty"`
	CompletionTokens     int      `json:"completion_tokens,omitempty"`
	TotalTokens          int      `json:"total_tokens,omitempty"`
	CachedTokens         int      `json:"cached_tokens,omitempty"`
	CacheWriteTokens     int      `json:"cache_write_tokens,omitempty"`
	CacheWriteLongTokens int      `json:"cache_write_long_tokens,omitempty"`
	ReportedCostUSD      *float64 `json:"reported_cost_usd,omitempty"`
}

// RateLimitWindow beschreibt ein einzelnes provider-gemeldetes Nutzungslimit-Fenster.
type RateLimitWindow struct {
	UsedPercent   float64 `json:"used_percent"`
	WindowMinutes int     `json:"window_minutes,omitempty"`
	ResetAt       int64   `json:"reset_at,omitempty"`
	Label         string  `json:"label,omitempty"`
}

// AuthStatusAvailable und verwandte Konstanten definieren Status- und Moduswerte für AuthReadiness.
const (
	AuthStatusAvailable = "available"
	AuthStatusExcluded  = "excluded"
	AuthStatusUnknown   = "unknown"

	AuthModeOAuth  = "oauth"
	AuthModeAPIKey = "api-key"
	AuthModeNone   = "none"

	DefaultRateLimitMaxAgeSeconds = 120
)

// AuthReadiness beschreibt das Ergebnis einer nicht-interaktiven Auth-Bereitschaftsprüfung.
type AuthReadiness struct {
	Status          string `json:"status"`
	Mode            string `json:"mode"`
	Reason          string `json:"reason,omitempty"`
	AuthContextHash string `json:"auth_context_hash,omitempty"`
}

// BuildAuthContextHash berechnet einen deterministischen SHA-256-Hex-Digest über
// den effektiven Auth-Kontext ohne Klartext-Secrets im Rückgabewert.
func BuildAuthContextHash(providerName, api, endpoint, mode, sourceOrAccount, secret string) string {
	credRef := ""
	if trimmedSecret := strings.TrimSpace(secret); trimmedSecret != "" {
		credSum := sha256.Sum256([]byte(trimmedSecret))
		credRef = hex.EncodeToString(credSum[:])
	}
	canonical := strings.Join([]string{
		strings.ToLower(strings.TrimSpace(providerName)),
		strings.ToLower(strings.TrimSpace(api)),
		strings.TrimRight(strings.TrimSpace(endpoint), "/"),
		strings.ToLower(strings.TrimSpace(mode)),
		strings.TrimSpace(sourceOrAccount),
		credRef,
	}, "\x00")
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

// RateLimitEvidence beschreibt Herkunft, Alter und Restkapazität einer Rate-Limit-Beobachtung.
type RateLimitEvidence struct {
	ObservedAt      time.Time `json:"observed_at,omitempty"`
	MaxAgeSeconds   int       `json:"max_age_seconds,omitempty"`
	Source          string    `json:"source,omitempty"`
	Endpoint        string    `json:"endpoint,omitempty"`
	AuthContextHash string    `json:"auth_context_hash,omitempty"`
	Model           string    `json:"model,omitempty"`
	ResetAt         time.Time `json:"reset_at,omitempty"`
	RemainingPct    *float64  `json:"remaining_pct,omitempty"`
}

// Clone liefert eine tiefe Kopie von RateLimitEvidence ohne ObservedAt zu verändern.
func (e *RateLimitEvidence) Clone() *RateLimitEvidence {
	if e == nil {
		return nil
	}
	cp := *e
	if e.RemainingPct != nil {
		v := *e.RemainingPct
		cp.RemainingPct = &v
	}
	return &cp
}

// EffectiveMaxAgeSeconds liefert MaxAgeSeconds oder den Standardwert 120.
func (e *RateLimitEvidence) EffectiveMaxAgeSeconds() int {
	if e == nil || e.MaxAgeSeconds <= 0 {
		return DefaultRateLimitMaxAgeSeconds
	}
	return e.MaxAgeSeconds
}

// RateLimits bündelt das 5-Stunden-Fenster und ein sekundäres Fenster (z. B. Woche oder Monat).
type RateLimits struct {
	Provider       string             `json:"provider,omitempty"`
	Model          string             `json:"model,omitempty"`
	FiveHour       *RateLimitWindow   `json:"five_hour,omitempty"`
	Secondary      *RateLimitWindow   `json:"secondary,omitempty"`
	SecondaryLabel string             `json:"secondary_label,omitempty"`
	Evidence       *RateLimitEvidence `json:"evidence,omitempty"`
}

// Clone liefert eine tiefe Kopie von RateLimits.
func (r *RateLimits) Clone() *RateLimits {
	if r == nil {
		return nil
	}
	cp := *r
	if r.FiveHour != nil {
		w := *r.FiveHour
		cp.FiveHour = &w
	}
	if r.Secondary != nil {
		w := *r.Secondary
		cp.Secondary = &w
	}
	if r.Evidence != nil {
		cp.Evidence = r.Evidence.Clone()
	}
	return &cp
}

func windowRemainingPct(w *RateLimitWindow) (float64, bool) {
	if w == nil {
		return 0, false
	}
	rem := 100.0 - w.UsedPercent
	if rem < 0 {
		rem = 0
	} else if rem > 100 {
		rem = 100
	}
	return rem, true
}

func (r *RateLimits) bottleneckWindow() *RateLimitWindow {
	if r == nil {
		return nil
	}
	if r.FiveHour == nil {
		return r.Secondary
	}
	if r.Secondary == nil {
		return r.FiveHour
	}
	rem5, _ := windowRemainingPct(r.FiveHour)
	remSec, _ := windowRemainingPct(r.Secondary)
	if rem5 < remSec {
		return r.FiveHour
	}
	if remSec < rem5 {
		return r.Secondary
	}
	if rem5 == 0 {
		if r.Secondary.ResetAt > r.FiveHour.ResetAt {
			return r.Secondary
		}
		return r.FiveHour
	}
	if r.FiveHour.ResetAt > 0 {
		return r.FiveHour
	}
	if r.Secondary.ResetAt > 0 {
		return r.Secondary
	}
	return r.FiveHour
}

// RemainingPct liefert die verbleibende Kapazität (0..100) des engsten Limits in RateLimits.
func (r *RateLimits) RemainingPct() *float64 {
	if r == nil {
		return nil
	}
	if w := r.bottleneckWindow(); w != nil {
		if rem, ok := windowRemainingPct(w); ok {
			return &rem
		}
	}
	if r.Evidence != nil && r.Evidence.RemainingPct != nil {
		v := *r.Evidence.RemainingPct
		return &v
	}
	return nil
}

// ResetAt liefert den Reset-Zeitpunkt des engsten Limits in RateLimits.
func (r *RateLimits) ResetAt() time.Time {
	if r == nil {
		return time.Time{}
	}
	if w := r.bottleneckWindow(); w != nil {
		if w.ResetAt > 0 {
			return time.Unix(w.ResetAt, 0).UTC()
		}
		return time.Time{}
	}
	if r.Evidence != nil {
		return r.Evidence.ResetAt
	}
	return time.Time{}
}

// PopulateEvidence befüllt r.Evidence konsistent aus r und den übergebenen Metadaten.
func (r *RateLimits) PopulateEvidence(observedAt time.Time, maxAgeSeconds int, source, endpoint, authContextHash, model string) {
	if r == nil {
		return
	}
	if maxAgeSeconds <= 0 {
		maxAgeSeconds = DefaultRateLimitMaxAgeSeconds
	}
	m := strings.TrimSpace(model)
	if m == "" {
		m = strings.TrimSpace(r.Model)
	}
	r.Evidence = &RateLimitEvidence{
		ObservedAt:      observedAt,
		MaxAgeSeconds:   maxAgeSeconds,
		Source:          strings.TrimSpace(source),
		Endpoint:        strings.TrimSpace(endpoint),
		AuthContextHash: strings.TrimSpace(authContextHash),
		Model:           m,
		ResetAt:         r.ResetAt(),
		RemainingPct:    r.RemainingPct(),
	}
}

// ToolDefFunction beschreibt Name, Beschreibung und Parameter-Schema eines Tools.
type ToolDefFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

// ToolDef beschreibt ein Tool-Schema im Chat-Completions-Format.
type ToolDef struct {
	Type     string          `json:"type"`
	Function ToolDefFunction `json:"function"`
}

// ReasoningConfig konfiguriert Feldpfad und verfügbare Stufen für Reasoning-Modelle.
type ReasoningConfig struct {
	Field  string   `json:"field,omitempty"`
	Levels []string `json:"levels,omitempty"`
}

// Provider beschreibt die Konfiguration eines LLM-Anbieters.
type Provider struct {
	Name        string            `json:"name,omitempty"`
	Title       string            `json:"title,omitempty"`
	Description string            `json:"description,omitempty"`
	URL         string            `json:"url,omitempty"`
	Key         string            `json:"key,omitempty"`
	HasKey      bool              `json:"-"`
	API         string            `json:"api,omitempty"`
	Body        map[string]any    `json:"body,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Ask         []string          `json:"ask,omitempty"`
	Placement   string            `json:"placement,omitempty"`
	Reasoning   ReasoningConfig   `json:"reasoning,omitempty"`
	Models      map[string]any    `json:"models,omitempty"`
	Extras      map[string]any    `json:"extras,omitempty"`
}

type providerJSON struct {
	Name        string            `json:"name,omitempty"`
	Title       string            `json:"title,omitempty"`
	Description string            `json:"description,omitempty"`
	URL         string            `json:"url,omitempty"`
	Key         *string           `json:"key,omitempty"`
	API         string            `json:"api,omitempty"`
	Body        map[string]any    `json:"body,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Ask         []string          `json:"ask,omitempty"`
	Placement   string            `json:"placement,omitempty"`
	Reasoning   *ReasoningConfig  `json:"reasoning,omitempty"`
	Models      map[string]any    `json:"models,omitempty"`
	Extras      map[string]any    `json:"extras,omitempty"`
}

// MarshalJSON serialisiert Provider unter Bewahrung des Unterschieds zwischen
// fehlendem Key und explizit leerem Key ("").
func (p Provider) MarshalJSON() ([]byte, error) {
	wire := providerJSON{
		Name:        p.Name,
		Title:       p.Title,
		Description: p.Description,
		URL:         p.URL,
		API:         p.API,
		Body:        p.Body,
		Headers:     p.Headers,
		Ask:         p.Ask,
		Placement:   p.Placement,
		Models:      p.Models,
		Extras:      p.Extras,
	}
	if p.Key != "" {
		k := p.Key
		wire.Key = &k
	} else if p.HasKey {
		k := ""
		wire.Key = &k
	}
	if p.Reasoning.Field != "" || len(p.Reasoning.Levels) > 0 {
		rc := p.Reasoning
		wire.Reasoning = &rc
	}
	return json.Marshal(wire)
}

// UnmarshalJSON decodiert einen Provider und setzt bei fehlendem Key-Feld
// den Standardwert $<UPPER_NAME>_API_KEY sowie API-Default "chat".
func (p *Provider) UnmarshalJSON(data []byte) error {
	var wire providerJSON
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*p = Provider{
		Name:        wire.Name,
		Title:       wire.Title,
		Description: wire.Description,
		URL:         wire.URL,
		API:         wire.API,
		Body:        wire.Body,
		Headers:     wire.Headers,
		Ask:         wire.Ask,
		Placement:   wire.Placement,
		Models:      wire.Models,
		Extras:      wire.Extras,
	}
	if wire.Reasoning != nil {
		p.Reasoning = *wire.Reasoning
	}
	if wire.Key != nil {
		p.Key = *wire.Key
		p.HasKey = true
	}
	p.Normalize()
	return nil
}

// DefaultKeyEnv liefert die Standard-Umgebungsvariable "$<UPPER_NAME>_API_KEY".
func DefaultKeyEnv(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(trimmed) + 9)
	b.WriteByte('$')
	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		switch {
		case ch >= 'a' && ch <= 'z':
			b.WriteByte(ch - ('a' - 'A'))
		case (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_':
			b.WriteByte(ch)
		default:
			b.WriteByte('_')
		}
	}
	b.WriteString("_API_KEY")
	return b.String()
}

// Normalize ergänzt fehlende Defaults für Key ($<UPPER_NAME>_API_KEY) und API ("chat").
func (p *Provider) Normalize() {
	if !p.HasKey && p.Key == "" && p.Name != "" {
		p.Key = DefaultKeyEnv(p.Name)
	}
	if strings.TrimSpace(p.API) == "" {
		p.API = "chat"
	}
}

// EffectiveKey liefert den effektiven Key-Ausdruck ("" bei explizit leerem Key,
// sonst p.Key oder $<UPPER_NAME>_API_KEY).
func (p Provider) EffectiveKey() string {
	if p.HasKey && p.Key == "" {
		return ""
	}
	if p.Key != "" {
		return p.Key
	}
	return DefaultKeyEnv(p.Name)
}

// EffectiveAPI liefert den effektiven API-Typ (Standard "chat").
func (p Provider) EffectiveAPI() string {
	if strings.TrimSpace(p.API) == "" {
		return "chat"
	}
	return strings.TrimSpace(p.API)
}

// Clone erstellt eine tiefe Kopie von Provider.
func (p Provider) Clone() Provider {
	cp := p
	if p.Body != nil {
		cp.Body = cloneAnyValue(p.Body).(map[string]any)
	}
	if p.Headers != nil {
		cp.Headers = maps.Clone(p.Headers)
	}
	if p.Ask != nil {
		cp.Ask = append([]string(nil), p.Ask...)
	}
	if p.Reasoning.Levels != nil {
		cp.Reasoning.Levels = append([]string(nil), p.Reasoning.Levels...)
	}
	if p.Models != nil {
		cp.Models = cloneAnyValue(p.Models).(map[string]any)
	}
	if p.Extras != nil {
		cp.Extras = cloneAnyValue(p.Extras).(map[string]any)
	}
	return cp
}

// ProviderFromMap erzeugt einen normalisierten Provider aus einer Konfigurations-Map.
func ProviderFromMap(name string, m map[string]any) Provider {
	p := Provider{Name: name}
	if m == nil {
		p.Normalize()
		return p
	}
	if v, ok := m["name"].(string); ok && strings.TrimSpace(v) != "" {
		p.Name = v
	}
	p.Title, _ = m["title"].(string)
	p.Description, _ = m["description"].(string)
	p.URL, _ = m["url"].(string)
	if rawKey, hasKey := m["key"]; hasKey && rawKey != nil {
		if ks, ok := rawKey.(string); ok {
			p.Key = ks
			p.HasKey = true
		}
	}
	p.API, _ = m["api"].(string)
	if body, ok := m["body"].(map[string]any); ok {
		p.Body = cloneAnyValue(body).(map[string]any)
	}
	if hdrs, ok := m["headers"].(map[string]any); ok {
		p.Headers = make(map[string]string, len(hdrs))
		for k, v := range hdrs {
			if s, ok := v.(string); ok {
				p.Headers[k] = s
			}
		}
	} else if hdrsStr, ok := m["headers"].(map[string]string); ok {
		p.Headers = maps.Clone(hdrsStr)
	}
	if askRaw, ok := m["ask"].([]any); ok {
		for _, item := range askRaw {
			if s, ok := item.(string); ok {
				p.Ask = append(p.Ask, s)
			}
		}
	} else if askStr, ok := m["ask"].([]string); ok {
		p.Ask = append([]string(nil), askStr...)
	}
	p.Placement, _ = m["placement"].(string)
	if rMap, ok := m["reasoning"].(map[string]any); ok {
		p.Reasoning.Field, _ = rMap["field"].(string)
		if lvls, ok := rMap["levels"].([]any); ok {
			for _, item := range lvls {
				if s, ok := item.(string); ok {
					p.Reasoning.Levels = append(p.Reasoning.Levels, s)
				}
			}
		} else if lvlsStr, ok := rMap["levels"].([]string); ok {
			p.Reasoning.Levels = append([]string(nil), lvlsStr...)
		}
	}
	if models, ok := m["models"].(map[string]any); ok {
		p.Models = cloneAnyValue(models).(map[string]any)
	}
	if extras, ok := m["extras"].(map[string]any); ok {
		p.Extras = cloneAnyValue(extras).(map[string]any)
	}
	p.Normalize()
	return p
}

// ProviderFromConfig lädt einen Provider aus cfg.
func ProviderFromConfig(cfg *core.Config, name string) (Provider, bool) {
	if cfg == nil || strings.TrimSpace(name) == "" {
		return Provider{}, false
	}
	m, ok := cfg.Provider(name)
	if !ok {
		return Provider{}, false
	}
	return ProviderFromMap(name, m), true
}

func placementRank(p string) int {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "first":
		return 0
	case "last":
		return 2
	default:
		return 1
	}
}

// ListProviders gibt alle konfigurierten Provider sortiert nach Placement ("first", Standard, "last")
// und innerhalb derselben Stufe alphabetisch nach Name zurück.
func ListProviders(cfg *core.Config) []Provider {
	if cfg == nil {
		return nil
	}
	raw := cfg.Providers()
	if len(raw) == 0 {
		return nil
	}
	out := make([]Provider, 0, len(raw))
	for name, entry := range raw {
		m, _ := entry.(map[string]any)
		out = append(out, ProviderFromMap(name, m))
	}
	slices.SortFunc(out, func(a, b Provider) int {
		if c := cmp.Compare(placementRank(a.Placement), placementRank(b.Placement)); c != 0 {
			return c
		}
		return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return out
}

func providerToMap(p Provider) map[string]any {
	out := make(map[string]any)
	if p.Title != "" {
		out["title"] = p.Title
	}
	if p.Description != "" {
		out["description"] = p.Description
	}
	if p.URL != "" || p.Placement == "last" {
		out["url"] = p.URL
	}
	if p.Key != "" {
		out["key"] = p.Key
	} else if p.HasKey {
		out["key"] = ""
	}
	if p.API != "" {
		out["api"] = p.API
	}
	if len(p.Body) > 0 {
		out["body"] = cloneAnyValue(p.Body).(map[string]any)
	}
	if len(p.Headers) > 0 {
		hdrs := make(map[string]any, len(p.Headers))
		for k, v := range p.Headers {
			hdrs[k] = v
		}
		out["headers"] = hdrs
	}
	if len(p.Ask) > 0 {
		ask := make([]any, len(p.Ask))
		for i, item := range p.Ask {
			ask[i] = item
		}
		out["ask"] = ask
	}
	if p.Placement != "" {
		out["placement"] = p.Placement
	}
	if p.Reasoning.Field != "" || len(p.Reasoning.Levels) > 0 {
		rm := make(map[string]any)
		if p.Reasoning.Field != "" {
			rm["field"] = p.Reasoning.Field
		}
		if len(p.Reasoning.Levels) > 0 {
			lvls := make([]any, len(p.Reasoning.Levels))
			for i, item := range p.Reasoning.Levels {
				lvls[i] = item
			}
			rm["levels"] = lvls
		}
		out["reasoning"] = rm
	}
	if len(p.Models) > 0 {
		out["models"] = cloneAnyValue(p.Models).(map[string]any)
	}
	if len(p.Extras) > 0 {
		out["extras"] = cloneAnyValue(p.Extras).(map[string]any)
	}
	return out
}

// PresetRegistry verwaltet von Plugins registrierte Provider-Presets und mergt sie
// beim Konfigurationsladen über core.config.load mit config.json.
type PresetRegistry struct {
	mu      sync.RWMutex
	presets map[string]Provider
}

// NewPresetRegistry erzeugt eine isolierte Preset-Registry.
func NewPresetRegistry() *PresetRegistry {
	return &PresetRegistry{
		presets: make(map[string]Provider),
	}
}

// Presets ist die globale Standard-Preset-Registry für Plugins.
var Presets = NewPresetRegistry()

func init() {
	Presets.RegisterHooks(core.Hooks)
}

// Register registriert oder ersetzt ein Provider-Preset in der Registry.
func (r *PresetRegistry) Register(p Provider) {
	name := strings.TrimSpace(p.Name)
	if r == nil || name == "" {
		return
	}
	cp := p.Clone()
	cp.Name = name
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.presets == nil {
		r.presets = make(map[string]Provider)
	}
	r.presets[name] = cp
}

// Delete entfernt ein Preset anhand des Provider-Namens.
func (r *PresetRegistry) Delete(name string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.presets, strings.TrimSpace(name))
}

// Clear leert alle registrierten Presets.
func (r *PresetRegistry) Clear() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.presets = make(map[string]Provider)
}

// Get liefert ein registriertes Preset als Kopie.
func (r *PresetRegistry) Get(name string) (Provider, bool) {
	if r == nil {
		return Provider{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.presets[strings.TrimSpace(name)]
	if !ok {
		return Provider{}, false
	}
	return p.Clone(), true
}

// All gibt eine Kopie aller registrierten Presets zurück.
func (r *PresetRegistry) All() map[string]Provider {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]Provider, len(r.presets))
	for k, v := range r.presets {
		out[k] = v.Clone()
	}
	return out
}

// MergeProviderPreset führt ein einzelnes Provider-Preset als Basis unter die in data
// geladenen Provider-Einstellungen aus config.json zusammen (config.json hat Vorrang).
func MergeProviderPreset(data map[string]any, preset Provider) map[string]any {
	if data == nil {
		data = make(map[string]any)
	}
	name := strings.TrimSpace(preset.Name)
	if name == "" {
		return data
	}
	providers, ok := data["providers"].(map[string]any)
	if !ok || providers == nil {
		providers = make(map[string]any)
	}
	base := providerToMap(preset)
	if existing, exists := providers[name].(map[string]any); exists && existing != nil {
		providers[name] = core.DeepMerge(base, existing)
	} else {
		providers[name] = base
	}
	data["providers"] = providers
	return data
}

// MergeInto führt registrierte Presets als Basis unter die in data geladenen
// Provider-Einstellungen aus config.json zusammen (config.json hat Vorrang).
func (r *PresetRegistry) MergeInto(data map[string]any) map[string]any {
	if data == nil {
		data = make(map[string]any)
	}
	all := r.All()
	if len(all) == 0 {
		return data
	}
	for _, preset := range all {
		data = MergeProviderPreset(data, preset)
	}
	return data
}

// RegisterHooks registriert den After-Hook auf core.config.load, um Presets
// mit der geladenen config.json zusammenzuführen.
func (r *PresetRegistry) RegisterHooks(hooks *core.HookRegistry) {
	if r == nil || hooks == nil {
		return
	}
	hooks.After("core.config.load", 0, func(call *core.Call) error {
		if call == nil {
			return nil
		}
		m, _ := call.Result.(map[string]any)
		call.Result = r.MergeInto(m)
		return nil
	})
}

// Current beschreibt den aktuell aktiven Provider, das Modell und den Request-Body.
type Current struct {
	Provider Provider
	Model    string
	Body     map[string]any
}

// Request beschreibt eine Anfrage an eine LLM-API.
type Request struct {
	Provider   Provider
	Model      string
	Messages   []Message
	Tools      []ToolDef
	Body       map[string]any
	Headers    map[string]string
	OnText     func(string)
	OnThink    func(string)
	OnCall     func(ToolCall)
	Extras     map[string]any
	Isolated   bool
	MaxRetries int
}

// Response beschreibt das Ergebnis einer LLM-Anfrage.
type Response struct {
	Message    Message
	Usage      Usage
	Model      string
	Provider   string
	RateLimits *RateLimits
	Extras     map[string]any
}
