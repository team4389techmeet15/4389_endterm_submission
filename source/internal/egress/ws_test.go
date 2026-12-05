package egress

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// wsTestServer is a minimal RFC 6455 server on loopback. handle runs after the handshake
// with the raw connection; a nil handle echoes text messages.
func wsTestServer(t *testing.T, accept func(key string) string, handle func(conn net.Conn, br *bufio.Reader)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") || r.Header.Get("Sec-WebSocket-Version") != "13" {
			http.Error(w, "no upgrade", http.StatusBadRequest)
			return
		}
		key := r.Header.Get("Sec-WebSocket-Key")
		conn, brw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept(key) + "\r\n\r\n")
		_ = brw.Flush()
		if handle != nil {
			handle(conn, brw.Reader)
			return
		}
		for {
			op, payload, err := serverRead(brw.Reader)
			if err != nil || op == wsClose {
				return
			}
			if op == wsText {
				serverWrite(conn, wsText, payload)
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func goodAccept(key string) string {
	h := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(h[:])
}

// serverRead reads one client frame, which must be masked.
func serverRead(br *bufio.Reader) (byte, []byte, error) {
	var h [2]byte
	if _, err := io.ReadFull(br, h[:]); err != nil {
		return 0, nil, err
	}
	if h[1]&0x80 == 0 {
		return 0, nil, errors.New("unmasked client frame")
	}
	n := uint64(h[1] & 0x7F)
	switch n {
	case 126:
		var b [2]byte
		_, _ = io.ReadFull(br, b[:])
		n = uint64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		_, _ = io.ReadFull(br, b[:])
		n = binary.BigEndian.Uint64(b[:])
	}
	var mask [4]byte
	if _, err := io.ReadFull(br, mask[:]); err != nil {
		return 0, nil, err
	}
	p := make([]byte, n)
	if _, err := io.ReadFull(br, p); err != nil {
		return 0, nil, err
	}
	for i := range p {
		p[i] ^= mask[i%4]
	}
	return h[0] & 0x0F, p, nil
}

func serverWrite(conn net.Conn, op byte, payload []byte) {
	frame := []byte{0x80 | op}
	switch n := len(payload); {
	case n < 126:
		frame = append(frame, byte(n))
	case n <= 0xFFFF:
		frame = append(frame, 126, byte(n>>8), byte(n))
	default:
		frame = append(frame, 127)
		frame = binary.BigEndian.AppendUint64(frame, uint64(n))
	}
	_, _ = conn.Write(append(frame, payload...))
}

func wsEndpoint(t *testing.T, url string) (*RPCEndpoint, *recordingJournal) {
	t.Helper()
	j := &recordingJournal{}
	ep, err := NewRPCEndpoint(RPCEndpointConfig{RawURL: url, Journal: j})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ep.Close)
	return ep, j
}

func TestWebSocketEchoesThroughTheRPCEndpoint(t *testing.T) {
	srv := wsTestServer(t, goodAccept, nil)
	ep, journal := wsEndpoint(t, srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := ep.DialWebSocket(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if rec := journal.last(t); rec.Purpose != PurposeRPC || !strings.Contains(rec.Summary, `"eth_subscribe":1`) || rec.Summary[0] != '{' {
		t.Fatalf("journal row = %+v", rec)
	}
	for _, msg := range []string{`{"jsonrpc":"2.0","id":1,"method":"eth_subscribe","params":["newHeads"]}`, strings.Repeat("x", 70_000)} {
		if err := c.WriteText([]byte(msg)); err != nil {
			t.Fatal(err)
		}
		got, err := c.ReadMessage()
		if err != nil || string(got) != msg {
			t.Fatalf("echo of %d bytes = %d bytes, %v", len(msg), len(got), err)
		}
	}
}

func TestWebSocketRefusesABadHandshake(t *testing.T) {
	srv := wsTestServer(t, func(string) string { return "wrong" }, nil)
	ep, _ := wsEndpoint(t, srv.URL)
	if _, err := ep.DialWebSocket(context.Background()); !errors.Is(err, ErrWSHandshake) {
		t.Fatalf("err = %v, want ErrWSHandshake", err)
	}
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{}")) }))
	defer plain.Close()
	ep2, _ := wsEndpoint(t, plain.URL)
	if _, err := ep2.DialWebSocket(context.Background()); !errors.Is(err, ErrWSHandshake) {
		t.Fatalf("plain HTTP server: err = %v", err)
	}
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/", http.StatusFound)
	}))
	defer redirect.Close()
	ep3, _ := wsEndpoint(t, redirect.URL)
	if _, err := ep3.DialWebSocket(context.Background()); !errors.Is(err, ErrRedirectRefused) {
		t.Fatalf("redirect: err = %v", err)
	}
}

// A server frame over 1 MiB, a masked server frame, or a fragmented control frame closes
// the socket; a ping is answered and a fragmented message is joined.
func TestWebSocketFrameRules(t *testing.T) {
	cases := map[string]struct {
		send    func(conn net.Conn)
		wantErr error
		want    string
	}{
		"ping then text": {send: func(c net.Conn) { serverWrite(c, wsPing, []byte("p")); serverWrite(c, wsText, []byte("hi")) }, want: "hi"},
		"fragments": {send: func(c net.Conn) {
			_, _ = c.Write([]byte{wsText, 2, 'a', 'b'})
			_, _ = c.Write([]byte{0x80 | wsContinuation, 1, 'c'})
		}, want: "abc"},
		"too large": {send: func(c net.Conn) {
			h := []byte{0x80 | wsText, 127}
			h = binary.BigEndian.AppendUint64(h, WSMaxMessageBytes+1)
			_, _ = c.Write(h)
		}, wantErr: ErrBodyTooLarge},
		"masked server frame": {send: func(c net.Conn) { _, _ = c.Write([]byte{0x80 | wsText, 0x80 | 1, 0, 0, 0, 0, 'x'}) }, wantErr: ErrWSProtocol},
		"fragmented ping":     {send: func(c net.Conn) { _, _ = c.Write([]byte{wsPing, 0}) }, wantErr: ErrWSProtocol},
		"close":               {send: func(c net.Conn) { serverWrite(c, wsClose, []byte{0x03, 0xe8}) }, wantErr: ErrWSClosed},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			pong := make(chan []byte, 1)
			srv := wsTestServer(t, goodAccept, func(conn net.Conn, br *bufio.Reader) {
				tc.send(conn)
				for {
					op, p, err := serverRead(br)
					if err != nil {
						return
					}
					if op == wsPong {
						pong <- p
					}
				}
			})
			ep, _ := wsEndpoint(t, srv.URL)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			c, err := ep.DialWebSocket(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			got, err := c.ReadMessage()
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				select {
				case <-c.Done():
				case <-time.After(time.Second):
					t.Fatal("the socket stayed open after a protocol error")
				}
				return
			}
			if err != nil || string(got) != tc.want {
				t.Fatalf("message %q, %v", got, err)
			}
			if name == "ping then text" {
				select {
				case p := <-pong:
					if string(p) != "p" {
						t.Fatalf("pong payload %q", p)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("no pong")
				}
			}
		})
	}
}

// Ending the context closes the socket, and only a chain-read endpoint may open one.
func TestWebSocketClosesWithItsContextAndNeedsPurposeRPC(t *testing.T) {
	srv := wsTestServer(t, goodAccept, func(conn net.Conn, br *bufio.Reader) { _, _, _ = serverRead(br) })
	ep, _ := wsEndpoint(t, srv.URL)
	ctx, cancel := context.WithCancel(context.Background())
	c, err := ep.DialWebSocket(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-c.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the socket outlived its context")
	}
	sim, err := NewRPCEndpointWithPurpose(RPCEndpointConfig{RawURL: srv.URL, Journal: &recordingJournal{}}, PurposeSim)
	if err != nil {
		t.Fatal(err)
	}
	defer sim.Close()
	if _, err := sim.DialWebSocket(context.Background()); !errors.Is(err, ErrInvalidPurpose) {
		t.Fatalf("simulator endpoint: err = %v", err)
	}
}
