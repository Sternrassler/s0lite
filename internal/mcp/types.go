package mcp

import (
	"encoding/json"

	"github.com/Sternrassler/s0lite/internal/auth"
)

const (
	// ProtocolVersion ist die unterstützte MCP-Protokollversion.
	ProtocolVersion = "2025-03-26"
	// TransportStdio startet einen lokalen MCP-Server als Subprozess.
	TransportStdio = "stdio"
	// TransportHTTP verbindet sich mit einem Streamable-HTTP/SSE-MCP-Server.
	TransportHTTP = "http"
)

// ServerConfig beschreibt einen konfigurierten MCP-Server.
type ServerConfig struct {
	Name           string            `json:"name"`
	Transport      string            `json:"transport"` // "stdio" oder "http"
	Command        string            `json:"command,omitempty"`
	Args           []string          `json:"args,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	URL            string            `json:"url,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
	OAuth          *auth.OAuthConfig `json:"oauth,omitempty"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty"`
	ProjectLocal   bool              `json:"-"`
	Trusted        bool              `json:"-"`
}

// Tool beschreibt ein von einem MCP-Server angebotenes Tool.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

// ContentItem ist ein einzelner Inhaltseintrag eines MCP-Tool-Ergebnisses.
type ContentItem struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

// CallResult kapselt die Antwort eines MCP tools/call-Aufrufs.
type CallResult struct {
	Content           []ContentItem   `json:"content,omitempty"`
	IsError           bool            `json:"isError,omitempty"`
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
}

// JSONRPCRequest ist eine JSON-RPC-2.0-Anfrage oder -Benachrichtigung.
type JSONRPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      *int64 `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

// JSONRPCError beschreibt einen JSON-RPC-2.0-Fehler.
type JSONRPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *JSONRPCError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// JSONRPCResponse ist eine JSON-RPC-2.0-Antwort.
type JSONRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int64          `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *JSONRPCError   `json:"error,omitempty"`
}
