//go:build linux && !devserver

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
	shell := newLinuxShell(loadAssetsFS())
	shell.lifetime = lifetime
	svc := openServices(lifetime, shell)
	shell.router = app.NewRouter(svc.api)
	shell.terminateFn = func() {
		endLifetime()
		svc.close()
	}
	shell.trustedTypesMissingFn = func() {
		shell.fatal(
			"Verity cannot start",
			"Verity could not lock unsafe browser functions in its window, so it will not run. Update WebKitGTK, then open Verity again.",
		)
	}
	setActiveShell(shell)

	// The setup file of scripts/setup-linux.sh (Proposal DA-78). Its dialog waits for the
	// GTK main loop, so it runs beside Run.
	if dataDir, err := shell.DataDir(); err == nil {
		go applySetupFile(lifetime, svc.api, dataDir)
	}

	initialURL, devMode, devPort := launchConfig()
	shell.Run("Verity", initialURL, devMode, devPort, false)
}
