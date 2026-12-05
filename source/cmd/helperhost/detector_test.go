//go:build darwin

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDetectorArgv(t *testing.T) {
	p := paths{
		MainContents: "/A/AccessLayer.app/Contents",
		HostContents: testHostContents,
		Data:         "/H/Library/Application Support/AccessLayer Helpers",
	}
	bundle := "/A/AccessLayer.app/Contents/Resources/detector"
	want := []string{
		"/usr/bin/sandbox-exec", "-f", testHostContents + "/Resources/sandbox/detector.sb",
		"-D", "BUNDLE=" + bundle,
		"-D", "STATE=/H/Library/Application Support/AccessLayer Helpers/detector",
		"-D", "PORT=40001",
		bundle + "/python/bin/python3", "-I", "-B", bundle + "/server.py",
		"--model", bundle + "/model",
		"--port", "40001", "--key-fd", "3", "--device", "auto",
	}
	if got := detectorArgv(p, 40001); !slices.Equal(got, want) {
		t.Fatalf("argv:\n%q\nwant:\n%q", got, want)
	}
	spec := detectorSpec()
	key := detectorTestKey(1)
	in := startInput{paths: p, ports: []int{40002}, req: applyRequest{Service: serviceDetector, On: true, DetectorKey: keyOf(key)}}
	argv, err := spec.argv(in)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(argv, detectorArgv(p, 40002)) {
		t.Fatalf("spec argv %q", argv)
	}
	wantEnv := []string{
		"HOME=/H/Library/Application Support/AccessLayer Helpers/detector",
		"HF_HUB_OFFLINE=1",
		"TRANSFORMERS_OFFLINE=1",
	}
	if env := spec.env(in); !slices.Equal(env, wantEnv) {
		t.Fatalf("env %q, want %q", env, wantEnv)
	}
	if spec.ports != 1 || spec.program(p) != bundle+"/python/bin/python3" || spec.readyLine != "accesslayer-detector ready" {
		t.Fatalf("ports %d, program %q, ready line %q", spec.ports, spec.program(p), spec.readyLine)
	}
	// The model loads after the port is bound and the manifest is checked,
	// so the detector gets longer than the host default to come up.
	if spec.readyDeadline <= readyDeadline {
		t.Fatalf("detector deadline %v, want longer than the default %v", spec.readyDeadline, readyDeadline)
	}
	for _, s := range append(argv, spec.env(in)...) {
		if strings.Contains(s, key[:16]) || strings.Contains(s, key[48:]) {
			t.Fatalf("argv or env holds part of the key: %q", s)
		}
	}
	data, err := spec.fd3(in)
	if err != nil || string(data) != key+"\n" {
		t.Fatalf("fd 3 gets %d bytes (%v), want the key and a newline", len(data), err)
	}
	if _, err := spec.fd3(startInput{paths: p, req: applyRequest{Service: serviceDetector, On: true}}); err == nil {
		t.Fatal("fd 3 data without a key")
	}
	for code, reason := range map[int]string{0: "", 1: "", 2: reasonBadSettings, 3: reasonStartFailed, 4: ""} {
		if got := spec.exitReason(code); got != reason {
			t.Errorf("exit %d: reason %q, want %q", code, got, reason)
		}
	}
}

// detectorTestKey is a synthetic key from a fixed seed (team rule 3).
func detectorTestKey(seed uint64) string {
	return syntheticHex(rand.New(rand.NewPCG(20261127, 100+seed)), 64)
}

// TestHelperProcessFakeDetector is a child process, not a test.
// AL_FAKE_DETECTOR holds a port, a mode and a file. It reads its key from
// file descriptor 3 up to end of file, prints the key's SHA-256, listens on
// 127.0.0.1:port and prints the ready line once the file exists. Modes:
// "ok", "nearmiss" (prints lines that are not the ready line first),
// "noline" (never prints the ready line), "exit2" and "exit3" (fail like
// server.py, with a traceback that holds a path on stderr).
func TestHelperProcessFakeDetector(t *testing.T) {
	spec := os.Getenv("AL_FAKE_DETECTOR")
	if spec == "" {
		return
	}
	fields := strings.SplitN(spec, ",", 3)
	port, mode, flag := fields[0], fields[1], fields[2]
	switch mode {
	case "exit2":
		fmt.Fprintln(os.Stderr, "File descriptor 3 must hold one line of 64 lowercase hex characters.")
		os.Exit(2)
	case "exit3":
		fmt.Fprintln(os.Stderr, "Traceback (most recent call last):")
		fmt.Fprintln(os.Stderr, `  File "/Users/someone/AccessLayer.app/Contents/Resources/detector/server.py", line 151, in load_model`)
		fmt.Fprintln(os.Stderr, "Detector model failed to load: tagger.")
		os.Exit(3)
	}
	key, err := io.ReadAll(io.LimitReader(os.NewFile(3, "key"), 128))
	if err != nil {
		fmt.Println("fd3 error:", err)
		os.Exit(4)
	}
	sum := sha256.Sum256(bytes.TrimSuffix(key, []byte("\n")))
	fmt.Printf("key-sha256 %x newline %t\n", sum, bytes.HasSuffix(key, []byte("\n")))
	fmt.Println("fd3 eof")
	ln, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		fmt.Println("error:", err)
		os.Exit(5)
	}
	if mode == "nearmiss" {
		fmt.Println("accesslayer-detector ready!")
		fmt.Println(" accesslayer-detector ready")
		// The host reads 4096 bytes at a time, so the tail of this line
		// arrives on its own.
		fmt.Println(strings.Repeat("x", 4096) + "accesslayer-detector ready")
	}
	if mode != "noline" {
		for {
			if _, err := os.Stat(flag); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		fmt.Println("accesslayer-detector ready")
		fmt.Println("after-ready")
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		c.Close()
	}
}

// fakeDetector is detectorSpec running the test binary in mode, with the
// ready line allowed once the returned file exists.
func fakeDetector(t *testing.T, mode string) (serviceSpec, string) {
	exe := testBinary(t)
	flag := filepath.Join(t.TempDir(), "ready")
	spec := detectorSpec()
	spec.program = fixed(exe)
	spec.argv = argvOf(exe, "-test.run=^TestHelperProcessFakeDetector$")
	spec.env = func(in startInput) []string {
		return []string{"AL_FAKE_DETECTOR=" + strconv.Itoa(in.ports[0]) + "," + mode + "," + flag}
	}
	return spec, flag
}

func allowReady(t *testing.T, flag string) {
	t.Helper()
	if err := os.WriteFile(flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func detectorOn(t *testing.T, s *supervisor, key string) {
	t.Helper()
	if err := s.apply(applyRequest{Service: serviceDetector, On: true, DetectorKey: keyOf(key)}); err != nil {
		t.Fatal(err)
	}
}

func TestDetectorKeyReachesChildOnFD3(t *testing.T) {
	spec, flag := fakeDetector(t, "ok")
	allowReady(t, flag)
	s, _ := newTestSupervisor(t, map[string]serviceSpec{serviceDetector: spec})
	key := detectorTestKey(2)
	detectorOn(t, s, key)
	waitStatus(t, s, serviceDetector, inState(stateReady))
	sum := sha256.Sum256([]byte(key))
	// The child read up to end of file, so the host wrote the key and a
	// newline and then closed its end of the pipe.
	waitLog(t, s, serviceDetector, fmt.Sprintf("key-sha256 %x newline true\nfd3 eof\n", sum))
}

// keyIn reports whether b holds the key or a quarter of it.
func keyIn(b []byte, key string) bool {
	for _, part := range []string{key, key[:16], key[16:32], key[32:48], key[48:]} {
		if bytes.Contains(b, []byte(part)) {
			return true
		}
	}
	return false
}

// filesHolding returns the files under root, changed at or after since and
// at most 1 MiB, that hold the key.
func filesHolding(root string, since time.Time, key string) []string {
	var hits []string
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.ModTime().Before(since) || info.Size() > 1<<20 {
			return nil
		}
		if b, err := os.ReadFile(path); err == nil && keyIn(b, key) {
			hits = append(hits, path)
		}
		return nil
	})
	return hits
}

func TestDetectorKeyNeverOnDisk(t *testing.T) {
	var hostLog safeBuffer
	prev := log.Writer()
	log.SetOutput(&hostLog)
	t.Cleanup(func() { log.SetOutput(prev) })

	since := time.Now().Add(-time.Second)
	spec, flag := fakeDetector(t, "ok")
	allowReady(t, flag)
	s, _ := newTestSupervisor(t, map[string]serviceSpec{serviceDetector: spec})
	key := detectorTestKey(3)
	detectorOn(t, s, key)
	waitStatus(t, s, serviceDetector, inState(stateReady))
	pid := pidOf(t, s, serviceDetector)
	waitLog(t, s, serviceDetector, "after-ready")

	for _, root := range []string{s.paths.Data, os.TempDir()} {
		if hits := filesHolding(root, since, key); len(hits) > 0 {
			t.Fatalf("files hold the key: %q", hits)
		}
	}
	// ps -E prints the command line and then the environment.
	out, err := exec.Command("/bin/ps", "-wwE", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "AL_FAKE_DETECTOR=") {
		t.Fatalf("ps did not show the environment: %q", out)
	}
	if keyIn(out, key) {
		t.Fatal("the child's command line or environment holds the key")
	}
	s.stopAll()
	if keyIn([]byte(hostLog.String()), key) {
		t.Fatal("the host log holds the key")
	}
	if b, err := json.Marshal(s.snapshot()); err != nil || keyIn(b, key) {
		t.Fatalf("the snapshot holds the key (%v)", err)
	}
}

// The detector is ready only after the exact ready line on stdout, and only
// while it owns its port. Stdout after that line goes to the log.
func TestDetectorReadyOnlyAfterReadyLine(t *testing.T) {
	spec, flag := fakeDetector(t, "nearmiss")
	s, _ := newTestSupervisor(t, map[string]serviceSpec{serviceDetector: spec})
	detectorOn(t, s, detectorTestKey(4))
	waitFor(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		r := s.services[serviceDetector].run
		return r != nil && ownsPorts(r)
	})
	waitLog(t, s, serviceDetector, strings.Repeat("x", 4096)+"accesslayer-detector ready\n")
	time.Sleep(100 * time.Millisecond)
	if st, _ := statusOf(s, serviceDetector); st.State != stateStarting || st.Addr != "" {
		t.Fatalf("before the ready line: %+v, want starting", st)
	}

	allowReady(t, flag)
	st := waitStatus(t, s, serviceDetector, inState(stateReady))
	s.mu.Lock()
	port := s.services[serviceDetector].run.ports[0]
	s.mu.Unlock()
	if st.Addr != "127.0.0.1:"+strconv.Itoa(port) {
		t.Fatalf("ready: %+v", st)
	}
	waitLog(t, s, serviceDetector, "accesslayer-detector ready\nafter-ready\n")
}

// A detector that exits 3 (model refused or not loaded) or 2 (key refused)
// stops with a fixed reason and no restart. Its stderr, which can hold a
// traceback with install paths, reaches only its log.
func TestDetectorFailureReportsFixedReason(t *testing.T) {
	var hostLog safeBuffer
	prev := log.Writer()
	log.SetOutput(&hostLog)
	t.Cleanup(func() { log.SetOutput(prev) })

	for _, tc := range []struct{ mode, reason string }{
		{"exit3", reasonStartFailed},
		{"exit2", reasonBadSettings},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			spec, _ := fakeDetector(t, tc.mode)
			s, clk := newTestSupervisor(t, map[string]serviceSpec{serviceDetector: spec})
			detectorOn(t, s, detectorTestKey(5))
			st := waitStatus(t, s, serviceDetector, inState(stateStopped))
			if st != (serviceStatus{Service: serviceDetector, State: stateStopped, Reason: tc.reason}) {
				t.Fatalf("%+v, want stopped with %s and nothing else", st, tc.reason)
			}
			time.Sleep(50 * time.Millisecond)
			if p := clk.pending(); len(p) != 0 {
				t.Fatalf("a restart was scheduled: %v", p)
			}
			if tc.mode == "exit3" {
				waitLog(t, s, serviceDetector, "Detector model failed to load: tagger.")
			}
			b, _ := json.Marshal(s.snapshot())
			for _, text := range []string{"Traceback", "someone", "server.py", "tagger", "File descriptor"} {
				if strings.Contains(string(b), text) || strings.Contains(hostLog.String(), text) {
					t.Fatalf("detector stderr reached the snapshot or the host log: %q", text)
				}
			}
		})
	}
}

// A detector that owns its port but prints no ready line within its
// deadline stops with start_failed. The deadline is the spec's own.
func TestDetectorReadyDeadline(t *testing.T) {
	spec, _ := fakeDetector(t, "noline")
	spec.readyDeadline = 300 * time.Millisecond
	s, clk := newTestSupervisor(t, map[string]serviceSpec{serviceDetector: spec})
	s.readyDeadline = time.Hour
	detectorOn(t, s, detectorTestKey(6))
	pid := pidOf(t, s, serviceDetector)
	st := waitStatus(t, s, serviceDetector, inState(stateStopped))
	if st.Reason != reasonStartFailed || st.Restarts != 0 {
		t.Fatalf("%+v, want stopped with start_failed", st)
	}
	groupGone(t, pid)
	if p := clk.pending(); len(p) != 0 {
		t.Fatalf("a restart was scheduled: %v", p)
	}
}

// A spec's deadline also bounds port ownership, in place of the host
// default.
func TestSpecDeadlineBoundsPortOwnership(t *testing.T) {
	spec := command("/bin/sleep", "60")
	spec.ports = 1
	spec.readyDeadline = 300 * time.Millisecond
	s, _ := newTestSupervisor(t, map[string]serviceSpec{serviceSim: spec})
	s.readyDeadline = time.Hour
	applyOn(t, s, serviceSim, chainLocal)
	st := waitStatus(t, s, serviceSim, inState(stateStopped))
	if st.Reason != reasonPortNotOwned {
		t.Fatalf("%+v, want stopped with port_not_owned", st)
	}
}

// The fake detector logs the key's SHA-256, which must not match the key
// search of TestDetectorKeyNeverOnDisk.
func TestDetectorKeyHashIsNotTheKey(t *testing.T) {
	key := detectorTestKey(3)
	sum := sha256.Sum256([]byte(key))
	if keyIn([]byte(hex.EncodeToString(sum[:])), key) {
		t.Fatal("the key's SHA-256 holds part of the key")
	}
}
