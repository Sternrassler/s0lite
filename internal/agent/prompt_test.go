package agent

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

func setupAgentTestEnv(t *testing.T) (*core.Config, *core.HookRegistry, *core.CommandRegistry, *chat.Store) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	cfg, err := core.NewConfigWithHooks(base, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	store := chat.NewStore(cfg, hooks, cmds, nil)
	return cfg, hooks, cmds, store
}

func TestSectionsOrderingFormattingAndChecksums(t *testing.T) {
	cfg, hooks, cmds, store := setupAgentTestEnv(t)
	ag := NewAgent(store, nil, nil, hooks, cmds, cfg)

	hooks.After("agent.sections", 10, func(c *core.Call) error {
		dst := c.Args[0].(*[]Section)
		*dst = append(*dst,
			Section{Name: "beta", Text: "Beta-Inhalt", Order: 5},
			Section{Name: "empty", Text: "   ", Order: 1},
			Section{Name: "cwd", Text: "Working directory: /tmp", Order: -1},
		)
		return nil
	})

	secs := ag.Sections(context.Background())
	if len(secs) != 2 {
		t.Fatalf("Sections Anzahl = %d, erwartet 2 (leere Section überspringen): %#v", len(secs), secs)
	}
	if secs[0].Name != "cwd" || secs[1].Name != "beta" {
		t.Fatalf("Sections Reihenfolge unerwartet: %#v", secs)
	}

	// Opening legt System-Prompt unverändert + 16-Hex-SHA-256 Checksums ab.
	if err := ag.Opening(context.Background()); err != nil {
		t.Fatalf("Opening Fehler: %v", err)
	}
	msgs := store.Messages()
	if len(msgs) != 1 || msgs[0].Role != "system" {
		t.Fatalf("Nach Opening erwartete genau 1 System-Nachricht, bekam %#v", msgs)
	}
	sysText := msgs[0].Text()
	wantCwdBlock := "\n\n<cwd>\nWorking directory: /tmp\n</cwd>"
	wantBetaBlock := "\n\n<beta>\nBeta-Inhalt\n</beta>"
	if !strings.Contains(sysText, wantCwdBlock) || !strings.Contains(sysText, wantBetaBlock) {
		t.Fatalf("System-Prompt Format unerwartet:\n%s", sysText)
	}
	if strings.Index(sysText, "<cwd>") > strings.Index(sysText, "<beta>") {
		t.Fatalf("cwd (Order -1) muss vor beta (Order 5) stehen:\n%s", sysText)
	}

	checksums := store.Sections()
	if len(checksums) != 2 {
		t.Fatalf("meta.sections Länge = %d, erwartet 2", len(checksums))
	}
	for name, sum := range checksums {
		if len(sum) != 16 {
			t.Fatalf("Checksum für %q hat Länge %d, erwartet 16: %q", name, len(sum), sum)
		}
		for _, r := range sum {
			if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
				t.Fatalf("Checksum %q für %q enthält ungültiges Hex-Zeichen %q", sum, name, r)
			}
		}
	}
	// Determinismus prüfen.
	if checksums["cwd"] != SectionChecksum("Working directory: /tmp") {
		t.Fatalf("Checksum nicht deterministisch: %q != %q", checksums["cwd"], SectionChecksum("Working directory: /tmp"))
	}
}

func TestRenewDetectsChangedNewAndRemovedSectionsWithoutMutatingSystem(t *testing.T) {
	cfg, hooks, cmds, store := setupAgentTestEnv(t)
	ag := NewAgent(store, nil, nil, hooks, cmds, cfg)

	cwdText := "Working directory: /a"
	includeBeta := true
	includeGamma := false

	hooks.After("agent.sections", 0, func(c *core.Call) error {
		dst := c.Args[0].(*[]Section)
		*dst = append(*dst, Section{Name: "cwd", Text: cwdText, Order: -1})
		if includeBeta {
			*dst = append(*dst, Section{Name: "beta", Text: "Beta v1", Order: 1})
		}
		if includeGamma {
			*dst = append(*dst, Section{Name: "gamma", Text: "Gamma neu", Order: 2})
		}
		return nil
	})

	if err := ag.Opening(context.Background()); err != nil {
		t.Fatal(err)
	}
	origSys := store.Messages()[0].Text()

	var attachedParts []string
	hooks.After("agent.attach", 0, func(c *core.Call) error {
		if p, ok := c.Result.(llm.ContentPart); ok {
			attachedParts = append(attachedParts, p.Text)
		}
		return nil
	})

	// Ohne Änderungen darf Renew nichts anhängen.
	if err := ag.Renew(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(attachedParts) != 0 {
		t.Fatalf("Unveränderte Sections dürfen kein Attach auslösen: %#v", attachedParts)
	}

	// cwd ändern, beta entfernen, gamma hinzufügen.
	cwdText = "Working directory: /b"
	includeBeta = false
	includeGamma = true

	if err := ag.Renew(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Ursprüngliche System-Nachricht bleibt unverändert!
	if gotSys := store.Messages()[0].Text(); gotSys != origSys {
		t.Fatalf("System-Nachricht wurde durch Renew mutiert!\nAlt: %q\nNeu: %q", origSys, gotSys)
	}

	joined := strings.Join(attachedParts, "\n---\n")
	wantCwd := "The cwd section of your system prompt changed. This replaces the earlier one:\n\n<cwd>\nWorking directory: /b\n</cwd>"
	wantGamma := "The gamma section of your system prompt changed. This replaces the earlier one:\n\n<gamma>\nGamma neu\n</gamma>"
	wantBeta := "The beta section of your system prompt no longer applies."
	for _, want := range []string{wantCwd, wantGamma, wantBeta} {
		if !strings.Contains(joined, want) {
			t.Fatalf("Renew Attach-Text fehlt %q:\n%s", want, joined)
		}
	}

	updated := store.Sections()
	if _, exists := updated["beta"]; exists {
		t.Fatalf("Entfernte Section beta darf nicht mehr in meta.sections stehen: %#v", updated)
	}
	if updated["cwd"] != SectionChecksum("Working directory: /b") {
		t.Fatalf("meta.sections[cwd] nicht aktualisiert: %#v", updated)
	}
	if updated["gamma"] != SectionChecksum("Gamma neu") {
		t.Fatalf("meta.sections[gamma] fehlt: %#v", updated)
	}
}
