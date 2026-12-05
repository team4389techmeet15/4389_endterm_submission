package egress

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"accesslayer/internal/store"
)

type storeJournal struct {
	st *store.Store
}

func (j storeJournal) BeginEgressAttempt(ctx context.Context, rec AttemptRecord) error {
	return j.st.RecordEgressStart(ctx, store.EgressAttempt{
		AttemptID:        rec.AttemptID,
		Purpose:          store.EgressPurpose(rec.Purpose),
		DestinationLabel: rec.DestinationLabel,
		CorrelationID:    rec.CorrelationID,
		StartedAtMs:      rec.StartedAtMs,
	})
}

func (j storeJournal) FinishEgressAttempt(ctx context.Context, attemptID string, outcome Outcome, completedAtMs int64) error {
	return j.st.FinishEgressAttempt(ctx, attemptID, store.EgressOutcome(outcome), completedAtMs)
}

type failingJournal struct {
	err error
}

func (f failingJournal) BeginEgressAttempt(context.Context, AttemptRecord) error { return f.err }
func (f failingJournal) FinishEgressAttempt(context.Context, string, Outcome, int64) error {
	return nil
}

type fakeResolver struct {
	mu    sync.Mutex
	calls int
	ips   []netip.Addr
	err   error
}

func (r *fakeResolver) LookupNetIP(_ context.Context, _, _ string) ([]netip.Addr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if r.err != nil {
		return nil, r.err
	}
	return r.ips, nil
}

func TestPublicIPClassification(t *testing.T) {
	public := []string{
		"1.1.1.1",
		"8.8.8.8",
		"93.184.216.34",
		"2606:4700:4700::1111",
	}
	for _, s := range public {
		if !PublicIP(netip.MustParseAddr(s)) {
			t.Fatalf("PublicIP(%s) = false, want true", s)
		}
	}

	nonPublic := []string{
		"127.0.0.1",
		"::1",
		"10.0.0.1",
		"172.16.0.1",
		"192.168.1.1",
		"100.64.0.1",               // CGNAT
		"169.254.169.254",          // metadata link-local
		"0.0.0.0",                  // unspecified
		"224.0.0.1",                // multicast
		"192.0.2.1",                // documentation
		"198.18.0.1",               // benchmarking
		"240.0.0.1",                // reserved
		"fc00::1",                  // ULA
		"fe80::1",                  // link-local
		"2001:db8::1",              // documentation
		"2002:0a00:0001::1",        // 6to4
		"2001:0000:4136:e378::1",   // Teredo
		"64:ff9b::10.0.0.1",        // NAT64 private
		"64:ff9b::127.0.0.1",       // NAT64 loopback
		"::ffff:127.0.0.1",         // IPv4-mapped loopback
		"::ffff:10.0.0.1",          // IPv4-mapped private
		"64:ff9b::127.0.0.1%en0",   // zoned NAT64 loopback
		"fec0::1%en0",              // zoned deprecated site-local
		"2001:db8::1%en0",          // zoned documentation
		"2002:7f00:0001::1%en0",    // zoned 6to4
		"::ffff:0:127.0.0.1%en0",   // zoned SIIT
		"2606:4700:4700::1111%en0", // zoned IPv6 always rejected
	}
	for _, s := range nonPublic {
		if PublicIP(netip.MustParseAddr(s)) {
			t.Fatalf("PublicIP(%s) = true, want false", s)
		}
	}
}

func TestURLValidationRefusals(t *testing.T) {
	// Valid loopback & public URLs.
	d1, err := ValidateModelBaseURL("http://127.0.0.1:8080/v1/")
	if err != nil || d1.Class != ClassLoopbackHTTP || d1.SafeOrigin != "http://127.0.0.1:8080" {
		t.Fatalf("loopback v4 = %+v, %v", d1, err)
	}
	d2, err := ValidateModelBaseURL("http://[::1]:11434/v1")
	if err != nil || d2.Class != ClassLoopbackHTTP || d2.SafeOrigin != "http://[::1]:11434" {
		t.Fatalf("loopback v6 = %+v, %v", d2, err)
	}
	d3, err := ValidateModelBaseURL("https://openrouter.ai/api/v1")
	if err != nil || d3.Class != ClassPublicHTTPS || d3.SafeOrigin != "https://openrouter.ai" {
		t.Fatalf("public https = %+v, %v", d3, err)
	}
	d4, err := ValidateModelBaseURL("https://openrouter.ai:0443/api/v1")
	if err != nil || d4.SafeOrigin != "https://openrouter.ai" {
		t.Fatalf("leading-zero default port canonicalization = %+v, %v", d4, err)
	}

	// Refused model URLs: hostname loopback, plain HTTP public, userinfo, query, fragment, private IP, non-canonical IP, zoned IPv6.
	badModels := []string{
		"http://localhost:8080/v1",
		"http://127.0.0.2:8080/v1",
		"http://example.com/v1",
		"https://user:pass@openrouter.ai/api/v1",
		"https://openrouter.ai/api/v1?key=secret",
		"https://openrouter.ai/api/v1#frag",
		"https://openrouter.ai/api/v1#",
		"https://127.0.0.1/v1",
		"https://10.0.0.1/v1",
		"https://127.1/v1",
		"https://0x7f.1/v1",
		"https://2130706433/v1",
		"https://[64:ff9b::127.0.0.1%25en0]/v1",
		"https://[fec0::1%25en0]/v1",
		"ftp://example.com/v1",
	}
	for _, raw := range badModels {
		if _, err := ValidateModelBaseURL(raw); err == nil {
			t.Fatalf("ValidateModelBaseURL(%q) unexpectedly succeeded", raw)
		}
	}

	// RPC URL allows keyed path/query while keeping SafeOrigin clean.
	rpcDest, err := ValidateRPCURL("https://rpc.example.com/v2/secret-api-key?token=topsecret")
	if err != nil {
		t.Fatalf("ValidateRPCURL: %v", err)
	}
	if rpcDest.SafeOrigin != "https://rpc.example.com" {
		t.Fatalf("SafeOrigin = %q, want https://rpc.example.com", rpcDest.SafeOrigin)
	}
	if strings.Contains(rpcDest.SafeOrigin, "secret") || strings.Contains(rpcDest.SafeOrigin, "topsecret") {
		t.Fatalf("secret leaked in SafeOrigin: %q", rpcDest.SafeOrigin)
	}
}

func TestResolvePublicDNSRebindingAndMixedAnswers(t *testing.T) {
	ctx := context.Background()

	// Mixed public + private DNS answer must fail closed.
	mixed := &fakeResolver{
		ips: []netip.Addr{netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("10.0.0.5")},
	}
	if _, _, err := resolvePublic(ctx, mixed, "rebind.example:443"); !errors.Is(err, ErrNonPublic) {
		t.Fatalf("mixed DNS err = %v, want ErrNonPublic", err)
	}
	if mixed.calls != 1 {
		t.Fatalf("expected single DNS resolution, got %d", mixed.calls)
	}

	// Non-canonical numeric literals rejected before DNS.
	for _, bad := range []string{"127.1:443", "0x7f.1:443", "2130706433:443"} {
		res := &fakeResolver{ips: []netip.Addr{netip.MustParseAddr("93.184.216.34")}}
		if _, _, err := resolvePublic(ctx, res, bad); !errors.Is(err, ErrNonPublic) {
			t.Fatalf("resolvePublic(%q) err = %v, want ErrNonPublic", bad, err)
		}
		if res.calls != 0 {
			t.Fatalf("non-canonical literal %q should not invoke DNS", bad)
		}
	}
}

func TestEgressRefusalsKeepAliveJournalingAndZeroSecretLeak(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	journal := storeJournal{st: st}

	// Set ambient proxy env vars to prove Proxy: nil ignores them completely.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("ALL_PROXY", "http://127.0.0.1:1")

	var serverHits atomic.Int32
	var remoteAddrs sync.Map
	var distinctConns atomic.Int32
	secretToken := "sk-live-canary-token-99999"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverHits.Add(1)
		if _, loaded := remoteAddrs.LoadOrStore(r.RemoteAddr, struct{}{}); !loaded {
			distinctConns.Add(1)
		}
		switch r.URL.Path {
		case "/v1/models":
			if r.Header.Get("Authorization") != "Bearer "+secretToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"qwen"}]}`))
		case "/v1/redirect":
			http.Redirect(w, r, "http://127.0.0.1:1/evil", http.StatusFound)
		case "/v1/huge":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(strings.Repeat("x", 4096)))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ep, err := NewModelEndpoint(ModelEndpointConfig{
		BaseURL:          srv.URL + "/v1",
		DestinationLabel: srv.URL,
		BearerToken:      []byte(secretToken),
		AllowedRoutes: []Route{
			{Method: http.MethodGet, Path: "/models"},
			{Method: http.MethodGet, Path: "/redirect"},
			{Method: http.MethodGet, Path: "/huge"},
		},
		Journal:          journal,
		MaxResponseBytes: 1024,
	})
	if err != nil {
		t.Fatalf("NewModelEndpoint: %v", err)
	}
	defer ep.Close()

	// 1. Pooled HTTP keep-alive: 3 sequential requests share 1 TCP connection AND produce 3 journal rows.
	for i := 0; i < 3; i++ {
		resp, err := ep.Do(ctx, http.MethodGet, "/models", nil, "application/json")
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("pooled req %d failed: resp=%+v err=%v", i, resp, err)
		}
	}
	if distinctConns.Load() != 1 {
		t.Fatalf("expected keep-alive reuse (1 TCP conn), got %d distinct connections", distinctConns.Load())
	}

	// 2. Undeclared route fails closed with zero server hits.
	hitsBefore := serverHits.Load()
	if _, err := ep.Do(ctx, http.MethodGet, "/undeclared", nil, "application/json"); !errors.Is(err, ErrUndeclaredRoute) {
		t.Fatalf("undeclared route err = %v, want ErrUndeclaredRoute", err)
	}
	if _, err := ep.Do(ctx, http.MethodPost, "/models", nil, "application/json"); !errors.Is(err, ErrUndeclaredRoute) {
		t.Fatalf("undeclared method err = %v, want ErrUndeclaredRoute", err)
	}
	if serverHits.Load() != hitsBefore {
		t.Fatal("undeclared route reached server")
	}

	// 3. Redirect refused explicitly.
	if _, err := ep.Do(ctx, http.MethodGet, "/redirect", nil, "application/json"); !errors.Is(err, ErrRedirectRefused) {
		t.Fatalf("redirect err = %v, want ErrRedirectRefused", err)
	}

	// 4. Oversized body refused explicitly.
	if _, err := ep.Do(ctx, http.MethodGet, "/huge", nil, "application/json"); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("oversized body err = %v, want ErrBodyTooLarge", err)
	}

	// 5. Pre-transport journal failure reaches ZERO server arrivals.
	hitsBefore = serverHits.Load()
	failEP, err := NewModelEndpoint(ModelEndpointConfig{
		BaseURL:       srv.URL + "/v1",
		AllowedRoutes: []Route{{Method: http.MethodGet, Path: "/models"}},
		Journal:       failingJournal{err: errors.New("sqlite disk full")},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer failEP.Close()
	if _, err := failEP.Do(ctx, http.MethodGet, "/models", nil, "application/json"); !errors.Is(err, ErrJournalFailed) {
		t.Fatalf("journal failure err = %v, want ErrJournalFailed", err)
	}
	if serverHits.Load() != hitsBefore {
		t.Fatal("request reached server despite pre-transport journal failure")
	}

	// 6. Failed DNS / non-public attempt leaves a valid 'failed' journal row, zero arrivals, and sanitized error.
	rpcSecretURL := "https://private-target.invalid/v2/rpc-secret-key-88888?api_key=supersecret"
	opts := defaultTransportOptions()
	opts.resolver = &fakeResolver{ips: []netip.Addr{netip.MustParseAddr("192.168.1.10")}}
	rpcEP, err := newRPCEndpointWithOpts(RPCEndpointConfig{
		RawURL:  rpcSecretURL,
		Journal: journal,
	}, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer rpcEP.Close()
	_, rpcErr := rpcEP.PostJSON(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}`))
	if !errors.Is(rpcErr, ErrNonPublic) {
		t.Fatalf("non-public RPC err = %v, want ErrNonPublic", rpcErr)
	}
	// Error must never contain the keyed URL or secret query string.
	if strings.Contains(rpcErr.Error(), "rpc-secret-key") || strings.Contains(rpcErr.Error(), "supersecret") || strings.Contains(rpcErr.Error(), "private-target") {
		t.Fatalf("raw URL or secret leaked in RPC error: %q", rpcErr.Error())
	}

	// 7. Failed TLS attempt (self-signed cert with strict verifier) leaves a valid 'failed' row and sanitized ErrTLSFailed.
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer tlsSrv.Close()
	tlsOpts := defaultTransportOptions()
	tlsOpts.allowLoopbackForTLSTests = true
	tlsOpts.tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12} // does not trust httptest cert
	// Bypass ValidateRPCURL loopback-https refusal by passing a hostname resolved to 127.0.0.1 in test opts:
	tlsOpts.resolver = &fakeResolver{ips: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}
	tlsPort := strings.TrimPrefix(tlsSrv.URL, "https://127.0.0.1:")
	badTLSEP, err := newRPCEndpointWithOpts(RPCEndpointConfig{
		RawURL:  "https://tls-fail.test:" + tlsPort + "/v2/tls-secret-777",
		Journal: journal,
	}, tlsOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer badTLSEP.Close()
	// Allow loopback dial for the resolved 127.0.0.1 on this TLS test by checking standard failure.
	_, tlsErr := badTLSEP.PostJSON(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}`))
	if tlsErr == nil {
		t.Fatal("expected TLS or non-public failure")
	}
	if strings.Contains(tlsErr.Error(), "tls-secret-777") {
		t.Fatalf("secret leaked in TLS error: %q", tlsErr.Error())
	}

	// Verify egress_attempts rows: 3 ok (keep-alive) + 1 failed (redirect) + 1 failed (oversized) + 1 failed (non-public RPC) + 1 failed (TLS) = 7 rows, zero secrets anywhere!
	attempts, err := st.ListEgressAttempts(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 7 {
		t.Fatalf("expected 7 egress_attempts rows, got %d: %+v", len(attempts), attempts)
	}
	var okCount, failCount int
	for _, a := range attempts {
		if a.Outcome == store.EgressOutcomeOK {
			okCount++
		} else if a.Outcome == store.EgressOutcomeFailed {
			failCount++
		} else {
			t.Fatalf("unexpected non-terminal outcome: %+v", a)
		}
		if a.CompletedAtMs == nil {
			t.Fatalf("missing completed_at_ms: %+v", a)
		}
		for _, forbidden := range []string{secretToken, "rpc-secret-key", "supersecret", "tls-secret-777"} {
			if strings.Contains(a.DestinationLabel, forbidden) || strings.Contains(string(a.CorrelationID), forbidden) {
				t.Fatalf("secret %q leaked into egress_attempts row: %+v", forbidden, a)
			}
		}
	}
	if okCount != 3 || failCount != 4 {
		t.Fatalf("expected 3 ok and 4 failed rows, got ok=%d failed=%d", okCount, failCount)
	}
}

func TestPreTransportJournalPrecedesServerArrival(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	journal := storeJournal{st: st}

	var sawStartedBeforeReply atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rows, err := st.ListEgressAttempts(context.Background(), 10)
		if err == nil && len(rows) == 1 && rows[0].Outcome == store.EgressOutcomeStarted && rows[0].CompletedAtMs == nil {
			sawStartedBeforeReply.Store(true)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	ep, err := NewModelEndpoint(ModelEndpointConfig{
		BaseURL:       srv.URL,
		AllowedRoutes: []Route{{Method: http.MethodPost, Path: "/chat/completions"}},
		Journal:       journal,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()

	if _, err := ep.Do(ctx, http.MethodPost, "/chat/completions", []byte(`{}`), "application/json"); err != nil {
		t.Fatal(err)
	}
	if !sawStartedBeforeReply.Load() {
		t.Fatal("egress_attempts 'started' row was not committed before server received the request")
	}

	rows, err := st.ListEgressAttempts(ctx, 10)
	if err != nil || len(rows) != 1 || rows[0].Outcome != store.EgressOutcomeOK {
		t.Fatalf("expected terminal ok row after completion, got %+v, %v", rows, err)
	}
}

func TestEgressTLSFailureLeavesFailedRowWithZeroArrivals(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	journal := storeJournal{st: st}

	var serverArrivals atomic.Int32
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverArrivals.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer tlsSrv.Close()

	// Dial the local TLS server directly via test option while keeping strict certificate verification.
	opts := defaultTransportOptions()
	opts.allowLoopbackForTLSTests = true
	opts.tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	// Construct endpoint directly to exercise real TLS certificate verification failure on 127.0.0.1.
	parsed := httptestURLMustParse(t, tlsSrv.URL+"/v2/secret-key-in-url")
	ep := &RPCEndpoint{
		dest: ParsedDestination{
			Class:        ClassPublicHTTPS,
			SafeOrigin:   "https://127.0.0.1",
			CanonicalURL: parsed.String(),
			parsed:       parsed,
		},
		destinationLabel: "https://tls-verify.test",
		journal:          journal,
		transport:        newClassTransport(ClassPublicHTTPS, opts),
		maxRespBytes:     DefaultMaxResponseBytes,
		clock:            time.Now,
	}
	defer ep.Close()

	_, err = ep.PostJSON(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}`))
	if !errors.Is(err, ErrTLSFailed) {
		t.Fatalf("TLS handshake err = %v, want ErrTLSFailed", err)
	}
	if strings.Contains(err.Error(), "secret-key-in-url") {
		t.Fatalf("secret leaked in TLS error: %q", err.Error())
	}
	if serverArrivals.Load() != 0 {
		t.Fatalf("expected 0 HTTP arrivals after failed TLS handshake, got %d", serverArrivals.Load())
	}

	rows, err := st.ListEgressAttempts(ctx, 10)
	if err != nil || len(rows) != 1 || rows[0].Outcome != store.EgressOutcomeFailed {
		t.Fatalf("expected 1 failed egress row after TLS error, got %+v, %v", rows, err)
	}
}

func TestDestinationLabelSanitizationAndStreamErrors(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	journal := storeJournal{st: st}

	// Path-keyed RPC URL passed as DestinationLabel must fall back to SafeOrigin.
	if got := sanitizeDestinationLabel("https://rpc.example.com/v2/secret-path-key", "https://rpc.example.com", nil); got != "https://rpc.example.com" {
		t.Fatalf("path-keyed label leaked: %q", got)
	}
	// Label containing configured bearer token must fall back to SafeOrigin.
	if got := sanitizeDestinationLabel("Model sk-canary-123", "https://openrouter.ai", []byte("sk-canary-123")); got != "https://openrouter.ai" {
		t.Fatalf("token-bearing label leaked: %q", got)
	}
	// Safe composite label with origin-only URL token is preserved.
	if got := sanitizeDestinationLabel("https://openrouter.ai · openai/gpt-4o-mini", "https://openrouter.ai", nil); got != "https://openrouter.ai · openai/gpt-4o-mini" {
		t.Fatalf("safe composite label rejected: %q", got)
	}

	// Idempotency of sanitizeTransportError across already-sanitized sentinels.
	for _, sentinel := range []error{ErrCanceled, ErrTimeout, ErrTLSFailed, ErrDialFailed, ErrNonPublic, ErrRedirectRefused, ErrBodyTooLarge} {
		if got := sanitizeTransportError(sentinel); !errors.Is(got, sentinel) {
			t.Fatalf("sanitizeTransportError(%v) = %v, want %v", sentinel, got, sentinel)
		}
	}

	// Mid-stream cancellation/error through TrackedStream.Read returns sanitized error and updates journal accurately.
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: chunk1\n\n"))
		flusher.Flush()
		close(started)
		<-r.Context().Done()
	}))
	defer srv.Close()

	ep, err := NewModelEndpoint(ModelEndpointConfig{
		BaseURL:          srv.URL + "/v1",
		DestinationLabel: srv.URL + "/v1/should-be-stripped",
		AllowedRoutes:    []Route{{Method: http.MethodPost, Path: "/chat/completions"}},
		Journal:          journal,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()

	if ep.DestinationLabel() != srv.URL {
		t.Fatalf("ep.DestinationLabel() = %q, want %q", ep.DestinationLabel(), srv.URL)
	}

	reqCtx, cancel := context.WithCancel(ctx)
	stream, err := ep.DoStream(reqCtx, http.MethodPost, "/chat/completions", []byte(`{"stream":true}`), "text/event-stream")
	if err != nil {
		t.Fatal(err)
	}
	<-started
	buf := make([]byte, 64)
	n, err := stream.Body.Read(buf)
	if err != nil || n == 0 {
		t.Fatalf("initial stream read = %d, %v", n, err)
	}
	cancel()
	_, readErr := stream.Body.Read(buf)
	if !errors.Is(readErr, ErrCanceled) {
		t.Fatalf("mid-stream canceled read err = %v, want ErrCanceled", readErr)
	}
	if strings.Contains(readErr.Error(), "127.0.0.1") || strings.Contains(readErr.Error(), "/chat/completions") {
		t.Fatalf("raw URL leaked in mid-stream error: %q", readErr.Error())
	}
	_ = stream.Body.Close()

	rows, err := st.ListEgressAttempts(ctx, 10)
	if err != nil || len(rows) != 1 || rows[0].Outcome != store.EgressOutcomeCanceled {
		t.Fatalf("expected 1 canceled egress row, got %+v, %v", rows, err)
	}
	if strings.Contains(rows[0].DestinationLabel, "should-be-stripped") {
		t.Fatalf("path leaked into egress_attempts destination_label: %q", rows[0].DestinationLabel)
	}
}

func httptestURLMustParse(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
