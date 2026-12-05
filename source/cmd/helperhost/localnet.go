//go:build darwin

package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
)

// localnetSpec runs the bundled Anvil on chain 31337. In plain mode it
// saves state to a fixed file. In fork mode the app initializes Anvil through
// the relay and manages its state. The host keeps the port that MetaMask
// stores, so the service stops with port_taken if another process holds it.
func localnetSpec() serviceSpec {
	return serviceSpec{
		ports:     1,
		savedPort: func(req applyRequest) int { return req.Port },
		program:   func(p paths) string { return filepath.Join(p.HostContents, "MacOS", "anvil") },
		argv: func(in startInput) ([]string, error) {
			return localnetArgv(in.paths, in.ports[0], in.req.ForkMode), nil
		},
		env: func(in startInput) []string { return []string{"HOME=" + localnetDir(in.paths)} },
		files: func(in startInput) error {
			if !in.applied || !in.req.ResetState || in.req.ForkMode {
				return nil
			}
			if err := os.Remove(localnetState(in.paths)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			return nil
		},
		ready: func(ctx context.Context, in startInput, _ int) (int, bool, string) {
			return chainReady(ctx, in.ports[0], chainLocal)
		},
	}
}

func localnetDir(p paths) string   { return filepath.Join(p.Data, serviceLocalnet) }
func localnetState(p paths) string { return filepath.Join(localnetDir(p), "state.json") }

// localnetStateInterval is how often, in seconds, Anvil writes its state
// file while it runs. Without it Anvil writes the file only when it exits,
// so a crash or a KILL after the stop grace loses every change since the
// start (lead ruling).
const localnetStateInterval = 30

// localnetArgv starts Anvil without a fork URL. In fork mode the app
// configures the fork after Anvil starts.
func localnetArgv(p paths, port int, forkMode bool) []string {
	profile := "localnet.sb"
	if forkMode {
		profile = "localnet-fork.sb"
	}
	argv := []string{
		"/usr/bin/sandbox-exec", "-f", filepath.Join(p.HostContents, "Resources", "sandbox", profile),
		"-D", "HELPERS=" + p.HostContents,
		"-D", "STATE=" + localnetDir(p),
		"-D", "PORT=" + strconv.Itoa(port),
		filepath.Join(p.HostContents, "MacOS", "anvil"),
		"--host", "127.0.0.1",
		"--port", strconv.Itoa(port),
		"--chain-id", strconv.FormatUint(chainLocal, 10),
	}
	if !forkMode {
		argv = append(argv, "--state", localnetState(p), "--state-interval", strconv.Itoa(localnetStateInterval))
	}
	return append(argv, "--silent")
}
