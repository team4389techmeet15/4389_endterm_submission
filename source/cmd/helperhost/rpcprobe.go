//go:build darwin

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"
)

const (
	// rpcTimeout bounds one readiness call.
	rpcTimeout = 5 * time.Second
	// maxRPCResponse is the largest response body a readiness call reads.
	maxRPCResponse = 1 << 20
	// maxRPCHeader bounds the status line and headers of a response.
	maxRPCHeader = 64 << 10
)

// rpcCall sends one JSON-RPC 2.0 request to http://127.0.0.1:port/ over a
// connection of its own and returns the result. The package has no HTTP
// client (archtest), so it writes the request and reads the response itself.
func rpcCall(ctx context.Context, port int, method string, params ...any) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	if params == nil {
		params = []any{}
	}
	body, err := json.Marshal(struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int    `json:"id"`
		Method  string `json:"method"`
		Params  []any  `json:"params"`
	}{"2.0", 1, method, params})
	if err != nil {
		return nil, err
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Close = true

	conn, err := dialLoopback(ctx, port)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	// A cancelled context ends a blocked read or write at once.
	defer context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })()

	if err := req.Write(conn); err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(io.LimitReader(conn, maxRPCHeader+maxRPCResponse+1)), req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: HTTP status %d", method, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxRPCResponse+1))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	if len(raw) > maxRPCResponse {
		return nil, fmt.Errorf("%s: the response is over %d bytes", method, maxRPCResponse)
	}
	var out struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("%s: malformed response", method)
	}
	if out.Error != nil {
		return nil, fmt.Errorf("%s: error %d", method, out.Error.Code)
	}
	if len(out.Result) == 0 || string(out.Result) == "null" {
		return nil, fmt.Errorf("%s: no result", method)
	}
	return out.Result, nil
}
