package core

import (
	"fmt"
	"reflect"
)

// CallArg liest das Argument an Position index aus call typsicher als T.
// Bei nil-Call, fehlendem Argument oder inkompatiblem Typ wird ein expliziter
// Fehler zurückgegeben. Explizites nil wird ausschließlich für Pointer- und
// Interface-Zieltypen als Zero-Value akzeptiert.
func CallArg[T any](call *Call, index int) (T, error) {
	var zero T
	if call == nil {
		return zero, fmt.Errorf("hook-Call ist nil (Argument %d)", index)
	}
	if index < 0 || index >= len(call.Args) {
		return zero, fmt.Errorf("hook-Argument %d fehlt (len=%d)", index, len(call.Args))
	}

	targetType := reflect.TypeFor[T]()
	raw := call.Args[index]
	if raw == nil {
		if targetType != nil && (targetType.Kind() == reflect.Pointer || targetType.Kind() == reflect.Interface) {
			return zero, nil
		}
		return zero, fmt.Errorf("hook-Argument %d ist nil, erwartet %s", index, targetType)
	}

	val, ok := raw.(T)
	if !ok {
		return zero, fmt.Errorf("hook-Argument %d hat Typ %T, erwartet %s", index, raw, targetType)
	}
	return val, nil
}

func adaptTyped1[A any](fn func(call *Call, a A) error) func(call *Call) error {
	return func(call *Call) error {
		a, err := CallArg[A](call, 0)
		if err != nil {
			return err
		}
		return fn(call, a)
	}
}

func adaptTyped2[A, B any](fn func(call *Call, a A, b B) error) func(call *Call) error {
	return func(call *Call) error {
		a, err := CallArg[A](call, 0)
		if err != nil {
			return err
		}
		b, err := CallArg[B](call, 1)
		if err != nil {
			return err
		}
		return fn(call, a, b)
	}
}

func adaptWrapTyped1[A any](fn func(call *Call, a A, next func() error) error) WrapFunc {
	return func(call *Call, next func() error) error {
		a, err := CallArg[A](call, 0)
		if err != nil {
			return err
		}
		return fn(call, a, next)
	}
}

func adaptWrapTyped2[A, B any](fn func(call *Call, a A, b B, next func() error) error) WrapFunc {
	return func(call *Call, next func() error) error {
		a, err := CallArg[A](call, 0)
		if err != nil {
			return err
		}
		b, err := CallArg[B](call, 1)
		if err != nil {
			return err
		}
		return fn(call, a, b, next)
	}
}

// BeforeTyped registriert einen typisierten 1-Argument-Before-Hook in r.
// nil-Registry oder nil-Callback sind No-Ops.
func BeforeTyped[A any](r *HookRegistry, name string, order int, fn func(call *Call, a A) error) {
	if r == nil || fn == nil {
		return
	}
	r.Before(name, order, adaptTyped1(fn))
}

// AfterTyped registriert einen typisierten 1-Argument-After-Hook in r.
// nil-Registry oder nil-Callback sind No-Ops.
func AfterTyped[A any](r *HookRegistry, name string, order int, fn func(call *Call, a A) error) {
	if r == nil || fn == nil {
		return
	}
	r.After(name, order, adaptTyped1(fn))
}

// WrapTyped registriert einen typisierten 1-Argument-Wrap-Hook in r.
// nil-Registry oder nil-Callback sind No-Ops.
func WrapTyped[A any](r *HookRegistry, name string, order int, fn func(call *Call, a A, next func() error) error) {
	if r == nil || fn == nil {
		return
	}
	r.Wrap(name, order, adaptWrapTyped1(fn))
}

// BeforeTyped2 registriert einen typisierten 2-Argument-Before-Hook in r.
// nil-Registry oder nil-Callback sind No-Ops.
func BeforeTyped2[A, B any](r *HookRegistry, name string, order int, fn func(call *Call, a A, b B) error) {
	if r == nil || fn == nil {
		return
	}
	r.Before(name, order, adaptTyped2(fn))
}

// AfterTyped2 registriert einen typisierten 2-Argument-After-Hook in r.
// nil-Registry oder nil-Callback sind No-Ops.
func AfterTyped2[A, B any](r *HookRegistry, name string, order int, fn func(call *Call, a A, b B) error) {
	if r == nil || fn == nil {
		return
	}
	r.After(name, order, adaptTyped2(fn))
}

// WrapTyped2 registriert einen typisierten 2-Argument-Wrap-Hook in r.
// nil-Registry oder nil-Callback sind No-Ops.
func WrapTyped2[A, B any](r *HookRegistry, name string, order int, fn func(call *Call, a A, b B, next func() error) error) {
	if r == nil || fn == nil {
		return
	}
	r.Wrap(name, order, adaptWrapTyped2(fn))
}

// RegistrarBeforeTyped registriert einen typisierten 1-Argument-Before-Hook über p.
// nil-Registrar oder nil-Callback sind No-Ops.
func RegistrarBeforeTyped[A any](p *PluginRegistrar, name string, order int, fn func(call *Call, a A) error) {
	if p == nil || fn == nil {
		return
	}
	p.Before(name, order, adaptTyped1(fn))
}

// RegistrarAfterTyped registriert einen typisierten 1-Argument-After-Hook über p.
// nil-Registrar oder nil-Callback sind No-Ops.
func RegistrarAfterTyped[A any](p *PluginRegistrar, name string, order int, fn func(call *Call, a A) error) {
	if p == nil || fn == nil {
		return
	}
	p.After(name, order, adaptTyped1(fn))
}

// RegistrarWrapTyped registriert einen typisierten 1-Argument-Wrap-Hook über p.
// nil-Registrar oder nil-Callback sind No-Ops.
func RegistrarWrapTyped[A any](p *PluginRegistrar, name string, order int, fn func(call *Call, a A, next func() error) error) {
	if p == nil || fn == nil {
		return
	}
	p.Wrap(name, order, adaptWrapTyped1(fn))
}

// RegistrarBeforeTyped2 registriert einen typisierten 2-Argument-Before-Hook über p.
// nil-Registrar oder nil-Callback sind No-Ops.
func RegistrarBeforeTyped2[A, B any](p *PluginRegistrar, name string, order int, fn func(call *Call, a A, b B) error) {
	if p == nil || fn == nil {
		return
	}
	p.Before(name, order, adaptTyped2(fn))
}

// RegistrarAfterTyped2 registriert einen typisierten 2-Argument-After-Hook über p.
// nil-Registrar oder nil-Callback sind No-Ops.
func RegistrarAfterTyped2[A, B any](p *PluginRegistrar, name string, order int, fn func(call *Call, a A, b B) error) {
	if p == nil || fn == nil {
		return
	}
	p.After(name, order, adaptTyped2(fn))
}

// RegistrarWrapTyped2 registriert einen typisierten 2-Argument-Wrap-Hook über p.
// nil-Registrar oder nil-Callback sind No-Ops.
func RegistrarWrapTyped2[A, B any](p *PluginRegistrar, name string, order int, fn func(call *Call, a A, b B, next func() error) error) {
	if p == nil || fn == nil {
		return
	}
	p.Wrap(name, order, adaptWrapTyped2(fn))
}
