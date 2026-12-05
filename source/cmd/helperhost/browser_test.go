//go:build darwin

package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func goodBrowser() browserRequest {
	return browserRequest{BundleID: "com.brave.Browser", Fragment: hex64, TorPort: 19050}
}

func TestBrowserRequestAcceptsOnlyListedBrowsersAFragmentAndAPort(t *testing.T) {
	if err := goodBrowser().validate(); err != nil {
		t.Fatalf("good request refused: %v", err)
	}
	for name, change := range map[string]func(*browserRequest){
		"Safari":             func(b *browserRequest) { b.BundleID = "com.apple.Safari" },
		"bundle with a flag": func(b *browserRequest) { b.BundleID = "com.google.Chrome --args" },
		"empty bundle":       func(b *browserRequest) { b.BundleID = "" },
		"short fragment":     func(b *browserRequest) { b.Fragment = hex32 },
		"upper-case":         func(b *browserRequest) { b.Fragment = strings.ToUpper(hex64) },
		"fragment with a flag": func(b *browserRequest) {
			b.Fragment = hex64[:60] + " --x"
		},
		"fragment with a path": func(b *browserRequest) { b.Fragment = "@evil.example/" + hex64[:50] },
		"empty fragment":       func(b *browserRequest) { b.Fragment = "" },
		"port 0":               func(b *browserRequest) { b.TorPort = 0 },
		"negative port":        func(b *browserRequest) { b.TorPort = -1 },
		"port too big":         func(b *browserRequest) { b.TorPort = 65536 },
	} {
		b := goodBrowser()
		change(&b)
		if err := b.validate(); refusalCode(err) != codeBadRequest {
			t.Errorf("%s: %v, want bad_request", name, err)
		}
	}
}

func TestTorBrowserArgvIsFixed(t *testing.T) {
	got := torBrowserArgv(goodBrowser(), "/Users/test")
	want := []string{
		"-n", "-b", "com.brave.Browser", "--args",
		"--proxy-server=socks5://127.0.0.1:19050",
		"--host-resolver-rules=MAP * ~NOTFOUND , EXCLUDE 127.0.0.1",
		"--user-data-dir=/Users/test/Library/Application Support/AccessLayer Tor Browser",
		"--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
		"--no-first-run",
		"--no-default-browser-check",
		"http://127.0.0.1:42871/#" + hex64,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("argv = %q\nwant %q", got, want)
	}
}

// The launch runs /usr/bin/open once with the fixed argv; a refused request runs nothing,
// and a browser that does not start is browser_failed: nothing else is opened.
func TestBrowserLauncherOpens(t *testing.T) {
	var runs [][]string
	l := browserLauncher{home: "/Users/test", run: func(_ context.Context, name string, argv []string) error {
		runs = append(runs, append([]string{name}, argv...))
		return nil
	}}
	if err := l.open(goodBrowser()); err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0][0] != "/usr/bin/open" || !slices.Equal(runs[0][1:], torBrowserArgv(goodBrowser(), "/Users/test")) {
		t.Fatalf("runs = %q", runs)
	}
	bad := goodBrowser()
	bad.TorPort = 0
	if err := l.open(bad); refusalCode(err) != codeBadRequest || len(runs) != 1 {
		t.Fatalf("bad request: %v, %d runs", err, len(runs))
	}
	failing := browserLauncher{home: "/Users/test", run: func(context.Context, string, []string) error { return errors.New("exit status 1") }}
	if err := failing.open(goodBrowser()); refusalCode(err) != codeBrowserFailed {
		t.Fatalf("failed launch: %v, want browser_failed", err)
	}
	if err := (browserLauncher{run: l.run}).open(goodBrowser()); refusalCode(err) != codeBrowserFailed || len(runs) != 1 {
		t.Fatalf("no home: %v, %d runs", err, len(runs))
	}
}

// open_browser carries only its browser object, and a browser object only its three
// fields: no address, path or argument of the app's choosing.
func TestOpenBrowserRequestShape(t *testing.T) {
	browser := `{"bundleId":"com.brave.Browser","fragment":"` + hex64 + `","torPort":19050}`
	req, err := readOne(`{"id":7,"op":"open_browser","browser":` + browser + "}\n")
	if err != nil || req.validate() != nil || req.Browser == nil || req.Browser.TorPort != 19050 {
		t.Fatalf("good request: %+v, %v", req, err)
	}
	extra := func(field string) string {
		return `{"id":7,"op":"open_browser","browser":{"bundleId":"com.brave.Browser","fragment":"` + hex64 + `","torPort":19050,` + field + `}}`
	}
	for _, line := range []string{
		`{"id":7,"op":"open_browser"}`,
		`{"id":7,"op":"open_browser","service":"tor","browser":` + browser + `}`,
		`{"id":7,"op":"open_browser","apply":{"service":"tor","on":true},"browser":` + browser + `}`,
		`{"id":7,"op":"status","browser":` + browser + `}`,
		`{"id":7,"op":"restart","service":"tor","browser":` + browser + `}`,
		extra(`"argv":["--x"]`),
		extra(`"profile":"/tmp"`),
		extra(`"url":"http://evil.example/"`),
		extra(`"torSocks":"10.0.0.1:9050"`),
		`{"id":7,"op":"open_browser","browser":{"bundleId":"com.brave.Browser","fragment":"` + hex64 + `","torPort":"19050"}}`,
	} {
		req, err := readOne(line + "\n")
		if err == nil {
			err = req.validate()
		}
		if refusalCode(err) != codeBadRequest {
			t.Errorf("%s: %v, want bad_request", line, err)
		}
	}
}

// A leased connection's open_browser reaches the launcher, and a launch the host cannot
// make answers browser_failed.
func TestLeaseAnswersOpenBrowser(t *testing.T) {
	var runs int
	fail := false
	s := &leaseServer{browser: browserLauncher{home: "/Users/test", run: func(context.Context, string, []string) error {
		runs++
		if fail {
			return errors.New("exit status 1")
		}
		return nil
	}}}
	leased := true
	b := goodBrowser()
	if resp := s.answer(request{ID: 3, Op: opOpenBrowser, Browser: &b}, &leased); !resp.OK || resp.ID != 3 || runs != 1 {
		t.Fatalf("open_browser: %+v, %d runs", resp, runs)
	}
	fail = true
	if resp := s.answer(request{ID: 4, Op: opOpenBrowser, Browser: &b}, &leased); resp.OK || resp.Code != codeBrowserFailed {
		t.Fatalf("failed launch: %+v, want browser_failed", resp)
	}
	leased = false
	if resp := s.answer(request{ID: 5, Op: opOpenBrowser, Browser: &b}, &leased); resp.OK || runs != 2 {
		t.Fatalf("open_browser before the lease: %+v, %d runs", resp, runs)
	}
}
