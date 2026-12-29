package review

import (
	"context"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/plugins/review/cascade"
	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
	"github.com/Sternrassler/s0lite/internal/redact"
	"slices"
	"strings"

	"github.com/Sternrassler/s0lite/internal/llm"
)

const (
	// TransportNative kennzeichnet den eingebauten v1-LLM-Transport via (*llm.Client).CompleteIsolated.
	TransportNative = "native"
	// TransportCLI reserviert den Transportnamen für eine spätere CLI-Reviewer-Erweiterung.
	TransportCLI = "cli"
)

// ReviewFinding beschreibt einen strukturierten Einzelbefund eines Reviewers.
type ReviewFinding struct {
	Severity string `json:"severity,omitempty"`
	File     string `json:"file,omitempty"`
	Line     int    `json:"line,omitempty"`
	Title    string `json:"title,omitempty"`
	Detail   string `json:"detail"`
}

// BudgetUsage protokolliert den tatsächlichen Ressourcenverbrauch eines Review-Laufs.
type BudgetUsage struct {
	Steps          int `json:"steps"`
	ToolCalls      int `json:"toolCalls"`
	ReadBytes      int `json:"readBytes"`
	FilesScanned   int `json:"filesScanned"`
	DiffBytes      int `json:"diffBytes"`
	MaxToolOutUsed int `json:"maxToolOutputBytesUsed,omitempty"`
}

// ReviewerResult enthält das ausgewertete, sanitisierte Ergebnis eines einzelnen Reviewer-Laufs.
type ReviewerResult struct {
	ReviewerID             string                 `json:"reviewerId"`
	Transport              string                 `json:"transport"`
	Provider               string                 `json:"provider"`
	Model                  string                 `json:"model"`
	Vendor                 string                 `json:"vendor,omitempty"`
	Verdict                string                 `json:"verdict"`
	Summary                string                 `json:"summary,omitempty"`
	Findings               []ReviewFinding        `json:"findings,omitempty"`
	Gaps                   []string               `json:"gaps,omitempty"`
	Signals                *cascade.ReviewSignals `json:"signals,omitempty"`
	RawResponse            string                 `json:"-"`
	ReportMarkdown         string                 `json:"-"`
	PreparedPatch          string                 `json:"-"`
	DiffSHA256             string                 `json:"diffSha256,omitempty"`
	ReportFile             string                 `json:"reportFile,omitempty"`
	ReportSHA256           string                 `json:"reportSha256,omitempty"`
	CoverageDeficit        bool                   `json:"coverageDeficit"`
	CoverageDeficitReasons []string               `json:"coverageDeficitReasons,omitempty"`
	BudgetUsage            BudgetUsage            `json:"budgetUsage"`
	ErrorCode              string                 `json:"errorCode,omitempty"`
	Usage                  llm.Usage              `json:"usage"`
	RateLimits             *llm.RateLimits        `json:"rateLimits,omitempty"`
	RedactedInputs         bool                   `json:"redactedInputs,omitempty"`
	RedactedOutput         bool                   `json:"redactedOutput,omitempty"`
}

// Clone erstellt eine tiefe Kopie von ReviewerResult.
func (r ReviewerResult) Clone() ReviewerResult {
	cp := r
	cp.Findings = slices.Clone(r.Findings)
	cp.Gaps = slices.Clone(r.Gaps)
	cp.Signals = cloneReviewSignals(r.Signals)
	cp.CoverageDeficitReasons = slices.Clone(r.CoverageDeficitReasons)
	if r.RateLimits != nil {
		cp.RateLimits = r.RateLimits.Clone()
	}
	if r.Usage.ReportedCostUSD != nil {
		v := *r.Usage.ReportedCostUSD
		cp.Usage.ReportedCostUSD = &v
	}
	return cp
}

// ReviewerRequest bündelt alle Eingaben für einen einzelnen NativeTransport-Aufruf.
type ReviewerRequest struct {
	Config               cascade.Config
	ReviewerID           string
	Candidate            cascade.CascadeCandidate
	Headers              map[string]string
	MaxRetries           int
	Stage                cascade.Stage
	Trigger              string
	Round                int
	TaskID               string
	RepoID               string
	RepoRoot             string
	Objective            string
	SuccessCriteria      []string
	PreviousRunID        string
	PreviousRecord       *ReviewRecord
	SelfCheck            *cascade.SelfCheck
	SnapshotMode         string
	CommitCoverage       *gitscope.CommitCoverage
	WorkingTreeSnapshot  *gitscope.WorkingTreeSnapshot
	WorkingTreePatch     string
	AllowedReads         []string
	FailOnDisallowedDiff bool
	SystemPrompt         string
}

// NativeTransport implementiert NativeTransport (transport: "native") über
// llm.NewReviewRequestBuilder und (*llm.Client).CompleteIsolated samt lokalem Read-only-Tool-Loop.
type NativeTransport struct {
	Client *llm.Client
}

// NewNativeTransport erzeugt einen NativeTransport für den übergebenen LLM-Client.
func NewNativeTransport(client *llm.Client) *NativeTransport {
	return &NativeTransport{Client: client}
}

// RunReview führt einen vollständig isolierten Review-Lauf inklusive Vorab-Diff-Filterung,
// SanitizeAndScan, lokalem Read-only-Tool-Loop, Budget-Durchsetzung und fail-closed Urteilsauswertung aus.
func (t *NativeTransport) RunReview(ctx context.Context, req ReviewerRequest) (ReviewerResult, error) {
	if t == nil || t.Client == nil {
		return ReviewerResult{}, errors.New("NativeTransport erfordert einen nicht-leeren llm.Client")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := req.Config.Validate(); err != nil {
		return ReviewerResult{}, err
	}

	result := initReviewerResult(req)
	snap, err := resolveReviewSnapshotInput(req)
	if err != nil {
		return result, err
	}

	prevRec, prevRecordText, prevRedacted, err := loadPreviousRecordForReview(req)
	if err != nil {
		return result, err
	}
	if prevRedacted {
		result.RedactedInputs = true
	}

	policy, err := NewReadPolicy(req.Config, snap.manifest, req.AllowedReads)
	if err != nil {
		return result, err
	}
	budget := newBudgetTracker(reviewBudgetConfigForRound(req.Config, req.Round))

	preparedDiff, err := PrepareDiffForReview(ctx, DiffPrepareInput{
		Config:           req.Config,
		Policy:           policy,
		SnapshotMode:     snap.mode,
		RepoDir:          snap.repoDir,
		BaseSHA:          snap.baseSHA,
		HeadSHA:          snap.headSHA,
		Snapshot:         req.WorkingTreeSnapshot,
		Manifest:         snap.manifest,
		Patch:            snap.rawPatch,
		FailOnDisallowed: req.FailOnDisallowedDiff,
		Budget:           budget,
	})
	if err != nil {
		return result, err
	}
	result.PreparedPatch = preparedDiff.Patch
	result.DiffSHA256 = preparedDiff.DiffSHA256
	if preparedDiff.Redacted {
		result.RedactedInputs = true
	}

	executor, err := NewReviewToolExecutor(ReviewToolExecutorConfig{
		Config:       req.Config,
		Policy:       policy,
		Budget:       budget,
		SnapshotMode: snap.mode,
		RepoDir:      snap.repoDir,
		BaseSHA:      snap.baseSHA,
		HeadSHA:      snap.headSHA,
		Snapshot:     req.WorkingTreeSnapshot,
	})
	if err != nil {
		return result, err
	}

	deltaBaseSHA, deltaDiff, deltaRedacted := computeReviewDeltaDiff(ctx, req, policy, snap, prevRec)
	if deltaRedacted {
		result.RedactedInputs = true
	}

	messages, promptRedacted := buildInitialReviewMessages(req, snap.mode, preparedDiff, deltaBaseSHA, deltaDiff, prevRecordText, budget.Limits())
	if promptRedacted {
		result.RedactedInputs = true
	}

	loop := &nativeReviewLoop{
		client:   t.Client,
		req:      req,
		result:   result,
		budget:   budget,
		executor: executor,
		messages: messages,
	}
	return loop.run(ctx)
}

type reviewSnapshotInput struct {
	mode     string
	repoDir  string
	baseSHA  string
	headSHA  string
	manifest []gitscope.ManifestEntry
	rawPatch string
}

func initReviewerResult(req ReviewerRequest) ReviewerResult {
	reviewerID := strings.TrimSpace(req.ReviewerID)
	if reviewerID == "" {
		reviewerID = strings.TrimSpace(req.Candidate.Name)
	}
	if reviewerID == "" {
		reviewerID = strings.TrimSpace(req.Candidate.Provider.Name) + "/" + strings.TrimSpace(req.Candidate.Model)
	}
	vr := cascade.ResolveVendor(req.Config, req.Candidate.Provider.Name, req.Candidate.Model)
	return ReviewerResult{
		ReviewerID: reviewerID,
		Transport:  TransportNative,
		Provider:   vr.Provider,
		Model:      strings.TrimSpace(req.Candidate.Model),
		Vendor:     vr.Vendor,
		Verdict:    cascade.VerdictGestoppt,
	}
}

func resolveReviewSnapshotInput(req ReviewerRequest) (reviewSnapshotInput, error) {
	mode := strings.TrimSpace(req.SnapshotMode)
	if mode == "" {
		if req.CommitCoverage != nil {
			mode = gitscope.SnapshotModeCommit
		} else if req.WorkingTreeSnapshot != nil {
			mode = gitscope.SnapshotModeWorkingTree
		}
	}
	switch mode {
	case gitscope.SnapshotModeCommit:
		if req.CommitCoverage == nil {
			return reviewSnapshotInput{}, errors.New("Commit-Modus erfordert CommitCoverage")
		}
		repoDir := strings.TrimSpace(req.CommitCoverage.RepoDir)
		if repoDir == "" {
			repoDir = strings.TrimSpace(req.RepoRoot)
		}
		return reviewSnapshotInput{
			mode:     mode,
			repoDir:  repoDir,
			baseSHA:  req.CommitCoverage.BaseSHA,
			headSHA:  req.CommitCoverage.HeadSHA,
			manifest: req.CommitCoverage.Manifest,
			rawPatch: req.CommitCoverage.Patch,
		}, nil
	case gitscope.SnapshotModeWorkingTree:
		if req.WorkingTreeSnapshot == nil {
			return reviewSnapshotInput{}, errors.New("Arbeitsbaum-Modus erfordert WorkingTreeSnapshot")
		}
		repoDir := strings.TrimSpace(req.WorkingTreeSnapshot.RepoDir)
		if repoDir == "" {
			repoDir = strings.TrimSpace(req.RepoRoot)
		}
		return reviewSnapshotInput{
			mode:     mode,
			repoDir:  repoDir,
			manifest: req.WorkingTreeSnapshot.Manifest,
			rawPatch: req.WorkingTreePatch,
		}, nil
	default:
		return reviewSnapshotInput{}, fmt.Errorf("ungültiger snapshotMode %q (erlaubt: commit, working-tree)", mode)
	}
}

func loadPreviousRecordForReview(req ReviewerRequest) (*ReviewRecord, string, bool, error) {
	if strings.TrimSpace(req.PreviousRunID) == "" {
		if req.PreviousRecord != nil {
			return nil, "", false, errors.New("previousRecord darf nur mit expliziter previousRunId übergeben werden")
		}
		return nil, "", false, nil
	}
	var prevRec *ReviewRecord
	if req.PreviousRecord != nil {
		if req.PreviousRecord.RunID != req.PreviousRunID {
			return nil, "", false, fmt.Errorf("previousRecord.runId %q passt nicht zu previousRunId %q", req.PreviousRecord.RunID, req.PreviousRunID)
		}
		if req.RepoID != "" && req.PreviousRecord.RepoID != req.RepoID {
			return nil, "", false, fmt.Errorf("previousRecord.repoId %q passt nicht zu repoId %q", req.PreviousRecord.RepoID, req.RepoID)
		}
		if req.TaskID != "" && req.PreviousRecord.TaskID != req.TaskID {
			return nil, "", false, fmt.Errorf("previousRecord.taskId %q passt nicht zu taskId %q", req.PreviousRecord.TaskID, req.TaskID)
		}
		if err := verifyRecordDigest(req.PreviousRecord); err != nil {
			return nil, "", false, fmt.Errorf("previousRecord Integritätsprüfung fehlgeschlagen: %w", err)
		}
		prevRec = req.PreviousRecord
	} else {
		loaded, err := LoadPreviousRecord(req.Config, req.RepoRoot, req.RepoID, req.TaskID, req.PreviousRunID)
		if err != nil {
			return nil, "", false, err
		}
		prevRec = loaded
	}
	formatted, sanPrev, err := formatPreviousRecordForPrompt(prevRec)
	if err != nil {
		return nil, "", false, err
	}
	return prevRec, formatted, sanPrev.Redacted, nil
}

func reviewBudgetConfigForRound(cfg cascade.Config, round int) cascade.Config {
	if round < 2 {
		return cfg
	}
	if cfg.MaxStepsPerReview == 0 || cfg.MaxStepsPerReview > 6 {
		cfg.MaxStepsPerReview = 6
	}
	if cfg.MaxToolCallsTotal == 0 || cfg.MaxToolCallsTotal > 8 {
		cfg.MaxToolCallsTotal = 8
	}
	if cfg.MaxReadBytesTotal == 0 || cfg.MaxReadBytesTotal > 512*1024 {
		cfg.MaxReadBytesTotal = 512 * 1024
	}
	return cfg
}

func computeReviewDeltaDiff(
	ctx context.Context,
	req ReviewerRequest,
	policy ReadPolicy,
	snap reviewSnapshotInput,
	prevRec *ReviewRecord,
) (string, *PreparedDiff, bool) {
	if req.Round < 2 || snap.mode != gitscope.SnapshotModeCommit || prevRec == nil ||
		prevRec.Verdict == cascade.VerdictGestoppt || prevRec.CoverageDeficit ||
		prevRec.BaseSHA != snap.baseSHA || prevRec.HeadSHA == "" || prevRec.HeadSHA == snap.headSHA {
		return "", nil, false
	}
	if gitscope.EnsureAncestor(ctx, snap.repoDir, prevRec.HeadSHA, snap.headSHA) != nil {
		return "", nil, false
	}
	deltaCov, deltaErr := gitscope.CollectCommitCoverage(ctx, snap.repoDir, prevRec.HeadSHA, snap.headSHA)
	if deltaErr != nil {
		return "", nil, false
	}
	dp, dpErr := PrepareDiffForReview(ctx, DiffPrepareInput{
		Config:           req.Config,
		Policy:           policy,
		SnapshotMode:     gitscope.SnapshotModeCommit,
		RepoDir:          snap.repoDir,
		BaseSHA:          prevRec.HeadSHA,
		HeadSHA:          snap.headSHA,
		Manifest:         deltaCov.Manifest,
		Patch:            deltaCov.Patch,
		FailOnDisallowed: req.FailOnDisallowedDiff,
	})
	if dpErr != nil || dp.CoverageDeficit {
		return "", nil, false
	}
	return prevRec.HeadSHA, &dp, dp.Redacted
}

func buildInitialReviewMessages(
	req ReviewerRequest,
	mode string,
	preparedDiff PreparedDiff,
	deltaBaseSHA string,
	deltaDiff *PreparedDiff,
	prevRecordText string,
	limits BudgetLimits,
) ([]llm.Message, bool) {
	sanObj := redact.Scan(req.Objective)
	sanCriteria, criteriaRedacted := redact.Strings(req.SuccessCriteria)

	sysPrompt := strings.TrimSpace(req.SystemPrompt)
	if sysPrompt == "" {
		sysPrompt = defaultReviewSystemPrompt()
	}
	sysPrompt = redact.Scan(sysPrompt).Text

	userPrompt := buildReviewUserPrompt(req, mode, sanObj.Text, sanCriteria, preparedDiff, deltaBaseSHA, deltaDiff, prevRecordText, limits)
	sanUserPrompt := redact.Scan(userPrompt)

	redacted := sanObj.Redacted || criteriaRedacted || sanUserPrompt.Redacted
	return []llm.Message{
		{Role: llm.RoleSystem, Content: sysPrompt},
		{Role: llm.RoleUser, Content: sanUserPrompt.Text},
	}, redacted
}

type nativeReviewLoop struct {
	client        *llm.Client
	req           ReviewerRequest
	result        ReviewerResult
	budget        *BudgetTracker
	executor      *ReviewToolExecutor
	messages      []llm.Message
	formatRetried bool
}

func (l *nativeReviewLoop) run(ctx context.Context) (ReviewerResult, error) {
	for {
		if err := ctx.Err(); err != nil {
			return l.failTransport(err)
		}
		if err := l.budget.ConsumeStep(); err != nil {
			l.result.Verdict = cascade.VerdictOffen
			l.result.Gaps = appendUniqueString(l.result.Gaps, err.Error())
			return l.finishReport(nil)
		}

		builtReq, err := l.buildStepRequest()
		if err != nil {
			return l.failTransport(err)
		}

		resp, err := l.client.CompleteIsolated(ctx, builtReq)
		if err != nil {
			return l.failTransport(err)
		}

		accumulateLLMUsage(&l.result.Usage, resp.Usage)
		if resp.RateLimits != nil {
			l.result.RateLimits = resp.RateLimits.Clone()
		}

		if len(resp.Message.ToolCalls) > 0 {
			done, toolErr := l.handleToolCalls(ctx, resp.Message)
			if done {
				return l.result, toolErr
			}
			continue
		}

		if l.finalizeResponse(resp.Message.Text()) {
			continue
		}
		return l.finishReport(nil)
	}
}

func (l *nativeReviewLoop) buildStepRequest() (llm.Request, error) {
	finalStep := l.budget.RemainingSteps() == 0 || l.budget.RemainingToolCalls() == 0
	reqMessages := l.messages
	if finalStep && len(l.messages) > 2 {
		reqMessages = append(slices.Clone(l.messages), llm.Message{
			Role: llm.RoleUser,
			Content: "Hinweis: Das Schritt- oder Tool-Call-Budget ist erreicht. " +
				"Es stehen keine weiteren Tool-Aufrufe mehr zur Verfügung. " +
				"Gib jetzt abschließend ausschließlich das geforderte JSON-Urteil auf Basis des Diffs und deiner bisherigen Erkenntnisse aus.",
		})
	}

	builder := llm.NewReviewRequestBuilder(l.req.Candidate.Provider, l.req.Candidate.Model).
		WithMessages(reqMessages).
		WithTriggerBody(l.req.Candidate.Body).
		WithReasoning(effectiveReviewReasoning(l.req)).
		WithHeaders(l.req.Headers).
		WithMaxRetries(l.req.MaxRetries)

	builtReq, err := builder.Build()
	if err != nil {
		return llm.Request{}, err
	}
	// Body["tools"] bleibt entfernt; ausschließlich die drei Read-only-Tools werden über Request.Tools gesetzt.
	// Im letzten erlaubten Schritt oder ohne verbleibendes Tool-Budget werden keine Tools mehr angeboten,
	// damit der Reviewer sauber sein finales JSON-Urteil ausgibt.
	delete(builtReq.Body, "tools")
	if finalStep || l.formatRetried {
		builtReq.Tools = nil
		switch strings.ToLower(strings.TrimSpace(l.req.Candidate.Provider.EffectiveAPI())) {
		case "anthropic", "codex", "responses", "openai-responses", "gemini":
		default:
			if builtReq.Body["response_format"] == nil {
				builtReq.Body["response_format"] = map[string]any{"type": "json_object"}
			}
		}
	} else {
		builtReq.Tools = reviewToolDefs()
	}
	return builtReq, nil
}

func (l *nativeReviewLoop) handleToolCalls(ctx context.Context, msg llm.Message) (bool, error) {
	if l.formatRetried {
		disallowedErr := fmt.Errorf("%w: Tool-Aufruf im Format-Retry nicht erlaubt", ErrDisallowedTool)
		_, err := l.failDisallowedTool("unerwarteter Tool-Aufruf im Format-Retry fail-closed abgelehnt", disallowedErr)
		return true, err
	}
	assistantMsg := msg
	if txt := assistantMsg.Text(); txt != "" {
		sanTxt := redact.Scan(txt)
		assistantMsg.Content = sanTxt.Text
		if sanTxt.Redacted {
			l.result.RedactedOutput = true
		}
	}
	l.messages = append(l.messages, assistantMsg)

	for _, tc := range msg.ToolCalls {
		toolName := strings.TrimSpace(tc.Function.Name)
		if !isAllowedReviewTool(toolName) {
			disallowedErr := fmt.Errorf("%w: %q", ErrDisallowedTool, toolName)
			_, err := l.failDisallowedTool(fmt.Sprintf("unbekanntes oder unerlaubtes Tool %q fail-closed abgelehnt", toolName), disallowedErr)
			return true, err
		}

		toolOut, toolErr := l.executor.Execute(ctx, toolName, tc.Function.Arguments)
		if toolErr != nil {
			if errors.Is(toolErr, ErrDisallowedTool) {
				_, err := l.failDisallowedTool(fmt.Sprintf("unerlaubtes Tool %q fail-closed abgelehnt", toolName), toolErr)
				return true, err
			}
			if errors.Is(toolErr, ErrBudgetExceeded) {
				l.result.Verdict = cascade.VerdictOffen
				l.result.Gaps = appendUniqueString(l.result.Gaps, toolErr.Error())
				_, _ = l.finishReport(nil)
				return true, nil
			}
			errMsg := "FEHLER: " + redact.Scan(toolErr.Error()).Text
			toolOut, _ = l.budget.ClampToolOutput(errMsg)
		}

		l.messages = append(l.messages, llm.Message{
			Role:       llm.RoleTool,
			ToolCallID: tc.ID,
			Name:       toolName,
			Content:    toolOut,
		})
	}
	return false, nil
}

func (l *nativeReviewLoop) finalizeResponse(rawText string) bool {
	// Finale Antwort ohne Tool-Aufrufe auswerten (fail-closed).
	sanResp := redact.Scan(rawText)
	if sanResp.Redacted {
		l.result.RedactedOutput = true
	}
	l.result.RawResponse = sanResp.Text

	parsed, parseErr := parseReviewerOutput(sanResp.Text)
	if parseErr != nil {
		if !l.formatRetried && l.budget.RemainingSteps() > 0 {
			l.formatRetried = true
			l.messages = append(l.messages,
				llm.Message{Role: llm.RoleAssistant, Content: sanResp.Text},
				llm.Message{
					Role: llm.RoleUser,
					Content: "Hinweis: Deine letzte Antwort enthielt kein gültiges JSON-Urteil (" + parseErr.Error() + "). " +
						"Gib jetzt ausschließlich das strukturierte JSON-Urteil im geforderten Schema (`{\"verdict\":\"erfuellt|offen|gestoppt\",\"summary\":\"...\",\"findings\":[],\"gaps\":[],\"signals\":{...}}`) ohne weiteren Fließtext aus.",
				},
			)
			return true
		}
		l.result.Verdict = cascade.VerdictGestoppt
		l.result.Summary = sanResp.Text
		l.result.Gaps = appendUniqueString(l.result.Gaps, "fehlendes oder ungültiges Review-Urteil: "+parseErr.Error())
		return false
	}

	l.result.Verdict = parsed.Verdict
	l.result.Summary = parsed.Summary
	l.result.Findings = parsed.Findings
	l.result.Gaps = appendUniqueStrings(l.result.Gaps, parsed.Gaps)
	l.result.Signals = parsed.Signals
	return false
}

func (l *nativeReviewLoop) failTransport(err error) (ReviewerResult, error) {
	l.result.Verdict = cascade.VerdictGestoppt
	l.result.ErrorCode = sanitizeHTTPError(err)
	applyBudgetToResult(&l.result, l.budget)
	return l.result, err
}

func (l *nativeReviewLoop) failDisallowedTool(gap string, err error) (ReviewerResult, error) {
	l.result.Verdict = cascade.VerdictGestoppt
	l.result.ErrorCode = "disallowed_tool"
	l.result.Gaps = appendUniqueString(l.result.Gaps, gap)
	return l.finishReport(err)
}

func (l *nativeReviewLoop) finishReport(err error) (ReviewerResult, error) {
	applyBudgetToResult(&l.result, l.budget)
	if err == nil && l.result.CoverageDeficit && l.result.Verdict == cascade.VerdictErfuellt {
		l.result.Verdict = cascade.VerdictOffen
		l.result.Gaps = appendUniqueString(l.result.Gaps, "coverageDeficit: true verbietet Urteil erfuellt")
	}
	l.result.ReportMarkdown = renderSingleReviewerMarkdown(&l.result)
	return l.result, err
}

// parsedReviewerOutput kapselt das strukturierte Urteil einer Reviewer-Antwort.
