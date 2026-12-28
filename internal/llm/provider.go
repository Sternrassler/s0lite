package llm

import (
	"cmp"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/Sternrassler/s0lite/internal/core"
)

// ImageURL beschreibt eine Bild-URL (inklusive optionalem Detailgrad) in einem ContentPart.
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
	Reasoning   ReasoningConfig   `json:"reasoning"`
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
	for i := range len(trimmed) {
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

// Register registriert oder ersetzt ein Provider-Preset in der Registry und
// liefert eine Aufräumfunktion, die den vorherigen Zustand wiederherstellt.
func (r *PresetRegistry) Register(p Provider) func() {
	name := strings.TrimSpace(p.Name)
	if r == nil || name == "" {
		return func() {}
	}
	cp := p.Clone()
	cp.Name = name
	r.mu.Lock()
	if r.presets == nil {
		r.presets = make(map[string]Provider)
	}
	prev, hadPrev := r.presets[name]
	r.presets[name] = cp
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if hadPrev {
			r.presets[name] = prev
		} else {
			delete(r.presets, name)
		}
	}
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

func isDatedSnapshotTuple(year, month, day string) bool {
	if !core.IsASCIIDigits(year) || !core.IsASCIIDigits(month) || !core.IsASCIIDigits(day) {
		return false
	}
	y, err1 := strconv.Atoi(year)
	m, err2 := strconv.Atoi(month)
	d, err3 := strconv.Atoi(day)
	return err1 == nil && err2 == nil && err3 == nil && y >= 1900 && y <= 2999 && m >= 1 && m <= 12 && d >= 1 && d <= 31
}

// NormalizeModelID normalisiert eine Modell-ID (kleingeschrieben, ohne Provider-Präfix
// und ohne eindeutige datierte Snapshot-Suffixe -YYYY-MM-DD oder -YYYYMMDD).
func NormalizeModelID(model string) string {
	s := strings.ToLower(strings.TrimSpace(model))
	if s == "" {
		return ""
	}
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		s = s[idx+1:]
	}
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
