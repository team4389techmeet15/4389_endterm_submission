//go:build darwin

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// heliosTokens returns two synthetic session tokens from a fixed seed.
func heliosTokens(seed uint64) (execToken, beaconToken string) {
	rng := rand.New(rand.NewPCG(20261127, seed))
	return syntheticHex(rng, 32), syntheticHex(rng, 32)
}

func syntheticCheckpoint(seed uint64) string {
	return "0x" + syntheticHex(rand.New(rand.NewPCG(20261127, seed)), 64)
}

func TestHeliosConfigFile(t *testing.T) {
	home := filepath.Join(t.TempDir(), "Application Support", "AccessLayer Helpers", "helios", "home")
	execToken, beaconToken := heliosTokens(17)
	path, err := writeHeliosConfig(home, execToken, beaconToken)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(home, ".helios", "helios.toml"); path != want {
		t.Fatalf("path %q, want %q", path, want)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "[sepolia]\n" +
		`execution_rpc = "http://127.0.0.1:42872/h/` + execToken + "\"\n" +
		`consensus_rpc = "http://127.0.0.1:42872/b/` + beaconToken + "\"\n"
	if string(got) != want {
		t.Fatalf("helios.toml:\n%s\nwant:\n%s", got, want)
	}
	for p, mode := range map[string]os.FileMode{path: 0o600, home: 0o700, filepath.Join(home, ".helios"): 0o700} {
		st, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != mode {
			t.Errorf("%s mode %v, want %v", filepath.Base(p), st.Mode().Perm(), mode)
		}
	}

	// A new start writes the new tokens over the old file.
	exec2, beacon2 := heliosTokens(18)
	if _, err := writeHeliosConfig(home, exec2, beacon2); err != nil {
		t.Fatal(err)
	}
	got, _ = os.ReadFile(path)
	if strings.Contains(string(got), execToken) || !strings.Contains(string(got), exec2) || !strings.Contains(string(got), beacon2) {
		t.Fatalf("rewritten helios.toml:\n%s", got)
	}

	// The tokens go into TOML strings, so anything but 32 lowercase hex
	// digits is refused.
	for _, bad := range []string{"", strings.Repeat("A", 32), exec2[:31], exec2 + "0", `0123456789abcdef0123456789abcde"`} {
		if _, err := writeHeliosConfig(home, bad, beacon2); err == nil {
			t.Errorf("execToken %q accepted", bad)
		}
		if _, err := writeHeliosConfig(home, exec2, bad); err == nil {
			t.Errorf("beaconToken %q accepted", bad)
		}
	}
}

func TestHeliosArgv(t *testing.T) {
	p := paths{HostContents: testHostContents, Data: "/H/Library/Application Support/AccessLayer Helpers"}
	checkpoint := syntheticCheckpoint(1)
	base := []string{
		"/usr/bin/sandbox-exec", "-f", testHostContents + "/Resources/sandbox/helios.sb",
		"-D", "HELPERS=" + testHostContents,
		"-D", "STATE=/H/Library/Application Support/AccessLayer Helpers/helios",
		"-D", "PORT=40001",
		"-D", "RELAY_PORT=42872",
		testHostContents + "/MacOS/helios",
		"ethereum", "--network", "sepolia",
		"--rpc-bind-ip", "127.0.0.1", "--rpc-port", "40001",
		"--data-dir", "/H/Library/Application Support/AccessLayer Helpers/helios/data",
	}
	if got, want := heliosArgv(p, 40001, checkpoint, false), append(slices.Clone(base), "--checkpoint", checkpoint); !slices.Equal(got, want) {
		t.Fatalf("argv without a cached checkpoint:\n%q\nwant:\n%q", got, want)
	}
	if got := heliosArgv(p, 40001, checkpoint, true); !slices.Equal(got, base) {
		t.Fatalf("argv with a cached checkpoint:\n%q\nwant:\n%q", got, base)
	}
}

// heliosData lays out a data folder, with a cached checkpoint of size bytes
// when size is not negative.
func heliosData(t *testing.T, size int) paths {
	t.Helper()
	data, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := paths{HostContents: testHostContents, Data: data}
	if size >= 0 {
		dir := filepath.Join(data, serviceHelios, "data")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "checkpoint"), make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

func TestHeliosArgvHasNoTokensOrFallback(t *testing.T) {
	execToken, beaconToken := heliosTokens(19)
	checkpoint := syntheticCheckpoint(2)
	spec := heliosSpec()
	for _, tc := range []struct {
		name       string
		cache      int
		checkpoint string
		want       bool // --checkpoint in argv
		refused    bool
	}{
		{"no cache, checkpoint sent", -1, checkpoint, true, false},
		{"cache, checkpoint sent", 32, checkpoint, false, false},
		{"cache, no checkpoint", 32, "", false, false},
		// Ruling 21: without a cached or a checked checkpoint, Helios would
		// start from its built-in one, which is too old.
		{"no cache, no checkpoint", -1, "", false, true},
		// Helios ignores a cache file that is not 32 bytes and falls back to
		// its built-in checkpoint (helios 0.12.1 ethereum/src/database.rs),
		// so such a file is no cache.
		{"short cache, no checkpoint", 31, "", false, true},
		{"short cache, checkpoint sent", 31, checkpoint, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := heliosData(t, tc.cache)
			in := startInput{paths: p, ports: []int{40001}, req: applyRequest{
				Service: serviceHelios, On: true, ExecToken: execToken, BeaconToken: beaconToken, Checkpoint: tc.checkpoint,
			}}
			argv, err := spec.argv(in)
			if tc.refused {
				if err == nil {
					t.Fatalf("argv %q, want a refusal", argv)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			all := strings.Join(append(argv, spec.env(in)...), "\x00")
			for _, token := range []string{execToken, beaconToken} {
				for _, part := range []string{token[:16], token[16:]} {
					if strings.Contains(all, part) {
						t.Fatalf("argv or env holds part of a session token: %q", argv)
					}
				}
			}
			if slices.Contains(argv, "--load-external-fallback") || slices.Contains(argv, "-l") || slices.Contains(argv, "--fallback") {
				t.Fatalf("argv %q asks for an external fallback", argv)
			}
			i := slices.Index(argv, "--checkpoint")
			if got := i >= 0; got != tc.want {
				t.Fatalf("--checkpoint in argv: %t, want %t (%q)", got, tc.want, argv)
			}
			if tc.want && (i+1 >= len(argv) || argv[i+1] != checkpoint) {
				t.Fatalf("argv %q, want --checkpoint %s", argv, checkpoint)
			}
		})
	}
}

func TestHeliosEnvHome(t *testing.T) {
	p := paths{HostContents: testHostContents, Data: "/H/Library/Application Support/AccessLayer Helpers"}
	spec := heliosSpec()
	in := startInput{paths: p, ports: []int{40001}}
	if env := spec.env(in); !slices.Equal(env, []string{"HOME=/H/Library/Application Support/AccessLayer Helpers/helios/home"}) {
		t.Fatalf("env %q", env)
	}
	if spec.ports != 1 || spec.program(p) != testHostContents+"/MacOS/helios" {
		t.Fatalf("ports %d, program %q", spec.ports, spec.program(p))
	}
}

func TestHeliosCheckpointCached(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cache int
		want  bool
	}{
		{"no file", -1, false},
		{"empty", 0, false},
		{"31 bytes", 31, false},
		{"32 bytes", 32, true},
		{"33 bytes", 33, false},
	} {
		if got := heliosCheckpointCached(heliosData(t, tc.cache)); got != tc.want {
			t.Errorf("%s: cached %t, want %t", tc.name, got, tc.want)
		}
	}
	// A link is no cache: Helios would read the file it points to.
	p := heliosData(t, -1)
	target := filepath.Join(p.Data, "elsewhere")
	if err := os.WriteFile(target, make([]byte, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(p.Data, serviceHelios, "data")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "checkpoint")); err != nil {
		t.Fatal(err)
	}
	if heliosCheckpointCached(p) {
		t.Error("a linked checkpoint file counts as a cache")
	}
}

// The host refuses to start Helios with neither a cached nor a checked
// checkpoint (ruling 21), and starts no process.
func TestHeliosRefusesStartWithoutCheckedCheckpoint(t *testing.T) {
	spec := heliosSpec()
	spec.program = fixed("/bin/sleep")
	s, clk := newTestSupervisor(t, map[string]serviceSpec{serviceHelios: spec})
	execToken, beaconToken := heliosTokens(20)
	if err := s.apply(applyRequest{Service: serviceHelios, On: true, ExecToken: execToken, BeaconToken: beaconToken}); err != nil {
		t.Fatal(err)
	}
	st := waitStatus(t, s, serviceHelios, inState(stateStopped))
	if st.Reason != reasonBadSettings || st.Addr != "" || st.CheckpointCached {
		t.Fatalf("%+v, want stopped with bad_settings", st)
	}
	s.mu.Lock()
	r := s.services[serviceHelios].run
	s.mu.Unlock()
	if r != nil || len(clk.pending()) != 0 {
		t.Fatal("a process runs or a restart waits after the refusal")
	}
	if _, err := os.Stat(filepath.Join(s.paths.Data, serviceHelios, "home", ".helios", "helios.toml")); !os.IsNotExist(err) {
		t.Fatalf("the refused start wrote helios.toml: %v", err)
	}
}

// TestHelperProcessFakeHelios is a child process, not a test.
// AL_FAKE_HELIOS holds a port and a file. It answers eth_blockNumber on
// 127.0.0.1 while the file holds "sync", and like Helios answers "out of
// sync" otherwise.
func TestHelperProcessFakeHelios(t *testing.T) {
	spec := os.Getenv("AL_FAKE_HELIOS")
	if spec == "" {
		return
	}
	port, flag, _ := strings.Cut(spec, ",")
	ln, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		fmt.Println("error:", err)
		os.Exit(2)
	}
	http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		body, _ := io.ReadAll(r.Body)
		if json.Unmarshal(body, &req) != nil || req.Method != "eth_blockNumber" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		if b, _ := os.ReadFile(flag); string(b) == "sync" {
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0xba7a5c"}`)
			return
		}
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"error":{"code":1,"message":"out of sync: 95 seconds behind"}}`)
	}))
}

// TestHeliosBehindNeverRestarts runs a fake Helios. It is ready only once
// eth_blockNumber answers. A failed check after ready shows it as starting
// with reason behind and no address, and a passing check makes it ready
// again. Being behind never stops it, however long it lasts: only a crash
// starts the restart policy (lead ruling, chunk Z).
func TestHeliosBehindNeverRestarts(t *testing.T) {
	flag := filepath.Join(t.TempDir(), "sync")
	setFlag := func(v string) {
		t.Helper()
		if err := os.WriteFile(flag, []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	setFlag("behind")
	exe := testBinary(t)
	spec := heliosSpec()
	spec.program = fixed(exe)
	spec.argv = argvOf(exe, "-test.run=^TestHelperProcessFakeHelios$")
	spec.files = nil
	spec.env = func(in startInput) []string {
		return []string{"AL_FAKE_HELIOS=" + strconv.Itoa(in.ports[0]) + "," + flag}
	}
	s, clk := newTestSupervisor(t, map[string]serviceSpec{serviceHelios: spec})
	s.guardEvery = 30 * time.Millisecond
	execToken, beaconToken := heliosTokens(21)
	if err := s.apply(applyRequest{Service: serviceHelios, On: true, ExecToken: execToken, BeaconToken: beaconToken, Checkpoint: syntheticCheckpoint(3)}); err != nil {
		t.Fatal(err)
	}
	first := pidOf(t, s, serviceHelios)
	waitFor(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		r := s.services[serviceHelios].run
		return r != nil && ownsPorts(r)
	})
	time.Sleep(100 * time.Millisecond)
	if st, _ := statusOf(s, serviceHelios); st.State != stateStarting || st.Addr != "" {
		t.Fatalf("ready before eth_blockNumber answers: %+v", st)
	}

	setFlag("sync")
	st := waitStatus(t, s, serviceHelios, inState(stateReady))
	s.mu.Lock()
	port := s.services[serviceHelios].run.ports[0]
	s.mu.Unlock()
	if st.Addr != "127.0.0.1:"+strconv.Itoa(port) || st.Reason != "" {
		t.Fatalf("ready: %+v", st)
	}

	// Behind for 40 guard checks: still the same process, starting with no
	// address, and no restart waits.
	setFlag("behind")
	st = waitStatus(t, s, serviceHelios, func(st serviceStatus) bool { return st.Reason == reasonBehind })
	if st.State != stateStarting || st.Addr != "" || st.Restarts != 0 {
		t.Fatalf("behind: %+v, want starting with no address", st)
	}
	time.Sleep(40 * s.guardEvery)
	st, _ = statusOf(s, serviceHelios)
	if st.State != stateStarting || st.Reason != reasonBehind || st.Restarts != 0 || pidOf(t, s, serviceHelios) != first || len(clk.pending()) != 0 {
		t.Fatalf("behind for 40 checks: %+v, pending restarts %v; want the first process, still behind", st, clk.pending())
	}
	setFlag("sync")
	st = waitStatus(t, s, serviceHelios, inState(stateReady))
	if st.Reason != "" || st.Addr == "" || pidOf(t, s, serviceHelios) != first {
		t.Fatalf("caught up: %+v", st)
	}

	// A crash still starts the restart policy after 1 s.
	if err := syscall.Kill(-first, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	groupGone(t, first)
	st = waitStatus(t, s, serviceHelios, func(st serviceStatus) bool { return st.Reason == reasonExited })
	if st.State != stateStarting || st.Restarts != 0 || st.Addr != "" {
		t.Fatalf("after the crash: %+v", st)
	}
	clk.fire(t, time.Second)
	st = waitStatus(t, s, serviceHelios, inState(stateReady))
	if st.Restarts != 1 || pidOf(t, s, serviceHelios) == first {
		t.Fatalf("after the restart: %+v", st)
	}
}

// Helios can write in its home folder. A link where the host writes
// helios.toml, with both tokens, is refused, and the folder it points to
// gets no file and keeps its mode.
func TestHeliosConfigRefusesLinkedFolders(t *testing.T) {
	execToken, beaconToken := heliosTokens(19)
	for _, linked := range []string{"home", ".helios"} {
		t.Run(linked, func(t *testing.T) {
			base := t.TempDir()
			outside := filepath.Join(base, "user-folder")
			if err := os.Mkdir(outside, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(outside, 0o755); err != nil {
				t.Fatal(err)
			}
			home := filepath.Join(base, "home")
			link := home
			if linked == ".helios" {
				if err := os.Mkdir(home, 0o700); err != nil {
					t.Fatal(err)
				}
				link = filepath.Join(home, ".helios")
			}
			if err := os.Symlink(outside, link); err != nil {
				t.Fatal(err)
			}
			if _, err := writeHeliosConfig(home, execToken, beaconToken); err == nil {
				t.Fatal("no error")
			}
			st, err := os.Stat(outside)
			if err != nil {
				t.Fatal(err)
			}
			if st.Mode().Perm() != 0o755 {
				t.Fatalf("the linked folder has mode %v, want 0755", st.Mode().Perm())
			}
			if entries, _ := os.ReadDir(outside); len(entries) != 0 {
				t.Fatalf("the linked folder holds %d files", len(entries))
			}
		})
	}
}
