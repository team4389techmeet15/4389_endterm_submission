//go:build darwin

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestSimArgv(t *testing.T) {
	p := paths{HostContents: testHostContents, Data: "/H/Library/Application Support/AccessLayer Helpers"}
	want := []string{
		"/usr/bin/sandbox-exec", "-f", testHostContents + "/Resources/sandbox/sim.sb",
		"-D", "HELPERS=" + testHostContents,
		"-D", "STATE=/H/Library/Application Support/AccessLayer Helpers/sim",
		"-D", "PORT=40001",
		"-D", "FORK_PORT=42872",
		testHostContents + "/MacOS/anvil",
		"--host", "127.0.0.1", "--port", "40001", "--chain-id", "11155111", "--silent",
	}
	if got := simArgv(p, 40001, 11155111); !slices.Equal(got, want) {
		t.Fatalf("argv:\n%q\nwant:\n%q", got, want)
	}
	spec := simSpec()
	in := startInput{paths: p, req: applyRequest{Service: serviceSim, On: true, ChainID: chainLocal}, ports: []int{40002}}
	argv, err := spec.argv(in)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.Index(argv, "--chain-id")
	if i < 0 || i+1 >= len(argv) || argv[i+1] != "31337" || !slices.Contains(argv, "40002") {
		t.Fatalf("spec argv %q, want --chain-id 31337 and the picked port 40002", argv)
	}
	if env := spec.env(in); !slices.Equal(env, []string{"HOME=/H/Library/Application Support/AccessLayer Helpers/sim"}) {
		t.Fatalf("env %q", env)
	}
	if spec.ports != 1 || spec.program(p) != testHostContents+"/MacOS/anvil" {
		t.Fatalf("ports %d, program %q", spec.ports, spec.program(p))
	}
}

func TestParseChainID(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want uint64
		ok   bool
	}{
		{`"0x7a69"`, 31337, true},
		{`"0xaa36a7"`, 11155111, true},
		{`"0x0"`, 0, true},
		{`"0X7a69"`, 0, false},
		{`"7a69"`, 0, false},
		{`"0x"`, 0, false},
		{`"0x07a69"`, 0, false},
		{`"0xzz"`, 0, false},
		{`"0x10000000000000000"`, 0, false},
		{`31337`, 0, false},
		{`null`, 0, false},
	} {
		got, err := parseChainID(json.RawMessage(tc.raw))
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("%s: %d, %v; want %d, ok %t", tc.raw, got, err, tc.want, tc.ok)
		}
	}
}

// TestHelperProcessFakeAnvil is a child process, not a test. AL_FAKE_ANVIL
// holds a port and a chain ID in hex. It answers eth_chainId on 127.0.0.1.
func TestHelperProcessFakeAnvil(t *testing.T) {
	spec := os.Getenv("AL_FAKE_ANVIL")
	if spec == "" {
		return
	}
	port, chain, _ := strings.Cut(spec, ",")
	ln, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		fmt.Println("error:", err)
		os.Exit(2)
	}
	fmt.Println("listening")
	http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		body, _ := io.ReadAll(r.Body)
		if json.Unmarshal(body, &req) != nil || req.Method != "eth_chainId" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":"%s"}`, chain)
	}))
}

func fakeAnvilSpec(t *testing.T, chainHex string) serviceSpec {
	exe := testBinary(t)
	spec := simSpec()
	spec.program = fixed(exe)
	spec.argv = argvOf(exe, "-test.run=^TestHelperProcessFakeAnvil$")
	spec.env = func(in startInput) []string {
		return []string{"AL_FAKE_ANVIL=" + strconv.Itoa(in.ports[0]) + "," + chainHex}
	}
	return spec
}

func TestSimReadyNeedsMatchingChainID(t *testing.T) {
	s, clk := newTestSupervisor(t, map[string]serviceSpec{serviceSim: fakeAnvilSpec(t, "0x7a69")})
	applyOn(t, s, serviceSim, chainSepolia)
	pid := pidOf(t, s, serviceSim)
	st := waitStatus(t, s, serviceSim, inState(stateStopped))
	if st.Reason != reasonChainMismatch || st.Addr != "" || st.Restarts != 0 {
		t.Fatalf("%+v, want stopped with chain_mismatch, no address and no restart", st)
	}
	groupGone(t, pid)
	if p := clk.pending(); len(p) != 0 {
		t.Fatalf("a restart was scheduled: %v", p)
	}

	// The same answer for the chain that was asked for is ready.
	applyOn(t, s, serviceSim, chainLocal)
	st = waitStatus(t, s, serviceSim, inState(stateReady))
	s.mu.Lock()
	port := s.services[serviceSim].run.ports[0]
	s.mu.Unlock()
	if st.Addr != "127.0.0.1:"+strconv.Itoa(port) || st.Reason != "" {
		t.Fatalf("%+v, want ready at port %d", st, port)
	}
}
