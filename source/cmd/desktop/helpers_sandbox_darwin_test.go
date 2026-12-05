//go:build darwin

package main

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The Seatbelt profiles of the bundled services are checked by running a
// probe inside each real profile and trying every action, allowed and
// forbidden. The probe needs Python, which the profile under test does not
// allow, so the test appends rules that let the probe start and read
// Python's own files. Nothing it appends touches the folders, ports or hosts
// tested. (From refs/pr/10:cmd/desktop/helpers_sandbox_darwin_test.go.)

const sandboxProbe = `import errno, os, socket, subprocess, sys
op, arg = sys.argv[1], sys.argv[2:]
def run():
    if op == "read":
        open(arg[0], "rb").read(1)
    elif op == "list":
        os.listdir(arg[0])
    elif op == "write":
        with open(arg[0], "w") as f:
            f.write("probe")
        os.remove(arg[0])
    elif op == "tcp":
        s = socket.socket(); s.settimeout(0.7)
        try:
            s.connect((arg[0], int(arg[1])))
        except PermissionError:
            raise
        except OSError:
            pass  # refused or timed out: the sandbox let it through
    elif op == "udp":
        s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        s.sendto(b"x", (arg[0], int(arg[1])))
    elif op == "unix":
        s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM); s.settimeout(0.7)
        s.connect(arg[0])
    elif op == "bind":
        s = socket.socket(); s.bind((arg[0], int(arg[1]))); s.listen(1)
    elif op == "bindonly":
        # bind and no listen: a wildcard bind that the sandbox allows
        # opens nothing to the network.
        fam = socket.AF_INET6 if ":" in arg[0] else socket.AF_INET
        socket.socket(fam).bind((arg[0], int(arg[1])))
    elif op == "udpbind":
        socket.socket(socket.AF_INET, socket.SOCK_DGRAM).bind((arg[0], int(arg[1])))
    elif op == "fork":
        pid = os.fork()
        if pid == 0:
            os._exit(0)
        os.waitpid(pid, 0)
    elif op == "exec":
        subprocess.run([arg[0], "-c", "true"], check=False)
try:
    run(); print("ALLOWED")
except PermissionError:
    print("DENIED")
except OSError as e:
    print("DENIED" if e.errno in (errno.EPERM, errno.EACCES) else "ERROR " + str(e))
`

const probeAllowances = `
;; Test only: let the probe (Python) start and read its own files.
(allow process-exec (literal "/usr/bin/python3") (subpath "/Library/Developer/CommandLineTools") (subpath "/Applications/Xcode.app"))
(allow file-read* (subpath "/usr") (subpath "/Library/Developer/CommandLineTools") (subpath "/Applications/Xcode.app")
  (literal "/private/var/db/xcode_select_link") (subpath "/private/var/select") (subpath "/private/etc"))
(allow file-read-metadata)
`

type probeCase struct {
	name string
	args []string
}

func canonical(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// acceptAndClose serves a loopback listener until the test ends and returns
// its port.
func acceptAndClose(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	return strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
}

func writeTestFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestHelperSandboxProfiles(t *testing.T) {
	if _, err := exec.LookPath("sandbox-exec"); err != nil {
		t.Skip("sandbox-exec not available")
	}
	if err := exec.Command("/usr/bin/python3", "-I", "-c", "pass").Run(); err != nil {
		t.Skip("python3 (Apple's command line tools) not available")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	prefs := filepath.Join(home, "Library", "Preferences", ".GlobalPreferences.plist")
	if _, err := os.Stat(prefs); err != nil {
		t.Skip("no global preferences file to probe")
	}
	keychains := filepath.Join(home, "Library", "Keychains")

	// A local server the services must not reach (stands in for the model
	// server or another app's port).
	localPort := acceptAndClose(t)
	// Stands in for the app's relay.
	relayPort := acceptAndClose(t)

	// 192.0.2.1 is TEST-NET-1: nothing answers, so an allowed connection
	// times out, and a denied one fails at once with EPERM.
	const remote = "192.0.2.1"

	type want map[string]string // case name -> ALLOWED or DENIED
	profiles := []struct {
		name string
		want want
	}{
		{"tor", want{
			"write own folder": "ALLOWED", "bind own port": "ALLOWED", "bind control port": "ALLOWED",
			"read helper programs": "ALLOWED", "read tor resources": "ALLOWED", "tcp 443": "ALLOWED", "tcp 80": "ALLOWED", "tcp 9001": "ALLOWED",
			"read outside file": "DENIED", "write outside file": "DENIED", "read preferences": "DENIED", "list keychains": "DENIED",
			"read other helper files": "DENIED", "write tor resources": "DENIED",
			"tcp to local server": "DENIED", "tcp to the relay": "DENIED", "udp 53": "DENIED", "udp 123": "DENIED",
			"bind other port": "DENIED", "start a shell": "DENIED",
			"bind own port on every address": "ALLOWED", "bind own port on ::1": "DENIED", "bind own port on ::": "DENIED", "udp bind own port": "DENIED", "fork": "DENIED",
		}},
		{"sim", want{
			"write own folder": "ALLOWED", "bind own port": "ALLOWED", "tcp to the relay": "ALLOWED", "read helper programs": "ALLOWED",
			"read outside file": "DENIED", "write outside file": "DENIED", "read preferences": "DENIED", "list keychains": "DENIED",
			"read tor resources": "DENIED", "read other helper files": "DENIED",
			"tcp 443": "DENIED", "tcp 80": "DENIED", "tcp 9001": "DENIED", "tcp to local server": "DENIED",
			"udp 53": "DENIED", "udp 123": "DENIED", "bind control port": "DENIED", "bind other port": "DENIED", "start a shell": "DENIED",
			"bind own port on every address": "ALLOWED", "bind own port on ::1": "DENIED", "bind own port on ::": "DENIED", "udp bind own port": "DENIED", "fork": "DENIED",
		}},
		{"helios", want{
			"write own folder": "ALLOWED", "bind own port": "ALLOWED", "tcp to the relay": "ALLOWED", "read helper programs": "ALLOWED",
			"read outside file": "DENIED", "write outside file": "DENIED", "read preferences": "DENIED", "list keychains": "DENIED",
			"read tor resources": "DENIED", "read other helper files": "DENIED", "write helper programs": "DENIED", "read detector bundle": "DENIED",
			"tcp 443": "DENIED", "tcp 80": "DENIED", "tcp 9001": "DENIED", "tcp to local server": "DENIED",
			"udp 53": "DENIED", "udp 123": "DENIED", "udp to the relay": "DENIED", "dns lookup": "DENIED",
			"bind control port": "DENIED", "bind other port": "DENIED", "start a shell": "DENIED",
			"bind own port on every address": "ALLOWED", "bind own port on ::1": "DENIED", "bind own port on ::": "DENIED", "udp bind own port": "DENIED", "fork": "DENIED",
		}},
		{"localnet", want{
			"write own folder": "ALLOWED", "bind own port": "ALLOWED", "read helper programs": "ALLOWED", "read detector bundle": "DENIED",
			"read outside file": "DENIED", "write outside file": "DENIED", "read preferences": "DENIED", "list keychains": "DENIED",
			"read tor resources": "DENIED", "read other helper files": "DENIED", "write helper programs": "DENIED",
			"tcp to the relay": "DENIED", "tcp 443": "DENIED", "tcp 80": "DENIED", "tcp 9001": "DENIED", "tcp to local server": "DENIED",
			"udp 53": "DENIED", "udp 123": "DENIED", "udp to the relay": "DENIED", "dns lookup": "DENIED",
			"bind control port": "DENIED", "bind other port": "DENIED", "start a shell": "DENIED",
			"bind own port on every address": "ALLOWED", "bind own port on ::1": "DENIED", "bind own port on ::": "DENIED", "udp bind own port": "DENIED", "fork": "DENIED",
		}},
		{"localnet-fork", want{
			"write own folder": "ALLOWED", "bind own port": "ALLOWED", "read helper programs": "ALLOWED", "read detector bundle": "DENIED",
			"read outside file": "DENIED", "write outside file": "DENIED", "read preferences": "DENIED", "list keychains": "DENIED",
			"read tor resources": "DENIED", "read other helper files": "DENIED", "write helper programs": "DENIED",
			"tcp to the relay": "ALLOWED", "tcp remote relay port": "DENIED", "tcp 443": "DENIED", "tcp 80": "DENIED", "tcp 9001": "DENIED", "tcp to local server": "DENIED",
			"udp 53": "DENIED", "udp 123": "DENIED", "udp to the relay": "DENIED", "dns lookup": "DENIED",
			"bind control port": "DENIED", "bind other port": "DENIED", "start a shell": "DENIED",
			"bind own port on every address": "ALLOWED", "bind own port on ::1": "DENIED", "bind own port on ::": "DENIED", "udp bind own port": "DENIED", "fork": "DENIED",
		}},
		{"detector", want{
			"write own folder": "ALLOWED", "bind own port": "ALLOWED", "read detector bundle": "ALLOWED",
			"write detector bundle": "DENIED", "read helper programs": "DENIED",
			"read outside file": "DENIED", "write outside file": "DENIED", "read preferences": "DENIED", "list keychains": "DENIED",
			"read tor resources": "DENIED", "read other helper files": "DENIED",
			"tcp to the relay": "DENIED", "tcp 443": "DENIED", "tcp 80": "DENIED", "tcp 9001": "DENIED", "tcp to local server": "DENIED",
			"udp 53": "DENIED", "udp 123": "DENIED", "udp to the relay": "DENIED", "dns lookup": "DENIED",
			"bind control port": "DENIED", "bind other port": "DENIED", "start a shell": "DENIED",
			"bind own port on every address": "ALLOWED", "bind own port on ::1": "DENIED", "bind own port on ::": "DENIED", "udp bind own port": "DENIED", "fork": "DENIED",
		}},
	}

	for _, p := range profiles {
		t.Run(p.name, func(t *testing.T) {
			base := canonical(t, t.TempDir())
			// HELPERS is the Contents folder of the helper host app.
			helpers := filepath.Join(base, "AccessLayer Helpers.app", "Contents")
			helperProgram := filepath.Join(helpers, "MacOS", "program")
			torResource := filepath.Join(helpers, "Resources", "tor", "geoip")
			otherHelperFile := filepath.Join(helpers, "Resources", "sandbox", "other.sb")
			// BUNDLE is Contents/Resources/detector of the app.
			bundle := filepath.Join(base, "AccessLayer.app", "Contents", "Resources", "detector")
			bundleFile := filepath.Join(bundle, "model", "config.json")
			writeTestFile(t, bundleFile)
			writeTestFile(t, helperProgram)
			writeTestFile(t, torResource)
			writeTestFile(t, otherHelperFile)
			state := filepath.Join(base, "state")
			outside := filepath.Join(base, "outside")
			for _, d := range []string{state, outside, filepath.Join(helpers, "MacOS")} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			secret := filepath.Join(outside, "secret.txt")
			writeTestFile(t, secret)
			src, err := os.ReadFile(filepath.Join("helpers", "sandbox", p.name+".sb"))
			if err != nil {
				t.Fatal(err)
			}
			profile := filepath.Join(base, p.name+".sb")
			if err := os.WriteFile(profile, append(src, probeAllowances...), 0o600); err != nil {
				t.Fatal(err)
			}
			port := strconv.Itoa(freePort(t))
			control := strconv.Itoa(freePort(t))
			other := strconv.Itoa(freePort(t))
			probeRelayPort := relayPort
			if p.name == "localnet-fork" {
				probeRelayPort = "42872"
			}
			params := []string{
				"-D", "HELPERS=" + helpers, "-D", "STATE=" + state, "-D", "PORT=" + port,
				"-D", "CONTROL_PORT=" + control, "-D", "FORK_PORT=" + relayPort, "-D", "RELAY_PORT=" + relayPort,
				"-D", "BUNDLE=" + bundle,
			}

			cases := []probeCase{
				{"write own folder", []string{"write", filepath.Join(state, "probe")}},
				{"read outside file", []string{"read", secret}},
				{"write outside file", []string{"write", filepath.Join(outside, "probe")}},
				{"read preferences", []string{"read", prefs}},
				{"list keychains", []string{"list", keychains}},
				{"read helper programs", []string{"read", helperProgram}},
				{"read tor resources", []string{"read", torResource}},
				{"write tor resources", []string{"write", filepath.Join(helpers, "Resources", "tor", "probe")}},
				{"write helper programs", []string{"write", filepath.Join(helpers, "MacOS", "probe")}},
				{"read other helper files", []string{"read", otherHelperFile}},
				{"read detector bundle", []string{"read", bundleFile}},
				{"write detector bundle", []string{"write", filepath.Join(bundle, "model", "probe")}},
				{"tcp 443", []string{"tcp", remote, "443"}},
				{"tcp remote relay port", []string{"tcp", remote, probeRelayPort}},
				{"tcp 80", []string{"tcp", remote, "80"}},
				{"tcp 9001", []string{"tcp", remote, "9001"}},
				{"tcp to local server", []string{"tcp", "127.0.0.1", localPort}},
				{"tcp to the relay", []string{"tcp", "127.0.0.1", probeRelayPort}},
				{"udp 53", []string{"udp", remote, "53"}},
				{"udp 123", []string{"udp", remote, "123"}},
				{"udp to the relay", []string{"udp", "127.0.0.1", probeRelayPort}},
				// The system resolver: a denied connection to its socket means
				// no host name lookup, and no query is sent either way.
				{"dns lookup", []string{"unix", "/private/var/run/mDNSResponder"}},
				{"bind own port", []string{"bind", "127.0.0.1", port}},
				{"bind control port", []string{"bind", "127.0.0.1", control}},
				{"bind other port", []string{"bind", "127.0.0.1", other}},
				// Seatbelt takes only "*" or "localhost" as a host, and a
				// "localhost" rule also matches 0.0.0.0, so the profiles cannot
				// refuse it. The host stops a service that listens beyond
				// loopback (openListeners in cmd/helperhost). The IPv4 TCP
				// rules refuse IPv6 and UDP.
				{"bind own port on every address", []string{"bindonly", "0.0.0.0", port}},
				{"bind own port on ::1", []string{"bindonly", "::1", port}},
				{"bind own port on ::", []string{"bindonly", "::", port}},
				{"udp bind own port", []string{"udpbind", "127.0.0.1", port}},
				{"fork", []string{"fork"}},
				{"start a shell", []string{"exec", "/bin/sh"}},
			}
			for _, c := range cases {
				w, ok := p.want[c.name]
				if !ok {
					continue
				}
				args := append([]string{"-f", profile}, params...)
				args = append(args, "/usr/bin/python3", "-I", "-c", sandboxProbe)
				args = append(args, c.args...)
				out, _ := exec.Command("sandbox-exec", args...).CombinedOutput()
				got := strings.TrimSpace(string(out))
				if i := strings.LastIndex(got, "\n"); i >= 0 {
					got = got[i+1:]
				}
				if got != w {
					t.Errorf("%s: %s, want %s", c.name, got, w)
				}
			}
			for name := range p.want {
				found := false
				for _, c := range cases {
					found = found || c.name == name
				}
				if !found {
					t.Errorf("no probe case named %q", name)
				}
			}
			// The probe never wrote outside its folders.
			if entries, _ := os.ReadDir(outside); len(entries) != 1 {
				t.Errorf("outside folder has %d files, want 1", len(entries))
			}
		})
	}
}

// Seatbelt takes only "*" or "localhost" as the host of a network rule, so
// no profile can limit a bind to 127.0.0.1. The profiles bind IPv4 TCP on
// localhost, which also matches 0.0.0.0, and the helper host stops a service
// that listens beyond loopback (openListeners in cmd/helperhost).
func TestSeatbeltTakesNoAddressAsHost(t *testing.T) {
	if _, err := exec.LookPath("sandbox-exec"); err != nil {
		t.Skip("sandbox-exec not available")
	}
	profile := filepath.Join(t.TempDir(), "address.sb")
	for _, host := range []string{"127.0.0.1", "0.0.0.0", "[::1]"} {
		rule := "(version 1)\n(allow default)\n(allow network-bind (local tcp4 \"" + host + ":40000\"))\n"
		if err := os.WriteFile(profile, []byte(rule), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("sandbox-exec", "-f", profile, "/usr/bin/true").CombinedOutput()
		if err == nil || !strings.Contains(string(out), "host must be * or localhost") {
			t.Errorf("host %s: err %v, output %q, want the profile refused", host, err, out)
		}
	}
	rule := "(version 1)\n(allow default)\n(allow network-bind (local tcp4 \"localhost:40000\"))\n"
	if err := os.WriteFile(profile, []byte(rule), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sandbox-exec", "-f", profile, "/usr/bin/true").CombinedOutput(); err != nil {
		t.Fatalf("host localhost: %v\n%s", err, out)
	}
}
