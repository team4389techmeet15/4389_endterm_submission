package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// protocolFixture is the request and response fixture shared with the host
// (cmd/helperhost/protocol_test.go). The client's wire types must decode it
// and encode it back to the same bytes.
var protocolFixture = filepath.Join("..", "..", "cmd", "helperhost", "testdata", "protocol.golden.json")

// fixturePlaceholder stands in the fixture for 64 hex digits (team rule 3).
const fixturePlaceholder = "@hex64@"

func readProtocolFixture(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(protocolFixture)
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewPCG(20261127, 9))
	parts := bytes.Split(raw, []byte(fixturePlaceholder))
	if len(parts) == 1 {
		t.Fatalf("%s has no %s placeholder", protocolFixture, fixturePlaceholder)
	}
	out := bytes.Clone(parts[0])
	for _, p := range parts[1:] {
		b := make([]byte, 32)
		for i := range b {
			b[i] = byte(rng.Uint32())
		}
		out = append(append(out, hex.EncodeToString(b)...), p...)
	}
	return out
}

func TestHostClientWireTypesMatchProtocolFixture(t *testing.T) {
	raw := readProtocolFixture(t)
	var g struct {
		Requests  []hostRequest  `json:"requests"`
		Responses []hostResponse `json:"responses"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&g); err != nil {
		t.Fatalf("decode %s: %v", protocolFixture, err)
	}
	out, err := json.MarshalIndent(g, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	out = append(out, '\n')
	if !bytes.Equal(out, raw) {
		t.Fatalf("the client's wire types encode the fixture differently:\n%s", out)
	}

	var applies []ServiceApply
	var statuses []HostServiceStatus
	for _, r := range g.Requests {
		if r.Apply != nil {
			applies = append(applies, *r.Apply)
		}
	}
	for _, r := range g.Responses {
		statuses = append(statuses, r.Services...)
	}
	// A field the fixture never sets has no pinned tag.
	requireFieldsSet(t, g.Requests)
	requireFieldsSet(t, g.Responses)
	requireFieldsSet(t, applies)
	requireFieldsSet(t, statuses)
}

func requireFieldsSet[T any](t *testing.T, vals []T) {
	t.Helper()
	typ := reflect.TypeFor[T]()
	for i := range typ.NumField() {
		if !slices.ContainsFunc(vals, func(v T) bool { return !reflect.ValueOf(v).Field(i).IsZero() }) {
			t.Errorf("the fixture never sets %s.%s", typ.Name(), typ.Field(i).Name)
		}
	}
}

func TestServiceNamesMatchTheHost(t *testing.T) {
	want := []ServiceName{"tor", "sim", "localnet", "helios", "detector"}
	if !slices.Equal(AllServices, want) {
		t.Fatalf("AllServices = %v, want %v", AllServices, want)
	}
}

// fakeHelperHost speaks the host side of the lease protocol over net.Pipe.
type fakeHelperHost struct {
	mu       sync.Mutex
	services []HostServiceStatus
	// hello replaces the first line. Nil sends a hello with a fresh nonce.
	hello *hostResponse
	// refuse answers an apply with this code instead of ok.
	refuse string
	// refuseBrowser answers an open_browser with this code instead of ok.
	refuseBrowser string
	// closeAfter closes each lease after it answers this many requests. Zero never closes.
	closeAfter int
	// onRequest, when set, sees each request before the host answers it, as
	// the real host changes a service's state before it replies.
	onRequest func(hostRequest)
	lines     []string
	requests  []hostRequest
	server    []net.Conn
	nonces    []string
}

func (h *fakeHelperHost) serve(conn net.Conn) {
	defer conn.Close()
	h.mu.Lock()
	h.server = append(h.server, conn)
	hello := h.hello
	nonce := hex.EncodeToString(bytes.Repeat([]byte{byte(len(h.server))}, 16))
	if hello == nil {
		hello = &hostResponse{OK: true, Nonce: nonce}
		h.nonces = append(h.nonces, nonce)
	}
	h.mu.Unlock()
	if err := writeLine(conn, hello); err != nil || !hello.OK {
		return
	}
	r := bufio.NewReader(conn)
	answered := 0
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		var req hostRequest
		dec := json.NewDecoder(strings.NewReader(line))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil || req.Nonce != nonce || req.ID == 0 {
			// The real host ends the lease here.
			return
		}
		h.mu.Lock()
		hook := h.onRequest
		h.mu.Unlock()
		if hook != nil {
			hook(req)
		}
		h.mu.Lock()
		h.lines = append(h.lines, strings.TrimSuffix(line, "\n"))
		h.requests = append(h.requests, req)
		resp := hostResponse{ID: req.ID, OK: true}
		switch req.Op {
		case "status":
			resp.Services = slices.Clone(h.services)
		case "apply":
			if h.refuse != "" {
				resp = hostResponse{ID: req.ID, Code: h.refuse}
			}
		case "open_browser":
			if h.refuseBrowser != "" {
				resp = hostResponse{ID: req.ID, Code: h.refuseBrowser}
			}
		}
		closeAfter := h.closeAfter
		h.mu.Unlock()
		if err := writeLine(conn, resp); err != nil {
			return
		}
		answered++
		if closeAfter > 0 && answered >= closeAfter {
			return
		}
	}
}

func writeLine(w io.Writer, v any) error {
	line, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append(line, '\n'))
	return err
}

func (h *fakeHelperHost) ops() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, r := range h.requests {
		out = append(out, r.Op)
	}
	return out
}

func (h *fakeHelperHost) count(op string) int {
	n := 0
	for _, o := range h.ops() {
		if o == op {
			n++
		}
	}
	return n
}

func (h *fakeHelperHost) applies() []ServiceApply {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []ServiceApply
	for _, r := range h.requests {
		if r.Apply != nil {
			out = append(out, *r.Apply)
		}
	}
	return out
}

func (h *fakeHelperHost) setServices(s ...HostServiceStatus) {
	h.mu.Lock()
	h.services = s
	h.mu.Unlock()
}

// fakeHostPort hands out one pipe to the fake host per connect.
type fakeHostPort struct {
	host *fakeHelperHost
	mu   sync.Mutex
	// connectErr, when set, decides the result of each connect before a pipe is made.
	connectErr func(n int) error
	// block, when set, holds every connect until it is closed.
	block chan struct{}
	// openErr is what every open returns.
	openErr  error
	opens    int
	connects int
}

func (p *fakeHostPort) OpenHelperHost() error {
	p.mu.Lock()
	p.opens++
	p.mu.Unlock()
	return p.openErr
}

func (p *fakeHostPort) ConnectHelperHost() (io.ReadWriteCloser, error) {
	if p.block != nil {
		<-p.block
	}
	p.mu.Lock()
	p.connects++
	n := p.connects
	fn := p.connectErr
	p.mu.Unlock()
	if fn != nil {
		if err := fn(n); err != nil {
			return nil, err
		}
	}
	client, server := net.Pipe()
	go p.host.serve(server)
	return client, nil
}

func (p *fakeHostPort) counts() (opens, connects int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.opens, p.connects
}

func newFakeHostClient(t *testing.T, wait time.Duration) (*hostClient, *fakeHelperHost, *fakeHostPort) {
	t.Helper()
	host := &fakeHelperHost{}
	port := &fakeHostPort{host: host}
	c := newHostClient(port, wait)
	t.Cleanup(func() { _ = c.Close() })
	return c, host, port
}

func TestHostClientLeaseAndSnapshot(t *testing.T) {
	c, host, port := newFakeHostClient(t, 2*time.Second)
	host.setServices(
		HostServiceStatus{Service: ServiceTor, State: "ready", Addr: "127.0.0.1:49201", Progress: 100},
		HostServiceStatus{Service: ServiceSim, State: "starting"},
	)
	snap, err := c.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got := snap.Services[ServiceTor]; got.State != "ready" || got.Addr != "127.0.0.1:49201" || got.Progress != 100 {
		t.Fatalf("tor status = %+v", got)
	}
	if got := snap.Services[ServiceSim]; got.State != "starting" {
		t.Fatalf("sim status = %+v", got)
	}
	if _, err := c.Snapshot(t.Context()); err != nil {
		t.Fatal(err)
	}
	host.mu.Lock()
	lines := slices.Clone(host.lines)
	nonce := host.nonces[0]
	host.mu.Unlock()
	want := []string{
		`{"id":1,"nonce":"` + nonce + `","op":"lease"}`,
		`{"id":2,"nonce":"` + nonce + `","op":"status"}`,
		`{"id":3,"nonce":"` + nonce + `","op":"status"}`,
	}
	if !slices.Equal(lines, want) {
		t.Fatalf("request lines =\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	if opens, connects := port.counts(); opens != 0 || connects != 1 {
		t.Fatalf("opens, connects = %d, %d; want one connect to a running host and no open", opens, connects)
	}
}

func TestHostClientUnverifiedSendsNothing(t *testing.T) {
	c, host, port := newFakeHostClient(t, 2*time.Second)
	port.connectErr = func(int) error { return ErrHelperHostUnverified }
	if _, err := c.Snapshot(t.Context()); !errors.Is(err, ErrHelperHostUnverified) {
		t.Fatalf("Snapshot = %v, want ErrHelperHostUnverified", err)
	}
	if err := c.Apply(t.Context(), ServiceApply{Service: ServiceTor, On: true}); !errors.Is(err, ErrHelperHostUnverified) {
		t.Fatalf("Apply = %v, want ErrHelperHostUnverified", err)
	}
	host.mu.Lock()
	conns, lines := len(host.server), len(host.lines)
	host.mu.Unlock()
	opens, _ := port.counts()
	if conns != 0 || lines != 0 || opens != 0 {
		t.Fatalf("connections %d, lines %d, opens %d; an unverified host must get nothing", conns, lines, opens)
	}
}

func TestHostClientWaitsAfterOpen(t *testing.T) {
	c, _, port := newFakeHostClient(t, 2*time.Second)
	var mu sync.Mutex
	var openedAt time.Time
	port.connectErr = func(int) error {
		port.mu.Lock()
		opens := port.opens
		port.mu.Unlock()
		mu.Lock()
		defer mu.Unlock()
		if opens == 0 {
			return ErrHelperHostNotRunning
		}
		if openedAt.IsZero() {
			openedAt = time.Now()
		}
		if time.Since(openedAt) < 300*time.Millisecond {
			return ErrHelperHostNotRunning
		}
		return nil
	}
	if _, err := c.Snapshot(t.Context()); err != nil {
		t.Fatalf("Snapshot after open: %v", err)
	}
	if opens, connects := port.counts(); opens != 1 || connects < 3 {
		t.Fatalf("opens, connects = %d, %d; want one open and retried connects", opens, connects)
	}
}

func TestHostClientGivesUpAfterWait(t *testing.T) {
	c, _, port := newFakeHostClient(t, 300*time.Millisecond)
	port.connectErr = func(int) error { return ErrHelperHostNotRunning }
	start := time.Now()
	if _, err := c.Snapshot(t.Context()); !errors.Is(err, ErrHelperHostNotRunning) {
		t.Fatalf("Snapshot = %v, want ErrHelperHostNotRunning", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("Snapshot took %v with a 300 ms wait", d)
	}
	if opens, _ := port.counts(); opens != 1 {
		t.Fatalf("opens = %d, want 1", opens)
	}
}

func TestHostClientBusyHostIsRetriedThenReported(t *testing.T) {
	c, host, _ := newFakeHostClient(t, 300*time.Millisecond)
	host.hello = &hostResponse{Code: "busy"}
	if _, err := c.Snapshot(t.Context()); !errors.Is(err, ErrHelperHostBusy) {
		t.Fatalf("Snapshot = %v, want ErrHelperHostBusy", err)
	}
	host.mu.Lock()
	conns := len(host.server)
	host.mu.Unlock()
	if conns < 2 {
		t.Fatalf("connections = %d; a busy host must be tried again within the wait", conns)
	}
}

func TestHostClientForbiddenIsNotRetried(t *testing.T) {
	c, host, port := newFakeHostClient(t, 2*time.Second)
	host.hello = &hostResponse{Code: "forbidden"}
	if _, err := c.Snapshot(t.Context()); err == nil || errors.Is(err, ErrHelperHostBusy) {
		t.Fatalf("Snapshot = %v, want a refusal", err)
	}
	if _, connects := port.counts(); connects != 1 {
		t.Fatalf("connects = %d, want 1", connects)
	}
}

func TestHostClientReopensAfterHostExit(t *testing.T) {
	c, host, port := newFakeHostClient(t, 2*time.Second)
	reopened := make(chan struct{}, 4)
	c.onReopen(func() { reopened <- struct{}{} })
	if _, err := c.Snapshot(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The host exits: it closes the lease from its side.
	host.mu.Lock()
	first := host.server[0]
	host.mu.Unlock()
	first.Close()

	if _, err := c.Snapshot(t.Context()); err != nil {
		t.Fatalf("Snapshot after the host exited: %v", err)
	}
	select {
	case <-reopened:
	case <-time.After(2 * time.Second):
		t.Fatal("onReopen did not run after the new lease")
	}
	select {
	case <-reopened:
		t.Fatal("onReopen ran more than once")
	case <-time.After(100 * time.Millisecond):
	}
	if n := host.count("lease"); n != 2 {
		t.Fatalf("leases = %d, want 2", n)
	}
	if _, connects := port.counts(); connects != 2 {
		t.Fatalf("connects = %d, want 2", connects)
	}
}

func TestHostClientRefusalKeepsTheLease(t *testing.T) {
	c, host, port := newFakeHostClient(t, 2*time.Second)
	host.refuse = "bad_settings"
	err := c.Apply(t.Context(), ServiceApply{Service: ServiceSim, On: true, ChainID: 11155111})
	var refusal *hostRefusal
	if !errors.As(err, &refusal) || refusal.Code != "bad_settings" {
		t.Fatalf("Apply = %v, want a bad_settings refusal", err)
	}
	if _, err := c.Snapshot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, connects := port.counts(); connects != 1 {
		t.Fatalf("connects = %d; a refused request must not end the lease", connects)
	}
}

func TestHostClientOffApplyWithoutLeaseOpensNothing(t *testing.T) {
	c, host, port := newFakeHostClient(t, 2*time.Second)
	if err := c.Apply(t.Context(), ServiceApply{Service: ServiceTor}); err != nil {
		t.Fatal(err)
	}
	opens, connects := port.counts()
	if opens != 0 || connects != 0 || len(host.ops()) != 0 {
		t.Fatalf("opens %d, connects %d, requests %v; a new host runs nothing, so off needs no host", opens, connects, host.ops())
	}
	if err := c.Apply(t.Context(), ServiceApply{Service: ServiceTor, On: true}); err != nil {
		t.Fatal(err)
	}
	if err := c.Apply(t.Context(), ServiceApply{Service: ServiceTor}); err != nil {
		t.Fatal(err)
	}
	if got := host.applies(); len(got) != 2 || got[1] != (ServiceApply{Service: ServiceTor}) {
		t.Fatalf("applies = %+v; with a lease the off apply must reach the host", got)
	}
}

func TestHostClientWaitForSlotFollowsContext(t *testing.T) {
	c, _, port := newFakeHostClient(t, 2*time.Second)
	port.block = make(chan struct{})
	go func() { _, _ = c.Snapshot(context.Background()) }()
	time.Sleep(50 * time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := c.Snapshot(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Snapshot while another request holds the client = %v, want the context's error", err)
	}
	close(port.block)
}

func TestHostClientClosedRefusesCalls(t *testing.T) {
	c, _, port := newFakeHostClient(t, 2*time.Second)
	if _, err := c.Snapshot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Snapshot(t.Context()); err == nil {
		t.Fatal("Snapshot after Close succeeded")
	}
	if _, connects := port.counts(); connects != 1 {
		t.Fatalf("connects = %d; a closed client must not reconnect", connects)
	}
}

// TestHostClientBacksOffBetweenOpens: a host that never comes up is opened once per backoff
// step, with one connection per step when the wait is zero, and the step doubles up to its
// limit. A lease resets the step.
func TestHostClientBacksOffBetweenOpens(t *testing.T) {
	c, _, port := newFakeHostClient(t, 0)
	c.retryMin, c.retryMax = 40*time.Millisecond, 160*time.Millisecond
	var mu sync.Mutex
	var connectAt []time.Time
	var up atomic.Bool
	port.connectErr = func(int) error {
		mu.Lock()
		connectAt = append(connectAt, time.Now())
		mu.Unlock()
		if up.Load() {
			return nil
		}
		return ErrHelperHostNotRunning
	}
	// The worker reads a snapshot far more often than the steps allow.
	start := time.Now()
	for time.Since(start) < 700*time.Millisecond {
		if _, err := c.Snapshot(t.Context()); !errors.Is(err, ErrHelperHostNotRunning) {
			t.Fatalf("Snapshot of a host that does not start = %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	opens, connects := port.counts()
	if opens != connects {
		t.Fatalf("opens %d, connects %d; want one connection per step", opens, connects)
	}
	mu.Lock()
	at := slices.Clone(connectAt)
	mu.Unlock()
	// Steps of 40, 80, 160 and 160 ms fit at most six attempts into 700 ms.
	if len(at) < 3 || len(at) > 6 {
		t.Fatalf("%d attempts in 700 ms; want one per step", len(at))
	}
	for i := 1; i < len(at); i++ {
		step := min(c.retryMin<<(i-1), c.retryMax)
		if gap := at[i].Sub(at[i-1]); gap < step {
			t.Fatalf("attempt %d came %v after the one before; the step is %v", i+1, gap, step)
		}
	}

	up.Store(true)
	waitFor(t, "a lease once the host runs", func() bool {
		_, err := c.Snapshot(t.Context())
		return err == nil
	})
	if c.retry != 0 || !c.retryAt.IsZero() {
		t.Fatalf("after a lease the step is %v until %v; want it reset", c.retry, c.retryAt)
	}
}

// TestHostClientLeasedSnapshotNeverOpens: an operation's snapshot reads only a lease the
// worker holds. It never opens the host, never connects, and never waits behind an open.
func TestHostClientLeasedSnapshotNeverOpens(t *testing.T) {
	c, host, port := newFakeHostClient(t, time.Second)
	if _, err := c.LeasedSnapshot(t.Context()); !errors.Is(err, errHelperHostStarting) {
		t.Fatalf("LeasedSnapshot before any open = %v, want errHelperHostStarting", err)
	}
	if opens, connects := port.counts(); opens != 0 || connects != 0 {
		t.Fatalf("opens %d, connects %d; an operation must not open the host", opens, connects)
	}

	// The worker's open of a host that does not start holds the client for the whole wait.
	port.connectErr = func(int) error { return ErrHelperHostNotRunning }
	opened := make(chan error, 1)
	go func() {
		_, err := c.Snapshot(context.Background())
		opened <- err
	}()
	waitFor(t, "the worker's open", func() bool { opens, _ := port.counts(); return opens == 1 })
	begin := time.Now()
	if _, err := c.LeasedSnapshot(t.Context()); !errors.Is(err, errHelperHostStarting) {
		t.Fatalf("LeasedSnapshot during an open = %v, want errHelperHostStarting", err)
	}
	if d := time.Since(begin); d > 100*time.Millisecond {
		t.Fatalf("LeasedSnapshot waited %v behind the worker's open", d)
	}
	if err := <-opened; !errors.Is(err, ErrHelperHostNotRunning) {
		t.Fatalf("the worker's open = %v", err)
	}
	if _, err := c.LeasedSnapshot(t.Context()); !errors.Is(err, ErrHelperHostNotRunning) {
		t.Fatalf("LeasedSnapshot after a failed open = %v, want the open's error", err)
	}
	if opens, _ := port.counts(); opens != 1 {
		t.Fatalf("opens = %d; only the worker opens the host", opens)
	}

	// With a lease, the operation reads the host's status on it.
	port.connectErr = nil
	c.retryAt = time.Time{}
	host.setServices(HostServiceStatus{Service: ServiceTor, State: "ready", Addr: "127.0.0.1:49201"})
	if _, err := c.Snapshot(t.Context()); err != nil {
		t.Fatal(err)
	}
	snap, err := c.LeasedSnapshot(t.Context())
	if err != nil || snap.Services[ServiceTor].Addr != "127.0.0.1:49201" {
		t.Fatalf("LeasedSnapshot on a lease = %+v, %v", snap, err)
	}

	// The host exits. The operation ends the dead lease and does not open a new one.
	_, before := port.counts()
	host.mu.Lock()
	host.server[len(host.server)-1].Close()
	host.mu.Unlock()
	if _, err := c.LeasedSnapshot(t.Context()); err == nil {
		t.Fatal("LeasedSnapshot on a dead lease succeeded")
	}
	if _, err := c.LeasedSnapshot(t.Context()); !errors.Is(err, errHelperHostStarting) {
		t.Fatalf("LeasedSnapshot after the lease ended = %v, want errHelperHostStarting", err)
	}
	if _, connects := port.counts(); connects != before {
		t.Fatalf("connects went from %d to %d; an operation must not reconnect", before, connects)
	}
}
