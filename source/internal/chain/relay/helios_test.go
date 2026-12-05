package relay

import (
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

// fakeBeacon stands in for *egress.BeaconEndpoint and records each read.
type fakeBeacon struct {
	mu     sync.Mutex
	paths  []string
	corrs  []core.CorrelationID
	status int
	body   string
	err    error
}

func (f *fakeBeacon) Get(ctx context.Context, relPath string) (*egress.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paths = append(f.paths, relPath)
	f.corrs = append(f.corrs, core.RefOf(ctx))
	if f.err != nil {
		return nil, f.err
	}
	status := f.status
	if status == 0 {
		status = http.StatusOK
	}
	return &egress.Response{StatusCode: status, ContentType: "application/json", Body: []byte(f.body)}, nil
}

func (f *fakeBeacon) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.paths...)
}

// heliosFixture holds two open Helios sessions on a test relay.
type heliosFixture struct {
	s          *Server
	execPath   string
	beaconPath string
	closeFn    func()
	execHits   *atomic.Int32
	execSeen   *[]string
	beacon     *fakeBeacon
	st         *store.Store
}

func sessionPath(t *testing.T, sessionURL, kind string) string {
	t.Helper()
	prefix := "http://" + ListenAddr + "/" + kind + "/"
	tok, ok := strings.CutPrefix(sessionURL, prefix)
	if !ok || !isHexToken32(tok) {
		t.Fatalf("session URL %q does not match %s<32 hex>", sessionURL, prefix)
	}
	return "/" + kind + "/" + tok
}

func openHeliosFixture(t *testing.T, corrID string) *heliosFixture {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var hits atomic.Int32
	var mu sync.Mutex
	var seen []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		seen = append(seen, req.Method)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"method":%q}}`, req.ID, req.Method)
	}))
	t.Cleanup(up.Close)

	exec, err := egress.NewRPCEndpoint(egress.RPCEndpointConfig{
		RawURL:  up.URL + "/v2/exec-secret-key",
		Journal: storeJournal{st: st},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(exec.Close)

	beacon := &fakeBeacon{body: `{"data":{"ok":true}}`}
	s := newTestServer()
	t.Cleanup(func() { _ = s.Close() })
	execURL, beaconURL, closeFn := s.openHeliosSessions(exec, beacon, corrID)
	t.Cleanup(closeFn)
	return &heliosFixture{
		s:          s,
		execPath:   sessionPath(t, execURL, "h"),
		beaconPath: sessionPath(t, beaconURL, "b"),
		closeFn:    closeFn,
		execHits:   &hits,
		execSeen:   &seen,
		beacon:     beacon,
		st:         st,
	}
}

func rpcCall(t *testing.T, s *Server, path, method string) rpcResponse {
	t.Helper()
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":[]}`, method)
	res := doRelayReq(s, http.MethodPost, path, ExpectedHost, "application/json", body)
	if res.Code != http.StatusOK {
		t.Fatalf("%s on %s: status %d body %s", method, path, res.Code, res.Body.String())
	}
	var out rpcResponse
	if err := json.Unmarshal(res.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %s answer: %v", method, err)
	}
	return out
}

func TestOpenHeliosSessionsRefusesBadEndpoints(t *testing.T) {
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	journal := storeJournal{st: st}
	mk := func(p egress.Purpose) *egress.RPCEndpoint {
		ep, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: "http://127.0.0.1:1", Journal: journal}, p)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(ep.Close)
		return ep
	}
	beacon, err := egress.NewBeaconEndpoint(egress.BeaconEndpointConfig{BaseURL: "https://beacon.example", Journal: journal})
	if err != nil {
		t.Fatal(err)
	}
	defer beacon.Close()

	s := newTestServer()
	defer s.Close()
	for name, tc := range map[string]struct {
		exec   *egress.RPCEndpoint
		beacon *egress.BeaconEndpoint
	}{
		"nil exec":       {nil, beacon},
		"nil beacon":     {mk(egress.PurposeRPC), nil},
		"sim exec":       {mk(egress.PurposeSim), beacon},
		"broadcast exec": {mk(egress.PurposeBroadcast), beacon},
	} {
		execURL, beaconURL, closeFn := s.OpenHeliosSessions(tc.exec, tc.beacon, "corr-bad")
		closeFn()
		if execURL != "" || beaconURL != "" {
			t.Errorf("%s: got sessions %q %q, want none", name, execURL, beaconURL)
		}
	}

	execURL, beaconURL, closeFn := s.OpenHeliosSessions(mk(egress.PurposeRPC), beacon, "corr-good")
	defer closeFn()
	sessionPath(t, execURL, "h")
	sessionPath(t, beaconURL, "b")

	down := newServer()
	if e, b, c := down.OpenHeliosSessions(mk(egress.PurposeRPC), beacon, "corr-down"); e != "" || b != "" {
		c()
		t.Errorf("unavailable relay opened sessions %q %q", e, b)
	}
}

func TestHeliosExecSessionRefusesWriteMethods(t *testing.T) {
	f := openHeliosFixture(t, "corr-helios-writes")
	for _, m := range []string{
		"eth_sendRawTransaction",
		"eth_sendTransaction",
		"eth_sign",
		"eth_signTransaction",
		"eth_accounts",
		"personal_sign",
		"personal_unlockAccount",
		"anvil_setBalance",
		"evm_mine",
		"debug_traceTransaction",
		"admin_nodeInfo",
		"eth_newFilter",
	} {
		out := rpcCall(t, f.s, f.execPath, m)
		if out.Error == nil || out.Error.Code != -32601 || out.Result != nil {
			t.Errorf("%s answer = %+v, want -32601", m, out)
		}
	}
	if n := f.execHits.Load(); n != 0 {
		t.Fatalf("refused methods reached upstream %d times", n)
	}
}

func TestHeliosExecSessionAllowsGetProof(t *testing.T) {
	f := openHeliosFixture(t, "corr-helios-proof")
	for _, m := range []string{"eth_getProof", "eth_getBlockByNumber", "eth_getCode", "eth_createAccessList", "eth_chainId"} {
		out := rpcCall(t, f.s, f.execPath, m)
		if out.Error != nil || string(out.Result) != fmt.Sprintf(`{"method":%q}`, m) {
			t.Errorf("%s answer = %+v %s", m, out.Error, out.Result)
		}
	}
	rows, err := f.st.ListEgressAttempts(context.Background(), 10)
	if err != nil || len(rows) != 5 {
		t.Fatalf("journal rows = %d err=%v, want 5", len(rows), err)
	}
	for _, row := range rows {
		if row.Purpose != store.PurposeRPC || row.CorrelationID != "corr-helios-proof" || strings.Contains(row.DestinationLabel, "secret") {
			t.Fatalf("journal row = %+v", row)
		}
	}

	// The simulation session keeps its own list, which has no eth_getProof.
	simPath := func() string {
		simEP, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: "http://127.0.0.1:1", Journal: storeJournal{st: f.st}}, egress.PurposeSim)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(simEP.Close)
		u, c := f.s.OpenSession(simEP, "corr-sim", "")
		t.Cleanup(c)
		return extractSessionPath(t, u)
	}()
	if out := rpcCall(t, f.s, simPath, "eth_getProof"); out.Error == nil || out.Error.Code != -32601 {
		t.Fatalf("sim session eth_getProof answer = %+v, want -32601", out)
	}
}

// Helios 0.12.1 checks receipts and log queries with eth_getBlockReceipts, a
// read (design section 6.3). Only the Helios session forwards it.
func TestHeliosExecSessionAllowsBlockReceipts(t *testing.T) {
	f := openHeliosFixture(t, "corr-helios-receipts")
	out := rpcCall(t, f.s, f.execPath, "eth_getBlockReceipts")
	if out.Error != nil || string(out.Result) != `{"method":"eth_getBlockReceipts"}` {
		t.Fatalf("eth_getBlockReceipts answer = %+v %s", out.Error, out.Result)
	}
	if n := f.execHits.Load(); n != 1 {
		t.Fatalf("upstream reads = %d, want 1", n)
	}

	simEP, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: "http://127.0.0.1:1", Journal: storeJournal{st: f.st}}, egress.PurposeSim)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(simEP.Close)
	u, c := f.s.OpenSession(simEP, "corr-sim-receipts", "")
	t.Cleanup(c)
	if out := rpcCall(t, f.s, extractSessionPath(t, u), "eth_getBlockReceipts"); out.Error == nil || out.Error.Code != -32601 {
		t.Fatalf("sim session eth_getBlockReceipts answer = %+v, want -32601", out)
	}
}

func TestBeaconSessionRefusesPathsOutsideAllowList(t *testing.T) {
	f := openHeliosFixture(t, "corr-beacon-paths")
	root := "0x" + strings.Repeat("cd", 32)
	for _, p := range []string{
		"",
		"/",
		"/eth/v1/node/identity",
		"/eth/v2/beacon/blocks/1",
		"/eth/v1/config/spec",
		"/eth/v1/beacon/light_client/../../node/identity",
		"/eth/v1/beacon/light_client/%2e%2e/%2e%2e/node/identity",
		"/eth/v1/beacon/light_client/bootstrap/" + root + "?start_period=1&count=1",
		"/eth/v1/beacon/headers/finalized?x=1",
	} {
		res := doRelayReq(f.s, http.MethodGet, f.beaconPath+p, ExpectedHost, "", "")
		if res.Code != http.StatusNotFound {
			t.Errorf("GET %q status = %d, want 404", p, res.Code)
		}
	}
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodHead} {
		res := doRelayReq(f.s, m, f.beaconPath+"/eth/v1/beacon/headers/finalized", ExpectedHost, "application/json", "{}")
		if res.Code != http.StatusMethodNotAllowed || res.Header().Get("Allow") != http.MethodGet {
			t.Errorf("%s status = %d Allow %q, want 405 Allow GET", m, res.Code, res.Header().Get("Allow"))
		}
	}
	// The execution session takes no query and no extra path.
	for _, p := range []string{f.execPath + "?x=1", f.execPath + "/eth/v1/beacon/headers/finalized"} {
		res := doRelayReq(f.s, http.MethodPost, p, ExpectedHost, "application/json", `{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}`)
		if res.Code != http.StatusNotFound {
			t.Errorf("POST %q status = %d, want 404", p, res.Code)
		}
	}
	if got := f.beacon.calls(); len(got) != 0 {
		t.Fatalf("refused requests reached the consensus server: %v", got)
	}
	if n := f.execHits.Load(); n != 0 {
		t.Fatalf("refused requests reached the execution RPC %d times", n)
	}
}

func TestBeaconSessionForwardsGET(t *testing.T) {
	f := openHeliosFixture(t, "corr-beacon-get")
	root := "0x" + strings.Repeat("ef", 32)
	for _, p := range []string{
		"/eth/v1/beacon/light_client/bootstrap/" + root,
		"/eth/v1/beacon/light_client/updates?start_period=812&count=3",
		"/eth/v1/beacon/light_client/finality_update",
		"/eth/v1/beacon/light_client/optimistic_update",
		"/eth/v1/beacon/headers/finalized",
	} {
		res := doRelayReq(f.s, http.MethodGet, f.beaconPath+p, ExpectedHost, "", "")
		if res.Code != http.StatusOK || res.Body.String() != `{"data":{"ok":true}}` {
			t.Errorf("GET %q = %d %s", p, res.Code, res.Body.String())
		}
		if ct := res.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("GET %q Content-Type = %q", p, ct)
		}
		if got := f.beacon.calls(); got[len(got)-1] != p {
			t.Errorf("forwarded %q, want %q", got[len(got)-1], p)
		}
	}
	for _, c := range f.beacon.corrs {
		if c != "corr-beacon-get" {
			t.Fatalf("forwarded correlation ID %q, want corr-beacon-get", c)
		}
	}

	// Upstream failures give a fixed answer and never echo the upstream body.
	saved := upstreamRetryDelays
	upstreamRetryDelays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	t.Cleanup(func() { upstreamRetryDelays = saved })
	for _, tc := range []struct {
		status int
		err    error
		want   int
	}{
		{status: http.StatusTooManyRequests, want: http.StatusTooManyRequests},
		{status: http.StatusNotFound, want: http.StatusBadGateway},
		{status: http.StatusInternalServerError, want: http.StatusBadGateway},
		{err: egress.ErrTorDown, want: http.StatusBadGateway},
	} {
		f.beacon.mu.Lock()
		f.beacon.status, f.beacon.err, f.beacon.body = tc.status, tc.err, "upstream-detail-text"
		f.beacon.mu.Unlock()
		res := doRelayReq(f.s, http.MethodGet, f.beaconPath+"/eth/v1/beacon/light_client/finality_update", ExpectedHost, "", "")
		if res.Code != tc.want || strings.Contains(res.Body.String(), "upstream-detail-text") {
			t.Errorf("upstream %d/%v: relay answered %d %q, want %d", tc.status, tc.err, res.Code, res.Body.String(), tc.want)
		}
	}
}

func TestHeliosSessionsRevokedOnClose(t *testing.T) {
	f := openHeliosFixture(t, "corr-helios-close")
	finalized := "/eth/v1/beacon/headers/finalized"

	// A token answers only under its own prefix.
	execTok := strings.TrimPrefix(f.execPath, "/h/")
	beaconTok := strings.TrimPrefix(f.beaconPath, "/b/")
	for _, p := range []string{"/s/" + execTok, "/b/" + execTok + finalized, "/s/" + beaconTok, "/h/" + beaconTok} {
		method := http.MethodPost
		if strings.HasPrefix(p, "/b/") {
			method = http.MethodGet
		}
		res := doRelayReq(f.s, method, p, ExpectedHost, "application/json", `{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}`)
		if res.Code != http.StatusNotFound {
			t.Errorf("%s %s status = %d, want 404", method, p, res.Code)
		}
	}

	if out := rpcCall(t, f.s, f.execPath, "eth_chainId"); out.Error != nil {
		t.Fatalf("open exec session failed: %+v", out)
	}
	if res := doRelayReq(f.s, http.MethodGet, f.beaconPath+finalized, ExpectedHost, "", ""); res.Code != http.StatusOK {
		t.Fatalf("open beacon session status %d", res.Code)
	}
	execBefore, beaconBefore := f.execHits.Load(), len(f.beacon.calls())

	f.closeFn()
	f.closeFn()
	if res := doRelayReq(f.s, http.MethodPost, f.execPath, ExpectedHost, "application/json", `{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}`); res.Code != http.StatusNotFound {
		t.Errorf("exec after close status = %d, want 404", res.Code)
	}
	if res := doRelayReq(f.s, http.MethodGet, f.beaconPath+finalized, ExpectedHost, "", ""); res.Code != http.StatusNotFound {
		t.Errorf("beacon after close status = %d, want 404", res.Code)
	}
	if f.execHits.Load() != execBefore || len(f.beacon.calls()) != beaconBefore {
		t.Fatal("closed sessions reached upstream")
	}
}

// TestBeaconSessionGoesThroughEgress checks the real consensus handle: the relay's
// reads are journaled as purpose beacon and take Tor with beacon isolation.
func TestBeaconSessionGoesThroughEgress(t *testing.T) {
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	journal := storeJournal{st: st}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var mu sync.Mutex
	var users, hosts []string
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				user, host, ok := readSOCKS5Connect(conn)
				if !ok {
					return
				}
				mu.Lock()
				users, hosts = append(users, user), append(hosts, host)
				mu.Unlock()
				// Refuse the exit stream once the circuit and target are recorded.
				_, _ = conn.Write([]byte{0x05, 0x04, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
			}(c)
		}
	}()

	exec, err := egress.NewRPCEndpoint(egress.RPCEndpointConfig{RawURL: "http://127.0.0.1:1", Journal: journal})
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	beacon, err := egress.NewBeaconEndpoint(egress.BeaconEndpointConfig{
		BaseURL:  "https://beacon.relay-tor-test.example/beacon-secret-key",
		Journal:  journal,
		TorSOCKS: ln.Addr().String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer beacon.Close()

	s := newTestServer()
	defer s.Close()
	_, beaconURL, closeFn := s.OpenHeliosSessions(exec, beacon, "corr-beacon-tor")
	defer closeFn()
	res := doRelayReq(s, http.MethodGet, sessionPath(t, beaconURL, "b")+"/eth/v1/beacon/light_client/optimistic_update", ExpectedHost, "", "")
	if res.Code != http.StatusBadGateway || strings.Contains(res.Body.String(), "secret") {
		t.Fatalf("relay answer = %d %q, want 502 with no detail", res.Code, res.Body.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(users) != 1 || users[0] != "beacon-corr-beacon-tor" || hosts[0] != "beacon.relay-tor-test.example" {
		t.Fatalf("SOCKS5 users %v hosts %v, want one beacon-corr-beacon-tor to the consensus host", users, hosts)
	}
	rows, err := st.ListEgressAttempts(context.Background(), 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("journal rows = %+v err=%v, want 1", rows, err)
	}
	if r := rows[0]; r.Purpose != store.EgressPurpose(egress.PurposeBeacon) || r.CorrelationID != "corr-beacon-tor" || strings.Contains(r.DestinationLabel, "secret") {
		t.Fatalf("journal row = %+v", r)
	}
}

// readSOCKS5Connect answers a SOCKS5 greeting and RFC 1929 login and returns the
// login user and the CONNECT domain.
func readSOCKS5Connect(conn net.Conn) (user, host string, ok bool) {
	var hdr [2]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return "", "", false
	}
	if _, err := io.ReadFull(conn, make([]byte, hdr[1])); err != nil {
		return "", "", false
	}
	_, _ = conn.Write([]byte{0x05, 0x02})
	var authHdr [2]byte
	if _, err := io.ReadFull(conn, authHdr[:]); err != nil {
		return "", "", false
	}
	u := make([]byte, authHdr[1])
	if _, err := io.ReadFull(conn, u); err != nil {
		return "", "", false
	}
	var pLen [1]byte
	if _, err := io.ReadFull(conn, pLen[:]); err != nil {
		return "", "", false
	}
	if _, err := io.ReadFull(conn, make([]byte, pLen[0])); err != nil {
		return "", "", false
	}
	_, _ = conn.Write([]byte{0x01, 0x00})
	var reqHdr [4]byte
	if _, err := io.ReadFull(conn, reqHdr[:]); err != nil || reqHdr[3] != 0x03 {
		return "", "", false
	}
	var l [1]byte
	if _, err := io.ReadFull(conn, l[:]); err != nil {
		return "", "", false
	}
	hb := make([]byte, l[0])
	if _, err := io.ReadFull(conn, hb); err != nil {
		return "", "", false
	}
	_, _ = io.ReadFull(conn, make([]byte, 2))
	return string(u), string(hb), true
}

// TestRelayRequestDeadlineStopsRetries checks that a long batch under a lasting
// 429 stops calling upstream once the request deadline passes, which comes
// before the server's write timeout would drop the answer.
func TestRelayRequestDeadlineStopsRetries(t *testing.T) {
	if requestDeadline >= writeTimeout {
		t.Fatalf("requestDeadline %v must stay under the write timeout %v", requestDeadline, writeTimeout)
	}
	savedDeadline, savedDelays := requestDeadline, upstreamRetryDelays
	requestDeadline = 150 * time.Millisecond
	upstreamRetryDelays = []time.Duration{100 * time.Millisecond, 100 * time.Millisecond, 100 * time.Millisecond}
	t.Cleanup(func() { requestDeadline, upstreamRetryDelays = savedDeadline, savedDelays })

	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer up.Close()
	s, sessPath := openSimSession(t, up.URL, "corr-deadline-1")

	const items = 10
	parts := make([]string, items)
	for i := range parts {
		parts[i] = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001","latest"]}`, i+1)
	}
	start := time.Now()
	res := doRelayReq(s, http.MethodPost, sessPath, ExpectedHost, "application/json", "["+strings.Join(parts, ",")+"]")
	elapsed := time.Since(start)

	var answers []rpcResponse
	if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &answers) != nil || len(answers) != items {
		t.Fatalf("relay answer %d %s", res.Code, res.Body.String())
	}
	for i, a := range answers {
		if a.Error == nil {
			t.Errorf("item %d succeeded under a lasting 429", i+1)
		}
	}
	if answers[0].Error == nil || answers[0].Error.Code != -32005 {
		t.Errorf("first item answer = %+v, want -32005", answers[0].Error)
	}
	// Without the deadline: 10 items x 4 attempts = 40 requests over about 3 s.
	if n := hits.Load(); n > 3 {
		t.Errorf("upstream requests = %d, want at most 3 before the deadline", n)
	}
	if elapsed > time.Second {
		t.Errorf("batch took %v, want it to stop near the 150 ms deadline", elapsed)
	}
	after := hits.Load()
	time.Sleep(300 * time.Millisecond)
	if hits.Load() != after {
		t.Errorf("upstream requests continued after the answer")
	}
}
