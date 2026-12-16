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

func TestHookWrapRetryReexecutesOriginalAndBeforeAfter(t *testing.T) {
	reg := NewHookRegistry()
	errTemp := errors.New("temporärer fehler")

	beforeCalls := 0
	origCalls := 0
	afterCalls := 0

	reg.Before("retry", 1, func(c *Call) error {
		beforeCalls++
		if c.Err != nil || c.HasResult() {
			t.Errorf("Before sah schmutzigen Zustand beim Durchlauf %d: res=%v err=%v", beforeCalls, c.Result, c.Err)
		}
		return nil
	})
	reg.After("retry", 1, func(_ *Call) error {
		afterCalls++
		return nil
	})
	reg.Wrap("retry", 1, func(_ *Call, next func() error) error {
		var err error
		for i := 0; i < 3; i++ {
			err = next()
			if err == nil {
				return nil
			}
		}
		return err
	})

	res, err := reg.Invoke("retry", func(_ *Call) (any, error) {
		origCalls++
		if origCalls == 1 {
			return "partial", errTemp
		}
		return "erfolg", nil
	})
	if err != nil {
		t.Fatalf("Retry-Invoke fehlgeschlagen: %v", err)
	}
	if res != "erfolg" {
		t.Fatalf("Retry-Ergebnis = %v, erwartet \"erfolg\"", res)
	}
	if beforeCalls != 2 || origCalls != 2 || afterCalls != 2 {
		t.Fatalf("Aufrufzähler = (before=%d, orig=%d, after=%d), erwartet (2, 2, 2)", beforeCalls, origCalls, afterCalls)
	}

	// Auch bei erfolgreichem non-nil Ergebnis im ersten Durchlauf muss zweites next() Original erneut ausführen
	reg.Clear("retry")
	origCalls = 0
	reg.Wrap("retry", 1, func(_ *Call, next func() error) error {
		if err := next(); err != nil {
			return err
		}
		return next()
	})
	res, err = reg.Invoke("retry", func(_ *Call) (any, error) {
		origCalls++
		if origCalls == 1 {
			return "v1", nil
		}
		return "v2", nil
	})
	if err != nil || origCalls != 2 || res != "v2" {
		t.Fatalf("zweifaches next() unerwartet: origCalls=%d res=%v err=%v", origCalls, res, err)
	}
}

func TestHookWrapResultResetAndShortCircuitContract(t *testing.T) {
	reg := NewHookRegistry()

	// Fall 1: Setzt ein Wrap-Hook vor next() ein Result, setzt inner() den Zustand
	// zurück; Before sieht einen sauberen Call und die Originalfunktion läuft.
	beforeSawResult := false
	origCalls := 0
	reg.Wrap("contract", 1, func(c *Call, next func() error) error {
		c.SetResult("aus-wrap")
		return next()
	})
	reg.Before("contract", 1, func(c *Call) error {
		beforeSawResult = c.HasResult()
		return nil
	})

	res, err := reg.Invoke("contract", func(_ *Call) (any, error) {
		origCalls++
		return "aus-original", nil
	})
	if err != nil {
		t.Fatalf("unerwarteter Fehler: %v", err)
	}
	if beforeSawResult {
		t.Fatal("Before darf kein vor next() im Wrap gesetztes Result sehen")
	}
	if origCalls != 1 || res != "aus-original" {
		t.Fatalf("Wrap+next() unerwartet: origCalls=%d res=%v (erwartet 1, \"aus-original\")", origCalls, res)
	}

	// Fall 2: Ohne Aufruf von next() kürzt Wrap ab und überspringt Before, Original und After.
	reg.Clear("contract")
	beforeCalls := 0
	origCalls = 0
	afterCalls := 0
	reg.Before("contract", 1, func(_ *Call) error {
		beforeCalls++
		return nil
	})
	reg.After("contract", 1, func(_ *Call) error {
		afterCalls++
		return nil
	})
	reg.Wrap("contract", 1, func(c *Call, _ func() error) error {
		c.SetResult("kurzschluss")
		return nil
	})

	res, err = reg.Invoke("contract", func(_ *Call) (any, error) {
		origCalls++
		return "nicht-erwartet", nil
	})
	if err != nil {
		t.Fatalf("Wrap-Kurzschluss fehlgeschlagen: %v", err)
	}
	if res != "kurzschluss" || beforeCalls != 0 || origCalls != 0 || afterCalls != 0 {
		t.Fatalf("Wrap-Kurzschluss unerwartet: res=%v before=%d orig=%d after=%d", res, beforeCalls, origCalls, afterCalls)
	}
}
