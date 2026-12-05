//go:build darwin

package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// openTestAddr is a listening address that other computers cannot reach but
// that is neither 127.0.0.1 nor ::1, so the guard must report it. macOS
// configures fe80::1 on lo0, and binding it opens nothing to the network.
const openTestAddr = "[fe80::1%lo0]:0"

// TestHelperProcessListen is a child process, not a test. It listens on each
// address in AL_HELPER_LISTEN, prints "listening", then listens on
// AL_HELPER_LISTEN_LATER, if set, and prints "listening later". With
// AL_HELPER_CLOSE_LATER=1 it then closes every listener, prints "closed" and
// keeps running. With AL_HELPER_CRASH_ONCE set to a path that does not exist,
// it makes that file and exits with status 3 first.
func TestHelperProcessListen(t *testing.T) {
	addrs := os.Getenv("AL_HELPER_LISTEN")
	if addrs == "" {
		return
	}
	if flag := os.Getenv("AL_HELPER_CRASH_ONCE"); flag != "" {
		if _, err := os.Stat(flag); errors.Is(err, os.ErrNotExist) {
			_ = os.WriteFile(flag, nil, 0o600)
			os.Exit(3)
		}
	}
	var lns []net.Listener
	listen := func(addr string) {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			fmt.Println("error:", err)
			os.Exit(2)
		}
		lns = append(lns, ln)
	}
	for _, a := range strings.Split(addrs, ",") {
		listen(a)
	}
	fmt.Println("listening")
	if later := os.Getenv("AL_HELPER_LISTEN_LATER"); later != "" {
		time.Sleep(300 * time.Millisecond)
		listen(later)
		fmt.Println("listening later")
	}
	if os.Getenv("AL_HELPER_CLOSE_LATER") == "1" {
		time.Sleep(300 * time.Millisecond)
		for _, ln := range lns {
			ln.Close()
		}
		fmt.Println("closed")
	}
	time.Sleep(time.Hour)
}

func testBinary(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

// listenerSpec runs the test binary as a service that listens on the
// supervisor's first picked port and on extra, if set.
func listenerSpec(t *testing.T, extra, later string) serviceSpec {
	exe := testBinary(t)
	return serviceSpec{
		ports:   1,
		program: fixed(exe),
		argv:    argvOf(exe, "-test.run=^TestHelperProcessListen$"),
		env: func(in startInput) []string {
			addrs := []string{net.JoinHostPort("127.0.0.1", strconv.Itoa(in.ports[0]))}
			if extra != "" {
				addrs = append(addrs, extra)
			}
			env := []string{"AL_HELPER_LISTEN=" + strings.Join(addrs, ",")}
			if later != "" {
				env = append(env, "AL_HELPER_LISTEN_LATER="+later)
			}
			return env
		},
	}
}

// startListener starts the test binary listening on addrs and waits until
// it listens.
func startListener(t *testing.T, addrs ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(testBinary(t), "-test.run=^TestHelperProcessListen$")
	cmd.Env = []string{"AL_HELPER_LISTEN=" + strings.Join(addrs, ",")}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || line != "listening\n" {
		t.Fatalf("helper said %q (%v)", line, err)
	}
	return cmd
}

func TestPickPortReturnsFreeLoopbackPort(t *testing.T) {
	seen := map[int]bool{}
	for range 5 {
		port, err := pickPort()
		if err != nil {
			t.Fatal(err)
		}
		if port < 1024 || port > 65535 {
			t.Fatalf("port %d is outside 1024 to 65535", port)
		}
		ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			t.Fatalf("picked port %d is not free: %v", port, err)
		}
		ln.Close()
		seen[port] = true
	}
	if len(seen) < 2 {
		t.Fatalf("five picks gave %d distinct ports", len(seen))
	}
}

func TestOwnsListener(t *testing.T) {
	port, err := pickPort()
	if err != nil {
		t.Fatal(err)
	}
	child := startListener(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), "[::1]:0")
	pid := child.Process.Pid
	for _, tc := range []struct {
		name string
		pid  int
		port int
		want bool
	}{
		{"child on its port", pid, port, true},
		{"test process on the child's port", os.Getpid(), port, false},
		{"child on another port", pid, port + 1, false},
	} {
		got, err := ownsListener(tc.pid, tc.port)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s: ownsListener = %t, want %t", tc.name, got, tc.want)
		}
	}
	// The ::1 listener is loopback but not 127.0.0.1, so it owns no port.
	ls, err := tcpListeners(pid)
	if err != nil {
		t.Fatal(err)
	}
	var v6 netip.AddrPort
	for _, l := range ls {
		if l.Addr() == netip.IPv6Loopback() {
			v6 = l
		}
	}
	if !v6.IsValid() {
		t.Fatalf("listeners %v, want one on ::1", ls)
	}
	if got, err := ownsListener(pid, int(v6.Port())); err != nil || got {
		t.Fatalf("ownsListener on the ::1 port = %t (%v), want false", got, err)
	}
	if _, err := ownsListener(999999, port); err == nil {
		t.Fatal("ownsListener of a missing process gave no error")
	}
}

func TestOpenListeners(t *testing.T) {
	child := startListener(t, "127.0.0.1:0", "[::1]:0", openTestAddr)
	open, err := openListeners(child.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 || open[0].Addr().IsLoopback() || !open[0].Addr().Is6() {
		t.Fatalf("open listeners %v, want only the fe80::1 one", open)
	}
	loopOnly := startListener(t, "127.0.0.1:0", "[::1]:0")
	if open, err := openListeners(loopOnly.Process.Pid); err != nil || len(open) != 0 {
		t.Fatalf("open listeners of a loopback-only process: %v (%v)", open, err)
	}
}

func TestReadyOnlyAfterOwnershipCheck(t *testing.T) {
	var held []net.Listener
	t.Cleanup(func() {
		for _, ln := range held {
			ln.Close()
		}
	})
	spec := command("/bin/sleep", "60")
	spec.ports = 1
	// The test process, not the child, takes the picked port.
	spec.files = func(in startInput) error {
		ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(in.ports[0])))
		if err != nil {
			return err
		}
		held = append(held, ln)
		return nil
	}
	spec.ready = func(context.Context, startInput, int) (int, bool, string) { return 0, true, "" }
	s, clk := newTestSupervisor(t, map[string]serviceSpec{serviceSim: spec})
	s.readyDeadline = 300 * time.Millisecond
	applyOn(t, s, serviceSim, chainLocal)
	pid := pidOf(t, s, serviceSim)
	deadline := time.Now().Add(250 * time.Millisecond)
	for time.Now().Before(deadline) {
		if st, _ := statusOf(s, serviceSim); st.State == stateReady || st.Addr != "" {
			t.Fatalf("ready while another process owns the port: %+v", st)
		}
		time.Sleep(5 * time.Millisecond)
	}
	st := waitStatus(t, s, serviceSim, inState(stateStopped))
	if st.Reason != reasonPortNotOwned || st.Addr != "" || st.Restarts != 0 {
		t.Fatalf("%+v, want stopped with port_not_owned and no address", st)
	}
	groupGone(t, pid)
	if p := clk.pending(); len(p) != 0 {
		t.Fatalf("a restart was scheduled: %v", p)
	}
}

func TestReadyServiceReportsItsLoopbackAddress(t *testing.T) {
	s, _ := newTestSupervisor(t, map[string]serviceSpec{serviceSim: listenerSpec(t, "", "")})
	applyOn(t, s, serviceSim, chainLocal)
	st := waitStatus(t, s, serviceSim, inState(stateReady))
	s.mu.Lock()
	ports := s.services[serviceSim].run.ports
	s.mu.Unlock()
	if len(ports) != 1 || st.Addr != "127.0.0.1:"+strconv.Itoa(ports[0]) {
		t.Fatalf("ready with address %q, ports %v", st.Addr, ports)
	}
	if owned, err := ownsListener(pidOf(t, s, serviceSim), ports[0]); err != nil || !owned {
		t.Fatalf("the child does not own %d: %v", ports[0], err)
	}
}

func TestSpecPortsAreDistinct(t *testing.T) {
	spec := command("/bin/sleep", "60")
	spec.ports = 3
	got := make(chan []int, 1)
	spec.files = func(in startInput) error {
		got <- slices.Clone(in.ports)
		return nil
	}
	s, _ := newTestSupervisor(t, map[string]serviceSpec{serviceTor: spec})
	if err := s.apply(applyRequest{Service: serviceTor, On: true}); err != nil {
		t.Fatal(err)
	}
	ports := <-got
	if len(ports) != 3 || ports[0] == ports[1] || ports[1] == ports[2] || ports[0] == ports[2] {
		t.Fatalf("ports %v, want three distinct ports", ports)
	}
}

func TestOpenListenerGuardStopsService(t *testing.T) {
	for _, tc := range []struct {
		name, extra, later string
	}{
		{"while starting", openTestAddr, ""},
		{"after ready", "", openTestAddr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, clk := newTestSupervisor(t, map[string]serviceSpec{serviceSim: listenerSpec(t, tc.extra, tc.later)})
			s.guardEvery = 100 * time.Millisecond
			applyOn(t, s, serviceSim, chainLocal)
			pid := pidOf(t, s, serviceSim)
			if tc.later != "" {
				waitStatus(t, s, serviceSim, inState(stateReady))
			}
			st := waitStatus(t, s, serviceSim, inState(stateStopped))
			if st.Reason != reasonOpenListener || st.Restarts != 0 || st.Addr != "" {
				t.Fatalf("%+v, want stopped with open_listener, no restart and no address", st)
			}
			groupGone(t, pid)
			time.Sleep(50 * time.Millisecond)
			if p := clk.pending(); len(p) != 0 {
				t.Fatalf("a restart was scheduled: %v", p)
			}
		})
	}
}

// Seatbelt cannot refuse a bind on 0.0.0.0, so the host checks the address at
// every poll, not only at the slower guard check.
func TestOpenListenerCaughtBetweenGuardChecks(t *testing.T) {
	s, clk := newTestSupervisor(t, map[string]serviceSpec{serviceSim: listenerSpec(t, "", openTestAddr)})
	s.guardEvery = time.Hour
	applyOn(t, s, serviceSim, chainLocal)
	pid := pidOf(t, s, serviceSim)
	waitStatus(t, s, serviceSim, inState(stateReady))
	st := waitStatus(t, s, serviceSim, inState(stateStopped))
	if st.Reason != reasonOpenListener || st.Restarts != 0 || st.Addr != "" {
		t.Fatalf("%+v, want stopped with open_listener, no restart and no address", st)
	}
	groupGone(t, pid)
	if p := clk.pending(); len(p) != 0 {
		t.Fatalf("a restart was scheduled: %v", p)
	}
}

// A ready service that closes its listener and keeps running could let
// another process take its port, and a health check would then ask that
// process. The host checks ownership at each guard check, and stops the
// service with no restart.
func TestReadyServiceThatLosesItsPortStops(t *testing.T) {
	spec := listenerSpec(t, "", "")
	env := spec.env
	spec.env = func(in startInput) []string { return append(env(in), "AL_HELPER_CLOSE_LATER=1") }
	s, clk := newTestSupervisor(t, map[string]serviceSpec{serviceSim: spec})
	s.guardEvery = 50 * time.Millisecond
	applyOn(t, s, serviceSim, chainLocal)
	pid := pidOf(t, s, serviceSim)
	waitStatus(t, s, serviceSim, inState(stateReady))
	st := waitStatus(t, s, serviceSim, inState(stateStopped))
	if st.Reason != reasonPortNotOwned || st.Restarts != 0 || st.Addr != "" {
		t.Fatalf("%+v, want stopped with port_not_owned, no restart and no address", st)
	}
	groupGone(t, pid)
	time.Sleep(50 * time.Millisecond)
	if p := clk.pending(); len(p) != 0 {
		t.Fatalf("a restart was scheduled: %v", p)
	}
}
