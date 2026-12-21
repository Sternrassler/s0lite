package review

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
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

// ScopeInput bündelt die Eingaben für die Review-Scope-Ermittlung.
type ScopeInput struct {
	Trigger         string
	BaseRef         string
	HeadRef         string
	TaskID          string
	MultipleOptions bool
	OptionsCount    int
	SelfCheck       *SelfCheck
}

// ScopeReport dokumentiert das Ergebnis einer Scope- und Stufenbewertung.
type ScopeReport struct {
	Mode                   string          `json:"mode"`
	ModeSource             string          `json:"modeSource"`
	SnapshotMode           string          `json:"snapshotMode"`
	TaskID                 string          `json:"taskId"`
	RepoID                 string          `json:"repoId"`
	BaseRef                string          `json:"baseRef,omitempty"`
	HeadRef                string          `json:"headRef,omitempty"`
	BaseSHA                string          `json:"baseSha,omitempty"`
	HeadSHA                string          `json:"headSha,omitempty"`
	SnapshotSHA256         string          `json:"snapshotSha256,omitempty"`
	Stage                  Stage           `json:"stage"`
	StageName              string          `json:"stageName"`
	EffectiveTrigger       string          `json:"effectiveTrigger,omitempty"`
	FileCount              int             `json:"fileCount"`
	BundleCount            int             `json:"bundleCount"`
	Files                  []string        `json:"files,omitempty"`
	Manifest               []ManifestEntry `json:"manifest,omitempty"`
	Bundles                []Bundle        `json:"bundles,omitempty"`
	MatchedPlanPaths       []string        `json:"matchedPlanPaths,omitempty"`
	MatchedCriticalPaths   []string        `json:"matchedCriticalPaths,omitempty"`
	MatchedStage3Paths     []string        `json:"matchedStage3Paths,omitempty"`
	RequiresLLMReview      bool            `json:"requiresLlmReview"`
	RequiresSelfCheck      bool            `json:"requiresSelfCheck"`
	SelfCheckValid         bool            `json:"selfCheckValid"`
	RequiresUserApproval   bool            `json:"requiresUserApproval"`
	UserApprovalValid      bool            `json:"userApprovalValid"`
	SecondReviewerRequired bool            `json:"secondReviewerRequired"`
	RequiredSignals        []string        `json:"requiredSignals,omitempty"`
	SuggestedRange         string          `json:"suggestedRange,omitempty"`
	DiffBytes              int             `json:"diffBytes,omitempty"`
	ScopeWarnings          []string        `json:"scopeWarnings,omitempty"`
	MissingEvidence        []string        `json:"missingEvidence,omitempty"`
	Reasons                []string        `json:"reasons,omitempty"`
	Violations             []string        `json:"violations,omitempty"`
}

// RunInput bündelt die Eingaben für einen vollständigen Review-Lauf.
type RunInput struct {
	Trigger                       string
	BaseRef                       string
	HeadRef                       string
	TaskID                        string
	Objective                     string
	SuccessCriteria               []string
	PreviousRunID                 string
	SelfCheck                     *SelfCheck
	AllowSameVendorDifferentModel bool
	MultipleOptions               bool
	OptionsCount                  int
}

// RunReport dokumentiert einen ausgeführten und veröffentlichten Review-Lauf.
type RunReport struct {
	RunID                  string             `json:"runId"`
	TaskID                 string             `json:"taskId"`
	RepoID                 string             `json:"repoId"`
	RunDir                 string             `json:"runDir"`
	RecordPath             string             `json:"recordPath"`
	DiffPatchPath          string             `json:"diffPatchPath"`
	ReportPath             string             `json:"reportPath"`
	SnapshotMode           string             `json:"snapshotMode"`
	Stage                  Stage              `json:"stage"`
	StageName              string             `json:"stageName"`
	EffectiveTrigger       string             `json:"effectiveTrigger,omitempty"`
	Verdict                string             `json:"verdict"`
	CoverageDeficit        bool               `json:"coverageDeficit"`
	CoverageDeficitReasons []string           `json:"coverageDeficitReasons,omitempty"`
	Gaps                   []string           `json:"gaps,omitempty"`
	RecordSHA256           string             `json:"recordSha256"`
	Reviewers              []ReviewerResult   `json:"reviewers,omitempty"`
	CandidatesTried        []CandidateAttempt `json:"candidatesTried,omitempty"`
	Record                 ReviewRecord       `json:"-"`
}

// VerifyReport dokumentiert das Ergebnis einer Verify-Gate-Ausführung.
type VerifyReport struct {
	TaskID           string       `json:"taskId"`
	RunID            string       `json:"runId"`
	Passed           bool         `json:"passed"`
	RunDir           string       `json:"runDir,omitempty"`
	CurrentHeadSHA   string       `json:"currentHeadSha,omitempty"`
	ArtifactFollowUp bool         `json:"artifactFollowUp,omitempty"`
	Stage            Stage        `json:"stage"`
	StageName        string       `json:"stageName"`
	Verdict          string       `json:"verdict,omitempty"`
	Violations       []string     `json:"violations,omitempty"`
	Result           VerifyResult `json:"-"`
}

type lastScopeState struct {
	seq    uint64
	report ScopeReport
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
	Input    *extensions.InputExtension
	Plugins  *core.PluginRegistry
	UI       *core.UI
	Tracker  *WriterTracker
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

	guardMu                sync.Mutex
	inFlightToolInvokes    int
	activeDeliveryCount    int
	parallelBatchRemaining int
	parallelBatchActive    bool

	instanceToken        string
	registeredAsPlugin   atomic.Bool
	initializingPlugin   atomic.Bool
	hooksRegistered      atomic.Bool
	cleanupHookInstalled atomic.Bool
	discoveredPlugins    atomic.Pointer[core.PluginRegistry]
	discoveredCfg        atomic.Pointer[core.Config]
	discoveredStore      atomic.Pointer[chat.Store]

	mu                     sync.Mutex
	hasRuntimeMode         bool
	runtimeMode            string
	runtimeModeEnvSnap     string
	providerExtrasFallback map[string]map[string]bool
	stateSeq               uint64
	hasScope               bool
	lastScope              lastScopeState
	hasRun                 bool
	lastRun                lastRunState
	lastRunByTask          map[string]RunReport
	hasVerify              bool
	lastVerify             lastVerifyState
	lastVerifiedHeadByTask map[string]string
	activeReviewer         string
	rateLimitCooldown      map[string]time.Time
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
	inp *extensions.InputExtension,
	ui *core.UI,
) *Extension {
	if hooks == nil {
		hooks = core.Hooks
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
		Config:                 cfg,
		Hooks:                  hooks,
		Kernel:                 kernel,
		Store:                  store,
		Agent:                  ag,
		Client:                 client,
		Tools:                  toolsReg,
		Input:                  inp,
		Plugins:                pluginsReg,
		UI:                     ui,
		Tracker:                NewWriterTracker(cfg, store),
		instanceToken:          fmt.Sprintf("review-%d", nextReviewInstanceID.Add(1)),
		providerExtrasFallback: make(map[string]map[string]bool),
		lastRunByTask:          make(map[string]RunReport),
	}
	return ext
}

// Plugin liefert das gebündelte Plugin s0lite/review für die globale PluginRegistry.
func Plugin() core.Plugin {
	ext := NewExtension(nil, core.Hooks, nil, nil, nil, llm.DefaultClient, tools.DefaultRegistry, nil, core.DefaultUI)
	return ext.Plugin()
}

func (e *Extension) hooks() *core.HookRegistry {
	if e != nil && e.Hooks != nil {
		return e.Hooks
	}
	return core.Hooks
}

func (e *Extension) store() *chat.Store {
	if e == nil {
		return nil
	}
	if e.Store != nil {
		return e.Store
	}
	return e.discoveredStore.Load()
}

func (e *Extension) ui() *core.UI {
	if e != nil && e.UI != nil {
		return e.UI
	}
	return core.DefaultUI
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
	return e.discoveredCfg.Load()
}

func (e *Extension) config() *core.Config {
	if cfg := e.persistentConfig(); cfg != nil {
		return cfg
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

func (e *Extension) toolsRegistry() *tools.Registry {
	if e != nil && e.Tools != nil {
		return e.Tools
	}
	if e != nil && e.Agent != nil && e.Agent.Tools != nil {
		return e.Agent.Tools
	}
	return nil
}

func (e *Extension) client() *llm.Client {
	if e != nil && e.Client != nil {
		return e.Client
	}
	if e != nil && e.Agent != nil && e.Agent.Client != nil {
		return e.Agent.Client
	}
	if h := e.hooks(); h != nil && h != core.Hooks {
		return llm.NewClient(e.config(), h, nil)
	}
	if llm.DefaultClient != nil {
		return llm.DefaultClient
	}
	return llm.NewClient(e.config(), e.hooks(), nil)
}

func (e *Extension) tracker() *WriterTracker {
	if e != nil && e.Tracker != nil {
		return e.Tracker
	}
	return NewWriterTracker(e.config(), e.store())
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

func isPluginEnabledInConfig(cfg *core.Config, name string) bool {
	if cfg == nil {
		return true
	}
	val, ok := cfg.Get("plugins", name)
	if !ok {
		return true
	}
	switch v := val.(type) {
	case bool:
		return v
	case map[string]any:
		if enabled, ok := v["enabled"].(bool); ok {
			return enabled
		}
		if disabled, ok := v["disabled"].(bool); ok {
			return !disabled
		}
	}
	return true
}

func (e *Extension) pluginRegistry() *core.PluginRegistry {
	if e == nil {
		return nil
	}
	if e.Plugins != nil {
		return e.Plugins
	}
	if e.Kernel != nil && e.Kernel.Plugins != nil {
		return e.Kernel.Plugins
	}
	return e.discoveredPlugins.Load()
}

func (e *Extension) commandInstanceToken() string {
	if e == nil {
		return ""
	}
	if e.instanceToken != "" {
		return e.instanceToken
	}
	return fmt.Sprintf("review-%p", e)
}

func (e *Extension) bindGlobalPluginsIfMatched() {
	if e == nil || e.Plugins != nil || (e.Kernel != nil && e.Kernel.Plugins != nil) {
		return
	}
	registeredInGlobal := false
	for _, p := range core.Plugins.Found("") {
		if p.Name == PluginName {
			registeredInGlobal = true
			break
		}
	}
	if !registeredInGlobal {
		return
	}
	tok := e.commandInstanceToken()
	if tok == "" {
		return
	}
	if cmd, ok := core.Commands.Find("review"); ok && cmd != nil && cmd.Extras != nil {
		if got, ok := cmd.Extras[reviewCommandInstanceKey].(string); ok && got == tok {
			e.discoveredPlugins.Store(core.Plugins)
		}
	}
}

func (e *Extension) isPluginActive() bool {
	if e == nil {
		return false
	}
	if !e.registeredAsPlugin.Load() || e.initializingPlugin.Load() {
		return true
	}
	if reg := e.pluginRegistry(); reg != nil {
		for _, p := range reg.Loaded() {
			if p.Name == PluginName {
				return true
			}
		}
		return false
	}
	if cfg := e.persistentConfig(); cfg != nil {
		return isPluginEnabledInConfig(cfg, PluginName)
	}
	if defCfg, err := core.DefaultConfig(); err == nil && defCfg != nil {
		return isPluginEnabledInConfig(defCfg, PluginName)
	}
	return true
}

// Sync synchronisiert Konfiguration, WriterTracker und Tool-Sichtbarkeit.
func (e *Extension) Sync() {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.hasRuntimeMode = false
	e.runtimeMode = ""
	e.runtimeModeEnvSnap = ""
	e.mu.Unlock()

	if e.Tracker != nil {
		e.Tracker.Config = e.config()
		_ = e.Tracker.ReloadConfig()
	}
	e.syncTools()
}

func (e *Extension) effectiveConfig() (Config, string, error) {
	coreCfg := e.config()
	rc, err := LoadConfig(coreCfg)
	if err != nil {
		return Config{}, "", err
	}

	modeSource := "Config (Default)"
	if rc.ModeFromEnv {
		modeSource = "Env"
	} else if coreCfg != nil {
		if rawMode, ok := coreCfg.Get("review", "mode"); ok && rawMode != nil {
			modeSource = "Config"
		}
	}

	envNow := strings.TrimSpace(os.Getenv(EnvReviewMode))
	e.mu.Lock()
	if e.hasRuntimeMode && e.runtimeModeEnvSnap == envNow {
		rc.Mode = e.runtimeMode
		rc.ModeFromEnv = false
		modeSource = "Laufzeit"
	}
	e.mu.Unlock()

	return rc, modeSource, nil
}

func (e *Extension) setRuntimeMode(mode string, envSnap string, active bool) {
	e.mu.Lock()
	if active {
		e.hasRuntimeMode = true
		e.runtimeMode = mode
		e.runtimeModeEnvSnap = envSnap
	} else {
		e.hasRuntimeMode = false
		e.runtimeMode = ""
		e.runtimeModeEnvSnap = ""
	}
	e.mu.Unlock()
}

func (e *Extension) resolveCandidatesWithFallback(rc Config, coreCfg *core.Config, trigger string) []CascadeCandidate {
	candidates := ResolveCascadeCandidates(rc, coreCfg, trigger)
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.providerExtrasFallback) == 0 {
		return candidates
	}
	for i := range candidates {
		normProv := NormalizeProviderName(candidates[i].Provider.Name)
		if normProv == "" {
			normProv = NormalizeProviderName(candidates[i].Name)
		}
		if flags, ok := e.providerExtrasFallback[normProv]; ok {
			if candidates[i].Provider.Extras == nil {
				candidates[i].Provider.Extras = make(map[string]any, len(flags))
			}
			disabled := false
			suspended := false
			if v, exists := flags["review_disabled"]; exists {
				candidates[i].Provider.Extras["review_disabled"] = v
				disabled = v
			} else if v, exists := candidates[i].Provider.Extras["review_disabled"].(bool); exists {
				disabled = v
			}
			if v, exists := flags["review_suspended"]; exists {
				candidates[i].Provider.Extras["review_suspended"] = v
				suspended = v
			} else if v, exists := candidates[i].Provider.Extras["review_suspended"].(bool); exists {
				suspended = v
			}
			candidates[i].Inactive = disabled || suspended
		}
	}
	return candidates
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
	out, err := runGit(ctx, cwd, "rev-parse", "--show-toplevel")
	if err == nil {
		top := strings.TrimSpace(string(out))
		if top != "" {
			return filepath.Clean(top)
		}
	}
	return cwd
}

func sameCanonicalPath(a, b string) bool {
	ca := filepath.Clean(strings.TrimSpace(a))
	cb := filepath.Clean(strings.TrimSpace(b))
	if ca == "" || cb == "" {
		return false
	}
	if aa, err := filepath.Abs(ca); err == nil {
		ca = filepath.Clean(aa)
	}
	if ab, err := filepath.Abs(cb); err == nil {
		cb = filepath.Clean(ab)
	}
	if ra, err := filepath.EvalSymlinks(ca); err == nil && strings.TrimSpace(ra) != "" {
		ca = filepath.Clean(ra)
	}
	if rb, err := filepath.EvalSymlinks(cb); err == nil && strings.TrimSpace(rb) != "" {
		cb = filepath.Clean(rb)
	}
	return ca == cb
}

func (e *Extension) resolveRepoIDForTarget(repoRoot string) string {
	if e != nil && strings.TrimSpace(e.RepoID) != "" {
		if strings.TrimSpace(e.RepoRoot) == "" || sameCanonicalPath(e.RepoRoot, repoRoot) {
			cand := strings.TrimSpace(e.RepoID)
			if ValidatePathSegment("repo-id", cand) == nil {
				return cand
			}
		}
	}
	return e.computeRepoID(repoRoot)
}

func (e *Extension) resolveRepoID(repoRoot string) string {
	if e != nil && strings.TrimSpace(e.RepoID) != "" {
		cand := strings.TrimSpace(e.RepoID)
		if ValidatePathSegment("repo-id", cand) == nil {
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
	for i := 0; i < len(base); i++ {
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
	if ValidatePathSegment("repo-id", id) != nil {
		return "repo-" + hex.EncodeToString(sum[:])[:16]
	}
	return id
}

func (e *Extension) resolveTaskID(ctx context.Context, explicit string) (string, error) {
	if s := strings.TrimSpace(explicit); s != "" {
		if err := ValidatePathSegment("task-id", s); err != nil {
			return "", err
		}
		return s, nil
	}
	if id := TaskIDFromContext(ctx); id != "" {
		if err := ValidatePathSegment("task-id", id); err == nil {
			return id, nil
		}
	}
	if e != nil && strings.TrimSpace(e.TaskID) != "" {
		id := strings.TrimSpace(e.TaskID)
		if err := ValidatePathSegment("task-id", id); err == nil {
			return id, nil
		}
	}
	if st := e.store(); st != nil {
		if id := strings.TrimSpace(st.ID()); id != "" && ValidatePathSegment("task-id", id) == nil {
			return id, nil
		}
	}
	if e != nil && e.Tracker != nil {
		if id := strings.TrimSpace(e.Tracker.ActiveTaskID()); id != "" && ValidatePathSegment("task-id", id) == nil {
			return id, nil
		}
	}
	return DefaultTaskID, nil
}

func (e *Extension) lastRunForTask(taskID string) (RunReport, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.lastRunByTask != nil {
		if rep, ok := e.lastRunByTask[taskID]; ok && rep.RunID != "" {
			return rep, true
		}
	}
	if e.hasRun && e.lastRun.report.TaskID == taskID && e.lastRun.report.RunID != "" {
		return e.lastRun.report, true
	}
	return RunReport{}, false
}

func (e *Extension) recordScope(rep ScopeReport) {
	e.mu.Lock()
	e.stateSeq++
	e.hasScope = true
	e.lastScope = lastScopeState{seq: e.stateSeq, report: rep}
	e.mu.Unlock()
}

func (e *Extension) recordRun(rep RunReport) {
	e.mu.Lock()
	e.stateSeq++
	e.hasRun = true
	e.lastRun = lastRunState{seq: e.stateSeq, report: rep}
	if e.lastRunByTask == nil {
		e.lastRunByTask = make(map[string]RunReport)
	}
	e.lastRunByTask[rep.TaskID] = rep
	e.mu.Unlock()
}

func (e *Extension) recordVerify(rep VerifyReport) {
	e.mu.Lock()
	e.stateSeq++
	e.hasVerify = true
	e.lastVerify = lastVerifyState{seq: e.stateSeq, report: rep}
	if rep.Passed && rep.TaskID != "" && IsValidSHA40(rep.CurrentHeadSHA) {
		if e.lastVerifiedHeadByTask == nil {
			e.lastVerifiedHeadByTask = make(map[string]string)
		}
		e.lastVerifiedHeadByTask[rep.TaskID] = rep.CurrentHeadSHA
	}
	e.mu.Unlock()
}
