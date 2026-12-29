package memory

import (
	"encoding/json"
	"fmt"
	"strings"
)

const (
	ScopeProject = "project"
	ScopeGlobal  = "global"
	ScopeAll     = "all"

	ErrNotFound         = "not_found"
	ErrPermissionDenied = "permission_denied"
	ErrInvalidArgument  = "invalid_argument"
	ErrReadOnly         = "read_only"
	ErrTimeout          = "timeout"
	ErrUnavailable      = "unavailable"
	ErrConflict         = "conflict"
	ErrInvalidResponse  = "invalid_response"
)

var validAdapterErrorCodes = map[string]bool{
	ErrNotFound:         true,
	ErrPermissionDenied: true,
	ErrInvalidArgument:  true,
	ErrReadOnly:         true,
	ErrTimeout:          true,
	ErrUnavailable:      true,
	ErrConflict:         true,
}

// memoryError ist der maschinenlesbare Fehlervertrag des Memory-Plugins.
type memoryError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *memoryError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("memory %s: %s", e.Code, e.Message)
}

// memoryItem entspricht dem gemeinsamen Wire-Format aus docs/memory-spec-v1.md §3.2.
type memoryItem struct {
	ID        string   `json:"id"`
	Content   string   `json:"content"`
	Scope     string   `json:"scope"`
	ProjectID string   `json:"project_id,omitempty"`
	Kind      string   `json:"kind,omitempty"`
	Tags      []string `json:"tags"`
	CreatedAt string   `json:"created_at"`
	UpdatedAt string   `json:"updated_at,omitempty"`
	Source    string   `json:"source,omitempty"`
}

type recallItem struct {
	memoryItem
	Score float64 `json:"score"`
}

type recallResult struct {
	Items []recallItem `json:"items"`
}

type forgetResult struct {
	Deleted         bool   `json:"deleted"`
	ID              string `json:"id"`
	HistoryRetained bool   `json:"history_retained"`
}

type listItem struct {
	ID        string   `json:"id"`
	Summary   string   `json:"summary"`
	Scope     string   `json:"scope"`
	ProjectID string   `json:"project_id,omitempty"`
	Kind      string   `json:"kind,omitempty"`
	Tags      []string `json:"tags"`
	CreatedAt string   `json:"created_at"`
}

type listResult struct {
	Items      []listItem `json:"items"`
	Total      int        `json:"total"`
	NextOffset *int       `json:"next_offset"`
}

type getResult struct {
	Item memoryItem `json:"item"`
}

type updateResult struct {
	Item memoryItem `json:"item"`
}

type healthResult struct {
	OK                 bool   `json:"ok"`
	Version            string `json:"version"`
	HistoryRetained    bool   `json:"history_retained"`
	Backend            string `json:"backend"`
	LastConsolidatedAt string `json:"last_consolidated_at,omitempty"`
}

// mcpContentBlock bildet das minimale MCP-Tool-Ergebnis-Element ab.
type mcpContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// mcpToolResult bildet die MCP-Hülle ab.
type mcpToolResult struct {
	IsError bool              `json:"isError"`
	Content []mcpContentBlock `json:"content"`
}

// decodeMCPTextPayload validiert die verbindliche content[0]-Text-Hülle.
func decodeMCPTextPayload(res mcpToolResult) ([]byte, error) {
	if len(res.Content) == 0 || res.Content[0].Type != "text" || strings.TrimSpace(res.Content[0].Text) == "" {
		return nil, &memoryError{Code: ErrInvalidResponse, Message: "missing text content block"}
	}
	raw := []byte(res.Content[0].Text)
	if !json.Valid(raw) {
		return nil, &memoryError{Code: ErrInvalidResponse, Message: "content[0].text is not valid JSON"}
	}
	if res.IsError {
		var merr memoryError
		if err := json.Unmarshal(raw, &merr); err != nil || !validAdapterErrorCodes[merr.Code] {
			return nil, &memoryError{Code: ErrInvalidResponse, Message: "invalid or unknown adapter error code"}
		}
		return nil, &merr
	}
	return raw, nil
}
