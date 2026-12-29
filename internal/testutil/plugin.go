package testutil

import (
	"reflect"
	"testing"

	"github.com/Sternrassler/s0lite/internal/core"
)

// InitPlugin führt p.InitWith gegen explizit übergebene Hook- und/oder Command-Registries aus,
// ohne globale Singletons zu berühren.
func InitPlugin(p core.Plugin, hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	if p.InitWith == nil || (hooks == nil && cmds == nil) {
		return
	}
	reg := core.NewPluginRegistry()
	reg.Bind(hooks, cmds)
	reg.RunInit(p)
}

type dialogSnapshotter interface {
	DialogLabel() string
	Snapshot() ([]core.Choice, string)
}

// ExtractDialogInfo liest Label, Choices, Note und optionales Secret-Flag aus einer Dialog-Box
// (*core.DialogBox oder *tui.Box), ohne testutil an internal/extensions/tui zu koppeln.
func ExtractDialogInfo(tb testing.TB, arg any) (label string, choices []core.Choice, note string, secret bool, ok bool) {
	tb.Helper()
	b, ok := arg.(dialogSnapshotter)
	if !ok || arg == nil {
		tb.Errorf("unerwarteter Dialog-Typ %T", arg)
		return "", nil, "", false, false
	}
	rv := reflect.ValueOf(arg)
	if rv.Kind() == reflect.Pointer && rv.IsNil() {
		tb.Errorf("nil Dialog-Instanz %T", arg)
		return "", nil, "", false, false
	}
	ch, n := b.Snapshot()
	if rv.Kind() == reflect.Pointer && rv.Elem().Kind() == reflect.Struct {
		if f := rv.Elem().FieldByName("Secret"); f.IsValid() && f.Kind() == reflect.Bool {
			secret = f.Bool()
		}
	}
	return b.DialogLabel(), ch, n, secret, true
}
