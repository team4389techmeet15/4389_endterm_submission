//go:build darwin && !gate && !devserver

package main

import (
	"context"
	"runtime"

	"accesslayer/internal/app"
)

func init() {
	runtime.LockOSThread()
}

func main() {
	lifetime, endLifetime := context.WithCancel(context.Background())
	shell := newDarwinShell(loadAssetsFS())
	shell.lifetime = lifetime
	svc := openServices(lifetime, shell)
	shell.router = app.NewRouter(svc.api)
	shell.terminateFn = func() {
		endLifetime()
		svc.close()
	}
	shell.trustedTypesMissingFn = func() {
		shell.fatal(
			"Access Layer cannot start",
			"Access Layer could not lock unsafe browser functions in its window, so it will not run. Update macOS, then open Access Layer again.",
		)
	}
	setActiveShell(shell)

	initialURL, devMode, devPort := launchConfig()
	shell.Run("Access Layer", initialURL, devMode, devPort, false)
}
