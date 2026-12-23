package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStoreReadOnlySourcesAndCentralWrites(t *testing.T) {
	root := t.TempDir()
	oldBrain := t.TempDir()
	wiki := t.TempDir()

	if err := os.WriteFile(filepath.Join(oldBrain, "note.md"), []byte("Altes Brain Architekturwissen"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wiki, "ships.md"), []byte("Eve Online Wiki Eintrag"), 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := NewStore(root, []string{oldBrain, wiki})
	if err != nil {
		t.Fatal(err)
	}

	// Recall findet Read-Only-Quellen
	res := store.Recall("Architekturwissen", "global", "", "", 10)
	items := res["items"].([]MemoryItem)
	if len(items) != 1 || !items[0].ReadOnly || !strings.HasPrefix(items[0].ID, "ro-") {
		t.Fatalf("expected 1 read-only item from oldBrain, got %+v", items)
	}
	roID := items[0].ID

	// Schreiben/Löschen auf Read-Only-ID wird abgelehnt
	if _, err := store.Update(roID, "global", "", "changed"); err == nil {
		t.Fatal("expected error updating read-only source")
	}
	if _, err := store.Forget(roID, "global", ""); err == nil {
		t.Fatal("expected error deleting read-only source")
	}

	// Remember schreibt nur ins zentrale Brain
	rem, err := store.Remember("Neue zentrale Entscheidung", "global", "", "semantic", "test", []string{"decision"})
	if err != nil {
		t.Fatal(err)
	}
	item := rem["item"].(MemoryItem)
	if item.ID == "" || strings.HasPrefix(item.ID, "ro-") {
		t.Fatalf("unexpected writable id: %q", item.ID)
	}

	// Consolidate ist strikt dry_run=true
	cons := store.Consolidate("global", "")
	if cons["dry_run"] != true || cons["read_only_sources"] != 2 || cons["read_only_items"] != 2 {
		t.Fatalf("unexpected consolidate output: %+v", cons)
	}

	// Forget entfernt aus dem zentralen Brain
	fres, err := store.Forget(item.ID, "global", "")
	if err != nil || fres["deleted"] != true {
		t.Fatalf("expected forget success, got %v err=%v", fres, err)
	}
}

func TestStoreFrontmatterKindFilterAndORScoring(t *testing.T) {
	root := t.TempDir()
	store, err := NewStore(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Remember("Nach jedem Push CI/CD und Release automatisch überwachen", "global", "", "procedural", "user", []string{"ci", "release"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Remember("Bevorzugt einfache Go-Single-Binaries", "global", "", "semantic", "user", []string{"golang"}); err != nil {
		t.Fatal(err)
	}

	// List filtert nach kind=procedural und liefert Body ohne Frontmatter
	procList := store.List("global", "", "procedural", 10, 0)
	items := procList["items"].([]MemoryItem)
	if len(items) != 1 || items[0].Kind != "procedural" {
		t.Fatalf("expected 1 procedural item, got %+v", items)
	}
	if strings.HasPrefix(items[0].Content, "---\n") {
		t.Fatalf("frontmatter should be stripped from content: %q", items[0].Content)
	}
	if len(items[0].Tags) != 2 || items[0].Tags[0] != "ci" {
		t.Fatalf("unexpected tags: %+v", items[0].Tags)
	}

	// OR-Scoring: nur Teilbegriffe vorhanden -> trotzdem Treffer, höhere Überlappung zuerst
	rec := store.Recall("überwachung release unbekannteswort", "global", "", "", 10)
	hits := rec["items"].([]MemoryItem)
	if len(hits) != 1 || !strings.Contains(hits[0].Content, "CI/CD") {
		t.Fatalf("expected OR-scored hit for procedural rule, got %+v", hits)
	}
}

func TestStoreSingleMarkdownFileSource(t *testing.T) {
	root := t.TempDir()
	docsDir := t.TempDir()
	target := filepath.Join(docsDir, "wissenssammlung.md")
	sibling := filepath.Join(docsDir, "sibling.md")
	nonMD := filepath.Join(docsDir, "notes.txt")

	if err := os.WriteFile(target, []byte("# Architektur\nPACELC und Outbox Muster"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sibling, []byte("Sollte nicht indexiert werden PACELC"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nonMD, []byte("Kein Markdown PACELC"), 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := NewStore(root, []string{target, nonMD})
	if err != nil {
		t.Fatal(err)
	}

	rec := store.Recall("PACELC", "global", "", "", 10)
	items := rec["items"].([]MemoryItem)
	if len(items) != 1 {
		t.Fatalf("expected exactly 1 item from single-file source, got %d: %+v", len(items), items)
	}
	if !items[0].ReadOnly || !strings.HasPrefix(items[0].ID, "ro-") || items[0].Source != "wissenssammlung.md" {
		t.Fatalf("unexpected single-file item metadata: %+v", items[0])
	}

	if _, err := store.Get(items[0].ID, "global", ""); err != nil {
		t.Fatalf("expected Get to find single-file source item: %v", err)
	}
	if _, err := store.Update(items[0].ID, "global", "", "mutated"); err == nil {
		t.Fatal("expected read-only update error for single-file source")
	}
	if _, err := store.Forget(items[0].ID, "global", ""); err == nil {
		t.Fatal("expected read-only forget error for single-file source")
	}
}
