//go:build darwin

package main

import (
	"errors"
	"path/filepath"
	"strconv"
	"time"
)

const (
	// detectorReadyLine is the line server.py prints on stdout once its
	// model is loaded (scripts/detector/server.py READY_LINE).
	detectorReadyLine = "accesslayer-detector ready"
	// detectorReadyDeadline is how long the detector has to own its port and
	// print its ready line. server.py checks every model file's SHA-256
	// before it binds, and loads the model after.
	detectorReadyDeadline = 5 * time.Minute
)

// detectorSpec runs the bundled privacy detector, server.py on the bundled
// Python, on one picked port. Its session key arrives on file descriptor 3,
// an inherited pipe, and never in argv, the environment, a file or a log.
// It is ready once it prints its ready line and owns its port. It exits 3
// when its model is refused or fails to load and 2 when it refuses its key.
// Both stop it with a fixed reason and no restart, and its stderr, which can
// hold a traceback with install paths, stays in its log.
func detectorSpec() serviceSpec {
	return serviceSpec{
		ports:         1,
		readyDeadline: detectorReadyDeadline,
		program:       func(p paths) string { return filepath.Join(detectorBundle(p), "python", "bin", "python3") },
		argv: func(in startInput) ([]string, error) {
			return detectorArgv(in.paths, in.ports[0]), nil
		},
		env: func(in startInput) []string {
			return []string{"HOME=" + detectorDir(in.paths), "HF_HUB_OFFLINE=1", "TRANSFORMERS_OFFLINE=1"}
		},
		fd3: func(in startInput) ([]byte, error) {
			if in.req.DetectorKey == nil {
				return nil, errors.New("no detector key")
			}
			key := *in.req.DetectorKey
			// server.py reads at most 65 bytes and stops at the newline.
			return append(append(make([]byte, 0, len(key)+1), key...), '\n'), nil
		},
		readyLine: detectorReadyLine,
		exitReason: func(code int) string {
			switch code {
			case 2:
				return reasonBadSettings
			case 3:
				return reasonStartFailed
			}
			return ""
		},
	}
}

// detectorBundle is the detector runtime in the app bundle.
func detectorBundle(p paths) string { return filepath.Join(p.MainContents, "Resources", "detector") }
func detectorDir(p paths) string    { return filepath.Join(p.Data, serviceDetector) }

// detectorArgv starts server.py under its Seatbelt profile with the bundled
// Python in isolated mode, writing no bytecode into the signed bundle.
func detectorArgv(p paths, port int) []string {
	bundle := detectorBundle(p)
	return []string{
		"/usr/bin/sandbox-exec", "-f", filepath.Join(p.HostContents, "Resources", "sandbox", "detector.sb"),
		"-D", "BUNDLE=" + bundle,
		"-D", "STATE=" + detectorDir(p),
		"-D", "PORT=" + strconv.Itoa(port),
		filepath.Join(bundle, "python", "bin", "python3"), "-I", "-B", filepath.Join(bundle, "server.py"),
		"--model", filepath.Join(bundle, "model"),
		"--port", strconv.Itoa(port),
		"--key-fd", "3",
		"--device", "auto",
	}
}
