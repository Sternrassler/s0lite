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
// Jeder Aufruf von next() setzt Call.Result, Call.Err und resultSet am Beginn
// der inneren Kette zurück, damit Wiederholungen (Retries) mit sauberem Zustand
// starten. Das Überspringen der Originalfunktion per Result/SetResult gilt daher
// ausschließlich für Before-Hooks innerhalb von next(); ein Wrap-Hook kürzt ab,
// indem er Call.Result/SetResult setzt und next() nicht aufruft.
type WrapFunc func(call *Call, next func() error) error

type hookEntry[T any] struct {
	order  int
	seq    uint64
	plugin string
	fn     T
}

// HookRegistry verwaltet Before-, After- und Wrap-Hooks je Hook-Namen.
type HookRegistry struct {
	mu              sync.RWMutex
	seq             uint64
	before          map[string][]hookEntry[BeforeFunc]
	after           map[string][]hookEntry[AfterFunc]
	wrap            map[string][]hookEntry[WrapFunc]
	disabledPlugins map[string]bool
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

func (r *HookRegistry) setDisabledPlugins(disabled map[string]bool) {
	cp := make(map[string]bool, len(disabled))
	for k, v := range disabled {
		if v {
			cp[k] = true
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.disabledPlugins = cp
}

func purgeHookMap[T any](m map[string][]hookEntry[T], plugin string) {
	for hookName, list := range m {
		filtered := list[:0]
		for _, entry := range list {
			if entry.plugin != plugin {
				filtered = append(filtered, entry)
			}
		}
		if len(filtered) == 0 {
			delete(m, hookName)
		} else {
			m[hookName] = filtered
		}
	}
}

func (r *HookRegistry) purgePlugin(name string) {
	if name == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	purgeHookMap(r.before, name)
	purgeHookMap(r.after, name)
	purgeHookMap(r.wrap, name)
}

func (r *HookRegistry) resolveActivePlugin() string {
	return currentActivePluginForHookRegistry(r)
}

func (r *HookRegistry) beforeForPlugin(name string, order int, pluginName string, fn BeforeFunc) {
	if fn == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	r.before[name] = append(r.before[name], hookEntry[BeforeFunc]{order: order, seq: r.seq, plugin: pluginName, fn: fn})
}

func (r *HookRegistry) afterForPlugin(name string, order int, pluginName string, fn AfterFunc) {
	if fn == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	r.after[name] = append(r.after[name], hookEntry[AfterFunc]{order: order, seq: r.seq, plugin: pluginName, fn: fn})
}

func (r *HookRegistry) wrapForPlugin(name string, order int, pluginName string, fn WrapFunc) {
	if fn == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	r.wrap[name] = append(r.wrap[name], hookEntry[WrapFunc]{order: order, seq: r.seq, plugin: pluginName, fn: fn})
}

// Before registriert einen Before-Hook für name mit Sortiergewicht order.
func (r *HookRegistry) Before(name string, order int, fn BeforeFunc) {
	if fn == nil {
		return
	}
	r.beforeForPlugin(name, order, r.resolveActivePlugin(), fn)
}

// After registriert einen After-Hook für name mit Sortiergewicht order.
func (r *HookRegistry) After(name string, order int, fn AfterFunc) {
	if fn == nil {
		return
	}
	r.afterForPlugin(name, order, r.resolveActivePlugin(), fn)
}

// Wrap registriert einen Wrap-Hook für name mit Sortiergewicht order (kleinste order außen).
// Vertrag: next() setzt Result, Err und resultSet vor jedem Durchlauf zurück
// (Retry-Semantik); ein Result-Skip wirkt daher nur in Before innerhalb von next(),
// während ein Wrap-Hook ohne Aufruf von next() abkürzt.
func (r *HookRegistry) Wrap(name string, order int, fn WrapFunc) {
	if fn == nil {
		return
	}
	r.wrapForPlugin(name, order, r.resolveActivePlugin(), fn)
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

func filterAndSortEntries[T any](src []hookEntry[T], disabled map[string]bool) []hookEntry[T] {
	if len(src) == 0 {
		return nil
	}
	cp := make([]hookEntry[T], 0, len(src))
	for _, e := range src {
		if e.plugin != "" && disabled[e.plugin] {
			continue
		}
		cp = append(cp, e)
	}
	if len(cp) == 0 {
		return nil
	}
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
	befores := filterAndSortEntries(r.before[name], r.disabledPlugins)
	afters := filterAndSortEntries(r.after[name], r.disabledPlugins)
	wraps := filterAndSortEntries(r.wrap[name], r.disabledPlugins)
	r.mu.RUnlock()

	call := &Call{
		Context: ctx,
		Args:    args,
		Extras:  make(map[string]any),
	}

	inner := func() error {
		call.Result = nil
		call.Err = nil
		call.resultSet = false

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

// Wrap registriert einen Wrap-Hook in der globalen Standard-Registry
// (Vertrag zu next()-Reset und Abkürzung siehe WrapFunc und HookRegistry.Wrap).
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
