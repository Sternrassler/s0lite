package llm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
)

// Kanonische Nachrichtenrollen für Message.Role.
const (
	RoleSystem    = "system"
	RoleDeveloper = "developer"
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleTool      = "tool"
)

// Kanonische multimodale Teil-Typen für ContentPart.Type.
const (
	ContentTypeText     = "text"
	ContentTypeImageURL = "image_url"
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
			if p.Type == ContentTypeText || p.Text != "" {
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
		return []ContentPart{{Type: ContentTypeText, Text: v}}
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

// llmPlain gibt eine tiefe Kopie von messages ohne _extras zurück, ohne die Eingabe zu mutieren.
func llmPlain(messages []Message) []Message {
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
	ObservedAt      time.Time `json:"observed_at"`
	MaxAgeSeconds   int       `json:"max_age_seconds,omitempty"`
	Source          string    `json:"source,omitempty"`
	Endpoint        string    `json:"endpoint,omitempty"`
	AuthContextHash string    `json:"auth_context_hash,omitempty"`
	Model           string    `json:"model,omitempty"`
	ResetAt         time.Time `json:"reset_at"`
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

// ExtractRequestFromCall extrahiert einen llm.Request (als Wert oder Zeiger) aus call.Args.
func ExtractRequestFromCall(call *core.Call) (Request, bool) {
	if call == nil {
		return Request{}, false
	}
	for _, arg := range call.Args {
		switch v := arg.(type) {
		case Request:
			return v, true
		case *Request:
			if v != nil {
				return *v, true
			}
		}
	}
	return Request{}, false
}

// ExtractSavedItems klont und extrahiert gespeicherte Objekt-Slices (z. B. Anthropic-Blocks,
// Codex-Reasoning-Items oder Gemini-Parts) als []any für typisierte Wire-Payloads.
func ExtractSavedItems(raw any) []any {
	if raw == nil {
		return nil
	}
	cloned := CloneAnyValue(raw)
	switch items := cloned.(type) {
	case []map[string]any:
		if len(items) == 0 {
			return nil
		}
		out := make([]any, 0, len(items))
		for _, m := range items {
			if len(m) > 0 {
				out = append(out, m)
			}
		}
		return out
	case []any:
		out := make([]any, 0, len(items))
		for _, item := range items {
			if m, ok := item.(map[string]any); ok && len(m) > 0 {
				out = append(out, m)
			}
		}
		return out
	default:
		return nil
	}
}

// ParseJSONObjectArgs parst JSON-Objekt-Argumente eines Tool-Calls oder liefert eine leere Map.
func ParseJSONObjectArgs(raw string) map[string]any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return map[string]any{}
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil && parsed != nil {
		return parsed
	}
	return map[string]any{}
}

// MergePresetOnConfigLoad merkt sich eine geladene Konfiguration und fügt Provider-Presets hinzu.
func MergePresetOnConfigLoad(call *core.Call, remember func(*core.Config), presets ...Provider) error {
	if call == nil {
		return nil
	}
	if remember != nil && len(call.Args) > 0 {
		if cfg, ok := call.Args[0].(*core.Config); ok && cfg != nil {
			remember(cfg)
		}
	}
	m, _ := call.Result.(map[string]any)
	for _, preset := range presets {
		m = mergeProviderPreset(m, preset)
	}
	call.Result = m
	return nil
}
