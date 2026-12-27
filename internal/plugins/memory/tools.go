package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"sync"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/redact"
	"github.com/Sternrassler/s0lite/internal/tools"
)

func errResult(err error) tools.Result {
	var merr *Error
	if !errors.As(err, &merr) {
		merr = &Error{Code: ErrUnavailable, Message: err.Error()}
	}
	b, _ := json.Marshal(merr)
	return tools.Result{Text: string(b), OK: new(false)}
}

func okResult(raw []byte) tools.Result {
	return tools.Result{Text: string(raw), OK: new(true)}
}

func strArg(args map[string]any, key string) string {
	v, ok := args[key]
	if !ok || v == nil {
		return ""
	}
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func intArg(args map[string]any, key string, def, minV, maxV int) int {
	v, ok := args[key]
	if !ok || v == nil {
		return def
	}
	var n int
	switch t := v.(type) {
	case float64:
		n = int(t)
	case int:
		n = t
	default:
		return def
	}
	if n < minV {
		return minV
	}
	if n > maxV {
		return maxV
	}
	return n
}

func previewText(s string, maxRunes int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= maxRunes {
		return string(r)
	}
	if maxRunes <= 3 {
		return string(r[:maxRunes])
	}
	return string(r[:maxRunes-3]) + "..."
}

func (e *Extension) resolveScope(toolName string, args map[string]any) (string, string, error) {
	reqScope := strArg(args, "scope")
	var projectID string
	if reqScope == "" || reqScope == ScopeProject || reqScope == ScopeAll {
		var err error
		projectID, err = ResolveProjectID(e.cwd())
		if err != nil {
			return "", "", err
		}
	}
	return ValidateAndBindScope(toolName, reqScope, e.Isolate, projectID)
}

func (e *Extension) cwd() string {
	if e.CwdFunc != nil {
		if d := strings.TrimSpace(e.CwdFunc()); d != "" {
			return d
		}
	}
	return "."
}

// RegisterTools registriert die 5 Pflicht-Tools sowie alle vom Adapter
// angebotenen optionalen Tools (update, consolidate, health).
func (e *Extension) RegisterTools(reg *tools.Registry) {
	if e == nil || reg == nil || e.Client == nil || !e.Config.Enabled {
		return
	}

	reg.Register(e.recallTool())
	reg.Register(e.rememberTool())
	reg.Register(e.forgetTool())
	reg.Register(e.listTool())
	reg.Register(e.getTool())

	if e.Client.HasTool("update") {
		reg.Register(e.updateTool())
	}
	if e.Client.HasTool("consolidate") {
		reg.Register(e.consolidateTool())
	}
	if e.Client.HasTool("health") {
		reg.Register(e.healthTool())
	}
}

func (e *Extension) recallTool() tools.Tool {
	return tools.Tool{
		Name:        "memory_recall",
		Description: "Suche relevante Langzeiterinnerungen im konfigurierten Memory-Adapter.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string"},
				"scope": map[string]any{"type": "string", "enum": []string{ScopeProject, ScopeGlobal, ScopeAll}},
				"kind":  map[string]any{"type": "string", "enum": []string{"semantic", "episodic", "procedural"}},
				"tags":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 50},
			},
			"required": []string{"query"},
		},
		Run: func(ctx context.Context, args map[string]any) (tools.Result, error) {
			query := strArg(args, "query")
			if query == "" {
				return errResult(&Error{Code: ErrInvalidArgument, Message: "query is required"}), nil
			}
			scope, pid, err := e.resolveScope("recall", args)
			if err != nil {
				return errResult(err), nil
			}
			callArgs := map[string]any{
				"query": query,
				"scope": scope,
				"limit": intArg(args, "limit", 10, 1, 50),
			}
			if pid != "" {
				callArgs["project_id"] = pid
			}
			if k := strArg(args, "kind"); k != "" {
				callArgs["kind"] = k
			}
			if tags, ok := args["tags"]; ok && tags != nil {
				callArgs["tags"] = tags
			}
			raw, err := e.Client.CallTool(ctx, "recall", callArgs)
			if err != nil {
				return errResult(err), nil
			}
			res, err := UnmarshalResult[RecallResult](raw)
			if err != nil {
				return errResult(err), nil
			}
			if err := ValidateRecallResult(scope, pid, res); err != nil {
				return errResult(err), nil
			}
			return okResult(raw), nil
		},
	}
}

func (e *Extension) rememberTool() tools.Tool {
	return tools.Tool{
		Name:        "memory_remember",
		Description: "Speichert eine neue Langzeiterinnerung (erfordert standardmäßig Nutzerbestätigung).",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"content": map[string]any{"type": "string"},
				"scope":   map[string]any{"type": "string", "enum": []string{ScopeProject, ScopeGlobal}},
				"kind":    map[string]any{"type": "string", "enum": []string{"semantic", "episodic", "procedural"}},
				"tags":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"source":  map[string]any{"type": "string"},
			},
			"required": []string{"content"},
		},
		Run: func(ctx context.Context, args map[string]any) (tools.Result, error) {
			content := strArg(args, "content")
			if content == "" {
				return errResult(&Error{Code: ErrInvalidArgument, Message: "content is required"}), nil
			}
			scope, pid, err := e.resolveScope("remember", args)
			if err != nil {
				return errResult(err), nil
			}
			kind := strArg(args, "kind")
			if err := CheckWriteGate(e.Config.WritePolicy, e.Interactive, e.Confirm, WriteRequest{
				Operation: "remember",
				Scope:     scope,
				Kind:      kind,
				Preview:   previewText(content, 160),
			}); err != nil {
				return errResult(err), nil
			}
			callArgs := map[string]any{
				"content": content,
				"scope":   scope,
			}
			if pid != "" {
				callArgs["project_id"] = pid
			}
			if kind != "" {
				callArgs["kind"] = kind
			}
			if tags, ok := args["tags"]; ok && tags != nil {
				callArgs["tags"] = tags
			}
			if src := strArg(args, "source"); src != "" {
				callArgs["source"] = src
			}
			raw, err := e.Client.CallTool(ctx, "remember", callArgs)
			if err != nil {
				return errResult(err), nil
			}
			return okResult(raw), nil
		},
	}
}

func (e *Extension) forgetTool() tools.Tool {
	return tools.Tool{
		Name:        "memory_forget",
		Description: "Entfernt eine Erinnerung anhand ihrer ID aus dem aktiven Bestand.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":    map[string]any{"type": "string"},
				"scope": map[string]any{"type": "string", "enum": []string{ScopeProject, ScopeGlobal}},
			},
			"required": []string{"id"},
		},
		Run: func(ctx context.Context, args map[string]any) (tools.Result, error) {
			id := strArg(args, "id")
			if id == "" {
				return errResult(&Error{Code: ErrInvalidArgument, Message: "id is required"}), nil
			}
			scope, pid, err := e.resolveScope("forget", args)
			if err != nil {
				return errResult(err), nil
			}
			if err := CheckWriteGate(e.Config.WritePolicy, e.Interactive, e.Confirm, WriteRequest{
				Operation: "forget",
				Scope:     scope,
				TargetID:  id,
			}); err != nil {
				return errResult(err), nil
			}
			callArgs := map[string]any{"id": id, "scope": scope}
			if pid != "" {
				callArgs["project_id"] = pid
			}
			raw, err := e.Client.CallTool(ctx, "forget", callArgs)
			if err != nil {
				return errResult(err), nil
			}
			res, err := UnmarshalResult[ForgetResult](raw)
			if err != nil {
				return errResult(err), nil
			}
			if err := ValidateForgetResult(id, res); err != nil {
				return errResult(err), nil
			}
			return okResult(raw), nil
		},
	}
}

func (e *Extension) listTool() tools.Tool {
	return tools.Tool{
		Name:        "memory_list",
		Description: "Listet Erinnerungen stabil paginiert (created_at DESC, id ASC).",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"scope":  map[string]any{"type": "string", "enum": []string{ScopeProject, ScopeGlobal, ScopeAll}},
				"kind":   map[string]any{"type": "string", "enum": []string{"semantic", "episodic", "procedural"}},
				"tags":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
				"offset": map[string]any{"type": "integer", "minimum": 0},
			},
		},
		Run: func(ctx context.Context, args map[string]any) (tools.Result, error) {
			scope, pid, err := e.resolveScope("list", args)
			if err != nil {
				return errResult(err), nil
			}
			offset := intArg(args, "offset", 0, 0, 1<<30)
			callArgs := map[string]any{
				"scope":  scope,
				"limit":  intArg(args, "limit", 20, 1, 100),
				"offset": offset,
			}
			if pid != "" {
				callArgs["project_id"] = pid
			}
			if k := strArg(args, "kind"); k != "" {
				callArgs["kind"] = k
			}
			if tags, ok := args["tags"]; ok && tags != nil {
				callArgs["tags"] = tags
			}
			raw, err := e.Client.CallTool(ctx, "list", callArgs)
			if err != nil {
				return errResult(err), nil
			}
			res, err := UnmarshalResult[ListResult](raw)
			if err != nil {
				return errResult(err), nil
			}
			if err := ValidateListResult(scope, pid, offset, res); err != nil {
				return errResult(err), nil
			}
			return okResult(raw), nil
		},
	}
}

func (e *Extension) getTool() tools.Tool {
	return tools.Tool{
		Name:        "memory_get",
		Description: "Lädt eine einzelne Erinnerung vollständig anhand ihrer ID.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":    map[string]any{"type": "string"},
				"scope": map[string]any{"type": "string", "enum": []string{ScopeProject, ScopeGlobal}},
			},
			"required": []string{"id"},
		},
		Run: func(ctx context.Context, args map[string]any) (tools.Result, error) {
			id := strArg(args, "id")
			if id == "" {
				return errResult(&Error{Code: ErrInvalidArgument, Message: "id is required"}), nil
			}
			scope, pid, err := e.resolveScope("get", args)
			if err != nil {
				return errResult(err), nil
			}
			callArgs := map[string]any{"id": id, "scope": scope}
			if pid != "" {
				callArgs["project_id"] = pid
			}
			raw, err := e.Client.CallTool(ctx, "get", callArgs)
			if err != nil {
				return errResult(err), nil
			}
			res, err := UnmarshalResult[GetResult](raw)
			if err != nil {
				return errResult(err), nil
			}
			if err := ValidateIDItem(id, scope, pid, res.Item); err != nil {
				return errResult(err), nil
			}
			return okResult(raw), nil
		},
	}
}

func (e *Extension) updateTool() tools.Tool {
	return tools.Tool{
		Name:        "memory_update",
		Description: "Aktualisiert eine bestehende Erinnerung anhand ihrer ID.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":      map[string]any{"type": "string"},
				"scope":   map[string]any{"type": "string", "enum": []string{ScopeProject, ScopeGlobal}},
				"content": map[string]any{"type": "string"},
				"kind":    map[string]any{"type": "string", "enum": []string{"semantic", "episodic", "procedural"}},
				"tags":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			},
			"required": []string{"id"},
		},
		Run: func(ctx context.Context, args map[string]any) (tools.Result, error) {
			id := strArg(args, "id")
			if id == "" {
				return errResult(&Error{Code: ErrInvalidArgument, Message: "id is required"}), nil
			}
			content := strArg(args, "content")
			kind := strArg(args, "kind")
			tags, hasTags := args["tags"]
			if content == "" && kind == "" && !hasTags {
				return errResult(&Error{Code: ErrInvalidArgument, Message: "at least one field (content, kind, tags) is required"}), nil
			}
			scope, pid, err := e.resolveScope("update", args)
			if err != nil {
				return errResult(err), nil
			}
			if err := CheckWriteGate(e.Config.WritePolicy, e.Interactive, e.Confirm, WriteRequest{
				Operation: "update",
				Scope:     scope,
				Kind:      kind,
				TargetID:  id,
				Preview:   previewText(content, 160),
			}); err != nil {
				return errResult(err), nil
			}
			callArgs := map[string]any{"id": id, "scope": scope}
			if pid != "" {
				callArgs["project_id"] = pid
			}
			if content != "" {
				callArgs["content"] = content
			}
			if kind != "" {
				callArgs["kind"] = kind
			}
			if hasTags && tags != nil {
				callArgs["tags"] = tags
			}
			raw, err := e.Client.CallTool(ctx, "update", callArgs)
			if err != nil {
				return errResult(err), nil
			}
			res, err := UnmarshalResult[UpdateResult](raw)
			if err != nil {
				return errResult(err), nil
			}
			if err := ValidateIDItem(id, scope, pid, res.Item); err != nil {
				return errResult(err), nil
			}
			return okResult(raw), nil
		},
	}
}

func (e *Extension) consolidateTool() tools.Tool {
	return tools.Tool{
		Name:        "memory_consolidate",
		Description: "Erzeugt ein read-only Konsolidierungs-/Dreaming-Protokoll mit Vorschlägen (dry_run: true).",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"scope": map[string]any{"type": "string", "enum": []string{ScopeProject, ScopeGlobal}},
			},
		},
		Run: func(ctx context.Context, args map[string]any) (tools.Result, error) {
			scope, pid, err := e.resolveScope("consolidate", args)
			if err != nil {
				return errResult(err), nil
			}
			callArgs := map[string]any{"scope": scope, "dry_run": true}
			if pid != "" {
				callArgs["project_id"] = pid
			}
			raw, err := e.Client.CallTool(ctx, "consolidate", callArgs)
			if err != nil {
				return errResult(err), nil
			}
			return okResult(raw), nil
		},
	}
}

func (e *Extension) healthTool() tools.Tool {
	return tools.Tool{
		Name:        "memory_health",
		Description: "Prüft Status und Metadaten des konfigurierten Memory-Adapters (auch im Isolationsmodus).",
		Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
		Run: func(ctx context.Context, args map[string]any) (tools.Result, error) {
			raw, err := e.Client.CallTool(ctx, "health", map[string]any{})
			if err != nil {
				return errResult(err), nil
			}
			if _, err := UnmarshalResult[HealthResult](raw); err != nil {
				return errResult(err), nil
			}
			return okResult(raw), nil
		},
	}
}

// ShouldShowDreamReminder prüft die optionale Dreaming-Erinnerung (read-only).
// Die Erinnerung erscheint nur, wenn last_consolidated_at strikt älter als
// ConsolidateReminderDays * 24h ist.
func (e *Extension) ShouldShowDreamReminder(ctx context.Context, nowFunc func() time.Time) (string, bool) {
	if e == nil || !e.Config.Enabled || e.Config.ConsolidateReminderDays <= 0 || e.Client == nil || !e.Client.HasTool("health") {
		return "", false
	}
	raw, err := e.Client.CallTool(ctx, "health", map[string]any{})
	if err != nil {
		return "", false
	}
	h, err := UnmarshalResult[HealthResult](raw)
	if err != nil || !h.OK || strings.TrimSpace(h.LastConsolidatedAt) == "" {
		return "", false
	}
	last, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(h.LastConsolidatedAt))
	if err != nil {
		last, err = time.Parse(time.RFC3339, strings.TrimSpace(h.LastConsolidatedAt))
		if err != nil {
			return "", false
		}
	}
	now := time.Now().UTC()
	if nowFunc != nil {
		now = nowFunc().UTC()
	}
	interval := time.Duration(e.Config.ConsolidateReminderDays) * 24 * time.Hour
	if now.Sub(last) <= interval {
		return "", false
	}
	return fmt.Sprintf("Memory-Hinweis: Letzte Konsolidierung am %s (Intervall: %d Tage).", h.LastConsolidatedAt, e.Config.ConsolidateReminderDays), true
}

const memoryHarnessText = `Long-term memory is active. Before pushes, PRs, merges, releases, deployments, or project-specific workflows, check relevant rules and context via memory_recall (short keywords) or memory_list (kind: "procedural"). After authorized pushes, PR merges, or releases, follow any remembered CI/CD monitoring rules proactively without waiting to be asked again.`

// StartupHints liefert optionale, strikt read-only Start-Hinweise (Truth-Tier,
// Preload mit token_budget*4 Runen-Limit und ggf. Dreaming-Erinnerung).
func (e *Extension) StartupHints(ctx context.Context, nowFunc func() time.Time) string {
	if e == nil || !e.Config.Enabled || e.Client == nil {
		return ""
	}
	var parts []string
	if e.Config.Preload.Enabled {
		var scopeArgs map[string]any
		if !e.Isolate {
			scopeArgs = map[string]any{"scope": ScopeAll}
		}
		scope, pid, err := e.resolveScope("recall", scopeArgs)
		if err == nil {
			lim := e.Config.Preload.Limit
			if lim <= 0 {
				lim = DefaultPreloadLimit
			}
			budget := e.Config.Preload.TokenBudget
			if budget <= 0 {
				budget = DefaultPreloadTokenBudget
			}
			maxRunes := budget * 4

			var items []RecallItem
			q := strings.TrimSpace(e.Config.Preload.Query)
			if q == "" && e.Client.HasTool("recall") {
				procArgs := map[string]any{
					"query": "",
					"scope": scope,
					"kind":  "procedural",
					"limit": lim,
				}
				if pid != "" {
					procArgs["project_id"] = pid
				}
				if raw, err := e.Client.CallTool(ctx, "recall", procArgs); err == nil {
					if res, err := UnmarshalResult[RecallResult](raw); err == nil && ValidateRecallResult(scope, pid, res) == nil {
						items = res.Items
					}
				}
			}
			if len(items) == 0 && e.Client.HasTool("recall") {
				if q == "" {
					q = DefaultPreloadQuery
				}
				callArgs := map[string]any{
					"query": q,
					"scope": scope,
					"limit": lim,
				}
				if pid != "" {
					callArgs["project_id"] = pid
				}
				if raw, err := e.Client.CallTool(ctx, "recall", callArgs); err == nil {
					if res, err := UnmarshalResult[RecallResult](raw); err == nil && ValidateRecallResult(scope, pid, res) == nil {
						items = res.Items
					}
				}
			}
			if block := FormatPreload(items, maxRunes); block != "" {
				parts = append(parts, block)
			}
		}
	}
	if reminder, ok := e.ShouldShowDreamReminder(ctx, nowFunc); ok {
		parts = append(parts, reminder)
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "\n\n")
}

// RegisterHooks registriert den Memory-Workflow-Harness sowie den optionalen,
// strikt read-only Start-Hinweis (Preload + Dreaming-Reminder) einmalig pro
// Session in agent.sections.
func (e *Extension) RegisterHooks(hooks *core.HookRegistry) {
	if e == nil || hooks == nil || !e.Config.Enabled || e.Client == nil {
		return
	}
	var once sync.Once
	var cached string
	hooks.After("agent.sections", 0, func(call *core.Call) error {
		if call == nil || len(call.Args) == 0 {
			return nil
		}
		dst, ok := call.Args[0].(*[]agent.Section)
		if !ok || dst == nil {
			return nil
		}
		once.Do(func() {
			timeout := time.Duration(e.Config.TimeoutSeconds) * time.Second
			if timeout <= 0 {
				timeout = DefaultTimeoutSeconds * time.Second
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			cached = e.StartupHints(ctx, nil)
		})
		text := memoryHarnessText
		if cached != "" {
			text = text + "\n\nPreloaded memory:\n" + cached
		}
		*dst = append(*dst, agent.Section{
			Name: "memory",
			Text: text,
		})
		return nil
	})
	hooks.After("extensions.info.info", 0, func(c *core.Call) error {
		for _, arg := range c.Args {
			if dst, ok := arg.(*[]core.InfoSection); ok && dst != nil {
				*dst = append(*dst, e.infoSection())
				return nil
			}
		}
		return nil
	})
}

func (e *Extension) activeToolNames() []string {
	if e == nil || !e.Config.Enabled || e.Client == nil {
		return nil
	}
	var out []string
	for _, name := range []string{"recall", "remember", "forget", "list", "get", "update", "consolidate", "health"} {
		if e.Client.HasTool(name) {
			out = append(out, "memory_"+name)
		}
	}
	return out
}

func (e *Extension) infoSection() core.InfoSection {
	lines := []string{
		fmt.Sprintf("Enabled: %v", e.Config.Enabled),
	}
	if server := strings.TrimSpace(e.Config.Server); server != "" {
		lines = append(lines, "Server: "+server)
	}
	if policy := strings.TrimSpace(e.Config.WritePolicy); policy != "" {
		lines = append(lines, "Write policy: "+policy)
	}
	lines = append(lines, fmt.Sprintf("Isolate: %v", e.Isolate))
	if e.StartErr != nil {
		lines = append(lines, "Error: "+e.StartErr.Error())
	}
	if toolsList := e.activeToolNames(); len(toolsList) > 0 {
		lines = append(lines, "Tools: "+strings.Join(toolsList, ", "))
	}
	if e.MCPExt != nil && strings.TrimSpace(e.Config.Server) != "" {
		if scfg, ok, _ := e.MCPExt.ResolveReservedServer(e.Config.Server); ok && len(scfg.Args) > 0 {
			if dirs := memoryDirLines(scfg.Args); len(dirs) > 0 {
				lines = append(lines, "Directories:")
				lines = append(lines, dirs...)
			}
		}
	}
	return core.InfoSection{Title: "Memory", Lines: lines}
}

func memoryDirLines(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case (arg == "--root" || arg == "-root") && i+1 < len(args):
			i++
			if dir := strings.TrimSpace(args[i]); dir != "" {
				out = append(out, "  "+dir+" (read-write)")
			}
		case strings.HasPrefix(arg, "--root="):
			if dir := strings.TrimSpace(strings.TrimPrefix(arg, "--root=")); dir != "" {
				out = append(out, "  "+dir+" (read-write)")
			}
		case strings.HasPrefix(arg, "-root="):
			if dir := strings.TrimSpace(strings.TrimPrefix(arg, "-root=")); dir != "" {
				out = append(out, "  "+dir+" (read-write)")
			}
		case (arg == "--source" || arg == "-source") && i+1 < len(args):
			i++
			if dir := strings.TrimSpace(args[i]); dir != "" {
				out = append(out, "  "+dir+" (read-only)")
			}
		case strings.HasPrefix(arg, "--source="):
			if dir := strings.TrimSpace(strings.TrimPrefix(arg, "--source=")); dir != "" {
				out = append(out, "  "+dir+" (read-only)")
			}
		case strings.HasPrefix(arg, "-source="):
			if dir := strings.TrimSpace(strings.TrimPrefix(arg, "-source=")); dir != "" {
				out = append(out, "  "+dir+" (read-only)")
			}
		}
	}
	return out
}

// RegisterCommand registriert den Slash-Command /memory zur Status- und Tool-Anzeige.
func (e *Extension) RegisterCommand(cmds *core.CommandRegistry) {
	if e == nil || cmds == nil {
		return
	}
	cmds.Register(core.Command{
		Name:        "memory",
		Description: "Memory-Plugin-Status und aktive Tools anzeigen",
		Run: func(ctx context.Context, args string) (int, error) {
			var out = e.UI
			if out == nil {
				return 0, nil
			}
			stdout, _ := out.Writers()
			fmt.Fprintf(stdout, "memory: enabled=%v server=%s write_policy=%s isolate=%v\n",
				e.Config.Enabled, e.Config.Server, e.Config.WritePolicy, e.Isolate)
			if e.StartErr != nil {
				fmt.Fprintf(stdout, "error: %v\n", e.StartErr)
				return 0, nil
			}
			if !e.Config.Enabled || e.Client == nil {
				return 0, nil
			}
			toolsList := e.activeToolNames()
			if len(toolsList) > 0 {
				fmt.Fprintf(stdout, "tools: %s\n", strings.Join(toolsList, ", "))
			}
			if e.Client.HasTool("health") {
				if raw, err := e.Client.CallTool(ctx, "health", map[string]any{}); err == nil {
					fmt.Fprintf(stdout, "health: %s\n", strings.TrimSpace(string(raw)))
				}
			}
			return 0, nil
		},
	})
}

// RecordSessionSummary schreibt beim sauberen Session-Ende optional einen
// kompakten episodic-Eintrag im project-Scope (nur bei enabled=true,
// session_summary=true, write_policy=auto und mindestens einem Tool-Aufruf).
func (e *Extension) RecordSessionSummary(ctx context.Context, sessionID, title string, toolCalls int, now time.Time) (bool, error) {
	if e == nil || !e.Config.Enabled || !e.Config.SessionSummary || e.Config.WritePolicy != WritePolicyAuto || e.Client == nil {
		return false, nil
	}
	if toolCalls <= 0 || !e.Client.HasTool("remember") {
		return false, nil
	}
	scope, pid, err := e.resolveScope("remember", map[string]any{"scope": ScopeProject})
	if err != nil {
		return false, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	date := now.UTC().Format("2006-01-02")
	sid := strings.TrimSpace(sessionID)
	if len(sid) > 12 {
		sid = sid[:12]
	}
	if sid == "" {
		sid = "unknown"
	}
	cleanTitle := strings.TrimSpace(redact.Text(title))
	cleanTitle = strings.ReplaceAll(cleanTitle, "\n", " ")
	if runes := []rune(cleanTitle); len(runes) > 140 {
		cleanTitle = string(runes[:137]) + "..."
	}
	if cleanTitle == "" {
		cleanTitle = "(untitled session)"
	}
	content := fmt.Sprintf("Session %s (%s): %s (tool_calls=%d).", date, sid, cleanTitle, toolCalls)
	args := map[string]any{
		"scope":      scope,
		"project_id": pid,
		"kind":       "episodic",
		"tags":       []string{"session-end", "episodic"},
		"source":     "session-end",
		"content":    content,
	}
	if _, err := e.Client.CallTool(ctx, "remember", args); err != nil {
		return false, err
	}
	return true, nil
}
