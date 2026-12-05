package app

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Diagnostics go to stderr and, once SetDiagnosticsDir has run, to
// diagnostics.log in the app's data folder (0600, inside the App Sandbox
// container), so they survive however the app was started. Lines carry
// sanitized error causes, operation and grant IDs and block numbers: never
// credentials, keys, chat text, or the app's own wallet addresses and
// transaction hashes (name an operation by its ID instead). They never
// enter the model path.

const diagMaxBytes = 4 << 20

var diag struct {
	mu   sync.Mutex
	path string
}

// SetDiagnosticsDir makes diagnostics also append to <dataDir>/diagnostics.log.
// The file restarts when it grows past 4 MiB. Kept as a package function so
// *API exports only golden IPC methods.
func SetDiagnosticsDir(dataDir string) {
	diag.mu.Lock()
	defer diag.mu.Unlock()
	diag.path = filepath.Join(dataDir, "diagnostics.log")
}

func writeDiag(line string) {
	fmt.Fprint(os.Stderr, line)
	diag.mu.Lock()
	defer diag.mu.Unlock()
	if diag.path == "" {
		return
	}
	flags := os.O_CREATE | os.O_WRONLY | os.O_APPEND
	if fi, err := os.Lstat(diag.path); err == nil && (fi.Size() > diagMaxBytes || !fi.Mode().IsRegular()) {
		if !fi.Mode().IsRegular() {
			return // never write through a link or special file
		}
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(diag.path, flags, 0o600)
	if err != nil {
		return
	}
	_, _ = f.WriteString(line)
	_ = f.Close()
}

// logCause records the internal cause behind a user-facing error code.
func logCause(where string, err error) {
	if err == nil {
		return
	}
	writeDiag(fmt.Sprintf("%s accesslayer %s: %v\n", time.Now().Format("2006-01-02 15:04:05"), where, err))
}

// logf records one diagnostic line.
func logf(where, format string, args ...any) {
	writeDiag(fmt.Sprintf("%s accesslayer %s: %s\n", time.Now().Format("2006-01-02 15:04:05"), where, fmt.Sprintf(format, args...)))
}

// LogRailgunEngine records one line the Railgun engine logged (walletbridge Config.OnEngineLog).
func LogRailgunEngine(line string) { logf("railgun engine", "%s", line) }
