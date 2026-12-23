package stats

import (
	"path/filepath"
	"testing"
	"time"
)

func TestStoreRecordRollupAndQuery(t *testing.T) {
	p := filepath.Join(t.TempDir(), "counters.json")
	s := NewStore(p)

	// Record in December 2025
	s.now = func() time.Time { return time.Date(2025, 12, 15, 10, 0, 0, 0, time.UTC) }
	if err := s.Record("tool", "terminal", true, 120*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := s.Record("plugin", "s0lite/voice", false, 500*time.Millisecond); err != nil {
		t.Fatal(err)
	}

	// Move to January 2026 -> triggers yearly rollup for 2025
	s.now = func() time.Time { return time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC) }
	if err := s.Record("tool", "terminal", true, 80*time.Millisecond); err != nil {
		t.Fatal(err)
	}

	// Default query = current month (2026-01)
	label, rows, err := s.Query("", "")
	if err != nil {
		t.Fatal(err)
	}
	if label != "2026-01" {
		t.Fatalf("expected label 2026-01, got %s", label)
	}
	if len(rows) != 1 || rows[0].Name != "terminal" || rows[0].Count != 1 {
		t.Fatalf("unexpected 2026-01 rows: %+v", rows)
	}

	// Query rolled-up year 2025
	label, rows, err = s.Query("2025", "")
	if err != nil {
		t.Fatal(err)
	}
	if label != "2025" || len(rows) != 2 {
		t.Fatalf("unexpected 2025 rows: label=%s rows=%+v", label, rows)
	}

	// Query with kind filter
	_, rows, err = s.Query("2025", "plugin")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Name != "s0lite/voice" || rows[0].Errors != 1 {
		t.Fatalf("unexpected plugin filter rows: %+v", rows)
	}

	// Query range 2025..2026
	_, rows, err = s.Query("2025..2026", "tool")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Count != 2 {
		t.Fatalf("unexpected range rows: %+v", rows)
	}

	// Reset
	if err := s.Reset(); err != nil {
		t.Fatal(err)
	}
	_, rows, err = s.Query("", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("expected empty rows after reset, got %+v", rows)
	}
}
