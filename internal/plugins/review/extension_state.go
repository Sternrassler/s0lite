package review

import (
	"github.com/Sternrassler/s0lite/internal/plugins/review/cascade"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
)

type deliveryGuardState struct {
	mu                     sync.Mutex
	inFlightToolInvokes    int
	activeDeliveryCount    int
	parallelBatchRemaining int
	parallelBatchActive    bool
}

func (g *deliveryGuardState) beginParallelBatch(n int) {
	g.mu.Lock()
	g.parallelBatchRemaining += n
	g.parallelBatchActive = true
	g.mu.Unlock()
}

func (g *deliveryGuardState) clearIdleParallelBatch() {
	g.mu.Lock()
	if g.parallelBatchRemaining == 0 {
		g.parallelBatchActive = false
	}
	g.mu.Unlock()
}

func (g *deliveryGuardState) finishBatchItem() {
	g.mu.Lock()
	if g.parallelBatchRemaining > 0 {
		g.parallelBatchRemaining--
		if g.parallelBatchRemaining == 0 {
			g.parallelBatchActive = false
		}
	}
	g.mu.Unlock()
}

func (g *deliveryGuardState) enterToolInvoke(call *core.Call) {
	if call.Extras == nil {
		call.Extras = make(map[string]any)
	}
	call.Extras[reviewInvokeWrappedExtra] = true
	g.mu.Lock()
	g.inFlightToolInvokes++
	g.mu.Unlock()
}

func (g *deliveryGuardState) leaveToolInvoke(call *core.Call) {
	g.mu.Lock()
	if g.inFlightToolInvokes > 0 {
		g.inFlightToolInvokes--
	}
	if active, _ := call.Extras[reviewDeliveryActiveExtra].(bool); active {
		delete(call.Extras, reviewDeliveryActiveExtra)
		if g.activeDeliveryCount > 0 {
			g.activeDeliveryCount--
		}
	}
	g.mu.Unlock()
}

func (g *deliveryGuardState) isDeliveryActive() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.activeDeliveryCount > 0
}

func (g *deliveryGuardState) tryBeginDelivery(call *core.Call, label string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.parallelBatchActive || g.parallelBatchRemaining > 1 {
		return label + ": parallele Tool-Aufrufe in derselben Nachricht sind im Modus enforce wegen TOCTOU-Gefahr blockiert"
	}
	if g.inFlightToolInvokes > 1 {
		return label + ": parallele Tool-Ausführung ist im Modus enforce wegen TOCTOU-Gefahr blockiert"
	}
	if g.activeDeliveryCount > 0 {
		return label + ": parallele Delivery-Ausführung ist im Modus enforce blockiert"
	}
	if call != nil && call.Extras != nil {
		if wrapped, _ := call.Extras[reviewInvokeWrappedExtra].(bool); wrapped {
			g.activeDeliveryCount++
			call.Extras[reviewDeliveryActiveExtra] = true
		}
	}
	return ""
}

type pluginLifecycleState struct {
	instanceToken        string
	registeredAsPlugin   atomic.Bool
	initializingPlugin   atomic.Bool
	hooksRegistered      atomic.Bool
	cleanupHookInstalled atomic.Bool
	discoveredCfg        atomic.Pointer[core.Config]
	discoveredStore      atomic.Pointer[chat.Store]
}

type sessionStatusSnapshot struct {
	hasScope   bool
	lastScope  lastScopeState
	hasRun     bool
	lastRun    lastRunState
	hasVerify  bool
	lastVerify lastVerifyState
}

type reviewSessionState struct {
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

func (s *reviewSessionState) resetRuntimeMode() {
	s.mu.Lock()
	s.hasRuntimeMode = false
	s.runtimeMode = ""
	s.runtimeModeEnvSnap = ""
	s.mu.Unlock()
}

func (s *reviewSessionState) setRuntimeMode(mode, envSnap string, active bool) {
	s.mu.Lock()
	if active {
		s.hasRuntimeMode = true
		s.runtimeMode = mode
		s.runtimeModeEnvSnap = envSnap
	} else {
		s.hasRuntimeMode = false
		s.runtimeMode = ""
		s.runtimeModeEnvSnap = ""
	}
	s.mu.Unlock()
}

func (s *reviewSessionState) runtimeModeForEnv(envNow string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hasRuntimeMode && s.runtimeModeEnvSnap == envNow {
		return s.runtimeMode, true
	}
	return "", false
}

func (s *reviewSessionState) updateProviderFallback(normProv string, clear bool, fallbackFlags map[string]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if clear {
		delete(s.providerExtrasFallback, normProv)
		return
	}
	if s.providerExtrasFallback == nil {
		s.providerExtrasFallback = make(map[string]map[string]bool)
	}
	existing := s.providerExtrasFallback[normProv]
	if existing == nil {
		existing = make(map[string]bool)
		s.providerExtrasFallback[normProv] = existing
	}
	maps.Copy(existing, fallbackFlags)
}

func (s *reviewSessionState) applyProviderFallbacks(candidates []cascade.CascadeCandidate) []cascade.CascadeCandidate {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.providerExtrasFallback) == 0 {
		return candidates
	}
	for i := range candidates {
		normProv := cascade.NormalizeProviderName(candidates[i].Provider.Name)
		if normProv == "" {
			normProv = cascade.NormalizeProviderName(candidates[i].Name)
		}
		flags, ok := s.providerExtrasFallback[normProv]
		if !ok {
			continue
		}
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
	return candidates
}

func (s *reviewSessionState) snapshot() sessionStatusSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return sessionStatusSnapshot{
		hasScope:   s.hasScope,
		lastScope:  s.lastScope,
		hasRun:     s.hasRun,
		lastRun:    s.lastRun,
		hasVerify:  s.hasVerify,
		lastVerify: s.lastVerify,
	}
}

func (s *reviewSessionState) lastRunForTask(taskID string) (RunReport, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastRunByTask != nil {
		if rep, ok := s.lastRunByTask[taskID]; ok && rep.RunID != "" {
			return rep, true
		}
	}
	if s.hasRun && s.lastRun.report.TaskID == taskID && s.lastRun.report.RunID != "" {
		return s.lastRun.report, true
	}
	return RunReport{}, false
}

func (s *reviewSessionState) lastVerifiedHead(taskID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastVerifiedHeadByTask[taskID]
}

func (s *reviewSessionState) recordScope(rep scopeReport) {
	s.mu.Lock()
	s.stateSeq++
	s.hasScope = true
	s.lastScope = lastScopeState{seq: s.stateSeq, report: rep}
	s.mu.Unlock()
}

func (s *reviewSessionState) recordRun(rep RunReport) {
	s.mu.Lock()
	s.stateSeq++
	s.hasRun = true
	s.lastRun = lastRunState{seq: s.stateSeq, report: rep}
	if s.lastRunByTask == nil {
		s.lastRunByTask = make(map[string]RunReport)
	}
	s.lastRunByTask[rep.TaskID] = rep
	s.mu.Unlock()
}

func (s *reviewSessionState) recordVerify(rep VerifyReport) {
	s.mu.Lock()
	s.stateSeq++
	s.hasVerify = true
	s.lastVerify = lastVerifyState{seq: s.stateSeq, report: rep}
	if rep.Passed && rep.TaskID != "" && gitscope.IsValidSHA40(rep.CurrentHeadSHA) {
		if s.lastVerifiedHeadByTask == nil {
			s.lastVerifiedHeadByTask = make(map[string]string)
		}
		s.lastVerifiedHeadByTask[rep.TaskID] = rep.CurrentHeadSHA
	}
	s.mu.Unlock()
}

func (s *reviewSessionState) setActiveReviewer(label string) {
	s.mu.Lock()
	s.activeReviewer = label
	s.mu.Unlock()
}

func (s *reviewSessionState) activeReviewerText() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeReviewer
}

func (s *reviewSessionState) cooldownRemaining(key string, now time.Time) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	until, ok := s.rateLimitCooldown[key]
	if !ok {
		return time.Time{}, false
	}
	if !until.After(now) {
		delete(s.rateLimitCooldown, key)
		return time.Time{}, false
	}
	return until, true
}

func (s *reviewSessionState) setCooldown(key string, until time.Time) {
	s.mu.Lock()
	if s.rateLimitCooldown == nil {
		s.rateLimitCooldown = make(map[string]time.Time)
	}
	s.rateLimitCooldown[key] = until
	s.mu.Unlock()
}
