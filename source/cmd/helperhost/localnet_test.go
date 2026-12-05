//go:build darwin

package main

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestLocalnetArgv(t *testing.T) {
	p := paths{HostContents: testHostContents, Data: "/H/Library/Application Support/AccessLayer Helpers"}
	want := []string{
		"/usr/bin/sandbox-exec", "-f", testHostContents + "/Resources/sandbox/localnet.sb",
		"-D", "HELPERS=" + testHostContents,
		"-D", "STATE=/H/Library/Application Support/AccessLayer Helpers/localnet",
		"-D", "PORT=40001",
		testHostContents + "/MacOS/anvil",
		"--host", "127.0.0.1", "--port", "40001", "--chain-id", "31337",
		"--state", "/H/Library/Application Support/AccessLayer Helpers/localnet/state.json",
		// A crash or a KILL after the stop grace loses at most 30 s of state (lead ruling).
		"--state-interval", "30",
		"--silent",
	}
	if got := localnetArgv(p, 40001, false); !slices.Equal(got, want) {
		t.Fatalf("argv:\n%q\nwant:\n%q", got, want)
	}
	spec := localnetSpec()
	in := startInput{paths: p, req: applyRequest{Service: serviceLocalnet, On: true, Port: 40002}, ports: []int{40002}}
	argv, err := spec.argv(in)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(argv, localnetArgv(p, 40002, false)) {
		t.Fatalf("spec argv %q", argv)
	}
	// Anvil's own arguments hold no fork flag (-f is --fork-url there).
	for _, arg := range argv[slices.Index(argv, spec.program(p))+1:] {
		if slices.Contains([]string{"-f", "--fork-url", "--rpc-url", "--fork-block-number"}, arg) {
			t.Fatalf("argv %q forks", argv)
		}
	}
	if env := spec.env(in); !slices.Equal(env, []string{"HOME=/H/Library/Application Support/AccessLayer Helpers/localnet"}) {
		t.Fatalf("env %q", env)
	}
	if spec.ports != 1 || spec.program(p) != testHostContents+"/MacOS/anvil" {
		t.Fatalf("ports %d, program %q", spec.ports, spec.program(p))
	}
	if got := spec.savedPort(applyRequest{Service: serviceLocalnet, On: true, Port: 40003}); got != 40003 {
		t.Fatalf("saved port %d, want 40003", got)
	}
}

func TestLocalnetForkArgvHasNoURL(t *testing.T) {
	p := paths{HostContents: testHostContents, Data: t.TempDir()}
	spec := localnetSpec()
	in := startInput{
		paths: p, ports: []int{40001}, applied: true,
		req: applyRequest{Service: serviceLocalnet, On: true, ResetState: true, ForkMode: true},
	}
	argv, err := spec.argv(in)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"/usr/bin/sandbox-exec", "-f", testHostContents + "/Resources/sandbox/localnet-fork.sb",
		"-D", "HELPERS=" + testHostContents,
		"-D", "STATE=" + localnetDir(p),
		"-D", "PORT=40001",
		testHostContents + "/MacOS/anvil",
		"--host", "127.0.0.1", "--port", "40001", "--chain-id", "31337", "--silent",
	}
	if !slices.Equal(argv, want) || strings.Contains(strings.Join(argv, " "), "http") {
		t.Errorf("argv:\n%q\nwant:\n%q", argv, want)
	}
	if err := os.MkdirAll(localnetDir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localnetState(p), []byte("plain state"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := spec.files(in); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(localnetState(p)); err != nil || string(got) != "plain state" {
		t.Fatalf("plain state after fork apply = %q, %v", got, err)
	}
}

// fakeLocalnetSpec runs the test binary as a fake Anvil that answers
// eth_chainId with 31337.
func fakeLocalnetSpec(t *testing.T) serviceSpec {
	exe := testBinary(t)
	spec := localnetSpec()
	spec.program = fixed(exe)
	spec.argv = argvOf(exe, "-test.run=^TestHelperProcessFakeAnvil$")
	spec.env = func(in startInput) []string {
		return []string{"AL_FAKE_ANVIL=" + strconv.Itoa(in.ports[0]) + ",0x7a69"}
	}
	return spec
}

// freeLoopbackPort returns a port that nothing listens on now.
func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	port, err := pickPort()
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func localnetOn(t *testing.T, s *supervisor, port int, reset bool) {
	t.Helper()
	if err := s.apply(applyRequest{Service: serviceLocalnet, On: true, Port: port, ResetState: reset}); err != nil {
		t.Fatal(err)
	}
}

// The local test network runs on the port the app saved, after a restart
// that the app asks for and after a crash, because MetaMask stores the
// address.
func TestLocalnetKeepsSavedPort(t *testing.T) {
	s, clk := newTestSupervisor(t, map[string]serviceSpec{serviceLocalnet: fakeLocalnetSpec(t)})
	port := freeLoopbackPort(t)
	addr := "127.0.0.1:" + strconv.Itoa(port)
	localnetOn(t, s, port, false)
	st := waitStatus(t, s, serviceLocalnet, inState(stateReady))
	if st.Addr != addr || st.Generation != 1 {
		t.Errorf("ready: %+v, want the saved address %s and generation 1", st, addr)
	}
	first := pidOf(t, s, serviceLocalnet)

	if err := s.restart(serviceLocalnet); err != nil {
		t.Fatal(err)
	}
	groupGone(t, first)
	st = waitStatus(t, s, serviceLocalnet, inState(stateReady))
	second := pidOf(t, s, serviceLocalnet)
	if st.Addr != addr || second == first || st.Generation != 2 {
		t.Errorf("after restart: %+v (pid %d, was %d), want generation 2", st, second, first)
	}

	if err := syscall.Kill(-second, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	st = waitStatus(t, s, serviceLocalnet, func(st serviceStatus) bool { return st.Reason == reasonExited })
	if st.Generation != 2 {
		t.Errorf("awaiting restart: generation = %d, want 2", st.Generation)
	}
	clk.fire(t, time.Second)
	st = waitStatus(t, s, serviceLocalnet, inState(stateReady))
	if st.Addr != addr || st.Restarts != 1 || st.Generation != 3 {
		t.Fatalf("after a crash: %+v, want the saved address, one restart and generation 3", st)
	}
}

// With no saved port, the host picks one and reports it, so the app can save
// it.
func TestLocalnetPicksPortWhenNoneSaved(t *testing.T) {
	s, _ := newTestSupervisor(t, map[string]serviceSpec{serviceLocalnet: fakeLocalnetSpec(t)})
	localnetOn(t, s, 0, false)
	st := waitStatus(t, s, serviceLocalnet, inState(stateReady))
	s.mu.Lock()
	port := s.services[serviceLocalnet].run.ports[0]
	s.mu.Unlock()
	if port == 0 || st.Addr != "127.0.0.1:"+strconv.Itoa(port) {
		t.Fatalf("%+v, port %d", st, port)
	}
}

// When another process holds the saved port, the host reports port_taken,
// starts nothing and never moves the port. A restart after the port is free
// starts on it.
func TestLocalnetSavedPortTakenReportsPortTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	s, clk := newTestSupervisor(t, map[string]serviceSpec{serviceLocalnet: fakeLocalnetSpec(t)})
	localnetOn(t, s, port, false)
	st := waitStatus(t, s, serviceLocalnet, inState(stateStopped))
	if st.Reason != reasonPortTaken || st.Addr != "" || st.Restarts != 0 {
		t.Fatalf("%+v, want stopped with port_taken", st)
	}
	s.mu.Lock()
	r := s.services[serviceLocalnet].run
	s.mu.Unlock()
	if r != nil || len(clk.pending()) != 0 {
		t.Fatal("a process runs or a restart waits while the port is taken")
	}

	ln.Close()
	if err := s.restart(serviceLocalnet); err != nil {
		t.Fatal(err)
	}
	st = waitStatus(t, s, serviceLocalnet, inState(stateReady))
	if st.Addr != "127.0.0.1:"+strconv.Itoa(port) {
		t.Fatalf("after the port is free: %+v, want port %d", st, port)
	}
}

// ResetState deletes the saved state once, before the first start of that
// apply. A restart, from the app or from the restart policy, keeps it.
func TestLocalnetResetDeletesState(t *testing.T) {
	s, clk := newTestSupervisor(t, map[string]serviceSpec{serviceLocalnet: fakeLocalnetSpec(t)})
	state := filepath.Join(s.paths.Data, serviceLocalnet, "state.json")
	writeState := func() {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(state), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(state, []byte(`{"block":{}}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	exists := func() bool {
		_, err := os.Lstat(state)
		return err == nil
	}
	port := freeLoopbackPort(t)

	writeState()
	localnetOn(t, s, port, false)
	waitStatus(t, s, serviceLocalnet, inState(stateReady))
	if !exists() {
		t.Fatal("a start without reset deleted the state")
	}

	localnetOn(t, s, port, true)
	waitFor(t, func() bool { return !exists() })
	waitStatus(t, s, serviceLocalnet, inState(stateReady))

	writeState()
	first := pidOf(t, s, serviceLocalnet)
	if err := s.restart(serviceLocalnet); err != nil {
		t.Fatal(err)
	}
	groupGone(t, first)
	waitStatus(t, s, serviceLocalnet, inState(stateReady))
	if !exists() {
		t.Fatal("a restart deleted the state")
	}

	second := pidOf(t, s, serviceLocalnet)
	if err := syscall.Kill(-second, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, s, serviceLocalnet, func(st serviceStatus) bool { return st.Reason == reasonExited })
	clk.fire(t, time.Second)
	waitStatus(t, s, serviceLocalnet, inState(stateReady))
	if !exists() {
		t.Fatal("an automatic restart deleted the state")
	}

	// The same apply again changes nothing, so it does not reset either.
	localnetOn(t, s, port, true)
	time.Sleep(50 * time.Millisecond)
	if !exists() {
		t.Fatal("a repeated apply deleted the state")
	}
}

// After port_taken, the reset the user approves sends port 0 (ruling 24),
// and the host starts on a new port that it picks.
func TestLocalnetResetWithNewPortAfterPortTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	s, _ := newTestSupervisor(t, map[string]serviceSpec{serviceLocalnet: fakeLocalnetSpec(t)})
	localnetOn(t, s, port, false)
	waitStatus(t, s, serviceLocalnet, func(st serviceStatus) bool { return st.Reason == reasonPortTaken })

	localnetOn(t, s, 0, true)
	st := waitStatus(t, s, serviceLocalnet, inState(stateReady))
	if st.Addr == "" || st.Addr == "127.0.0.1:"+strconv.Itoa(port) {
		t.Fatalf("%+v, want a new port", st)
	}
}
