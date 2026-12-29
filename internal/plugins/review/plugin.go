package review

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/plugins/review/cascade"
	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/tools"
)

const (
	// ToolReviewScope ermittelt Review-Scope, Stufe 0–3, Pflichtsignale und fehlende Nachweise.
	ToolReviewScope = "review_scope"
	// ToolReviewRun startet einen Review-Lauf über die Kaskade und publiziert die Artefakte.
	ToolReviewRun = "review_run"
	// ToolReviewVerify prüft den Review-Run gegen Ziel-Repo/HEAD im Verify-Gate.
	ToolReviewVerify = "review_verify"

	reviewSectionOrder       = 45
	reviewCommandInstanceKey = "_review_instance"
)

var nextReviewInstanceID atomic.Uint64

// scopeInput bündelt die Eingaben für die Review-Scope-Ermittlung.
type scopeInput struct {
	Trigger         string
	BaseRef         string
	HeadRef         string
	TaskID          string
	MultipleOptions bool
	OptionsCount    int
	SelfCheck       *cascade.SelfCheck
}

// scopeReport dokumentiert das Ergebnis einer Scope- und Stufenbewertung.
type scopeReport struct {
	Mode                   string                   `json:"mode"`
	ModeSource             string                   `json:"modeSource"`
	SnapshotMode           string                   `json:"snapshotMode"`
	TaskID                 string                   `json:"taskId"`
	RepoID                 string                   `json:"repoId"`
	BaseRef                string                   `json:"baseRef,omitempty"`
	HeadRef                string                   `json:"headRef,omitempty"`
	BaseSHA                string                   `json:"baseSha,omitempty"`
	HeadSHA                string                   `json:"headSha,omitempty"`
	SnapshotSHA256         string                   `json:"snapshotSha256,omitempty"`
	Stage                  cascade.Stage            `json:"stage"`
	StageName              string                   `json:"stageName"`
	EffectiveTrigger       string                   `json:"effectiveTrigger,omitempty"`
	FileCount              int                      `json:"fileCount"`
	BundleCount            int                      `json:"bundleCount"`
	Files                  []string                 `json:"files,omitempty"`
	Manifest               []gitscope.ManifestEntry `json:"manifest,omitempty"`
	Bundles                []gitscope.Bundle        `json:"bundles,omitempty"`
	MatchedPlanPaths       []string                 `json:"matchedPlanPaths,omitempty"`
	MatchedCriticalPaths   []string                 `json:"matchedCriticalPaths,omitempty"`
	MatchedStage3Paths     []string                 `json:"matchedStage3Paths,omitempty"`
	RequiresLLMReview      bool                     `json:"requiresLlmReview"`
	RequiresSelfCheck      bool                     `json:"requiresSelfCheck"`
	SelfCheckValid         bool                     `json:"selfCheckValid"`
	RequiresUserApproval   bool                     `json:"requiresUserApproval"`
	UserApprovalValid      bool                     `json:"userApprovalValid"`
	SecondReviewerRequired bool                     `json:"secondReviewerRequired"`
	RequiredSignals        []string                 `json:"requiredSignals,omitempty"`
	SuggestedRange         string                   `json:"suggestedRange,omitempty"`
	DiffBytes              int                      `json:"diffBytes,omitempty"`
	ScopeWarnings          []string                 `json:"scopeWarnings,omitempty"`
	MissingEvidence        []string                 `json:"missingEvidence,omitempty"`
	Reasons                []string                 `json:"reasons,omitempty"`
	Violations             []string                 `json:"violations,omitempty"`
}

// runInput bündelt die Eingaben für einen vollständigen Review-Lauf.
type runInput struct {
	Trigger                       string
	BaseRef                       string
	HeadRef                       string
	TaskID                        string
	Objective                     string
	SuccessCriteria               []string
	PreviousRunID                 string
	SelfCheck                     *cascade.SelfCheck
	AllowSameVendorDifferentModel bool
	MultipleOptions               bool
	OptionsCount                  int
}

// RunReport dokumentiert einen ausgeführten und veröffentlichten Review-Lauf.
type RunReport struct {
	RunID                  string                     `json:"runId"`
	TaskID                 string                     `json:"taskId"`
	RepoID                 string                     `json:"repoId"`
	RunDir                 string                     `json:"runDir"`
	RecordPath             string                     `json:"recordPath"`
	DiffPatchPath          string                     `json:"diffPatchPath"`
	ReportPath             string                     `json:"reportPath"`
	SnapshotMode           string                     `json:"snapshotMode"`
	Stage                  cascade.Stage              `json:"stage"`
	StageName              string                     `json:"stageName"`
	EffectiveTrigger       string                     `json:"effectiveTrigger,omitempty"`
	Verdict                string                     `json:"verdict"`
	CoverageDeficit        bool                       `json:"coverageDeficit"`
	CoverageDeficitReasons []string                   `json:"coverageDeficitReasons,omitempty"`
	Gaps                   []string                   `json:"gaps,omitempty"`
	RecordSHA256           string                     `json:"recordSha256"`
	Reviewers              []ReviewerResult           `json:"reviewers,omitempty"`
	CandidatesTried        []cascade.CandidateAttempt `json:"candidatesTried,omitempty"`
	Record                 ReviewRecord               `json:"-"`
}

// VerifyReport dokumentiert das Ergebnis einer Verify-Gate-Ausführung.
type VerifyReport struct {
	TaskID           string        `json:"taskId"`
	RunID            string        `json:"runId"`
	Passed           bool          `json:"passed"`
	RunDir           string        `json:"runDir,omitempty"`
	CurrentHeadSHA   string        `json:"currentHeadSha,omitempty"`
	ArtifactFollowUp bool          `json:"artifactFollowUp,omitempty"`
	Stage            cascade.Stage `json:"stage"`
	StageName        string        `json:"stageName"`
	Verdict          string        `json:"verdict,omitempty"`
	Violations       []string      `json:"violations,omitempty"`
	Result           VerifyResult  `json:"-"`
}

type lastScopeState struct {
	seq    uint64
	report scopeReport
}

type lastRunState struct {
	seq    uint64
	report RunReport
}

type lastVerifyState struct {
	seq    uint64
	report VerifyReport
}

// Extension integriert s0lite/review in Kernel, Commands, LLM-Tools, System-Prompt und Statusline.
type Extension struct {
	Config   *core.Config
	Hooks    *core.HookRegistry
	Kernel   *core.Kernel
	Store    *chat.Store
	Agent    *agent.Agent
	Client   *llm.Client
	Tools    *tools.Registry
	Input    core.InputPort
	Plugins  *core.PluginRegistry
	UI       *core.UI
	Tracker  *cascade.WriterTracker
	RepoRoot string
	RepoID   string
	TaskID   string
	Now      func() time.Time

	// TerminalCwdFunc liefert optional direkt das Arbeitsverzeichnis einer Terminal-Session
	// (fällt andernfalls auf den Hook "terminal.cwd" zurück).
	TerminalCwdFunc func(session int) (string, bool)
	// TerminalBusyFunc meldet optional, ob aktuell eine Terminal-Session im Vorder- oder
	// Hintergrund läuft (fällt andernfalls auf den Hook "terminal.running" zurück).
	TerminalBusyFunc func() bool

	guard     deliveryGuardState
	lifecycle pluginLifecycleState
	session   reviewSessionState
}

// NewExtension erzeugt eine konfigurierte Review-Extension.
func NewExtension(
	cfg *core.Config,
	hooks *core.HookRegistry,
	kernel *core.Kernel,
	store *chat.Store,
	ag *agent.Agent,
	client *llm.Client,
	toolsReg *tools.Registry,
	inp core.InputPort,
	ui *core.UI,
) *Extension {
	if hooks == nil {
		hooks = core.NewHookRegistry()
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	if cfg == nil && kernel != nil && kernel.Config != nil {
		cfg = kernel.Config
	}
	if toolsReg == nil && ag != nil && ag.Tools != nil {
		toolsReg = ag.Tools
	}
	if client == nil && ag != nil && ag.Client != nil {
		client = ag.Client
	}
	var pluginsReg *core.PluginRegistry
	if kernel != nil && kernel.Plugins != nil {
		pluginsReg = kernel.Plugins
	}
	ext := &Extension{
		Config:  cfg,
		Hooks:   hooks,
		Kernel:  kernel,
		Store:   store,
		Agent:   ag,
		Client:  client,
		Tools:   toolsReg,
		Input:   inp,
		Plugins: pluginsReg,
		UI:      ui,
		Tracker: cascade.NewWriterTracker(cfg, store),
		lifecycle: pluginLifecycleState{
			instanceToken: fmt.Sprintf("review-%d", nextReviewInstanceID.Add(1)),
		},
		session: reviewSessionState{
			providerExtrasFallback: make(map[string]map[string]bool),
			lastRunByTask:          make(map[string]RunReport),
		},
	}
	return ext
}

func (e *Extension) hooks() *core.HookRegistry {
	if e != nil && e.Hooks != nil {
		return e.Hooks
	}
	return nil
}

func (e *Extension) store() *chat.Store {
	if e == nil {
		return nil
	}
	if e.Store != nil {
		return e.Store
	}
	return e.lifecycle.discoveredStore.Load()
}

func (e *Extension) ui() *core.UI {
	if e == nil {
		return core.DefaultUI
	}
	return core.ResolveUI(e.UI)
}

func (e *Extension) persistentConfig() *core.Config {
	if e == nil {
		return nil
	}
	if e.Config != nil {
		return e.Config
	}
	if e.Kernel != nil && e.Kernel.Config != nil {
		return e.Kernel.Config
	}
	return e.lifecycle.discoveredCfg.Load()
}

func (e *Extension) config() *core.Config {
	return core.ResolveConfig(e.persistentConfig(), nil)
}

func (e *Extension) client() *llm.Client {
	if e != nil && e.Client != nil {
		return e.Client
	}
	if e != nil && e.Agent != nil && e.Agent.Client != nil {
		return e.Agent.Client
	}
	if h := e.hooks(); h != nil {
		return llm.NewClient(e.config(), h, nil)
	}
	if llm.DefaultClient != nil {
		return llm.DefaultClient
	}
	return llm.NewClient(e.config(), e.hooks(), nil)
}

func (e *Extension) tracker() *cascade.WriterTracker {
	if e != nil && e.Tracker != nil {
		return e.Tracker
	}
	return cascade.NewWriterTracker(e.config(), e.store())
}

func (e *Extension) now() time.Time {
	if e != nil && e.Now != nil {
		return e.Now()
	}
	return time.Now().UTC()
}

func (e *Extension) refresh() {
	if e != nil && e.Input != nil {
		e.Input.Refresh()
	}
}

func (e *Extension) pluginRegistry() *core.PluginRegistry {
	if e == nil {
		return nil
	}
	if e.Plugins != nil {
		return e.Plugins
	}
	return e.Kernel.PluginRegistry()
}

func (e *Extension) commandInstanceToken() string {
	if e == nil {
		return ""
	}
	if e.lifecycle.instanceToken != "" {
		return e.lifecycle.instanceToken
	}
	return fmt.Sprintf("review-%p", e)
}

func (e *Extension) isPluginActive() bool {
	if e == nil {
		return false
	}
	if !e.lifecycle.registeredAsPlugin.Load() || e.lifecycle.initializingPlugin.Load() {
		return true
	}
	if reg := e.pluginRegistry(); reg != nil {
		return reg.IsLoaded(cascade.PluginName)
	}
	if cfg := e.persistentConfig(); cfg != nil {
		return core.PluginEnabledInConfig(cfg, cascade.PluginName, true)
	}
	if defCfg, err := core.DefaultConfig(); err == nil && defCfg != nil {
		return core.PluginEnabledInConfig(defCfg, cascade.PluginName, true)
	}
	return true
}

// Sync synchronisiert Konfiguration, WriterTracker und Tool-Sichtbarkeit.
func (e *Extension) Sync() {
	if e == nil {
		return
	}
	e.session.resetRuntimeMode()

	if e.Tracker != nil {
		e.Tracker.Config = e.config()
		_ = e.Tracker.ReloadConfig()
	}
	e.syncTools()
}

func (e *Extension) effectiveConfig() (cascade.Config, string, error) {
	coreCfg := e.config()
	rc, err := cascade.LoadConfig(coreCfg)
	if err != nil {
		return cascade.Config{}, "", err
	}

	modeSource := "Config (Default)"
	if rc.ModeFromEnv {
		modeSource = "Env"
	} else if coreCfg != nil {
		if rawMode, ok := coreCfg.Get("review", "mode"); ok && rawMode != nil {
			modeSource = "Config"
		}
	}

	envNow := strings.TrimSpace(os.Getenv(cascade.EnvReviewMode))
	if rtMode, ok := e.session.runtimeModeForEnv(envNow); ok {
		rc.Mode = rtMode
		rc.ModeFromEnv = false
		modeSource = "Laufzeit"
	}

	return rc, modeSource, nil
}

func (e *Extension) resolveCandidatesWithFallback(rc cascade.Config, coreCfg *core.Config, trigger string) []cascade.CascadeCandidate {
	return e.session.applyProviderFallbacks(cascade.ResolveCascadeCandidates(rc, coreCfg, trigger))
}

func (e *Extension) resolveWorkingDir() string {
	if e != nil && strings.TrimSpace(e.RepoRoot) != "" {
		return filepath.Clean(strings.TrimSpace(e.RepoRoot))
	}
	if cfg := e.config(); cfg != nil && strings.TrimSpace(cfg.Cwd) != "" {
		return filepath.Clean(strings.TrimSpace(cfg.Cwd))
	}
	if st := e.store(); st != nil && strings.TrimSpace(st.Cwd()) != "" {
		return filepath.Clean(strings.TrimSpace(st.Cwd()))
	}
	if wd, err := os.Getwd(); err == nil && strings.TrimSpace(wd) != "" {
		return filepath.Clean(wd)
	}
	return "."
}

func (e *Extension) resolveRepoRoot(ctx context.Context) string {
	cwd := e.resolveWorkingDir()
	if e != nil && strings.TrimSpace(e.RepoRoot) != "" {
		return cwd
	}
	out, err := gitscope.RunGit(ctx, cwd, "rev-parse", "--show-toplevel")
	if err == nil {
		top := strings.TrimSpace(string(out))
		if top != "" {
			return filepath.Clean(top)
		}
	}
	return cwd
}

func (e *Extension) resolveRepoIDForTarget(repoRoot string) string {
	if e != nil && strings.TrimSpace(e.RepoID) != "" {
		if strings.TrimSpace(e.RepoRoot) == "" || gitscope.SameCanonicalPath(e.RepoRoot, repoRoot) {
			cand := strings.TrimSpace(e.RepoID)
			if cascade.ValidatePathSegment("repo-id", cand) == nil {
				return cand
			}
		}
	}
	return e.computeRepoID(repoRoot)
}

func (e *Extension) resolveRepoID(repoRoot string) string {
	if e != nil && strings.TrimSpace(e.RepoID) != "" {
		cand := strings.TrimSpace(e.RepoID)
		if cascade.ValidatePathSegment("repo-id", cand) == nil {
			return cand
		}
	}
	return e.computeRepoID(repoRoot)
}

func (e *Extension) computeRepoID(repoRoot string) string {
	canon := filepath.Clean(repoRoot)
	if abs, err := filepath.Abs(canon); err == nil {
		canon = filepath.Clean(abs)
	}
	if resolved, err := filepath.EvalSymlinks(canon); err == nil && strings.TrimSpace(resolved) != "" {
		canon = filepath.Clean(resolved)
	}
	base := filepath.Base(canon)
	var b strings.Builder
	for i := range len(base) {
		c := base[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	slug := strings.Trim(b.String(), "-_")
	if slug == "" {
		slug = "repo"
	}
	if len(slug) > 48 {
		slug = slug[:48]
	}
	sum := sha256.Sum256([]byte(canon))
	id := slug + "-" + hex.EncodeToString(sum[:])[:12]
	if cascade.ValidatePathSegment("repo-id", id) != nil {
		return "repo-" + hex.EncodeToString(sum[:])[:16]
	}
	return id
}

func (e *Extension) resolveTaskID(ctx context.Context, explicit string) (string, error) {
	if s := strings.TrimSpace(explicit); s != "" {
		if err := cascade.ValidatePathSegment("task-id", s); err != nil {
			return "", err
		}
		return s, nil
	}
	if id := cascade.TaskIDFromContext(ctx); id != "" {
		if err := cascade.ValidatePathSegment("task-id", id); err == nil {
			return id, nil
		}
	}
	if e != nil && strings.TrimSpace(e.TaskID) != "" {
		id := strings.TrimSpace(e.TaskID)
		if err := cascade.ValidatePathSegment("task-id", id); err == nil {
			return id, nil
		}
	}
	if st := e.store(); st != nil {
		if id := strings.TrimSpace(st.ID()); id != "" && cascade.ValidatePathSegment("task-id", id) == nil {
			return id, nil
		}
	}
	if e != nil && e.Tracker != nil {
		if id := strings.TrimSpace(e.Tracker.ActiveTaskID()); id != "" && cascade.ValidatePathSegment("task-id", id) == nil {
			return id, nil
		}
	}
	return cascade.DefaultTaskID, nil
}
