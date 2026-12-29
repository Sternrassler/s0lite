package core

import (
	"io"
	"os"
	"testing"
)

func TestDupFD(t *testing.T) {
	r1, w1, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe 1: %v", err)
	}
	defer func() { _ = r1.Close() }()
	defer func() { _ = w1.Close() }()

	r2, w2, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe 2: %v", err)
	}
	defer func() { _ = r2.Close() }()
	defer func() { _ = w2.Close() }()

	if err := coreDupFD(int(w2.Fd()), int(w1.Fd())); err != nil {
		t.Fatalf("DupFD(%d, %d) failed: %v", w2.Fd(), w1.Fd(), err)
	}

	const payload = "dupfd-ok"
	if _, err := io.WriteString(w1, payload); err != nil {
		t.Fatalf("write to redirected fd: %v", err)
	}
	if err := w1.Close(); err != nil {
		t.Fatalf("close w1: %v", err)
	}
	if err := w2.Close(); err != nil {
		t.Fatalf("close w2: %v", err)
	}

	got2, err := io.ReadAll(r2)
	if err != nil {
		t.Fatalf("read r2: %v", err)
	}
	if string(got2) != payload {
		t.Fatalf("r2 = %q, want %q", string(got2), payload)
	}

	got1, err := io.ReadAll(r1)
	if err != nil {
		t.Fatalf("read r1: %v", err)
	}
	if len(got1) != 0 {
		t.Fatalf("r1 = %q, want empty EOF after dup", string(got1))
	}
}

func TestDupFDInvalidFD(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }()

	if err := coreDupFD(-1, int(w.Fd())); err == nil {
		t.Fatalf("expected error for invalid oldfd -1, got nil")
	}
}
