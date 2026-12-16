package core

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestHookOrderingWrapNestingAndContext(t *testing.T) {
	reg := NewHookRegistry()
	var trace []string

	// Gleiche order -> stabile Ladereihenfolge
	reg.Before("op", 10, func(c *Call) error {
		trace = append(trace, "before:10:1")
		c.Extras["seen"] = true
		return nil
	})
	reg.Before("op", 10, func(_ *Call) error {
		trace = append(trace, "before:10:2")
		return nil
	})
	reg.Before("op", 5, func(_ *Call) error {
		trace = append(trace, "before:5")
		return nil
	})

	reg.After("op", 20, func(_ *Call) error {
		trace = append(trace, "after:20")
		return nil
	})
	reg.After("op", 10, func(_ *Call) error {
		trace = append(trace, "after:10")
		return nil
	})

	// Kleinste order in Wrap außen
	reg.Wrap("op", 1, func(_ *Call, next func() error) error {
		trace = append(trace, "wrap:1:enter")
		err := next()
		trace = append(trace, "wrap:1:exit")
		return err
	})
	reg.Wrap("op", 2, func(_ *Call, next func() error) error {
		trace = append(trace, "wrap:2:enter")
		err := next()
		trace = append(trace, "wrap:2:exit")
		return err
	})

	type ctxKey string
	ctx := context.WithValue(context.Background(), ctxKey("k"), "v")

	res, err := reg.InvokeContext(ctx, "op", func(cctx context.Context, c *Call) (any, error) {
		trace = append(trace, "orig")
		if cctx.Value(ctxKey("k")) != "v" {
			t.Fatalf("Context-Wert nicht durchgereicht")
		}
		if c.Extras["seen"] != true {
			t.Fatalf("Extras aus Before fehlt")
		}
		return c.Args[0].(string) + "-done", nil
	}, "task")

	if err != nil {
		t.Fatalf("unerwarteter Fehler: %v", err)
	}
	if res != "task-done" {
		t.Fatalf("Ergebnis = %v, erwartet \"task-done\"", res)
	}

	want := []string{
		"wrap:1:enter",
		"wrap:2:enter",
		"before:5",
		"before:10:1",
		"before:10:2",
		"orig",
		"after:10",
		"after:20",
		"wrap:2:exit",
		"wrap:1:exit",
	}
	if !slices.Equal(trace, want) {
		t.Fatalf("Ausführungsreihenfolge = %v, erwartet %v", trace, want)
	}
}

func TestHookSkipOriginalViaResultAndSyncInvoke(t *testing.T) {
	reg := NewHookRegistry()
	origCalled := false
	afterSawResult := false

	reg.Before("calc", 1, func(c *Call) error {
		c.Result = 42
		return nil
	})
	reg.After("calc", 1, func(c *Call) error {
		afterSawResult = c.Result == 42
		return nil
	})

	res, err := reg.Invoke("calc", func(_ *Call) (any, error) {
		origCalled = true
		return 99, nil
	})
	if err != nil {
		t.Fatalf("unerwarteter Fehler: %v", err)
	}
	if origCalled {
		t.Fatal("Originalfunktion hätte übersprungen werden müssen")
	}
	if !afterSawResult || res != 42 {
		t.Fatalf("res=%v, afterSawResult=%v (erwartet 42, true)", res, afterSawResult)
	}

	// Explizites SetResult(nil) muss Original ebenfalls überspringen
	reg.Clear("calc")
	origCalled = false
	reg.Before("calc", 1, func(c *Call) error {
		c.SetResult(nil)
		return nil
	})
	res, err = reg.Invoke("calc", func(_ *Call) (any, error) {
		origCalled = true
		return "nicht-erwartet", nil
	})
	if err != nil || origCalled || res != nil {
		t.Fatalf("SetResult(nil) unerwartet: origCalled=%v res=%v err=%v", origCalled, res, err)
	}
}

func TestHookErrorPropagationAndSwallow(t *testing.T) {
	reg := NewHookRegistry()
	errOrig := errors.New("original fehler")
	errWrapped := errors.New("umschlossener fehler")

	// Propagation
	reg.Wrap("fail", 1, func(_ *Call, next func() error) error {
		if err := next(); err != nil {
			return errors.Join(errWrapped, err)
		}
		return nil
	})
	_, err := reg.Invoke("fail", func(_ *Call) (any, error) {
		return nil, errOrig
	})
	if !errors.Is(err, errOrig) || !errors.Is(err, errWrapped) {
		t.Fatalf("Fehlerpropagation unerwartet: %v", err)
	}

	// Swallow im After-Hook
	reg.Clear("fail")
	reg.After("fail", 1, func(c *Call) error {
		if errors.Is(c.Err, errOrig) {
			c.Err = nil
			c.Result = "fallback"
		}
		return nil
	})
	res, err := reg.Invoke("fail", func(_ *Call) (any, error) {
		return nil, errOrig
	})
	if err != nil || res != "fallback" {
		t.Fatalf("Error-Swallow in After fehlgeschlagen: res=%v err=%v", res, err)
	}

	// Swallow im Wrap-Hook
	reg.Clear("fail")
	reg.Wrap("fail", 1, func(c *Call, next func() error) error {
		_ = next()
		c.Result = "wrap-recovered"
		return nil
	})
	res, err = reg.Invoke("fail", func(_ *Call) (any, error) {
		return nil, errOrig
	})
	if err != nil || res != "wrap-recovered" {
		t.Fatalf("Error-Swallow in Wrap fehlgeschlagen: res=%v err=%v", res, err)
	}
}
