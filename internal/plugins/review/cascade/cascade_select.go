package cascade

import (
	"context"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// CandidateOutcome beschreibt das Prüfergebnis eines Review-Kandidaten in der Kaskade.

type cascadeRunContext struct {
	s           *CascadeSelector
	ctx         context.Context
	req         CascadeRequest
	invokeFn    CascadeInvokeFunc
	totalCtx    context.Context
	candTimeout time.Duration
	authCli     *llm.Client
	res         *CascadeResult
}

func (r *cascadeRunContext) tryCandidate(cand CascadeCandidate, independent, sameVendorDiff bool) (succeeded bool, canceled bool, totalTimedOut bool, err error) {
	vr := ResolveVendor(r.s.Config, cand.Provider.Name, cand.Model)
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

	if errors.Is(r.ctx.Err(), context.Canceled) {
		return false, true, false, context.Canceled
	}
	if r.totalCtx.Err() != nil {
		att.Checked = false
		att.Outcome = CandidateUntried
		att.Reason = "Gesamt-Timeout (totalTimeoutSeconds) vor Prüfung abgelaufen"
		r.res.CandidatesTried = append(r.res.CandidatesTried, att)
		return false, false, true, nil
	}

	if cand.UnsupportedTrigger || (r.s.SupportsTrigger != nil && !r.s.SupportsTrigger(cand, r.req.Trigger)) {
		att.Outcome = CandidateUnsupportedTrigger
		att.Reason = "Trigger wird vom Kandidaten nicht unterstützt"
		r.res.CandidatesTried = append(r.res.CandidatesTried, att)
		return false, false, false, nil
	}

	candCtx, candCancel := r.s.withTimeout(r.totalCtx, r.candTimeout)
	defer candCancel()

	authRes := r.authCli.CheckAuthReady(candCtx, cand.Provider)
	if errors.Is(r.ctx.Err(), context.Canceled) {
		return false, true, false, context.Canceled
	}
	if r.totalCtx.Err() != nil {
		att.Outcome = CandidateTimeout
		att.ErrorCode = "timeout"
		att.Reason = "Gesamt-Timeout (totalTimeoutSeconds) während Auth-Prüfung abgelaufen"
		r.res.CandidatesTried = append(r.res.CandidatesTried, att)
		return false, false, true, nil
	}
	if candCtx.Err() != nil {
		att.Outcome = CandidateTimeout
		att.ErrorCode = "timeout"
		att.Reason = "Kandidaten-Timeout (candidateTimeoutSeconds) während Auth-Prüfung abgelaufen"
		r.res.CandidatesTried = append(r.res.CandidatesTried, att)
		return false, false, false, nil
	}
	att.AuthStatus = authRes.Status
	att.AuthContextHash = authRes.AuthContextHash
	if authRes.Status == llm.AuthStatusExcluded {
		att.Outcome = CandidateExcludedAuth
		att.Reason = authRes.Reason
		r.res.CandidatesTried = append(r.res.CandidatesTried, att)
		return false, false, false, nil
	}

	rlAss, rl := r.s.assessRateLimits(candCtx, cand, authRes, r.req)
	if errors.Is(r.ctx.Err(), context.Canceled) {
		return false, true, false, context.Canceled
	}
	if r.totalCtx.Err() != nil {
		att.Outcome = CandidateTimeout
		att.ErrorCode = "timeout"
		att.Reason = "Gesamt-Timeout (totalTimeoutSeconds) während Rate-Limit-Prüfung abgelaufen"
		r.res.CandidatesTried = append(r.res.CandidatesTried, att)
		return false, false, true, nil
	}
	if candCtx.Err() != nil {
		att.Outcome = CandidateTimeout
		att.ErrorCode = "timeout"
		att.Reason = "Kandidaten-Timeout (candidateTimeoutSeconds) während Rate-Limit-Prüfung abgelaufen"
		r.res.CandidatesTried = append(r.res.CandidatesTried, att)
		return false, false, false, nil
	}
	att.RateLimitStatus = rlAss.Status
	att.RateLimits = rl
	if rlAss.Excluded {
		att.Outcome = CandidateLimit
		att.Reason = rlAss.Reason
		r.res.CandidatesTried = append(r.res.CandidatesTried, att)
		return false, false, false, nil
	}

	if r.invokeFn == nil {
		return false, false, false, errors.New("CascadeSelector erfordert eine Invoke-Funktion")
	}

	invokeRes, invokeErr := r.invokeFn(candCtx, cand)
	candDeadlineErr := candCtx.Err()

	if invokeErr == nil {
		att.Outcome = CandidateSucceeded
		if invokeRes.RateLimits != nil {
			att.RateLimits = invokeRes.RateLimits.Clone()
		}
		r.res.CandidatesTried = append(r.res.CandidatesTried, att)
		selectedCopy := att
		r.res.Selected = &selectedCopy
		r.res.Response = &invokeRes
		return true, false, false, nil
	}

	if errors.Is(r.ctx.Err(), context.Canceled) || (errors.Is(invokeErr, context.Canceled) && r.ctx.Err() != nil) {
		return false, true, false, context.Canceled
	}

	outcome, errCode := classifyCandidateFailure(invokeErr, candDeadlineErr, r.totalCtx.Err())
	att.Outcome = outcome
	att.ErrorCode = errCode
	att.Reason = termtext.SanitizeTerminalText(invokeErr.Error())
	r.res.CandidatesTried = append(r.res.CandidatesTried, att)

	if r.totalCtx.Err() != nil && !errors.Is(r.ctx.Err(), context.Canceled) {
		return false, false, true, nil
	}
	return false, false, false, nil
}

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

	runner := &cascadeRunContext{
		s:           s,
		ctx:         ctx,
		req:         req,
		invokeFn:    invokeFn,
		totalCtx:    totalCtx,
		candTimeout: candTimeout,
		authCli:     authCli,
		res:         &res,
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

		succeeded, canceled, totalTimedOut, err := runner.tryCandidate(cand, true, false)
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
			succeeded, canceled, totalTimedOut, err := runner.tryCandidate(cand, false, true)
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
	normCand := normalizeModelID(trimmedCand)
	if normCand == "" {
		return false
	}
	for _, wm := range writerModels {
		trimmedWriter := strings.TrimSpace(wm)
		if trimmedWriter == "" {
			return false
		}
		if strings.EqualFold(trimmedCand, trimmedWriter) || normalizeModelID(trimmedWriter) == normCand {
			return false
		}
	}
	return true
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

	if netErr, ok := errors.AsType[net.Error](err); ok {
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
