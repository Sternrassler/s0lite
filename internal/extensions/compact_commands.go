package extensions

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

func (c *CompactExtension) SummaryContext(ctx context.Context, text string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	tmpl := strings.TrimRight(c.loadPrompt("compaction-summary", defaultCompactionSummaryPrompt), "\r\n")
	rendered := strings.ReplaceAll(tmpl, "{summary}", strings.TrimSpace(text))
	hooks := c.hooks()
	if hooks == nil {
		return rendered, nil
	}
	res, err := hooks.InvokeContext(ctx, "compact.summary", func(_ context.Context, _ *core.Call) (any, error) {
		return rendered, nil
	}, text)
	if err != nil {
		return "", err
	}
	if s, ok := res.(string); ok {
		return s, nil
	}
	return rendered, nil
}

// Summary formatiert die User-Nachricht nach einer Compaction über
// compaction-summary und den Hook "compact.summary".
func (c *CompactExtension) Summary(text string) string {
	out, err := c.SummaryContext(context.Background(), text)
	if err != nil {
		tmpl := strings.TrimRight(c.loadPrompt("compaction-summary", defaultCompactionSummaryPrompt), "\r\n")
		return strings.ReplaceAll(tmpl, "{summary}", strings.TrimSpace(text))
	}
	return out
}

// Compact fasst die laufende Konversation über das LLM zusammen, baut System-Prompt
// (falls vorhanden) und Summary-Nachricht neu auf und archiviert über agent.Restart.
// Bei Fehler oder Abbruch bleibt die Konversation unverändert.
func (c *CompactExtension) Compact(ctx context.Context, instructions string) error {
	if c == nil || c.Agent == nil || c.Store == nil {
		return errors.New("Agent oder Store darf nicht nil sein")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	wasWorking := !c.Agent.Idle()
	return c.Agent.Work("compact", func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		origMsgs := c.Store.Messages()
		if len(origMsgs) == 0 {
			return nil
		}

		c.Agent.State(ctx, "Compacting")
		defer func() {
			if wasWorking {
				c.Agent.State(context.Background(), "working")
			} else {
				c.Agent.State(context.Background(), "")
			}
		}()

		beforeTokens := c.Size()

		promptText := strings.TrimRight(c.loadPrompt("compaction", defaultCompactionPrompt), "\r\n")
		if trimmedInstr := strings.TrimSpace(instructions); trimmedInstr != "" {
			promptText += "\n\n" + trimmedInstr
		}

		reqMsgs := make([]llm.Message, 0, len(origMsgs)+1)
		reqMsgs = append(reqMsgs, origMsgs...)
		reqMsgs = append(reqMsgs, llm.Message{
			Role:    "user",
			Content: promptText,
		})

		resp, err := c.client().Complete(ctx, llm.Request{
			Messages: reqMsgs,
		})
		if err != nil {
			return err
		}

		c.mu.RLock()
		prevHasUsage := c.hasUsage
		prevLastTokens := c.lastTokens
		prevCountedMsgs := c.countedMsgs
		prevDeltaMsgs := llm.CloneMessages(c.deltaMsgs)
		c.mu.RUnlock()

		compacted := false
		defer func() {
			if !compacted {
				c.mu.Lock()
				c.hasUsage = prevHasUsage
				c.lastTokens = prevLastTokens
				c.countedMsgs = prevCountedMsgs
				c.deltaMsgs = prevDeltaMsgs
				c.mu.Unlock()
			}
		}()

		c.Agent.Count(ctx, resp.Usage)

		summaryRaw := strings.TrimSpace(resp.Message.Text())
		if summaryRaw == "" {
			return errors.New("Compaction lieferte keine Zusammenfassung")
		}

		hasSystem := slices.ContainsFunc(origMsgs, func(m llm.Message) bool {
			return m.Role == "system"
		})

		newMsgs := make([]llm.Message, 0, 2)
		var checksums map[string]string
		if hasSystem {
			sysText, cs, err := c.Agent.BuildSystemPrompt(ctx)
			if err != nil {
				return err
			}
			checksums = cs
			newMsgs = append(newMsgs, llm.Message{
				Role:    "system",
				Content: sysText,
			})
		}

		summaryMsg, err := c.SummaryContext(ctx, summaryRaw)
		if err != nil {
			return err
		}
		anchorBlock, anchorInitialTask := c.buildCompactionAnchor(ctx, origMsgs)
		if anchorBlock != "" {
			summaryMsg = escapeAnchorTags(summaryMsg) + "\n\n" + anchorBlock
		}
		newMsgs = append(newMsgs, llm.Message{
			Role:    "user",
			Content: summaryMsg,
		})

		if err := c.Agent.Restart(ctx, newMsgs); err != nil {
			return err
		}
		compacted = true
		if anchorInitialTask != "" {
			_ = c.Store.Update(anchorMetaKey, anchorInitialTask)
		}
		if hasSystem {
			_ = c.Store.Update("sections", checksums)
		}
		c.resetUsage()
		if hooks := c.hooks(); hooks != nil {
			_, _ = hooks.InvokeContext(ctx, "compaction.finish", nil, c.Store)
		}

		afterTokens := c.Size()
		c.ui().Write(
			fmt.Sprintf("Context compacted %s to %s tokens\n", core.Number(beforeTokens), core.Number(afterTokens)),
			core.WriteOptions{Color: "muted"},
		)
		return nil
	})
}

func injectAgentMoreMessage(call *core.Call, msg string) {
	if call == nil || strings.TrimSpace(msg) == "" {
		return
	}
	injectedToSink := false
	for _, arg := range call.Args {
		switch target := arg.(type) {
		case *[]string:
			if target != nil {
				*target = append(*target, msg)
				injectedToSink = true
			}
		case func(string):
			if target != nil {
				target(msg)
				injectedToSink = true
			}
		}
	}
	if call.Extras != nil {
		if fn, ok := call.Extras["inject"].(func(string)); ok && fn != nil {
			fn(msg)
			injectedToSink = true
		}
		if dst, ok := call.Extras["messages"].(*[]string); ok && dst != nil {
			*dst = append(*dst, msg)
			injectedToSink = true
		} else if existing, ok := call.Extras["messages"].([]string); ok {
			call.Extras["messages"] = append(existing, msg)
		} else {
			call.Extras["messages"] = []string{msg}
		}
	}
	switch res := call.Result.(type) {
	case []string:
		call.SetResult(append(res, msg))
	case bool:
		call.SetResult(true)
	default:
		if !injectedToSink && !call.HasResult() {
			call.SetResult([]string{msg})
		}
	}
}

// ToolWarnThreshold liest context.tool_warn_threshold gemäß Defaulting-Vertrag:
// fehlender Schlüssel liefert DefaultToolWarnThreshold; explizites 0 deaktiviert die Bremse.
func (c *CompactExtension) ToolWarnThreshold() int {
	cfg := c.config()
	if cfg == nil {
		return DefaultToolWarnThreshold
	}
	if raw, ok := cfg.Get("context", "tool_warn_threshold"); ok {
		if n, ok := asInt(raw); ok {
			if n < 0 {
				return 0
			}
			return n
		}
	}
	return DefaultToolWarnThreshold
}

func (c *CompactExtension) onAgentTurnResetTools(_ *core.Call) error {
	c.mu.Lock()
	c.toolCallsInTurn = 0
	c.toolWarnedInTurn = false
	c.mu.Unlock()
	return nil
}

func (c *CompactExtension) onToolsGroup(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	n, ok := call.Args[0].(int)
	if !ok || n <= 0 {
		return nil
	}
	c.mu.Lock()
	c.toolCallsInTurn += n
	c.mu.Unlock()
	return nil
}

func (c *CompactExtension) maybeWarnToolCalls(call *core.Call) {
	threshold := c.ToolWarnThreshold()
	if threshold <= 0 {
		return
	}
	c.mu.Lock()
	shouldWarn := c.toolCallsInTurn >= threshold && !c.toolWarnedInTurn
	if shouldWarn {
		c.toolWarnedInTurn = true
	}
	c.mu.Unlock()
	if shouldWarn {
		injectAgentMoreMessage(call, defaultToolWarnMessage)
	}
}

func (c *CompactExtension) onAgentMore(call *core.Call) error {
	if call == nil || call.Err != nil {
		return nil
	}
	c.maybeWarnToolCalls(call)
	compact, _ := c.Limits()
	if c.Size() < compact {
		return nil
	}
	ctx := call.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.Compact(ctx, ""); err != nil {
		return fmt.Errorf("automatische Kompaktierung fehlgeschlagen: %w", err)
	}

	hasToolCalls := false
	if len(call.Args) > 1 {
		switch tcs := call.Args[1].(type) {
		case []llm.ToolCall:
			hasToolCalls = len(tcs) > 0
		case bool:
			hasToolCalls = tcs
		}
	}
	if hasToolCalls {
		contPrompt := strings.TrimSpace(c.loadPrompt("compaction-continue", defaultCompactionContinuePrompt))
		injectAgentMoreMessage(call, contPrompt)
	}
	return nil
}

func (c *CompactExtension) onKernelMessage(call *core.Call) error {
	if call == nil || call.Err != nil || len(call.Args) == 0 {
		return nil
	}
	text, _ := call.Args[0].(string)
	if strings.TrimSpace(text) == "" {
		return nil
	}
	msgTokens := c.Estimate([]llm.Message{{Role: "user", Content: text}})
	_, limit := c.Limits()
	if c.Size()+msgTokens < limit {
		return nil
	}

	ctx := call.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if c.Store != nil && len(c.Store.Messages()) > 0 {
		if err := c.Compact(ctx, ""); err != nil {
			return fmt.Errorf("Vorab-Kompaktierung fehlgeschlagen: %w", err)
		}
	}

	if afterSize := c.Size(); afterSize+msgTokens >= limit {
		return fmt.Errorf(
			"Nachricht überschreitet das Kontextlimit (%s + %s >= %s Tokens); bitte Nachricht kürzen oder Limit mit /context <compact> <limit> anpassen",
			core.Number(afterSize),
			core.Number(msgTokens),
			core.Number(limit),
		)
	}
	return nil
}

func parseTokenLimit(raw string) (int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, fmt.Errorf("ungültiger Token-Wert %q", raw)
	}

	mult := 1.0
	numPart := trimmed
	last := trimmed[len(trimmed)-1]
	switch last {
	case 'k', 'K':
		mult = 1000
		numPart = strings.TrimSpace(trimmed[:len(trimmed)-1])
	case 'm', 'M':
		mult = 1000000
		numPart = strings.TrimSpace(trimmed[:len(trimmed)-1])
	}
	if numPart == "" {
		return 0, fmt.Errorf("ungültiger Token-Wert %q", raw)
	}

	val, err := strconv.ParseFloat(numPart, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 {
		return 0, fmt.Errorf("ungültiger Token-Wert %q", raw)
	}
	scaled := math.Round(val * mult)
	if scaled <= 0 || scaled > float64(math.MaxInt) {
		return 0, fmt.Errorf("Token-Wert %q außerhalb des gültigen Bereichs", raw)
	}
	return int(scaled), nil
}

func calcContextPercent(tokens, limit int) int {
	if limit <= 0 || tokens <= 0 {
		return 0
	}
	return (tokens*100 + limit/2) / limit
}

// Breakdown ermittelt die geschätzte Kontext-Aufteilung (einzelne AGENTS.md-Dateien,
// Skills, System prompt, Conversation) absteigend sortiert nach Token-Größe.
func (c *CompactExtension) Breakdown(ctx context.Context) []ContextBreakdownItem {
	if ctx == nil {
		ctx = context.Background()
	}
	cwd := c.currentCwd()
	var items []ContextBreakdownItem

	agentsTokens := 0
	ctxExt := c.contextExt()
	for _, path := range ctxExt.Files(cwd) {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		content := strings.TrimRight(string(raw), "\r\n")
		block := fmt.Sprintf("<file path=\"%s\">\n%s\n</file>", path, content)
		tok := c.Estimate([]llm.Message{{Role: "system", Content: block}})
		agentsTokens += tok
		items = append(items, ContextBreakdownItem{
			Label:  shortenHome(path),
			Tokens: tok,
		})
	}

	skillsTokens := 0
	skillsExt := c.skillsExt()
	if listing := skillsExt.Listing(); strings.TrimSpace(listing) != "" {
		tmpl := strings.TrimRight(skillsExt.loadPromptTemplate(), "\r\n")
		rendered := strings.ReplaceAll(tmpl, "{skills}", listing)
		skillsTokens = c.Estimate([]llm.Message{{Role: "system", Content: agent.FormatSection("skills", rendered)}})
		items = append(items, ContextBreakdownItem{
			Label:  "Skills",
			Tokens: skillsTokens,
		})
	}

	var storedSysMsgs []llm.Message
	var convMsgs []llm.Message
	if c.Store != nil {
		for _, m := range c.Store.Messages() {
			if m.Role == "system" {
				storedSysMsgs = append(storedSysMsgs, m)
			} else {
				convMsgs = append(convMsgs, m)
			}
		}
	}

	sysPromptTokens := 0
	if len(storedSysMsgs) > 0 {
		totalSys := c.Estimate(storedSysMsgs)
		if totalSys > agentsTokens+skillsTokens {
			sysPromptTokens = totalSys - agentsTokens - skillsTokens
		}
	} else {
		var b strings.Builder
		b.WriteString(strings.TrimRight(c.loadPrompt("system", ""), "\r\n"))
		if c.Agent != nil {
			for _, sec := range c.Agent.Sections(ctx) {
				if sec.Name == "context" || sec.Name == "skills" {
					continue
				}
				b.WriteString("\n\n")
				b.WriteString(agent.FormatSection(sec.Name, sec.Text))
			}
		}
		sysPromptTokens = c.Estimate([]llm.Message{{Role: "system", Content: b.String()}})
	}
	items = append(items, ContextBreakdownItem{
		Label:  "System prompt",
		Tokens: sysPromptTokens,
	})

	convTokens := c.Estimate(convMsgs)
	items = append(items, ContextBreakdownItem{
		Label:  "Conversation",
		Tokens: convTokens,
	})

	slices.SortStableFunc(items, func(a, b ContextBreakdownItem) int {
		return cmp.Compare(b.Tokens, a.Tokens)
	})
	return items
}

func (c *CompactExtension) collectReportLines(ctx context.Context) ([]string, error) {
	hooks := c.hooks()
	if hooks == nil {
		return nil, nil
	}
	var lines []string
	res, err := hooks.InvokeContext(ctx, "compact.report", func(_ context.Context, _ *core.Call) (any, error) {
		return &lines, nil
	}, &lines)
	if err != nil {
		return nil, err
	}
	switch extra := res.(type) {
	case []string:
		if len(lines) == 0 && len(extra) > 0 {
			lines = append(lines, extra...)
		}
	case string:
		if strings.TrimSpace(extra) != "" && len(lines) == 0 {
			lines = append(lines, strings.Split(strings.TrimRight(extra, "\r\n"), "\n")...)
		}
	}
	return lines, nil
}

func (c *CompactExtension) runCompactCommand(ctx context.Context, args string) (int, error) {
	if c != nil && c.Agent != nil && c.Store != nil && len(c.Store.Messages()) == 0 {
		c.ui().Write("Nothing to compact\n", core.WriteOptions{Color: "muted"})
		return 0, nil
	}
	var instructions string
	if raw, ok := core.CommandArgsFromContext(ctx); ok {
		instructions = strings.TrimSpace(strings.Join(raw, " "))
	} else {
		instructions = strings.TrimSpace(args)
	}
	if err := c.Compact(ctx, instructions); err != nil {
		return 1, err
	}
	return 0, nil
}

func (c *CompactExtension) runContextCommand(ctx context.Context, args string) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ui := c.ui()
	fields := commandFieldArgs(ctx, args)

	if len(fields) == 2 {
		compactVal, err := parseTokenLimit(fields[0])
		if err != nil {
			return 1, err
		}
		limitVal, err := parseTokenLimit(fields[1])
		if err != nil {
			return 1, err
		}
		if compactVal >= limitVal {
			return 1, fmt.Errorf("compact (%s) muss kleiner als limit (%s) sein", fields[0], fields[1])
		}

		cfg := c.config()
		if cfg == nil {
			return 1, errors.New("keine Konfiguration verfügbar")
		}
		if err := cfg.Save(map[string]any{
			"context": map[string]any{
				"compact": compactVal,
				"limit":   limitVal,
			},
		}, true); err != nil {
			return 1, err
		}

		compactStr := core.Number(compactVal)
		limitStr := core.Number(limitVal)
		ui.Write(fmt.Sprintf("Context limits: compacts at %s · limit %s\n", compactStr, limitStr), core.WriteOptions{})

		noteText := fmt.Sprintf("compacts at %s, limit %s", compactStr, limitStr)
		if c.Agent != nil {
			_ = c.Agent.Note(ctx, "context", noteText)
		} else if hooks := c.hooks(); hooks != nil {
			_, _ = hooks.InvokeContext(ctx, "agent.note", nil, "context", noteText)
		}
		return 0, nil
	}

	if len(fields) != 0 {
		return 1, errors.New("Verwendung: /context [<compact at> <limit>]")
	}

	used := c.Size()
	compact, limit := c.Limits()
	hdr := fmt.Sprintf("%s used · compacts at %s · limit %s", core.Number(used), core.Number(compact), core.Number(limit))
	if skillsExt := c.skillsExt(); skillsExt != nil {
		sMode, _, _, _ := skillsExt.ListingConfig()
		hdr += fmt.Sprintf(" · skills %s (%d)", sMode, len(skillsExt.Skills()))
	}
	hdr += fmt.Sprintf(" · tool-warn %d", c.ToolWarnThreshold())
	if ctxExt := c.contextExt(); ctxExt != nil {
		cwd := ""
		if cfg := c.config(); cfg != nil {
			cwd = cfg.Cwd
		}
		for _, p := range ctxExt.Files(cwd) {
			if raw, err := os.ReadFile(p); err == nil {
				lines := strings.Count(string(raw), "\n")
				if len(raw) > 0 && raw[len(raw)-1] != '\n' {
					lines++
				}
				if lines > 150 {
					hdr += fmt.Sprintf(" · warn: %s (%d lines >150)", core.SanitizeTerminalText(shortenHome(p)), lines)
				}
			}
		}
	}
	ui.Write(hdr+"\n", core.WriteOptions{})

	items := c.Breakdown(ctx)
	ui.Write("Estimated context window breakdown:\n", core.WriteOptions{})
	for _, item := range items {
		pct := calcContextPercent(item.Tokens, limit)
		ui.Write(
			fmt.Sprintf("  %3d%% ~%s  %s\n", pct, core.Number(item.Tokens), core.SanitizeTerminalText(item.Label)),
			core.WriteOptions{},
		)
	}

	reportLines, err := c.collectReportLines(ctx)
	if err != nil {
		return 1, err
	}
	if len(reportLines) > 0 {
		ui.Write("\n", core.WriteOptions{})
		for _, line := range reportLines {
			ui.Write(core.SanitizeTerminalText(strings.TrimRight(line, "\r\n"))+"\n", core.WriteOptions{})
		}
	}
	return 0, nil
}

func (c *CompactExtension) compactCommand() core.Command {
	return core.Command{
		Name:        "compact",
		Description: "Kompaktiert den Konversationsverlauf ([what to keep])",
		Run:         c.runCompactCommand,
	}
}

func (c *CompactExtension) contextCommand() core.Command {
	return core.Command{
		Name:        "context",
		Description: "Zeigt Kontextnutzung und Breakdown oder setzt Limits (<compact> <limit>)",
		Run:         c.runContextCommand,
	}
}

func (c *CompactExtension) onStatuslineItems(call *core.Call) error {
	appendStatuslineItem(call, Item{
		Title: "context",
		Text:  c.StatusItem(),
	})
	return nil
}

// RegisterHooks registriert alle Lebenszyklus-, Auto-Compaction- und Statusline-Hooks.
func (c *CompactExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.After("agent.count", 0, c.onAgentCount)
	hooks.After("agent.keep", 0, c.onAgentKeep)
	for _, name := range []string{
		"chat.start",
		"chat.new",
		"agent.restart",
		"compaction.finish",
	} {
		hooks.After(name, 0, c.onResetUsage)
	}
	hooks.Before("agent.turn", -1, c.onAgentTurnResetTools)
	hooks.After("tools.group", 0, c.onToolsGroup)
	hooks.After("agent.more", -1, c.onAgentMore)
	hooks.Before("kernel.message", 0, c.onKernelMessage)
	hooks.After("statusline", -3, c.onStatusline)
	hooks.After("statusline.items", -3, c.onStatuslineItems)
}

// RegisterCommands registriert /compact und /context in cmds.
func (c *CompactExtension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(c.compactCommand())
	cmds.Register(c.contextCommand())
}

// Register registriert Hooks und Commands der CompactExtension.
func (c *CompactExtension) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	c.RegisterHooks(hooks)
	c.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte compact-Plugin für die PluginRegistry.
func (c *CompactExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "compact",
		Meta: core.PluginMeta{
			Description: "Kontext-Kompaktierung (/compact, /context), Token-Schätzung und Auto-Compaction",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After("agent.count", 0, c.onAgentCount)
			reg.After("agent.keep", 0, c.onAgentKeep)
			for _, name := range []string{
				"chat.start",
				"chat.new",
				"agent.restart",
				"compaction.finish",
			} {
				reg.After(name, 0, c.onResetUsage)
			}
			reg.Before("agent.turn", -1, c.onAgentTurnResetTools)
			reg.After("tools.group", 0, c.onToolsGroup)
			reg.After("agent.more", -1, c.onAgentMore)
			reg.Before("kernel.message", 0, c.onKernelMessage)
			reg.After("statusline", -3, c.onStatusline)
			reg.After("statusline.items", -3, c.onStatuslineItems)
			reg.RegisterCommand(c.compactCommand())
			reg.RegisterCommand(c.contextCommand())
		},
	}
}
