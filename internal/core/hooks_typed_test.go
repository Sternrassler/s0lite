package core

import (
	"context"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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

func TestTypedHooksHappyPathOrderingAndContext(t *testing.T) {
	reg := NewHookRegistry()
	var mu sync.Mutex
	var trace []string
	record := func(entry string) {
		mu.Lock()
		defer mu.Unlock()
		trace = append(trace, entry)
	}

	type ctxKey string
	ctx := context.WithValue(context.Background(), ctxKey("trace"), "ok")

	WrapTyped(reg, "op1", 1, func(c *Call, s string, next func() error) error {
		if c.Context.Value(ctxKey("trace")) != "ok" {
			t.Errorf("WrapTyped: unerwarteter Context %v", c.Context)
		}
		record("wrap1:in:" + s)
		err := next()
		record("wrap1:out:" + s)
		return err
	})
	BeforeTyped(reg, "op1", 20, func(_ *Call, s string) error {
		record("before:20:" + s)
		return nil
	})
	BeforeTyped(reg, "op1", 10, func(_ *Call, s string) error {
		record("before:10:" + s)
		return nil
	})
	AfterTyped(reg, "op1", 20, func(_ *Call, s string) error {
		record("after:20:" + s)
		return nil
	})
	AfterTyped(reg, "op1", 10, func(_ *Call, s string) error {
		record("after:10:" + s)
		return nil
	})

	res, err := reg.InvokeContext(ctx, "op1", func(cctx context.Context, _ *Call) (any, error) {
		if cctx.Value(ctxKey("trace")) != "ok" {
			t.Errorf("orig: unerwarteter Context %v", cctx)
		}
		record("orig")
		return "done", nil
	}, "v1")
	if err != nil || res != "done" {
		t.Fatalf("InvokeContext(op1) = (%v, %v), erwartet (\"done\", nil)", res, err)
	}
	want1 := []string{"wrap1:in:v1", "before:10:v1", "before:20:v1", "orig", "after:10:v1", "after:20:v1", "wrap1:out:v1"}
	if !slices.Equal(trace, want1) {
		t.Fatalf("1-Arg-Reihenfolge = %v, erwartet %v", trace, want1)
	}

	// 2-Arg-Varianten mit Invoke.
	trace = nil
	WrapTyped2(reg, "op2", 1, func(_ *Call, s string, n int, next func() error) error {
		record("wrap2:in")
		if s != "two" || n != 2 {
			t.Errorf("WrapTyped2 Args = (%q, %d)", s, n)
		}
		err := next()
		record("wrap2:out")
		return err
	})
	BeforeTyped2(reg, "op2", 5, func(_ *Call, s string, n int) error {
		record("before2")
		if s != "two" || n != 2 {
			t.Errorf("BeforeTyped2 Args = (%q, %d)", s, n)
		}
		return nil
	})
	AfterTyped2(reg, "op2", 5, func(_ *Call, s string, n int) error {
		record("after2")
		if s != "two" || n != 2 {
			t.Errorf("AfterTyped2 Args = (%q, %d)", s, n)
		}
		return nil
	})

	res, err = reg.Invoke("op2", func(_ *Call) (any, error) {
		record("orig2")
		return 22, nil
	}, "two", 2)
	if err != nil || res != 22 {
		t.Fatalf("Invoke(op2) = (%v, %v), erwartet (22, nil)", res, err)
	}
	want2 := []string{"wrap2:in", "before2", "orig2", "after2", "wrap2:out"}
	if !slices.Equal(trace, want2) {
		t.Fatalf("2-Arg-Reihenfolge = %v, erwartet %v", trace, want2)
	}
}

func TestTypedHooksErrorPropagationAndNilNoOps(t *testing.T) {
	// nil-Registries, nil-Registrare und nil-Callbacks müssen No-Ops ohne Panic sein.
	BeforeTyped[string](nil, "x", 0, func(*Call, string) error { return nil })
	AfterTyped[string](nil, "x", 0, func(*Call, string) error { return nil })
	WrapTyped[string](nil, "x", 0, func(*Call, string, func() error) error { return nil })
	BeforeTyped2[string, int](nil, "x", 0, func(*Call, string, int) error { return nil })
	AfterTyped2[string, int](nil, "x", 0, func(*Call, string, int) error { return nil })
	WrapTyped2[string, int](nil, "x", 0, func(*Call, string, int, func() error) error { return nil })

	RegistrarBeforeTyped[string](nil, "x", 0, func(*Call, string) error { return nil })
	RegistrarAfterTyped[string](nil, "x", 0, func(*Call, string) error { return nil })
	RegistrarWrapTyped[string](nil, "x", 0, func(*Call, string, func() error) error { return nil })
	RegistrarBeforeTyped2[string, int](nil, "x", 0, func(*Call, string, int) error { return nil })
	RegistrarAfterTyped2[string, int](nil, "x", 0, func(*Call, string, int) error { return nil })
	RegistrarWrapTyped2[string, int](nil, "x", 0, func(*Call, string, int, func() error) error { return nil })

	reg := NewHookRegistry()
	BeforeTyped[string](reg, "noop", 0, nil)
	AfterTyped[string](reg, "noop", 0, nil)
	WrapTyped[string](reg, "noop", 0, nil)
	BeforeTyped2[string, int](reg, "noop", 0, nil)
	AfterTyped2[string, int](reg, "noop", 0, nil)
	WrapTyped2[string, int](reg, "noop", 0, nil)
	if _, err := reg.Invoke("noop", nil); err != nil {
		t.Fatalf("nil-Callback No-Op lieferte unerwarteten Fehler: %v", err)
	}

	// Typfehler und fehlende Argumente müssen explizit über call.Err propagiert werden.
	cases := []struct {
		name  string
		setup func(r *HookRegistry, called *atomic.Bool)
		args  []any
	}{
		{
			name: "BeforeTyped-missing-arg",
			setup: func(r *HookRegistry, called *atomic.Bool) {
				BeforeTyped(r, "h", 0, func(_ *Call, _ string) error {
					called.Store(true)
					return nil
				})
			},
			args: nil,
		},
		{
			name: "BeforeTyped-wrong-type",
			setup: func(r *HookRegistry, called *atomic.Bool) {
				BeforeTyped(r, "h", 0, func(_ *Call, _ string) error {
					called.Store(true)
					return nil
				})
			},
			args: []any{123},
		},
		{
			name: "BeforeTyped-nil-for-value-type",
			setup: func(r *HookRegistry, called *atomic.Bool) {
				BeforeTyped(r, "h", 0, func(_ *Call, _ typedHookPayload) error {
					called.Store(true)
					return nil
				})
			},
			args: []any{nil},
		},
		{
			name: "AfterTyped2-missing-second-arg",
			setup: func(r *HookRegistry, called *atomic.Bool) {
				AfterTyped2(r, "h", 0, func(_ *Call, _ string, _ int) error {
					called.Store(true)
					return nil
				})
			},
			args: []any{"ok"},
		},
		{
			name: "AfterTyped2-wrong-second-type",
			setup: func(r *HookRegistry, called *atomic.Bool) {
				AfterTyped2(r, "h", 0, func(_ *Call, _ string, _ int) error {
					called.Store(true)
					return nil
				})
			},
			args: []any{"ok", "not-int"},
		},
		{
			name: "WrapTyped-wrong-type",
			setup: func(r *HookRegistry, called *atomic.Bool) {
				WrapTyped(r, "h", 0, func(_ *Call, _ string, next func() error) error {
					called.Store(true)
					return next()
				})
			},
			args: []any{99},
		},
		{
			name: "WrapTyped2-missing-arg",
			setup: func(r *HookRegistry, called *atomic.Bool) {
				WrapTyped2(r, "h", 0, func(_ *Call, _ string, _ int, next func() error) error {
					called.Store(true)
					return next()
				})
			},
			args: []any{"only-one"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := NewHookRegistry()
			var called atomic.Bool
			tc.setup(r, &called)
			_, err := r.InvokeContext(context.Background(), "h", nil, tc.args...)
			if err == nil {
				t.Fatalf("%s: erwartete Typ-/Argumentfehler, bekam nil", tc.name)
			}
			if called.Load() {
				t.Fatalf("%s: Callback durfte bei Typfehler nicht aufgerufen werden", tc.name)
			}
		})
	}

	// nil für Pointer- und Interface-Typen in Typed-Hooks funktioniert sauber.
	rNil := NewHookRegistry()
	var sawPtrNil, sawIfaceNil bool
	BeforeTyped2(rNil, "nilok", 0, func(_ *Call, p *typedHookPayload, rd io.Reader) error {
		sawPtrNil = p == nil
		sawIfaceNil = rd == nil
		return nil
	})
	if _, err := rNil.Invoke("nilok", nil, nil, nil); err != nil {
		t.Fatalf("nil für Pointer/Interface unerwarteter Fehler: %v", err)
	}
	if !sawPtrNil || !sawIfaceNil {
		t.Fatalf("Pointer/Interface Zero-Values unerwartet: ptr=%v iface=%v", sawPtrNil, sawIfaceNil)
	}
}

func TestRegistrarTypedHooksPluginDisableAndReenable(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	reg := NewPluginRegistry()
	hooks := NewHookRegistry()
	reg.bindHookRegistry(hooks)

	var before1, after1, wrap1 atomic.Int32
	var before2, after2, wrap2 atomic.Int32

	reg.RegisterBundled(Plugin{
		Name: "acme/typed-toggle",
		InitWith: func(r *PluginRegistrar) {
			// nil-Callback-Schutz auch auf Registrar.
			RegistrarBeforeTyped[string](r, "ev1", 0, nil)
			RegistrarAfterTyped[string](r, "ev1", 0, nil)
			RegistrarWrapTyped[string](r, "ev1", 0, nil)
			RegistrarBeforeTyped2[string, int](r, "ev2", 0, nil)
			RegistrarAfterTyped2[string, int](r, "ev2", 0, nil)
			RegistrarWrapTyped2[string, int](r, "ev2", 0, nil)

			RegistrarWrapTyped(r, "ev1", 1, func(_ *Call, s string, next func() error) error {
				if s == "p1" {
					wrap1.Add(1)
				}
				return next()
			})
			RegistrarBeforeTyped(r, "ev1", 2, func(_ *Call, s string) error {
				if s == "p1" {
					before1.Add(1)
				}
				return nil
			})
			RegistrarAfterTyped(r, "ev1", 3, func(_ *Call, s string) error {
				if s == "p1" {
					after1.Add(1)
				}
				return nil
			})

			RegistrarWrapTyped2(r, "ev2", 1, func(_ *Call, s string, n int, next func() error) error {
				if s == "p2" && n == 2 {
					wrap2.Add(1)
				}
				return next()
			})
			RegistrarBeforeTyped2(r, "ev2", 2, func(_ *Call, s string, n int) error {
				if s == "p2" && n == 2 {
					before2.Add(1)
				}
				return nil
			})
			RegistrarAfterTyped2(r, "ev2", 3, func(_ *Call, s string, n int) error {
				if s == "p2" && n == 2 {
					after2.Add(1)
				}
				return nil
			})
		},
	})

	cfg, err := NewConfig(base, "")
	if err != nil {
		t.Fatal(err)
	}
	reg.Load(base, cfg)

	invokeBoth := func() {
		t.Helper()
		if _, err := hooks.Invoke("ev1", nil, "p1"); err != nil {
			t.Fatalf("ev1 Fehler: %v", err)
		}
		if _, err := hooks.Invoke("ev2", nil, "p2", 2); err != nil {
			t.Fatalf("ev2 Fehler: %v", err)
		}
	}

	// Aktiv: alle 6 Hooks laufen.
	invokeBoth()
	if before1.Load() != 1 || after1.Load() != 1 || wrap1.Load() != 1 ||
		before2.Load() != 1 || after2.Load() != 1 || wrap2.Load() != 1 {
		t.Fatalf("Zähler nach aktivem Lauf unerwartet: 1=(%d,%d,%d) 2=(%d,%d,%d)",
			before1.Load(), after1.Load(), wrap1.Load(),
			before2.Load(), after2.Load(), wrap2.Load())
	}

	// Deaktivieren -> keine der typisierten Plugin-Hooks läuft.
	if err := cfg.Save(map[string]any{"plugins": map[string]any{"acme/typed-toggle": false}}, false); err != nil {
		t.Fatal(err)
	}
	reg.Load(base, cfg)
	invokeBoth()
	if before1.Load() != 1 || after1.Load() != 1 || wrap1.Load() != 1 ||
		before2.Load() != 1 || after2.Load() != 1 || wrap2.Load() != 1 {
		t.Fatalf("deaktivierte Typed-Hooks durften nicht laufen: 1=(%d,%d,%d) 2=(%d,%d,%d)",
			before1.Load(), after1.Load(), wrap1.Load(),
			before2.Load(), after2.Load(), wrap2.Load())
	}

	// Reaktivieren -> alle 6 Hooks laufen wieder.
	if err := cfg.Save(map[string]any{"plugins": map[string]any{"acme/typed-toggle": true}}, false); err != nil {
		t.Fatal(err)
	}
	reg.Load(base, cfg)
	invokeBoth()
	if before1.Load() != 2 || after1.Load() != 2 || wrap1.Load() != 2 ||
		before2.Load() != 2 || after2.Load() != 2 || wrap2.Load() != 2 {
		t.Fatalf("reaktivierte Typed-Hooks hätten wieder laufen müssen: 1=(%d,%d,%d) 2=(%d,%d,%d)",
			before1.Load(), after1.Load(), wrap1.Load(),
			before2.Load(), after2.Load(), wrap2.Load())
	}
}
