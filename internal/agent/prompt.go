package agent

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Sternrassler/s0lite/assets"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

// Section beschreibt eine dynamische System-Prompt-Section für den agent.sections-Hook.
type Section struct {
	Name  string
	Text  string
	Order int
}

// FormatSection rendert eine Section als "<name>\n<text>\n</name>".
func FormatSection(name, text string) string {
	trimmed := strings.TrimRight(text, "\r\n")
	return "<" + name + ">\n" + trimmed + "\n</" + name + ">"
}

// SectionChecksum berechnet die ersten 16 Hex-Zeichen des SHA-256-Hashs von text.
func SectionChecksum(text string) string {
	trimmed := strings.TrimRight(text, "\r\n")
	sum := sha256.Sum256([]byte(trimmed))
	return hex.EncodeToString(sum[:])[:16]
}

// Sections sammelt über den Hook agent.sections alle dynamischen System-Prompt-Sections
// und gibt sie deterministisch nach Order sortiert zurück.
func (a *Agent) Sections(ctx context.Context) []Section {
	if ctx == nil {
		ctx = context.Background()
	}
	var collected []Section
	if hooks := a.hooks(); hooks != nil {
		res, err := hooks.InvokeContext(ctx, core.HookAgentSections, func(_ context.Context, _ *core.Call) (any, error) {
			return &collected, nil
		}, &collected)
		if err == nil {
			if extra, ok := res.([]Section); ok && len(extra) > 0 && len(collected) == 0 {
				collected = append(collected, extra...)
			}
		}
	}

	cleaned := make([]Section, 0, len(collected))
	seen := make(map[string]int, len(collected))
	for _, s := range collected {
		name := strings.TrimSpace(s.Name)
		text := strings.TrimRight(s.Text, "\r\n")
		if name == "" || strings.TrimSpace(text) == "" {
			continue
		}
		norm := Section{
			Name:  name,
			Text:  text,
			Order: s.Order,
		}
		if idx, exists := seen[name]; exists {
			cleaned[idx] = norm
		} else {
			seen[name] = len(cleaned)
			cleaned = append(cleaned, norm)
		}
	}

	slices.SortStableFunc(cleaned, func(x, y Section) int {
		return cmp.Compare(x.Order, y.Order)
	})
	return cleaned
}

func (a *Agent) systemPromptBase() (string, error) {
	if cfg := a.config(); cfg != nil {
		if content, err := cfg.Prompt("system"); err == nil {
			return content, nil
		}
	}
	if content, err := core.Prompt("system"); err == nil {
		return content, nil
	}
	raw, err := assets.FS.ReadFile("prompts/system.md")
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// BuildSystemPrompt kombiniert core.Prompt("system") mit allen Sections aus Sections(ctx).
func (a *Agent) BuildSystemPrompt(ctx context.Context) (string, map[string]string, error) {
	base, err := a.systemPromptBase()
	if err != nil {
		return "", nil, err
	}
	var b strings.Builder
	b.WriteString(strings.TrimRight(base, "\r\n"))

	sections := a.Sections(ctx)
	checksums := make(map[string]string, len(sections))
	for _, sec := range sections {
		b.WriteString("\n\n")
		b.WriteString(FormatSection(sec.Name, sec.Text))
		checksums[sec.Name] = SectionChecksum(sec.Text)
	}
	return b.String(), checksums, nil
}

// Opening legt bei der ersten Nachricht den initialen System-Prompt unverändert
// im Chat-Store ab und speichert die 16-Hex-SHA-256-Checksums in meta["sections"].
func (a *Agent) Opening(ctx context.Context) error {
	if a == nil || a.Store == nil {
		return errors.New("Agent-Store darf nicht nil sein")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	sysText, checksums, err := a.BuildSystemPrompt(ctx)
	if err != nil {
		return err
	}
	if err := a.Store.Update("sections", checksums); err != nil {
		return err
	}
	return a.Keep(ctx, llm.Message{
		Role:    llm.RoleSystem,
		Content: sysText,
	})
}

// Renew prüft vor weiteren Nachrichten deterministisch auf geänderte, neue oder
// entfernte Sections, hängt Aktualisierungen per Attach an und aktualisiert
// meta["sections"] ohne Mutation der ursprünglichen System-Nachricht.
func (a *Agent) Renew(ctx context.Context) error {
	if a == nil || a.Store == nil {
		return errors.New("Agent-Store darf nicht nil sein")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	prev := a.Store.Sections()
	sections := a.Sections(ctx)

	currNames := make(map[string]struct{}, len(sections))
	nextChecksums := make(map[string]string, len(sections))
	changed := len(prev) != len(sections)

	for _, sec := range sections {
		currNames[sec.Name] = struct{}{}
		sum := SectionChecksum(sec.Text)
		nextChecksums[sec.Name] = sum
		if oldSum, existed := prev[sec.Name]; !existed || oldSum != sum {
			changed = true
			msg := fmt.Sprintf(
				"The %s section of your system prompt changed. This replaces the earlier one:\n\n%s",
				sec.Name,
				FormatSection(sec.Name, sec.Text),
			)
			if err := a.Attach(ctx, llm.ContentPart{Type: llm.ContentTypeText, Text: msg}); err != nil {
				return err
			}
		}
	}

	var removed []string
	for name := range prev {
		if _, exists := currNames[name]; !exists {
			removed = append(removed, name)
		}
	}
	if len(removed) > 0 {
		changed = true
		slices.Sort(removed)
		for _, name := range removed {
			msg := fmt.Sprintf("The %s section of your system prompt no longer applies.", name)
			if err := a.Attach(ctx, llm.ContentPart{Type: llm.ContentTypeText, Text: msg}); err != nil {
				return err
			}
		}
	}

	if changed {
		return a.Store.Update("sections", nextChecksums)
	}
	return nil
}
