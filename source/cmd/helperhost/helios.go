//go:build darwin

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

// heliosCheckpointSize is the size of Helios's checkpoint cache: Helios
// 0.12.1 writes <data-dir>/checkpoint as a raw 32-byte block root. The host
// counts only a file of that size as a cache, because for any other file
// Helios falls back to its built-in checkpoint (helios 0.12.1
// ethereum/src/database.rs:56-69), which is too old to sync
// (refs/pr/10:cmd/desktop/helpers/helios-helper:24-29).
const heliosCheckpointSize = 32

// heliosSpec runs the bundled Helios for Sepolia on one picked port. Its
// execution and consensus servers are the app's two relay sessions. Helios
// 0.12.1 reads them from helios.toml in its home folder, so the session
// tokens never reach argv. Helios is ready once eth_blockNumber answers,
// which it does only while it is in sync. It starts from its cached
// checkpoint, or else from the checkpoint the app checked; with neither it
// does not start (ruling 21).
func heliosSpec() serviceSpec {
	return serviceSpec{
		ports:   1,
		program: func(p paths) string { return filepath.Join(p.HostContents, "MacOS", "helios") },
		argv: func(in startInput) ([]string, error) {
			cached := heliosCheckpointCached(in.paths)
			if !cached && in.req.Checkpoint == "" {
				return nil, errors.New("no cached checkpoint and no checked checkpoint")
			}
			return heliosArgv(in.paths, in.ports[0], in.req.Checkpoint, cached), nil
		},
		env: func(in startInput) []string { return []string{"HOME=" + heliosHome(in.paths)} },
		files: func(in startInput) error {
			if err := ownerOnlyDir(filepath.Join(heliosDir(in.paths), "data")); err != nil {
				return err
			}
			_, err := writeHeliosConfig(heliosHome(in.paths), in.req.ExecToken, in.req.BeaconToken)
			return err
		},
		ready: func(ctx context.Context, in startInput, _ int) (int, bool, string) {
			return 0, heliosInSync(ctx, in.ports[0]), ""
		},
		healthy: func(ctx context.Context, in startInput) bool {
			return heliosInSync(ctx, in.ports[0])
		},
		checkpointCached: heliosCheckpointCached,
	}
}

func heliosDir(p paths) string  { return filepath.Join(p.Data, serviceHelios) }
func heliosHome(p paths) string { return filepath.Join(heliosDir(p), "home") }

// heliosInSync reports whether Helios answers eth_blockNumber. Helios
// answers "out of sync" while its newest block is too old.
func heliosInSync(ctx context.Context, port int) bool {
	_, err := rpcCall(ctx, port, "eth_blockNumber")
	return err == nil
}

// writeHeliosConfig writes <home>/.helios/helios.toml, owner-only, with the
// two relay session URLs for Sepolia and nothing else.
func writeHeliosConfig(home, execToken, beaconToken string) (string, error) {
	return writeHeliosConfigFor(home, relayPort, execToken, beaconToken)
}

// writeHeliosConfigFor is writeHeliosConfig with the relay on port relay.
func writeHeliosConfigFor(home string, relay int, execToken, beaconToken string) (string, error) {
	// The tokens go into TOML strings, so only the protocol's form passes.
	if !lowerHex(execToken, 32) || !lowerHex(beaconToken, 32) {
		return "", errors.New("helios session tokens must be 32 lowercase hex digits")
	}
	dir := filepath.Join(home, ".helios")
	for _, d := range []string{home, dir} {
		if err := ownerOnlyDir(d); err != nil {
			return "", err
		}
	}
	body := fmt.Sprintf("[sepolia]\nexecution_rpc = \"http://127.0.0.1:%d/h/%s\"\nconsensus_rpc = \"http://127.0.0.1:%d/b/%s\"\n",
		relay, execToken, relay, beaconToken)
	path := filepath.Join(dir, "helios.toml")
	if err := writeOwnerOnly(path, []byte(body)); err != nil {
		return "", err
	}
	return path, nil
}

// heliosArgv starts Helios under its Seatbelt profile for Sepolia on
// 127.0.0.1:port, with its data in the host's data folder. It passes
// checkpoint only when Helios has none cached, and never asks for an
// external fallback list.
func heliosArgv(p paths, port int, checkpoint string, cached bool) []string {
	argv := []string{
		"/usr/bin/sandbox-exec", "-f", filepath.Join(p.HostContents, "Resources", "sandbox", "helios.sb"),
		"-D", "HELPERS=" + p.HostContents,
		"-D", "STATE=" + heliosDir(p),
		"-D", "PORT=" + strconv.Itoa(port),
		"-D", "RELAY_PORT=" + strconv.Itoa(relayPort),
		filepath.Join(p.HostContents, "MacOS", "helios"),
		"ethereum", "--network", "sepolia",
		"--rpc-bind-ip", "127.0.0.1", "--rpc-port", strconv.Itoa(port),
		"--data-dir", filepath.Join(heliosDir(p), "data"),
	}
	if !cached {
		argv = append(argv, "--checkpoint", checkpoint)
	}
	return argv
}

// heliosCheckpointCached reports whether Helios holds a checkpoint cache
// that it will use: a regular file, not a link, of exactly 32 bytes. Helios
// writes it once it has synced from a checkpoint.
func heliosCheckpointCached(p paths) bool {
	st, err := os.Lstat(filepath.Join(heliosDir(p), "data", "checkpoint"))
	return err == nil && st.Mode().IsRegular() && st.Size() == heliosCheckpointSize
}
