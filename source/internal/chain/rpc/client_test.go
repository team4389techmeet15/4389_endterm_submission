package rpc

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"accesslayer/internal/egress"
)

type posterFunc func(ctx context.Context, body []byte) (*egress.Response, error)

func (f posterFunc) PostJSON(ctx context.Context, body []byte) (*egress.Response, error) {
	return f(ctx, body)
}

type noopJournal struct{}

func (noopJournal) BeginEgressAttempt(context.Context, egress.AttemptRecord) error { return nil }
func (noopJournal) FinishEgressAttempt(context.Context, string, egress.Outcome, int64) error {
	return nil
}

func TestNewRejectsNilAndWrongPurposeEndpoint(t *testing.T) {
	if _, err := New(nil); !errors.Is(err, ErrEndpoint) {
		t.Fatalf("New(nil) = %v, want ErrEndpoint", err)
	}
	if _, err := NewBroadcast(nil); !errors.Is(err, ErrEndpoint) {
		t.Fatalf("NewBroadcast(nil) = %v, want ErrEndpoint", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	rpcEP, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{
		RawURL: srv.URL, Journal: noopJournal{},
	}, egress.PurposeRPC)
	if err != nil {
		t.Fatal(err)
	}
	defer rpcEP.Close()

	simEP, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{
		RawURL: srv.URL, Journal: noopJournal{},
	}, egress.PurposeSim)
	if err != nil {
		t.Fatal(err)
	}
	defer simEP.Close()

	bcastEP, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{
		RawURL: srv.URL, Journal: noopJournal{},
	}, egress.PurposeBroadcast)
	if err != nil {
		t.Fatal(err)
	}
	defer bcastEP.Close()

	if _, err := New(rpcEP); err != nil {
		t.Fatalf("New(PurposeRPC): %v", err)
	}
	if _, err := New(simEP); err != nil {
		t.Fatalf("New(PurposeSim): %v", err)
	}
	if _, err := New(bcastEP); !errors.Is(err, ErrEndpoint) || !errors.Is(err, egress.ErrInvalidPurpose) {
		t.Fatalf("New(PurposeBroadcast) = %v, want ErrEndpoint+ErrInvalidPurpose", err)
	}

	if _, err := NewBroadcast(rpcEP); !errors.Is(err, ErrEndpoint) || !errors.Is(err, egress.ErrInvalidPurpose) {
		t.Fatalf("NewBroadcast(PurposeRPC) = %v, want ErrEndpoint+ErrInvalidPurpose", err)
	}
	if _, err := NewBroadcast(simEP); !errors.Is(err, ErrEndpoint) || !errors.Is(err, egress.ErrInvalidPurpose) {
		t.Fatalf("NewBroadcast(PurposeSim) = %v, want ErrEndpoint+ErrInvalidPurpose", err)
	}
	if _, err := NewBroadcast(bcastEP); err != nil {
		t.Fatalf("NewBroadcast(PurposeBroadcast): %v", err)
	}
}

func TestMethodAllowListEnforcedZeroNetworkOnRefusal(t *testing.T) {
	var calls int
	client, err := newWithPoster(posterFunc(func(_ context.Context, body []byte) (*egress.Response, error) {
		calls++
		var wire struct {
			JSONRPC string `json:"jsonrpc"`
			ID      uint64 `json:"id"`
			Method  string `json:"method"`
			Params  []any  `json:"params"`
		}
		if err := json.Unmarshal(body, &wire); err != nil {
			t.Fatalf("unmarshal wire: %v", err)
		}
		if wire.JSONRPC != "2.0" || wire.ID != 1 || wire.Method != "eth_getBalance" || len(wire.Params) != 2 {
			t.Fatalf("unexpected wire: %+v", wire)
		}
		return &egress.Response{StatusCode: 200, Body: []byte(`{"jsonrpc":"2.0","id":1,"result":"0x5"}`)}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}

	allowed20 := []string{
		"eth_chainId",
		"eth_blockNumber",
		"eth_getBlockByNumber",
		"eth_getBlockByHash",
		"eth_getBalance",
		"eth_getCode",
		"eth_getStorageAt",
		"eth_getTransactionCount",
		"eth_call",
		"eth_estimateGas",
		"eth_feeHistory",
		"eth_gasPrice",
		"eth_maxPriorityFeePerGas",
		"eth_getLogs",
		"eth_getTransactionByHash",
		"eth_getTransactionReceipt",
		"eth_getBlockReceipts",
		"eth_createAccessList",
		"eth_simulateV1",
		"eth_config",
		"net_version",
	}
	if len(readMethods) != len(allowed20) {
		t.Fatalf("readMethods has %d entries, want %d", len(readMethods), len(allowed20))
	}
	for _, allowed := range allowed20 {
		if !AllowedRead(allowed) {
			t.Errorf("AllowedRead(%q) = false, want true", allowed)
		}
	}

	disallowed := []string{
		"eth_sendRawTransaction",
		"eth_sendTransaction",
		"eth_sign",
		"personal_sign",
		"eth_signTransaction",
		"eth_accounts",
		"evm_mine",
		"anvil_setBalance",
		"debug_traceTransaction",
		"admin_nodeInfo",
		"",
	}
	for _, m := range disallowed {
		if AllowedRead(m) {
			t.Errorf("AllowedRead(%q) = true, want false", m)
		}
		if _, err := client.Call(context.Background(), m, "0xdead"); !errors.Is(err, ErrMethod) {
			t.Errorf("Call(%q) err = %v, want ErrMethod", m, err)
		}
		if _, err := client.CallBatch(context.Background(), []BatchCall{{Method: "eth_chainId"}, {Method: m}}); !errors.Is(err, ErrMethod) {
			t.Errorf("CallBatch(..., %q) err = %v, want ErrMethod", m, err)
		}
	}
	if calls != 0 {
		t.Fatalf("disallowed methods made %d outbound calls, want 0", calls)
	}

	raw, err := client.Call(context.Background(), "eth_getBalance", "0x000000000000000000000000000000000000dead", map[string]any{"blockHash": "0x" + strings.Repeat("1", 64), "requireCanonical": true})
	if err != nil || string(raw) != `"0x5"` || calls != 1 {
		t.Fatalf("Call(eth_getBalance) = %s, %v (calls=%d)", raw, err, calls)
	}
}

func TestCallBatchMatchingAndOutOfOrderAndRemoteErrors(t *testing.T) {
	var posts int
	client, err := newWithPoster(posterFunc(func(_ context.Context, body []byte) (*egress.Response, error) {
		posts++
		var reqs []jsonRPCRequest
		if err := json.Unmarshal(body, &reqs); err != nil {
			t.Fatalf("expected JSON-RPC batch array: %v", err)
		}
		if len(reqs) != 3 {
			t.Fatalf("len(reqs) = %d, want 3", len(reqs))
		}
		// Return responses intentionally out of order, with one RemoteError carrying untrusted message.
		resp := []map[string]any{
			{"jsonrpc": "2.0", "id": reqs[2].ID, "error": map[string]any{"code": -32601, "message": "SECRET_BATCH_MSG"}},
			{"jsonrpc": "2.0", "id": reqs[0].ID, "result": "0xaa36a7"},
			{"jsonrpc": "2.0", "id": reqs[1].ID, "result": "0x10"},
		}
		data, _ := json.Marshal(resp)
		return &egress.Response{StatusCode: 200, Body: data}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}

	res, err := client.CallBatch(context.Background(), []BatchCall{
		{Method: "eth_chainId"},
		{Method: "eth_blockNumber"},
		{Method: "eth_config"},
	})
	if err != nil {
		t.Fatalf("CallBatch: %v", err)
	}
	if posts != 1 || len(res) != 3 {
		t.Fatalf("posts=%d len(res)=%d", posts, len(res))
	}
	if res[0].Err != nil || string(res[0].Result) != `"0xaa36a7"` {
		t.Fatalf("res[0] = %+v", res[0])
	}
	if res[1].Err != nil || string(res[1].Result) != `"0x10"` {
		t.Fatalf("res[1] = %+v", res[1])
	}
	var rem *RemoteError
	if !errors.As(res[2].Err, &rem) || rem.Code != -32601 {
		t.Fatalf("res[2].Err = %v, want RemoteError(-32601)", res[2].Err)
	}
	if strings.Contains(res[2].Err.Error(), "SECRET_BATCH_MSG") {
		t.Fatalf("batch RemoteError leaked upstream message: %v", res[2].Err)
	}
}

func TestCallBatchFallbackToSingleIsSticky(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failResp *egress.Response
	}{
		{
			name:     "http_400_refusal",
			failResp: &egress.Response{StatusCode: 400, Body: []byte("batch requests disabled")},
		},
		{
			name:     "jsonrpc_error_object_refusal",
			failResp: &egress.Response{StatusCode: 200, Body: []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"batch not supported"}}`)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var batchPosts, singlePosts atomic.Int32
			client, _ := newWithPoster(posterFunc(func(_ context.Context, body []byte) (*egress.Response, error) {
				trimmed := strings.TrimSpace(string(body))
				if strings.HasPrefix(trimmed, "[") {
					batchPosts.Add(1)
					return tc.failResp, nil
				}
				singlePosts.Add(1)
				var req jsonRPCRequest
				if err := json.Unmarshal(body, &req); err != nil {
					t.Fatal(err)
				}
				val := `"0x1"`
				if req.Method == "eth_chainId" {
					val = `"0xaa36a7"`
				}
				b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": json.RawMessage(val)})
				return &egress.Response{StatusCode: 200, Body: b}, nil
			}))

			calls := []BatchCall{{Method: "eth_chainId"}, {Method: "eth_blockNumber"}}
			res1, err := client.CallBatch(context.Background(), calls)
			if err != nil {
				t.Fatalf("first CallBatch fallback: %v", err)
			}
			if string(res1[0].Result) != `"0xaa36a7"` || string(res1[1].Result) != `"0x1"` {
				t.Fatalf("res1 = %+v", res1)
			}
			if batchPosts.Load() != 1 || singlePosts.Load() != 2 {
				t.Fatalf("first batch posts=%d single=%d, want 1/2", batchPosts.Load(), singlePosts.Load())
			}

			// Second CallBatch must NOT attempt a batch array again (sticky fallback).
			res2, err := client.CallBatch(context.Background(), calls)
			if err != nil {
				t.Fatalf("second CallBatch: %v", err)
			}
			if string(res2[0].Result) != `"0xaa36a7"` || string(res2[1].Result) != `"0x1"` {
				t.Fatalf("res2 = %+v", res2)
			}
			if batchPosts.Load() != 1 || singlePosts.Load() != 4 {
				t.Fatalf("second batch posts=%d single=%d, want 1/4", batchPosts.Load(), singlePosts.Load())
			}
		})
	}
}

func TestCallBatchDoesNotFallbackOnMalformedArrayOr5xxOr429(t *testing.T) {
	// Malformed arrays (duplicate keys, duplicate IDs, missing IDs, unknown IDs) MUST fail closed.
	badArrays := map[string]string{
		"duplicate_key_in_elem": `[{"jsonrpc":"2.0","id":1,"id":1,"result":"0x1"},{"jsonrpc":"2.0","id":2,"result":"0x2"}]`,
		"duplicate_id":          `[{"jsonrpc":"2.0","id":1,"result":"0x1"},{"jsonrpc":"2.0","id":1,"result":"0x2"}]`,
		"missing_id":            `[{"jsonrpc":"2.0","id":1,"result":"0x1"}]`,
		"unknown_id":            `[{"jsonrpc":"2.0","id":1,"result":"0x1"},{"jsonrpc":"2.0","id":99,"result":"0x2"}]`,
		"extra_elem":            `[{"jsonrpc":"2.0","id":1,"result":"0x1"},{"jsonrpc":"2.0","id":2,"result":"0x2"},{"jsonrpc":"2.0","id":3,"result":"0x3"}]`,
		"trailing_tokens":       `[{"jsonrpc":"2.0","id":1,"result":"0x1"},{"jsonrpc":"2.0","id":2,"result":"0x2"}] trailing`,
		"dup_error_code_key":    `[{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"code":-32001}},{"jsonrpc":"2.0","id":2,"result":"0x2"}]`,
	}
	for name, body := range badArrays {
		t.Run(name, func(t *testing.T) {
			var posts int
			client, _ := newWithPoster(posterFunc(func(_ context.Context, _ []byte) (*egress.Response, error) {
				posts++
				return &egress.Response{StatusCode: 200, Body: []byte(body)}, nil
			}))
			_, err := client.CallBatch(context.Background(), []BatchCall{{Method: "eth_chainId"}, {Method: "eth_blockNumber"}})
			if !errors.Is(err, ErrResponse) || posts != 1 {
				t.Fatalf("%s: err=%v posts=%d, want ErrResponse and 1 post", name, err, posts)
			}
		})
	}

	// HTTP 429 and 503 must NOT fall back to sequential calls.
	for _, status := range []int{401, 429, 500, 503} {
		var posts int
		client, _ := newWithPoster(posterFunc(func(_ context.Context, _ []byte) (*egress.Response, error) {
			posts++
			return &egress.Response{StatusCode: status, Body: []byte("busy")}, nil
		}))
		_, err := client.CallBatch(context.Background(), []BatchCall{{Method: "eth_chainId"}, {Method: "eth_blockNumber"}})
		var httpErr *HTTPStatusError
		if !errors.As(err, &httpErr) || httpErr.StatusCode != status || posts != 1 {
			t.Fatalf("status %d: err=%v posts=%d, want HTTPStatusError(%d) and 1 post", status, err, posts, status)
		}
	}
}

func TestBroadcastClientSendRawTransaction(t *testing.T) {
	wantHash := "0x" + strings.Repeat("ab", 32)
	var seenMethod string
	var seenParams []any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var wire jsonRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		seenMethod = wire.Method
		seenParams = wire.Params
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      wire.ID,
			"result":  strings.ToUpper(wantHash[:2]) + strings.ToUpper(wantHash[2:]), // verify lowercased output? Keep 0x lowercase!
		})
	}))
	defer srv.Close()

	// Rewrite handler to send 0x with uppercase hex digits so we verify lowercase normalization.
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var wire jsonRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		seenMethod = wire.Method
		seenParams = wire.Params
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      wire.ID,
			"result":  "0x" + strings.Repeat("AB", 32),
		})
	})

	ep, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{
		RawURL:  srv.URL,
		Journal: noopJournal{},
	}, egress.PurposeBroadcast)
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()

	bc, err := NewBroadcast(ep)
	if err != nil {
		t.Fatal(err)
	}

	// Malformed hex refused with zero network activity.
	for _, bad := range []string{"", "0x", "0x1", "1234", "0xzz"} {
		if _, err := bc.SendRawTransaction(context.Background(), bad); !errors.Is(err, ErrInvalidSignedTx) {
			t.Errorf("SendRawTransaction(%q) = %v, want ErrInvalidSignedTx", bad, err)
		}
	}
	if seenMethod != "" {
		t.Fatalf("malformed signed tx made outbound call: %s", seenMethod)
	}

	gotHash, err := bc.SendRawTransaction(context.Background(), "0x02f865")
	if err != nil {
		t.Fatalf("SendRawTransaction: %v", err)
	}
	if gotHash != wantHash || seenMethod != "eth_sendRawTransaction" || len(seenParams) != 1 || seenParams[0] != "0x02f865" {
		t.Fatalf("got hash=%s method=%s params=%v", gotHash, seenMethod, seenParams)
	}
}

func TestDecodeResponseRejectsMalformedAndStripsUntrustedMessages(t *testing.T) {
	badBodies := []string{
		`{"jsonrpc":"2.0","id":2,"result":"0x1"}`,
		`{"jsonrpc":"2.0","id":"1","result":"0x1"}`,
		`{"jsonrpc":"2.0","id":null,"result":"0x1"}`,
		`{"jsonrpc":"1.0","id":1,"result":"0x1"}`,
		`{"jsonrpc":"2.0","id":1,"id":1,"result":"0x1"}`,
		`{"jsonrpc":"2.0","id":1,"extra":true,"result":"0x1"}`,
		`{"jsonrpc":"2.0","id":1,"result":"0x1","error":{"code":-32000,"message":"bad"}}`,
		`{"jsonrpc":"2.0","id":1,"result":"0x1"} trailing`,
		`{"jsonrpc":"2.0","id":1}`,
		`{"jsonrpc":"2.0","id":1,"error":null}`,
		`{"jsonrpc":"2.0","id":1,"error":"string"}`,
		`{"jsonrpc":"2.0","id":1,"error":{"message":"missing code"}}`,
		`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"code":-32001}}`,
		`[]`,
		``,
	}
	for _, body := range badBodies {
		if _, err := decodeResponse([]byte(body), 1); !errors.Is(err, ErrResponse) {
			t.Errorf("decodeResponse(%q) = %v, want ErrResponse", body, err)
		}
	}

	// RemoteError preserves numeric code and strips untrusted message/data completely.
	_, err := decodeResponse([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32004,"message":"SECRET_ECHO_TOKEN_9999","data":"more untrusted text"}}`), 1)
	if !errors.Is(err, ErrRemote) {
		t.Fatalf("expected ErrRemote, got %v", err)
	}
	var rem *RemoteError
	if !errors.As(err, &rem) || rem.Code != -32004 {
		t.Fatalf("RemoteError = %+v, want Code -32004", rem)
	}
	if strings.Contains(err.Error(), "SECRET_ECHO_TOKEN_9999") || strings.Contains(err.Error(), "untrusted") {
		t.Fatalf("RemoteError leaked untrusted upstream text: %v", err)
	}
}

func TestRevertDataKeptOnlyAsBoundedHex(t *testing.T) {
	long := strings.Repeat("ab", maxRevertData+1)
	for body, want := range map[string]string{
		`{"jsonrpc":"2.0","id":1,"error":{"code":3,"message":"execution reverted","data":"0x556f1830aa"}}`:    "556f1830aa",
		`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"execution reverted","data":"0x556F1830"}}`: "556f1830",
		`{"jsonrpc":"2.0","id":1,"error":{"code":-32004,"data":"0x556f1830"}}`:                                "",
		`{"jsonrpc":"2.0","id":1,"error":{"code":3,"data":"execution reverted: no"}}`:                         "",
		`{"jsonrpc":"2.0","id":1,"error":{"code":3,"data":{"data":"0x556f1830"}}}`:                            "",
		`{"jsonrpc":"2.0","id":1,"error":{"code":3,"data":"0x` + long + `"}}`:                                 "",
		`{"jsonrpc":"2.0","id":1,"error":{"code":3,"data":"0x1"}}`:                                            "",
	} {
		_, err := decodeResponse([]byte(body), 1)
		var rem *RemoteError
		if !errors.As(err, &rem) {
			t.Fatalf("%s: %v", body, err)
		}
		if got := hex.EncodeToString(rem.RevertData()); got != want {
			t.Errorf("%s: revert data %q, want %q", body, got, want)
		}
		// The exported field holds only what RevertData returns, so a direct reader gets
		// no data of another code either.
		if got := hex.EncodeToString(rem.Data); got != want {
			t.Errorf("%s: stored data %q, want %q", body, got, want)
		}
		if strings.Contains(err.Error(), "556f") || strings.Contains(err.Error(), "reverted") {
			t.Errorf("%s: the error text shows upstream data: %v", body, err)
		}
	}
}

func TestHTTPStatusClassificationStripsUpstreamBody(t *testing.T) {
	cases := []struct {
		status int
		want   error
	}{
		{401, ErrAuthFailed},
		{403, ErrAuthFailed},
		{429, ErrRateLimited},
		{500, ErrHTTPStatus},
		{502, ErrHTTPStatus},
	}
	for _, tc := range cases {
		client, _ := newWithPoster(posterFunc(func(_ context.Context, _ []byte) (*egress.Response, error) {
			return &egress.Response{
				StatusCode: tc.status,
				Body:       []byte("SENSITIVE_UPSTREAM_BODY_LEAK_XYZ"),
			}, nil
		}))
		_, err := client.Call(context.Background(), "eth_chainId")
		if !errors.Is(err, tc.want) {
			t.Errorf("HTTP %d -> %v, want %v", tc.status, err, tc.want)
		}
		var httpErr *HTTPStatusError
		if !errors.As(err, &httpErr) || httpErr.StatusCode != tc.status {
			t.Errorf("HTTP %d -> HTTPStatusError %+v", tc.status, httpErr)
		}
		if strings.Contains(err.Error(), "SENSITIVE_UPSTREAM_BODY_LEAK_XYZ") {
			t.Errorf("HTTP %d leaked upstream body: %v", tc.status, err)
		}
	}
}

func TestBoundEgressRPCEndpointIntegration(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var wire struct {
			ID     uint64 `json:"id"`
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      wire.ID,
			"result":  "0x7a69",
		})
	}))
	defer srv.Close()

	ep, err := egress.NewRPCEndpoint(egress.RPCEndpointConfig{
		RawURL:           srv.URL + "/v2/super-secret-rpc-key",
		DestinationLabel: srv.URL,
		Journal:          noopJournal{},
	})
	if err != nil {
		t.Fatalf("NewRPCEndpoint: %v", err)
	}
	defer ep.Close()

	client, err := New(ep)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	res, err := client.Call(context.Background(), "eth_chainId")
	if err != nil || string(res) != `"0x7a69"` {
		t.Fatalf("eth_chainId = %s, %v", res, err)
	}

	// Transport error must never leak keyed RPC path.
	srv.Close()
	_, err = client.Call(context.Background(), "eth_chainId")
	if err == nil {
		t.Fatal("expected transport error after server close")
	}
	if strings.Contains(err.Error(), "super-secret-rpc-key") {
		t.Fatalf("transport error leaked RPC key: %v", err)
	}
}

// CallBatchStrict never turns a refused batch into single calls: the refusal costs the
// one batch request, later strict batches send nothing, and CallBatch still falls back.
func TestCallBatchStrictSendsNoSingleCalls(t *testing.T) {
	for _, failResp := range []*egress.Response{
		{StatusCode: 400, Body: []byte("batch requests disabled")},
		{StatusCode: 200, Body: []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"batch not supported"}}`)},
	} {
		var batchPosts, singlePosts atomic.Int32
		client, _ := newWithPoster(posterFunc(func(_ context.Context, body []byte) (*egress.Response, error) {
			if strings.HasPrefix(strings.TrimSpace(string(body)), "[") {
				batchPosts.Add(1)
				return failResp, nil
			}
			singlePosts.Add(1)
			var req jsonRPCRequest
			if err := json.Unmarshal(body, &req); err != nil {
				t.Fatal(err)
			}
			b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": "0x1"})
			return &egress.Response{StatusCode: 200, Body: b}, nil
		}))
		calls := []BatchCall{{Method: "eth_chainId"}, {Method: "eth_blockNumber"}}
		for i := 0; i < 2; i++ {
			if _, err := client.CallBatchStrict(context.Background(), calls); !errors.Is(err, ErrBatchRefused) {
				t.Fatalf("strict batch %d: %v, want ErrBatchRefused", i, err)
			}
		}
		if batchPosts.Load() != 1 || singlePosts.Load() != 0 {
			t.Fatalf("strict batches posted %d batches and %d single calls, want 1 and 0", batchPosts.Load(), singlePosts.Load())
		}
		if _, err := client.CallBatch(context.Background(), calls); err != nil || singlePosts.Load() != 2 {
			t.Fatalf("CallBatch after the refusal: %v, %d single calls", err, singlePosts.Load())
		}
	}
}
