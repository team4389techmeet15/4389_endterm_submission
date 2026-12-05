//go:build darwin

package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
)

// relayPort is the app's relay on 127.0.0.1, the one address the simulator
// may reach, for the chain state it forks from.
const relayPort = 42872

// simSpec runs the bundled Anvil on one picked port with the chain ID of the
// apply request, which the app takes from its active network. It is ready
// once eth_chainId returns that chain ID. Another chain ID stops it with
// chain_mismatch.
func simSpec() serviceSpec {
	return serviceSpec{
		ports:   1,
		program: func(p paths) string { return filepath.Join(p.HostContents, "MacOS", "anvil") },
		argv: func(in startInput) ([]string, error) {
			return simArgv(in.paths, in.ports[0], in.req.ChainID), nil
		},
		env: func(in startInput) []string { return []string{"HOME=" + simDir(in.paths)} },
		ready: func(ctx context.Context, in startInput, _ int) (int, bool, string) {
			return chainReady(ctx, in.ports[0], in.req.ChainID)
		},
	}
}

// chainReady reports an Anvil on port ready once eth_chainId returns want.
// Another chain ID stops it with chain_mismatch. A failed or malformed
// answer means not ready yet.
func chainReady(ctx context.Context, port int, want uint64) (int, bool, string) {
	res, err := rpcCall(ctx, port, "eth_chainId")
	if err != nil {
		return 0, false, ""
	}
	id, err := parseChainID(res)
	if err != nil {
		return 0, false, ""
	}
	if id != want {
		return 0, false, reasonChainMismatch
	}
	return 0, true, ""
}

func simDir(p paths) string { return filepath.Join(p.Data, serviceSim) }

// simArgv starts Anvil under its Seatbelt profile on 127.0.0.1:port with no
// fork. The app forks it later through the relay.
func simArgv(p paths, port int, chainID uint64) []string {
	return []string{
		"/usr/bin/sandbox-exec", "-f", filepath.Join(p.HostContents, "Resources", "sandbox", "sim.sb"),
		"-D", "HELPERS=" + p.HostContents,
		"-D", "STATE=" + simDir(p),
		"-D", "PORT=" + strconv.Itoa(port),
		"-D", "FORK_PORT=" + strconv.Itoa(relayPort),
		filepath.Join(p.HostContents, "MacOS", "anvil"),
		"--host", "127.0.0.1",
		"--port", strconv.Itoa(port),
		"--chain-id", strconv.FormatUint(chainID, 10),
		"--silent",
	}
}

// parseChainID reads a JSON-RPC quantity: a string of 0x and hex digits with
// no leading zero.
func parseChainID(raw json.RawMessage) (uint64, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, errors.New("the chain ID is not a string")
	}
	digits, ok := strings.CutPrefix(s, "0x")
	if !ok || digits == "" || len(digits) > 16 || (len(digits) > 1 && digits[0] == '0') {
		return 0, errors.New("the chain ID is not a quantity")
	}
	return strconv.ParseUint(digits, 16, 64)
}
