package core

import (
	"cmp"
	"context"
	"slices"
	"sync"
)

// Call transportiert Argumente, Ergebnis, Fehler und Metadaten durch die Hook-Kette.
type Call struct {
	Context   context.Context
	Args      []any
	Result    any
	Err       error
	Extras    map[string]any
	resultSet bool
}

// SetResult setzt das Ergebnis explizit (auch für nil), sodass Before die Originalfunktion überspringt.
func (c *Call) SetResult(v any) {
	c.Result = v
	c.resultSet = true
}

// HasResult meldet, ob bereits ein Ergebnis gesetzt wurde.
func (c *Call) HasResult() bool {
	return c.resultSet || c.Result != nil
}

// BeforeFunc wird vor der Originalfunktion ausgeführt.
type BeforeFunc func(call *Call) error

// AfterFunc wird nach der Originalfunktion ausgeführt.
type AfterFunc func(call *Call) error

// WrapFunc umschließt Before + Original + After; kleinste order liegt außen.
type WrapFunc func(call *Call, next func() error) error

type hookEntry[T any] struct {
	order int
	seq   uint64
	fn    T
}

// HookRegistry verwaltet Before-, After- und Wrap-Hooks je Hook-Namen.
type HookRegistry struct {
	mu     sync.RWMutex
	seq    uint64
	before map[string][]hookEntry[BeforeFunc]
	after  map[string][]hookEntry[AfterFunc]
	wrap   map[string][]hookEntry[WrapFunc]
}

// NewHookRegistry erzeugt eine isolierte Hook-Registry.
func NewHookRegistry() *HookRegistry {
	return &HookRegistry{
		before: make(map[string][]hookEntry[BeforeFunc]),
		after:  make(map[string][]hookEntry[AfterFunc]),
		wrap:   make(map[string][]hookEntry[WrapFunc]),
	}
}

// Hooks ist die globale Standard-Hook-Registry.
var Hooks = NewHookRegistry()

// Before registriert einen Before-Hook für name mit Sortiergewicht order.
func (r *HookRegistry) Before(name string, order int, fn BeforeFunc) {
	if fn == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	r.before[name] = append(r.before[name], hookEntry[BeforeFunc]{order: order, seq: r.seq, fn: fn})
}

// After registriert einen After-Hook für name mit Sortiergewicht order.
func (r *HookRegistry) After(name string, order int, fn AfterFunc) {
	if fn == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	r.after[name] = append(r.after[name], hookEntry[AfterFunc]{order: order, seq: r.seq, fn: fn})
}

// Wrap registriert einen Wrap-Hook für name mit Sortiergewicht order (kleinste order außen).
func (r *HookRegistry) Wrap(name string, order int, fn WrapFunc) {
	if fn == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	r.wrap[name] = append(r.wrap[name], hookEntry[WrapFunc]{order: order, seq: r.seq, fn: fn})
}

// Clear entfernt alle Hooks eines Namens.
func (r *HookRegistry) Clear(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.before, name)
	delete(r.after, name)
	delete(r.wrap, name)
}

// Reset entfernt sämtliche registrierten Hooks.
func (r *HookRegistry) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.before = make(map[string][]hookEntry[BeforeFunc])
	r.after = make(map[string][]hookEntry[AfterFunc])
	r.wrap = make(map[string][]hookEntry[WrapFunc])
}

func sortEntries[T any](src []hookEntry[T]) []hookEntry[T] {
	if len(src) == 0 {
		return nil
	}
	cp := make([]hookEntry[T], len(src))
	copy(cp, src)
	slices.SortFunc(cp, func(a, b hookEntry[T]) int {
		if c := cmp.Compare(a.order, b.order); c != 0 {
			return c
		}
		return cmp.Compare(a.seq, b.seq)
	})
	return cp
}

// Invoke führt eine synchrone Funktion durch die Hook-Kette (Wrap -> Before -> Original -> After) aus.
func (r *HookRegistry) Invoke(name string, fn func(*Call) (any, error), args ...any) (any, error) {
	var ctxFn func(context.Context, *Call) (any, error)
	if fn != nil {
		ctxFn = func(_ context.Context, c *Call) (any, error) {
			return fn(c)
		}
	}
	return r.InvokeContext(context.Background(), name, ctxFn, args...)
}

// InvokeContext führt eine context-fähige Funktion durch die Hook-Kette aus.
func (r *HookRegistry) InvokeContext(ctx context.Context, name string, fn func(context.Context, *Call) (any, error), args ...any) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	r.mu.RLock()
	befores := sortEntries(r.before[name])
	afters := sortEntries(r.after[name])
	wraps := sortEntries(r.wrap[name])
	r.mu.RUnlock()

	call := &Call{
		Context: ctx,
		Args:    args,
		Extras:  make(map[string]any),
	}

	inner := func() error {
		for _, h := range befores {
			if err := h.fn(call); err != nil {
				call.Err = err
			}
		}
		if !call.HasResult() && call.Err == nil && fn != nil {
			res, err := fn(call.Context, call)
			call.Result = res
			call.Err = err
		}
		for _, h := range afters {
			if err := h.fn(call); err != nil {
				call.Err = err
			}
		}
		return call.Err
	}

	chain := inner
	for i := len(wraps) - 1; i >= 0; i-- {
		w := wraps[i]
		next := chain
		chain = func() error {
			err := w.fn(call, next)
			call.Err = err
			return err
		}
	}

	err := chain()
	call.Err = err
	return call.Result, call.Err
}

// Before registriert einen Before-Hook in der globalen Standard-Registry.
func Before(name string, order int, fn BeforeFunc) {
	Hooks.Before(name, order, fn)
}

// After registriert einen After-Hook in der globalen Standard-Registry.
func After(name string, order int, fn AfterFunc) {
	Hooks.After(name, order, fn)
}

// Wrap registriert einen Wrap-Hook in der globalen Standard-Registry.
func Wrap(name string, order int, fn WrapFunc) {
	Hooks.Wrap(name, order, fn)
}

// Invoke führt eine synchrone Funktion über die globale Standard-Registry aus.
func Invoke(name string, fn func(*Call) (any, error), args ...any) (any, error) {
	return Hooks.Invoke(name, fn, args...)
}

// InvokeContext führt eine context-fähige Funktion über die globale Standard-Registry aus.
func InvokeContext(ctx context.Context, name string, fn func(context.Context, *Call) (any, error), args ...any) (any, error) {
	return Hooks.InvokeContext(ctx, name, fn, args...)
}
