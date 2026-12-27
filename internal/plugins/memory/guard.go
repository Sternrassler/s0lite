package memory

import (
	"fmt"
	"strings"
)

// ValidateAndBindScope prüft Scope-Regeln (inkl. Isolation) und bindet die
// harness-eigene project_id. Eine vom Modell übergebene project_id wird nie
// übernommen.
func ValidateAndBindScope(tool, requestedScope string, isolate bool, projectID string) (scope string, outProjectID string, err error) {
	scope = strings.TrimSpace(requestedScope)
	if scope == "" {
		scope = ScopeProject
	}
	switch scope {
	case ScopeProject:
	case ScopeGlobal:
		if isolate {
			return "", "", &Error{Code: ErrPermissionDenied, Message: "global scope blocked in isolation mode"}
		}
		return ScopeGlobal, "", nil
	case ScopeAll:
		if isolate {
			return "", "", &Error{Code: ErrPermissionDenied, Message: "scope 'all' blocked in isolation mode"}
		}
		if tool != "recall" && tool != "list" {
			return "", "", &Error{Code: ErrInvalidArgument, Message: "scope 'all' is only allowed for recall and list"}
		}
	default:
		return "", "", &Error{Code: ErrInvalidArgument, Message: fmt.Sprintf("invalid scope %q", scope)}
	}
	if strings.TrimSpace(projectID) == "" {
		return "", "", &Error{Code: ErrUnavailable, Message: "missing project_id for scoped call"}
	}
	return scope, projectID, nil
}

func checkReturnedScope(reqScope, reqProjectID, gotScope, gotProjectID string) error {
	switch reqScope {
	case ScopeProject:
		if gotScope != ScopeProject || gotProjectID != reqProjectID {
			return &Error{Code: ErrInvalidResponse, Message: "adapter returned item outside requested project scope"}
		}
	case ScopeGlobal:
		if gotScope != ScopeGlobal || gotProjectID != "" {
			return &Error{Code: ErrInvalidResponse, Message: "adapter returned item outside requested global scope"}
		}
	case ScopeAll:
		switch {
		case gotScope == ScopeProject:
			if gotProjectID != reqProjectID {
				return &Error{Code: ErrInvalidResponse, Message: "adapter returned item from foreign project"}
			}
		case gotScope == ScopeGlobal:
			if gotProjectID != "" {
				return &Error{Code: ErrInvalidResponse, Message: "adapter returned global item with project_id"}
			}
		default:
			return &Error{Code: ErrInvalidResponse, Message: "adapter returned item with invalid scope"}
		}
	}
	return nil
}

// ValidateRecallResult führt Defense-in-Depth auf allen Treffern aus.
func ValidateRecallResult(reqScope, reqProjectID string, res RecallResult) error {
	for _, item := range res.Items {
		if err := checkReturnedScope(reqScope, reqProjectID, item.Scope, item.ProjectID); err != nil {
			return err
		}
	}
	return nil
}

// ValidateListResult prüft Paginierungskonsistenz und Scope-Grenzen.
func ValidateListResult(reqScope, reqProjectID string, offset int, res ListResult) error {
	if res.Total < 0 {
		return &Error{Code: ErrInvalidResponse, Message: "negative total in list result"}
	}
	if offset >= res.Total {
		if len(res.Items) != 0 || res.NextOffset != nil {
			return &Error{Code: ErrInvalidResponse, Message: "expected empty page and null next_offset when offset >= total"}
		}
		return nil
	}
	next := offset + len(res.Items)
	if next < res.Total {
		if len(res.Items) == 0 || res.NextOffset == nil || *res.NextOffset != next {
			return &Error{Code: ErrInvalidResponse, Message: "invalid next_offset or zero progress in list result"}
		}
	} else if res.NextOffset != nil {
		return &Error{Code: ErrInvalidResponse, Message: "expected null next_offset on final page"}
	}
	for _, item := range res.Items {
		if err := checkReturnedScope(reqScope, reqProjectID, item.Scope, item.ProjectID); err != nil {
			return err
		}
	}
	return nil
}

// ValidateIDItem prüft get/update-Ergebnisse auf exakte ID-, Scope- und Projekt-Übereinstimmung.
func ValidateIDItem(reqID, reqScope, reqProjectID string, item MemoryItem) error {
	if item.ID != reqID {
		return &Error{Code: ErrInvalidResponse, Message: "adapter returned mismatched item id"}
	}
	return checkReturnedScope(reqScope, reqProjectID, item.Scope, item.ProjectID)
}

// ValidateForgetResult prüft das forget-Ergebnis auf exakte ID-Übereinstimmung und deleted==true.
func ValidateForgetResult(reqID string, res ForgetResult) error {
	if !res.Deleted || res.ID != reqID {
		return &Error{Code: ErrInvalidResponse, Message: "invalid forget result"}
	}
	return nil
}

// WriteRequest beschreibt eine zu bestätigende Schreiboperation.
type WriteRequest struct {
	Operation string
	Scope     string
	Kind      string
	TargetID  string
	Preview   string
}

// ConfirmFunc fragt eine explizite Nutzerbestätigung im Harness ab.
type ConfirmFunc func(req WriteRequest) bool

// CheckWriteGate erzwingt write_policy: confirm (Default) vs. auto.
func CheckWriteGate(policy string, interactive bool, confirm ConfirmFunc, req WriteRequest) error {
	if policy == WritePolicyAuto {
		return nil
	}
	if !interactive || confirm == nil {
		return &Error{Code: ErrPermissionDenied, Message: "user confirmation required"}
	}
	if !confirm(req) {
		return &Error{Code: ErrPermissionDenied, Message: "user confirmation required"}
	}
	return nil
}

// FormatPreload formatiert Preload-Treffer innerhalb eines exakten Rune-Budgets
// (token_budget * 4 Runes inkl. Trennzeichen und "...").
func FormatPreload(items []RecallItem, maxRunes int) string {
	if maxRunes <= 0 || len(items) == 0 {
		return ""
	}
	const sep = "\n---\n"
	sepRunes := len([]rune(sep))

	var out strings.Builder
	used := 0
	for i, it := range items {
		content := strings.TrimSpace(it.Content)
		if content == "" {
			continue
		}
		r := []rune(content)
		if i == 0 && len(r) > maxRunes {
			if maxRunes <= 3 {
				return ""
			}
			return string(r[:maxRunes-3]) + "..."
		}
		needed := len(r)
		if out.Len() > 0 {
			needed += sepRunes
		}
		if used+needed > maxRunes {
			break
		}
		if out.Len() > 0 {
			out.WriteString(sep)
			used += sepRunes
		}
		out.WriteString(content)
		used += len(r)
	}
	return out.String()
}
