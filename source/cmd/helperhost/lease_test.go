//go:build darwin

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const (
	replyBusy       = `{"id":0,"ok":false,"code":"busy"}`
	replyForbidden  = `{"id":0,"ok":false,"code":"forbidden"}`
	replyBadRequest = `{"id":0,"ok":false,"code":"bad_request"}`
	// leaseLine is the first request on a lease. send replaces @nonce@.
	leaseLine = `{"id":1,"nonce":"@nonce@","op":"lease"}`
	// preWritten is a lease request written before the host's first line,
	// so it cannot carry the nonce.
	preWritten = `{"id":1,"op":"lease"}`
	waitLimit  = 5 * time.Second
)

// shortTempDir is a folder for Unix sockets. Paths under t.TempDir() pass the
// 104-byte sun_path limit on macOS.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "hh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// fakeSupervisor records each call, and the host's exit, in order.
type fakeSupervisor struct {
	mu     sync.Mutex
	events []string
}

func (f *fakeSupervisor) record(event string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, event)
}

func (f *fakeSupervisor) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.events)
}

// apply refuses Helios with bad_settings, so the test sees the code pass through.
func (f *fakeSupervisor) apply(a applyRequest) error {
	f.record(fmt.Sprintf("apply %s %t %d", a.Service, a.On, a.ChainID))
	if a.Service == serviceHelios {
		return refuse(codeBadSettings, "helios refused by the fake")
	}
	return nil
}

// restart fails the detector with an error that is not a refusal.
func (f *fakeSupervisor) restart(service string) error {
	f.record("restart " + service)
	if service == serviceDetector {
		return errors.New("the fake cannot restart the detector")
	}
	return nil
}

func (f *fakeSupervisor) snapshot() []serviceStatus {
	f.record("snapshot")
	return []serviceStatus{{Service: serviceTor, State: stateReady, Addr: "127.0.0.1:49201", Progress: 100}}
}

func (f *fakeSupervisor) stopAll() { f.record("stopAll") }

type testHost struct {
	sock  string
	sup   *fakeSupervisor
	exits chan int
}

type verifier = func(*net.UnixConn) (peerToken, error)

func allowAll(*net.UnixConn) (peerToken, error) { return peerToken{1}, nil }

// passFirst verifies the first n checks of each connection as peerToken{1}.
// Every later check fails, or names another process when otherProcess is set.
func passFirst(n int, otherProcess bool) verifier {
	var mu sync.Mutex
	calls := map[*net.UnixConn]int{}
	return func(c *net.UnixConn) (peerToken, error) {
		mu.Lock()
		defer mu.Unlock()
		calls[c]++
		switch {
		case calls[c] <= n:
			return peerToken{1}, nil
		case otherProcess:
			return peerToken{2}, nil
		default:
			return peerToken{}, errors.New("the peer is not the app any more")
		}
	}
}

// startHost serves a lease server on a fresh socket until the test ends.
func startHost(t *testing.T, verify verifier) *testHost {
	t.Helper()
	return startHostWithClaim(t, verify, time.Hour)
}

// startHostWithClaim is startHost with a claim window of claimWait.
func startHostWithClaim(t *testing.T, verify verifier, claimWait time.Duration) *testHost {
	t.Helper()
	h := &testHost{
		sock:  filepath.Join(shortTempDir(t), "hh.sock"),
		sup:   &fakeSupervisor{},
		exits: make(chan int, 4),
	}
	ln, err := net.Listen("unix", h.sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &leaseServer{verify: verify, sup: h.sup, claimWait: claimWait, exit: func(code int) {
		h.sup.record(fmt.Sprintf("exit(%d)", code))
		h.exits <- code
	}}
	done := make(chan struct{})
	go func() {
		srv.serve(ln)
		close(done)
	}()
	t.Cleanup(func() {
		ln.Close()
		select {
		case <-done:
		case <-time.After(waitLimit):
			t.Error("serve did not return after its listener closed")
		}
	})
	return h
}

func (h *testHost) waitExit(t *testing.T) int {
	t.Helper()
	select {
	case code := <-h.exits:
		return code
	case <-time.After(waitLimit):
		t.Fatal("the host did not exit")
		return -1
	}
}

// assertNoExit checks, after the host answered later requests, that it has
// not exited.
func (h *testHost) assertNoExit(t *testing.T) {
	t.Helper()
	select {
	case code := <-h.exits:
		t.Fatalf("the host exited with %d", code)
	default:
	}
}

// assertLeaseEnded checks that the host stopped every service once and then
// exited with 0, with no other supervisor call, and that it takes no new
// lease.
func (h *testHost) assertLeaseEnded(t *testing.T) {
	t.Helper()
	if code := h.waitExit(t); code != 0 {
		t.Fatalf("exit code %d, want 0", code)
	}
	if got := h.sup.calls(); !slices.Equal(got, []string{"stopAll", "exit(0)"}) {
		t.Fatalf("calls %q, want stopAll once and then exit(0)", got)
	}
	dial(t, h.sock).refused(t, replyBusy)
	if got := h.sup.calls(); len(got) != 2 {
		t.Fatalf("calls after the lease ended: %q", got)
	}
}

type client struct {
	c     net.Conn
	r     *bufio.Reader
	nonce string
}

func dial(t *testing.T, sock string) *client {
	t.Helper()
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return &client{c: c, r: bufio.NewReader(c)}
}

// send writes line with each @nonce@ replaced by the lease nonce.
func (c *client) send(t *testing.T, line string) {
	t.Helper()
	line = strings.ReplaceAll(line, "@nonce@", c.nonce)
	if _, err := io.WriteString(c.c, line+"\n"); err != nil {
		t.Fatalf("send %s: %v", line, err)
	}
}

func (c *client) recv(t *testing.T) string {
	t.Helper()
	_ = c.c.SetReadDeadline(time.Now().Add(waitLimit))
	line, err := c.r.ReadString('\n')
	if err != nil {
		t.Fatalf("read reply: %v (partial %q)", err, line)
	}
	return strings.TrimSuffix(line, "\n")
}

func (c *client) call(t *testing.T, line string) string {
	t.Helper()
	c.send(t, line)
	return c.recv(t)
}

// hello reads the host's first line on a lease connection and keeps its
// nonce.
func (c *client) hello(t *testing.T) {
	t.Helper()
	line := c.recv(t)
	var resp response
	dec := json.NewDecoder(strings.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&resp); err != nil {
		t.Fatalf("hello %s: %v", line, err)
	}
	if !lowerHex(resp.Nonce, 32) || line != `{"id":0,"ok":true,"nonce":"`+resp.Nonce+`"}` {
		t.Fatalf("hello %s, want id 0, ok and a 32-digit lowercase hex nonce", line)
	}
	c.nonce = resp.Nonce
}

// lease reads the hello and takes the lease.
func (c *client) lease(t *testing.T) {
	t.Helper()
	c.hello(t)
	if got := c.call(t, leaseLine); got != `{"id":1,"ok":true}` {
		t.Fatalf("lease: %s", got)
	}
}

// refused writes a lease request before it reads, as a client that cannot
// know the nonce does, and expects the one reply want, then the host
// closing the connection. The host may close before it reads, so a failed
// write is not an error: the reply is already queued.
func (c *client) refused(t *testing.T, want string) {
	t.Helper()
	_, _ = io.WriteString(c.c, preWritten+"\n")
	if got := c.recv(t); got != want {
		t.Fatalf("reply %s, want %s", got, want)
	}
	c.expectClosed(t)
}

func (c *client) expectClosed(t *testing.T) {
	t.Helper()
	_ = c.c.SetReadDeadline(time.Now().Add(waitLimit))
	if b, err := c.r.ReadByte(); err != io.EOF {
		t.Fatalf("connection still open: read %q, %v", b, err)
	}
}

func TestLeaseSendsAFreshNonceFirst(t *testing.T) {
	var nonces []string
	for range 2 {
		h := startHost(t, allowAll)
		a := dial(t, h.sock)
		a.hello(t)
		nonces = append(nonces, a.nonce)
	}
	if nonces[0] == nonces[1] {
		t.Fatalf("two leases got the same nonce %s", nonces[0])
	}
}

func TestOneLeaseAtATime(t *testing.T) {
	h := startHost(t, allowAll)
	a := dial(t, h.sock)
	a.lease(t)
	dial(t, h.sock).refused(t, replyBusy)
	dial(t, h.sock).refused(t, replyBusy)

	// The lease still serves, and the refused connections stopped nothing.
	if got := a.call(t, `{"id":2,"nonce":"@nonce@","op":"status"}`); !strings.HasPrefix(got, `{"id":2,"ok":true,"services":[`) {
		t.Fatalf("status after busy: %s", got)
	}
	if got := h.sup.calls(); !slices.Equal(got, []string{"snapshot"}) {
		t.Fatalf("supervisor calls %q, want only the snapshot", got)
	}
	h.assertNoExit(t)
}

func TestLeaseCloseStopsEveryServiceAndExits(t *testing.T) {
	for _, tc := range []struct {
		name   string
		verify verifier
		end    func(t *testing.T, c *client)
	}{
		{"close after lease", allowAll, func(t *testing.T, c *client) {
			c.lease(t)
			c.c.Close()
		}},
		{"close before lease", allowAll, func(t *testing.T, c *client) {
			c.c.Close()
		}},
		{"half close", allowAll, func(t *testing.T, c *client) {
			c.lease(t)
			if err := c.c.(*net.UnixConn).CloseWrite(); err != nil {
				t.Fatal(err)
			}
			c.expectClosed(t)
		}},
		{"oversized line", allowAll, func(t *testing.T, c *client) {
			c.lease(t)
			// The host stops reading part way, so the rest of the write can fail.
			go io.WriteString(c.c, strings.Repeat("a", maxLine+1)+"\n")
			if got := c.recv(t); got != replyBadRequest {
				t.Fatalf("oversized line: %s", got)
			}
			c.expectClosed(t)
		}},
		// A request written before the host's first line has no nonce. Its
		// writer may since have run exec, so the token would name new code.
		{"pre-written request", allowAll, func(t *testing.T, c *client) {
			c.send(t, preWritten)
			c.hello(t)
			c.expectClosed(t)
		}},
		{"missing nonce", allowAll, func(t *testing.T, c *client) {
			c.lease(t)
			c.send(t, `{"id":2,"op":"status"}`)
			c.expectClosed(t)
		}},
		{"wrong nonce", allowAll, func(t *testing.T, c *client) {
			c.lease(t)
			wrong := []byte(c.nonce)
			wrong[0] ^= 1
			c.send(t, `{"id":2,"nonce":"`+string(wrong)+`","op":"status"}`)
			c.expectClosed(t)
		}},
		{"nonce in upper case", allowAll, func(t *testing.T, c *client) {
			c.lease(t)
			c.send(t, `{"id":2,"nonce":"`+strings.ToUpper(c.nonce)+`","op":"status"}`)
			c.expectClosed(t)
		}},
		{"wrong nonce on the first request", allowAll, func(t *testing.T, c *client) {
			c.hello(t)
			c.send(t, `{"id":1,"nonce":"00000000000000000000000000000000","op":"lease"}`)
			c.expectClosed(t)
		}},
		{"malformed line", allowAll, func(t *testing.T, c *client) {
			c.lease(t)
			c.send(t, `not json "@nonce@"`)
			c.expectClosed(t)
		}},
		{"unknown field", allowAll, func(t *testing.T, c *client) {
			c.lease(t)
			c.send(t, `{"id":2,"nonce":"@nonce@","op":"status","pid":1}`)
			c.expectClosed(t)
		}},
		{"peer check fails on the first request", passFirst(1, false), func(t *testing.T, c *client) {
			c.hello(t)
			c.send(t, leaseLine)
			c.expectClosed(t)
		}},
		{"peer check fails after the lease", passFirst(2, false), func(t *testing.T, c *client) {
			c.lease(t)
			c.send(t, `{"id":2,"nonce":"@nonce@","op":"apply","apply":{"service":"tor","on":true}}`)
			c.expectClosed(t)
		}},
		{"peer is another process", passFirst(2, true), func(t *testing.T, c *client) {
			c.lease(t)
			c.send(t, `{"id":2,"nonce":"@nonce@","op":"status"}`)
			c.expectClosed(t)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := startHost(t, tc.verify)
			tc.end(t, dial(t, h.sock))
			h.assertLeaseEnded(t)
		})
	}
}

func TestLeaseRequests(t *testing.T) {
	h := startHost(t, allowAll)
	a := dial(t, h.sock)
	a.hello(t)
	status := `"services":[{"service":"tor","state":"ready","addr":"127.0.0.1:49201","progress":100}]`
	for _, step := range []struct{ send, want string }{
		{`{"id":1,"nonce":"@nonce@","op":"status"}`, `{"id":1,"ok":false,"code":"bad_request"}`},
		{`{"id":2,"nonce":"@nonce@","op":"apply","apply":{"service":"tor","on":true}}`, `{"id":2,"ok":false,"code":"bad_request"}`},
		{`{"id":3,"nonce":"@nonce@","op":"lease"}`, `{"id":3,"ok":true}`},
		{`{"id":4,"nonce":"@nonce@","op":"lease"}`, `{"id":4,"ok":false,"code":"bad_request"}`},
		{`{"id":5,"nonce":"@nonce@","op":"status"}`, `{"id":5,"ok":true,` + status + `}`},
		{`{"id":6,"nonce":"@nonce@","op":"apply","apply":{"service":"sim","on":true,"chainId":31337}}`, `{"id":6,"ok":true}`},
		{`{"id":7,"op":"restart","service":"sim","nonce":"@nonce@"}`, `{"id":7,"ok":true}`},
		{`{"id":8,"nonce":"@nonce@","op":"apply","apply":{"service":"sim","on":true,"chainId":1}}`, `{"id":8,"ok":false,"code":"bad_settings"}`},
		{`{"id":9,"nonce":"@nonce@","op":"restart","service":"llama"}`, `{"id":9,"ok":false,"code":"unknown_service"}`},
		{`{"id":10,"nonce":"@nonce@","op":"apply","apply":{"service":"helios"}}`, `{"id":10,"ok":false,"code":"bad_settings"}`},
		{`{"id":11,"nonce":"@nonce@","op":"restart","service":"detector"}`, `{"id":11,"ok":false,"code":"bad_request"}`},
		{`{"id":12,"nonce":"@nonce@","op":"exec"}`, `{"id":12,"ok":false,"code":"bad_request"}`},
		{`{"id":13,"nonce":"@nonce@","op":"status"}`, `{"id":13,"ok":true,` + status + `}`},
	} {
		if got := a.call(t, step.send); got != step.want {
			t.Errorf("%s:\n got %s\nwant %s", step.send, got, step.want)
		}
	}
	want := []string{"snapshot", "apply sim true 31337", "restart sim", "apply helios false 0", "restart detector", "snapshot"}
	if got := h.sup.calls(); !slices.Equal(got, want) {
		t.Fatalf("supervisor calls:\n got %q\nwant %q", got, want)
	}
	h.assertNoExit(t)
}

func TestUnverifiedPeerCannotTouchTheLease(t *testing.T) {
	var mu sync.Mutex
	var app *net.UnixConn
	h := startHost(t, func(c *net.UnixConn) (peerToken, error) {
		mu.Lock()
		defer mu.Unlock()
		if app == nil {
			app = c
		}
		if c != app {
			return peerToken{}, errors.New("not the app")
		}
		return peerToken{1}, nil
	})
	a := dial(t, h.sock)
	a.lease(t)
	dial(t, h.sock).refused(t, replyForbidden)
	dial(t, h.sock).refused(t, replyForbidden)
	if got := a.call(t, `{"id":2,"nonce":"@nonce@","op":"restart","service":"tor"}`); got != `{"id":2,"ok":true}` {
		t.Fatalf("restart on the lease: %s", got)
	}
	if got := h.sup.calls(); !slices.Equal(got, []string{"restart tor"}) {
		t.Fatalf("supervisor calls %q", got)
	}
	h.assertNoExit(t)
}

// A slow check of one connection must not hold back the check of another,
// so the order of checks cannot decide which connection gets the lease.
func TestSlowPeerCheckDoesNotBlockOthers(t *testing.T) {
	var mu sync.Mutex
	var slow *net.UnixConn
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	releaseSlow := func() { once.Do(func() { close(release) }) }
	h := startHost(t, func(c *net.UnixConn) (peerToken, error) {
		mu.Lock()
		first := slow == nil
		if first {
			slow = c
		}
		isSlow := c == slow
		mu.Unlock()
		if first {
			close(started)
		}
		if isSlow {
			<-release
		}
		return peerToken{1}, nil
	})
	t.Cleanup(releaseSlow)

	pending := dial(t, h.sock)
	select {
	case <-started:
	case <-time.After(waitLimit):
		t.Fatal("the first check did not start")
	}
	b := dial(t, h.sock)
	b.lease(t)
	releaseSlow()
	pending.refused(t, replyBusy)
	if got := b.call(t, `{"id":2,"nonce":"@nonce@","op":"status"}`); !strings.HasPrefix(got, `{"id":2,"ok":true`) {
		t.Fatalf("status: %s", got)
	}
	h.assertNoExit(t)
}

// The nonce never reaches the host log.
func TestNonceNeverLogged(t *testing.T) {
	var buf safeBuffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })

	h := startHost(t, allowAll)
	a := dial(t, h.sock)
	a.lease(t)
	a.call(t, `{"id":2,"nonce":"@nonce@","op":"apply","apply":{"service":"sim","on":true,"chainId":1}}`)
	a.call(t, `{"id":3,"nonce":"@nonce@","op":"lease"}`)
	a.send(t, `{"id":4,"nonce":"@nonce@x","op":"status"}`)
	a.expectClosed(t)
	h.waitExit(t)
	out := buf.String()
	if !strings.Contains(out, "lease closed") {
		t.Fatalf("the log capture missed the lease lines:\n%s", out)
	}
	for _, part := range []string{a.nonce[:16], a.nonce[16:]} {
		if strings.Contains(out, part) {
			t.Fatalf("the log holds the nonce:\n%s", out)
		}
	}
}

type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestSecondHostWaitsForLock(t *testing.T) {
	path := filepath.Join(shortTempDir(t), "hh.sock")
	lock := holdLock(t, path+".lock")
	// A stale socket from a crashed host.
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	release := time.AfterFunc(300*time.Millisecond, func() { lock.Close() })
	defer release.Stop()

	start := time.Now()
	ln, err := listenRetrying(path, 15*time.Second)
	waited := time.Since(start)
	if err != nil {
		t.Fatalf("listenRetrying: %v", err)
	}
	defer ln.Close()
	if waited < 300*time.Millisecond {
		t.Fatalf("listenRetrying returned after %v, before the lock was released", waited)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Type() != os.ModeSocket || st.Mode().Perm()&0o077 != 0 {
		t.Fatalf("socket mode %v, want an owner-only socket", st.Mode())
	}
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("dial the new listener: %v", err)
	}
	c.Close()
}

func TestListenRetryingGivesUpAndReleasesOnClose(t *testing.T) {
	path := filepath.Join(shortTempDir(t), "hh.sock")
	lock := holdLock(t, path+".lock")
	if ln, err := listenRetrying(path, 200*time.Millisecond); err == nil {
		ln.Close()
		t.Fatal("listenRetrying bound while another host holds the lock")
	}
	lock.Close()

	ln, err := listenRetrying(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	// While the listener is open, its lock stays held.
	if f, err := tryLock(path + ".lock"); err == nil {
		f.Close()
		t.Fatal("the lock is free while the listener is open")
	}
	ln.Close()
	f, err := tryLock(path + ".lock")
	if err != nil {
		t.Fatalf("lock after close: %v", err)
	}
	f.Close()
}

func tryLock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func holdLock(t *testing.T, path string) *os.File {
	t.Helper()
	f, err := tryLock(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func TestHostExitsWithoutLeaseInClaimWindow(t *testing.T) {
	t.Run("no connection", func(t *testing.T) {
		h := startHostWithClaim(t, allowAll, 100*time.Millisecond)
		h.assertLeaseEnded(t)
	})
	t.Run("only refused peers", func(t *testing.T) {
		h := startHostWithClaim(t, func(*net.UnixConn) (peerToken, error) {
			return peerToken{}, errors.New("not the app")
		}, 300*time.Millisecond)
		dial(t, h.sock).refused(t, replyForbidden)
		if code := h.waitExit(t); code != 0 {
			t.Fatalf("exit code %d, want 0", code)
		}
		if got := h.sup.calls(); !slices.Equal(got, []string{"stopAll", "exit(0)"}) {
			t.Fatalf("calls %q, want stopAll once and then exit(0)", got)
		}
	})
}

func TestLeaseInClaimWindowKeepsTheHost(t *testing.T) {
	h := startHostWithClaim(t, allowAll, 100*time.Millisecond)
	a := dial(t, h.sock)
	a.lease(t)
	time.Sleep(300 * time.Millisecond)
	if got := a.call(t, `{"id":2,"nonce":"@nonce@","op":"status"}`); !strings.HasPrefix(got, `{"id":2,"ok":true,`) {
		t.Fatalf("status after the claim window: %s", got)
	}
	h.assertNoExit(t)
	if got := h.sup.calls(); !slices.Equal(got, []string{"snapshot"}) {
		t.Fatalf("supervisor calls %q, want only the snapshot", got)
	}
}

// lockSocket takes the lock without creating the socket, so the host can stop
// the services of a crashed host while no app can reach it yet.
func TestLockSocketHoldsTheLockBeforeTheSocketExists(t *testing.T) {
	path := filepath.Join(shortTempDir(t), "hh.sock")
	lock, err := lockSocket(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket after lockSocket: %v, want none", err)
	}
	if f, err := tryLock(path + ".lock"); err == nil {
		f.Close()
		t.Fatal("the lock is free after lockSocket")
	}
	ln, err := listenLocked(path, lock)
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	c.Close()
	ln.Close()
	f, err := tryLock(path + ".lock")
	if err != nil {
		t.Fatalf("lock after close: %v", err)
	}
	f.Close()
}
