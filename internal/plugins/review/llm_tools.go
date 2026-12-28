package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
	"math"
	"slices"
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
	return rc.Mode != ModeOff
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
	reg := e.toolsRegistry()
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
	reg := e.toolsRegistry()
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
	if call == nil {
		return nil
	}
	list, ok := call.Result.([]tools.Tool)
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
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"trigger": map[string]any{
					"type":        "string",
					"description": "Optionaler Review-Trigger (auto, stage0, stage1, stage2, bounded-standard, cross-component, multipath, stage3).",
				},
				"range": map[string]any{
					"type":        "string",
					"description": "Optionaler Commit-Bereich im Format <base>..<head>.",
				},
				"base_ref": map[string]any{
					"type":        "string",
					"description": "Optionale Base-Git-Ref für Commit-Scope.",
				},
				"head_ref": map[string]any{
					"type":        "string",
					"description": "Optionale Head-Git-Ref für Commit-Scope (Standard: HEAD).",
				},
				"task_id": map[string]any{
					"type":        "string",
					"description": "Optionale Task-ID.",
				},
				"multiple_options": map[string]any{
					"type":        "boolean",
					"description": "Signalisiert mehrere Architekturoptionen (multipath).",
				},
				"options_count": map[string]any{
					"type":        "integer",
					"description": "Anzahl bewerteter Architekturoptionen.",
				},
				"self_check": map[string]any{
					"type":        "object",
					"description": "Optionaler SelfCheck-Nachweis für Stufe 1 ({command, exitCode, timestamp}).",
				},
			},
		},
		Run: e.runReviewScopeTool,
	}
}

func (e *Extension) reviewRunTool() tools.Tool {
	return tools.Tool{
		Name:        ToolReviewRun,
		Description: "Startet einen isolierten Review-Lauf über die Review-Kaskade (NativeTransport) und publiziert record.json, diff.patch und review-r<N>.md atomar.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"trigger": map[string]any{
					"type":        "string",
					"description": "Optionaler Review-Trigger (auto, stage0, stage1, stage2, bounded-standard, cross-component, multipath, stage3).",
				},
				"range": map[string]any{
					"type":        "string",
					"description": "Optionaler Commit-Bereich im Format <base>..<head>.",
				},
				"base_ref": map[string]any{
					"type":        "string",
					"description": "Optionale Base-Git-Ref für Commit-Review.",
				},
				"head_ref": map[string]any{
					"type":        "string",
					"description": "Optionale Head-Git-Ref für Commit-Review (Standard: HEAD).",
				},
				"task_id": map[string]any{
					"type":        "string",
					"description": "Optionale Task-ID.",
				},
				"objective": map[string]any{
					"type":        "string",
					"description": "Review-Zielsetzung für den Reviewer.",
				},
				"success_criteria": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "Erfolgskriterien für das Review.",
				},
				"previous_run_id": map[string]any{
					"type":        "string",
					"description": "Optionale Run-ID einer Vorrunde für Re-Review.",
				},
				"self_check": map[string]any{
					"type":        "object",
					"description": "Optionaler SelfCheck-Nachweis für Stufe 1 ({command, exitCode, timestamp}).",
				},
				"allow_same_vendor_different_model": map[string]any{
					"type":        "boolean",
					"description": "Erlaubt Same-Vendor-Different-Model-Fallback gemäß Stufenregeln.",
				},
				"multiple_options": map[string]any{
					"type":        "boolean",
					"description": "Signalisiert mehrere Architekturoptionen (multipath).",
				},
				"options_count": map[string]any{
					"type":        "integer",
					"description": "Anzahl bewerteter Architekturoptionen.",
				},
			},
		},
		Run: e.runReviewRunTool,
	}
}

func (e *Extension) reviewVerifyTool() tools.Tool {
	return tools.Tool{
		Name:        ToolReviewVerify,
		Description: "Prüft einen veröffentlichten Review-Run im Verify-Gate fail-closed gegen Ziel-Repo/HEAD.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"task_id": map[string]any{
					"type":        "string",
					"description": "Optionale Task-ID.",
				},
				"run_id": map[string]any{
					"type":        "string",
					"description": "Optionale Run-ID (Standard: letzter Run der Task-ID).",
				},
				"head_ref": map[string]any{
					"type":        "string",
					"description": "Optionale Ziel-HEAD-Ref (Standard: HEAD).",
				},
			},
		},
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
	if rc.Mode == ModeOff {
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
	rawRange := argString(args, "range")
	rawBase := argString(args, "base_ref")
	rawHead := argString(args, "head_ref")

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
	optCount, err := argInt(args, "options_count")
	if err != nil {
		return failToolResult(err), nil
	}

	rep, err := e.evaluateScope(ctx, ScopeInput{
		Trigger:         argString(args, "trigger"),
		BaseRef:         baseRef,
		HeadRef:         headRef,
		TaskID:          argString(args, "task_id"),
		MultipleOptions: argBool(args, "multiple_options"),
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
	optCount, err := argInt(args, "options_count")
	if err != nil {
		return failToolResult(err), nil
	}
	criteria, err := argStringSlice(args, "success_criteria")
	if err != nil {
		return failToolResult(err), nil
	}

	rep, err := e.executeRun(ctx, RunInput{
		Trigger:                       argString(args, "trigger"),
		BaseRef:                       baseRef,
		HeadRef:                       headRef,
		TaskID:                        argString(args, "task_id"),
		Objective:                     argString(args, "objective"),
		SuccessCriteria:               criteria,
		PreviousRunID:                 argString(args, "previous_run_id"),
		SelfCheck:                     sc,
		AllowSameVendorDifferentModel: argBool(args, "allow_same_vendor_different_model"),
		MultipleOptions:               argBool(args, "multiple_options"),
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
		argString(args, "task_id"),
		argString(args, "run_id"),
		argString(args, "head_ref"),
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

func argString(args map[string]any, key string) string {
	if len(args) == 0 {
		return ""
	}
	raw, exists := args[key]
	if !exists || raw == nil {
		return ""
	}
	s, ok := raw.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func argBool(args map[string]any, key string) bool {
	if len(args) == 0 {
		return false
	}
	raw, exists := args[key]
	if !exists || raw == nil {
		return false
	}
	b, _ := raw.(bool)
	return b
}

func argInt(args map[string]any, key string) (int, error) {
	if len(args) == 0 {
		return 0, nil
	}
	raw, exists := args[key]
	if !exists || raw == nil {
		return 0, nil
	}
	switch v := raw.(type) {
	case int:
		return v, nil
	case int64:
		if v < math.MinInt || v > math.MaxInt {
			return 0, fmt.Errorf("Parameter %q außerhalb des int-Bereichs", key)
		}
		return int(v), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, fmt.Errorf("Parameter %q muss eine Ganzzahl sein", key)
		}
		return int(v), nil
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, fmt.Errorf("Parameter %q muss eine Ganzzahl sein: %w", key, err)
		}
		return int(n), nil
	default:
		return 0, fmt.Errorf("Parameter %q muss eine Ganzzahl sein (bekam %T)", key, raw)
	}
}

func argStringSlice(args map[string]any, key string) ([]string, error) {
	if len(args) == 0 {
		return nil, nil
	}
	raw, exists := args[key]
	if !exists || raw == nil {
		return nil, nil
	}
	switch val := raw.(type) {
	case []string:
		return slices.Clone(val), nil
	case []any:
		out := make([]string, 0, len(val))
		for idx, item := range val {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("%s[%d]: Zeichenkette erwartet (bekam %T)", key, idx, item)
			}
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("Parameter %q muss ein String-Array sein (bekam %T)", key, raw)
	}
}

func argSelfCheck(args map[string]any, key string) (*SelfCheck, error) {
	if len(args) == 0 {
		return nil, nil
	}
	raw, exists := args[key]
	if !exists || raw == nil {
		return nil, nil
	}
	if sc, ok := raw.(*SelfCheck); ok {
		return sc, nil
	}
	if sc, ok := raw.(SelfCheck); ok {
		return &sc, nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("Parameter %q muss ein Objekt sein (bekam %T)", key, raw)
	}
	var sc SelfCheck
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
