//go:build darwin

package main

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestOpenLogIsOwnerOnlyAndCutPastOneMiB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "helperhost.log")
	appendLine := func(line string) {
		t.Helper()
		f, err := openLog(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(line); err != nil {
			t.Fatal(err)
		}
		st, err := f.Stat()
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("log mode %v, want 0600", st.Mode().Perm())
		}
	}
	content := func() []byte {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	appendLine("one\n")
	appendLine("two\n")
	if got := content(); string(got) != "one\ntwo\n" {
		t.Fatalf("log %q, want both lines", got)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	big := bytes.Repeat([]byte("x"), maxLogSize)
	if err := os.WriteFile(path, big, 0o644); err != nil {
		t.Fatal(err)
	}
	appendLine("kept\n")
	if got := len(content()); got != maxLogSize+len("kept\n") {
		t.Fatalf("a log of exactly 1 MiB was cut: %d bytes", got)
	}
	appendLine("new\n")
	if got := content(); string(got) != "new\n" {
		t.Fatalf("a log past 1 MiB holds %d bytes, want only the new line", len(got))
	}
	st, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o700 {
		t.Fatalf("log folder mode %v, want 0700", st.Mode().Perm())
	}
}

func TestSignalStopsEveryServiceThenExits(t *testing.T) {
	sup := &fakeSupervisor{}
	sigs := make(chan os.Signal, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		stopOnSignal(sigs, sup, func(code int) { sup.record(fmt.Sprintf("exit(%d)", code)) })
	}()
	time.Sleep(20 * time.Millisecond)
	if got := sup.calls(); len(got) != 0 {
		t.Fatalf("calls before a signal: %q", got)
	}
	sigs <- syscall.SIGTERM
	select {
	case <-done:
	case <-time.After(waitLimit):
		t.Fatal("no exit after SIGTERM")
	}
	if got := sup.calls(); !slices.Equal(got, []string{"stopAll", "exit(0)"}) {
		t.Fatalf("calls %q, want stopAll and then exit(0)", got)
	}
}

// TestEveryArgvPathIsAbsolute builds the argv of every service the host runs
// and checks that it starts sandbox-exec with the service's own profile and
// that every path in it is absolute.
func TestEveryArgvPathIsAbsolute(t *testing.T) {
	specs := allSpecs()
	if got := slices.Sorted(maps.Keys(specs)); !slices.Equal(got, []string{serviceDetector, serviceDocreader, serviceHelios, serviceLocalnet, serviceSim, serviceTor}) {
		t.Fatalf("allSpecs runs %q", got)
	}
	p := paths{
		MainContents: "/A/AccessLayer.app/Contents",
		HostContents: testHostContents,
		Data:         "/H/Library/Application Support/AccessLayer Helpers",
	}
	samples := map[string]applyRequest{
		serviceTor:       {Service: serviceTor, On: true},
		serviceSim:       {Service: serviceSim, On: true, ChainID: chainSepolia},
		serviceLocalnet:  {Service: serviceLocalnet, On: true, Port: 40001},
		serviceDetector:  {Service: serviceDetector, On: true, DetectorKey: keyOf(strings.Repeat("d", 64))},
		serviceDocreader: {Service: serviceDocreader, On: true, DocreaderKey: keyOf(strings.Repeat("e", 64))},
		serviceHelios: {Service: serviceHelios, On: true, ExecToken: strings.Repeat("e", 32), BeaconToken: strings.Repeat("b", 32),
			Checkpoint: "0x" + strings.Repeat("c", 64)},
	}
	for name, spec := range specs {
		req, ok := samples[name]
		if !ok {
			t.Fatalf("no sample apply for %s", name)
		}
		in := startInput{paths: p, req: req, ports: []int{40001, 40002, 40003}[:spec.ports], hostPID: 4242}
		argv, err := spec.argv(in)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(argv) < 3 || argv[0] != "/usr/bin/sandbox-exec" || argv[1] != "-f" ||
			argv[2] != testHostContents+"/Resources/sandbox/"+name+".sb" {
			t.Errorf("%s: argv starts %q, want sandbox-exec with its own profile", name, argv[:min(3, len(argv))])
		}
		program := spec.program(p)
		if !filepath.IsAbs(program) || !slices.Contains(argv, program) {
			t.Errorf("%s: program %q is not absolute or not in argv", name, program)
		}
		var env []string
		if spec.env != nil {
			env = spec.env(in)
		}
		for _, arg := range append(argv, env...) {
			v := arg
			if k, val, ok := strings.Cut(arg, "="); ok && k != "" && k == strings.ToUpper(k) {
				v = val
			}
			if strings.Contains(v, "/") && !strings.HasPrefix(v, "/") {
				t.Errorf("%s: %q holds a relative path", name, arg)
			}
		}
	}
}

// The host takes the socket lock before it checks the app's seal, so an
// extra host exits at the lock without hashing the whole app. It still checks
// the seal and reads the cdhash before it serves any socket.
func TestHostStartLocksBeforeTheSealAndChecksBeforeTheSocket(t *testing.T) {
	failAt := func(step string) (hostStart, *[]string) {
		var calls []string
		fail := errors.New("planted failure")
		errAt := func(name string) error {
			calls = append(calls, name)
			if name == step {
				return fail
			}
			return nil
		}
		return hostStart{
			lock: func() (*os.File, error) { return nil, errAt("lock") },
			seal: func() error { return errAt("seal") },
			cdhash: func() ([]byte, error) {
				if err := errAt("cdhash"); err != nil {
					return nil, err
				}
				return []byte{1}, nil
			},
			orphans: func() { _ = errAt("orphans") },
			listen: func(*os.File) (net.Listener, error) {
				if err := errAt("listen"); err != nil {
					return nil, err
				}
				return nil, nil
			},
		}, &calls
	}
	for _, tc := range []struct {
		failAt string
		want   []string
	}{
		{"", []string{"lock", "seal", "cdhash", "orphans", "listen"}},
		{"lock", []string{"lock"}},
		{"seal", []string{"lock", "seal"}},
		{"cdhash", []string{"lock", "seal", "cdhash"}},
	} {
		h, calls := failAt(tc.failAt)
		_, want, err := h.run()
		if (err != nil) != (tc.failAt != "") {
			t.Errorf("fail at %q: err %v", tc.failAt, err)
		}
		if tc.failAt == "" && !bytes.Equal(want, []byte{1}) {
			t.Errorf("cdhash %x, want 01", want)
		}
		if !slices.Equal(*calls, tc.want) {
			t.Errorf("fail at %q: steps %v, want %v", tc.failAt, *calls, tc.want)
		}
	}
}
