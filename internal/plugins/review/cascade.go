package review

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

// CandidateOutcome beschreibt das Prüfergebnis eines Review-Kandidaten in der Kaskade.
type CandidateOutcome string

const (
	// CandidateSucceeded kennzeichnet einen erfolgreich gewählten und ausgeführten Reviewer.
	CandidateSucceeded CandidateOutcome = "succeeded"
	// CandidateLimit kennzeichnet einen Ausschluss wegen HTTP 429 oder frischer RateLimitEvidence.
	CandidateLimit CandidateOutcome = "limit"
	// CandidateExcludedAuth kennzeichnet fehlende oder abgelaufene Credentials gemäß llm.auth_ready.
	CandidateExcludedAuth CandidateOutcome = "excluded_auth"
	// CandidateUnsupportedTrigger kennzeichnet einen Trigger, den der Kandidat nicht unterstützt.
	CandidateUnsupportedTrigger CandidateOutcome = "unsupported_trigger"
	// CandidateNotIndependent kennzeichnet fehlende oder offene Anbieterunabhängigkeit.
	CandidateNotIndependent CandidateOutcome = "not_independent"
	// CandidateInactive kennzeichnet einen deaktivierten oder pausierten Kandidaten.
	CandidateInactive CandidateOutcome = "inactive"
	// CandidateTimeout kennzeichnet den Ablauf des Kandidaten- oder Gesamt-Timeouts.
	CandidateTimeout CandidateOutcome = "timeout"
	// CandidateNetworkError kennzeichnet einen Transport- oder Netzwerkfehler.
	CandidateNetworkError CandidateOutcome = "network_error"
	// CandidateError kennzeichnet einen sonstigen Ausführungs- oder API-Fehler.
	CandidateError CandidateOutcome = "error"
	// CandidateUntried kennzeichnet einen aktiven Kandidaten, der vor Abbruch nicht geprüft wurde.
	CandidateUntried CandidateOutcome = "untried"
)

// RateLimitStatus beschreibt die Bewertung einer RateLimitEvidence gegen einen Kandidaten.
type RateLimitStatus string

const (
	// RateLimitStatusAvailable bedeutet frische, passende Evidenz mit Restkapazität > 0.
	RateLimitStatusAvailable RateLimitStatus = "available"
	// RateLimitStatusLimit bedeutet frische, passende Evidenz mit erschöpfter Kapazität (<= 0).
	RateLimitStatusLimit RateLimitStatus = "limit"
	// RateLimitStatusUnknown bedeutet fehlende, abweichende oder abgelaufene Evidenz (kein Ausschluss).
	RateLimitStatusUnknown RateLimitStatus = "unknown"
)

// ErrUnsupportedTrigger signalisiert, dass ein Kandidat den angeforderten Review-Trigger nicht unterstützt.
var ErrUnsupportedTrigger = errors.New("Trigger wird vom Review-Kandidaten nicht unterstützt")

// SharedLimitScope definiert einen expliziten gemeinsamen Rate-Limit-Bereich über Modelle/Endpoints.
type SharedLimitScope struct {
	Name      string   `json:"name"`
	Models    []string `json:"models,omitempty"`
	Endpoints []string `json:"endpoints,omitempty"`
}

// RateLimitTarget beschreibt die Identität des zu prüfenden Review-Kandidaten für den Evidenz-Abgleich.
type RateLimitTarget struct {
	Endpoint          string             `json:"endpoint"`
	AuthContextHash   string             `json:"authContextHash"`
	Model             string             `json:"model"`
	SharedLimitScopes []SharedLimitScope `json:"sharedLimitScopes,omitempty"`
	SharedModels      []string           `json:"sharedModels,omitempty"`
	SharedEndpoints   []string           `json:"sharedEndpoints,omitempty"`
}

// RateLimitAssessment dokumentiert das Ergebnis des RateLimitEvidence-Abgleichs.
type RateLimitAssessment struct {
	Status   RateLimitStatus `json:"status"`
	Excluded bool            `json:"excluded"`
	Reason   string          `json:"reason,omitempty"`
}

// CascadeCandidate beschreibt einen aufgelösten Reviewer-Kandidaten entlang Config.Cascade.
type CascadeCandidate struct {
	Name               string         `json:"name"`
	Provider           llm.Provider   `json:"provider"`
	Model              string         `json:"model"`
	Reasoning          string         `json:"reasoning,omitempty"`
	Body               map[string]any `json:"body,omitempty"`
	Endpoint           string         `json:"endpoint,omitempty"`
	SharedModels       []string       `json:"sharedModels,omitempty"`
	SharedEndpoints    []string       `json:"sharedEndpoints,omitempty"`
	Inactive           bool           `json:"inactive,omitempty"`
	UnsupportedTrigger bool           `json:"unsupportedTrigger,omitempty"`
}

// IsActive meldet, ob der Kandidat aktiv an der Kaskade teilnimmt.
func (c CascadeCandidate) IsActive() bool {
	return !c.Inactive
}

// Clone liefert eine tiefe Kopie des CascadeCandidate.
func (c CascadeCandidate) Clone() CascadeCandidate {
	cp := c
	cp.Provider = c.Provider.Clone()
	if c.Body != nil {
		cp.Body = llm.CloneAnyValue(c.Body).(map[string]any)
	}
	cp.SharedModels = slices.Clone(c.SharedModels)
	cp.SharedEndpoints = slices.Clone(c.SharedEndpoints)
	return cp
}

// EffectiveCandidateEndpoint leitet den effektiven API-Endpoint eines Kandidaten ab.
func EffectiveCandidateEndpoint(prov llm.Provider, model string) string {
	base := strings.TrimRight(strings.TrimSpace(prov.URL), "/")
	if base == "" {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(prov.EffectiveAPI())) {
	case "anthropic":
		return base + "/messages"
	case "codex", "responses", "openai-responses":
		return base + "/responses"
	case "gemini":
		modelID := strings.TrimPrefix(strings.TrimSpace(model), "models/")
		if modelID == "" {
			return ""
		}
		return fmt.Sprintf("%s/models/%s:streamGenerateContent?alt=sse", base, url.PathEscape(modelID))
	default:
		return base + "/chat/completions"
	}
}

func candidateEndpoint(cand CascadeCandidate) string {
	if ep := strings.TrimSpace(cand.Endpoint); ep != "" {
		return ep
	}
	return EffectiveCandidateEndpoint(cand.Provider, cand.Model)
}

func normalizeEndpointForCompare(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u == nil || u.Scheme == "" || u.Host == "" {
		return strings.TrimRight(trimmed, "/")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimRight(u.Path, "/")
	return u.String()
}

func endpointInList(ep string, list []string) bool {
	norm := normalizeEndpointForCompare(ep)
	if norm == "" {
		return false
	}
	for _, item := range list {
		if normalizeEndpointForCompare(item) == norm {
			return true
		}
	}
	return false
}

func modelInList(model string, list []string) bool {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return false
	}
	for _, item := range list {
		if strings.EqualFold(strings.TrimSpace(item), trimmed) {
			return true
		}
	}
	return false
}

func evidenceMatchesTarget(evEndpoint, evModel string, target RateLimitTarget) (bool, string) {
	directEndpoint := normalizeEndpointForCompare(evEndpoint) == normalizeEndpointForCompare(target.Endpoint)
	directModel := strings.EqualFold(strings.TrimSpace(evModel), strings.TrimSpace(target.Model))

	if directEndpoint && directModel {
		return true, ""
	}

	endpointAllowed := directEndpoint || endpointInList(evEndpoint, target.SharedEndpoints)
	modelAllowed := directModel || modelInList(evModel, target.SharedModels)
	if endpointAllowed && modelAllowed {
		return true, ""
	}

	for _, scope := range target.SharedLimitScopes {
		epMatch := directEndpoint
		if !epMatch && len(scope.Endpoints) > 0 {
			epMatch = endpointInList(evEndpoint, scope.Endpoints) && endpointInList(target.Endpoint, scope.Endpoints)
		}
		modMatch := directModel
		if !modMatch && len(scope.Models) > 0 {
			modMatch = modelInList(evModel, scope.Models) && modelInList(target.Model, scope.Models)
		}
		if epMatch && modMatch {
			return true, ""
		}
	}

	if !directEndpoint {
		return false, "RateLimitEvidence-Endpoint weicht vom Kandidaten ab"
	}
	return false, "RateLimitEvidence-Model weicht vom Kandidaten ab"
}

// EvaluateRateLimitEvidence prüft eine RateLimitEvidence streng fail-closed gegen
// AuthContextHash, Endpoint, Model (bzw. gemeinsamen Limitbereich), MaxAgeSeconds und ResetAt.
// Sind sowohl ev.MaxAgeSeconds als auch defaultMaxAgeSeconds (> 0) gesetzt, greift der strengere
// Grenzwert min(ev.MaxAgeSeconds, defaultMaxAgeSeconds), sodass Evidenz-Metadaten den
// konfigurierten Frische-Grenzwert (Config.RateLimitMaxAgeSeconds) nicht aushebeln können.
// Bei fehlenden Metadaten, Abweichungen oder abgelaufener Evidenz ist der Status "unknown"
// (kein stiller Ausschluss).
func EvaluateRateLimitEvidence(ev *llm.RateLimitEvidence, target RateLimitTarget, now time.Time, defaultMaxAgeSeconds int) RateLimitAssessment {
	if ev == nil {
		return RateLimitAssessment{
			Status: RateLimitStatusUnknown,
			Reason: "keine RateLimitEvidence vorhanden",
		}
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if ev.ObservedAt.IsZero() {
		return RateLimitAssessment{
			Status: RateLimitStatusUnknown,
			Reason: "RateLimitEvidence.ObservedAt fehlt",
		}
	}
	if strings.TrimSpace(ev.AuthContextHash) == "" || strings.TrimSpace(target.AuthContextHash) == "" {
		return RateLimitAssessment{
			Status: RateLimitStatusUnknown,
			Reason: "AuthContextHash für Limit-Abgleich fehlt",
		}
	}
	if strings.TrimSpace(ev.Endpoint) == "" || strings.TrimSpace(target.Endpoint) == "" {
		return RateLimitAssessment{
			Status: RateLimitStatusUnknown,
			Reason: "Endpoint für Limit-Abgleich fehlt",
		}
	}
	if strings.TrimSpace(ev.Model) == "" || strings.TrimSpace(target.Model) == "" {
		return RateLimitAssessment{
			Status: RateLimitStatusUnknown,
			Reason: "Model für Limit-Abgleich fehlt",
		}
	}
	if ev.RemainingPct == nil {
		return RateLimitAssessment{
			Status: RateLimitStatusUnknown,
			Reason: "RateLimitEvidence.RemainingPct fehlt",
		}
	}

	if !strings.EqualFold(strings.TrimSpace(ev.AuthContextHash), strings.TrimSpace(target.AuthContextHash)) {
		return RateLimitAssessment{
			Status: RateLimitStatusUnknown,
			Reason: "RateLimitEvidence.AuthContextHash weicht vom Kandidaten ab",
		}
	}
	if matched, mismatchReason := evidenceMatchesTarget(ev.Endpoint, ev.Model, target); !matched {
		return RateLimitAssessment{
			Status: RateLimitStatusUnknown,
			Reason: mismatchReason,
		}
	}

	maxAge := ev.MaxAgeSeconds
	if defaultMaxAgeSeconds > 0 && (maxAge <= 0 || defaultMaxAgeSeconds < maxAge) {
		maxAge = defaultMaxAgeSeconds
	}
	if maxAge <= 0 {
		maxAge = llm.DefaultRateLimitMaxAgeSeconds
	}
	if ev.ObservedAt.After(now.Add(5 * time.Second)) {
		return RateLimitAssessment{
			Status: RateLimitStatusUnknown,
			Reason: "RateLimitEvidence.ObservedAt liegt in der Zukunft",
		}
	}
	if now.Sub(ev.ObservedAt) > time.Duration(maxAge)*time.Second {
		return RateLimitAssessment{
			Status: RateLimitStatusUnknown,
			Reason: fmt.Sprintf("RateLimitEvidence älter als MaxAgeSeconds (%ds)", maxAge),
		}
	}
	if !ev.ResetAt.IsZero() && !now.Before(ev.ResetAt) {
		return RateLimitAssessment{
			Status: RateLimitStatusUnknown,
			Reason: "RateLimitEvidence.ResetAt bereits erreicht oder überschritten",
		}
	}

	if *ev.RemainingPct <= 0 {
		return RateLimitAssessment{
			Status:   RateLimitStatusLimit,
			Excluded: true,
			Reason:   "Rate-Limit laut frischer RateLimitEvidence erschöpft",
		}
	}
	return RateLimitAssessment{
		Status:   RateLimitStatusAvailable,
		Excluded: false,
		Reason:   "Rate-Limit-Kapazität verfügbar",
	}
}

// ResolveCascadeCandidates löst Config.Cascade gegen Core-Konfiguration, Presets und Trigger-Profile auf.
func ResolveCascadeCandidates(cfg Config, coreCfg *core.Config, trigger string) []CascadeCandidate {
	if len(cfg.Cascade) == 0 {
		return nil
	}

	trigKey := strings.TrimSpace(trigger)
	trigSpec, hasTrigSpec := findModelTriggerSpec(cfg.Models, trigKey)

	out := make([]CascadeCandidate, 0, len(cfg.Cascade))
	for _, rawEntry := range cfg.Cascade {
		entry := strings.TrimSpace(rawEntry)
		if entry == "" {
			continue
		}

		var (
			provName  string
			model     string
			reasoning string
			body      map[string]any
		)

		if entrySpec, ok := findModelTriggerSpec(cfg.Models, entry); ok {
			provName = strings.TrimSpace(entrySpec.Provider)
			model = strings.TrimSpace(entrySpec.Model)
			reasoning = strings.TrimSpace(entrySpec.Reasoning)
			if entrySpec.Body != nil {
				body = llm.CloneAnyValue(entrySpec.Body).(map[string]any)
			}
			if provName == "" {
				provName = entry
			}
		} else if coreCfg != nil {
			if _, exists := coreCfg.Provider(entry); exists {
				provName = entry
			}
		}

		if provName == "" {
			if slash := strings.IndexByte(entry, '/'); slash > 0 {
				provName = strings.TrimSpace(entry[:slash])
				model = strings.TrimSpace(entry[slash+1:])
			} else {
				provName = entry
			}
		}

		prov := resolveCascadeProvider(coreCfg, provName)
		if model == "" && hasTrigSpec && (trigSpec.Provider == "" || strings.EqualFold(trigSpec.Provider, provName)) {
			model = strings.TrimSpace(trigSpec.Model)
		}
		if model == "" && coreCfg != nil {
			if rawModel, ok := coreCfg.Get("providers", provName, "model"); ok {
				if s, ok := rawModel.(string); ok {
					model = strings.TrimSpace(s)
				}
			}
		}
		if hasTrigSpec && (trigSpec.Provider == "" || strings.EqualFold(trigSpec.Provider, provName)) {
			if reasoning == "" {
				reasoning = strings.TrimSpace(trigSpec.Reasoning)
			}
			if body == nil && trigSpec.Body != nil {
				body = llm.CloneAnyValue(trigSpec.Body).(map[string]any)
			}
		}

		inactive := false
		if prov.Extras != nil {
			if disabled, ok := prov.Extras["review_disabled"].(bool); ok && disabled {
				inactive = true
			}
			if suspended, ok := prov.Extras["review_suspended"].(bool); ok && suspended {
				inactive = true
			}
		}

		out = append(out, CascadeCandidate{
			Name:      entry,
			Provider:  prov,
			Model:     model,
			Reasoning: reasoning,
			Body:      body,
			Inactive:  inactive,
		})
	}
	return out
}

func findModelTriggerSpec(models map[string]ModelTriggerConfig, key string) (ModelTriggerConfig, bool) {
	if len(models) == 0 || strings.TrimSpace(key) == "" {
		return ModelTriggerConfig{}, false
	}
	if spec, ok := models[key]; ok {
		return spec, true
	}
	for k, spec := range models {
		if strings.EqualFold(strings.TrimSpace(k), strings.TrimSpace(key)) {
			return spec, true
		}
	}
	return ModelTriggerConfig{}, false
}

func resolveCascadeProvider(coreCfg *core.Config, provName string) llm.Provider {
	if coreCfg != nil {
		if p, ok := llm.ProviderFromConfig(coreCfg, provName); ok {
			return p
		}
	}
	if p, ok := llm.Presets.Get(provName); ok {
		return p
	}
	p := llm.Provider{Name: provName}
	p.Normalize()
	return p
}

// CandidateAttempt protokolliert einen einzelnen geprüften oder übersprungenen Kandidaten.
type CandidateAttempt struct {
	Candidate        string           `json:"candidate"`
	Provider         string           `json:"provider"`
	Model            string           `json:"model"`
	Vendor           string           `json:"vendor"`
	Endpoint         string           `json:"endpoint,omitempty"`
	Active           bool             `json:"active"`
	Checked          bool             `json:"checked"`
	Independent      bool             `json:"independent"`
	IndependenceOpen bool             `json:"independenceOpen,omitempty"`
	SameVendorDiff   bool             `json:"sameVendorDifferentModel,omitempty"`
	AuthStatus       string           `json:"authStatus,omitempty"`
	AuthContextHash  string           `json:"authContextHash,omitempty"`
	RateLimitStatus  RateLimitStatus  `json:"rateLimitStatus,omitempty"`
	Outcome          CandidateOutcome `json:"outcome"`
	ErrorCode        string           `json:"errorCode,omitempty"`
	Reason           string           `json:"reason,omitempty"`
	RateLimits       *llm.RateLimits  `json:"rateLimits,omitempty"`
}

// LimitSelfReviewDecision beschreibt das Ergebnis der strengen limitSelfReview-Prüfung.
type LimitSelfReviewDecision struct {
	Allowed    bool   `json:"allowed"`
	LimitCount int    `json:"limitCount"`
	Reason     string `json:"reason"`
}

// CascadeInvokeResult kapselt die Rückgabe eines erfolgreichen Kandidatenaufrufs.
type CascadeInvokeResult struct {
	Response   llm.Response    `json:"response"`
	RateLimits *llm.RateLimits `json:"rateLimits,omitempty"`
	Verdict    string          `json:"verdict,omitempty"`
	Payload    any             `json:"payload,omitempty"`
}

// CascadeInvokeFunc führt den isolierten Review-Aufruf für einen gewählten Kandidaten aus.
type CascadeInvokeFunc func(ctx context.Context, cand CascadeCandidate) (CascadeInvokeResult, error)

// CascadeRequest bündelt alle Eingaben für die Kaskaden-Selektion und -Ausführung.
type CascadeRequest struct {
	Stage                         Stage                    `json:"stage"`
	Trigger                       string                   `json:"trigger,omitempty"`
	WriterVendors                 []string                 `json:"writerVendors"`
	WriterModels                  []string                 `json:"writerModels,omitempty"`
	AllowSameVendorDifferentModel bool                     `json:"allowSameVendorDifferentModel,omitempty"`
	UserApproval                  *UserApproval            `json:"userApproval,omitempty"`
	Candidates                    []CascadeCandidate       `json:"candidates,omitempty"`
	SharedLimitScopes             []SharedLimitScope       `json:"sharedLimitScopes,omitempty"`
	RateLimitEvidences            []*llm.RateLimitEvidence `json:"rateLimitEvidences,omitempty"`
	Invoke                        CascadeInvokeFunc        `json:"-"`
}

// CascadeResult enthält das ausgewählte Ergebnis, alle geprüften Kandidaten und den limitSelfReview-Status.
type CascadeResult struct {
	Selected                     *CandidateAttempt       `json:"selected,omitempty"`
	Response                     *CascadeInvokeResult    `json:"response,omitempty"`
	CandidatesTried              []CandidateAttempt      `json:"candidatesTried,omitempty"`
	UsedSameVendorDifferentModel bool                    `json:"usedSameVendorDifferentModel,omitempty"`
	LimitSelfReview              LimitSelfReviewDecision `json:"limitSelfReview"`
}

// CascadeSelector wählt unabhängige Reviewer entlang Config.Cascade unter Durchsetzung von
// llm.auth_ready, Vendor-Unabhängigkeit, RateLimitEvidence-Abgleich, getrennten Budgets
// und limitSelfReview-Regeln.
type CascadeSelector struct {
	Config          Config
	CoreConfig      *core.Config
	Client          *llm.Client
	Hooks           *core.HookRegistry
	Now             func() time.Time
	WithTimeout     func(context.Context, time.Duration) (context.Context, context.CancelFunc)
	RateLimitsFunc  func(context.Context, CascadeCandidate) (*llm.RateLimits, error)
	SupportsTrigger func(CascadeCandidate, string) bool
	Invoke          CascadeInvokeFunc
}

func (s *CascadeSelector) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now()
	}
	return time.Now().UTC()
}

func (s *CascadeSelector) withTimeout(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if s != nil && s.WithTimeout != nil {
		return s.WithTimeout(parent, d)
	}
	return context.WithTimeout(parent, d)
}

func (s *CascadeSelector) hooks() *core.HookRegistry {
	if s != nil && s.Hooks != nil {
		return s.Hooks
	}
	if s != nil && s.Client != nil && s.Client.Hooks != nil {
		return s.Client.Hooks
	}
	return core.Hooks
}

func (s *CascadeSelector) authClient() *llm.Client {
	if s != nil && s.Client != nil {
		return s.Client
	}
	return llm.NewClient(s.CoreConfig, s.hooks(), nil)
}

func (s *CascadeSelector) resolveCandidates(req CascadeRequest) []CascadeCandidate {
	if len(req.Candidates) > 0 {
		out := make([]CascadeCandidate, len(req.Candidates))
		for i, c := range req.Candidates {
			out[i] = c.Clone()
		}
		return out
	}
	return ResolveCascadeCandidates(s.Config, s.CoreConfig, req.Trigger)
}

func (s *CascadeSelector) fetchRateLimits(ctx context.Context, cand CascadeCandidate) (*llm.RateLimits, error) {
	if s != nil && s.RateLimitsFunc != nil {
		return s.RateLimitsFunc(ctx, cand)
	}
	handled := false
	res, err := s.hooks().InvokeContext(ctx, "llm.rate_limits", nil, cand.Provider, cand.Model, &handled)
	if err != nil {
		return nil, err
	}
	switch v := res.(type) {
	case *llm.RateLimits:
		return v.Clone(), nil
	case llm.RateLimits:
		cp := v.Clone()
		return cp, nil
	default:
		return nil, nil
	}
}

func (s *CascadeSelector) assessRateLimits(
	ctx context.Context,
	cand CascadeCandidate,
	authRes llm.AuthReadiness,
	req CascadeRequest,
) (RateLimitAssessment, *llm.RateLimits) {
	target := RateLimitTarget{
		Endpoint:          candidateEndpoint(cand),
		AuthContextHash:   authRes.AuthContextHash,
		Model:             cand.Model,
		SharedLimitScopes: req.SharedLimitScopes,
		SharedModels:      cand.SharedModels,
		SharedEndpoints:   cand.SharedEndpoints,
	}

	now := s.now()
	var (
		hookRL    *llm.RateLimits
		evidences []*llm.RateLimitEvidence
	)
	if rl, err := s.fetchRateLimits(ctx, cand); err == nil && rl != nil {
		hookRL = rl
		if rl.Evidence != nil {
			evidences = append(evidences, rl.Evidence.Clone())
		}
	}
	for _, ev := range req.RateLimitEvidences {
		if ev != nil {
			evidences = append(evidences, ev.Clone())
		}
	}

	best := RateLimitAssessment{
		Status: RateLimitStatusUnknown,
		Reason: "keine passende RateLimitEvidence vorhanden",
	}
	for _, ev := range evidences {
		ass := EvaluateRateLimitEvidence(ev, target, now, s.Config.RateLimitMaxAgeSeconds)
		if ass.Excluded {
			return ass, hookRL
		}
		if ass.Status == RateLimitStatusAvailable {
			best = ass
		} else if best.Status == RateLimitStatusUnknown && ass.Reason != "" {
			best = ass
		}
	}
	return best, hookRL
}

// PreflightCandidates prüft alle Kandidaten entlang Config.Cascade nicht-interaktiv
// auf Vendor-Unabhängigkeit, llm.auth_ready und RateLimitEvidence ohne LLM-Aufruf.
func (s *CascadeSelector) PreflightCandidates(ctx context.Context, req CascadeRequest) ([]CandidateAttempt, error) {
	if s == nil {
		return nil, errors.New("CascadeSelector darf nicht nil sein")
	}
	if err := s.Config.Validate(); err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	candidates := s.resolveCandidates(req)
	out := make([]CandidateAttempt, 0, len(candidates))
	authCli := s.authClient()

	for _, cand := range candidates {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		vr := ResolveVendor(s.Config, cand.Provider.Name, cand.Model)
		ind := CheckVendorIndependence(req.WriterVendors, vr.Vendor)
		att := CandidateAttempt{
			Candidate:        cand.Name,
			Provider:         vr.Provider,
			Model:            cand.Model,
			Vendor:           vr.Vendor,
			Endpoint:         candidateEndpoint(cand),
			Active:           cand.IsActive(),
			Checked:          true,
			Independent:      ind.Independent,
			IndependenceOpen: ind.Open,
		}
		if !cand.IsActive() {
			att.Outcome = CandidateInactive
			att.Reason = "Kandidat ist inaktiv"
			out = append(out, att)
			continue
		}
		if !ind.Independent {
			att.Outcome = CandidateNotIndependent
			att.Reason = ind.Reason
			out = append(out, att)
			continue
		}
		if cand.UnsupportedTrigger || (s.SupportsTrigger != nil && !s.SupportsTrigger(cand, req.Trigger)) {
			att.Outcome = CandidateUnsupportedTrigger
			att.Reason = "Trigger wird vom Kandidaten nicht unterstützt"
			out = append(out, att)
			continue
		}

		authRes := authCli.CheckAuthReady(ctx, cand.Provider)
		if err := ctx.Err(); err != nil {
			return out, err
		}
		att.AuthStatus = authRes.Status
		att.AuthContextHash = authRes.AuthContextHash
		if authRes.Status == llm.AuthStatusExcluded {
			att.Outcome = CandidateExcludedAuth
			att.Reason = authRes.Reason
			out = append(out, att)
			continue
		}

		rlAss, rl := s.assessRateLimits(ctx, cand, authRes, req)
		if err := ctx.Err(); err != nil {
			return out, err
		}
		att.RateLimitStatus = rlAss.Status
		att.RateLimits = rl
		if rlAss.Excluded {
			att.Outcome = CandidateLimit
			att.Reason = rlAss.Reason
			out = append(out, att)
			continue
		}

		att.Outcome = CandidateSucceeded
		att.Reason = rlAss.Reason
		out = append(out, att)
	}
	return out, nil
}

// SelectAndRun führt die vollständige Kaskaden-Selektion inklusive getrennter Timeouts
// (CandidateTimeoutSeconds je Kandidat, TotalTimeoutSeconds gesamt) sowie der abschließenden
// limitSelfReview-Auswertung durch.
func (s *CascadeSelector) SelectAndRun(ctx context.Context, req CascadeRequest) (CascadeResult, error) {
	if s == nil {
		return CascadeResult{}, errors.New("CascadeSelector darf nicht nil sein")
	}
	if err := s.Config.Validate(); err != nil {
		return CascadeResult{}, err
	}
	if !req.Stage.Valid() {
		return CascadeResult{}, fmt.Errorf("ungültige Review-Stufe %d", int(req.Stage))
	}
	if ctx == nil {
		ctx = context.Background()
	}

	invokeFn := req.Invoke
	if invokeFn == nil {
		invokeFn = s.Invoke
	}

	candidates := s.resolveCandidates(req)
	totalTimeout := time.Duration(s.Config.TotalTimeoutSeconds) * time.Second
	candTimeout := time.Duration(s.Config.CandidateTimeoutSeconds) * time.Second

	totalCtx, totalCancel := s.withTimeout(ctx, totalTimeout)
	defer totalCancel()

	sameVendorDiffAllowed := isSameVendorDifferentModelAllowed(req)
	authCli := s.authClient()

	var (
		res                        CascadeResult
		sameVendorDiffCandidates   []CascadeCandidate
		independentBudgetExhausted bool
	)

	tryCandidate := func(cand CascadeCandidate, independent, sameVendorDiff bool) (succeeded bool, canceled bool, totalTimedOut bool, err error) {
		vr := ResolveVendor(s.Config, cand.Provider.Name, cand.Model)
		att := CandidateAttempt{
			Candidate:       cand.Name,
			Provider:        vr.Provider,
			Model:           cand.Model,
			Vendor:          vr.Vendor,
			Endpoint:        candidateEndpoint(cand),
			Active:          cand.IsActive(),
			Checked:         true,
			Independent:     independent,
			SameVendorDiff:  sameVendorDiff,
			RateLimitStatus: RateLimitStatusUnknown,
		}

		if errors.Is(ctx.Err(), context.Canceled) {
			return false, true, false, context.Canceled
		}
		if totalCtx.Err() != nil {
			att.Checked = false
			att.Outcome = CandidateUntried
			att.Reason = "Gesamt-Timeout (totalTimeoutSeconds) vor Prüfung abgelaufen"
			res.CandidatesTried = append(res.CandidatesTried, att)
			return false, false, true, nil
		}

		if cand.UnsupportedTrigger || (s.SupportsTrigger != nil && !s.SupportsTrigger(cand, req.Trigger)) {
			att.Outcome = CandidateUnsupportedTrigger
			att.Reason = "Trigger wird vom Kandidaten nicht unterstützt"
			res.CandidatesTried = append(res.CandidatesTried, att)
			return false, false, false, nil
		}

		candCtx, candCancel := s.withTimeout(totalCtx, candTimeout)
		defer candCancel()

		authRes := authCli.CheckAuthReady(candCtx, cand.Provider)
		if errors.Is(ctx.Err(), context.Canceled) {
			return false, true, false, context.Canceled
		}
		if totalCtx.Err() != nil {
			att.Outcome = CandidateTimeout
			att.ErrorCode = "timeout"
			att.Reason = "Gesamt-Timeout (totalTimeoutSeconds) während Auth-Prüfung abgelaufen"
			res.CandidatesTried = append(res.CandidatesTried, att)
			return false, false, true, nil
		}
		if candCtx.Err() != nil {
			att.Outcome = CandidateTimeout
			att.ErrorCode = "timeout"
			att.Reason = "Kandidaten-Timeout (candidateTimeoutSeconds) während Auth-Prüfung abgelaufen"
			res.CandidatesTried = append(res.CandidatesTried, att)
			return false, false, false, nil
		}
		att.AuthStatus = authRes.Status
		att.AuthContextHash = authRes.AuthContextHash
		if authRes.Status == llm.AuthStatusExcluded {
			att.Outcome = CandidateExcludedAuth
			att.Reason = authRes.Reason
			res.CandidatesTried = append(res.CandidatesTried, att)
			return false, false, false, nil
		}

		rlAss, rl := s.assessRateLimits(candCtx, cand, authRes, req)
		if errors.Is(ctx.Err(), context.Canceled) {
			return false, true, false, context.Canceled
		}
		if totalCtx.Err() != nil {
			att.Outcome = CandidateTimeout
			att.ErrorCode = "timeout"
			att.Reason = "Gesamt-Timeout (totalTimeoutSeconds) während Rate-Limit-Prüfung abgelaufen"
			res.CandidatesTried = append(res.CandidatesTried, att)
			return false, false, true, nil
		}
		if candCtx.Err() != nil {
			att.Outcome = CandidateTimeout
			att.ErrorCode = "timeout"
			att.Reason = "Kandidaten-Timeout (candidateTimeoutSeconds) während Rate-Limit-Prüfung abgelaufen"
			res.CandidatesTried = append(res.CandidatesTried, att)
			return false, false, false, nil
		}
		att.RateLimitStatus = rlAss.Status
		att.RateLimits = rl
		if rlAss.Excluded {
			att.Outcome = CandidateLimit
			att.Reason = rlAss.Reason
			res.CandidatesTried = append(res.CandidatesTried, att)
			return false, false, false, nil
		}

		if invokeFn == nil {
			return false, false, false, errors.New("CascadeSelector erfordert eine Invoke-Funktion")
		}

		invokeRes, invokeErr := invokeFn(candCtx, cand)
		candDeadlineErr := candCtx.Err()

		if invokeErr == nil {
			att.Outcome = CandidateSucceeded
			if invokeRes.RateLimits != nil {
				att.RateLimits = invokeRes.RateLimits.Clone()
			}
			res.CandidatesTried = append(res.CandidatesTried, att)
			selectedCopy := att
			res.Selected = &selectedCopy
			res.Response = &invokeRes
			return true, false, false, nil
		}

		if errors.Is(ctx.Err(), context.Canceled) || (errors.Is(invokeErr, context.Canceled) && ctx.Err() != nil) {
			return false, true, false, context.Canceled
		}

		outcome, errCode := classifyCandidateFailure(invokeErr, candDeadlineErr, totalCtx.Err())
		att.Outcome = outcome
		att.ErrorCode = errCode
		att.Reason = core.SanitizeTerminalText(invokeErr.Error())
		res.CandidatesTried = append(res.CandidatesTried, att)

		if totalCtx.Err() != nil && !errors.Is(ctx.Err(), context.Canceled) {
			return false, false, true, nil
		}
		return false, false, false, nil
	}

	// Pass 1: Unabhängige Kandidaten anderer Vendoren entlang Config.Cascade prüfen.
	for idx, cand := range candidates {
		if errors.Is(ctx.Err(), context.Canceled) {
			return res, context.Canceled
		}

		vr := ResolveVendor(s.Config, cand.Provider.Name, cand.Model)
		ind := CheckVendorIndependence(req.WriterVendors, vr.Vendor)

		if !cand.IsActive() {
			res.CandidatesTried = append(res.CandidatesTried, CandidateAttempt{
				Candidate:        cand.Name,
				Provider:         vr.Provider,
				Model:            cand.Model,
				Vendor:           vr.Vendor,
				Endpoint:         candidateEndpoint(cand),
				Active:           false,
				Checked:          true,
				Independent:      ind.Independent,
				IndependenceOpen: ind.Open,
				Outcome:          CandidateInactive,
				Reason:           "Kandidat ist inaktiv",
			})
			continue
		}

		if !ind.Independent {
			if sameVendorDiffAllowed && !ind.Open && isDifferentModelFromWriters(cand.Model, req.WriterModels) {
				sameVendorDiffCandidates = append(sameVendorDiffCandidates, cand)
			} else {
				res.CandidatesTried = append(res.CandidatesTried, CandidateAttempt{
					Candidate:        cand.Name,
					Provider:         vr.Provider,
					Model:            cand.Model,
					Vendor:           vr.Vendor,
					Endpoint:         candidateEndpoint(cand),
					Active:           true,
					Checked:          true,
					Independent:      false,
					IndependenceOpen: ind.Open,
					Outcome:          CandidateNotIndependent,
					Reason:           ind.Reason,
				})
			}
			continue
		}

		if independentBudgetExhausted {
			res.CandidatesTried = append(res.CandidatesTried, CandidateAttempt{
				Candidate:   cand.Name,
				Provider:    vr.Provider,
				Model:       cand.Model,
				Vendor:      vr.Vendor,
				Endpoint:    candidateEndpoint(cand),
				Active:      true,
				Checked:     false,
				Independent: true,
				Outcome:     CandidateUntried,
				Reason:      "Gesamt-Timeout (totalTimeoutSeconds) vor Prüfung abgelaufen",
			})
			continue
		}

		succeeded, canceled, totalTimedOut, err := tryCandidate(cand, true, false)
		if err != nil {
			return res, err
		}
		if canceled {
			return res, context.Canceled
		}
		if succeeded {
			return res, nil
		}
		if totalTimedOut {
			independentBudgetExhausted = true
			for remIdx := idx + 1; remIdx < len(candidates); remIdx++ {
				rem := candidates[remIdx]
				if !rem.IsActive() {
					continue
				}
				remVR := ResolveVendor(s.Config, rem.Provider.Name, rem.Model)
				remInd := CheckVendorIndependence(req.WriterVendors, remVR.Vendor)
				if remInd.Independent || remInd.Open {
					res.CandidatesTried = append(res.CandidatesTried, CandidateAttempt{
						Candidate:        rem.Name,
						Provider:         remVR.Provider,
						Model:            rem.Model,
						Vendor:           remVR.Vendor,
						Endpoint:         candidateEndpoint(rem),
						Active:           true,
						Checked:          false,
						Independent:      remInd.Independent,
						IndependenceOpen: remInd.Open,
						Outcome:          CandidateUntried,
						Reason:           "Gesamt-Timeout (totalTimeoutSeconds) vor Prüfung abgelaufen",
					})
				}
			}
			break
		}
	}

	// Pass 2: Falls zulässig (Stufe 2 regulär oder Stufe 3 mit Override-Grund),
	// auf gleiche Vendoren mit abweichendem Modell zurückfallen.
	if !independentBudgetExhausted && len(sameVendorDiffCandidates) > 0 && totalCtx.Err() == nil {
		for _, cand := range sameVendorDiffCandidates {
			succeeded, canceled, totalTimedOut, err := tryCandidate(cand, false, true)
			if err != nil {
				return res, err
			}
			if canceled {
				return res, context.Canceled
			}
			if succeeded {
				res.UsedSameVendorDifferentModel = true
				return res, nil
			}
			if totalTimedOut {
				break
			}
		}
	}

	// Pass 3: Kein Kandidat erfolgreich -> limitSelfReview streng bewerten.
	res.LimitSelfReview = EvaluateLimitSelfReview(req.Stage, req.WriterVendors, candidates, res.CandidatesTried, s.Config)
	return res, nil
}

func isSameVendorDifferentModelAllowed(req CascadeRequest) bool {
	if !req.AllowSameVendorDifferentModel {
		return false
	}
	switch req.Stage {
	case Stage2:
		return true
	case Stage3:
		return req.UserApproval.HasOverrideReason()
	default:
		return false
	}
}

func isDifferentModelFromWriters(candModel string, writerModels []string) bool {
	trimmedCand := strings.TrimSpace(candModel)
	if trimmedCand == "" || len(writerModels) == 0 {
		return false
	}
	normCand := NormalizeModelID(trimmedCand)
	if normCand == "" {
		return false
	}
	for _, wm := range writerModels {
		trimmedWriter := strings.TrimSpace(wm)
		if trimmedWriter == "" {
			return false
		}
		if strings.EqualFold(trimmedCand, trimmedWriter) || NormalizeModelID(trimmedWriter) == normCand {
			return false
		}
	}
	return true
}

// ClassifyCandidateError klassifiziert einen Ausführungsfehler deterministisch für candidatesTried.
func ClassifyCandidateError(err error, candCtx, totalCtx context.Context) (CandidateOutcome, string) {
	var candErr, totalErr error
	if candCtx != nil {
		candErr = candCtx.Err()
	}
	if totalCtx != nil {
		totalErr = totalCtx.Err()
	}
	return classifyCandidateFailure(err, candErr, totalErr)
}

func classifyCandidateFailure(err, candCtxErr, totalCtxErr error) (CandidateOutcome, string) {
	if err == nil {
		return CandidateSucceeded, ""
	}
	if errors.Is(err, ErrUnsupportedTrigger) {
		return CandidateUnsupportedTrigger, "unsupported_trigger"
	}

	var httpErr *llm.HTTPError
	if errors.As(err, &httpErr) && httpErr != nil {
		code := httpErr.SanitizedCode()
		switch httpErr.StatusCode {
		case http.StatusTooManyRequests:
			return CandidateLimit, code
		case http.StatusRequestTimeout:
			return CandidateTimeout, code
		default:
			if errors.Is(candCtxErr, context.DeadlineExceeded) || errors.Is(totalCtxErr, context.DeadlineExceeded) {
				return CandidateTimeout, code
			}
			return CandidateError, code
		}
	}

	if errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(candCtxErr, context.DeadlineExceeded) ||
		errors.Is(totalCtxErr, context.DeadlineExceeded) {
		return CandidateTimeout, "timeout"
	}

	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return CandidateTimeout, "timeout"
		}
		return CandidateNetworkError, "network_error"
	}

	var urlErr *url.Error
	if errors.As(err, &urlErr) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, llm.ErrUnavailable) {
		return CandidateNetworkError, "network_error"
	}

	return CandidateError, "error"
}

// EvaluateLimitSelfReview prüft die strikten Voraussetzungen für limitSelfReview:
//   - ausschließlich in Stufe 2 zulässig,
//   - bekannte, nicht-leere writerVendors[],
//   - keine aktiven Kandidaten mit offener Unabhängigkeit (unbekannter Vendor),
//   - alle aktiven Kandidaten anderer Vendoren wurden in candidatesTried tatsächlich geprüft,
//   - mindestens ein aktiver Kandidat eines anderen Vendors schied mit "limit" aus,
//   - alle übrigen aktiven Kandidaten anderer Vendoren schieden ausschließlich mit "limit",
//     "excluded_auth" oder "unsupported_trigger" aus;
//   - Same-Vendor-Fallbacks (Independent == false) zählen weder für limitCount noch als
//     Ersatz für andere Vendoren;
//   - ungeprüfte, wegen Timeout, Netzwerkfehler oder sonstiger Fehler ausgefallene Kandidaten
//     anderer Vendoren schließen limitSelfReview strikt aus.
func EvaluateLimitSelfReview(
	stage Stage,
	writerVendors []string,
	candidates []CascadeCandidate,
	candidatesTried []CandidateAttempt,
	cfg Config,
) LimitSelfReviewDecision {
	if stage != Stage2 {
		return LimitSelfReviewDecision{
			Allowed: false,
			Reason:  fmt.Sprintf("limitSelfReview ist nur in Stufe 2 zulässig (aktuell: %s)", stage.String()),
		}
	}

	if len(writerVendors) == 0 {
		return LimitSelfReviewDecision{
			Allowed: false,
			Reason:  "limitSelfReview ausgeschlossen: writerVendors ist leer",
		}
	}
	for _, wv := range writerVendors {
		norm := NormalizeVendor(wv)
		if norm == "" || norm == VendorUnknown {
			return LimitSelfReviewDecision{
				Allowed: false,
				Reason:  "limitSelfReview ausgeschlossen: writerVendors enthält unknown",
			}
		}
	}

	checkedByKey := make(map[string]CandidateAttempt, len(candidatesTried))
	limitCount := 0

	for _, att := range candidatesTried {
		if att.Outcome == CandidateInactive {
			continue
		}
		if att.Outcome == CandidateSucceeded {
			return LimitSelfReviewDecision{
				Allowed: false,
				Reason:  "limitSelfReview nicht zulässig, da ein Kandidat erfolgreich war",
			}
		}
		if att.IndependenceOpen {
			return LimitSelfReviewDecision{
				Allowed: false,
				Reason:  fmt.Sprintf("limitSelfReview ausgeschlossen: Unabhängigkeit von Kandidat %q ist offen (unbekannter Vendor)", att.Candidate),
			}
		}
		// Nur Einträge anderer Vendoren (Independent == true und kein Same-Vendor-Fallback)
		// werden für limitCount und die Ausschlussgründe berücksichtigt.
		if att.Outcome == CandidateNotIndependent || att.SameVendorDiff || !att.Independent {
			continue
		}
		if attVendor := attemptVendor(cfg, att); attVendor != "" {
			ind := CheckVendorIndependence(writerVendors, attVendor)
			if ind.Open {
				return LimitSelfReviewDecision{
					Allowed: false,
					Reason:  fmt.Sprintf("limitSelfReview ausgeschlossen: Unabhängigkeit von Kandidat %q ist offen (unbekannter Vendor)", att.Candidate),
				}
			}
			if !ind.Independent {
				continue
			}
		}
		if !att.Checked || att.Outcome == CandidateUntried {
			return LimitSelfReviewDecision{
				Allowed: false,
				Reason:  fmt.Sprintf("limitSelfReview ausgeschlossen: Kandidat %q ist ungeprüft", att.Candidate),
			}
		}

		switch att.Outcome {
		case CandidateLimit:
			limitCount++
		case CandidateExcludedAuth, CandidateUnsupportedTrigger:
		case CandidateTimeout:
			return LimitSelfReviewDecision{
				Allowed: false,
				Reason:  fmt.Sprintf("limitSelfReview ausgeschlossen: Kandidat %q fiel wegen timeout aus", att.Candidate),
			}
		case CandidateNetworkError:
			return LimitSelfReviewDecision{
				Allowed: false,
				Reason:  fmt.Sprintf("limitSelfReview ausgeschlossen: Kandidat %q fiel wegen Netzwerkfehler aus", att.Candidate),
			}
		case CandidateError:
			return LimitSelfReviewDecision{
				Allowed: false,
				Reason:  fmt.Sprintf("limitSelfReview ausgeschlossen: Kandidat %q fiel wegen Fehler (%s) aus", att.Candidate, att.ErrorCode),
			}
		default:
			return LimitSelfReviewDecision{
				Allowed: false,
				Reason:  fmt.Sprintf("limitSelfReview ausgeschlossen: unbekannter Kandidatenstatus %q", att.Outcome),
			}
		}

		key := cascadeAttemptKey(att.Candidate, att.Provider, att.Model)
		checkedByKey[key] = att
	}

	for _, cand := range candidates {
		if !cand.IsActive() {
			continue
		}
		vr := ResolveVendor(cfg, cand.Provider.Name, cand.Model)
		ind := CheckVendorIndependence(writerVendors, vr.Vendor)
		if ind.Open {
			return LimitSelfReviewDecision{
				Allowed: false,
				Reason:  fmt.Sprintf("limitSelfReview ausgeschlossen: Unabhängigkeit von Kandidat %q ist offen (unbekannter Vendor)", cand.Name),
			}
		}
		if !ind.Independent {
			continue
		}
		key := cascadeAttemptKey(cand.Name, vr.Provider, cand.Model)
		if _, ok := checkedByKey[key]; !ok {
			return LimitSelfReviewDecision{
				Allowed: false,
				Reason:  fmt.Sprintf("limitSelfReview ausgeschlossen: aktiver Kandidat %q wurde nicht geprüft", cand.Name),
			}
		}
	}

	if limitCount < 1 {
		return LimitSelfReviewDecision{
			Allowed:    false,
			LimitCount: 0,
			Reason:     "limitSelfReview ausgeschlossen: kein aktiver Kandidat anderer Vendoren schied mit limit aus",
		}
	}

	return LimitSelfReviewDecision{
		Allowed:    true,
		LimitCount: limitCount,
		Reason:     "limitSelfReview zulässig: alle aktiven Kandidaten anderer Vendoren vollständig geprüft und mindestens einer limitiert",
	}
}

func attemptVendor(cfg Config, att CandidateAttempt) string {
	if strings.TrimSpace(att.Vendor) != "" {
		return NormalizeVendor(att.Vendor)
	}
	if strings.TrimSpace(att.Provider) != "" || strings.TrimSpace(att.Model) != "" {
		return ResolveVendor(cfg, att.Provider, att.Model).Vendor
	}
	return ""
}

func cascadeAttemptKey(candidate, provider, model string) string {
	return strings.ToLower(strings.TrimSpace(candidate)) + "\x00" +
		NormalizeProviderName(provider) + "\x00" +
		strings.ToLower(strings.TrimSpace(model))
}

// ApplyTieredReasoning stuft high/xhigh bei kleinen Re-Reviews (Round >= 2,
// Stage < 3, ohne criticalGlobs-Treffer) auf medium ab, um Tokenkosten zu senken.
func ApplyTieredReasoning(candidates []CascadeCandidate, round, stage int, hasCritical bool) {
	if round < 2 || stage >= 3 || hasCritical {
		return
	}
	for i := range candidates {
		switch strings.ToLower(strings.TrimSpace(candidates[i].Reasoning)) {
		case "high", "xhigh":
			candidates[i].Reasoning = "medium"
		}
	}
}
