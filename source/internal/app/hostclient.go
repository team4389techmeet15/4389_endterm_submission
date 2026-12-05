package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// The app holds one lease connection to the bundled helper host for its
// lifetime (design 5.2). The host checks the app's code signature on every
// request, sends a hello line with a session nonce, and expects that nonce in
// every request. When the lease closes, the host stops every service and
// exits, so a new host starts with no service running.

var (
	// ErrHelperHostNotRunning means no host listens on the socket.
	ErrHelperHostNotRunning = errors.New("the helper host is not running")
	// ErrHelperHostUnverified means a process listens on the socket, but macOS
	// does not confirm that it runs the helper bundled in this app. The app
	// sends it nothing.
	ErrHelperHostUnverified = errors.New("the process on the helper host socket is not the bundled helper")
	// ErrHelperHostBusy means the host serves another lease, or a lease that
	// ended and the host has not exited yet.
	ErrHelperHostBusy = errors.New("the helper host serves another lease")
	// ErrNoHelperHost means this build carries no helper host, for example a
	// development build that runs outside an app bundle. Restart cannot help.
	ErrNoHelperHost = errors.New("this build has no helper host")

	errHostClientClosed = errors.New("the helper host connection is closed")
	errHostProtocol     = errors.New("the helper host answered out of protocol")
	// errHelperHostStarting means no lease is held and no open has failed since the
	// last lease: the service worker opens the host.
	errHelperHostStarting = errors.New("the helper host is starting")
)

// ServiceName names a bundled service. The strings equal the host's names.
type ServiceName string

const (
	ServiceTor      ServiceName = "tor"
	ServiceSim      ServiceName = "sim"
	ServiceLocalnet ServiceName = "localnet"
	ServiceHelios   ServiceName = "helios"
	ServiceDetector ServiceName = "detector"
	// ServiceDocreader reads attached documents outside the app (Proposal DA-140). It has
	// no mode and no status row: the app turns it on the first time it reads a document.
	ServiceDocreader ServiceName = "docreader"
)

// AllServices lists every bundled service in the host's order.
var AllServices = []ServiceName{ServiceTor, ServiceSim, ServiceLocalnet, ServiceHelios, ServiceDetector}

// hostServices is every service the app plans on the host: AllServices, which the Status
// section shows, and the document reader, which it does not.
var hostServices = append(append([]ServiceName{}, AllServices...), ServiceDocreader)

// HostServiceStatus is one service in the host's status reply. State and
// Reason are the host's fixed codes, which only internal/app/services.go
// turns into words.
type HostServiceStatus struct {
	Service          ServiceName `json:"service"`
	State            string      `json:"state"`
	Reason           string      `json:"reason,omitempty"`
	Addr             string      `json:"addr,omitempty"`
	Progress         int         `json:"progress,omitempty"`
	CheckpointCached bool        `json:"checkpointCached,omitempty"`
	Restarts         int         `json:"restarts,omitempty"`
	Generation       uint64      `json:"generation,omitempty"`
}

// HostSnapshot is one status reply of the host. A service it does not list
// is not running.
type HostSnapshot struct {
	Services map[ServiceName]HostServiceStatus
	lease    <-chan struct{}
}

// ServiceApply turns one service on with its settings, or off. An off apply
// carries only Service, or the host refuses it with bad_settings. The JSON
// tags equal the host's applyRequest tags, and every field is omitted when
// empty, so an absent DetectorKey never reaches the host as "".
type ServiceApply struct {
	Service ServiceName `json:"service,omitempty"`
	On      bool        `json:"on,omitempty"`
	ChainID uint64      `json:"chainId,omitempty"`
	Port    int         `json:"port,omitempty"`
	// ExecToken and BeaconToken are relay session tokens, local permissions
	// that are never logged or shown. syncServices compares plans with ==, so
	// a plan keeps one pointer per session.
	ExecToken   hostSecret `json:"execToken,omitempty"`
	BeaconToken hostSecret `json:"beaconToken,omitempty"`
	Checkpoint  string     `json:"checkpoint,omitempty"`
	// DetectorKey is a credential. It is never logged or shown.
	DetectorKey hostSecret `json:"detectorKey,omitempty"`
	// DocreaderKey is the document reader's session key, a credential like DetectorKey.
	DocreaderKey hostSecret `json:"docreaderKey,omitempty"`
	ResetState   bool       `json:"resetState,omitempty"`
	ForkMode     bool       `json:"forkMode,omitempty"`
}

// hostSecret is a credential for the host, nil when absent, like the host's
// own secret type (cmd/helperhost/protocol.go). It is a pointer because fmt
// never prints the string a pointer points to, with any verb and at any
// depth: not through an unexported field, and not on its bad-verb path, which
// skips Format and String methods. JSON still carries the string.
type hostSecret *string

// hostRequest and hostResponse are the host's request and response wrappers,
// field for field (cmd/helperhost/protocol.go). The shared fixture
// cmd/helperhost/testdata/protocol.golden.json pins both.
type hostRequest struct {
	ID      uint64        `json:"id"`
	Nonce   string        `json:"nonce,omitempty"`
	Op      string        `json:"op"`
	Service ServiceName   `json:"service,omitempty"`
	Apply   *ServiceApply `json:"apply,omitempty"`
	Browser *HostBrowser  `json:"browser,omitempty"`
}

// HostBrowser asks the host to open the wallet browser through Tor (DA-83): a Chromium
// browser by bundle ID, the bridge's bootstrap fragment, and the loopback port of Tor's
// SOCKS5 proxy. The host builds the page and proxy addresses and the whole launch from
// these three values only; the protocol carries no address.
type HostBrowser struct {
	BundleID string `json:"bundleId"`
	Fragment string `json:"fragment"`
	TorPort  int    `json:"torPort"`
}

type hostResponse struct {
	ID       uint64              `json:"id"`
	OK       bool                `json:"ok"`
	Code     string              `json:"code,omitempty"`
	Services []HostServiceStatus `json:"services,omitempty"`
	Nonce    string              `json:"nonce,omitempty"`
}

// hostRefusal is a request the host answered with a code instead of ok.
type hostRefusal struct{ Code string }

func (r *hostRefusal) Error() string { return "the helper host refused the request: " + r.Code }

const (
	// hostRequestTimeout bounds one reply. A caller's context does not cut a
	// reply short: a half-read reply leaves the stream out of step, and the
	// lease would have to end, which stops every service.
	hostRequestTimeout = 15 * time.Second
	// hostPollInterval is the pause between connects while the host starts.
	hostPollInterval = 100 * time.Millisecond
	// maxHostLine bounds one reply line.
	maxHostLine = 1 << 20
	// hostRetryMin and hostRetryMax bound the pause after a failed open. The pause
	// doubles after each failed open and starts over after a lease.
	hostRetryMin = time.Second
	hostRetryMax = time.Minute
)

// hostClient holds the lease. One request is in flight at a time. A failed
// read or write ends the lease. The next call that may open the host opens
// it again, at most once per backoff step.
type hostClient struct {
	port HelperHostPort
	// wait is how long a call waits for a host that is starting.
	wait time.Duration
	// retryMin and retryMax bound the backoff between failed opens.
	retryMin, retryMax time.Duration
	// slot admits one request at a time. A caller waiting for it gives up
	// when its context ends.
	slot chan struct{}
	// reopen runs, on its own goroutine, after each lease that follows an
	// earlier one.
	reopen atomic.Pointer[func()]

	// mu guards these fields, so Close can end a lease while a request waits
	// for its reply, and an operation sees without the slot that no lease is
	// held.
	mu     sync.Mutex
	conn   io.ReadWriteCloser
	closed bool
	// leaseGone is non-nil while a lease is held, and closed when it ends.
	leaseGone chan struct{}
	// openErr is why the last open failed, or nil after a lease.
	openErr error

	// Held by slot.
	r          *bufio.Reader
	nonce      string
	nextID     uint64
	leasedOnce bool
	// retry is the current backoff step. No open is tried before retryAt.
	retry   time.Duration
	retryAt time.Time
}

func newHostClient(port HelperHostPort, wait time.Duration) *hostClient {
	return &hostClient{port: port, wait: wait, retryMin: hostRetryMin, retryMax: hostRetryMax, slot: make(chan struct{}, 1)}
}

// onReopen sets fn to run after the host opens again, so the sync layer can
// apply the services to the new host.
func (c *hostClient) onReopen(fn func()) { c.reopen.Store(&fn) }

// Snapshot reads one status reply, opening the host when no lease is held.
// Only the service worker calls it; an operation calls LeasedSnapshot.
func (c *hostClient) Snapshot(ctx context.Context) (HostSnapshot, error) {
	resp, err := c.do(ctx, hostRequest{Op: "status"}, true)
	if err != nil {
		return HostSnapshot{}, err
	}
	return snapshotOf(resp), nil
}

// LeasedSnapshot reads one status reply on the lease that is held. It never
// opens the host and never waits behind an open, so a host that does not start
// costs an operation nothing. With no lease, it returns why: the error of the
// last failed open, or errHelperHostStarting.
func (c *hostClient) LeasedSnapshot(ctx context.Context) (HostSnapshot, error) {
	if c == nil {
		return HostSnapshot{}, ErrHelperHostNotRunning
	}
	c.mu.Lock()
	gone, why := c.leaseGone, c.noLeaseLocked()
	c.mu.Unlock()
	if gone == nil {
		return HostSnapshot{}, why
	}
	select {
	case c.slot <- struct{}{}:
	case <-gone:
		return HostSnapshot{}, c.noLease()
	case <-ctx.Done():
		return HostSnapshot{}, ctx.Err()
	}
	defer func() { <-c.slot }()
	c.mu.Lock()
	same := c.leaseGone == gone
	c.mu.Unlock()
	if !same {
		return HostSnapshot{}, c.noLease()
	}
	resp, err := c.roundTrip(hostRequest{Op: "status"})
	if err != nil {
		if !isRefusal(err) {
			// The worker opens a new lease.
			c.endLease()
		}
		return HostSnapshot{}, err
	}
	snap := snapshotOf(resp)
	snap.lease = gone
	return snap, nil
}

func snapshotOf(resp hostResponse) HostSnapshot {
	snap := HostSnapshot{Services: make(map[ServiceName]HostServiceStatus, len(resp.Services))}
	for _, s := range resp.Services {
		snap.Services[s.Service] = s
	}
	return snap
}

func (c *hostClient) noLease() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.noLeaseLocked()
}

func (c *hostClient) noLeaseLocked() error {
	switch {
	case c.closed:
		return errHostClientClosed
	case c.openErr != nil:
		return c.openErr
	}
	return errHelperHostStarting
}

// Apply sends one apply. An off apply with no lease held succeeds without
// opening the host: a new host runs no service.
func (c *hostClient) Apply(ctx context.Context, a ServiceApply) error {
	_, err := c.do(ctx, hostRequest{Op: "apply", Apply: &a}, a.On)
	return err
}

// Restart asks the host to start service s again.
func (c *hostClient) Restart(ctx context.Context, s ServiceName) error {
	_, err := c.do(ctx, hostRequest{Op: "restart", Service: s}, true)
	return err
}

// OpenBrowser asks the host to open the wallet browser through Tor.
func (c *hostClient) OpenBrowser(ctx context.Context, b HostBrowser) error {
	_, err := c.do(ctx, hostRequest{Op: "open_browser", Browser: &b}, true)
	return err
}

// Close ends the lease, so the host stops every service and exits. Later
// calls fail.
func (c *hostClient) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.dropConnLocked()
	return nil
}

// dropConnLocked closes the connection and marks the lease as ended. The
// caller holds mu.
func (c *hostClient) dropConnLocked() {
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
	if c.leaseGone != nil {
		close(c.leaseGone)
		c.leaseGone = nil
	}
}

func (c *hostClient) do(ctx context.Context, req hostRequest, connect bool) (hostResponse, error) {
	if c == nil {
		return hostResponse{}, ErrHelperHostNotRunning
	}
	select {
	case c.slot <- struct{}{}:
	case <-ctx.Done():
		return hostResponse{}, ctx.Err()
	}
	reopened := false
	defer func() {
		<-c.slot
		if fn := c.reopen.Load(); reopened && fn != nil {
			go (*fn)()
		}
	}()

	c.mu.Lock()
	closed, held := c.closed, c.conn != nil
	c.mu.Unlock()
	if closed {
		return hostResponse{}, errHostClientClosed
	}
	if !held && !connect {
		return hostResponse{ID: req.ID, OK: true}, nil
	}
	if held {
		resp, err := c.roundTrip(req)
		if err == nil || isRefusal(err) {
			return resp, err
		}
		// The lease was dead before this call, for example because the host
		// exited. End it, and try once on a new lease.
		c.endLease()
		if c.isClosed() {
			return hostResponse{}, errHostClientClosed
		}
		if !connect {
			return hostResponse{ID: req.ID, OK: true}, nil
		}
	}
	if err := c.openLease(ctx); err != nil {
		return hostResponse{}, err
	}
	reopened = c.leasedOnce
	c.leasedOnce = true
	resp, err := c.roundTrip(req)
	if err != nil && !isRefusal(err) {
		c.endLease()
	}
	return resp, err
}

func isRefusal(err error) bool {
	var r *hostRefusal
	return errors.As(err, &r)
}

func (c *hostClient) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// openLease takes a lease, at most once per backoff step. Within a step it
// returns the error of the step's failed open without connecting.
func (c *hostClient) openLease(ctx context.Context) error {
	if time.Now().Before(c.retryAt) {
		return c.noLease()
	}
	err := c.tryLease(ctx)
	switch {
	case err == nil:
		c.retry, c.retryAt = 0, time.Time{}
	case ctx.Err() != nil, errors.Is(err, errHostClientClosed):
		// The caller gave up, or the app is closing. That says nothing about the host.
		return err
	default:
		c.retry = min(max(2*c.retry, c.retryMin), c.retryMax)
		c.retryAt = time.Now().Add(c.retry)
	}
	c.mu.Lock()
	c.openErr = err
	c.mu.Unlock()
	return err
}

// tryLease connects to the host, opening it once when nothing listens, and
// takes the lease. It waits up to c.wait for a host that is starting or
// still stopping an ended lease.
func (c *hostClient) tryLease(ctx context.Context) error {
	deadline := time.Now().Add(c.wait)
	opened := false
	for {
		if c.isClosed() {
			return errHostClientClosed
		}
		conn, err := c.port.ConnectHelperHost()
		switch {
		case err == nil:
			err = c.startLease(conn)
			if err == nil {
				return nil
			}
			if !errors.Is(err, ErrHelperHostBusy) {
				return err
			}
		case errors.Is(err, ErrHelperHostNotRunning):
			if !opened {
				if oerr := c.port.OpenHelperHost(); oerr != nil {
					return fmt.Errorf("%w: %w", ErrHelperHostNotRunning, oerr)
				}
				opened = true
			}
		default:
			// ErrHelperHostUnverified and any other failure end the attempt:
			// nothing is sent to a process that macOS does not confirm.
			return err
		}
		if !time.Now().Before(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(hostPollInterval):
		}
	}
}

// startLease reads the host's hello on conn and sends the lease request.
// conn is closed on failure.
func (c *hostClient) startLease(conn io.ReadWriteCloser) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = conn.Close()
		return errHostClientClosed
	}
	c.conn = conn
	c.mu.Unlock()
	c.r = bufio.NewReader(conn)
	c.nonce, c.nextID = "", 0

	setDeadline(conn, time.Now().Add(hostRequestTimeout))
	hello, err := c.readResponse()
	switch {
	case err != nil:
	case hello.ID != 0:
		err = errHostProtocol
	case !hello.OK && hello.Code == "busy":
		err = ErrHelperHostBusy
	case !hello.OK:
		err = &hostRefusal{Code: hello.Code}
	case !isLowerHex(hello.Nonce, 32) || hello.Services != nil || hello.Code != "":
		err = errHostProtocol
	}
	if err == nil {
		c.nonce = hello.Nonce
		_, err = c.roundTrip(hostRequest{Op: "lease"})
	}
	if err == nil {
		c.mu.Lock()
		if c.conn == conn {
			c.leaseGone = make(chan struct{})
		} else {
			err = errHostClientClosed
		}
		c.mu.Unlock()
	}
	if err != nil {
		c.endLease()
	}
	return err
}

// roundTrip sends req on the lease and reads its reply. A reply that carries
// a code instead of ok is a *hostRefusal, and the lease stays. Any other
// error leaves the stream out of step, and the caller ends the lease.
func (c *hostClient) roundTrip(req hostRequest) (hostResponse, error) {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return hostResponse{}, errHostClientClosed
	}
	c.nextID++
	req.ID, req.Nonce = c.nextID, c.nonce
	line, err := json.Marshal(req)
	if err != nil {
		return hostResponse{}, err
	}
	setDeadline(conn, time.Now().Add(hostRequestTimeout))
	defer setDeadline(conn, time.Time{})
	_, werr := conn.Write(append(line, '\n'))
	// A host that turns a connection away writes its reply without reading,
	// so the reply is read even after a failed write.
	resp, rerr := c.readResponse()
	switch {
	case rerr != nil && werr != nil:
		return hostResponse{}, werr
	case rerr != nil:
		return hostResponse{}, rerr
	case resp.ID != req.ID:
		return hostResponse{}, errHostProtocol
	case !resp.OK:
		return resp, &hostRefusal{Code: resp.Code}
	}
	return resp, nil
}

func (c *hostClient) readResponse() (hostResponse, error) {
	line, err := readHostLine(c.r)
	if err != nil {
		return hostResponse{}, err
	}
	var resp hostResponse
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&resp); err != nil {
		return hostResponse{}, errHostProtocol
	}
	if dec.More() {
		return hostResponse{}, errHostProtocol
	}
	return resp, nil
}

func readHostLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > maxHostLine {
			return nil, errHostProtocol
		}
		switch {
		case err == nil:
			return line[:len(line)-1], nil
		case errors.Is(err, bufio.ErrBufferFull):
		case errors.Is(err, io.EOF):
			return nil, io.ErrUnexpectedEOF
		default:
			return nil, err
		}
	}
}

func (c *hostClient) endLease() {
	c.mu.Lock()
	c.dropConnLocked()
	c.mu.Unlock()
	c.r, c.nonce = nil, ""
}

// setDeadline bounds the next read and write when conn supports deadlines.
// The connection from the macOS shell is a non-blocking *os.File, which does.
func setDeadline(conn io.ReadWriteCloser, t time.Time) {
	if d, ok := conn.(interface{ SetDeadline(time.Time) error }); ok {
		_ = d.SetDeadline(t)
	}
}

func isLowerHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
