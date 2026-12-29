package review

import (
	"context"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/plugins/review/cascade"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/redact"
	"github.com/Sternrassler/s0lite/internal/tools"
)

const (
	// ToolReviewPlan prüft eine Plan-Datei parallel durch isolierte Goldfish-Linsen.
	ToolReviewPlan = "review_plan"

	// Plan-Review-Urteile je Linse und Gesamtbericht.
	PlanVerdictPass    = "pass"
	PlanVerdictBlocker = "blocker"
	PlanVerdictOpen    = "open"

	maxPlanFileBytes        = 256 << 10 // 256 KiB
	maxContextFileBytes     = 128 << 10 // 128 KiB
	maxTotalPlanReviewBytes = 512 << 10 // 512 KiB über Plan + alle Kontextdateien
)

// planLens definiert eine einzelne, isoliert ausführbare Prüflinse für Pläne.
// Weitere Linsen können jederzeit ergänzt oder per PlanReviewRequest.Lenses übergeben werden.
type planLens struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	Instructions string `json:"instructions"`
}

// defaultPlanLenses liefert die drei Standard-Goldfish-Linsen.
func defaultPlanLenses() []planLens {
	return []planLens{
		{
			ID:    "comprehension",
			Title: "Comprehension Check",
			Instructions: "Erkläre den Plan in 3–5 Sätzen in eigenen Worten. " +
				"Benenne jede Annahme oder Entscheidung, die nur mit fehlendem Chat-Kontext verständlich wäre.",
		},
		{
			ID:    "facts_risk",
			Title: "Fakten & Risiko",
			Instructions: "Prüfe jede faktische Behauptung im Plan gegen die übergebenen Dateien. " +
				"Melde Widersprüche, Edge Cases, stille Brüche im Bestand und Over-Engineering mit Datei:Zeile.",
		},
		{
			ID:    "readiness",
			Title: "Implementation Readiness",
			Instructions: "Prüfe, ob ein frischer Agent den Plan beim ersten Versuch sauber umsetzen kann. " +
				"Wenn nicht, nenne fehlende Angaben, unklare Schnittstellen oder fehlende Tests als Blocker.",
		},
	}
}

// planReviewRequest beschreibt einen parallelen Plan-Review-Lauf.
type planReviewSnapshot struct {
	cleanPlanPath  string
	cleanCtxPaths  []string
	numberedPlan   string
	contextBlocks  []string
	sanObjective   string
	redactedInputs bool
}

type planReviewRequest struct {
	RepoRoot     string
	PlanPath     string
	ContextPaths []string
	Objective    string
	Provider     llm.Provider
	Model        string
	Reasoning    string
	Body         map[string]any
	Lenses       []planLens // leer -> DefaultPlanLenses()
	Hooks        *core.HookRegistry
	snapshot     *planReviewSnapshot
}

type planLensUsageRecord struct {
	provider string
	model    string
	usage    llm.Usage
	hasUsage bool
}

func hasAnyLLMUsage(u llm.Usage) bool {
	return u.PromptTokens > 0 ||
		u.CompletionTokens > 0 ||
		u.TotalTokens > 0 ||
		u.CachedTokens > 0 ||
		u.CacheWriteTokens > 0 ||
		u.CacheWriteLongTokens > 0 ||
		u.ReportedCostUSD != nil
}

func cloneLLMUsage(u llm.Usage) llm.Usage {
	cp := u
	if u.ReportedCostUSD != nil {
		v := *u.ReportedCostUSD
		cp.ReportedCostUSD = &v
	}
	return cp
}

// planLensResult enthält das Ergebnis einer einzelnen Linse.
type planLensResult struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Verdict string `json:"verdict"` // pass | blocker | open
	Output  string `json:"output,omitempty"`
	Error   string `json:"error,omitempty"`
	callErr error
}

// planReviewReport fasst alle Linsen-Ergebnisse zusammen.
type planReviewReport struct {
	PlanPath           string           `json:"planPath"`
	ContextPaths       []string         `json:"contextPaths,omitempty"`
	Reviewer           string           `json:"reviewer,omitempty"`
	Provider           string           `json:"provider,omitempty"`
	Model              string           `json:"model,omitempty"`
	SameVendorFallback bool             `json:"sameVendorFallback,omitempty"`
	Verdict            string           `json:"verdict"` // pass | blocker | open
	Results            []planLensResult `json:"results"`
	RedactedInputs     bool             `json:"redactedInputs,omitempty"`
	HasErrors          bool             `json:"hasErrors,omitempty"`
}

func preparePlanReviewSnapshot(repoRoot, planPath string, contextPaths []string, objective string) (*planReviewSnapshot, error) {
	planText, cleanPlanPath, err := readRepoScopedFile(repoRoot, planPath, maxPlanFileBytes)
	if err != nil {
		return nil, fmt.Errorf("review_plan: Plan-Datei ungültig: %w", err)
	}
	var redactedInputs bool
	sanPlan := redact.Scan(planText)
	if sanPlan.Redacted {
		redactedInputs = true
	}
	numberedPlan := formatWithLineNumbers(sanPlan.Text)

	sanObjective := ""
	if strings.TrimSpace(objective) != "" {
		so := redact.Scan(strings.TrimSpace(objective))
		if so.Redacted {
			redactedInputs = true
		}
		sanObjective = so.Text
	}

	totalBytes := int64(len(sanObjective)) + int64(len(cleanPlanPath)) + int64(len(numberedPlan)) + 64
	if totalBytes > maxTotalPlanReviewBytes {
		return nil, fmt.Errorf("review_plan: Gesamtgröße überschreitet Limit (%d > %d Bytes)", totalBytes, maxTotalPlanReviewBytes)
	}

	var contextBlocks []string
	var cleanCtxPaths []string
	seenCtx := make(map[string]struct{}, len(contextPaths))
	for _, cp := range contextPaths {
		if strings.TrimSpace(cp) == "" {
			continue
		}
		cleanedKey := filepath.ToSlash(filepath.Clean(strings.TrimSpace(cp)))
		if _, dup := seenCtx[cleanedKey]; dup {
			continue
		}
		seenCtx[cleanedKey] = struct{}{}

		text, cleanCP, err := readRepoScopedFile(repoRoot, cp, maxContextFileBytes)
		if err != nil {
			return nil, fmt.Errorf("review_plan: Kontextdatei %q ungültig: %w", cp, err)
		}
		if _, dup := seenCtx[cleanCP]; dup && cleanCP != cleanedKey {
			continue
		}
		seenCtx[cleanCP] = struct{}{}

		sanCtx := redact.Scan(text)
		if sanCtx.Redacted {
			redactedInputs = true
		}
		block := fmt.Sprintf("### %s\n```\n%s\n```", cleanCP, formatWithLineNumbers(sanCtx.Text))
		totalBytes += int64(len(block)) + 2
		if totalBytes > maxTotalPlanReviewBytes {
			return nil, fmt.Errorf("review_plan: Gesamtgröße überschreitet Limit (%d > %d Bytes)", totalBytes, maxTotalPlanReviewBytes)
		}
		cleanCtxPaths = append(cleanCtxPaths, cleanCP)
		contextBlocks = append(contextBlocks, block)
	}

	return &planReviewSnapshot{
		cleanPlanPath:  cleanPlanPath,
		cleanCtxPaths:  cleanCtxPaths,
		numberedPlan:   numberedPlan,
		contextBlocks:  contextBlocks,
		sanObjective:   sanObjective,
		redactedInputs: redactedInputs,
	}, nil
}

// runPlanReview führt alle konfigurierten Linsen parallel und kontextlos via CompleteIsolated aus.
func runPlanReview(ctx context.Context, client *llm.Client, req planReviewRequest) (planReviewReport, error) {
	if client == nil {
		return planReviewReport{}, errors.New("review_plan: llm.Client fehlt")
	}
	if strings.TrimSpace(req.Provider.Name) == "" || strings.TrimSpace(req.Model) == "" {
		return planReviewReport{}, errors.New("review_plan: Provider und Modell müssen gesetzt sein")
	}
	snap := req.snapshot
	if snap == nil {
		var snapErr error
		snap, snapErr = preparePlanReviewSnapshot(req.RepoRoot, req.PlanPath, req.ContextPaths, req.Objective)
		if snapErr != nil {
			return planReviewReport{}, snapErr
		}
	}
	cleanPlanPath := snap.cleanPlanPath
	cleanCtxPaths := snap.cleanCtxPaths
	numberedPlan := snap.numberedPlan
	contextBlocks := snap.contextBlocks
	sanObjective := snap.sanObjective
	redactedInputs := snap.redactedInputs

	lenses := deduplicatePlanLenses(req.Lenses)
	if len(lenses) == 0 {
		lenses = defaultPlanLenses()
	}

	hooks := req.Hooks
	if hooks == nil {
		hooks = client.Hooks
	}

	results := make([]planLensResult, len(lenses))
	usages := make([]planLensUsageRecord, len(lenses))
	var wg sync.WaitGroup
	for i, lens := range lenses {
		wg.Add(1)
		go func(idx int, l planLens) {
			defer wg.Done()
			res := planLensResult{ID: l.ID, Title: l.Title, Verdict: PlanVerdictOpen}
			userPrompt := buildPlanLensUserPrompt(cleanPlanPath, numberedPlan, contextBlocks, sanObjective, l)
			msgs := []llm.Message{
				{
					Role: llm.RoleSystem,
					Content: "Du bist ein unabhängiger, kontextloser Plan-Reviewer (Goldfish). " +
						"Du arbeitest read-only und hast keinen Zugriff auf den früheren Chat. " +
						"Antworte auf Deutsch, knapp, präzise und belegt. " +
						"Schließe zwingend mit genau einer Zeile im Format `Urteil: pass`, `Urteil: blocker` oder `Urteil: open` ab.",
				},
				{Role: llm.RoleUser, Content: userPrompt},
			}
			builder := llm.NewReviewRequestBuilder(req.Provider, req.Model).
				WithMessages(msgs).
				WithTriggerBody(req.Body).
				WithReasoning(strings.TrimSpace(req.Reasoning))
			builtReq, buildErr := builder.Build()
			if buildErr != nil {
				res.Error = redact.Scan(buildErr.Error()).Text
				res.callErr = buildErr
				results[idx] = res
				return
			}
			delete(builtReq.Body, "tools")
			builtReq.Tools = nil

			resp, callErr := client.CompleteIsolated(ctx, builtReq)
			if hasAnyLLMUsage(resp.Usage) {
				providerName := strings.TrimSpace(resp.Provider)
				if providerName == "" {
					providerName = strings.TrimSpace(req.Provider.Name)
				}
				modelName := strings.TrimSpace(resp.Model)
				if modelName == "" {
					modelName = strings.TrimSpace(req.Model)
				}
				usages[idx] = planLensUsageRecord{
					provider: providerName,
					model:    modelName,
					usage:    cloneLLMUsage(resp.Usage),
					hasUsage: true,
				}
			}
			if callErr != nil {
				res.Error = redact.Scan(callErr.Error()).Text
				res.callErr = callErr
				results[idx] = res
				return
			}
			output := strings.TrimSpace(resp.Message.Text())
			if output == "" {
				res.Error = "leere Antwort der Linse"
				results[idx] = res
				return
			}
			sanOut := redact.Scan(output).Text
			res.Output = sanOut
			res.Verdict = parsePlanLensVerdict(output)
			results[idx] = res
		}(i, lens)
	}
	wg.Wait()

	if hooks != nil {
		for _, u := range usages {
			if u.hasUsage {
				_, _ = hooks.InvokeContext(ctx, core.HookReviewUsage, nil, u.provider, u.model, u.usage)
			}
		}
	}

	hasErrors := false
	hasBlocker := false
	hasOpen := false
	for _, r := range results {
		if r.Error != "" {
			hasErrors = true
		}
		switch r.Verdict {
		case PlanVerdictBlocker:
			hasBlocker = true
		case PlanVerdictOpen:
			hasOpen = true
		}
	}
	verdict := PlanVerdictPass
	switch {
	case hasBlocker:
		verdict = PlanVerdictBlocker
	case hasErrors || hasOpen:
		verdict = PlanVerdictOpen
	}

	return planReviewReport{
		PlanPath:       cleanPlanPath,
		ContextPaths:   cleanCtxPaths,
		Provider:       req.Provider.Name,
		Model:          req.Model,
		Verdict:        verdict,
		Results:        results,
		RedactedInputs: redactedInputs,
		HasErrors:      hasErrors,
	}, nil
}

func formatWithLineNumbers(text string) string {
	lines := strings.Split(text, "\n")
	var b strings.Builder
	for i, line := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%4d: %s", i+1, line)
	}
	return b.String()
}

func parsePlanLensVerdict(output string) string {
	lines := strings.Split(output, "\n")
	lastNonEmpty := ""
	for _, line := range slices.Backward(lines) {
		line := strings.TrimSpace(line)
		if line != "" {
			lastNonEmpty = line
			break
		}
	}
	if lastNonEmpty == "" {
		return PlanVerdictOpen
	}
	line := strings.Trim(lastNonEmpty, "*_`# ")
	lower := strings.ToLower(line)
	var val string
	switch {
	case strings.HasPrefix(lower, "urteil:"):
		val = strings.TrimSpace(lower[len("urteil:"):])
	case strings.HasPrefix(lower, "verdict:"):
		val = strings.TrimSpace(lower[len("verdict:"):])
	default:
		return PlanVerdictOpen
	}
	val = strings.Trim(val, "*_`.,; ")
	switch val {
	case PlanVerdictPass, PlanVerdictBlocker, PlanVerdictOpen:
		return val
	default:
		return PlanVerdictOpen
	}
}

func deduplicatePlanLenses(lenses []planLens) []planLens {
	if len(lenses) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(lenses))
	out := make([]planLens, 0, len(lenses))
	for _, l := range lenses {
		key := strings.ToLower(strings.TrimSpace(l.ID))
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, l)
	}
	return out
}

func buildPlanLensUserPrompt(planPath, planText string, contextBlocks []string, objective string, lens planLens) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Linse: %s (%s)\n%s\n\n", lens.Title, lens.ID, lens.Instructions)
	if strings.TrimSpace(objective) != "" {
		fmt.Fprintf(&b, "## Zielsetzung\n%s\n\n", strings.TrimSpace(objective))
	}
	fmt.Fprintf(&b, "## Plan-Datei: %s\n```markdown\n%s\n```\n", planPath, planText)
	if len(contextBlocks) > 0 {
		b.WriteString("\n## Referenzierte Dateien\n")
		b.WriteString(strings.Join(contextBlocks, "\n\n"))
		b.WriteByte('\n')
	}
	return b.String()
}

func readRepoScopedFile(repoRoot, relPath string, maxBytes int64) (string, string, error) {
	if strings.TrimSpace(repoRoot) == "" {
		return "", "", errors.New("Repo-Root fehlt")
	}
	cleaned := filepath.Clean(strings.TrimSpace(relPath))
	if cleaned == "." || cleaned == "" || filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(os.PathSeparator)) {
		return "", "", fmt.Errorf("Pfad %q muss relativ innerhalb des Repos liegen", relPath)
	}
	absRoot, err := filepath.Abs(repoRoot)
	if err != nil {
		return "", "", err
	}
	root, err := os.OpenRoot(absRoot)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = root.Close() }()

	linfo, err := root.Lstat(cleaned)
	if err != nil {
		return "", "", err
	}
	if linfo.IsDir() {
		return "", "", fmt.Errorf("Pfad %q ist ein Verzeichnis", cleaned)
	}
	if !linfo.Mode().IsRegular() {
		return "", "", fmt.Errorf("Pfad %q ist keine reguläre Datei", cleaned)
	}

	f, err := root.Open(cleaned)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return "", "", err
	}
	if info.IsDir() {
		return "", "", fmt.Errorf("Pfad %q ist ein Verzeichnis", cleaned)
	}
	if !info.Mode().IsRegular() {
		return "", "", fmt.Errorf("Pfad %q ist keine reguläre Datei", cleaned)
	}
	if info.Size() > maxBytes {
		return "", "", fmt.Errorf("Datei %q überschreitet Limit (%d > %d Bytes)", cleaned, info.Size(), maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return "", "", err
	}
	if int64(len(data)) > maxBytes {
		return "", "", fmt.Errorf("Datei %q überschreitet Limit (> %d Bytes)", cleaned, maxBytes)
	}
	return string(data), filepath.ToSlash(cleaned), nil
}

func filterPlanLenses(ids []string) ([]planLens, error) {
	defaults := defaultPlanLenses()
	if len(ids) == 0 {
		return defaults, nil
	}
	byID := make(map[string]planLens, len(defaults))
	for _, l := range defaults {
		byID[strings.ToLower(l.ID)] = l
	}
	seen := make(map[string]struct{}, len(ids))
	var out []planLens
	for _, raw := range ids {
		key := strings.ToLower(strings.TrimSpace(raw))
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		l, ok := byID[key]
		if !ok {
			return nil, fmt.Errorf("unbekannte Plan-Linse %q", raw)
		}
		seen[key] = struct{}{}
		out = append(out, l)
	}
	if len(out) == 0 {
		return defaults, nil
	}
	return out, nil
}

func (e *Extension) reviewPlanTool() tools.Tool {
	return tools.Tool{
		Name:        ToolReviewPlan,
		Description: "Prüft eine Plan-Datei parallel durch isolierte Goldfish-Linsen (comprehension, facts_risk, readiness) ohne Chat-Historie.",
		Parameters: tools.ObjectSchema(map[string]tools.Prop{
			"plan_path":                         tools.StringProp("Relativer Pfad zur Plan-Datei im Repo."),
			"context_paths":                     tools.StringArrayProp("Optionale relative Pfade referenzierter Dateien."),
			"objective":                         tools.StringProp("Optionale kurze Zielsetzung."),
			"lenses":                            tools.StringArrayProp("Optionale Auswahl von Linsen-IDs (Standard: comprehension, facts_risk, readiness)."),
			"allow_same_vendor_different_model": tools.BoolProp("Erlaubt Same-Vendor-Different-Model-Fallback für das Plan-Review."),
		}, "plan_path"),
		Run: e.runReviewPlanTool,
	}
}

func (e *Extension) runReviewPlanTool(ctx context.Context, args map[string]any) (tools.Result, error) {
	if failRes, ok := e.guardToolActive(); !ok {
		return failRes, nil
	}
	planPath := tools.StringArg(args, "plan_path")
	objective := tools.StringArg(args, "objective")
	allowSameVendor := tools.BoolArg(args, "allow_same_vendor_different_model")
	ctxPaths, _ := tools.StringSliceArg(args, "context_paths", false)
	lensIDs, _ := tools.StringSliceArg(args, "lenses", false)
	rc, _, err := e.effectiveConfig()
	if err != nil {
		return failToolResult(err), nil
	}
	lenses, err := filterPlanLenses(lensIDs)
	if err != nil {
		return failToolResult(err), nil
	}

	coreCfg := e.config()
	repoRoot := e.resolveRepoRoot(ctx)
	taskID, taskErr := e.resolveTaskID(ctx, "")
	if taskErr != nil {
		return failToolResult(taskErr), nil
	}
	writerSnap := e.tracker().Snapshot(taskID)
	snap, snapErr := preparePlanReviewSnapshot(repoRoot, planPath, ctxPaths, objective)
	if snapErr != nil {
		return failToolResult(snapErr), nil
	}
	candidates := e.resolveCandidatesWithFallback(rc, coreCfg, "stage2")

	sel := &cascade.CascadeSelector{
		Config:     rc,
		CoreConfig: coreCfg,
		Client:     e.client(),
		Hooks:      e.hooks(),
		Now:        e.now,
	}
	var (
		bestPartial       *planReviewReport
		bestPartialErrors int
	)
	cascadeRes, selErr := sel.SelectAndRun(ctx, cascade.CascadeRequest{
		Stage:                         cascade.Stage2,
		Trigger:                       "stage2",
		WriterVendors:                 writerSnap.WriterVendors,
		WriterModels:                  writerSnap.WriterModels,
		AllowSameVendorDifferentModel: allowSameVendor,
		Candidates:                    candidates,
		Invoke: func(candCtx context.Context, cand cascade.CascadeCandidate) (cascade.CascadeInvokeResult, error) {
			if until, ok := e.checkRateLimitCooldown(cand.Name, e.now()); ok {
				return cascade.CascadeInvokeResult{}, &llm.HTTPError{
					StatusCode: http.StatusTooManyRequests,
					Body:       "lokaler Rate-Limit-Cooldown bis " + until.UTC().Format(time.RFC3339),
				}
			}
			rep, runErr := runPlanReview(candCtx, e.client(), planReviewRequest{
				RepoRoot:     repoRoot,
				PlanPath:     planPath,
				ContextPaths: ctxPaths,
				Objective:    objective,
				Provider:     cand.Provider,
				Model:        cand.Model,
				Reasoning:    cand.Reasoning,
				Body:         cand.Body,
				Lenses:       lenses,
				Hooks:        e.hooks(),
				snapshot:     snap,
			})
			if runErr != nil {
				e.recordRateLimitCooldown(cand.Name, runErr, e.now())
				return cascade.CascadeInvokeResult{}, runErr
			}
			if rlErr := firstRateLimitLensError(rep.Results); rlErr != nil {
				e.recordRateLimitCooldown(cand.Name, rlErr, e.now())
			}
			if allErr := firstAllFailedLensError(rep.Results); allErr != nil {
				e.recordRateLimitCooldown(cand.Name, allErr, e.now())
				return cascade.CascadeInvokeResult{}, allErr
			}
			rep.Reviewer = cand.Name
			if failoverErr := firstPartialFailoverLensError(rep.Results); failoverErr != nil {
				errCount := countLensErrors(rep.Results)
				if bestPartial == nil || errCount < bestPartialErrors {
					cp := rep
					ind := cascade.CheckVendorIndependence(writerSnap.WriterVendors, cascade.ResolveVendor(rc, cand.Provider.Name, cand.Model).Vendor)
					cp.SameVendorFallback = !ind.Independent && !ind.Open
					bestPartial = &cp
					bestPartialErrors = errCount
				}
				return cascade.CascadeInvokeResult{}, failoverErr
			}
			return cascade.CascadeInvokeResult{
				Verdict: rep.Verdict,
				Payload: rep,
			}, nil
		},
	})
	if selErr != nil {
		return failToolResult(selErr), nil
	}
	var rep planReviewReport
	if cascadeRes.Selected == nil || cascadeRes.Response == nil {
		if bestPartial != nil {
			rep = *bestPartial
		} else {
			var reasons []string
			for _, att := range cascadeRes.CandidatesTried {
				reasons = append(reasons, fmt.Sprintf("%s=%s(%s)", att.Candidate, att.Outcome, att.Reason))
			}
			return failToolResult(fmt.Errorf("review_plan: kein unabhängiger Reviewer erfolgreich: %s", termtext.SanitizeTerminalText(redact.Scan(strings.Join(reasons, "; ")).Text))), nil
		}
	} else {
		var ok bool
		rep, ok = cascadeRes.Response.Payload.(planReviewReport)
		if !ok {
			return failToolResult(errors.New("review_plan: unerwarteter CascadeInvokeResult-Payload-Typ")), nil
		}
		if cascadeRes.Selected.SameVendorDiff {
			rep.SameVendorFallback = true
		}
	}
	encoded, mErr := marshalToolJSON(rep)
	if mErr != nil {
		return failToolResult(mErr), nil
	}
	return tools.Result{
		Text: encoded,
		OK:   new(!rep.HasErrors && rep.Verdict == PlanVerdictPass),
	}, nil
}

func firstRateLimitLensError(results []planLensResult) error {
	for _, r := range results {
		if r.callErr == nil {
			continue
		}
		var httpErr *llm.HTTPError
		if errors.As(r.callErr, &httpErr) && httpErr.StatusCode == http.StatusTooManyRequests {
			return r.callErr
		}
	}
	return nil
}

func firstAllFailedLensError(results []planLensResult) error {
	if len(results) == 0 {
		return nil
	}
	var firstErr error
	for _, r := range results {
		if r.Error == "" {
			return nil
		}
		if firstErr == nil {
			if r.callErr != nil {
				firstErr = r.callErr
			} else {
				firstErr = errors.New(r.Error)
			}
		}
	}
	if rlErr := firstRateLimitLensError(results); rlErr != nil {
		return rlErr
	}
	return firstErr
}

func firstPartialFailoverLensError(results []planLensResult) error {
	if rlErr := firstRateLimitLensError(results); rlErr != nil {
		return rlErr
	}
	for _, r := range results {
		if r.callErr == nil {
			continue
		}
		if errors.Is(r.callErr, context.DeadlineExceeded) {
			return r.callErr
		}
	}
	return nil
}

func countLensErrors(results []planLensResult) int {
	n := 0
	for _, r := range results {
		if r.Error != "" {
			n++
		}
	}
	return n
}
