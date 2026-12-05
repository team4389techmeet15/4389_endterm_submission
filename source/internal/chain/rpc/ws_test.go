package rpc

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/egress"
)

type nopJournal struct{}

func (nopJournal) BeginEgressAttempt(context.Context, egress.AttemptRecord) error { return nil }
func (nopJournal) FinishEgressAttempt(context.Context, string, egress.Outcome, int64) error {
	return nil
}

// subServer answers eth_subscribe with reply, then sends notes, then waits.
func subServer(t *testing.T, reply string, notes []string) *egress.RPCEndpoint {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, brw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		h := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		_, _ = brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + base64.StdEncoding.EncodeToString(h[:]) + "\r\n\r\n")
		_ = brw.Flush()
		if !readClientFrame(brw.Reader) {
			return
		}
		send(conn, reply)
		for _, n := range notes {
			send(conn, n)
		}
		readClientFrame(brw.Reader) // hold the socket open until the client closes
	}))
	t.Cleanup(srv.Close)
	ep, err := egress.NewRPCEndpoint(egress.RPCEndpointConfig{RawURL: srv.URL, Journal: nopJournal{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ep.Close)
	return ep
}

func send(conn net.Conn, text string) {
	_, _ = conn.Write(append([]byte{0x81, byte(len(text))}, text...))
}

func readClientFrame(br *bufio.Reader) bool {
	var h [2]byte
	if _, err := io.ReadFull(br, h[:]); err != nil {
		return false
	}
	n := int(h[1] & 0x7F)
	if n == 126 {
		var b [2]byte
		_, _ = io.ReadFull(br, b[:])
		n = int(b[0])<<8 | int(b[1])
	}
	_, err := io.ReadFull(br, make([]byte, 4+n))
	return err == nil
}

func TestSubscribeHeadsWakesOnlyForItsSubscription(t *testing.T) {
	ep := subServer(t, `{"jsonrpc":"2.0","id":1,"result":"0xabc"}`, []string{
		`{"jsonrpc":"2.0","method":"eth_subscription","params":{"subscription":"0xother","result":{}}}`,
		`not json`,
		`{"jsonrpc":"2.0","method":"eth_subscription","params":{"subscription":"0xabc","result":{}}}`,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wake := make(chan struct{}, 1)
	var mu sync.Mutex
	var states []SocketState
	go WatchHeads(ctx, ep.DialWebSocket, wake, func(s SocketState) { mu.Lock(); states = append(states, s); mu.Unlock() })
	select {
	case <-wake:
	case <-ctx.Done():
		t.Fatal("no wake-up for our subscription")
	}
	select {
	case <-wake:
		t.Fatal("a foreign subscription or junk woke the watcher")
	case <-time.After(200 * time.Millisecond):
	}
	mu.Lock()
	defer mu.Unlock()
	if len(states) == 0 || !states[0].Connected {
		t.Fatalf("states = %+v", states)
	}
}

func TestSubscribeHeadsReportsARefusal(t *testing.T) {
	ep := subServer(t, `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"method not found"}}`, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := subscribeHeads(ctx, ep.DialWebSocket, make(chan struct{}, 1), func(SocketState) {})
	if !errors.Is(err, ErrSubscribe) {
		t.Fatalf("err = %v, want ErrSubscribe", err)
	}
}

// Many heads while a pass is pending coalesce into one wake-up.
func TestSubscribeHeadsCoalescesWakeUps(t *testing.T) {
	note := `{"jsonrpc":"2.0","method":"eth_subscription","params":{"subscription":"0x1","result":{}}}`
	ep := subServer(t, `{"jsonrpc":"2.0","id":1,"result":"0x1"}`, []string{note, note, note, note})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wake := make(chan struct{}, 1)
	go WatchHeads(ctx, ep.DialWebSocket, wake, func(SocketState) {})
	<-wake
	time.Sleep(200 * time.Millisecond)
	if len(wake) > 1 {
		t.Fatalf("wake-ups did not coalesce: %d pending", len(wake))
	}
}
