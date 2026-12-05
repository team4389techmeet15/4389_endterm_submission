//go:build darwin

package main

import (
	"errors"
	"path/filepath"
	"strconv"
)

// docreaderReadyLine is the line cmd/docreader prints once it listens.
const docreaderReadyLine = "accesslayer-docreader ready"

// docreaderSpec runs the document reader helper (Proposal DA-140), the bundled docreader
// program, on one picked port under its Seatbelt profile. Its session key arrives on file
// descriptor 3, as the detector's does. It is ready once it prints its ready line and owns
// its port. It exits 2 when it refuses its key and 3 when it cannot listen; both stop it with
// a fixed reason and no restart.
func docreaderSpec() serviceSpec {
	return serviceSpec{
		ports:   1,
		program: docreaderProgram,
		argv: func(in startInput) ([]string, error) {
			return docreaderArgv(in.paths, in.ports[0]), nil
		},
		fd3: func(in startInput) ([]byte, error) {
			if in.req.DocreaderKey == nil {
				return nil, errors.New("no docreader key")
			}
			key := *in.req.DocreaderKey
			return append(append(make([]byte, 0, len(key)+1), key...), '\n'), nil
		},
		readyLine: docreaderReadyLine,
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

// docreaderProgram is the helper in the helper host app, next to the host.
func docreaderProgram(p paths) string { return filepath.Join(p.HostContents, "MacOS", "docreader") }

// docreaderArgv starts the helper under its Seatbelt profile.
func docreaderArgv(p paths, port int) []string {
	program := docreaderProgram(p)
	return []string{
		"/usr/bin/sandbox-exec", "-f", filepath.Join(p.HostContents, "Resources", "sandbox", "docreader.sb"),
		"-D", "PROGRAM=" + program,
		"-D", "PORT=" + strconv.Itoa(port),
		program, "--port", strconv.Itoa(port), "--key-fd", "3",
	}
}
