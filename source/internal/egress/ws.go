package egress

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1" // RFC 6455 section 4.2.2 fixes SHA-1 for Sec-WebSocket-Accept; it is not used for security here.
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"accesslayer/internal/core"
)

// WebSocket for chain reads (DA-99). A WebSocket opens over the same RPCEndpoint, and so
// the same destination checks, Tor route and egress journal, as the endpoint's HTTPS
// JSON-RPC: the handshake to https://host/path is wss://host/path (RFC 6455 section 3). It
// carries JSON-RPC only and never redirects. The client is the standard library and this
// file: no third-party WebSocket package enters the module.

// WebSocket limits.
const (
	// WSMaxMessageBytes bounds one received message, so a hostile server cannot grow memory.
	WSMaxMessageBytes = 1 << 20
	// WSReadTimeout closes a socket that sends nothing, not even a pong, for this long.
	WSReadTimeout = 90 * time.Second
	// WSPingInterval is how often the client pings.
	WSPingInterval = 30 * time.Second
)

var (
	// ErrWSHandshake is a server that did not accept the WebSocket upgrade correctly.
	ErrWSHandshake = errors.New("egress: websocket handshake refused")
	// ErrWSProtocol is a frame that breaks RFC 6455 or the limits above.
	ErrWSProtocol = errors.New("egress: websocket protocol error")
	// ErrWSClosed is a socket closed by either side.
	ErrWSClosed = errors.New("egress: websocket closed")
)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// wsSubscribeSummaryBody is the request a WebSocket carries, for its journal summary.
var wsSubscribeSummaryBody = []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_subscribe","params":["newHeads"]}`)

// Frame opcodes (RFC 6455 section 5.2).
const (
	wsContinuation = 0x0
	wsText         = 0x1
	wsBinary       = 0x2
	wsClose        = 0x8
	wsPing         = 0x9
	wsPong         = 0xA
)

// WSConn is one client WebSocket. ReadMessage and WriteText may run on different
// goroutines; each is safe for one caller at a time.
type WSConn struct {
	rw        io.ReadWriteCloser
	br        *bufio.Reader
	writeMu   sync.Mutex
	closeOnce sync.Once
	done      chan struct{}
	lastRead  chan struct{}
	journal   Journal
	attemptID string
	clock     func() time.Time
}

// DialWebSocket opens a WebSocket to the endpoint's URL. It journals the attempt before
// any network activity, as every egress request does, and finishes it when the socket
// closes. The socket closes when ctx ends.
func (r *RPCEndpoint) DialWebSocket(ctx context.Context) (*WSConn, error) {
	if r == nil {
		return nil, ErrDialFailed
	}
	r.mu.RLock()
	closed := r.closed
	r.mu.RUnlock()
	if closed {
		return nil, ErrCanceled
	}
	if r.purpose != PurposeRPC && r.purpose != PurposeWalletConnect {
		return nil, ErrInvalidPurpose
	}
	if err := ctx.Err(); err != nil {
		return nil, sanitizeTransportError(err)
	}
	attemptID, err := newAttemptID()
	if err != nil {
		return nil, ErrJournalFailed
	}
	corrID := core.RefOf(ctx)
	if corrID == "" || corrID.Validate() != nil {
		if corrID, err = core.NewCorrelationID(); err != nil {
			return nil, ErrJournalFailed
		}
	}
	nowFn := r.clock
	if nowFn == nil {
		nowFn = time.Now
	}
	if err := r.journal.BeginEgressAttempt(ctx, AttemptRecord{
		AttemptID: attemptID, Purpose: r.purpose, DestinationLabel: r.destinationLabel, CorrelationID: corrID,
		StartedAtMs: nowFn().UnixMilli(), Scope: core.ScopeFrom(ctx), Party: partyOfMarked(r.dest.parsed, false),
		// The disclosure record shows the socket as the one call it exists for.
		Summary: summarizeRequestIn(ctx, r.purpose, r.dest.parsed, wsSubscribeSummaryBody),
	}); err != nil {
		return nil, ErrJournalFailed
	}
	fail := func(outcome Outcome, err error) (*WSConn, error) {
		finishJournalDetached(r.journal, attemptID, outcome, nowFn())
		return nil, err
	}

	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		return fail(OutcomeFailed, ErrDialFailed)
	}
	key := base64.StdEncoding.EncodeToString(keyBytes)
	req, err := http.NewRequestWithContext(core.WithRef(ctx, corrID), http.MethodGet, r.dest.parsed.String(), nil)
	if err != nil {
		return fail(OutcomeFailed, ErrInvalidURL)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", key)
	// RoundTrip directly on an HTTP/1.1-only transport: zero redirects, zero automatic retries (DA-12),
	// and never negotiate HTTP/2 ALPN which breaks RFC 6455 101 Switching Protocols on clearnet wss://.
	wsTr := r.wsTransport
	if r.circuitPool || wsTr == nil {
		wsTr = r.transportFor(ctx)
	}
	resp, err := wsTr.RoundTrip(req)
	if err != nil {
		return fail(classifyError(err), sanitizeTransportError(err))
	}
	if resp.StatusCode >= 300 && resp.StatusCode <= 399 {
		_ = resp.Body.Close()
		return fail(OutcomeFailed, ErrRedirectRefused)
	}
	rw, ok := resp.Body.(io.ReadWriteCloser)
	if resp.StatusCode != http.StatusSwitchingProtocols || !ok ||
		!strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") ||
		resp.Header.Get("Sec-WebSocket-Accept") != wsAccept(key) {
		_ = resp.Body.Close()
		return fail(OutcomeFailed, ErrWSHandshake)
	}
	c := &WSConn{rw: rw, br: bufio.NewReaderSize(rw, 4096), done: make(chan struct{}), lastRead: make(chan struct{}, 1),
		journal: r.journal, attemptID: attemptID, clock: nowFn}
	go c.keepAlive(ctx)
	return c, nil
}

func wsAccept(key string) string {
	h := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(h[:])
}

// keepAlive pings every WSPingInterval and closes the socket when ctx ends or nothing has
// arrived for WSReadTimeout.
func (c *WSConn) keepAlive(ctx context.Context) {
	ping := time.NewTicker(WSPingInterval)
	defer ping.Stop()
	idle := time.NewTimer(WSReadTimeout)
	defer idle.Stop()
	for {
		select {
		case <-ctx.Done():
			_ = c.Close()
			return
		case <-c.done:
			return
		case <-c.lastRead:
			if !idle.Stop() {
				select {
				case <-idle.C:
				default:
				}
			}
			idle.Reset(WSReadTimeout)
		case <-idle.C:
			_ = c.Close()
			return
		case <-ping.C:
			if c.writeFrame(wsPing, nil) != nil {
				_ = c.Close()
				return
			}
		}
	}
}

// Close closes the socket once, with a close frame when the socket still works.
func (c *WSConn) Close() error {
	c.closeOnce.Do(func() {
		_ = c.writeFrame(wsClose, []byte{0x03, 0xe8}) // 1000 normal closure
		close(c.done)
		_ = c.rw.Close()
		finishJournalDetached(c.journal, c.attemptID, OutcomeOK, c.clock())
	})
	return nil
}

// Done is closed when the socket closes.
func (c *WSConn) Done() <-chan struct{} { return c.done }

// WriteText sends one text message.
func (c *WSConn) WriteText(data []byte) error {
	if len(data) > WSMaxMessageBytes {
		return ErrBodyTooLarge
	}
	return c.writeFrame(wsText, data)
}

// writeFrame writes one final frame. A client masks every frame (RFC 6455 section 5.3).
func (c *WSConn) writeFrame(op byte, payload []byte) error {
	select {
	case <-c.done:
		return ErrWSClosed
	default:
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	header := []byte{0x80 | op}
	switch n := len(payload); {
	case n < 126:
		header = append(header, 0x80|byte(n))
	case n <= 0xFFFF:
		header = append(header, 0x80|126, byte(n>>8), byte(n))
	default:
		header = append(header, 0x80|127)
		header = binary.BigEndian.AppendUint64(header, uint64(n))
	}
	header = append(header, mask[:]...)
	masked := make([]byte, len(payload))
	for i, b := range payload {
		masked[i] = b ^ mask[i%4]
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if _, err := c.rw.Write(append(header, masked...)); err != nil {
		return sanitizeTransportError(err)
	}
	return nil
}

// ReadMessage returns the next text or binary message. It answers pings, joins fragments,
// and refuses a masked server frame, a reserved bit, a control frame over 125 bytes, or a
// message over WSMaxMessageBytes; each of those closes the socket.
func (c *WSConn) ReadMessage() ([]byte, error) {
	var msg []byte
	started := false
	for {
		fin, op, payload, err := c.readFrame()
		if err != nil {
			_ = c.Close()
			return nil, err
		}
		select {
		case c.lastRead <- struct{}{}:
		default:
		}
		switch op {
		case wsPing:
			if err := c.writeFrame(wsPong, payload); err != nil {
				_ = c.Close()
				return nil, err
			}
			continue
		case wsPong:
			continue
		case wsClose:
			_ = c.Close()
			return nil, ErrWSClosed
		case wsText, wsBinary:
			if started {
				_ = c.Close()
				return nil, ErrWSProtocol
			}
			started = true
		case wsContinuation:
			if !started {
				_ = c.Close()
				return nil, ErrWSProtocol
			}
		default:
			_ = c.Close()
			return nil, ErrWSProtocol
		}
		if len(msg)+len(payload) > WSMaxMessageBytes {
			_ = c.Close()
			return nil, ErrBodyTooLarge
		}
		msg = append(msg, payload...)
		if fin {
			return msg, nil
		}
	}
}

func (c *WSConn) readFrame() (fin bool, op byte, payload []byte, err error) {
	var h [2]byte
	if _, err = io.ReadFull(c.br, h[:]); err != nil {
		return false, 0, nil, ErrWSClosed
	}
	fin, op = h[0]&0x80 != 0, h[0]&0x0F
	if h[0]&0x70 != 0 || h[1]&0x80 != 0 { // reserved bits; servers never mask
		return false, 0, nil, ErrWSProtocol
	}
	n := uint64(h[1] & 0x7F)
	switch n {
	case 126:
		var b [2]byte
		if _, err = io.ReadFull(c.br, b[:]); err != nil {
			return false, 0, nil, ErrWSClosed
		}
		n = uint64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err = io.ReadFull(c.br, b[:]); err != nil {
			return false, 0, nil, ErrWSClosed
		}
		n = binary.BigEndian.Uint64(b[:])
	}
	if op >= wsClose && (n > 125 || !fin) {
		return false, 0, nil, ErrWSProtocol
	}
	if n > WSMaxMessageBytes {
		return false, 0, nil, ErrBodyTooLarge
	}
	payload = make([]byte, n)
	if _, err = io.ReadFull(c.br, payload); err != nil {
		return false, 0, nil, ErrWSClosed
	}
	return fin, op, payload, nil
}

func (c *WSConn) String() string { return fmt.Sprintf("websocket(%s)", c.attemptID) }
