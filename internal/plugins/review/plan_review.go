package review

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/tools"
)

const (
	// ToolReviewPlan prüft eine Plan-Datei parallel durch isolierte Goldfish-Linsen.
	ToolReviewPlan = "review_plan"

	maxPlanFileBytes    = 256 << 10 // 256 KiB
	maxContextFileBytes = 128 << 10 // 128 KiB
)

// PlanLens definiert eine einzelne, isoliert ausführbare Prüflinse für Pläne.
// Weitere Linsen können jederzeit ergänzt oder per PlanReviewRequest.Lenses übergeben werden.
type PlanLens struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	Instructions string `json:"instructions"`
}

// DefaultPlanLenses liefert die drei Standard-Goldfish-Linsen.
func DefaultPlanLenses() []PlanLens {
	return []PlanLens{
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

// PlanReviewRequest beschreibt einen parallelen Plan-Review-Lauf.
type PlanReviewRequest struct {
	RepoRoot     string
	PlanPath     string
	ContextPaths []string
	Objective    string
	Provider     llm.Provider
	Model        string
	Reasoning    string
	Lenses       []PlanLens // leer -> DefaultPlanLenses()
}

// PlanLensResult enthält das Ergebnis einer einzelnen Linse.
type PlanLensResult struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Output string `json:"output,omitempty"`
	Error  string `json:"error,omitempty"`
}

// PlanReviewReport fasst alle Linsen-Ergebnisse zusammen.
type PlanReviewReport struct {
	PlanPath     string           `json:"planPath"`
	ContextPaths []string         `json:"contextPaths,omitempty"`
	Results      []PlanLensResult `json:"results"`
	HasErrors    bool             `json:"hasErrors,omitempty"`
}

// RunPlanReview führt alle konfigurierten Linsen parallel und kontextlos via CompleteIsolated aus.
func RunPlanReview(ctx context.Context, client *llm.Client, req PlanReviewRequest) (PlanReviewReport, error) {
	if client == nil {
		return PlanReviewReport{}, errors.New("review_plan: llm.Client fehlt")
	}
	if strings.TrimSpace(req.Provider.Name) == "" || strings.TrimSpace(req.Model) == "" {
		return PlanReviewReport{}, errors.New("review_plan: Provider und Modell müssen gesetzt sein")
	}
	planText, cleanPlanPath, err := readRepoScopedFile(req.RepoRoot, req.PlanPath, maxPlanFileBytes)
	if err != nil {
		return PlanReviewReport{}, fmt.Errorf("review_plan: Plan-Datei ungültig: %w", err)
	}

	var contextBlocks []string
	var cleanCtxPaths []string
	for _, cp := range req.ContextPaths {
		if strings.TrimSpace(cp) == "" {
			continue
		}
		text, cleanCP, err := readRepoScopedFile(req.RepoRoot, cp, maxContextFileBytes)
		if err != nil {
			return PlanReviewReport{}, fmt.Errorf("review_plan: Kontextdatei %q ungültig: %w", cp, err)
		}
		cleanCtxPaths = append(cleanCtxPaths, cleanCP)
		contextBlocks = append(contextBlocks, fmt.Sprintf("### %s\n```\n%s\n```", cleanCP, text))
	}

	lenses := req.Lenses
	if len(lenses) == 0 {
		lenses = DefaultPlanLenses()
	}

	results := make([]PlanLensResult, len(lenses))
	var wg sync.WaitGroup
	for i, lens := range lenses {
		wg.Add(1)
		go func(idx int, l PlanLens) {
			defer wg.Done()
			userPrompt := buildPlanLensUserPrompt(cleanPlanPath, planText, contextBlocks, req.Objective, l)
			resp, err := client.CompleteIsolated(ctx, llm.Request{
				Provider: req.Provider,
				Model:    req.Model,
				Messages: []llm.Message{
					{
						Role: "system",
						Content: "Du bist ein unabhängiger, kontextloser Plan-Reviewer (Goldfish). " +
							"Du arbeitest read-only und hast keinen Zugriff auf den früheren Chat. " +
							"Antworte auf Deutsch, knapp, präzise und belegt.",
					},
					{Role: "user", Content: userPrompt},
				},
			})
			res := PlanLensResult{ID: l.ID, Title: l.Title}
			if err != nil {
				res.Error = err.Error()
			} else {
				res.Output = strings.TrimSpace(resp.Message.Text())
			}
			results[idx] = res
		}(i, lens)
	}
	wg.Wait()

	hasErrors := false
	for _, r := range results {
		if r.Error != "" {
			hasErrors = true
			break
		}
	}
	return PlanReviewReport{
		PlanPath:     cleanPlanPath,
		ContextPaths: cleanCtxPaths,
		Results:      results,
		HasErrors:    hasErrors,
	}, nil
}

func buildPlanLensUserPrompt(planPath, planText string, contextBlocks []string, objective string, lens PlanLens) string {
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
	absTarget := filepath.Join(absRoot, cleaned)
	relCheck, err := filepath.Rel(absRoot, absTarget)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(os.PathSeparator)) {
		return "", "", fmt.Errorf("Pfad %q verlässt das Repo", relPath)
	}
	info, err := os.Stat(absTarget)
	if err != nil {
		return "", "", err
	}
	if info.IsDir() {
		return "", "", fmt.Errorf("Pfad %q ist ein Verzeichnis", cleaned)
	}
	if info.Size() > maxBytes {
		return "", "", fmt.Errorf("Datei %q überschreitet Limit (%d > %d Bytes)", cleaned, info.Size(), maxBytes)
	}
	data, err := os.ReadFile(absTarget)
	if err != nil {
		return "", "", err
	}
	return string(data), filepath.ToSlash(cleaned), nil
}

func filterPlanLenses(ids []string) ([]PlanLens, error) {
	defaults := DefaultPlanLenses()
	if len(ids) == 0 {
		return defaults, nil
	}
	byID := make(map[string]PlanLens, len(defaults))
	for _, l := range defaults {
		byID[strings.ToLower(l.ID)] = l
	}
	var out []PlanLens
	for _, raw := range ids {
		key := strings.ToLower(strings.TrimSpace(raw))
		if key == "" {
			continue
		}
		l, ok := byID[key]
		if !ok {
			return nil, fmt.Errorf("unbekannte Plan-Linse %q", raw)
		}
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
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"plan_path":     map[string]any{"type": "string", "description": "Relativer Pfad zur Plan-Datei im Repo."},
				"context_paths": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optionale relative Pfade referenzierter Dateien."},
				"objective":     map[string]any{"type": "string", "description": "Optionale kurze Zielsetzung."},
				"lenses":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optionale Auswahl von Linsen-IDs (Standard: comprehension, facts_risk, readiness)."},
			},
			"required": []string{"plan_path"},
		},
		Run: e.runReviewPlanTool,
	}
}

func (e *Extension) runReviewPlanTool(ctx context.Context, args map[string]any) (tools.Result, error) {
	if failRes, ok := e.guardToolActive(); !ok {
		return failRes, nil
	}
	planPath := argString(args, "plan_path")
	objective := argString(args, "objective")
	var ctxPaths, lensIDs []string
	if raw, ok := args["context_paths"].([]any); ok {
		for _, item := range raw {
			if s, ok := item.(string); ok {
				ctxPaths = append(ctxPaths, s)
			}
		}
	}
	if raw, ok := args["lenses"].([]any); ok {
		for _, item := range raw {
			if s, ok := item.(string); ok {
				lensIDs = append(lensIDs, s)
			}
		}
	}
	rc, _, err := e.effectiveConfig()
	if err != nil {
		return failToolResult(err), nil
	}
	coreCfg := e.config()
	candidates := e.resolveCandidatesWithFallback(rc, coreCfg, "stage2")
	var chosen *CascadeCandidate
	for i := range candidates {
		if !candidates[i].Inactive && strings.TrimSpace(candidates[i].Provider.Name) != "" && strings.TrimSpace(candidates[i].Model) != "" {
			chosen = &candidates[i]
			break
		}
	}
	if chosen == nil {
		return failToolResult(errors.New("review_plan: kein aktiver Reviewer-Kandidat konfiguriert")), nil
	}
	lenses, err := filterPlanLenses(lensIDs)
	if err != nil {
		return failToolResult(err), nil
	}
	rep, err := RunPlanReview(ctx, e.client(), PlanReviewRequest{
		RepoRoot:     e.resolveRepoRoot(ctx),
		PlanPath:     planPath,
		ContextPaths: ctxPaths,
		Objective:    objective,
		Provider:     chosen.Provider,
		Model:        chosen.Model,
		Reasoning:    chosen.Reasoning,
		Lenses:       lenses,
	})
	if err != nil {
		return failToolResult(err), nil
	}
	encoded, mErr := marshalToolJSON(rep)
	if mErr != nil {
		return failToolResult(mErr), nil
	}
	return tools.Result{
		Text: encoded,
		OK:   tools.BoolPtr(!rep.HasErrors),
	}, nil
}
