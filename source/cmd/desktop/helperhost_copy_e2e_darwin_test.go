//go:build darwin

package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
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

// The copy test runs the real helper host from copies of a signed app. A
// same-user process can copy the installed app, change its services, stop the
// real host and start the copied one, whose code and cdhash are the real
// host's. The test builds the host and signs a small app with this test
// binary as the app's main program. It runs only with AL_HELPER_E2E=1,
// because it builds the host and starts it.

const (
	copyTestBundleID = "org.accesslayer.copytest"
	copyTestSocket   = "AL_COPYTEST_SOCKET"
	copyTestMode     = "AL_COPYTEST_MODE"
)

// copyTestApp lays out and signs, from the inside out as
// scripts/build-macos-app.sh does, an app at <dir>/AccessLayer.app whose
// main program is this test binary and whose helper app holds the host.
func copyTestApp(t *testing.T, dir, host string) string {
	t.Helper()
	appDir := filepath.Join(dir, "AccessLayer.app")
	contents := filepath.Join(appDir, "Contents")
	helper := filepath.Join(contents, "Helpers", "AccessLayer Helpers.app")
	for _, d := range []string{filepath.Join(contents, "MacOS"), filepath.Join(contents, "Resources", "detector"), filepath.Join(helper, "Contents", "MacOS")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleExecutable</key><string>accesslayer</string>
<key>CFBundleIdentifier</key><string>` + copyTestBundleID + `</string>
<key>CFBundlePackageType</key><string>APPL</string>
</dict></plist>
`
	write := func(path string, body []byte, mode os.FileMode) {
		if err := os.WriteFile(path, body, mode); err != nil {
			t.Fatal(err)
		}
	}
	read := func(path string) []byte {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	exe, _ := testBinaryIdentity(t)
	write(filepath.Join(contents, "Info.plist"), []byte(plist), 0o644)
	write(filepath.Join(contents, "MacOS", "accesslayer"), read(exe), 0o755)
	write(filepath.Join(contents, "Resources", "detector", "server.py"), []byte("print('genuine')\n"), 0o644)
	write(filepath.Join(helper, "Contents", "Info.plist"), read(filepath.Join("helpers", "Info.plist")), 0o644)
	write(filepath.Join(helper, "Contents", "MacOS", "helperhost"), read(host), 0o755)
	for _, args := range [][]string{
		{"--force", "--sign", "-", "--options", "runtime", helper},
		{"--force", "--sign", "-", "--options", "runtime", appDir},
		{"--verify", "--deep", "--strict", appDir},
	} {
		if out, err := exec.Command("/usr/bin/codesign", args...).CombinedOutput(); err != nil {
			t.Fatalf("codesign %v: %v\n%s", args, err, out)
		}
	}
	return appDir
}

// hostOf is the helper host program inside the app at appDir.
func hostOf(appDir string) string {
	return filepath.Join(appDir, "Contents", "Helpers", "AccessLayer Helpers.app", "Contents", "MacOS", "helperhost")
}

// startCopyTestHost starts the host program with home as its home folder and stops it
// when the test ends.
func startCopyTestHost(t *testing.T, host, home string) (*exec.Cmd, *bytes.Buffer, chan error) {
	t.Helper()
	var stderr bytes.Buffer
	cmd := exec.Command(host)
	cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
		}
	})
	return cmd, &stderr, done
}

func hostLog(home string) string {
	b, _ := os.ReadFile(filepath.Join(home, "Library", "Application Support", "AccessLayer Helpers", "logs", "helperhost.log"))
	return string(b)
}

// waitForSocket waits until a host listens on sock or exits.
func waitForSocket(t *testing.T, sock string, done chan error, home string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := net.Dial("unix", sock); err == nil {
			c.Close()
			return
		}
		select {
		case err := <-done:
			t.Fatalf("the host exited (%v):\n%s", err, hostLog(home))
		case <-time.After(100 * time.Millisecond):
		}
	}
	t.Fatalf("no host listens on %s:\n%s", sock, hostLog(home))
}

// runAppSide runs the app's main program from appDir against sock, in mode
// "check" or "raw", and returns what it reports.
func runAppSide(t *testing.T, appDir, home, sock, mode string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(appDir, "Contents", "MacOS", "accesslayer"), "-test.run=^TestCopiedHelperHostAppSide$", "-test.count=1", "-test.v")
	cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin", copyTestSocket + "=" + sock, copyTestMode + "=" + mode}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("app side: %v\n%s", err, out)
	}
	var lines []string
	for line := range strings.Lines(string(out)) {
		if _, v, ok := strings.Cut(line, "copytest: "); ok {
			lines = append(lines, strings.TrimSpace(v))
		}
	}
	return strings.Join(lines, "; ")
}

// TestCopiedHelperHostAppSide is the app's side of
// TestCopiedHelperHostIsRefused. It runs as the main program of the signed
// test app. In mode "check" it connects through the app's own check of the
// host and sends nothing. In mode "raw" it connects with no check and reads
// what the host answers.
func TestCopiedHelperHostAppSide(t *testing.T) {
	sock := os.Getenv(copyTestSocket)
	if sock == "" {
		t.Skip("runs only as the app of TestCopiedHelperHostIsRefused")
	}
	switch os.Getenv(copyTestMode) {
	case "check":
		c, err := connectHelperHostAt(sock)
		switch {
		case errors.Is(err, app.ErrHelperHostUnverified):
			t.Log("copytest: app refused the host")
		case err != nil:
			t.Fatalf("connect: %v", err)
		default:
			c.Close()
			t.Log("copytest: app accepted the host")
		}
	case "raw":
		raw, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		_ = raw.SetReadDeadline(time.Now().Add(10 * time.Second))
		line, _ := bufio.NewReader(raw).ReadString('\n')
		t.Logf("copytest: host sent %s", hello(line))
	default:
		t.Fatal("unknown mode")
	}
}

// hello names the host's first line without its nonce.
func hello(line string) string {
	switch {
	case strings.Contains(line, `"code":"forbidden"`):
		return "forbidden"
	case strings.Contains(line, `"ok":true,"nonce":`):
		return "a nonce"
	case line == "":
		return "nothing"
	}
	return "another line"
}

// checkBothSides runs the app's check of the host with the host paused, so
// that the host cannot close the connection first, and then the host's check
// of the app.
func checkBothSides(t *testing.T, appDir, home, sock string, host *exec.Cmd, wantApp, wantHost string) {
	t.Helper()
	// The kernel completes a connection to the listening socket of a paused
	// process, and the peer token names that process.
	if err := host.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	got := runAppSide(t, appDir, home, sock, "check")
	if err := host.Process.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	if got != wantApp {
		t.Fatalf("app side reported %q, want %q", got, wantApp)
	}
	if got := runAppSide(t, appDir, home, sock, "raw"); got != wantHost {
		t.Fatalf("host side: the app reported %q, want %q\nhost log:\n%s", got, wantHost, hostLog(home))
	}
}

func TestCopiedHelperHostIsRefused(t *testing.T) {
	if os.Getenv("AL_HELPER_E2E") != "1" {
		t.Skip("set AL_HELPER_E2E=1 to build and run the helper host")
	}
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go tool")
	}
	// Unix socket paths are short, so the folder is under /tmp.
	tmp, err := os.MkdirTemp("/tmp", "hhcopy")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(tmp) })
	root, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatal(err)
	}
	host := filepath.Join(root, "build", "helperhost")
	if out, err := exec.Command(goTool, "build", "-trimpath", "-o", host, "../helperhost").CombinedOutput(); err != nil {
		t.Fatalf("build the host: %v\n%s", err, out)
	}
	real := copyTestApp(t, filepath.Join(root, "real"), host)
	copyOf := func(name string) string {
		dst := filepath.Join(root, name)
		if err := os.MkdirAll(dst, 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("/bin/cp", "-R", real, dst).CombinedOutput(); err != nil {
			t.Fatalf("cp: %v\n%s", err, out)
		}
		return filepath.Join(dst, "AccessLayer.app")
	}
	home := filepath.Join(root, "home")
	sock := filepath.Join(home, "Library", "Containers", copyTestBundleID, "Data", "tmp", "hh.sock")

	t.Run("a host in a changed copy does not run", func(t *testing.T) {
		changed := copyOf("changed")
		if err := os.WriteFile(filepath.Join(changed, "Contents", "Resources", "detector", "server.py"), []byte("print('changed')\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if b1, b2 := mustRead(t, hostOf(real)), mustRead(t, hostOf(changed)); !bytes.Equal(b1, b2) {
			t.Fatal("the copy's host is not the real host")
		}
		changedHome := filepath.Join(root, "changed-home")
		_, stderr, done := startCopyTestHost(t, hostOf(changed), changedHome)
		select {
		case err := <-done:
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Fatalf("the host exited with %v, want status 1\n%s", err, stderr)
			}
		case <-time.After(60 * time.Second):
			t.Fatal("the host in a changed copy still runs")
		}
		if log := hostLog(changedHome); !strings.Contains(log, "fails its signature check") {
			t.Fatalf("the host log does not name the failed check:\n%s", log)
		}
		if _, err := os.Stat(filepath.Join(changedHome, "Library", "Containers", copyTestBundleID, "Data", "tmp", "hh.sock")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the host in a changed copy made its socket: %v", err)
		}
	})

	t.Run("an exact copy and the real app refuse each other", func(t *testing.T) {
		exact := copyOf("exact")
		cmd, _, done := startCopyTestHost(t, hostOf(exact), home)
		waitForSocket(t, sock, done, home)
		checkBothSides(t, real, home, sock, cmd, "app refused the host", "host sent forbidden")
		if log := hostLog(home); !strings.Contains(log, "does not run from the app that holds this host") {
			t.Fatalf("the host log does not name the path check:\n%s", log)
		}
		_ = cmd.Process.Kill()
		<-done
		_ = os.Remove(sock)
	})

	// The same app and host, each at its own place, accept each other, so
	// the refusals above come from the place and not from the setup.
	t.Run("the real app and its own host accept each other", func(t *testing.T) {
		cmd, _, done := startCopyTestHost(t, hostOf(real), home)
		waitForSocket(t, sock, done, home)
		checkBothSides(t, real, home, sock, cmd, "app accepted the host", "host sent a nonce")
	})
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
