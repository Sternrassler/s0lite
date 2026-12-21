package review

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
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

type discoveredRun struct {
	runID     string
	round     int
	createdAt time.Time
	modTime   time.Time
}

func listRunsForTask(cfg Config, repoRoot, repoID, taskID string) ([]discoveredRun, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := ValidatePathSegment("task-id", taskID); err != nil {
		return nil, err
	}
	if cfg.RecordDir == RecordDirHome || repoID != "" {
		if err := ValidatePathSegment("repo-id", repoID); err != nil {
			return nil, err
		}
	}
	baseDir, err := resolveRecordBaseDir(cfg, repoRoot)
	if err != nil {
		return nil, err
	}
	dummyDir, err := cfg.ResolveRunDir(repoRoot, repoID, taskID, "placeholder")
	if err != nil {
		return nil, err
	}
	runsDir := filepath.Dir(dummyDir)
	if err := ensureNoSymlinkWithinBase(baseDir, runsDir); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(runsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}

	var out []discoveredRun
	for _, de := range entries {
		name := de.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		if ValidatePathSegment("runId", name) != nil {
			continue
		}
		runDir := filepath.Join(runsDir, name)
		info, lerr := os.Lstat(runDir)
		if lerr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			continue
		}
		recPath := filepath.Join(runDir, RecordFileName)
		recInfo, rerr := os.Lstat(recPath)
		if rerr != nil || recInfo.Mode()&os.ModeSymlink != 0 || !recInfo.Mode().IsRegular() {
			continue
		}
		item := discoveredRun{
			runID:   name,
			modTime: recInfo.ModTime(),
		}
		if rec, loadErr := LoadPreviousRecord(cfg, repoRoot, repoID, taskID, name); loadErr == nil && rec != nil {
			item.round = rec.Round
			item.createdAt = rec.CreatedAt
		}
		out = append(out, item)
	}

	slices.SortFunc(out, func(a, b discoveredRun) int {
		if !a.createdAt.IsZero() && !b.createdAt.IsZero() {
			if c := a.createdAt.Compare(b.createdAt); c != 0 {
				return c
			}
		} else if !a.createdAt.IsZero() != !b.createdAt.IsZero() {
			if a.createdAt.IsZero() {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(a.round, b.round); c != 0 {
			return c
		}
		if c := cmp.Compare(a.runID, b.runID); c != 0 {
			return c
		}
		return a.modTime.Compare(b.modTime)
	})
	return out, nil
}

func findLatestRunID(cfg Config, repoRoot, repoID, taskID string) (string, error) {
	runs, err := listRunsForTask(cfg, repoRoot, repoID, taskID)
	if err != nil {
		return "", err
	}
	if len(runs) == 0 {
		return "", nil
	}
	return runs[len(runs)-1].runID, nil
}

func findNextRound(cfg Config, repoRoot, repoID, taskID string) int {
	runs, err := listRunsForTask(cfg, repoRoot, repoID, taskID)
	if err != nil || len(runs) == 0 {
		return 1
	}
	maxRound := 0
	for _, r := range runs {
		if r.round > maxRound {
			maxRound = r.round
		}
	}
	if maxRound < len(runs) {
		maxRound = len(runs)
	}
	return maxRound + 1
}

func buildWorkingTreePatch(ctx context.Context, repoRoot string, snap *WorkingTreeSnapshot) (string, error) {
	if snap == nil || len(snap.Manifest) == 0 {
		return "", nil
	}
	var buf strings.Builder
	if snap.HeadSHA != "" {
		var trackedPaths []string
		seen := make(map[string]struct{})
		addPath := func(p string) {
			if p == "" {
				return
			}
			if _, ok := seen[p]; ok {
				return
			}
			seen[p] = struct{}{}
			trackedPaths = append(trackedPaths, p)
		}
		for _, entry := range snap.Manifest {
			if entry.Status == "?" {
				continue
			}
			addPath(entry.OldPath)
			addPath(entry.Path)
		}
		if len(trackedPaths) > 0 {
			extraCfgArgs, err := collectLocalConfigNeutralizationArgs(ctx, repoRoot)
			if err != nil {
				return "", err
			}
			diffArgs := append([]string{"--literal-pathspecs"}, buildDiffArgs(append([]string{snap.HeadSHA, "--"}, trackedPaths...)...)...)
			raw, err := runGitRaw(ctx, repoRoot, extraCfgArgs, diffArgs...)
			if err != nil {
				return "", err
			}
			buf.Write(raw)
		}
	}
	for _, entry := range snap.Manifest {
		if entry.Status != "?" && !(snap.HeadSHA == "" && entry.Status == "A") {
			continue
		}
		sf, ok := snap.File(entry.Path)
		if !ok {
			continue
		}
		if buf.Len() > 0 && !strings.HasSuffix(buf.String(), "\n") {
			buf.WriteByte('\n')
		}
		writeNewFileDiff(&buf, sf)
	}
	return buf.String(), nil
}

func writeNewFileDiff(buf *strings.Builder, sf SnapshotFile) {
	modeStr := "100644"
	if sf.Mode&0o111 != 0 {
		modeStr = "100755"
	}
	fmt.Fprintf(buf, "diff --git a/%s b/%s\n", sf.Path, sf.Path)
	fmt.Fprintf(buf, "new file mode %s\n", modeStr)
	if sf.Binary {
		fmt.Fprintf(buf, "Binary files /dev/null and b/%s differ\n", sf.Path)
		return
	}
	fmt.Fprintf(buf, "--- /dev/null\n")
	fmt.Fprintf(buf, "+++ b/%s\n", sf.Path)
	if len(sf.Content) == 0 {
		return
	}
	content := strings.ReplaceAll(string(sf.Content), "\r\n", "\n")
	hasTrailingNL := strings.HasSuffix(content, "\n")
	if hasTrailingNL {
		content = strings.TrimSuffix(content, "\n")
	}
	lines := strings.Split(content, "\n")
	fmt.Fprintf(buf, "@@ -0,0 +1,%d @@\n", len(lines))
	for _, line := range lines {
		buf.WriteByte('+')
		buf.WriteString(line)
		buf.WriteByte('\n')
	}
	if !hasTrailingNL {
		buf.WriteString("\\ No newline at end of file\n")
	}
}

func requiredSignalsForDecision(dec StageDecision) []string {
	switch dec.Stage {
	case Stage0:
		return nil
	case Stage1:
		return []string{"selfCheck"}
	case Stage2:
		return []string{"llmReview"}
	case Stage3:
		req := []string{
			"llmReview",
			"userApproval",
			"contradictionResolved",
			"providerIndependent",
			"coreAssumptionsVerified",
		}
		if dec.SecondReviewerRequired {
			req = append(req, "secondReviewer")
		}
		return req
	default:
		return nil
	}
}

func (e *Extension) evaluateScope(ctx context.Context, input ScopeInput) (ScopeReport, error) {
	if !e.isPluginActive() {
		return ScopeReport{}, errors.New("Plugin s0lite/review ist deaktiviert")
	}
	rc, modeSource, err := e.effectiveConfig()
	if err != nil {
		return ScopeReport{}, err
	}
	if rc.Mode == ModeOff {
		return ScopeReport{}, errors.New("Review ist deaktiviert (mode=off)")
	}

	repoRoot := e.resolveRepoRoot(ctx)
	repoID := e.resolveRepoID(repoRoot)
	taskID, err := e.resolveTaskID(ctx, input.TaskID)
	if err != nil {
		return ScopeReport{}, err
	}

	var (
		snapshotMode string
		baseRef      string
		headRef      string
		baseSHA      string
		headSHA      string
		snapSHA      string
		manifest     []ManifestEntry
		bundles      []Bundle
		diffBytes    int
		diffSizeErr  error
	)

	if strings.TrimSpace(input.BaseRef) != "" {
		baseRef = strings.TrimSpace(input.BaseRef)
		headRef = strings.TrimSpace(input.HeadRef)
		if headRef == "" {
			headRef = "HEAD"
		}
		cov, covErr := CollectCommitCoverage(ctx, repoRoot, baseRef, headRef)
		if covErr != nil {
			return ScopeReport{}, covErr
		}
		snapshotMode = SnapshotModeCommit
		baseRef = cov.BaseRef
		headRef = cov.HeadRef
		baseSHA = cov.BaseSHA
		headSHA = cov.HeadSHA
		manifest = cov.Manifest
		diffBytes = len(cov.Patch)
		bundles = cov.Bundles
	} else {
		snap, snapErr := CreateWorkingTreeSnapshotWithOptions(ctx, repoRoot, rc.SnapshotOptions())
		if snapErr != nil {
			return ScopeReport{}, snapErr
		}
		snapshotMode = SnapshotModeWorkingTree
		headSHA = snap.HeadSHA
		snapSHA = snap.SnapshotSHA256
		manifest = snap.Manifest
		if headSHA != "" {
			if rawDiff, dErr := runGit(ctx, repoRoot, buildDiffArgs(headSHA)...); dErr == nil {
				diffBytes = len(rawDiff)
			} else {
				diffSizeErr = dErr
			}
		} else {
			for _, sf := range snap.Files {
				diffBytes += len(sf.Content)
			}
		}
		bundles = snap.Bundles
	}

	var (
		existingApproval *UserApproval
		existingSignals  *ReviewSignals
		existingSelfChk  = input.SelfCheck
		hasValidRun      bool
		secondVerified   bool
	)
	if latestID, runErr := findLatestRunID(rc, repoRoot, repoID, taskID); runErr == nil && latestID != "" {
		if prevRec, recErr := LoadPreviousRecord(rc, repoRoot, repoID, taskID, latestID); recErr == nil && prevRec != nil {
			sameScope := (snapshotMode == SnapshotModeCommit && prevRec.SnapshotMode == SnapshotModeCommit && prevRec.EffectiveReviewedHead() == headSHA) ||
				(snapshotMode == SnapshotModeWorkingTree && prevRec.SnapshotMode == SnapshotModeWorkingTree && prevRec.SnapshotSHA256 == snapSHA)
			if sameScope {
				if existingSelfChk == nil {
					existingSelfChk = prevRec.SelfCheck
				}
				existingSignals = prevRec.Signals
				secondVerified = prevRec.SecondReviewerVerified
				if prevRec.UserApproval != nil && prevRec.UserApproval.Approved &&
					ValidateUserApprovalBinding(prevRec.UserApproval, prevRec.RunID, prevRec.RecordSHA256) == nil {
					existingApproval = prevRec.UserApproval
				}
				if prevRec.Verdict == VerdictErfuellt && !prevRec.CoverageDeficit && len(prevRec.Reviewers) > 0 {
					hasValidRun = true
				}
			}
		}
	}

	stageDec, err := EvaluateStage(rc, StageInput{
		Manifest:               manifest,
		Bundles:                bundles,
		Trigger:                input.Trigger,
		MultipleOptions:        input.MultipleOptions,
		OptionsCount:           input.OptionsCount,
		SelfCheck:              existingSelfChk,
		UserApproval:           existingApproval,
		Signals:                existingSignals,
		SecondReviewerVerified: secondVerified,
	})
	if err != nil {
		return ScopeReport{}, err
	}

	files := make([]string, 0, len(manifest))
	for _, m := range manifest {
		files = append(files, m.Path)
	}

	var missing []string
	addMissing := func(item string) {
		if item != "" && !slices.Contains(missing, item) {
			missing = append(missing, item)
		}
	}
	switch stageDec.Stage {
	case Stage1:
		if !stageDec.SelfCheckValid {
			addMissing("selfCheck")
		}
	case Stage2:
		if !hasValidRun {
			addMissing("llmReview")
		}
		if snapshotMode == SnapshotModeWorkingTree {
			addMissing("commitSnapshot")
		}
	case Stage3:
		if !hasValidRun {
			addMissing("llmReview")
		}
		if !stageDec.UserApprovalValid {
			addMissing("userApproval")
		}
		if !stageDec.Signals.ContradictionResolved {
			addMissing("contradictionResolved")
		}
		if !stageDec.EffectiveProviderIndependent {
			addMissing("providerIndependent")
		}
		if !stageDec.Signals.CoreAssumptionsVerified {
			addMissing("coreAssumptionsVerified")
		}
		if stageDec.SecondReviewerRequired && !stageDec.SecondReviewerVerified {
			addMissing("secondReviewer")
		}
		if snapshotMode == SnapshotModeWorkingTree {
			addMissing("commitSnapshot")
		}
	}

	var suggestedRange string
	e.mu.Lock()
	verifiedHead := e.lastVerifiedHeadByTask[taskID]
	e.mu.Unlock()
	if IsValidSHA40(verifiedHead) && verifiedHead != headSHA {
		suggestedRange = verifiedHead[:7] + "..HEAD"
	}
	var scopeWarnings []string
	if diffSizeErr != nil {
		scopeWarnings = append(scopeWarnings, fmt.Sprintf("Working-Tree-Diff-Größe konnte nicht ermittelt werden: %v", diffSizeErr))
	}
	if diffBytes > 48*1024 {
		scopeWarnings = append(scopeWarnings, fmt.Sprintf("Diff ist größer als 48 KiB (%d Bytes) – Review in kleinere Commit-Schritte aufteilen, um Token/Quota zu sparen.", diffBytes))
	}
	if len(manifest) > 8 {
		scopeWarnings = append(scopeWarnings, fmt.Sprintf("Scope umfasst mehr als 8 Dateien (%d) – Review in kleinere Commit-Schritte aufteilen.", len(manifest)))
	}

	rep := ScopeReport{
		SuggestedRange:         suggestedRange,
		DiffBytes:              diffBytes,
		ScopeWarnings:          scopeWarnings,
		Mode:                   rc.Mode,
		ModeSource:             modeSource,
		SnapshotMode:           snapshotMode,
		TaskID:                 taskID,
		RepoID:                 repoID,
		BaseRef:                baseRef,
		HeadRef:                headRef,
		BaseSHA:                baseSHA,
		HeadSHA:                headSHA,
		SnapshotSHA256:         snapSHA,
		Stage:                  stageDec.Stage,
		StageName:              stageDec.Stage.String(),
		EffectiveTrigger:       stageDec.EffectiveTrigger,
		FileCount:              stageDec.FileCount,
		BundleCount:            stageDec.BundleCount,
		Files:                  files,
		Manifest:               manifest,
		Bundles:                bundles,
		MatchedPlanPaths:       stageDec.MatchedPlanPaths,
		MatchedCriticalPaths:   stageDec.MatchedCriticalPaths,
		MatchedStage3Paths:     stageDec.MatchedStage3Paths,
		RequiresLLMReview:      stageDec.RequiresLLMReview,
		RequiresSelfCheck:      stageDec.RequiresSelfCheck,
		SelfCheckValid:         stageDec.SelfCheckValid,
		RequiresUserApproval:   stageDec.RequiresUserApproval,
		UserApprovalValid:      stageDec.UserApprovalValid,
		SecondReviewerRequired: stageDec.SecondReviewerRequired,
		RequiredSignals:        requiredSignalsForDecision(stageDec),
		MissingEvidence:        missing,
		Reasons:                stageDec.Reasons,
		Violations:             stageDec.Violations,
	}

	e.recordScope(rep)
	e.refresh()
	return rep, nil
}

func (e *Extension) executeRun(ctx context.Context, input RunInput) (RunReport, error) {
	if !e.isPluginActive() {
		return RunReport{}, errors.New("Plugin s0lite/review ist deaktiviert")
	}
	rc, modeSource, err := e.effectiveConfig()
	if err != nil {
		return RunReport{}, err
	}
	if rc.Mode == ModeOff {
		return RunReport{}, errors.New("Review ist deaktiviert (mode=off)")
	}

	repoRoot := e.resolveRepoRoot(ctx)
	repoID := e.resolveRepoID(repoRoot)
	taskID, err := e.resolveTaskID(ctx, input.TaskID)
	if err != nil {
		return RunReport{}, err
	}
	prevRunID := strings.TrimSpace(input.PreviousRunID)
	if prevRunID != "" {
		if err := ValidatePathSegment("runId", prevRunID); err != nil {
			return RunReport{}, err
		}
	}

	var (
		snapshotMode string
		cov          *CommitCoverage
		wtSnap       *WorkingTreeSnapshot
		wtPatch      string
		baseRef      string
		headRef      string
		baseSHA      string
		headSHA      string
		reviewedHead string
		snapSHA      string
		manifest     []ManifestEntry
		bundles      []Bundle
		rawPatch     string
	)

	if strings.TrimSpace(input.BaseRef) != "" {
		baseRef = strings.TrimSpace(input.BaseRef)
		headRef = strings.TrimSpace(input.HeadRef)
		if headRef == "" {
			headRef = "HEAD"
		}
		cov, err = CollectCommitCoverage(ctx, repoRoot, baseRef, headRef)
		if err != nil {
			return RunReport{}, err
		}
		snapshotMode = SnapshotModeCommit
		baseRef = cov.BaseRef
		headRef = cov.HeadRef
		baseSHA = cov.BaseSHA
		headSHA = cov.HeadSHA
		reviewedHead = cov.HeadSHA
		manifest = cov.Manifest
		bundles = cov.Bundles
		rawPatch = cov.Patch
	} else {
		wtSnap, err = CreateWorkingTreeSnapshotWithOptions(ctx, repoRoot, rc.SnapshotOptions())
		if err != nil {
			return RunReport{}, err
		}
		wtPatch, err = buildWorkingTreePatch(ctx, repoRoot, wtSnap)
		if err != nil {
			return RunReport{}, err
		}
		snapshotMode = SnapshotModeWorkingTree
		headSHA = wtSnap.HeadSHA
		snapSHA = wtSnap.SnapshotSHA256
		manifest = wtSnap.Manifest
		bundles = wtSnap.Bundles
		rawPatch = wtPatch
	}

	stageDec, err := EvaluateStage(rc, StageInput{
		Manifest:                      manifest,
		Bundles:                       bundles,
		Trigger:                       input.Trigger,
		MultipleOptions:               input.MultipleOptions,
		OptionsCount:                  input.OptionsCount,
		SelfCheck:                     input.SelfCheck,
		AllowSameVendorDifferentModel: input.AllowSameVendorDifferentModel,
	})
	if err != nil {
		return RunReport{}, err
	}

	writerSnap := e.tracker().Snapshot(taskID)
	round := findNextRound(rc, repoRoot, repoID, taskID)

	files := make([]string, 0, len(manifest))
	for _, m := range manifest {
		files = append(files, m.Path)
	}

	var (
		reviewers              []ReviewerResult
		candidatesTried        []CandidateAttempt
		verdict                string
		signals                *ReviewSignals
		gaps                   []string
		coverageDeficit        bool
		coverageDeficitReasons []string
		budgetUsage            BudgetUsage
		diffSHA256             string
		publishPatch           = rawPatch
	)

	if stageDec.RequiresLLMReview {
		coreCfg := e.config()
		candidates := e.resolveCandidatesWithFallback(rc, coreCfg, stageDec.EffectiveTrigger)
		ApplyTieredReasoning(candidates, round, int(stageDec.Stage), len(stageDec.MatchedCriticalPaths) > 0)
		sel := &CascadeSelector{
			Config:     rc,
			CoreConfig: coreCfg,
			Client:     e.client(),
			Hooks:      e.hooks(),
			Now:        e.now,
		}
		transport := NewNativeTransport(e.client())
		cascadeRes, selErr := sel.SelectAndRun(ctx, CascadeRequest{
			Stage:                         stageDec.Stage,
			Trigger:                       stageDec.EffectiveTrigger,
			WriterVendors:                 writerSnap.WriterVendors,
			WriterModels:                  writerSnap.WriterModels,
			AllowSameVendorDifferentModel: input.AllowSameVendorDifferentModel,
			Candidates:                    candidates,
			Invoke: func(candCtx context.Context, cand CascadeCandidate) (CascadeInvokeResult, error) {
				if until, ok := e.checkRateLimitCooldown(cand.Name, e.now()); ok {
					return CascadeInvokeResult{}, &llm.HTTPError{
						StatusCode: http.StatusTooManyRequests,
						Body:       fmt.Sprintf("lokaler Rate-Limit-Cooldown bis %s", until.UTC().Format(time.RFC3339)),
					}
				}
				e.setActiveReviewer(cand.Name, cand.Model, stageDec.Stage)
				defer e.setActiveReviewer("", "", 0)
				revRes, runErr := transport.RunReview(candCtx, ReviewerRequest{
					Config:              rc,
					ReviewerID:          cand.Name,
					Candidate:           cand,
					Stage:               stageDec.Stage,
					Trigger:             stageDec.EffectiveTrigger,
					Round:               round,
					TaskID:              taskID,
					RepoID:              repoID,
					RepoRoot:            repoRoot,
					Objective:           input.Objective,
					SuccessCriteria:     input.SuccessCriteria,
					PreviousRunID:       prevRunID,
					SelfCheck:           input.SelfCheck,
					SnapshotMode:        snapshotMode,
					CommitCoverage:      cov,
					WorkingTreeSnapshot: wtSnap,
					WorkingTreePatch:    wtPatch,
				})
				if runErr != nil {
					e.recordRateLimitCooldown(cand.Name, runErr, e.now())
					return CascadeInvokeResult{}, runErr
				}
				return CascadeInvokeResult{
					RateLimits: revRes.RateLimits,
					Verdict:    revRes.Verdict,
					Payload:    revRes,
				}, nil
			},
		})
		if selErr != nil {
			return RunReport{}, selErr
		}
		candidatesTried = cascadeRes.CandidatesTried
		if cascadeRes.Selected == nil || cascadeRes.Response == nil {
			if len(candidates) == 0 {
				return RunReport{}, errors.New("kein Reviewer in review.cascade konfiguriert")
			}
			var reasons []string
			for _, att := range cascadeRes.CandidatesTried {
				reasons = append(reasons, fmt.Sprintf("%s=%s(%s)", att.Candidate, att.Outcome, att.Reason))
			}
			return RunReport{}, fmt.Errorf("kein Reviewer in der Kaskade erfolgreich: %s", core.SanitizeTerminalText(strings.Join(reasons, "; ")))
		}
		revRes, ok := cascadeRes.Response.Payload.(ReviewerResult)
		if !ok {
			return RunReport{}, errors.New("unerwarteter CascadeInvokeResult-Payload-Typ")
		}
		reviewers = []ReviewerResult{revRes}
		signals = revRes.Signals
		gaps = slices.Clone(revRes.Gaps)
		coverageDeficit = revRes.CoverageDeficit
		coverageDeficitReasons = slices.Clone(revRes.CoverageDeficitReasons)
		budgetUsage = revRes.BudgetUsage
		diffSHA256 = revRes.DiffSHA256
		if revRes.PreparedPatch != "" {
			publishPatch = revRes.PreparedPatch
		}
		aggVerdict, aggErr := AggregateVerdicts(revRes.Verdict)
		if aggErr != nil {
			verdict = VerdictGestoppt
			gaps = appendUniqueString(gaps, aggErr.Error())
		} else {
			verdict = aggVerdict
		}
		if coverageDeficit && verdict == VerdictErfuellt {
			verdict = VerdictOffen
			gaps = appendUniqueString(gaps, "coverageDeficit: true verbietet Urteil erfuellt")
		}
	} else {
		policy, polErr := NewReadPolicy(rc, manifest, nil)
		if polErr != nil {
			return RunReport{}, polErr
		}
		budget := NewBudgetTracker(rc)
		prep, prepErr := PrepareDiffForReview(ctx, DiffPrepareInput{
			Config:       rc,
			Policy:       policy,
			SnapshotMode: snapshotMode,
			RepoDir:      repoRoot,
			BaseSHA:      baseSHA,
			HeadSHA:      headSHA,
			Snapshot:     wtSnap,
			Manifest:     manifest,
			Patch:        rawPatch,
			Budget:       budget,
		})
		if prepErr != nil {
			return RunReport{}, prepErr
		}
		publishPatch = prep.Patch
		diffSHA256 = prep.DiffSHA256
		coverageDeficit = prep.CoverageDeficit
		coverageDeficitReasons = slices.Clone(prep.CoverageDeficitReasons)
		budgetUsage = budget.Usage()

		verdict = VerdictErfuellt
		if len(stageDec.Violations) > 0 || coverageDeficit {
			verdict = VerdictOffen
			gaps = appendUniqueStrings(gaps, stageDec.Violations)
			gaps = appendUniqueStrings(gaps, coverageDeficitReasons)
		}
	}

	rec := ReviewRecord{
		RepoID:                        repoID,
		TaskID:                        taskID,
		Round:                         round,
		SnapshotMode:                  snapshotMode,
		BaseRef:                       baseRef,
		HeadRef:                       headRef,
		BaseSHA:                       baseSHA,
		HeadSHA:                       headSHA,
		ReviewedHead:                  reviewedHead,
		SnapshotSHA256:                snapSHA,
		Stage:                         stageDec.Stage,
		Trigger:                       strings.TrimSpace(input.Trigger),
		EffectiveTrigger:              stageDec.EffectiveTrigger,
		Files:                         files,
		Manifest:                      manifest,
		Bundles:                       bundles,
		Objective:                     input.Objective,
		SuccessCriteria:               input.SuccessCriteria,
		PreviousRunID:                 prevRunID,
		WriterVendors:                 writerSnap.WriterVendors,
		WriterModels:                  writerSnap.WriterModels,
		SelfCheck:                     input.SelfCheck,
		AllowSameVendorDifferentModel: input.AllowSameVendorDifferentModel,
		Reviewers:                     reviewers,
		CandidatesTried:               candidatesTried,
		Verdict:                       verdict,
		Signals:                       signals,
		Gaps:                          gaps,
		CoverageDeficit:               coverageDeficit,
		CoverageDeficitReasons:        coverageDeficitReasons,
		DiffSHA256:                    diffSHA256,
		BudgetUsage:                   budgetUsage,
	}

	if hooks := e.hooks(); hooks != nil {
		for _, rev := range reviewers {
			if rev.Usage.PromptTokens > 0 || rev.Usage.CompletionTokens > 0 || rev.Usage.TotalTokens > 0 || rev.Usage.CachedTokens > 0 || rev.Usage.CacheWriteTokens > 0 || rev.Usage.CacheWriteLongTokens > 0 || rev.Usage.ReportedCostUSD != nil {
				_, _ = hooks.InvokeContext(ctx, "review.usage", nil, rev.Provider, rev.Model, rev.Usage)
			}
		}
	}

	pubRes, err := PublishRun(PublishRunInput{
		Config:    rc,
		RepoRoot:  repoRoot,
		Record:    rec,
		DiffPatch: publishPatch,
		Now:       e.now().UTC(),
	})
	if err != nil {
		return RunReport{}, err
	}

	var missing []string
	if stageDec.Stage == Stage1 && !stageDec.SelfCheckValid {
		missing = append(missing, "selfCheck")
	}
	if stageDec.Stage == Stage3 {
		missing = append(missing, "userApproval")
		normSig := NormalizeSignals(pubRes.Record.Signals)
		if !normSig.ContradictionResolved {
			missing = append(missing, "contradictionResolved")
		}
		if !normSig.ProviderIndependent {
			missing = append(missing, "providerIndependent")
		}
		if !normSig.CoreAssumptionsVerified {
			missing = append(missing, "coreAssumptionsVerified")
		}
	}
	if snapshotMode == SnapshotModeWorkingTree && stageDec.Stage != Stage0 {
		missing = append(missing, "commitSnapshot")
	}

	e.recordScope(ScopeReport{
		Mode:             rc.Mode,
		ModeSource:       modeSource,
		SnapshotMode:     snapshotMode,
		TaskID:           taskID,
		RepoID:           repoID,
		BaseRef:          baseRef,
		HeadRef:          headRef,
		BaseSHA:          baseSHA,
		HeadSHA:          headSHA,
		SnapshotSHA256:   snapSHA,
		Stage:            stageDec.Stage,
		StageName:        stageDec.Stage.String(),
		EffectiveTrigger: stageDec.EffectiveTrigger,
		FileCount:        stageDec.FileCount,
		BundleCount:      stageDec.BundleCount,
		Files:            files,
		Manifest:         manifest,
		Bundles:          bundles,
		RequiredSignals:  requiredSignalsForDecision(stageDec),
		MissingEvidence:  missing,
		Reasons:          stageDec.Reasons,
		Violations:       stageDec.Violations,
	})

	rep := RunReport{
		RunID:                  pubRes.Record.RunID,
		TaskID:                 pubRes.Record.TaskID,
		RepoID:                 pubRes.Record.RepoID,
		RunDir:                 pubRes.RunDir,
		RecordPath:             pubRes.RecordPath,
		DiffPatchPath:          pubRes.DiffPatchPath,
		ReportPath:             pubRes.ReportPath,
		SnapshotMode:           pubRes.Record.SnapshotMode,
		Stage:                  pubRes.Record.Stage,
		StageName:              pubRes.Record.Stage.String(),
		EffectiveTrigger:       pubRes.Record.EffectiveTrigger,
		Verdict:                pubRes.Record.Verdict,
		CoverageDeficit:        pubRes.Record.CoverageDeficit,
		CoverageDeficitReasons: pubRes.Record.CoverageDeficitReasons,
		Gaps:                   pubRes.Record.Gaps,
		RecordSHA256:           pubRes.Record.RecordSHA256,
		Reviewers:              pubRes.Record.Reviewers,
		CandidatesTried:        pubRes.Record.CandidatesTried,
		Record:                 pubRes.Record,
	}
	e.recordRun(rep)
	e.refresh()
	return rep, nil
}

func (e *Extension) executeVerify(ctx context.Context, explicitTaskID, explicitRunID, headRef string) (VerifyReport, error) {
	if !e.isPluginActive() {
		return VerifyReport{}, errors.New("Plugin s0lite/review ist deaktiviert")
	}
	rc, _, err := e.effectiveConfig()
	if err != nil {
		return VerifyReport{}, err
	}
	if rc.Mode == ModeOff {
		return VerifyReport{}, errors.New("Review ist deaktiviert (mode=off)")
	}

	repoRoot := e.resolveRepoRoot(ctx)
	repoID := e.resolveRepoID(repoRoot)
	taskID, err := e.resolveTaskID(ctx, explicitTaskID)
	if err != nil {
		return VerifyReport{}, err
	}

	runID := strings.TrimSpace(explicitRunID)
	if runID != "" {
		if err := ValidatePathSegment("runId", runID); err != nil {
			return VerifyReport{}, err
		}
	} else {
		if diskID, diskErr := findLatestRunID(rc, repoRoot, repoID, taskID); diskErr == nil && diskID != "" {
			runID = diskID
		}
		if memRun, ok := e.lastRunForTask(taskID); ok {
			if runID == "" {
				runID = memRun.RunID
			}
		}
	}

	if runID == "" {
		rep := VerifyReport{
			TaskID:     taskID,
			Passed:     false,
			Violations: []string{fmt.Sprintf("kein Review-Run für Task %q gefunden", taskID)},
		}
		e.recordVerify(rep)
		e.refresh()
		return rep, fmt.Errorf("kein Review-Run für Task %q gefunden", taskID)
	}

	if strings.TrimSpace(headRef) == "" {
		headRef = "HEAD"
	}
	vRes, vErr := Verify(ctx, VerifyRequest{
		Config:   rc,
		RepoRoot: repoRoot,
		RepoID:   repoID,
		TaskID:   taskID,
		RunID:    runID,
		HeadRef:  headRef,
	})

	stage := vRes.StageDecision.Stage
	verdict := ""
	if vRes.Record != nil {
		stage = vRes.Record.Stage
		verdict = vRes.Record.Verdict
	}

	rep := VerifyReport{
		TaskID:           taskID,
		RunID:            runID,
		Passed:           vRes.Passed,
		RunDir:           vRes.RunDir,
		CurrentHeadSHA:   vRes.CurrentHeadSHA,
		ArtifactFollowUp: vRes.ArtifactFollowUp,
		Stage:            stage,
		StageName:        stage.String(),
		Verdict:          verdict,
		Violations:       slices.Clone(vRes.Violations),
		Result:           vRes,
	}
	e.recordVerify(rep)
	e.refresh()
	return rep, vErr
}

func (e *Extension) setActiveReviewer(reviewer, model string, stage Stage) {
	reviewer = strings.TrimSpace(reviewer)
	model = strings.TrimSpace(model)
	var label string
	switch {
	case model != "":
		label = model
	case reviewer != "":
		label = reviewer
	}
	if label != "" && stage > 0 {
		label = fmt.Sprintf("%s (S%d)", label, int(stage))
	}
	e.mu.Lock()
	e.activeReviewer = label
	e.mu.Unlock()
}

func (e *Extension) activeReviewerText() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.activeReviewer
}

func (e *Extension) checkRateLimitCooldown(candidate string, now time.Time) (time.Time, bool) {
	if e == nil {
		return time.Time{}, false
	}
	key := strings.TrimSpace(candidate)
	if key == "" {
		return time.Time{}, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	until, ok := e.rateLimitCooldown[key]
	if !ok || !until.After(now) {
		if ok {
			delete(e.rateLimitCooldown, key)
		}
		return time.Time{}, false
	}
	return until, true
}

func (e *Extension) recordRateLimitCooldown(candidate string, err error, now time.Time) {
	if e == nil || err == nil {
		return
	}
	var httpErr *llm.HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusTooManyRequests {
		return
	}
	key := strings.TrimSpace(candidate)
	if key == "" {
		return
	}
	until := now.Add(60 * time.Second)
	var body struct {
		ResetsAt        int64 `json:"resets_at"`
		ResetsInSeconds int64 `json:"resets_in_seconds"`
		Error           struct {
			ResetsAt        int64 `json:"resets_at"`
			ResetsInSeconds int64 `json:"resets_in_seconds"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(httpErr.Body), &body) == nil {
		ra := body.ResetsAt
		if ra == 0 {
			ra = body.Error.ResetsAt
		}
		ris := body.ResetsInSeconds
		if ris == 0 {
			ris = body.Error.ResetsInSeconds
		}
		if ra > now.Unix() {
			until = time.Unix(ra, 0)
		} else if ris > 0 {
			until = now.Add(time.Duration(ris) * time.Second)
		}
	}
	if maxUntil := now.Add(time.Hour); until.After(maxUntil) {
		until = maxUntil
	}
	e.mu.Lock()
	if e.rateLimitCooldown == nil {
		e.rateLimitCooldown = make(map[string]time.Time)
	}
	e.rateLimitCooldown[key] = until
	e.mu.Unlock()
}

func (e *Extension) statuslineText() string {
	rc, _, err := e.effectiveConfig()
	if err != nil {
		return "rev:!"
	}
	if rc.Mode == ModeOff {
		return "rev:off"
	}

	e.mu.Lock()
	hasScope := e.hasScope
	scopeSt := e.lastScope
	hasRun := e.hasRun
	runSt := e.lastRun
	hasVerify := e.hasVerify
	verifySt := e.lastVerify
	e.mu.Unlock()

	if !hasScope && !hasRun && !hasVerify {
		if rc.Mode == ModeEnforce {
			return "rev:enforce"
		}
		return "rev:assist"
	}

	switch {
	case hasVerify && (!hasRun || verifySt.seq >= runSt.seq) && (!hasScope || verifySt.seq >= scopeSt.seq):
		s := int(verifySt.report.Stage)
		if verifySt.report.Passed {
			return fmt.Sprintf("rev:S%d✓", s)
		}
		return fmt.Sprintf("rev:S%d!", s)

	case hasRun && (!hasScope || runSt.seq >= scopeSt.seq):
		s := int(runSt.report.Stage)
		if runSt.report.CoverageDeficit || runSt.report.Verdict == VerdictGestoppt {
			return fmt.Sprintf("rev:S%d!", s)
		}
		if runSt.report.Stage == Stage0 && runSt.report.Verdict == VerdictErfuellt && len(runSt.report.Gaps) == 0 {
			return "rev:S0✓"
		}
		return fmt.Sprintf("rev:S%d?", s)

	default:
		s := int(scopeSt.report.Stage)
		if scopeSt.report.Stage == Stage0 {
			if len(scopeSt.report.Violations) > 0 || len(scopeSt.report.MissingEvidence) > 0 {
				return "rev:S0!"
			}
			return "rev:S0✓"
		}
		return fmt.Sprintf("rev:S%d?", s)
	}
}

func (e *Extension) onStatuslineItems(call *core.Call) error {
	if !e.isPluginActive() {
		return nil
	}
	text := core.SanitizeTerminalText(e.statuslineText())
	extensions.AppendItem(call, extensions.Item{
		Title: "review",
		Text:  text,
	})
	if active := core.SanitizeTerminalText(e.activeReviewerText()); active != "" {
		extensions.AppendItem(call, extensions.Item{
			Title: "reviewer",
			Text:  active,
		})
	}
	return nil
}

func (e *Extension) onAgentSections(call *core.Call) error {
	if call == nil || len(call.Args) == 0 || !e.isPluginActive() {
		return nil
	}
	dst, ok := call.Args[0].(*[]agent.Section)
	if !ok || dst == nil {
		return nil
	}
	rc, _, err := e.effectiveConfig()
	if err != nil || rc.Mode == ModeOff {
		return nil
	}

	e.mu.Lock()
	hasScope := e.hasScope
	scopeRep := e.lastScope.report
	hasRun := e.hasRun
	runRep := e.lastRun.report
	hasVerify := e.hasVerify
	verifyRep := e.lastVerify.report
	e.mu.Unlock()

	var b strings.Builder
	fmt.Fprintf(&b, "Mode: %s\n", SanitizeAndScan(rc.Mode).Text)

	if hasRun {
		fmt.Fprintf(&b, "Stage: %s (%d)\n", runRep.Stage.String(), int(runRep.Stage))
		fmt.Fprintf(&b, "Last run: %s (verdict=%s, coverageDeficit=%t)\n",
			SanitizeAndScan(runRep.RunID).Text,
			SanitizeAndScan(runRep.Verdict).Text,
			runRep.CoverageDeficit,
		)
	} else if hasScope {
		fmt.Fprintf(&b, "Stage: %s (%d)\n", scopeRep.Stage.String(), int(scopeRep.Stage))
		b.WriteString("Last run: none\n")
	} else {
		b.WriteString("Stage: unscoped\n")
	}

	if hasVerify {
		if verifyRep.Passed {
			fmt.Fprintf(&b, "Verify: passed (%s)\n", SanitizeAndScan(verifyRep.RunID).Text)
		} else {
			fmt.Fprintf(&b, "Verify: failed (%d violation(s))\n", len(verifyRep.Violations))
		}
	} else {
		b.WriteString("Verify: pending\n")
	}

	var openEvidence []string
	if hasScope {
		openEvidence = append(openEvidence, scopeRep.MissingEvidence...)
	}
	if hasVerify && !verifyRep.Passed {
		openEvidence = append(openEvidence, verifyRep.Violations...)
	} else if hasRun && len(runRep.Gaps) > 0 {
		openEvidence = append(openEvidence, runRep.Gaps...)
	}
	if len(openEvidence) > 0 {
		sanitizedOpen, _ := SanitizeStrings(openEvidence)
		fmt.Fprintf(&b, "Open evidence: %s\n", strings.Join(sanitizedOpen, "; "))
	}

	fmt.Fprintf(&b, "Tools: %s, %s, %s, %s", ToolReviewScope, ToolReviewRun, ToolReviewVerify, ToolReviewPlan)

	*dst = append(*dst, agent.Section{
		Name:  "review",
		Text:  strings.TrimRight(b.String(), "\n"),
		Order: reviewSectionOrder,
	})
	return nil
}

func (e *Extension) refreshDiscoveredConfig() {
	if e == nil {
		return
	}
	if e.Kernel != nil && e.Kernel.Config != nil {
		e.Config = e.Kernel.Config
		return
	}
	if e.Kernel == nil && e.Config == nil {
		if defCfg, err := core.DefaultConfig(); err == nil && defCfg != nil {
			e.discoveredCfg.Store(defCfg)
		}
	}
}

func (e *Extension) onKernelConfigure(_ *core.Call) error {
	e.refreshDiscoveredConfig()
	if !e.isPluginActive() {
		e.unregisterTools()
		return nil
	}
	if e.Tracker != nil {
		e.Tracker.Config = e.config()
		_ = e.Tracker.ReloadConfig()
	}
	e.syncTools()
	return nil
}

func (e *Extension) onLLMComplete(call *core.Call) error {
	if !e.isPluginActive() {
		return nil
	}
	if e.Tracker == nil {
		return nil
	}
	return e.Tracker.onLLMComplete(call)
}

func (e *Extension) onCoreConfigLoad(call *core.Call) error {
	if e == nil || call == nil || len(call.Args) == 0 {
		return nil
	}
	if cfg, ok := call.Args[0].(*core.Config); ok && cfg != nil && e.Kernel == nil && e.Config == nil {
		e.discoveredCfg.Store(cfg)
	}
	return nil
}

func (e *Extension) onChatLifecycle(call *core.Call) error {
	if e == nil || call == nil {
		return nil
	}
	for _, arg := range call.Args {
		if st, ok := arg.(*chat.Store); ok && st != nil {
			if e.Store == nil {
				e.discoveredStore.Store(st)
			}
			if e.Tracker != nil {
				e.Tracker.SetActiveTaskID(st.ID())
			}
			break
		}
	}
	return nil
}

func (e *Extension) ensureCleanupHook() {
	if e == nil {
		return
	}
	h := e.hooks()
	if h == nil {
		return
	}
	if !e.cleanupHookInstalled.CompareAndSwap(false, true) {
		return
	}
	syncLifecycle := func(_ *core.Call) error {
		e.refreshDiscoveredConfig()
		if !e.isPluginActive() {
			e.unregisterTools()
			return nil
		}
		e.syncTools()
		return nil
	}
	filterDisabledTools := func(call *core.Call) error {
		if e.isPluginActive() {
			return nil
		}
		e.unregisterTools()
		if call != nil {
			if list, ok := call.Result.([]tools.Tool); ok {
				call.SetResult(filterOutReviewTools(list))
			}
		}
		return nil
	}
	h.After("kernel.configure", 100, syncLifecycle)
	h.After("plugins.changed", 100, syncLifecycle)
	h.After("tools.list", 100, filterDisabledTools)
}

type hookRegistrar interface {
	Before(name string, order int, fn core.BeforeFunc)
	After(name string, order int, fn core.AfterFunc)
	Wrap(name string, order int, fn core.WrapFunc)
}

func (e *Extension) registerHooksOn(target hookRegistrar) {
	if e == nil || target == nil {
		return
	}
	if !e.hooksRegistered.CompareAndSwap(false, true) {
		return
	}
	target.After("core.config.load", 0, e.onCoreConfigLoad)
	target.After("chat.start", 0, e.onChatLifecycle)
	target.After("chat.new", 0, e.onChatLifecycle)
	target.After("chat.reset", 0, e.onChatLifecycle)
	target.After("agent.sections", 0, e.onAgentSections)
	target.After("statusline.items", 0, e.onStatuslineItems)
	target.After("tools.list", 0, e.onToolsList)
	target.After("tools.group", 0, e.onToolsGroup)
	target.Wrap("tools.run", -100, e.wrapToolsRun)
	target.Wrap("tools.invoke", -100, e.wrapToolsInvoke)
	target.Before("tools.invoke", 0, e.onToolsInvoke)
	target.After("agent.more", 0, e.onAgentMore)
	target.After("kernel.configure", 0, e.onKernelConfigure)
	target.After("plugins.changed", 0, e.onKernelConfigure)
	target.After("llm.complete", 0, e.onLLMComplete)
}

// RegisterHooks registriert die Hooks des Review-Plugins auf hooks.
func (e *Extension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	if tr := e.tracker(); tr != nil {
		tr.RegisterHooks(hooks)
	}
	e.registerHooksOn(hooks)
}

// RegisterCommands registriert den Slash-Command /review in cmds.
func (e *Extension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(e.reviewCommand())
}

// RegisterTools registriert bzw. synchronisiert die Review-LLM-Tools in reg.
func (e *Extension) RegisterTools(reg *tools.Registry) {
	if e == nil {
		return
	}
	if reg != nil {
		e.Tools = reg
	}
	e.syncTools()
}

// Register registriert Hooks, Commands und Tools der Review-Extension.
func (e *Extension) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	e.RegisterHooks(hooks)
	e.RegisterCommands(cmds)
	e.RegisterTools(e.toolsRegistry())
}

// Plugin liefert das gebündelte Plugin s0lite/review für die PluginRegistry.
func (e *Extension) Plugin() core.Plugin {
	return core.Plugin{
		Name: PluginName,
		Meta: core.PluginMeta{
			Title:       "Review",
			Description: "Unabhängiges Code-Review-Gate (/review, Stufen 0–3, Kaskade, Evidenzprüfung)",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			e.registeredAsPlugin.Store(true)
			e.initializingPlugin.Store(true)
			defer e.initializingPlugin.Store(false)
			e.refreshDiscoveredConfig()
			if reg != nil {
				e.registerHooksOn(reg)
				reg.RegisterCommand(e.reviewCommand())
				e.bindGlobalPluginsIfMatched()
			}
			e.ensureCleanupHook()
			e.syncTools()
		},
	}
}
