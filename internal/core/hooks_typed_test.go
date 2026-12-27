package core

import (
	"io"
	"strings"
	"testing"
)

type typedHookPayload struct {
	ID int
}

func TestCallArgSuccessAndNilRules(t *testing.T) {
	if _, err := CallArg[string](nil, 0); err == nil {
		t.Fatal("CallArg(nil, 0) musste einen Fehler liefern")
	}

	ptrVal := &typedHookPayload{ID: 42}
	var typedNilPtr *typedHookPayload
	reader := strings.NewReader("hello")

	call := &Call{
		Args: []any{
			"text",
			7,
			ptrVal,
			nil,
			typedNilPtr,
			reader,
			[]string{"a"},
		},
	}

	if got, err := CallArg[string](call, 0); err != nil || got != "text" {
		t.Fatalf("CallArg[string](0) = (%q, %v), erwartet (\"text\", nil)", got, err)
	}
	if got, err := CallArg[int](call, 1); err != nil || got != 7 {
		t.Fatalf("CallArg[int](1) = (%d, %v), erwartet (7, nil)", got, err)
	}
	if got, err := CallArg[*typedHookPayload](call, 2); err != nil || got != ptrVal {
		t.Fatalf("CallArg[*typedHookPayload](2) = (%v, %v), erwartet (%v, nil)", got, err, ptrVal)
	}

	// Explizites nil für Pointer- und Interface-Zieltypen -> Zero-Value ohne Fehler.
	if got, err := CallArg[*typedHookPayload](call, 3); err != nil || got != nil {
		t.Fatalf("CallArg[*typedHookPayload](nil) = (%v, %v), erwartet (nil, nil)", got, err)
	}
	if got, err := CallArg[io.Reader](call, 3); err != nil || got != nil {
		t.Fatalf("CallArg[io.Reader](nil) = (%v, %v), erwartet (nil, nil)", got, err)
	}
	if got, err := CallArg[any](call, 3); err != nil || got != nil {
		t.Fatalf("CallArg[any](nil) = (%v, %v), erwartet (nil, nil)", got, err)
	}
	if got, err := CallArg[*typedHookPayload](call, 4); err != nil || got != nil {
		t.Fatalf("CallArg[*typedHookPayload](typed nil) = (%v, %v), erwartet (nil, nil)", got, err)
	}

	// Konkrete Interface-Implementierung.
	if got, err := CallArg[io.Reader](call, 5); err != nil || got != reader {
		t.Fatalf("CallArg[io.Reader](5) = (%v, %v), erwartet (%v, nil)", got, err, reader)
	}

	// Explizites nil für Werttypen -> expliziter Typfehler.
	if _, err := CallArg[string](call, 3); err == nil {
		t.Fatal("nil für Werttyp string musste Typfehler liefern")
	}
	if _, err := CallArg[int](call, 3); err == nil {
		t.Fatal("nil für Werttyp int musste Typfehler liefern")
	}
	if _, err := CallArg[typedHookPayload](call, 3); err == nil {
		t.Fatal("nil für Werttyp struct musste Typfehler liefern")
	}
	if _, err := CallArg[[]string](call, 3); err == nil {
		t.Fatal("nil für Slice musste Typfehler liefern")
	}

	// Fehlende Argumente / falscher Typ.
	if _, err := CallArg[string](call, -1); err == nil {
		t.Fatal("negativer Index musste Fehler liefern")
	}
	if _, err := CallArg[string](call, len(call.Args)); err == nil {
		t.Fatal("Index außerhalb len(Args) musste Fehler liefern")
	}
	if _, err := CallArg[int](call, 0); err == nil {
		t.Fatal("Typfehler string -> int musste Fehler liefern")
	}
	if _, err := CallArg[io.Reader](call, 1); err == nil {
		t.Fatal("Typfehler int -> io.Reader musste Fehler liefern")
	}
}
