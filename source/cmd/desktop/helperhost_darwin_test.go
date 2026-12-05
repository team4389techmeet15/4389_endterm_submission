//go:build darwin

package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"accesslayer/internal/app"
)

// shortSocketDir is a folder for Unix sockets: t.TempDir() paths pass the
// 104-byte sun_path limit on macOS.
func shortSocketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "hh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func TestHelperHostConnectWithNoListenerIsNotRunning(t *testing.T) {
	path := filepath.Join(shortSocketDir(t), "hh.sock")
	if _, err := connectHelperHostAt(path); !errors.Is(err, app.ErrHelperHostNotRunning) {
		t.Fatalf("connect to a missing socket = %v, want ErrHelperHostNotRunning", err)
	}
}

// The test binary bundles no helper app, so no peer can match it. The peer
// must get a refused connection and not one byte.
func TestHelperHostConnectSendsNothingToAnUnverifiedPeer(t *testing.T) {
	path := filepath.Join(shortSocketDir(t), "hh.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan int, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			got <- -1
			return
		}
		defer c.Close()
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		n, _ := io.Copy(io.Discard, c)
		got <- int(n)
	}()
	if _, err := connectHelperHostAt(path); !errors.Is(err, app.ErrHelperHostUnverified) {
		t.Fatalf("connect to an impostor = %v, want ErrHelperHostUnverified", err)
	}
	select {
	case n := <-got:
		if n != 0 {
			t.Fatalf("the impostor read %d bytes, want 0", n)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("the impostor's connection stayed open")
	}
}

// testBinaryIdentity returns the real path of this test binary and the
// cdhash that codesign prints for it. cgo is not allowed in test files, so
// the test cannot call SecCodeCopySelf.
func testBinaryIdentity(t *testing.T) (string, []byte) {
	t.Helper()
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("/usr/bin/codesign", "-dvvv", exe).CombinedOutput()
	if err != nil {
		t.Fatalf("codesign: %v\n%s", err, out)
	}
	for line := range strings.Lines(string(out)) {
		if v, ok := strings.CutPrefix(line, "CDHash="); ok {
			h, err := hex.DecodeString(strings.TrimSpace(v))
			if err != nil || len(h) != 20 {
				t.Fatalf("CDHash=%q: %v", v, err)
			}
			return exe, h
		}
	}
	t.Fatalf("codesign printed no CDHash:\n%s", out)
	return "", nil
}

// selfPeerFD connects this process to itself over a Unix socket and returns
// the client's descriptor, whose peer is this test binary.
func selfPeerFD(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("unix", filepath.Join(shortSocketDir(t), "self.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()
	c, err := net.Dial("unix", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	select {
	case s := <-accepted:
		t.Cleanup(func() { s.Close() })
	case <-time.After(5 * time.Second):
		t.Fatal("no accept")
	}
	raw, err := c.(*net.UnixConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	fd := -1
	if err := raw.Control(func(f uintptr) { fd = int(f) }); err != nil {
		t.Fatal(err)
	}
	return fd
}

// The app's peer check runs here with this test binary as its own peer. It
// accepts only the expected code at the expected place.
func TestPeerCheckNeedsTheHashAndThePath(t *testing.T) {
	fd := selfPeerFD(t)
	exe, own := testBinaryIdentity(t)
	if !peerMatches(fd, own, exe) {
		t.Fatal("the peer with its own cdhash and path was refused")
	}
	oneBitOff := bytes.Clone(own)
	oneBitOff[19] ^= 1
	for name, want := range map[string][]byte{
		"zero hash":   make([]byte, 20),
		"one bit off": oneBitOff,
		"prefix":      own[:19],
		"longer":      append(bytes.Clone(own), 0),
		"no hash":     nil,
	} {
		if peerMatches(fd, want, exe) {
			t.Errorf("%s: accepted", name)
		}
	}
	for name, path := range map[string]string{
		"a copy elsewhere": filepath.Join(filepath.Dir(exe), "copy", filepath.Base(exe)),
		"its folder":       filepath.Dir(exe),
		"longer path":      exe + "x",
		"relative path":    filepath.Base(exe),
		"no path":          "",
	} {
		if peerMatches(fd, own, path) {
			t.Errorf("%s: accepted", name)
		}
	}
}

// descriptorReport is what a child process sees on its descriptors 0 to 9.
type descriptorReport struct {
	Open     []bool `json:"open"`
	DevNull  []bool `json:"devNull"`
	IsSocket []bool `json:"isSocket"`
}

const descriptorChildEnv = "AL_TEST_DESCRIPTOR_CHILD"

// TestInheritedDescriptorsAreDroppedAtLaunch starts this test binary with a
// socket on stdin and stderr, a socket on descriptor 3 and a pipe on 4. A
// process that holds the other end must not ride on the app's descriptors.
func TestInheritedDescriptorsAreDroppedAtLaunch(t *testing.T) {
	if os.Getenv(descriptorChildEnv) == "1" {
		t.Skip("child side runs in TestDescriptorChild")
	}
	pair := func() (*os.File, *os.File) {
		fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
		if err != nil {
			t.Fatal(err)
		}
		// The child gets only the ends that cmd passes.
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
		return os.NewFile(uintptr(fds[0]), "a"), os.NewFile(uintptr(fds[1]), "b")
	}
	inMine, inChild := pair()
	errMine, errChild := pair()
	extraMine, extraChild := pair()
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []*os.File{inMine, errMine, extraMine, pipeR} {
		defer f.Close()
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestDescriptorChild$", "-test.count=1")
	cmd.Env = append(os.Environ(), descriptorChildEnv+"=1")
	cmd.Stdin = inChild
	cmd.Stderr = errChild
	cmd.ExtraFiles = []*os.File{extraChild, pipeW}
	out, err := cmd.Output()
	inChild.Close()
	errChild.Close()
	extraChild.Close()
	pipeW.Close()
	if err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	var rep descriptorReport
	for _, line := range splitLines(out) {
		if json.Unmarshal(line, &rep) == nil && len(rep.Open) == 10 {
			break
		}
	}
	if len(rep.Open) != 10 {
		t.Fatalf("no report from the child:\n%s", out)
	}
	if !rep.Open[0] || !rep.DevNull[0] || !rep.Open[2] || !rep.DevNull[2] {
		t.Errorf("stdin and stderr were sockets and must now be /dev/null: %+v", rep)
	}
	if !rep.Open[1] || rep.DevNull[1] || rep.IsSocket[1] {
		t.Errorf("stdout was a pipe and must stay as it was: %+v", rep)
	}
	for fd := 3; fd <= 9; fd++ {
		if rep.Open[fd] {
			t.Errorf("descriptor %d is still open in the child: %+v", fd, rep)
		}
	}
}

func TestDescriptorChild(t *testing.T) {
	if os.Getenv(descriptorChildEnv) != "1" {
		t.Skip("runs only as the child of TestInheritedDescriptorsAreDroppedAtLaunch")
	}
	null, err := os.Stat(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	var rep descriptorReport
	for fd := 0; fd <= 9; fd++ {
		var st syscall.Stat_t
		open := syscall.Fstat(fd, &st) == nil
		rep.Open = append(rep.Open, open)
		ns := null.Sys().(*syscall.Stat_t)
		rep.DevNull = append(rep.DevNull, open && st.Dev == ns.Dev && st.Ino == ns.Ino)
		rep.IsSocket = append(rep.IsSocket, open && st.Mode&syscall.S_IFMT == syscall.S_IFSOCK)
	}
	line, _ := json.Marshal(rep)
	fmt.Printf("%s\n", line)
}

func splitLines(b []byte) [][]byte {
	var out [][]byte
	start := 0
	for i, c := range b {
		if c == '\n' {
			out = append(out, b[start:i])
			start = i + 1
		}
	}
	return append(out, b[start:])
}
