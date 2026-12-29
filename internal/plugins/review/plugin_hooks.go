package review

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/plugins/review/cascade"
	"github.com/Sternrassler/s0lite/internal/termtext"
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

func (e *Extension) setActiveReviewer(reviewer, model string, stage cascade.Stage) {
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
	e.session.setActiveReviewer(label)
}

func (e *Extension) checkRateLimitCooldown(candidate string, now time.Time) (time.Time, bool) {
	if e == nil {
		return time.Time{}, false
	}
	key := strings.TrimSpace(candidate)
	if key == "" {
		return time.Time{}, false
	}
	return e.session.cooldownRemaining(key, now)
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
	e.session.setCooldown(key, until)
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
	if rc.Mode == cascade.ModeOff {
		return "rev:off"
	}

	snap := e.session.snapshot()
	hasScope, scopeSt := snap.hasScope, snap.lastScope
	hasRun, runSt := snap.hasRun, snap.lastRun
	hasVerify, verifySt := snap.hasVerify, snap.lastVerify

	if !hasScope && !hasRun && !hasVerify {
		if rc.Mode == cascade.ModeEnforce {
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
		if runSt.report.CoverageDeficit || runSt.report.Verdict == cascade.VerdictGestoppt {
			return fmt.Sprintf("rev:S%d!", s)
		}
		if runSt.report.Stage == cascade.Stage0 && runSt.report.Verdict == cascade.VerdictErfuellt && len(runSt.report.Gaps) == 0 {
			return "rev:S0✓"
		}
		return fmt.Sprintf("rev:S%d?", s)

	default:
		s := int(scopeSt.report.Stage)
		if scopeSt.report.Stage == cascade.Stage0 {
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
	text := termtext.SanitizeTerminalText(e.statuslineText())
	core.AppendStatusItem(call, core.StatusItem{
		Title: "review",
		Text:  text,
	})
	if active := termtext.SanitizeTerminalText(e.session.activeReviewerText()); active != "" {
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
	if err != nil || rc.Mode == cascade.ModeOff {
		return nil
	}

	snap := e.session.snapshot()
	hasScope, scopeRep := snap.hasScope, snap.lastScope.report
	hasRun, runRep := snap.hasRun, snap.lastRun.report
	hasVerify, verifyRep := snap.hasVerify, snap.lastVerify.report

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
			e.lifecycle.discoveredCfg.Store(defCfg)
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
	return e.Tracker.OnLLMComplete(call)
}

func (e *Extension) onCoreConfigLoad(call *core.Call) error {
	if e == nil || call == nil || len(call.Args) == 0 {
		return nil
	}
	if cfg, ok := call.Args[0].(*core.Config); ok && cfg != nil && e.Kernel == nil && e.Config == nil {
		e.lifecycle.discoveredCfg.Store(cfg)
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
				e.lifecycle.discoveredStore.Store(st)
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
	if !e.lifecycle.cleanupHookInstalled.CompareAndSwap(false, true) {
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
	h.After(core.HookKernelConfigure, 100, syncLifecycle)
	h.After(core.HookPluginsChanged, 100, syncLifecycle)
	h.After(core.HookToolsList, 100, filterDisabledTools)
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
	if !e.lifecycle.hooksRegistered.CompareAndSwap(false, true) {
		return
	}
	target.After(core.HookCoreConfigLoad, 0, e.onCoreConfigLoad)
	target.After(core.HookChatStart, 0, e.onChatLifecycle)
	target.After(core.HookChatNew, 0, e.onChatLifecycle)
	target.After(core.HookChatReset, 0, e.onChatLifecycle)
	target.After(core.HookAgentSections, 0, e.onAgentSections)
	target.After(core.HookStatuslineItems, 0, e.onStatuslineItems)
	target.After(core.HookToolsList, 0, e.onToolsList)
	target.After(core.HookToolsGroup, 0, e.onToolsGroup)
	target.Wrap(core.HookToolsRun, -100, e.wrapToolsRun)
	target.Wrap(core.HookToolsInvoke, -100, e.wrapToolsInvoke)
	target.Before(core.HookToolsInvoke, 0, e.onToolsInvoke)
	target.After(core.HookAgentMore, 0, e.onAgentMore)
	target.After(core.HookKernelConfigure, 0, e.onKernelConfigure)
	target.After(core.HookPluginsChanged, 0, e.onKernelConfigure)
	target.After(core.HookLLMComplete, 0, e.onLLMComplete)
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
	e.RegisterTools(e.Tools)
}

// Plugin liefert das gebündelte Plugin s0lite/review für die PluginRegistry.
func (e *Extension) Plugin() core.Plugin {
	return core.Plugin{
		Name: cascade.PluginName,
		Meta: core.PluginMeta{
			Title:       "Review",
			Description: "Unabhängiges Code-Review-Gate (/review, Stufen 0–3, Kaskade, Evidenzprüfung)",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			e.lifecycle.registeredAsPlugin.Store(true)
			e.lifecycle.initializingPlugin.Store(true)
			defer e.lifecycle.initializingPlugin.Store(false)
			e.refreshDiscoveredConfig()
			if reg != nil {
				e.registerHooksOn(reg)
				reg.RegisterCommand(e.reviewCommand())
			}
			e.ensureCleanupHook()
			e.syncTools()
		},
	}
}
