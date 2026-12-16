package main

import (
	"context"
	"io"
	"os"
	"os/signal"
	"sync/atomic"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/terminal"
)

func executeWithSignalStop(
	ctx context.Context,
	argv []string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	sigCh <-chan os.Signal,
	stopSignal func(),
	hooks *core.HookRegistry,
	cmds *core.CommandRegistry,
	plugins *core.PluginRegistry,
) int {
	if ctx == nil {
		ctx = context.Background()
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var interrupted atomic.Bool
	if sigCh != nil {
		go func() {
			select {
			case _, ok := <-sigCh:
				if ok {
					interrupted.Store(true)
					if stopSignal != nil {
						stopSignal()
					}
					cancel()
				}
			case <-runCtx.Done():
			}
		}()
	}

	ui := core.NewUI(stdin, stdout, stderr, nil)
	kernel := core.NewKernel(nil, hooks, cmds, plugins, ui)
	mgr := terminal.NewManager(kernel.Hooks, ui)
	bg := extensions.NewBackgroundExtension(mgr, kernel.Hooks, kernel, ui)
	kernel.Plugins.RegisterBundled(terminal.Plugin(mgr, ui))
	kernel.Plugins.RegisterBundled(bg.Plugin())
	defer func() {
		if kernel.Hooks != nil {
			_, _ = kernel.Hooks.Invoke("chat.end", nil)
		}
		bg.Stop()
		mgr.CloseAll()
	}()
	code, err := kernel.Run(runCtx, argv)
	if interrupted.Load() {
		return 130
	}
	if err != nil {
		ui.Fail(err)
		if code == 0 {
			return 1
		}
		return code
	}
	return code
}

func executeWithRegistries(
	ctx context.Context,
	argv []string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	sigCh <-chan os.Signal,
	hooks *core.HookRegistry,
	cmds *core.CommandRegistry,
	plugins *core.PluginRegistry,
) int {
	return executeWithSignalStop(ctx, argv, stdin, stdout, stderr, sigCh, nil, hooks, cmds, plugins)
}

func main() {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	defer signal.Stop(sigCh)

	os.Exit(executeWithSignalStop(
		context.Background(),
		os.Args[1:],
		os.Stdin,
		os.Stdout,
		os.Stderr,
		sigCh,
		func() { signal.Stop(sigCh) },
		core.Hooks,
		core.Commands,
		core.Plugins,
	))
}
