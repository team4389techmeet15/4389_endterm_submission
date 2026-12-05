package egress

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/store"
)

func TestBeaconPathAllowed(t *testing.T) {
	root := "0x" + strings.Repeat("ab", 32)
	cases := []struct {
		path string
		want bool
	}{
		{"/eth/v1/beacon/headers/finalized", true},
		{"/eth/v1/beacon/light_client/bootstrap/" + root, true},
		{"/eth/v1/beacon/light_client/updates", true},
		{"/eth/v1/beacon/light_client/updates?start_period=1&count=1", true},
		{"/eth/v1/beacon/light_client/updates?start_period=1234&count=128", true},
		{"/eth/v1/beacon/light_client/finality_update", true},
		{"/eth/v1/beacon/light_client/optimistic_update", true},

		{"", false},
		{"/", false},
		{"/eth/v1/node/identity", false},
		{"/eth/v1/node/peers", false},
		{"/eth/v2/beacon/blocks/1", false},
		{"/eth/v1/config/spec", false},
		{"/eth/v1/beacon/headers/head", false},
		{"/eth/v1/beacon/headers/finalized/", false},
		{"/eth/v1/beacon/headers/finalized?x=1", false},
		{"/eth/v1/beacon/light_client/", false},
		{"/eth/v1/beacon/light_client", false},
		{"/eth/v1/beacon/light_client/../../node/identity", false},
		{"/eth/v1/beacon/light_client/..", false},
		{"/eth/v1/beacon/light_client/%2e%2e/node", false},
		{"/eth/v1/beacon/light_client//updates", false},
		{"/eth/v1/beacon/light_client/updates/", false},
		{"/eth/v1/beacon/light_client/bootstrap/" + root + "?start_period=1&count=1", false},
		{"/eth/v1/beacon/light_client/finality_update?start_period=1&count=1", false},
		{"/eth/v1/beacon/light_client/updates?", false},
		{"/eth/v1/beacon/light_client/updates?count=1&start_period=1", false},
		{"/eth/v1/beacon/light_client/updates?start_period=1", false},
		{"/eth/v1/beacon/light_client/updates?start_period=&count=1", false},
		{"/eth/v1/beacon/light_client/updates?start_period=1&count=-1", false},
		{"/eth/v1/beacon/light_client/updates?start_period=1&count=1&x=2", false},
		{"/eth/v1/beacon/light_client/updates?start_period=1&count=1#f", false},
		{"/eth/v1/beacon/light_client/updates?start_period=123456789012345678901&count=1", false},
		{"/eth/v1/beacon/light_client/updates#f", false},
		{"/eth/v1/beacon/light_client/boot strap", false},
		{"/eth/v1/beacon/light_client/bootstrap\\x", false},
		{"eth/v1/beacon/headers/finalized", false},
		{"https://evil.example/eth/v1/beacon/headers/finalized", false},
	}
	for _, tc := range cases {
		if got := BeaconPathAllowed(tc.path); got != tc.want {
			t.Errorf("BeaconPathAllowed(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestNewBeaconEndpointRefusesBadConfig(t *testing.T) {
	_, journal := openTestStore(t)
	for _, raw := range []string{
		"http://127.0.0.1:5052",
		"http://beacon.example",
		"https://127.0.0.1:5052",
		"https://10.0.0.1",
		"https://localhost",
		"https://beacon.local",
		"https://beacon",
		"https://beacon.onion",
		"https://user:pass@beacon.example",
		"https://beacon.example/?key=1",
		"https://beacon.example/#frag",
		"",
	} {
		if ep, err := NewBeaconEndpoint(BeaconEndpointConfig{BaseURL: raw, Journal: journal}); err == nil {
			ep.Close()
			t.Errorf("NewBeaconEndpoint(%q) accepted a base that is not public HTTPS", raw)
		}
	}
	if _, err := NewBeaconEndpoint(BeaconEndpointConfig{BaseURL: "https://beacon.example"}); !errors.Is(err, ErrJournalFailed) {
		t.Errorf("nil journal err = %v, want ErrJournalFailed", err)
	}
	if _, err := NewBeaconEndpoint(BeaconEndpointConfig{BaseURL: "https://beacon.example", Journal: journal, TorSOCKS: "10.0.0.1:9050"}); !errors.Is(err, ErrInvalidTorSOCKS) {
		t.Errorf("bad Tor address err = %v, want ErrInvalidTorSOCKS", err)
	}
	ep, err := NewBeaconEndpoint(BeaconEndpointConfig{BaseURL: "https://beacon.example/v1-key", Journal: journal})
	if err != nil {
		t.Fatalf("public HTTPS base refused: %v", err)
	}
	ep.Close()
}

// newLoopbackBeacon returns a beacon endpoint for a loopback TLS test server.
func newLoopbackBeacon(t *testing.T, srv *httptest.Server, basePath string, journal Journal) *BeaconEndpoint {
	t.Helper()
	opts := defaultTransportOptions()
	opts.allowLoopbackForTLSTests = true
	opts.tlsConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	ep, err := newBeaconEndpointWithOpts(BeaconEndpointConfig{
		BaseURL: srv.URL + basePath,
		Journal: journal,
	}, opts)
	if err != nil {
		t.Fatalf("newBeaconEndpointWithOpts: %v", err)
	}
	t.Cleanup(ep.Close)
	return ep
}

func TestBeaconEndpointRefusesPost(t *testing.T) {
	// The handle can only send GET: its exported methods are Get and Close.
	typ := reflect.TypeOf(&BeaconEndpoint{})
	var methods []string
	for i := range typ.NumMethod() {
		methods = append(methods, typ.Method(i).Name)
	}
	sort.Strings(methods)
	if strings.Join(methods, ",") != "Close,Get" {
		t.Fatalf("BeaconEndpoint methods = %v, want only Close and Get", methods)
	}

	var mu sync.Mutex
	var seen []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.RequestURI()+" body="+string(body)+" ct="+r.Header.Get("Content-Type"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":{}}`)
	}))
	defer srv.Close()
	_, journal := openTestStore(t)
	ep := newLoopbackBeacon(t, srv, "", journal)

	if _, err := ep.Get(context.Background(), "/eth/v1/beacon/light_client/updates?start_period=7&count=2"); err != nil {
		t.Fatalf("Get: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := "GET /eth/v1/beacon/light_client/updates?start_period=7&count=2 body= ct="
	if len(seen) != 1 || seen[0] != want {
		t.Fatalf("upstream saw %q, want [%q]", seen, want)
	}
}

func TestBeaconEndpointRefusesRedirect(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Location", "https://beacon.example/eth/v1/beacon/headers/finalized")
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()
	st, journal := openTestStore(t)
	ep := newLoopbackBeacon(t, srv, "", journal)

	if _, err := ep.Get(context.Background(), "/eth/v1/beacon/headers/finalized"); !errors.Is(err, ErrRedirectRefused) {
		t.Fatalf("redirect err = %v, want ErrRedirectRefused", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("upstream hits = %d, want 1 (no follow)", hits.Load())
	}
	rows, err := st.ListEgressAttempts(context.Background(), 10)
	if err != nil || len(rows) != 1 || rows[0].Outcome != store.EgressOutcomeFailed {
		t.Fatalf("journal rows = %+v err=%v, want one failed row", rows, err)
	}
}

func TestBeaconEndpointJournalsPurposeBeacon(t *testing.T) {
	var hits atomic.Int32
	var gotPath, gotAccept string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		gotPath = r.URL.RequestURI()
		gotAccept = r.Header.Get("Accept")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":{"root":"0x01"}}`)
	}))
	defer srv.Close()
	st, journal := openTestStore(t)
	ep := newLoopbackBeacon(t, srv, "/beacon-secret-key/", journal)

	corrID, err := core.NewCorrelationID()
	if err != nil {
		t.Fatal(err)
	}
	ctx := core.WithRef(context.Background(), corrID)

	// A path outside the allow-list is refused before the journal and the network.
	for _, bad := range []string{"/eth/v1/node/identity", "/eth/v1/beacon/light_client/../../node/identity", "relative"} {
		if _, err := ep.Get(ctx, bad); !errors.Is(err, ErrUndeclaredRoute) {
			t.Errorf("Get(%q) err = %v, want ErrUndeclaredRoute", bad, err)
		}
	}
	if rows, _ := st.ListEgressAttempts(context.Background(), 10); len(rows) != 0 || hits.Load() != 0 {
		t.Fatalf("refused paths wrote %d journal rows and made %d requests", len(rows), hits.Load())
	}

	resp, err := ep.Get(ctx, "/eth/v1/beacon/headers/finalized")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if resp.StatusCode != http.StatusOK || string(resp.Body) != `{"data":{"root":"0x01"}}` {
		t.Fatalf("response = %d %s", resp.StatusCode, resp.Body)
	}
	if gotPath != "/beacon-secret-key/eth/v1/beacon/headers/finalized" || gotAccept != "application/json" {
		t.Fatalf("upstream got path %q accept %q", gotPath, gotAccept)
	}

	rows, err := st.ListEgressAttempts(context.Background(), 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("journal rows = %+v err=%v, want 1", rows, err)
	}
	row := rows[0]
	if row.Purpose != store.EgressPurpose(PurposeBeacon) || row.CorrelationID != corrID || row.Outcome != store.EgressOutcomeOK {
		t.Fatalf("journal row = %+v, want purpose beacon, corr %s, ok", row, corrID)
	}
	if row.DestinationLabel != srv.URL || strings.Contains(row.DestinationLabel, "secret") {
		t.Fatalf("destination label = %q, want %q", row.DestinationLabel, srv.URL)
	}
}

func TestBeaconEndpointUsesTor(t *testing.T) {
	st, journal := openTestStore(t)
	const beaconHost = "beacon.tor-test.example"
	tlsAddr, clientTLS := startTLSServerForHost(t, beaconHost, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":"via tor"}`)
	}))
	tor := startFakeSOCKS5(t, modeTunnel, tlsAddr, 0)

	opts := defaultTransportOptions()
	opts.resolver = panickingResolver{t: t}
	opts.tlsConfig = clientTLS
	ep, err := newBeaconEndpointWithOpts(BeaconEndpointConfig{
		BaseURL:  "https://" + beaconHost,
		Journal:  journal,
		TorSOCKS: tor.addr(),
	}, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()

	corrID, err := core.NewCorrelationID()
	if err != nil {
		t.Fatal(err)
	}
	resp, err := ep.Get(core.WithRef(context.Background(), corrID), "/eth/v1/beacon/light_client/finality_update")
	if err != nil {
		t.Fatalf("Get over Tor: %v", err)
	}
	if string(resp.Body) != `{"data":"via tor"}` {
		t.Fatalf("body = %s", resp.Body)
	}
	calls := tor.snapshot()
	if len(calls) != 1 {
		t.Fatalf("SOCKS5 calls = %d, want 1", len(calls))
	}
	if c := calls[0]; c.atyp != socks5AtypDomain || c.host != beaconHost || c.port != 443 || c.user != "beacon-"+string(corrID) {
		t.Fatalf("SOCKS5 call = %+v, want domain %s:443 user beacon-%s", c, beaconHost, corrID)
	}
	rows, err := st.ListEgressAttempts(context.Background(), 10)
	if err != nil || len(rows) != 1 || rows[0].Purpose != store.EgressPurpose(PurposeBeacon) {
		t.Fatalf("journal rows = %+v err=%v, want one beacon row", rows, err)
	}

	// A Tor port that is down fails closed with no direct fallback.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := ln.Addr().String()
	_ = ln.Close()
	downOpts := defaultTransportOptions()
	downOpts.resolver = panickingResolver{t: t}
	downOpts.tlsConfig = clientTLS
	down, err := newBeaconEndpointWithOpts(BeaconEndpointConfig{
		BaseURL:  "https://" + beaconHost,
		Journal:  journal,
		TorSOCKS: dead,
	}, downOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer down.Close()
	if _, err := down.Get(context.Background(), "/eth/v1/beacon/headers/finalized"); !errors.Is(err, ErrTorDown) {
		t.Fatalf("dead Tor err = %v, want ErrTorDown", err)
	}
}
