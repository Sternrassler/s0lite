package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/plugins/review/cascade"
	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
	"math"
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/redact"
	"github.com/Sternrassler/s0lite/internal/tools"
)

func isReviewToolName(name string) bool {
	switch name {
	case ToolReviewScope, ToolReviewRun, ToolReviewVerify, ToolReviewPlan:
		return true
	default:
		return false
	}
}

func (e *Extension) isToolsEnabled() bool {
	if e == nil || !e.isPluginActive() {
		return false
	}
	rc, _, err := e.effectiveConfig()
	if err != nil {
		return false
	}
	return rc.Mode != cascade.ModeOff
}

func (e *Extension) reviewTools() []tools.Tool {
	return []tools.Tool{
		e.reviewScopeTool(),
		e.reviewRunTool(),
		e.reviewVerifyTool(),
		e.reviewPlanTool(),
	}
}

func (e *Extension) syncTools() {
	var reg *tools.Registry
	if e != nil {
		reg = e.Tools
	}
	if reg == nil {
		return
	}
	if e.isToolsEnabled() {
		for _, t := range e.reviewTools() {
			reg.Register(t)
		}
		return
	}
	e.unregisterTools()
}

func (e *Extension) unregisterTools() {
	var reg *tools.Registry
	if e != nil {
		reg = e.Tools
	}
	if reg == nil {
		return
	}
	reg.Unregister(ToolReviewScope)
	reg.Unregister(ToolReviewRun)
	reg.Unregister(ToolReviewVerify)
	reg.Unregister(ToolReviewPlan)
}

func filterOutReviewTools(list []tools.Tool) []tools.Tool {
	filtered := make([]tools.Tool, 0, len(list))
	for _, t := range list {
		if isReviewToolName(t.Name) {
			continue
		}
		filtered = append(filtered, t)
	}
	return filtered
}

func (e *Extension) onToolsList(call *core.Call) error {
	list, ok := core.CallResult[[]tools.Tool](call)
	if !ok {
		return nil
	}
	if !e.isToolsEnabled() {
		call.SetResult(filterOutReviewTools(list))
		return nil
	}

	present := make(map[string]bool, len(list))
	for _, t := range list {
		present[t.Name] = true
	}
	out := append([]tools.Tool(nil), list...)
	for _, rt := range e.reviewTools() {
		if !present[rt.Name] {
			out = append(out, rt)
		}
	}
	call.SetResult(out)
	return nil
}

func (e *Extension) reviewScopeTool() tools.Tool {
	return tools.Tool{
		Name:        ToolReviewScope,
		Description: "Ermittelt Review-Scope, verbindliche Stufe (0–3), Pflichtsignale und fehlende Nachweise für den Arbeitsbaum oder einen Commit-Bereich.",
		Parameters: tools.ObjectSchema(map[string]tools.Prop{
			"trigger":          tools.StringProp("Optionaler Review-Trigger (auto, stage0, stage1, stage2, bounded-standard, cross-component, multipath, stage3)."),
			"range":            tools.StringProp("Optionaler Commit-Bereich im Format <base>..<head>."),
			"base_ref":         tools.StringProp("Optionale Base-Git-Ref für Commit-Scope."),
			"head_ref":         tools.StringProp("Optionale Head-Git-Ref für Commit-Scope (Standard: HEAD)."),
			"task_id":          tools.StringProp("Optionale Task-ID."),
			"multiple_options": tools.BoolProp("Signalisiert mehrere Architekturoptionen (multipath)."),
			"options_count":    tools.IntProp("Anzahl bewerteter Architekturoptionen."),
			"self_check":       tools.ObjectProp("Optionaler SelfCheck-Nachweis für Stufe 1 ({command, exitCode, timestamp})."),
		}),
		Run: e.runReviewScopeTool,
	}
}

func (e *Extension) reviewRunTool() tools.Tool {
	return tools.Tool{
		Name:        ToolReviewRun,
		Description: "Startet einen isolierten Review-Lauf über die Review-Kaskade (NativeTransport) und publiziert record.json, diff.patch und review-r<N>.md atomar.",
		Parameters: tools.ObjectSchema(map[string]tools.Prop{
			"trigger":                           tools.StringProp("Optionaler Review-Trigger (auto, stage0, stage1, stage2, bounded-standard, cross-component, multipath, stage3)."),
			"range":                             tools.StringProp("Optionaler Commit-Bereich im Format <base>..<head>."),
			"base_ref":                          tools.StringProp("Optionale Base-Git-Ref für Commit-Review."),
			"head_ref":                          tools.StringProp("Optionale Head-Git-Ref für Commit-Review (Standard: HEAD)."),
			"task_id":                           tools.StringProp("Optionale Task-ID."),
			"objective":                         tools.StringProp("Review-Zielsetzung für den Reviewer."),
			"success_criteria":                  tools.StringArrayProp("Erfolgskriterien für das Review."),
			"previous_run_id":                   tools.StringProp("Optionale Run-ID einer Vorrunde für Re-Review."),
			"self_check":                        tools.ObjectProp("Optionaler SelfCheck-Nachweis für Stufe 1 ({command, exitCode, timestamp})."),
			"allow_same_vendor_different_model": tools.BoolProp("Erlaubt Same-Vendor-Different-Model-Fallback gemäß Stufenregeln."),
			"multiple_options":                  tools.BoolProp("Signalisiert mehrere Architekturoptionen (multipath)."),
			"options_count":                     tools.IntProp("Anzahl bewerteter Architekturoptionen."),
		}),
		Run: e.runReviewRunTool,
	}
}

func (e *Extension) reviewVerifyTool() tools.Tool {
	return tools.Tool{
		Name:        ToolReviewVerify,
		Description: "Prüft einen veröffentlichten Review-Run im Verify-Gate fail-closed gegen Ziel-Repo/HEAD.",
		Parameters: tools.ObjectSchema(map[string]tools.Prop{
			"task_id":  tools.StringProp("Optionale Task-ID."),
			"run_id":   tools.StringProp("Optionale Run-ID (Standard: letzter Run der Task-ID)."),
			"head_ref": tools.StringProp("Optionale Ziel-HEAD-Ref (Standard: HEAD)."),
		}),
		Run: e.runReviewVerifyTool,
	}
}

func (e *Extension) guardToolActive() (tools.Result, bool) {
	if e == nil || !e.isPluginActive() {
		return tools.Result{
			Text: "Error: s0lite/review plugin is disabled.",
			OK:   new(false),
		}, false
	}
	rc, _, err := e.effectiveConfig()
	if err != nil {
		return tools.Result{
			Text: "Error: " + redact.Scan(err.Error()).Text,
			OK:   new(false),
		}, false
	}
	if rc.Mode == cascade.ModeOff {
		return tools.Result{
			Text: "Error: review mode is off.",
			OK:   new(false),
		}, false
	}
	return tools.Result{}, true
}

func failToolResult(err error) tools.Result {
	msg := "Error: unknown error"
	if err != nil {
		msg = "Error: " + redact.Scan(err.Error()).Text
	}
	return tools.Result{
		Text: msg,
		OK:   new(false),
	}
}

func marshalToolJSON(v any) (string, error) {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", err
	}
	return redact.Scan(string(raw)).Text, nil
}

func extractCommitRefsFromArgs(args map[string]any) (baseRef, headRef string, err error) {
	rawRange := tools.StringArg(args, "range")
	rawBase := tools.StringArg(args, "base_ref")
	rawHead := tools.StringArg(args, "head_ref")

	if rawRange != "" && rawBase != "" {
		return "", "", errors.New("Parameter 'range' und 'base_ref' dürfen nicht gleichzeitig gesetzt sein")
	}
	if rawRange != "" {
		if rawHead != "" {
			return "", "", errors.New("Parameter 'range' und 'head_ref' dürfen nicht gleichzeitig gesetzt sein")
		}
		return parseCommitRangeArg(rawRange)
	}
	if rawBase == "" {
		if rawHead != "" {
			return "", "", errors.New("Parameter 'head_ref' erfordert 'base_ref' oder 'range'")
		}
		return "", "", nil
	}
	cleanBase, err := gitscope.ValidateGitRef("base_ref", rawBase)
	if err != nil {
		return "", "", err
	}
	if rawHead == "" {
		rawHead = "HEAD"
	}
	cleanHead, err := gitscope.ValidateGitRef("head_ref", rawHead)
	if err != nil {
		return "", "", err
	}
	return cleanBase, cleanHead, nil
}

func (e *Extension) runReviewScopeTool(ctx context.Context, args map[string]any) (tools.Result, error) {
	if failRes, ok := e.guardToolActive(); !ok {
		return failRes, nil
	}
	baseRef, headRef, err := extractCommitRefsFromArgs(args)
	if err != nil {
		return failToolResult(err), nil
	}
	sc, err := argSelfCheck(args, "self_check")
	if err != nil {
		return failToolResult(err), nil
	}
	optCount, err := tools.IntArg(args, "options_count")
	if err != nil {
		return failToolResult(err), nil
	}

	rep, err := e.evaluateScope(ctx, scopeInput{
		Trigger:         tools.StringArg(args, "trigger"),
		BaseRef:         baseRef,
		HeadRef:         headRef,
		TaskID:          tools.StringArg(args, "task_id"),
		MultipleOptions: tools.BoolArg(args, "multiple_options"),
		OptionsCount:    optCount,
		SelfCheck:       sc,
	})
	if err != nil {
		return failToolResult(err), nil
	}

	encoded, err := marshalToolJSON(rep)
	if err != nil {
		return failToolResult(err), nil
	}
	return tools.Result{
		Text: encoded,
		OK:   new(true),
	}, nil
}

func (e *Extension) runReviewRunTool(ctx context.Context, args map[string]any) (tools.Result, error) {
	if failRes, ok := e.guardToolActive(); !ok {
		return failRes, nil
	}
	baseRef, headRef, err := extractCommitRefsFromArgs(args)
	if err != nil {
		return failToolResult(err), nil
	}
	sc, err := argSelfCheck(args, "self_check")
	if err != nil {
		return failToolResult(err), nil
	}
	optCount, err := tools.IntArg(args, "options_count")
	if err != nil {
		return failToolResult(err), nil
	}
	criteria, err := tools.StringSliceArg(args, "success_criteria", true)
	if err != nil {
		return failToolResult(err), nil
	}

	rep, err := e.executeRun(ctx, runInput{
		Trigger:                       tools.StringArg(args, "trigger"),
		BaseRef:                       baseRef,
		HeadRef:                       headRef,
		TaskID:                        tools.StringArg(args, "task_id"),
		Objective:                     tools.StringArg(args, "objective"),
		SuccessCriteria:               criteria,
		PreviousRunID:                 tools.StringArg(args, "previous_run_id"),
		SelfCheck:                     sc,
		AllowSameVendorDifferentModel: tools.BoolArg(args, "allow_same_vendor_different_model"),
		MultipleOptions:               tools.BoolArg(args, "multiple_options"),
		OptionsCount:                  optCount,
	})
	if err != nil {
		return failToolResult(err), nil
	}

	encoded, err := marshalToolJSON(rep)
	if err != nil {
		return failToolResult(err), nil
	}
	return tools.Result{
		Text: encoded,
		OK:   new(true),
	}, nil
}

func (e *Extension) runReviewVerifyTool(ctx context.Context, args map[string]any) (tools.Result, error) {
	if failRes, ok := e.guardToolActive(); !ok {
		return failRes, nil
	}
	rep, err := e.executeVerify(
		ctx,
		tools.StringArg(args, "task_id"),
		tools.StringArg(args, "run_id"),
		tools.StringArg(args, "head_ref"),
	)
	if rep.RunID == "" && len(rep.Violations) == 0 && err != nil {
		return failToolResult(err), nil
	}
	encoded, mErr := marshalToolJSON(rep)
	if mErr != nil {
		return failToolResult(mErr), nil
	}
	return tools.Result{
		Text: encoded,
		OK:   new(rep.Passed),
	}, nil
}

func argSelfCheck(args map[string]any, key string) (*cascade.SelfCheck, error) {
	if len(args) == 0 {
		return nil, nil
	}
	raw, exists := args[key]
	if !exists || raw == nil {
		return nil, nil
	}
	if sc, ok := raw.(*cascade.SelfCheck); ok {
		return sc, nil
	}
	if sc, ok := raw.(cascade.SelfCheck); ok {
		return &sc, nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("Parameter %q muss ein Objekt sein (bekam %T)", key, raw)
	}
	var sc cascade.SelfCheck
	if cmd, ok := m["command"].(string); ok {
		sc.Command = strings.TrimSpace(cmd)
	}
	if rawExit, hasExit := m["exitCode"]; hasExit {
		n, err := parseAnyInt(rawExit, "self_check.exitCode")
		if err != nil {
			return nil, err
		}
		sc.ExitCode = n
	} else if rawExit, hasExit := m["exit_code"]; hasExit {
		n, err := parseAnyInt(rawExit, "self_check.exit_code")
		if err != nil {
			return nil, err
		}
		sc.ExitCode = n
	}
	if rawTS, hasTS := m["timestamp"].(string); hasTS && strings.TrimSpace(rawTS) != "" {
		ts, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(rawTS))
		if err != nil {
			return nil, fmt.Errorf("self_check.timestamp ungültig (erwartet RFC3339): %w", err)
		}
		sc.Timestamp = ts.UTC()
	}
	return &sc, nil
}

func parseAnyInt(raw any, field string) (int, error) {
	switch v := raw.(type) {
	case int:
		return v, nil
	case int64:
		return int(v), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, fmt.Errorf("%s muss eine Ganzzahl sein", field)
		}
		return int(v), nil
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, fmt.Errorf("%s muss eine Ganzzahl sein: %w", field, err)
		}
		return int(n), nil
	default:
		return 0, fmt.Errorf("%s muss eine Ganzzahl sein (bekam %T)", field, raw)
	}
}
