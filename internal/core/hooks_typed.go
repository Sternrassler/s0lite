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
		if targetType.Kind() == reflect.Pointer || targetType.Kind() == reflect.Interface {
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

// FindCallArg sucht das erste non-zero Argument vom Typ T in call.Args.
func FindCallArg[T comparable](call *Call) (T, bool) {
	var zero T
	if call == nil {
		return zero, false
	}
	for _, arg := range call.Args {
		if v, ok := arg.(T); ok && v != zero {
			return v, true
		}
	}
	return zero, false
}

// CallResult liest call.Result typsicher als T aus.
func CallResult[T any](call *Call) (T, bool) {
	var zero T
	if call == nil {
		return zero, false
	}
	v, ok := call.Result.(T)
	return v, ok
}
