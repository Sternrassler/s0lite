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
	res := store.Recall("Architekturwissen", "global", "", 10)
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
	rem, err := store.Remember("Neue zentrale Entscheidung", "global", "", "semantic", "test")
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
