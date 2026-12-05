//go:build dev

package main

import (
	"fmt"
	"os"
	"strconv"
)

const walletBridgePort = 42871

func launchConfig() (initialURL string, devMode bool, devPort int) {
	port := 5173
	if raw := os.Getenv("AL_DEV_PORT"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil &&
			parsed >= 1024 && parsed <= 65535 && parsed != walletBridgePort {
			port = parsed
		}
	}
	return fmt.Sprintf("http://127.0.0.1:%d/", port), true, port
}
