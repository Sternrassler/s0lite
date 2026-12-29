package cascade

import (
	"context"
	"errors"
	"fmt"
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
	case "google-interactions":
		return base + "/interactions:createPerUserQuota"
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
		out = append(out, resolveSingleCascadeCandidate(cfg, coreCfg, entry, trigSpec, hasTrigSpec))
	}
	return out
}

func resolveSingleCascadeCandidate(cfg Config, coreCfg *core.Config, entry string, trigSpec ModelTriggerConfig, hasTrigSpec bool) CascadeCandidate {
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
		if before, after, ok := strings.Cut(entry, "/"); ok && before != "" {
			provName = strings.TrimSpace(before)
			model = strings.TrimSpace(after)
		} else {
			provName = entry
		}
	}

	prov := resolveCascadeProvider(coreCfg, provName)
	trigMatches := hasTrigSpec && (trigSpec.Provider == "" || strings.EqualFold(trigSpec.Provider, provName))
	if model == "" && trigMatches {
		model = strings.TrimSpace(trigSpec.Model)
	}
	if model == "" && coreCfg != nil {
		if rawModel, ok := coreCfg.Get("providers", provName, "model"); ok {
			if s, ok := rawModel.(string); ok {
				model = strings.TrimSpace(s)
			}
		}
	}
	if trigMatches {
		if reasoning == "" {
			reasoning = strings.TrimSpace(trigSpec.Reasoning)
		}
		if body == nil && trigSpec.Body != nil {
			body = llm.CloneAnyValue(trigSpec.Body).(map[string]any)
		}
	}

	return CascadeCandidate{
		Name:      entry,
		Provider:  prov,
		Model:     model,
		Reasoning: reasoning,
		Body:      body,
		Inactive:  isCascadeProviderInactive(prov),
	}
}

func isCascadeProviderInactive(prov llm.Provider) bool {
	if prov.Extras == nil {
		return false
	}
	if disabled, ok := prov.Extras["review_disabled"].(bool); ok && disabled {
		return true
	}
	if suspended, ok := prov.Extras["review_suspended"].(bool); ok && suspended {
		return true
	}
	return false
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
	return nil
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
	res, err := s.hooks().InvokeContext(ctx, core.HookLLMRateLimits, nil, cand.Provider, cand.Model, &handled)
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

	now := core.Now(s.Now).UTC()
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
