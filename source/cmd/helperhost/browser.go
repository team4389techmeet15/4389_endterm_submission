//go:build darwin

package main

import (
	"context"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

// The wallet browser through Tor (DA-83). The sandboxed app cannot pass arguments to an
// app it opens: macOS ignores NSWorkspace.OpenConfiguration.arguments for a sandboxed
// caller. So the app asks the host, which runs outside the sandbox, to open the wallet
// browser as a new instance with its own profile and the Tor SOCKS5 proxy. The host
// builds every argument itself from three checked values; nothing else of the request
// reaches argv.

// torBrowsers are the Chromium browsers that honor --proxy-server, so every connection of
// the profile, extensions included, goes through the proxy.
var torBrowsers = map[string]bool{
	"com.google.Chrome": true, "com.brave.Browser": true, "com.microsoft.edgemac": true,
	"org.chromium.Chromium": true, "com.vivaldi.Vivaldi": true, "com.operasoftware.Opera": true,
}

// bridgeOrigin is the only origin the host opens: the app's loopback wallet bridge (DA-14).
// The request carries no address (TestProtocolHasNoTokenOrPID): the host builds the page
// address from the bridge's fragment and the proxy address from a loopback port.
const bridgeOrigin = "http://127.0.0.1:42871"

// openBrowserTimeout bounds one launch through /usr/bin/open.
const openBrowserTimeout = 30 * time.Second

const codeBrowserFailed = "browser_failed"

type browserRequest struct {
	BundleID string `json:"bundleId"`
	// Fragment is the bridge's one-time bootstrap value: the page opens at
	// http://127.0.0.1:42871/#<fragment>.
	Fragment string `json:"fragment"`
	// TorPort is the loopback port of the app's Tor SOCKS5 proxy.
	TorPort int `json:"torPort"`
}

func (b browserRequest) validate() error {
	if !torBrowsers[b.BundleID] {
		return refuse(codeBadRequest, "browser.bundleId is not a supported Chromium browser")
	}
	if !isLowerHex64(b.Fragment) {
		return refuse(codeBadRequest, "browser.fragment is not 64 lowercase hex digits")
	}
	if b.TorPort < 1 || b.TorPort > 65535 {
		return refuse(codeBadRequest, "browser.torPort is not a port from 1 to 65535")
	}
	return nil
}

func isLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// torBrowserProfile is the browser profile of the wallet browser through Tor, in the
// user's real home folder. The host picks it; no request names a path.
func torBrowserProfile(home string) string {
	return filepath.Join(home, "Library", "Application Support", "AccessLayer Tor Browser")
}

// torBrowserArgv is the argv of /usr/bin/open for b. -n starts a new instance, so the
// arguments apply. The proxy carries every connection; host-resolver-rules stops every
// local DNS lookup, so names resolve only through Tor; loopback (the bridge) stays direct,
// as Chromium bypasses the proxy for it.
func torBrowserArgv(b browserRequest, home string) []string {
	return []string{
		"-n", "-b", b.BundleID, "--args",
		"--proxy-server=socks5://127.0.0.1:" + strconv.Itoa(b.TorPort),
		"--host-resolver-rules=MAP * ~NOTFOUND , EXCLUDE 127.0.0.1",
		"--user-data-dir=" + torBrowserProfile(home),
		"--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
		"--no-first-run",
		"--no-default-browser-check",
		bridgeOrigin + "/#" + b.Fragment,
	}
}

// browserLauncher opens the wallet browser through Tor.
type browserLauncher struct {
	home string
	// run starts name with argv and waits for it; tests replace it.
	run func(ctx context.Context, name string, argv []string) error
}

func execRun(ctx context.Context, name string, argv []string) error {
	cmd := exec.CommandContext(ctx, name, argv...)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	return cmd.Run()
}

// open checks b and starts the browser. A browser that cannot start is refused with
// browser_failed; the host never opens the page another way.
func (l browserLauncher) open(b browserRequest) error {
	if err := b.validate(); err != nil {
		return err
	}
	if l.home == "" || !filepath.IsAbs(l.home) {
		return refuse(codeBrowserFailed, "no home folder for the browser profile")
	}
	run := l.run
	if run == nil {
		run = execRun
	}
	ctx, cancel := context.WithTimeout(context.Background(), openBrowserTimeout)
	defer cancel()
	if err := run(ctx, "/usr/bin/open", torBrowserArgv(b, l.home)); err != nil {
		return refuse(codeBrowserFailed, "the browser did not start")
	}
	return nil
}
