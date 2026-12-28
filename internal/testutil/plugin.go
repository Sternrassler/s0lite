package testutil

import "github.com/Sternrassler/s0lite/internal/core"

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
