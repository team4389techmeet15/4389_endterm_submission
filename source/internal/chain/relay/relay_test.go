package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/store"
)

type storeJournal struct {
	st *store.Store
}

func (j storeJournal) BeginEgressAttempt(ctx context.Context, rec egress.AttemptRecord) error {
	return j.st.RecordEgressStart(ctx, store.EgressAttempt{
		AttemptID:        rec.AttemptID,
		Purpose:          store.EgressPurpose(rec.Purpose),
		DestinationLabel: rec.DestinationLabel,
		CorrelationID:    rec.CorrelationID,
		StartedAtMs:      rec.StartedAtMs,
		Scope:            rec.Scope,
		Party:            store.EgressParty(rec.Party),
		RequestBytes:     rec.RequestBytes,
		Summary:          rec.Summary,
	})
}

func (j storeJournal) FinishEgressAttempt(ctx context.Context, attemptID string, outcome egress.Outcome, completedAtMs int64) error {
	return j.st.FinishEgressAttempt(ctx, attemptID, store.EgressOutcome(outcome), completedAtMs)
}

func newTestServer() *Server {
	s := newServer()
	s.available = true
	return s
}

func doRelayReq(s *Server, method, target, host, contentType, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://"+ExpectedHost+target, strings.NewReader(body))
	req.Host = host
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, req)
	return w
}

func extractSessionPath(t *testing.T, sessionURL string) string {
	t.Helper()
	prefix := "http://" + ListenAddr
	if !strings.HasPrefix(sessionURL, prefix+"/s/") {
		t.Fatalf("unexpected sessionURL %q", sessionURL)
	}
	path := strings.TrimPrefix(sessionURL, prefix)
	tok := strings.TrimPrefix(path, "/s/")
	if len(tok) != 32 || !isHexToken32(tok) {
		t.Fatalf("unexpected session token %q (len=%d)", tok, len(tok))
	}
	return path
}

func TestRelaySessionLifecycleWrongTokenHostAndHeaders(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	journal := storeJournal{st: st}

	var upstreamHits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":"0xaa36a7"}`, req.ID)
	}))
	defer up.Close()

	simEP, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{
		RawURL:  up.URL + "/v2/sim-secret-path",
		Journal: journal,
	}, egress.PurposeSim)
	if err != nil {
		t.Fatal(err)
	}
	defer simEP.Close()

	// Non-PurposeSim endpoints must be refused by OpenSession.
	rpcEP, err := egress.NewRPCEndpoint(egress.RPCEndpointConfig{RawURL: up.URL, Journal: journal})
	if err != nil {
		t.Fatal(err)
	}
	defer rpcEP.Close()

	s := newTestServer()
	defer s.Close()

	if u, closeFn := s.OpenSession(rpcEP, "corr-bad", ""); u != "" {
		closeFn()
		t.Fatalf("OpenSession accepted non-PurposeSim endpoint: %q", u)
	}
	if u, closeFn := s.OpenSession(nil, "corr-nil", ""); u != "" {
		closeFn()
		t.Fatalf("OpenSession accepted nil endpoint: %q", u)
	}

	validBody := `{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}`

	// 1. No active session -> 404 immediately.
	for _, p := range []string{"/", "/s/", "/s/0123456789abcdef0123456789abcdef"} {
		res := doRelayReq(s, http.MethodPost, p, ExpectedHost, "application/json", validBody)
		if res.Code != http.StatusNotFound {
			t.Fatalf("no-session %s status = %d, want 404", p, res.Code)
		}
	}

	// 2. Open active session.
	sessURL, closeSession := s.OpenSession(simEP, "corr-sim-session-1", "")
	sessPath := extractSessionPath(t, sessURL)

	// Wrong Host header -> 403 Forbidden (defends against DNS rebinding).
	for _, badHost := range []string{"localhost:42872", "evil.example:42872", "127.0.0.1:42871", ""} {
		res := doRelayReq(s, http.MethodPost, sessPath, badHost, "application/json", validBody)
		if res.Code != http.StatusForbidden {
			t.Fatalf("bad Host %q status = %d, want 403", badHost, res.Code)
		}
	}

	// Wrong token, query string, or trailing path -> 404 Not Found.
	wrongToken := "/s/" + strings.Repeat("a", 32)
	if wrongToken == sessPath {
		wrongToken = "/s/" + strings.Repeat("b", 32)
	}
	for _, badPath := range []string{wrongToken, sessPath + "/extra", sessPath + "?foo=1", "/", "/s/not-hex"} {
		res := doRelayReq(s, http.MethodPost, badPath, ExpectedHost, "application/json", validBody)
		if res.Code != http.StatusNotFound {
			t.Fatalf("bad path %q status = %d, want 404", badPath, res.Code)
		}
	}

	// Non-POST method -> 405 Method Not Allowed.
	if res := doRelayReq(s, http.MethodGet, sessPath, ExpectedHost, "application/json", ""); res.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", res.Code)
	}

	// Wrong Content-Type -> 415 Unsupported Media Type.
	for _, badCT := range []string{"", "text/plain", "application/x-www-form-urlencoded"} {
		res := doRelayReq(s, http.MethodPost, sessPath, ExpectedHost, badCT, validBody)
		if res.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("bad Content-Type %q status = %d, want 415", badCT, res.Code)
		}
	}

	if upstreamHits.Load() != 0 {
		t.Fatalf("rejected requests hit upstream %d times, want 0", upstreamHits.Load())
	}

	// Valid request succeeds with security headers.
	okRes := doRelayReq(s, http.MethodPost, sessPath, ExpectedHost, "application/json; charset=utf-8", validBody)
	if okRes.Code != http.StatusOK {
		t.Fatalf("valid POST status = %d body=%s", okRes.Code, okRes.Body.String())
	}
	if okRes.Header().Get("Cache-Control") != "no-store" || okRes.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing security headers: %v", okRes.Header())
	}
	if !strings.Contains(okRes.Body.String(), `"result":"0xaa36a7"`) {
		t.Fatalf("unexpected body: %s", okRes.Body.String())
	}

	// Verify PurposeSim journal row with exact correlation_id and zero secret leak.
	rows, err := st.ListEgressAttempts(ctx, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("expected 1 egress_attempts row, got %+v err=%v", rows, err)
	}
	if rows[0].Purpose != store.PurposeSim || rows[0].CorrelationID != core.CorrelationID("corr-sim-session-1") || rows[0].Outcome != store.EgressOutcomeOK {
		t.Fatalf("unexpected journal row: %+v", rows[0])
	}
	if strings.Contains(rows[0].DestinationLabel, "sim-secret-path") {
		t.Fatalf("secret leaked in destination_label: %q", rows[0].DestinationLabel)
	}

	// 3. After closeFn(), path immediately returns 404 Not Found with zero upstream calls.
	hitsBeforeClose := upstreamHits.Load()
	closeSession()
	closeSession() // idempotent
	afterClose := doRelayReq(s, http.MethodPost, sessPath, ExpectedHost, "application/json", validBody)
	if afterClose.Code != http.StatusNotFound {
		t.Fatalf("after closeFn status = %d, want 404", afterClose.Code)
	}
	if upstreamHits.Load() != hitsBeforeClose {
		t.Fatalf("closed session hit upstream")
	}
}

// TestRelayFilesReadsUnderTheScopeThatOpenedTheSession runs two simulations that share a
// correlation id, as two simulations of one turn do, with their reads interleaved. Each
// relayed read is filed under the scope of the context that opened its session, and a
// session opened outside any scope files its reads under none.
func TestRelayFilesReadsUnderTheScopeThatOpenedTheSession(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":"0x1"}`, req.ID)
	}))
	defer up.Close()
	simEP, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: up.URL, Journal: storeJournal{st: st}}, egress.PurposeSim)
	if err != nil {
		t.Fatal(err)
	}
	defer simEP.Close()

	s := newTestServer()
	defer s.Close()
	urlA, closeA := s.OpenSession(simEP, "corr-shared", "turn_a")
	defer closeA()
	urlB, closeB := s.OpenSession(simEP, "corr-shared", "turn_b")
	defer closeB()
	urlNone, closeNone := s.OpenSession(simEP, "corr-shared", "")
	defer closeNone()
	// An unsafe scope files nothing under any scope.
	urlBad, closeBad := s.OpenSession(simEP, "corr-shared", "turn a")
	defer closeBad()
	// The read-only fork session files its reads under its opener's scope too.
	urlFork, closeFork := s.OpenForkSession(simEP, "corr-shared", "turn_a")
	defer closeFork()
	body := `{"jsonrpc":"2.0","id":1,"method":"eth_getBalance","params":[]}`
	paths := []string{sessionPath(t, urlFork, "f")}
	for _, u := range []string{urlA, urlB, urlA, urlNone, urlB, urlBad} {
		paths = append(paths, extractSessionPath(t, u))
	}
	for _, path := range paths {
		if res := doRelayReq(s, http.MethodPost, path, ExpectedHost, "application/json", body); res.Code != http.StatusOK {
			t.Fatalf("relay status %d: %s", res.Code, res.Body.String())
		}
	}
	rows, err := st.ListEgressAttempts(ctx, 20)
	if err != nil || len(rows) != 7 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	for scope, want := range map[string]int{"turn_a": 3, "turn_b": 2} {
		listed, err := st.ListEgressByScope(ctx, scope)
		if err != nil || len(listed) != want {
			t.Fatalf("%s rows = %+v, %v", scope, listed, err)
		}
		for _, r := range listed {
			if r.CorrelationID != "corr-shared" || r.Party != store.EgressPartyLocal || r.Summary != `{"methods":{"eth_getBalance":1}}` {
				t.Fatalf("%s row = %+v", scope, r)
			}
		}
	}
}

func TestRelayMethodAllowListBatchCapAndBodyCap(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	journal := storeJournal{st: st}

	var mu sync.Mutex
	var forwarded []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		forwarded = append(forwarded, req.Method)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "eth_getTransactionReceipt":
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":null}`, req.ID)
			return
		case "eth_chainId", "net_version":
			// A sim session refuses chain 1, so the upstream names Sepolia.
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":"0xaa36a7"}`, req.ID)
			return
		}
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":"0x1"}`, req.ID)
	}))
	defer up.Close()

	simEP, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{
		RawURL:  up.URL,
		Journal: journal,
	}, egress.PurposeSim)
	if err != nil {
		t.Fatal(err)
	}
	defer simEP.Close()

	s := newTestServer()
	defer s.Close()
	sessURL, closeSess := s.OpenSession(simEP, "corr-methods-1", "")
	defer closeSess()
	sessPath := extractSessionPath(t, sessURL)

	// 1. Disallowed write/admin/signing methods MUST return -32601 with ZERO upstream hits.
	disallowed := []string{
		"eth_sendRawTransaction",
		"eth_sendTransaction",
		"eth_accounts",
		"eth_sign",
		"eth_signTransaction",
		"personal_sign",
		"personal_unlockAccount",
		"anvil_impersonateAccount",
		"anvil_setBalance",
		"evm_mine",
		"debug_traceTransaction",
		"admin_nodeInfo",
	}
	for i, m := range disallowed {
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q,"params":[]}`, i+1, m)
		res := doRelayReq(s, http.MethodPost, sessPath, ExpectedHost, "application/json", body)
		if res.Code != http.StatusOK {
			t.Fatalf("method %s status = %d, want 200 with JSON-RPC -32601", m, res.Code)
		}
		var out rpcResponse
		if err := json.Unmarshal(res.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal %s: %v", m, err)
		}
		if out.Error == nil || out.Error.Code != -32601 || out.Result != nil {
			t.Fatalf("method %s response = %+v, want error -32601", m, out)
		}
	}

	// Malformed requests (unknown field, null id, wrong jsonrpc) return -32600 with zero upstream hits.
	for _, bad := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"eth_chainId","extra":true}`,
		`{"jsonrpc":"2.0","id":null,"method":"eth_chainId","params":[]}`,
		`{"jsonrpc":"1.0","id":1,"method":"eth_chainId","params":[]}`,
	} {
		res := doRelayReq(s, http.MethodPost, sessPath, ExpectedHost, "application/json", bad)
		if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"code":-32600`) {
			t.Fatalf("malformed %s got %d %s, want -32600", bad, res.Code, res.Body.String())
		}
	}

	mu.Lock()
	if len(forwarded) != 0 {
		t.Fatalf("disallowed/malformed methods reached upstream: %v", forwarded)
	}
	mu.Unlock()

	// 2. Oversized body (> 1 MiB) rejected with 413 Request Entity Too Large.
	bigBody := `{"jsonrpc":"2.0","id":1,"method":"eth_call","params":["` + strings.Repeat("a", int(MaxRequestBytes)) + `"]}`
	bigRes := doRelayReq(s, http.MethodPost, sessPath, ExpectedHost, "application/json", bigBody)
	if bigRes.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, want 413", bigRes.Code)
	}

	// 3. Batch cap > 100 (101 items) and empty batch [] rejected with 400 Bad Request.
	items101 := make([]string, MaxBatchSize+1)
	for i := range items101 {
		items101[i] = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"eth_chainId","params":[]}`, i+1)
	}
	batch101Res := doRelayReq(s, http.MethodPost, sessPath, ExpectedHost, "application/json", "["+strings.Join(items101, ",")+"]")
	if batch101Res.Code != http.StatusBadRequest {
		t.Fatalf("101-item batch status = %d, want 400", batch101Res.Code)
	}
	emptyBatchRes := doRelayReq(s, http.MethodPost, sessPath, ExpectedHost, "application/json", "[]")
	if emptyBatchRes.Code != http.StatusBadRequest {
		t.Fatalf("empty batch status = %d, want 400", emptyBatchRes.Code)
	}

	mu.Lock()
	if len(forwarded) != 0 {
		t.Fatalf("oversized/over-cap requests reached upstream: %v", forwarded)
	}
	mu.Unlock()

	// 4. Mixed batch: all 17 allowed read methods + 1 write method in one batch!
	allowedList := []string{
		"eth_chainId",
		"eth_blockNumber",
		"eth_getBlockByNumber",
		"eth_getBlockByHash",
		"eth_getBalance",
		"eth_getCode",
		"eth_getStorageAt",
		"eth_getTransactionCount",
		"eth_call",
		"eth_feeHistory",
		"eth_gasPrice",
		"eth_maxPriorityFeePerGas",
		"eth_getLogs",
		"eth_getTransactionByHash",
		"eth_getTransactionReceipt",
		"eth_createAccessList",
		"net_version",
	}
	var batchParts []string
	for i, m := range allowedList {
		batchParts = append(batchParts, fmt.Sprintf(`{"jsonrpc":"2.0","id":"req-%d","method":%q,"params":[]}`, i, m))
	}
	batchParts = append(batchParts, `{"jsonrpc":"2.0","id":"write-blocked","method":"eth_sendRawTransaction","params":["0xdead"]}`)

	batchRes := doRelayReq(s, http.MethodPost, sessPath, ExpectedHost, "application/json", "  ["+strings.Join(batchParts, ",")+"]")
	if batchRes.Code != http.StatusOK {
		t.Fatalf("mixed batch status = %d body=%s", batchRes.Code, batchRes.Body.String())
	}
	var replies []rpcResponse
	if err := json.Unmarshal(batchRes.Body.Bytes(), &replies); err != nil {
		t.Fatalf("unmarshal batch replies: %v", err)
	}
	if len(replies) != len(allowedList)+1 {
		t.Fatalf("got %d batch replies, want %d", len(replies), len(allowedList)+1)
	}
	for i, m := range allowedList {
		if replies[i].Error != nil {
			t.Fatalf("allowed method %s failed: %+v", m, replies[i])
		}
		if m == "eth_getTransactionReceipt" {
			if string(bytes.TrimSpace(replies[i].Result)) != "null" {
				t.Fatalf("eth_getTransactionReceipt result = %s, want null", string(replies[i].Result))
			}
		} else if m == "eth_chainId" || m == "net_version" {
			if string(bytes.TrimSpace(replies[i].Result)) != `"0xaa36a7"` {
				t.Fatalf("%s result = %s, want \"0xaa36a7\"", m, string(replies[i].Result))
			}
		} else if string(bytes.TrimSpace(replies[i].Result)) != `"0x1"` {
			t.Fatalf("allowed method %s result = %s, want \"0x1\"", m, string(replies[i].Result))
		}
	}
	last := replies[len(replies)-1]
	if last.Error == nil || last.Error.Code != -32601 {
		t.Fatalf("write item in batch got %+v, want -32601", last)
	}

	mu.Lock()
	gotForwarded := append([]string(nil), forwarded...)
	mu.Unlock()
	if len(gotForwarded) != len(allowedList) {
		t.Fatalf("forwarded %d methods, want %d: %v", len(gotForwarded), len(allowedList), gotForwarded)
	}
}

func TestRelayForwardsWithPurposeSimTorIsolation(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	journal := storeJournal{st: st}

	// Minimal fake SOCKS5 server recording ATYP=0x03 and RFC 1929 username.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	type captured struct {
		user string
		atyp byte
		host string
	}
	var mu sync.Mutex
	var got []captured

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				var hdr [2]byte
				if _, err := io.ReadFull(conn, hdr[:]); err != nil {
					return
				}
				if _, err := io.ReadFull(conn, make([]byte, hdr[1])); err != nil {
					return
				}
				_, _ = conn.Write([]byte{0x05, 0x02})

				var authHdr [2]byte
				if _, err := io.ReadFull(conn, authHdr[:]); err != nil {
					return
				}
				user := make([]byte, authHdr[1])
				if _, err := io.ReadFull(conn, user); err != nil {
					return
				}
				var pLen [1]byte
				if _, err := io.ReadFull(conn, pLen[:]); err != nil {
					return
				}
				if _, err := io.ReadFull(conn, make([]byte, pLen[0])); err != nil {
					return
				}
				_, _ = conn.Write([]byte{0x01, 0x00})

				var reqHdr [4]byte
				if _, err := io.ReadFull(conn, reqHdr[:]); err != nil {
					return
				}
				var host string
				if reqHdr[3] == 0x03 {
					var l [1]byte
					if _, err := io.ReadFull(conn, l[:]); err != nil {
						return
					}
					hb := make([]byte, l[0])
					if _, err := io.ReadFull(conn, hb); err != nil {
						return
					}
					host = string(hb)
				}
				_, _ = io.ReadFull(conn, make([]byte, 2))
				mu.Lock()
				got = append(got, captured{user: string(user), atyp: reqHdr[3], host: host})
				mu.Unlock()
				// Refuse exit stream after recording Tor circuit auth + remote DNS target.
				_, _ = conn.Write([]byte{0x05, 0x04, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
			}(c)
		}
	}()

	simEP, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{
		RawURL:   "https://sim-upstream.tor-relay-test.example/v2/secret-rpc-token-999",
		Journal:  journal,
		TorSOCKS: ln.Addr().String(),
	}, egress.PurposeSim)
	if err != nil {
		t.Fatal(err)
	}
	defer simEP.Close()

	s := newTestServer()
	defer s.Close()
	sessURL, closeSess := s.OpenSession(simEP, "corr-tor-sim-42", "")
	defer closeSess()
	sessPath := extractSessionPath(t, sessURL)

	res := doRelayReq(s, http.MethodPost, sessPath, ExpectedHost, "application/json",
		`{"jsonrpc":"2.0","id":7,"method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001","latest"]}`)
	if res.Code != http.StatusOK {
		t.Fatalf("relay status = %d body=%s", res.Code, res.Body.String())
	}
	if !strings.Contains(res.Body.String(), `"code":-32000`) || strings.Contains(res.Body.String(), "secret-rpc-token") {
		t.Fatalf("unexpected/leaky relay error body: %s", res.Body.String())
	}

	mu.Lock()
	calls := append([]captured(nil), got...)
	mu.Unlock()
	if len(calls) != 1 {
		t.Fatalf("expected 1 Tor SOCKS5 call, got %d", len(calls))
	}
	if calls[0].atyp != 0x03 || calls[0].host != "sim-upstream.tor-relay-test.example" || calls[0].user != "sim-corr-tor-sim-42" {
		t.Fatalf("unexpected Tor call: %+v", calls[0])
	}

	rows, err := st.ListEgressAttempts(ctx, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("expected 1 journal row, got %+v err=%v", rows, err)
	}
	if rows[0].Purpose != store.PurposeSim || rows[0].CorrelationID != core.CorrelationID("corr-tor-sim-42") || rows[0].Outcome != store.EgressOutcomeFailed {
		t.Fatalf("unexpected journal row: %+v", rows[0])
	}
	if strings.Contains(rows[0].DestinationLabel, "secret-rpc-token") {
		t.Fatalf("secret leaked in destination_label: %q", rows[0].DestinationLabel)
	}
}

func TestStartFixedLoopbackAndDegradedFallback(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	journal := storeJournal{st: st}

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":"0x7a69"}`, req.ID)
	}))
	defer up.Close()

	simEP, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{
		RawURL:  up.URL,
		Journal: journal,
	}, egress.PurposeSim)
	if err != nil {
		t.Fatal(err)
	}
	defer simEP.Close()

	srv := Start()
	if !srv.Available() {
		t.Skipf("port %s unavailable in this environment: %s", ListenAddr, srv.UnavailableReason())
	}
	defer func() { _ = srv.Close() }()

	// Second Start while 127.0.0.1:42872 is bound must degrade cleanly.
	degraded := Start()
	if degraded.Available() || degraded.UnavailableReason() == "" {
		_ = degraded.Close()
		t.Fatalf("expected second Start to degrade cleanly, got available=%v reason=%q", degraded.Available(), degraded.UnavailableReason())
	}
	if u, _ := degraded.OpenSession(simEP, "corr-degraded", ""); u != "" {
		t.Fatalf("degraded relay returned session URL %q", u)
	}

	sessURL, closeSess := srv.OpenSession(simEP, "corr-live-tcp", "")
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(sessURL, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}`))
	if err != nil {
		t.Fatalf("POST %s: %v", sessURL, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"result":"0x7a69"`) {
		t.Fatalf("live relay response = %d %s", resp.StatusCode, string(body))
	}

	closeSess()
	resp2, err := client.Post(sessURL, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"eth_chainId","params":[]}`))
	if err != nil {
		t.Fatalf("POST after close: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusNotFound {
		t.Fatalf("live relay after closeSess status = %d, want 404", resp2.StatusCode)
	}
}

// openSimSession opens a relay session whose PurposeSim endpoint forwards to upstreamURL.
func openSimSession(t *testing.T, upstreamURL, corrID string) (*Server, string) {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	simEP, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{
		RawURL:  upstreamURL,
		Journal: storeJournal{st: st},
	}, egress.PurposeSim)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(simEP.Close)
	s := newTestServer()
	t.Cleanup(func() { _ = s.Close() })
	sessURL, closeSess := s.OpenSession(simEP, corrID, "")
	t.Cleanup(closeSess)
	return s, extractSessionPath(t, sessURL)
}

func TestRelayBoundsUpstreamConcurrency(t *testing.T) {
	// The relay answers the items of one batch in order, so one batch never
	// has more than one read in flight. The burst to bound is many requests
	// on one session at once.
	const reads = 20
	// A literal, so that raising MaxUpstreamPerSession fails this test.
	const bound = 4

	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
	var inFlight, peak, hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		n := inFlight.Add(1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		<-release
		// Leave before replying: the relay holds its slot until the reply arrives.
		inFlight.Add(-1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":"0x1"}`, req.ID)
	}))
	defer up.Close()

	s, sessPath := openSimSession(t, up.URL, "corr-bound-1")

	var wg sync.WaitGroup
	defer wg.Wait()
	defer releaseAll()
	results := make([]*httptest.ResponseRecorder, reads)
	for i := range reads {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"eth_getStorageAt","params":["0x0000000000000000000000000000000000000001","0x%x","latest"]}`, i+1, i)
			results[i] = doRelayReq(s, http.MethodPost, sessPath, ExpectedHost, "application/json", body)
		}()
	}

	deadline := time.Now().Add(5 * time.Second)
	for inFlight.Load() < bound {
		if time.Now().After(deadline) {
			t.Fatalf("only %d upstream reads in flight after 5s, want %d", inFlight.Load(), bound)
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Give an unbounded relay time to send the remaining reads upstream.
	time.Sleep(200 * time.Millisecond)
	if got := peak.Load(); got != bound {
		t.Errorf("peak upstream reads in flight while blocked = %d, want %d", got, bound)
	}

	releaseAll()
	wg.Wait()
	if got := peak.Load(); got > bound {
		t.Errorf("peak upstream reads in flight = %d, want at most %d", got, bound)
	}
	if got := hits.Load(); got != reads {
		t.Errorf("upstream hits = %d, want %d", got, reads)
	}
	for i, res := range results {
		var ans rpcResponse
		if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &ans) != nil || ans.Error != nil || string(ans.Result) != `"0x1"` {
			t.Errorf("read %d: status %d body %s", i+1, res.Code, res.Body.String())
		}
	}
}

func TestRelayRetriesRateLimitedReads(t *testing.T) {
	saved := upstreamRetryDelays
	upstreamRetryDelays = []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 30 * time.Millisecond}
	t.Cleanup(func() { upstreamRetryDelays = saved })

	cases := []struct {
		name string
		// statuses[i] answers attempt i+1; the last one repeats.
		statuses   []int
		wantHits   int32
		wantCode   int // 0 means the read succeeds
		minElapsed time.Duration
	}{
		{name: "429 twice then 200", statuses: []int{429, 429, 200}, wantHits: 3, minElapsed: 30 * time.Millisecond},
		{name: "400 fails at once", statuses: []int{400}, wantHits: 1, wantCode: -32000},
		{name: "503 then 200", statuses: []int{503, 200}, wantHits: 2},
		{name: "429 on every attempt", statuses: []int{429}, wantHits: 4, wantCode: -32005},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := int(hits.Add(1))
				status := tc.statuses[min(n, len(tc.statuses))-1]
				var req struct {
					ID json.RawMessage `json:"id"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				w.Header().Set("Content-Type", "application/json")
				if status != http.StatusOK {
					w.WriteHeader(status)
					_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"refused"}}`, req.ID)
					return
				}
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":"0xde0b6b3a7640000"}`, req.ID)
			}))
			defer up.Close()

			s, sessPath := openSimSession(t, up.URL, "corr-retry-1")
			start := time.Now()
			res := doRelayReq(s, http.MethodPost, sessPath, ExpectedHost, "application/json",
				`{"jsonrpc":"2.0","id":7,"method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001","latest"]}`)
			elapsed := time.Since(start)

			var ans rpcResponse
			if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &ans) != nil {
				t.Fatalf("relay status %d body %s", res.Code, res.Body.String())
			}
			if got := hits.Load(); got != tc.wantHits {
				t.Errorf("upstream attempts = %d, want %d", got, tc.wantHits)
			}
			if tc.wantCode == 0 {
				if ans.Error != nil || string(ans.Result) != `"0xde0b6b3a7640000"` {
					t.Errorf("read failed: %s", res.Body.String())
				}
			} else if ans.Error == nil || ans.Error.Code != tc.wantCode {
				t.Errorf("answer = %s, want error code %d", res.Body.String(), tc.wantCode)
			}
			if elapsed < tc.minElapsed {
				t.Errorf("elapsed %v, want at least %v of retry waits", elapsed, tc.minElapsed)
			}
		})
	}
}

// chainNode is a fake upstream that answers eth_chainId with chainID and every other read
// with "0x0". It records each method it receives.
type chainNode struct {
	srv     *httptest.Server
	hits    atomic.Int32
	mu      sync.Mutex
	methods []string
}

func newChainNode(t *testing.T, chainID string) *chainNode {
	t.Helper()
	n := &chainNode{}
	n.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.hits.Add(1)
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		n.mu.Lock()
		n.methods = append(n.methods, req.Method)
		n.mu.Unlock()
		result := `"0x0"`
		if req.Method == "eth_chainId" {
			result = fmt.Sprintf("%q", chainID)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, result)
	}))
	t.Cleanup(n.srv.Close)
	return n
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func endpointFor(t *testing.T, st *store.Store, url string, purpose egress.Purpose) *egress.RPCEndpoint {
	t.Helper()
	ep, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: url, Journal: storeJournal{st: st}}, purpose)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ep.Close)
	return ep
}

func openFork(t *testing.T, s *Server, ep *egress.RPCEndpoint, corrID string) string {
	t.Helper()
	u, closeFn := s.OpenForkSession(ep, corrID, "")
	t.Cleanup(closeFn)
	return sessionPath(t, u, "f")
}

func TestForkSessionRefusesWrites(t *testing.T) {
	node := newChainNode(t, "0x1")
	s := newTestServer()
	t.Cleanup(func() { _ = s.Close() })
	path := openFork(t, s, endpointFor(t, openStore(t), node.srv.URL+"/archive-key", egress.PurposeSim), "fork-writes")
	for _, method := range []string{"eth_sendRawTransaction", "eth_sendTransaction", "anvil_setBalance", "anvil_reset", "eth_sign", "eth_signTypedData_v4", "personal_sign", "debug_traceCall", "eth_getProof"} {
		if got := rpcCall(t, s, path, method); got.Error == nil || got.Error.Code != -32601 {
			t.Errorf("%s: %+v, want -32601", method, got)
		}
	}
	if n := node.hits.Load(); n != 0 {
		t.Fatalf("refused methods reached the upstream %d times", n)
	}
	if got := rpcCall(t, s, path, "eth_getBalance"); got.Error != nil || string(got.Result) != `"0x0"` {
		t.Fatalf("a read on the fork session: %+v", got)
	}
}

func TestOnlyForkSessionAcceptsChainOne(t *testing.T) {
	node := newChainNode(t, "0x1")
	st := openStore(t)
	s := newTestServer()
	t.Cleanup(func() { _ = s.Close() })

	simURL, closeSim := s.OpenSession(endpointFor(t, st, node.srv.URL, egress.PurposeSim), "sim-chain-one", "")
	t.Cleanup(closeSim)
	sim := sessionPath(t, simURL, "s")
	execURL, _, closeHelios := s.openHeliosSessions(endpointFor(t, st, node.srv.URL, egress.PurposeRPC), &fakeBeacon{body: `{}`}, "helios-chain-one")
	t.Cleanup(closeHelios)
	exec := sessionPath(t, execURL, "h")
	fork := openFork(t, s, endpointFor(t, st, node.srv.URL, egress.PurposeSim), "fork-chain-one")

	for name, path := range map[string]string{"sim": sim, "helios": exec} {
		if got := rpcCall(t, s, path, "eth_chainId"); got.Error == nil || got.Error.Code != -32603 || got.Result != nil {
			t.Errorf("%s session forwarded chain 1: %+v", name, got)
		}
		w := doRelayReq(s, http.MethodPost, path, ExpectedHost, "application/json", `{"jsonrpc":"2.0","id":2,"method":"eth_blockNumber","params":[]}`)
		if w.Code != http.StatusNotFound {
			t.Errorf("%s session stayed open after chain 1: status %d", name, w.Code)
		}
	}
	for range 2 {
		if got := rpcCall(t, s, fork, "eth_chainId"); got.Error != nil || string(got.Result) != `"0x1"` {
			t.Fatalf("fork session: %+v", got)
		}
	}

	// A batch on a sim session stops at chain 1: the later item never leaves.
	other := newChainNode(t, "0x01")
	simURL, closeSim2 := s.OpenSession(endpointFor(t, st, other.srv.URL, egress.PurposeSim), "sim-batch", "")
	t.Cleanup(closeSim2)
	w := doRelayReq(s, http.MethodPost, sessionPath(t, simURL, "s"), ExpectedHost, "application/json",
		`[{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]},{"jsonrpc":"2.0","id":2,"method":"eth_getBalance","params":[]}]`)
	var answers []rpcResponse
	if err := json.Unmarshal(w.Body.Bytes(), &answers); err != nil || len(answers) != 2 ||
		answers[0].Error == nil || answers[0].Error.Code != -32603 || answers[1].Error == nil || answers[1].Result != nil {
		t.Fatalf("batch = %s, %v", w.Body.String(), err)
	}
	if n := other.hits.Load(); n != 1 {
		t.Fatalf("the upstream saw %d requests, want only eth_chainId", n)
	}

	// Another chain passes through a sim session.
	sepolia := newChainNode(t, "0xaa36a7")
	simURL, closeSim3 := s.OpenSession(endpointFor(t, st, sepolia.srv.URL, egress.PurposeSim), "sim-sepolia", "")
	t.Cleanup(closeSim3)
	if got := rpcCall(t, s, sessionPath(t, simURL, "s"), "eth_chainId"); got.Error != nil || string(got.Result) != `"0xaa36a7"` {
		t.Fatalf("Sepolia through a sim session: %+v", got)
	}
}

func TestForkSessionUsesEgress(t *testing.T) {
	node := newChainNode(t, "0x1")
	st := openStore(t)
	s := newTestServer()
	t.Cleanup(func() { _ = s.Close() })
	if u, closeFn := s.OpenForkSession(endpointFor(t, st, node.srv.URL, egress.PurposeRPC), "fork-rpc", ""); u != "" {
		closeFn()
		t.Fatalf("OpenForkSession accepted a PurposeRPC endpoint: %q", u)
	}
	if u, closeFn := s.OpenForkSession(nil, "fork-nil", ""); u != "" {
		closeFn()
		t.Fatalf("OpenForkSession accepted a nil endpoint: %q", u)
	}
	path := openFork(t, s, endpointFor(t, st, node.srv.URL+"/archive-key", egress.PurposeSim), "fork-egress")
	for _, method := range []string{"eth_chainId", "eth_getBalance", "eth_getStorageAt"} {
		if got := rpcCall(t, s, path, method); got.Error != nil {
			t.Fatalf("%s: %+v", method, got)
		}
	}
	attempts, err := st.ListEgressAttempts(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 3 || int(node.hits.Load()) != 3 {
		t.Fatalf("attempts = %+v, upstream hits = %d", attempts, node.hits.Load())
	}
	for _, a := range attempts {
		if a.Purpose != store.EgressPurpose(egress.PurposeSim) || a.CorrelationID != "fork-egress" {
			t.Errorf("attempt = %+v", a)
		}
	}
}
