package websearch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/tools"
)

const (
	// PluginName ist der kanonische Plugin-Name von s0lite/websearch.
	PluginName = "s0lite/websearch"
	// DefaultModel ist das schnelle Standardmodell für Google Search Grounding.
	DefaultModel = "gemini-3.5-flash-lite"
	// DefaultBaseURL ist der Basis-Endpoint der Gemini Developer API.
	DefaultBaseURL = "https://generativelanguage.googleapis.com/v1beta"
	// DefaultTimeout begrenzt ausgehende Search-Requests.
	DefaultTimeout = 30 * time.Second

	maxQueryRunes = 1000
	maxRespBytes  = 2 << 20 // 2 MiB
	maxSources    = 8
)

// Source beschreibt eine einzelne Grounding-Quelle aus Google Search.
type Source struct {
	Title string
	URL   string
}

// Result enthält die kompakte Suchantwort inkl. deduplizierter Quellen.
type Result struct {
	Answer  string
	Sources []Source
}

// Extension implementiert s0lite/websearch: Tool web_search + Command /search.
type Extension struct {
	Config     *core.Config
	Hooks      *core.HookRegistry
	Tools      *tools.Registry
	UI         *core.UI
	HTTPClient *http.Client
	BaseURL    string
	APIKeyFunc func() string
}

// NewExtension erzeugt eine konfigurierte Websearch-Extension.
func NewExtension(cfg *core.Config, hooks *core.HookRegistry, toolsReg *tools.Registry, ui *core.UI) *Extension {
	return &Extension{
		Config: cfg,
		Hooks:  hooks,
		Tools:  toolsReg,
		UI:     ui,
	}
}

func (e *Extension) ui() *core.UI {
	if e != nil && e.UI != nil {
		return e.UI
	}
	return core.DefaultUI
}

func (e *Extension) client() *http.Client {
	var base http.Client
	if e != nil && e.HTTPClient != nil {
		base = *e.HTTPClient
	} else {
		base.Timeout = DefaultTimeout
	}
	base.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &base
}

func (e *Extension) baseURL() string {
	if e != nil && strings.TrimSpace(e.BaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(e.BaseURL), "/")
	}
	return DefaultBaseURL
}

func (e *Extension) apiKey() string {
	if e != nil && e.APIKeyFunc != nil {
		if k := strings.TrimSpace(e.APIKeyFunc()); k != "" {
			return k
		}
	}
	for _, env := range []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"} {
		if k := strings.TrimSpace(os.Getenv(env)); k != "" {
			return k
		}
	}
	if e != nil && e.Config != nil {
		for _, key := range []string{"gemini_api_key", "google_api_key"} {
			if raw, ok := e.Config.Get(key); ok && raw != nil {
				if s := strings.TrimSpace(fmt.Sprint(raw)); s != "" {
					return s
				}
			}
		}
	}
	return ""
}

// Search führt eine Websuche über Gemini Google Search Grounding aus.
func (e *Extension) Search(ctx context.Context, query string, model string) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return Result{}, errors.New("Suchanfrage darf nicht leer sein")
	}
	if len([]rune(q)) > maxQueryRunes {
		return Result{}, fmt.Errorf("Suchanfrage überschreitet %d Zeichen", maxQueryRunes)
	}

	key := e.apiKey()
	if key == "" {
		return Result{}, errors.New("kein Gemini-API-Key gefunden (GEMINI_API_KEY oder GOOGLE_API_KEY setzen)")
	}

	m := strings.TrimSpace(model)
	if m == "" {
		m = DefaultModel
	}

	payload := map[string]any{
		"contents": []map[string]any{
			{
				"role": "user",
				"parts": []map[string]any{
					{"text": q},
				},
			},
		},
		"tools": []map[string]any{
			{"google_search": map[string]any{}},
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return Result{}, fmt.Errorf("Search-Payload serialisieren fehlgeschlagen: %w", err)
	}

	endpoint := fmt.Sprintf("%s/models/%s:generateContent", e.baseURL(), url.PathEscape(m))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return Result{}, fmt.Errorf("Search-Request erstellen fehlgeschlagen: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", key)

	resp, err := e.client().Do(req)
	if err != nil {
		return Result{}, fmt.Errorf("Google-Search-Aufruf fehlgeschlagen: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxRespBytes+1))
	if err != nil {
		return Result{}, fmt.Errorf("Search-Antwort lesen fehlgeschlagen: %w", err)
	}
	if len(respBytes) > maxRespBytes {
		return Result{}, errors.New("Search-Antwort überschreitet Größenlimit")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(respBytes))
		if len(msg) > 240 {
			msg = msg[:240] + "..."
		}
		return Result{}, fmt.Errorf("Google Search API Fehler (HTTP %d): %s", resp.StatusCode, msg)
	}

	return parseGenerateContentResponse(respBytes)
}

type generateContentResp struct {
	Candidates []struct {
		Content struct {
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"content"`
		GroundingMetadata struct {
			GroundingChunks []struct {
				Web struct {
					URI   string `json:"uri"`
					Title string `json:"title"`
				} `json:"web"`
			} `json:"groundingChunks"`
		} `json:"groundingMetadata"`
	} `json:"candidates"`
}

func parseGenerateContentResponse(data []byte) (Result, error) {
	var parsed generateContentResp
	if err := json.Unmarshal(data, &parsed); err != nil {
		return Result{}, fmt.Errorf("Search-Antwort parsen fehlgeschlagen: %w", err)
	}
	if len(parsed.Candidates) == 0 {
		return Result{}, errors.New("keine Suchantwort von Gemini erhalten")
	}

	cand := parsed.Candidates[0]
	var sb strings.Builder
	for _, p := range cand.Content.Parts {
		if t := strings.TrimSpace(p.Text); t != "" {
			if sb.Len() > 0 {
				sb.WriteString("\n")
			}
			sb.WriteString(t)
		}
	}

	seen := make(map[string]struct{})
	sources := make([]Source, 0, len(cand.GroundingMetadata.GroundingChunks))
	for _, ch := range cand.GroundingMetadata.GroundingChunks {
		u := strings.TrimSpace(ch.Web.URI)
		if u == "" {
			continue
		}
		if _, ok := seen[u]; ok {
			continue
		}
		seen[u] = struct{}{}
		title := strings.TrimSpace(ch.Web.Title)
		if title == "" {
			title = u
		}
		sources = append(sources, Source{Title: title, URL: u})
		if len(sources) >= maxSources {
			break
		}
	}

	answer := strings.TrimSpace(sb.String())
	if answer == "" && len(sources) == 0 {
		return Result{}, errors.New("leere Suchantwort von Gemini erhalten")
	}
	if len(sources) == 0 {
		return Result{}, errors.New("Gemini lieferte keine Grounding-Quellen (keine verifizierte Websuche)")
	}
	return Result{Answer: answer, Sources: sources}, nil
}

// FormatResult formatiert Antwort und Quellen kompakt im Code-Mode-Stil.
func FormatResult(res Result) string {
	var sb strings.Builder
	if res.Answer != "" {
		sb.WriteString(res.Answer)
	}
	if len(res.Sources) > 0 {
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		sb.WriteString("Sources:\n")
		for i, src := range res.Sources {
			fmt.Fprintf(&sb, "[%d] %s — %s\n", i+1, src.Title, src.URL)
		}
	}
	return strings.TrimRight(sb.String(), "\n")
}

func (e *Extension) webSearchTool() tools.Tool {
	return tools.Tool{
		Name:        "web_search",
		Description: "Search the web via Google Search grounding and return a concise answer with source URLs.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "Search query"},
				"model": map[string]any{"type": "string", "description": "Optional Gemini model ID (default: gemini-3.5-flash-lite)"},
			},
			"required": []string{"query"},
		},
		Run: func(ctx context.Context, args map[string]any) (tools.Result, error) {
			query, _ := args["query"].(string)
			model, _ := args["model"].(string)
			res, err := e.Search(ctx, query, model)
			if err != nil {
				return tools.Result{}, err
			}
			return tools.Result{Text: FormatResult(res)}, nil
		},
	}
}

func (e *Extension) searchCommand() core.Command {
	return core.Command{
		Name:        "search",
		Description: "Websuche über Google Search Grounding (<query>)",
		Run: func(ctx context.Context, args string) (int, error) {
			res, err := e.Search(ctx, args, "")
			if err != nil {
				return 1, err
			}
			e.ui().Write(FormatResult(res)+"\n", core.WriteOptions{})
			return 0, nil
		},
	}
}

// RegisterTools registriert das Tool web_search in reg.
func (e *Extension) RegisterTools(reg *tools.Registry) {
	if e == nil || reg == nil {
		return
	}
	e.Tools = reg
	reg.Register(e.webSearchTool())
}

// RegisterCommands registriert /search in cmds.
func (e *Extension) RegisterCommands(cmds *core.CommandRegistry) {
	if e == nil || cmds == nil {
		return
	}
	cmds.Register(e.searchCommand())
}

// Plugin liefert das gebündelte Plugin s0lite/websearch für die PluginRegistry.
func (e *Extension) Plugin() core.Plugin {
	return core.Plugin{
		Name: PluginName,
		Meta: core.PluginMeta{
			Title:       "Web Search",
			Description: "Websuche über Google Search Grounding (/search und web_search)",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			if reg == nil {
				return
			}
			reg.RegisterCommand(e.searchCommand())
			e.RegisterTools(e.Tools)
		},
	}
}
