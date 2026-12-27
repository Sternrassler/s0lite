package review

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/redact"
	"github.com/Sternrassler/s0lite/internal/tools"
)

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
	hasExplicitReset := false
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
			hasExplicitReset = true
		} else if ris > 0 {
			until = now.Add(time.Duration(ris) * time.Second)
			hasExplicitReset = true
		}
	}
	if !hasExplicitReset {
		retryAfter := httpErr.RawRetryAfter
		if retryAfter <= 0 {
			retryAfter = httpErr.RetryAfter
		}
		if retryAfter > 0 {
			until = now.Add(retryAfter)
			hasExplicitReset = true
		}
	}
	if !hasExplicitReset && isQuotaWindowCooldownBody(httpErr.Body) {
		until = now.Add(15 * time.Minute)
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

func isQuotaWindowCooldownBody(rawBody string) bool {
	body := strings.ToLower(strings.TrimSpace(rawBody))
	if body == "" {
		return false
	}
	for _, marker := range []string{
		"exceeded_current_quota_error",
		"5-hour usage limit",
		"exceeded your current quota",
		"insufficient_quota",
		"credit balance is too low",
		"requests per day",
		"limit_requests_per_day",
		"daily quota",
		"daily limit",
		"weekly quota",
		"weekly limit",
	} {
		if strings.Contains(body, marker) {
			return true
		}
	}
	return false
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
	core.AppendStatusItem(call, core.StatusItem{
		Title: "review",
		Text:  text,
	})
	if active := core.SanitizeTerminalText(e.activeReviewerText()); active != "" {
		core.AppendStatusItem(call, core.StatusItem{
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
	fmt.Fprintf(&b, "Mode: %s\n", redact.Scan(rc.Mode).Text)

	switch {
	case hasRun:
		fmt.Fprintf(&b, "Stage: %s (%d)\n", runRep.Stage.String(), int(runRep.Stage))
		fmt.Fprintf(&b, "Last run: %s (verdict=%s, coverageDeficit=%t)\n",
			redact.Scan(runRep.RunID).Text,
			redact.Scan(runRep.Verdict).Text,
			runRep.CoverageDeficit,
		)
	case hasScope:
		fmt.Fprintf(&b, "Stage: %s (%d)\n", scopeRep.Stage.String(), int(scopeRep.Stage))
		b.WriteString("Last run: none\n")
	default:
		b.WriteString("Stage: unscoped\n")
	}

	if hasVerify {
		if verifyRep.Passed {
			fmt.Fprintf(&b, "Verify: passed (%s)\n", redact.Scan(verifyRep.RunID).Text)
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
		sanitizedOpen, _ := redact.Strings(openEvidence)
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
