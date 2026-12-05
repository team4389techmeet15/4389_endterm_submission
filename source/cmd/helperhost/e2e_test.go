//go:build darwin

package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The end-to-end tests run the pinned service binaries from the build cache
// (cmd/desktop/helpers/binaries.lock, fetched by
// scripts/fetch-helper-binaries.sh) under their real Seatbelt profiles. They
// run only with AL_HELPER_E2E=1, so the default suite needs no binary, and
// they make no network connection.

// e2ePaths lays out a helper host bundle and a data folder, both with spaces
// in their paths as in the real install, and copies the sandbox profiles in.
func e2ePaths(t *testing.T) paths {
	t.Helper()
	if os.Getenv("AL_HELPER_E2E") != "1" {
		t.Skip("set AL_HELPER_E2E=1 to run the bundled binaries")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := paths{
		MainContents: filepath.Join(root, "AccessLayer.app", "Contents"),
		HostContents: filepath.Join(root, "AccessLayer.app", "Contents", "Helpers", "AccessLayer Helpers.app", "Contents"),
		Data:         filepath.Join(root, "Application Support", "AccessLayer Helpers"),
	}
	for _, d := range []string{filepath.Join(p.HostContents, "MacOS"), filepath.Join(p.HostContents, "Resources", "sandbox")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	profiles, err := filepath.Glob(filepath.Join("..", "desktop", "helpers", "sandbox", "*.sb"))
	if err != nil || len(profiles) == 0 {
		t.Fatalf("no sandbox profiles: %v", err)
	}
	for _, src := range profiles {
		copyFile(t, src, filepath.Join(p.HostContents, "Resources", "sandbox", filepath.Base(src)))
	}
	return p
}

// extractPinned extracts members of the pinned archive name into dst after it
// checks the archive's SHA-256 against binaries.lock.
func extractPinned(t *testing.T, name, dst string, members ...string) {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "desktop", "helpers", "binaries.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var link, sum string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Split(sc.Text(), "\t")
		if len(fields) == 5 && fields[0] == name {
			link, sum = fields[2], fields[3]
		}
	}
	if link == "" {
		t.Fatalf("no %s row in binaries.lock", name)
	}
	cache := os.Getenv("AL_BUILD_CACHE")
	if cache == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		cache = filepath.Join(home, "Library", "Caches", "accesslayer-build")
	}
	// The fetch script names the file after its URL, percent-decoded.
	file, err := url.PathUnescape(path.Base(link))
	if err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(cache, sum, file)
	a, err := os.Open(archive)
	if err != nil {
		t.Fatalf("%s is not in the build cache (run scripts/fetch-helper-binaries.sh): %v", name, err)
	}
	h := sha256.New()
	_, err = io.Copy(h, a)
	a.Close()
	if err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sum {
		t.Fatalf("%s: SHA-256 %s, want %s", name, got, sum)
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("/usr/bin/tar", append([]string{"-xzf", archive, "-C", dst}, members...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("extract %s: %v\n%s", name, err, out)
	}
}

// adhocSign signs a binary ad hoc, as the app build signs each bundled binary.
func adhocSign(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command("/usr/bin/codesign", "--force", "--sign", "-", path).CombinedOutput(); err != nil {
		t.Fatalf("codesign %s: %v\n%s", filepath.Base(path), err, out)
	}
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func moveInto(t *testing.T, src, dst string) {
	t.Helper()
	if err := os.Rename(src, dst); err != nil {
		t.Fatal(err)
	}
}

// installTor puts the pinned tor, its libevent and the GeoIP files where the
// app build puts them.
func installTor(t *testing.T, p paths) {
	t.Helper()
	tmp := t.TempDir()
	extractPinned(t, "tor", tmp, "tor/tor", "tor/libevent-2.1.7.dylib", "data/geoip", "data/geoip6")
	macOS := filepath.Join(p.HostContents, "MacOS")
	moveInto(t, filepath.Join(tmp, "tor", "tor"), filepath.Join(macOS, "tor"))
	moveInto(t, filepath.Join(tmp, "tor", "libevent-2.1.7.dylib"), filepath.Join(macOS, "libevent-2.1.7.dylib"))
	res := filepath.Join(p.HostContents, "Resources", "tor")
	if err := os.MkdirAll(res, 0o755); err != nil {
		t.Fatal(err)
	}
	moveInto(t, filepath.Join(tmp, "data", "geoip"), filepath.Join(res, "geoip"))
	moveInto(t, filepath.Join(tmp, "data", "geoip6"), filepath.Join(res, "geoip6"))
	// The upstream tor's linker signature does not match its pages, so macOS
	// kills it until it is signed again.
	adhocSign(t, filepath.Join(macOS, "libevent-2.1.7.dylib"))
	adhocSign(t, filepath.Join(macOS, "tor"))
}

func e2eSupervisor(t *testing.T, p paths, specs map[string]serviceSpec) *supervisor {
	t.Helper()
	s := newSupervisor(p, specs, &fakeClock{})
	s.pollEvery = 50 * time.Millisecond
	t.Cleanup(s.stopAll)
	return s
}

// currentProcess waits until name runs and owns every picked port.
func currentProcess(t *testing.T, s *supervisor, name string, limit time.Duration) *process {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		r := s.services[name].run
		s.mu.Unlock()
		if r != nil && ownsPorts(r) {
			return r
		}
		time.Sleep(50 * time.Millisecond)
	}
	st, _ := statusOf(s, name)
	b, _ := os.ReadFile(filepath.Join(s.paths.Data, "logs", name+".log"))
	t.Fatalf("%s did not come up: %+v\nlog:\n%s", name, st, b)
	return nil
}

// offlineTor removes the rule that lets Tor reach relays from the test copy
// of its profile, so the kernel refuses every connection Tor tries.
// DisableNetwork would not do: with it, Tor opens no SOCKS listener.
func offlineTor(t *testing.T, p paths) {
	t.Helper()
	const relays = "(allow network-outbound (remote tcp \"*:*\"))\n"
	profile := filepath.Join(p.HostContents, "Resources", "sandbox", "tor.sb")
	b, err := os.ReadFile(profile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(b), relays) != 1 {
		t.Fatalf("tor.sb does not hold the relay rule once:\n%s", b)
	}
	if err := os.WriteFile(profile, []byte(strings.Replace(string(b), relays, "", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestTorEndToEnd(t *testing.T) {
	p := e2ePaths(t)
	installTor(t, p)
	offlineTor(t, p)
	s := e2eSupervisor(t, p, map[string]serviceSpec{serviceTor: torSpec()})
	if err := s.apply(applyRequest{Service: serviceTor, On: true}); err != nil {
		t.Fatal(err)
	}
	r := currentProcess(t, s, serviceTor, 30*time.Second)

	// sandbox-exec ran tor in the same process, so the PID record and the
	// orphan check see the bundled binary.
	exe, err := filepath.EvalSymlinks(filepath.Join(p.HostContents, "MacOS", "tor"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := pidPath(r.pid); err != nil || got != exe {
		t.Fatalf("process %d runs %q (%v), want %s", r.pid, got, err, exe)
	}
	if open, err := openListeners(r.pid); err != nil || len(open) != 0 {
		t.Fatalf("open listeners %v (%v)", open, err)
	}
	var progress int
	waitFor(t, func() bool {
		progress, err = torBootstrap(context.Background(), r.ports[1], p.Data, torCookiePath)
		return err == nil
	})
	if progress == 100 {
		t.Fatal("bootstrap reached 100 with every connection refused")
	}
	st, _ := statusOf(s, serviceTor)
	if st.State != stateStarting || st.Addr != "" {
		t.Fatalf("status %+v, want starting with no address before 100", st)
	}
	logText, _ := os.ReadFile(filepath.Join(p.Data, "logs", "tor.log"))
	for _, want := range []string{"Opened Socks listener", "Opened Control listener"} {
		if !strings.Contains(string(logText), want) {
			t.Errorf("tor log lacks %q:\n%s", want, logText)
		}
	}

	s.stopAll()
	groupGone(t, r.pid)
	if _, err := os.Stat(filepath.Join(p.Data, "run", "tor.pid")); !os.IsNotExist(err) {
		t.Fatalf("the PID record outlived the process: %v", err)
	}
}

// Tor exits by itself when the process named in __OwningControllerProcess
// ends, inside its sandbox.
func TestTorExitsWithItsOwner(t *testing.T) {
	p := e2ePaths(t)
	installTor(t, p)
	offlineTor(t, p)
	owner := startSleep(t, true)
	spec := torSpec()
	spec.files = func(in startInput) error {
		_, _, err := writeTorrc(filepath.Join(in.paths.Data, serviceTor), in.paths.HostContents, in.ports[0], in.ports[1], owner.cmd.Process.Pid)
		return err
	}
	s := e2eSupervisor(t, p, map[string]serviceSpec{serviceTor: spec})
	if err := s.apply(applyRequest{Service: serviceTor, On: true}); err != nil {
		t.Fatal(err)
	}
	r := currentProcess(t, s, serviceTor, 30*time.Second)
	owner.cmd.Process.Kill()
	<-owner.exited
	select {
	case <-r.done:
	case <-time.After(45 * time.Second):
		t.Fatal("tor still runs 45 s after its owner exited")
	}
	logText, _ := os.ReadFile(filepath.Join(p.Data, "logs", "tor.log"))
	if !strings.Contains(string(logText), "vanished") {
		t.Logf("tor log:\n%s", logText)
	}
}

// installAnvil puts the pinned anvil where the app build puts it.
func installAnvil(t *testing.T, p paths) {
	t.Helper()
	tmp := t.TempDir()
	extractPinned(t, "foundry", tmp, "anvil")
	dst := filepath.Join(p.HostContents, "MacOS", "anvil")
	moveInto(t, filepath.Join(tmp, "anvil"), dst)
	adhocSign(t, dst)
}

// The simulator runs the pinned anvil under sim.sb on the requested chain ID,
// and a new chain ID starts a new process.
func TestSimEndToEnd(t *testing.T) {
	p := e2ePaths(t)
	installAnvil(t, p)
	s := e2eSupervisor(t, p, map[string]serviceSpec{serviceSim: simSpec()})
	exe, err := filepath.EvalSymlinks(filepath.Join(p.HostContents, "MacOS", "anvil"))
	if err != nil {
		t.Fatal(err)
	}
	var pids []int
	for _, tc := range []struct {
		chain uint64
		hex   string
	}{{chainLocal, `"0x7a69"`}, {chainSepolia, `"0xaa36a7"`}} {
		// apply sets starting at once, so the next ready is the new process.
		applyOn(t, s, serviceSim, tc.chain)
		st := waitStatus(t, s, serviceSim, inState(stateReady))
		r := currentProcess(t, s, serviceSim, 60*time.Second)
		if st.Addr != "127.0.0.1:"+strconv.Itoa(r.ports[0]) {
			t.Fatalf("chain %d: %+v", tc.chain, st)
		}
		res, err := rpcCall(context.Background(), r.ports[0], "eth_chainId")
		if err != nil || string(res) != tc.hex {
			t.Fatalf("chain %d: eth_chainId %s (%v), want %s", tc.chain, res, err, tc.hex)
		}
		if got, err := pidPath(r.pid); err != nil || got != exe {
			t.Fatalf("process %d runs %q (%v), want %s", r.pid, got, err, exe)
		}
		if open, err := openListeners(r.pid); err != nil || len(open) != 0 {
			t.Fatalf("open listeners %v (%v)", open, err)
		}
		pids = append(pids, r.pid)
	}
	groupGone(t, pids[0])
	s.stopAll()
	groupGone(t, pids[1])
	// anvil wrote nothing outside its own folder and the logs.
	entries, err := os.ReadDir(p.Data)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{"logs", "run", "sim"}) {
		t.Fatalf("data folder holds %q", names)
	}
}

// installHelios puts the pinned helios where the app build puts it.
func installHelios(t *testing.T, p paths) {
	t.Helper()
	tmp := t.TempDir()
	extractPinned(t, "helios", tmp, "helios")
	dst := filepath.Join(p.HostContents, "MacOS", "helios")
	moveInto(t, filepath.Join(tmp, "helios"), dst)
	adhocSign(t, dst)
}

// heliosRelay stands in for the app's relay on 127.0.0.1:0. It hands each
// request path to the test, holds the request until the test answers, and
// then fails it as the relay fails an upstream read.
type heliosRelay struct {
	port     int
	requests chan string
	release  chan struct{}
}

func startHeliosRelay(t *testing.T) *heliosRelay {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &heliosRelay{port: ln.Addr().(*net.TCPAddr).Port, requests: make(chan string, 16), release: make(chan struct{}, 16)}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.requests <- req.Method + " " + req.URL.RequestURI()
		select {
		case <-r.release:
		case <-req.Context().Done():
		}
		http.Error(w, "upstream read failed", http.StatusBadGateway)
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return r
}

func (r *heliosRelay) next(t *testing.T) string {
	t.Helper()
	select {
	case got := <-r.requests:
		return got
	case <-time.After(30 * time.Second):
		t.Fatal("helios sent no request to the relay")
		return ""
	}
}

// heliosE2ESpec is heliosSpec with the relay on relay instead of 42872,
// which a test may not bind.
func heliosE2ESpec(relay int) serviceSpec {
	spec := heliosSpec()
	argv := spec.argv
	spec.argv = func(in startInput) ([]string, error) {
		a, err := argv(in)
		for i := range a {
			if a[i] == "RELAY_PORT="+strconv.Itoa(relayPort) {
				a[i] = "RELAY_PORT=" + strconv.Itoa(relay)
			}
		}
		return a, err
	}
	spec.files = func(in startInput) error {
		if err := ownerOnlyDir(filepath.Join(heliosDir(in.paths), "data")); err != nil {
			return err
		}
		_, err := writeHeliosConfigFor(heliosHome(in.paths), relay, in.req.ExecToken, in.req.BeaconToken)
		return err
	}
	return spec
}

// The pinned helios runs under helios.sb, reads its relay sessions from
// helios.toml in its own home folder, starts from the checkpoint the app
// sent, and after that from its cached checkpoint. Its command line holds
// no session token. The relay stand-in fails every read, so nothing leaves
// this Mac.
func TestHeliosEndToEnd(t *testing.T) {
	p := e2ePaths(t)
	installHelios(t, p)
	relay := startHeliosRelay(t)
	s := e2eSupervisor(t, p, map[string]serviceSpec{serviceHelios: heliosE2ESpec(relay.port)})

	execToken, beaconToken := heliosTokens(30)
	checkpoint := syntheticCheckpoint(130)
	if err := s.apply(applyRequest{Service: serviceHelios, On: true, ExecToken: execToken, BeaconToken: beaconToken, Checkpoint: checkpoint}); err != nil {
		t.Fatal(err)
	}
	got := relay.next(t)
	if want := "GET /b/" + beaconToken + "/eth/v1/beacon/light_client/bootstrap/" + checkpoint; got != want {
		t.Fatalf("first request %q, want %q", got, want)
	}
	r := currentProcess(t, s, serviceHelios, 30*time.Second)
	exe, err := filepath.EvalSymlinks(filepath.Join(p.HostContents, "MacOS", "helios"))
	if err != nil {
		t.Fatal(err)
	}
	if path, err := pidPath(r.pid); err != nil || path != exe {
		t.Fatalf("process %d runs %q (%v), want %s", r.pid, path, err, exe)
	}
	cmdline, err := exec.Command("/bin/ps", "-ww", "-o", "command=", "-p", strconv.Itoa(r.pid)).Output()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cmdline), "--checkpoint "+checkpoint) {
		t.Fatalf("command line %q lacks the checkpoint", cmdline)
	}
	for _, token := range []string{execToken, beaconToken} {
		if strings.Contains(string(cmdline), token[:16]) || strings.Contains(string(cmdline), token[16:]) {
			t.Fatalf("command line %q holds a session token", cmdline)
		}
	}
	if open, err := openListeners(r.pid); err != nil || len(open) != 0 {
		t.Fatalf("open listeners %v (%v)", open, err)
	}
	relay.release <- struct{}{}
	s.stopAll()
	groupGone(t, r.pid)

	// A cached checkpoint wins over none sent.
	cached := make([]byte, heliosCheckpointSize)
	for i := range cached {
		cached[i] = byte(0xa0 + i)
	}
	if err := os.WriteFile(filepath.Join(p.Data, serviceHelios, "data", "checkpoint"), cached, 0o644); err != nil {
		t.Fatal(err)
	}
	s = e2eSupervisor(t, p, map[string]serviceSpec{serviceHelios: heliosE2ESpec(relay.port)})
	exec2, beacon2 := heliosTokens(31)
	if err := s.apply(applyRequest{Service: serviceHelios, On: true, ExecToken: exec2, BeaconToken: beacon2}); err != nil {
		t.Fatal(err)
	}
	got = relay.next(t)
	if want := "GET /b/" + beacon2 + "/eth/v1/beacon/light_client/bootstrap/0x" + hex.EncodeToString(cached); got != want {
		t.Fatalf("first request with a cache %q, want %q", got, want)
	}
	if st, _ := statusOf(s, serviceHelios); !st.CheckpointCached {
		t.Fatalf("status %+v, want the checkpoint cached", st)
	}
	relay.release <- struct{}{}
	s.stopAll()

	// Helios wrote nothing outside its own folder and the logs.
	entries, err := os.ReadDir(p.Data)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{"helios", "logs", "run"}) {
		t.Fatalf("data folder holds %q", names)
	}
}

// anvilCall sends one JSON-RPC request whose result may be null, as for
// anvil_setBalance.
func anvilCall(t *testing.T, port int, method string, params ...any) {
	t.Helper()
	if _, err := rpcCall(context.Background(), port, method, params...); err != nil && !strings.HasSuffix(err.Error(), "no result") {
		t.Fatalf("%s: %v", method, err)
	}
}

// The local test network runs the pinned anvil under localnet.sb on chain
// 31337. It keeps its state across a stop and a start on the saved port,
// and a reset deletes it.
func TestLocalnetEndToEnd(t *testing.T) {
	p := e2ePaths(t)
	installAnvil(t, p)
	s := e2eSupervisor(t, p, map[string]serviceSpec{serviceLocalnet: localnetSpec()})
	const account = "0x00000000000000000000000000000000000000aa"
	balance := func(port int) string {
		t.Helper()
		res, err := rpcCall(context.Background(), port, "eth_getBalance", account, "latest")
		if err != nil {
			t.Fatal(err)
		}
		return string(res)
	}
	up := func(port int, reset, fork bool) *process {
		t.Helper()
		if err := s.apply(applyRequest{Service: serviceLocalnet, On: true, Port: port, ResetState: reset, ForkMode: fork}); err != nil {
			t.Fatal(err)
		}
		waitStatus(t, s, serviceLocalnet, inState(stateReady))
		r := currentProcess(t, s, serviceLocalnet, 60*time.Second)
		res, err := rpcCall(context.Background(), r.ports[0], "eth_chainId")
		if err != nil || string(res) != `"0x7a69"` {
			t.Fatalf("eth_chainId %s (%v), want 0x7a69", res, err)
		}
		if open, err := openListeners(r.pid); err != nil || len(open) != 0 {
			t.Fatalf("open listeners %v (%v)", open, err)
		}
		return r
	}

	// No saved port: the host picks one, and the app saves it.
	r := up(0, false, false)
	port := r.ports[0]
	anvilCall(t, port, "anvil_setBalance", account, "0x1234")
	if got := balance(port); got != `"0x1234"` {
		t.Fatalf("balance %s", got)
	}

	// The saved port: a new process on the same port, with the state that
	// anvil wrote at its exit.
	r2 := up(port, false, false)
	groupGone(t, r.pid)
	if r2.ports[0] != port || r2.pid == r.pid {
		t.Fatalf("process %d on port %d, want a new process on %d", r2.pid, r2.ports[0], port)
	}
	if got := balance(port); got != `"0x1234"` {
		t.Fatalf("balance after a restart %s, want the saved state", got)
	}
	if _, err := os.Stat(filepath.Join(p.Data, serviceLocalnet, "state.json")); err != nil {
		t.Fatalf("no state file: %v", err)
	}

	// Fork mode starts empty before the app sends anvil_reset. Returning to
	// plain mode restores the plain state even after writes in fork mode.
	forkRun := up(port, false, true)
	groupGone(t, r2.pid)
	if got := balance(port); got != `"0x0"` {
		t.Fatalf("balance before the fork reset %s, want 0x0", got)
	}
	anvilCall(t, port, "anvil_setBalance", account, "0x5678")
	plainRun := up(port, false, false)
	groupGone(t, forkRun.pid)
	if got := balance(port); got != `"0x1234"` {
		t.Fatalf("balance after leaving fork mode %s, want the plain state", got)
	}

	// A reset starts from an empty chain on the same port.
	r3 := up(port, true, false)
	groupGone(t, plainRun.pid)
	if got := balance(r3.ports[0]); got != `"0x0"` {
		t.Fatalf("balance after a reset %s, want 0x0", got)
	}
	s.stopAll()
	groupGone(t, r3.pid)

	// anvil wrote nothing outside its own folder and the logs.
	entries, err := os.ReadDir(p.Data)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{"localnet", "logs", "run"}) {
		t.Fatalf("data folder holds %q", names)
	}
}

// installDetector puts the pinned Python, scripts/detector/server.py, its
// policy and its manifest where the app build puts them, with an empty model
// folder. The model itself is not in the build cache.
func installDetector(t *testing.T, p paths) string {
	t.Helper()
	bundle := detectorBundle(p)
	extractPinned(t, "python", bundle, "python")
	for _, name := range []string{"server.py", "policy.txt", "model-manifest.json"} {
		copyFile(t, filepath.Join("..", "..", "scripts", "detector", name), filepath.Join(bundle, name))
	}
	if err := os.MkdirAll(filepath.Join(bundle, "model"), 0o755); err != nil {
		t.Fatal(err)
	}
	return bundle
}

// fakeServerPy stands in for server.py: it reads the key as server.py does,
// listens on its port, logs the key's SHA-256 on stderr and prints the ready
// line.
const fakeServerPy = `import argparse, hashlib, http.server, os, re, sys
ap = argparse.ArgumentParser()
ap.add_argument('--model'); ap.add_argument('--port', type=int); ap.add_argument('--key-fd', type=int); ap.add_argument('--device')
args = ap.parse_args()
with os.fdopen(args.key_fd, 'rb') as f:
    data = f.readline(65)
if not re.fullmatch(rb'[0-9a-f]{64}\n', data):
    sys.exit(2)
srv = http.server.HTTPServer(('127.0.0.1', args.port), http.server.BaseHTTPRequestHandler)
print('key-sha256', hashlib.sha256(data[:64]).hexdigest(), file=sys.stderr, flush=True)
print('accesslayer-detector ready', flush=True)
srv.serve_forever()
`

// The detector runs the pinned Python under detector.sb with its key on file
// descriptor 3. The real server.py refuses the empty model folder and exits
// 3, which stops it with start_failed and no restart. A stand-in server.py
// gets the key, listens and prints the ready line, and the host reports it
// ready.
func TestDetectorEndToEnd(t *testing.T) {
	p := e2ePaths(t)
	bundle := installDetector(t, p)
	var hostLog safeBuffer
	prev := log.Writer()
	log.SetOutput(&hostLog)
	t.Cleanup(func() { log.SetOutput(prev) })

	s := e2eSupervisor(t, p, map[string]serviceSpec{serviceDetector: detectorSpec()})
	key := detectorTestKey(40)
	detectorOn(t, s, key)
	st := waitStatus(t, s, serviceDetector, inState(stateStopped))
	if st != (serviceStatus{Service: serviceDetector, State: stateStopped, Reason: reasonStartFailed}) {
		t.Fatalf("real server.py with no model: %+v, want stopped with start_failed", st)
	}
	logText := waitLog(t, s, serviceDetector, "Detector model refused: missing model file")
	if strings.Contains(hostLog.String(), "missing model file") {
		t.Fatal("detector stderr reached the host log")
	}

	if err := os.WriteFile(filepath.Join(bundle, "server.py"), []byte(fakeServerPy), 0o644); err != nil {
		t.Fatal(err)
	}
	s.stopAll()
	s = e2eSupervisor(t, p, map[string]serviceSpec{serviceDetector: detectorSpec()})
	key2 := detectorTestKey(41)
	detectorOn(t, s, key2)
	st = waitStatus(t, s, serviceDetector, inState(stateReady))
	r := currentProcess(t, s, serviceDetector, 60*time.Second)
	if st.Addr != "127.0.0.1:"+strconv.Itoa(r.ports[0]) {
		t.Fatalf("ready: %+v", st)
	}
	sum := sha256.Sum256([]byte(key2))
	logText = waitLog(t, s, serviceDetector, "key-sha256 "+hex.EncodeToString(sum[:]))
	if !strings.Contains(logText, "accesslayer-detector ready\n") {
		t.Fatalf("the ready line is not in the log:\n%s", logText)
	}
	exe, err := filepath.EvalSymlinks(filepath.Join(bundle, "python", "bin", "python3"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := pidPath(r.pid); err != nil || got != exe {
		t.Fatalf("process %d runs %q (%v), want %s", r.pid, got, err, exe)
	}
	if open, err := openListeners(r.pid); err != nil || len(open) != 0 {
		t.Fatalf("open listeners %v (%v)", open, err)
	}
	s.stopAll()
	groupGone(t, r.pid)
	for _, k := range []string{key, key2} {
		if hits := filesHolding(p.Data, time.Time{}, k); len(hits) > 0 {
			t.Fatalf("files hold a key: %q", hits)
		}
	}
	entries, err := os.ReadDir(p.Data)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{"detector", "logs", "run"}) {
		t.Fatalf("data folder holds %q", names)
	}
}
