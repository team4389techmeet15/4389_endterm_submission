//go:build darwin

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// rpcServer serves handler on 127.0.0.1 and returns its port.
func rpcServer(t *testing.T, handler http.HandlerFunc) int {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	_, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRPCCallRoundTrip(t *testing.T) {
	var got struct {
		JSONRPC string            `json:"jsonrpc"`
		ID      int               `json:"id"`
		Method  string            `json:"method"`
		Params  []json.RawMessage `json:"params"`
	}
	var gotReq *http.Request
	port := rpcServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotReq = r
		body, _ := io.ReadAll(r.Body)
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&got); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":"0x7a69"}`)
	})

	res, err := rpcCall(context.Background(), port, "eth_chainId")
	if err != nil {
		t.Fatal(err)
	}
	if string(res) != `"0x7a69"` {
		t.Fatalf("result %s", res)
	}
	if gotReq.Method != http.MethodPost || gotReq.URL.Path != "/" || gotReq.Host != "127.0.0.1:"+strconv.Itoa(port) ||
		gotReq.Header.Get("Content-Type") != "application/json" || gotReq.ProtoMajor != 1 || gotReq.ProtoMinor != 1 {
		t.Fatalf("request %s %s %s host %s type %q", gotReq.Method, gotReq.URL, gotReq.Proto, gotReq.Host, gotReq.Header.Get("Content-Type"))
	}
	if got.JSONRPC != "2.0" || got.ID != 1 || got.Method != "eth_chainId" || got.Params == nil || len(got.Params) != 0 {
		t.Fatalf("body %+v, want eth_chainId with empty params", got)
	}

	if _, err := rpcCall(context.Background(), port, "eth_getBalance", "0x00000000000000000000000000000000000000aa", "latest"); err != nil {
		t.Fatal(err)
	}
	if len(got.Params) != 2 || string(got.Params[1]) != `"latest"` {
		t.Fatalf("params %s", got.Params)
	}
}

func TestRPCCallCapsResponse(t *testing.T) {
	big := `{"jsonrpc":"2.0","id":1,"result":"` + strings.Repeat("a", 2<<20) + `"}`
	port := rpcServer(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, big) })
	if _, err := rpcCall(context.Background(), port, "eth_chainId"); err == nil {
		t.Fatal("a 2 MiB response was accepted")
	}
	chunked := rpcServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		io.WriteString(w, big)
	})
	if _, err := rpcCall(context.Background(), chunked, "eth_chainId"); err == nil {
		t.Fatal("a 2 MiB chunked response was accepted")
	}
	fits := `{"jsonrpc":"2.0","id":1,"result":"` + strings.Repeat("b", 1<<19) + `"}`
	small := rpcServer(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, fits) })
	if _, err := rpcCall(context.Background(), small, "eth_chainId"); err != nil {
		t.Fatalf("a 512 KiB response: %v", err)
	}
}

func TestRPCCallFailures(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"rpc error", func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"no such method"}}`)
		}},
		{"no result", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"jsonrpc":"2.0","id":1}`) }},
		{"http status", func(w http.ResponseWriter, r *http.Request) { http.Error(w, "nope", http.StatusServiceUnavailable) }},
		{"not json", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "<html>") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := rpcCall(context.Background(), rpcServer(t, tc.handler), "eth_chainId"); err == nil {
				t.Fatal("no error")
			}
		})
	}
}

func TestRPCCallHonorsContext(t *testing.T) {
	release := make(chan struct{})
	port := rpcServer(t, func(w http.ResponseWriter, r *http.Request) { <-release })
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := rpcCall(ctx, port, "eth_chainId")
	if err == nil {
		t.Fatal("no error from a server that never answers")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("rpcCall took %v after its context ended", took)
	}
	if !errors.Is(err, context.DeadlineExceeded) && !strings.Contains(err.Error(), "timeout") {
		t.Logf("error: %v", err)
	}
}

func TestDialLoopbackRefusesBadPorts(t *testing.T) {
	for _, port := range []int{0, -1, 65536} {
		if c, err := dialLoopback(context.Background(), port); err == nil {
			c.Close()
			t.Errorf("port %d dialed", port)
		}
	}
}
