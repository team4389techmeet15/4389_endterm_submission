//go:build darwin

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// selfCDHash is the cdhash of this test binary, read from disk the way the
// host reads the app's. cgo is not allowed in test files, so the test cannot
// call SecCodeCopySelf itself.
func selfCDHash(t *testing.T) []byte {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	h, err := bundleCDHash(exe)
	if err != nil {
		t.Fatalf("bundleCDHash of the test binary: %v", err)
	}
	if len(h) != 20 {
		t.Fatalf("cdhash is %d bytes, want 20", len(h))
	}
	return h
}

// selfPath is the real path of this test binary, which SecCodeCopyPath gives
// for a program that is not inside a bundle.
func selfPath(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

func TestHostAcceptsPeerWithItsOwnCDHash(t *testing.T) {
	h := startHost(t, verifyPeer(selfCDHash(t), selfPath(t)))
	a := dial(t, h.sock)
	a.lease(t)
	if got := a.call(t, `{"id":2,"nonce":"@nonce@","op":"status"}`); !strings.HasPrefix(got, `{"id":2,"ok":true,"services":[`) {
		t.Fatalf("status: %s", got)
	}
	h.assertNoExit(t)
}

func TestHostRefusesPeerWithOtherCDHash(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261127, 4))
	other := make([]byte, 20)
	for i := range other {
		other[i] = byte(rng.Uint32())
	}
	if bytes.Equal(other, selfCDHash(t)) {
		t.Fatal("the random hash equals the test binary's")
	}
	h := startHost(t, verifyPeer(other, selfPath(t)))
	dial(t, h.sock).refused(t, replyForbidden)
	dial(t, h.sock).refused(t, replyForbidden)
	if got := h.sup.calls(); len(got) != 0 {
		t.Fatalf("supervisor calls %q, want none", got)
	}
	h.assertNoExit(t)
}

// A process that runs the app's exact code from another place, such as a
// copy of the app, is refused: the cdhash names the code and not the bundle
// it runs from.
func TestHostRefusesPeerAtOtherPath(t *testing.T) {
	other := filepath.Join(filepath.Dir(selfPath(t)), "copy", filepath.Base(selfPath(t)))
	h := startHost(t, verifyPeer(selfCDHash(t), other))
	dial(t, h.sock).refused(t, replyForbidden)
	dial(t, h.sock).refused(t, replyForbidden)
	if got := h.sup.calls(); len(got) != 0 {
		t.Fatalf("supervisor calls %q, want none", got)
	}
	h.assertNoExit(t)
}

// A different signed program, here the system's nc, is refused although it
// passes its own signature check.
func TestHostRefusesOtherProgram(t *testing.T) {
	const nc = "/usr/bin/nc"
	if _, err := os.Stat(nc); err != nil {
		t.Skipf("%s: %v", nc, err)
	}
	h := startHost(t, verifyPeer(selfCDHash(t), selfPath(t)))
	ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
	defer cancel()
	cmd := exec.CommandContext(ctx, nc, "-U", h.sock)
	cmd.Stdin = strings.NewReader(preWritten + "\n")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("nc: %v (output %q)", err, out)
	}
	if got := string(out); got != replyForbidden+"\n" {
		t.Fatalf("nc read %q, want the forbidden reply", got)
	}
	if got := h.sup.calls(); len(got) != 0 {
		t.Fatalf("supervisor calls %q, want none", got)
	}
	h.assertNoExit(t)
}

func TestPeerCDHashIsTheConnectingBinary(t *testing.T) {
	ln, err := net.Listen("unix", filepath.Join(shortTempDir(t), "hh.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := net.Dial("unix", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = ln.(*net.UnixListener).SetDeadline(time.Now().Add(waitLimit))
	s, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tok, got, path, err := peerCDHash(s.(*net.UnixConn))
	if err != nil {
		t.Fatal(err)
	}
	if want := selfPath(t); path != want {
		t.Fatalf("peer path %q, want %q", path, want)
	}
	// audit_token_t holds the PID in val[5] (audit_token_to_pid in libbsm).
	if tok[5] != uint32(os.Getpid()) {
		t.Fatalf("the token names PID %d, want this process, %d", tok[5], os.Getpid())
	}
	if want := selfCDHash(t); !bytes.Equal(got, want) {
		t.Fatalf("peer cdhash %x, want %x", got, want)
	}
}

func TestVerifyPeerFailsClosed(t *testing.T) {
	ln, err := net.Listen("unix", filepath.Join(shortTempDir(t), "hh.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := net.Dial("unix", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	self := selfCDHash(t)
	for name, want := range map[string][]byte{
		"no hash":     nil,
		"empty hash":  {},
		"prefix":      self[:19],
		"longer":      append(bytes.Clone(self), 0),
		"one bit off": append(bytes.Clone(self[:19]), self[19]^1),
		"zero hash":   make([]byte, 20),
		"other bytes": bytes.Repeat([]byte{0xda}, 20),
	} {
		if _, err := verifyPeer(want, selfPath(t))(s.(*net.UnixConn)); err == nil {
			t.Errorf("%s: verified", name)
		}
	}
	exe := selfPath(t)
	for name, path := range map[string]string{
		"no path":       "",
		"relative path": filepath.Base(exe),
		"its folder":    filepath.Dir(exe),
		"longer path":   exe + "x",
		"path below":    filepath.Join(exe, "Contents"),
		"other folder":  filepath.Join(filepath.Dir(filepath.Dir(exe)), filepath.Base(exe)),
	} {
		if _, err := verifyPeer(self, path)(s.(*net.UnixConn)); err == nil {
			t.Errorf("%s: verified", name)
		}
	}
	first, err := verifyPeer(self, selfPath(t))(s.(*net.UnixConn))
	if err != nil {
		t.Fatalf("own hash: %v", err)
	}
	again, err := verifyPeer(self, selfPath(t))(s.(*net.UnixConn))
	if err != nil || again != first {
		t.Fatalf("a second check of the same process: %v, %v != %v", err, again, first)
	}
}

func TestBundleCDHashFailsClosed(t *testing.T) {
	dir := t.TempDir()
	text := filepath.Join(dir, "plain.txt")
	if err := os.WriteFile(text, []byte("not code\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(dir, "missing"), text, dir, "", "relative/path"} {
		if h, err := bundleCDHash(path); err == nil {
			t.Errorf("bundleCDHash(%q) = %x, want an error", path, h)
		}
	}
}

// codesign prints the same cdhash for a Mach-O file and for a bundle, whose
// cdhash is its main executable's.
func TestBundleCDHashMatchesCodesign(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{exe, "/System/Applications/Calculator.app"} {
		if _, err := os.Stat(path); err != nil {
			t.Logf("skip %s: %v", path, err)
			continue
		}
		out, err := exec.Command("/usr/bin/codesign", "-dvvv", path).CombinedOutput()
		if err != nil {
			t.Fatalf("codesign %s: %v\n%s", path, err, out)
		}
		var want string
		for line := range strings.Lines(string(out)) {
			if v, ok := strings.CutPrefix(line, "CDHash="); ok {
				want = strings.TrimSpace(v)
			}
		}
		if want == "" {
			t.Fatalf("codesign printed no CDHash for %s:\n%s", path, out)
		}
		got, err := bundleCDHash(path)
		if err != nil {
			t.Fatal(err)
		}
		if hex.EncodeToString(got) != want {
			t.Errorf("%s: bundleCDHash %x, codesign %s", path, got, want)
		}
	}
}

// holderEnv holds the request line that the holder process writes to the
// lease socket it inherits as file descriptor 3.
const holderEnv = "HELPERHOST_TEST_HOLDER_LINE"

// TestHelperLeaseHolder is the holder process of
// TestHolderProcessCannotUseTheLease. In a normal run it does nothing.
func TestHelperLeaseHolder(t *testing.T) {
	line := os.Getenv(holderEnv)
	if line == "" {
		return
	}
	f := os.NewFile(3, "lease")
	if _, err := io.WriteString(f, line+"\n"); err != nil {
		fmt.Println("holder write:", err)
		os.Exit(2)
	}
	reply, err := bufio.NewReader(f).ReadString('\n')
	fmt.Printf("holder read %q (%v)\n", reply, err)
	os.Exit(0)
}

// The audit token names the process that used the socket last. A second
// process that holds the lease socket, runs the same signed code and knows
// the nonce is still refused, because it is not the process that took the
// lease.
func TestHolderProcessCannotUseTheLease(t *testing.T) {
	h := startHost(t, verifyPeer(selfCDHash(t), selfPath(t)))
	a := dial(t, h.sock)
	a.lease(t)
	f, err := a.c.(*net.UnixConn).File()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHelperLeaseHolder$")
	cmd.Env = append(os.Environ(), holderEnv+`={"id":2,"nonce":"`+a.nonce+`","op":"status"}`)
	cmd.ExtraFiles = []*os.File{f}
	out, err := cmd.CombinedOutput()
	f.Close()
	if err != nil {
		t.Fatalf("holder: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), `holder read "" (EOF)`) {
		t.Fatalf("the holder was served: %s", out)
	}
	h.assertLeaseEnded(t)
}

// A zeroed token, as a short getsockopt read would leave, matches no code.
func TestZeroTokenFailsClosed(t *testing.T) {
	if h, path, err := tokenIdentity(peerToken{}); err == nil {
		t.Fatalf("a zero audit token gave cdhash %x at %q", h, path)
	}
}

// signedApp builds and signs, ad hoc and from the inside out as the app build
// does, a small app at <dir>/T.app with a resource and a nested helper app
// whose programs are copies of this test binary. It returns the app's path.
func signedApp(t *testing.T, dir string) string {
	t.Helper()
	app := filepath.Join(dir, "T.app")
	helper := filepath.Join(app, "Contents", "Helpers", "H.app")
	plist := func(path, exe, id string) {
		body := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleExecutable</key><string>` + exe + `</string>
<key>CFBundleIdentifier</key><string>` + id + `</string>
<key>CFBundlePackageType</key><string>APPL</string>
</dict></plist>
`
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{filepath.Join(app, "Contents", "MacOS"), filepath.Join(app, "Contents", "Resources"), filepath.Join(helper, "Contents", "MacOS"), filepath.Join(helper, "Contents", "Resources")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	plist(filepath.Join(app, "Contents", "Info.plist"), "main", "org.example.sealtest")
	plist(filepath.Join(helper, "Contents", "Info.plist"), "h", "org.example.sealtest.helper")
	copyExe := func(dst string) {
		b, err := os.ReadFile(selfPath(t))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, b, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	copyExe(filepath.Join(app, "Contents", "MacOS", "main"))
	copyExe(filepath.Join(helper, "Contents", "MacOS", "h"))
	if err := os.WriteFile(filepath.Join(app, "Contents", "Resources", "server.py"), []byte("print('genuine')\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(helper, "Contents", "Resources", "tor.sb"), []byte("(version 1)\n(deny default)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"--force", "--sign", "-", "--options", "runtime", helper},
		{"--force", "--sign", "-", app},
	} {
		if out, err := exec.Command("/usr/bin/codesign", args...).CombinedOutput(); err != nil {
			t.Fatalf("codesign %v: %v\n%s", args, err, out)
		}
	}
	return app
}

// copyApp copies the app at src to a new folder and returns the copy's path.
func copyApp(t *testing.T, src string) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), filepath.Base(src))
	if out, err := exec.Command("/bin/cp", "-R", src, dst).CombinedOutput(); err != nil {
		t.Fatalf("cp: %v\n%s", err, out)
	}
	return dst
}

// The host checks the app around it before it reads the app's cdhash. A copy
// with a changed file keeps the main program and its cdhash, so only the seal
// check tells it from the real app.
func TestCheckAppSealRefusesAChangedApp(t *testing.T) {
	app := signedApp(t, t.TempDir())
	if err := checkAppSeal(app); err != nil {
		t.Fatalf("the signed app: %v", err)
	}
	want, err := bundleCDHash(app)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkAppSeal(copyApp(t, app)); err != nil {
		t.Fatalf("an exact copy: %v", err)
	}
	for name, change := range map[string]func(t *testing.T, app string){
		"changed resource": func(t *testing.T, app string) {
			if err := os.WriteFile(filepath.Join(app, "Contents", "Resources", "server.py"), []byte("print('changed')\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"added file": func(t *testing.T, app string) {
			if err := os.WriteFile(filepath.Join(app, "Contents", "Resources", "extra.sb"), []byte("(version 1)\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		// The app's seal records the nested app's code directory, which
		// covers the nested seal, so only --deep reads the nested files.
		"nested resource changed": func(t *testing.T, app string) {
			if err := os.WriteFile(filepath.Join(app, "Contents", "Helpers", "H.app", "Contents", "Resources", "tor.sb"), []byte("(version 1)\n(allow default)\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"nested program replaced and signed again": func(t *testing.T, app string) {
			h := filepath.Join(app, "Contents", "Helpers", "H.app", "Contents", "MacOS", "h")
			if err := os.WriteFile(h, append([]byte("#!/bin/sh\n"), "exit 0\n"...), 0o755); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command("/usr/bin/codesign", "--force", "--sign", "-", h).CombinedOutput(); err != nil {
				t.Fatalf("codesign: %v\n%s", err, out)
			}
		},
		// SecStaticCodeCheckValidity passes this case with every public flag
		// (checked 2026-11-27), and codesign --strict refuses it.
		"sealed link out of the bundle": func(t *testing.T, app string) {
			if err := os.Symlink("../../../outside", filepath.Join(app, "Contents", "Resources", "link")); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command("/usr/bin/codesign", "--force", "--sign", "-", app).CombinedOutput(); err != nil {
				t.Fatalf("codesign: %v\n%s", err, out)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			copied := copyApp(t, app)
			change(t, copied)
			if err := checkAppSeal(copied); err == nil {
				t.Fatal("the changed copy passed the seal check")
			}
			if name == "changed resource" || name == "added file" {
				if got, err := bundleCDHash(copied); err != nil || !bytes.Equal(got, want) {
					t.Fatalf("the copy's cdhash %x (%v), want the app's %x", got, err, want)
				}
			}
		})
	}
	for _, path := range []string{"", "relative/T.app", filepath.Join(t.TempDir(), "missing.app")} {
		if err := checkAppSeal(path); err == nil {
			t.Errorf("checkAppSeal(%q) passed", path)
		}
	}
}
