//go:build darwin

package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const testHostContents = "/A/AccessLayer.app/Contents/Helpers/AccessLayer Helpers.app/Contents"

func TestTorrcContents(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Application Support", "AccessLayer Helpers", "tor")
	torrc, defaults, err := writeTorrc(dir, testHostContents, 40001, 40002, 4242)
	if err != nil {
		t.Fatal(err)
	}
	if torrc != filepath.Join(dir, "torrc") || defaults != filepath.Join(dir, "torrc-defaults") {
		t.Fatalf("paths %q %q", torrc, defaults)
	}
	want := strings.Join([]string{
		"DataDirectory " + dir + "/data",
		"SocksPort 127.0.0.1:40001 IsolateSOCKSAuth",
		"ControlPort 127.0.0.1:40002",
		"CookieAuthentication 1",
		"CookieAuthFile " + dir + "/data/control_auth_cookie",
		"__OwningControllerProcess 4242",
		"ClientOnly 1",
		"GeoIPFile " + testHostContents + "/Resources/tor/geoip",
		"GeoIPv6File " + testHostContents + "/Resources/tor/geoip6",
		"Log notice stdout",
	}, "\n") + "\n"
	got, err := os.ReadFile(torrc)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("torrc:\n%s\nwant:\n%s", got, want)
	}
	for path, mode := range map[string]os.FileMode{torrc: 0o600, defaults: 0o600, dir: 0o700, filepath.Join(dir, "data"): 0o700} {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != mode {
			t.Errorf("%s mode %v, want %v", filepath.Base(path), st.Mode().Perm(), mode)
		}
	}
	if st, _ := os.Stat(defaults); st.Size() != 0 {
		t.Fatalf("defaults file has %d bytes, want 0", st.Size())
	}

	// A new start writes the new ports over the old file.
	if _, _, err := writeTorrc(dir, testHostContents, 40011, 40012, 4242); err != nil {
		t.Fatal(err)
	}
	got, _ = os.ReadFile(torrc)
	if !strings.Contains(string(got), "SocksPort 127.0.0.1:40011 IsolateSOCKSAuth\nControlPort 127.0.0.1:40012\n") {
		t.Fatalf("rewritten torrc:\n%s", got)
	}
}

func TestTorrcRefusesPathsItCannotWrite(t *testing.T) {
	base := t.TempDir()
	for _, tc := range []struct{ name, dir, host string }{
		{"comment mark", filepath.Join(base, "a#b", "tor"), testHostContents},
		{"newline", filepath.Join(base, "a\nControlPort 9051", "tor"), testHostContents},
		{"quote", filepath.Join(base, `a"b`, "tor"), testHostContents},
		{"backslash", filepath.Join(base, `a\b`, "tor"), testHostContents},
		{"host newline", filepath.Join(base, "ok", "tor"), "/A\nSocksPort 0.0.0.0:9050/Contents"},
		{"relative", "tor", testHostContents},
		{"relative host", filepath.Join(base, "ok2", "tor"), "Contents"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := writeTorrc(tc.dir, tc.host, 40001, 40002, 4242); err == nil {
				t.Fatal("no error")
			}
			if _, err := os.Stat(filepath.Join(tc.dir, "torrc")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a torrc was written: %v", err)
			}
		})
	}
}

func TestTorArgv(t *testing.T) {
	p := paths{HostContents: testHostContents, Data: "/H/Library/Application Support/AccessLayer Helpers"}
	got := torArgv(p, p.Data+"/tor/torrc", p.Data+"/tor/torrc-defaults", 40001, 40002)
	want := []string{
		"/usr/bin/sandbox-exec", "-f", testHostContents + "/Resources/sandbox/tor.sb",
		"-D", "HELPERS=" + testHostContents,
		"-D", "STATE=/H/Library/Application Support/AccessLayer Helpers/tor",
		"-D", "PORT=40001",
		"-D", "CONTROL_PORT=40002",
		testHostContents + "/MacOS/tor",
		"-f", "/H/Library/Application Support/AccessLayer Helpers/tor/torrc",
		"--defaults-torrc", "/H/Library/Application Support/AccessLayer Helpers/tor/torrc-defaults",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("argv:\n%q\nwant:\n%q", got, want)
	}
}

func TestParseBootstrapProgress(t *testing.T) {
	for _, tc := range []struct {
		reply string
		want  int
		ok    bool
	}{
		{`250-status/bootstrap-phase=NOTICE BOOTSTRAP PROGRESS=100 TAG=done SUMMARY="Done"`, 100, true},
		{`250-status/bootstrap-phase=NOTICE BOOTSTRAP PROGRESS=85 TAG=ap_conn_done SUMMARY="Connected to a relay to build circuits"`, 85, true},
		{`250-status/bootstrap-phase=NOTICE BOOTSTRAP PROGRESS=0 TAG=starting SUMMARY="Starting"`, 0, true},
		{`250-status/bootstrap-phase=WARN BOOTSTRAP PROGRESS=5 TAG=conn WARNING="Network is unreachable" REASON=NOROUTE`, 5, true},
		{`250-status/bootstrap-phase=NOTICE BOOTSTRAP PROGRESS=50 TAG=x SUMMARY="PROGRESS=100"`, 50, true},
		{"garbage", 0, false},
		{"", 0, false},
		{`250-status/bootstrap-phase=NOTICE BOOTSTRAP TAG=done SUMMARY="Done"`, 0, false},
		{`250-status/bootstrap-phase=NOTICE BOOTSTRAP PROGRESS=101 TAG=done`, 0, false},
		{`250-status/bootstrap-phase=NOTICE BOOTSTRAP PROGRESS=-1 TAG=done`, 0, false},
		{`250-status/bootstrap-phase=NOTICE BOOTSTRAP PROGRESS=1e2 TAG=done`, 0, false},
		{`552 Unrecognized key "status/bootstrap-phase"`, 0, false},
		{`650 STATUS_CLIENT NOTICE BOOTSTRAP PROGRESS=100 TAG=done`, 0, false},
	} {
		got, err := parseBootstrapProgress(tc.reply)
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("%q: %d, %v; want %d, ok %t", tc.reply, got, err, tc.want, tc.ok)
		}
	}
}

// fakeControl serves the Tor control protocol on 127.0.0.1. It answers
// AUTHENTICATE with the cookie, and then GETINFO status/bootstrap-phase with
// progress().
type fakeControl struct {
	port     int
	cookie   []byte
	progress func() int
	mu       sync.Mutex
	auths    []string
}

func startFakeControl(t *testing.T, cookie []byte, progress func() int) *fakeControl {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	f := &fakeControl{port: ln.Addr().(*net.TCPAddr).Port, cookie: cookie, progress: progress}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	return f
}

func (f *fakeControl) serve(c net.Conn) {
	defer c.Close()
	serveControl(c, f.cookie, f.progress, func(arg string) {
		f.mu.Lock()
		f.auths = append(f.auths, arg)
		f.mu.Unlock()
	})
}

// serveControl answers one control connection the way Tor does.
func serveControl(c net.Conn, cookie []byte, progress func() int, sawAuth func(string)) {
	r := bufio.NewReader(c)
	authed := false
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case strings.HasPrefix(line, "AUTHENTICATE "):
			arg := strings.TrimPrefix(line, "AUTHENTICATE ")
			sawAuth(arg)
			if arg != hex.EncodeToString(cookie) {
				fmt.Fprint(c, "515 Authentication failed: Wrong length on authentication cookie.\r\n")
				return
			}
			authed = true
			fmt.Fprint(c, "250 OK\r\n")
		case line == "GETINFO status/bootstrap-phase" && authed:
			fmt.Fprintf(c, "250-status/bootstrap-phase=NOTICE BOOTSTRAP PROGRESS=%d TAG=x SUMMARY=\"x\"\r\n250 OK\r\n", progress())
		default:
			fmt.Fprint(c, "514 Authentication required.\r\n")
			return
		}
	}
}

func writeCookie(t *testing.T, path string) []byte {
	t.Helper()
	cookie := make([]byte, 32)
	rand.Read(cookie)
	if err := os.WriteFile(path, cookie, 0o600); err != nil {
		t.Fatal(err)
	}
	return cookie
}

func TestTorBootstrap(t *testing.T) {
	dir := t.TempDir()
	cookiePath := filepath.Join(dir, "control_auth_cookie")
	cookie := writeCookie(t, cookiePath)
	f := startFakeControl(t, cookie, func() int { return 85 })
	got, err := torBootstrap(context.Background(), f.port, dir, "control_auth_cookie")
	if err != nil || got != 85 {
		t.Fatalf("torBootstrap = %d, %v; want 85", got, err)
	}
	f.mu.Lock()
	auths := slices.Clone(f.auths)
	f.mu.Unlock()
	if len(auths) != 1 || auths[0] != hex.EncodeToString(cookie) {
		t.Fatalf("AUTHENTICATE arguments %q, want the cookie in hex", auths)
	}

	// Another cookie than the one Tor holds is refused.
	other := startFakeControl(t, []byte(strings.Repeat("x", 32)), func() int { return 100 })
	if _, err := torBootstrap(context.Background(), other.port, dir, "control_auth_cookie"); err == nil {
		t.Fatal("a refused AUTHENTICATE gave no error")
	}
	if _, err := torBootstrap(context.Background(), f.port, dir, "missing"); err == nil {
		t.Fatal("a missing cookie gave no error")
	}
	if err := os.WriteFile(cookiePath, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := torBootstrap(context.Background(), f.port, dir, "control_auth_cookie"); err == nil {
		t.Fatal("a short cookie gave no error")
	}
}

// TestHelperProcessFakeTor is a child process, not a test. AL_FAKE_TOR holds
// the SOCKS port, the control port and the data folder. It writes a cookie
// where the torrc says, listens on both ports and answers bootstrap progress
// 85 until <data>/../go100 exists, then 100.
func TestHelperProcessFakeTor(t *testing.T) {
	spec := os.Getenv("AL_FAKE_TOR")
	if spec == "" {
		return
	}
	parts := strings.Split(spec, ",")
	data := parts[2]
	cookie := make([]byte, 32)
	rand.Read(cookie)
	if err := os.WriteFile(filepath.Join(data, "control_auth_cookie"), cookie, 0o600); err != nil {
		fmt.Println("error:", err)
		os.Exit(2)
	}
	socks, err := net.Listen("tcp", "127.0.0.1:"+parts[0])
	if err != nil {
		fmt.Println("error:", err)
		os.Exit(2)
	}
	defer socks.Close()
	control, err := net.Listen("tcp", "127.0.0.1:"+parts[1])
	if err != nil {
		fmt.Println("error:", err)
		os.Exit(2)
	}
	progress := func() int {
		if _, err := os.Stat(filepath.Join(data, "..", "go100")); err == nil {
			return 100
		}
		return 85
	}
	fmt.Println("listening")
	for {
		c, err := control.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			serveControl(c, cookie, progress, func(string) {})
		}()
	}
}

func TestTorReadyOnlyAtProgress100(t *testing.T) {
	exe := testBinary(t)
	spec := torSpec()
	spec.program = fixed(exe)
	spec.argv = argvOf(exe, "-test.run=^TestHelperProcessFakeTor$")
	spec.env = func(in startInput) []string {
		data := filepath.Join(in.paths.Data, serviceTor, "data")
		return []string{fmt.Sprintf("AL_FAKE_TOR=%d,%d,%s", in.ports[0], in.ports[1], data)}
	}
	s, _ := newTestSupervisor(t, map[string]serviceSpec{serviceTor: spec})
	s.paths.HostContents = testHostContents
	if err := s.apply(applyRequest{Service: serviceTor, On: true}); err != nil {
		t.Fatal(err)
	}
	st := waitStatus(t, s, serviceTor, func(st serviceStatus) bool { return st.Progress == 85 })
	if st.State != stateStarting || st.Addr != "" {
		t.Fatalf("at progress 85: %+v, want starting with no address", st)
	}
	time.Sleep(100 * time.Millisecond)
	if st, _ := statusOf(s, serviceTor); st.State != stateStarting {
		t.Fatalf("before progress 100: %+v", st)
	}
	if err := os.WriteFile(filepath.Join(s.paths.Data, serviceTor, "go100"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	st = waitStatus(t, s, serviceTor, inState(stateReady))
	s.mu.Lock()
	ports := s.services[serviceTor].run.ports
	s.mu.Unlock()
	if st.Progress != 100 || st.Addr != "127.0.0.1:"+strconv.Itoa(ports[0]) {
		t.Fatalf("ready: %+v, want progress 100 at the SOCKS port %d", st, ports[0])
	}
	torrc, err := os.ReadFile(filepath.Join(s.paths.Data, serviceTor, "torrc"))
	if err != nil {
		t.Fatal(err)
	}
	wantPorts := fmt.Sprintf("SocksPort 127.0.0.1:%d IsolateSOCKSAuth\nControlPort 127.0.0.1:%d\n", ports[0], ports[1])
	wantOwner := fmt.Sprintf("__OwningControllerProcess %d\n", os.Getpid())
	if !strings.Contains(string(torrc), wantPorts) || !strings.Contains(string(torrc), wantOwner) {
		t.Fatalf("torrc does not name the picked ports and the host:\n%s", torrc)
	}
}

// Tor can write in its data folder, and the host reads the cookie there
// outside any sandbox. A link, a FIFO or a file of another size at the
// cookie's path gives an error at once, and nothing of the file reaches the
// control port.
func TestTorBootstrapReadsOnlyARegularCookie(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "user-file")
	outsideBytes := writeCookie(t, outside)
	f := startFakeControl(t, outsideBytes, func() int { return 100 })
	dir := t.TempDir()
	cookiePath := filepath.Join(dir, "control_auth_cookie")
	for name, plant := range map[string]func(){
		"link to a 32-byte file": func() {
			if err := os.Symlink(outside, cookiePath); err != nil {
				t.Fatal(err)
			}
		},
		"link to a device": func() {
			if err := os.Symlink("/dev/zero", cookiePath); err != nil {
				t.Fatal(err)
			}
		},
		"FIFO": func() {
			if err := syscall.Mkfifo(cookiePath, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"folder": func() {
			if err := os.Mkdir(cookiePath, 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"31 bytes": func() {
			if err := os.WriteFile(cookiePath, outsideBytes[:31], 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"33 bytes": func() {
			if err := os.WriteFile(cookiePath, append(slices.Clone(outsideBytes), 0), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.RemoveAll(cookiePath); err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			f.auths = nil
			f.mu.Unlock()
			plant()
			done := make(chan error, 1)
			go func() {
				_, err := torBootstrap(context.Background(), f.port, dir, "control_auth_cookie")
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("no error")
				}
			case <-time.After(3 * time.Second):
				// Let a blocked open of the FIFO return before the test ends.
				if w, err := os.OpenFile(cookiePath, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
					w.Close()
				}
				t.Fatal("torBootstrap still waits on the cookie")
			}
			f.mu.Lock()
			auths := slices.Clone(f.auths)
			f.mu.Unlock()
			if len(auths) != 0 {
				t.Fatalf("the control port got AUTHENTICATE %q", auths)
			}
		})
	}
}

// A link where the host expects a folder of Tor's is refused, and the
// folder it points to keeps its mode and gets no file.
func TestTorrcRefusesLinkedFolders(t *testing.T) {
	for _, linked := range []string{"tor", "data"} {
		t.Run(linked, func(t *testing.T) {
			base := t.TempDir()
			outside := filepath.Join(base, "user-folder")
			if err := os.Mkdir(outside, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(outside, 0o755); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(base, "tor")
			link := dir
			if linked == "data" {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				link = filepath.Join(dir, "data")
			}
			if err := os.Symlink(outside, link); err != nil {
				t.Fatal(err)
			}
			if _, _, err := writeTorrc(dir, testHostContents, 40001, 40002, 4242); err == nil {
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

// Tor can put a link in place of any folder in its data folder after the
// host checked it. A link at any part of the cookie's path below the data
// folder is refused, and nothing it points to reaches the control port.
func TestTorBootstrapRefusesALinkAtAnyPartOfThePath(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "user-folder")
	if err := os.MkdirAll(filepath.Join(outside, "data"), 0o700); err != nil {
		t.Fatal(err)
	}
	cookie := writeCookie(t, filepath.Join(outside, "data", "control_auth_cookie"))
	writeCookie(t, filepath.Join(outside, "control_auth_cookie"))
	f := startFakeControl(t, cookie, func() int { return 100 })
	for _, linked := range []string{"tor", "tor/data"} {
		t.Run(linked, func(t *testing.T) {
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, "tor"), 0o700); err != nil {
				t.Fatal(err)
			}
			target := outside
			if linked == "tor/data" {
				target = filepath.Join(outside, "data")
			} else if err := os.Remove(filepath.Join(root, "tor")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(root, linked)); err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			f.auths = nil
			f.mu.Unlock()
			if _, err := torBootstrap(context.Background(), f.port, root, torCookiePath); err == nil {
				t.Fatal("no error")
			}
			f.mu.Lock()
			auths := slices.Clone(f.auths)
			f.mu.Unlock()
			if len(auths) != 0 {
				t.Fatalf("the control port got AUTHENTICATE %q", auths)
			}
		})
	}
}
