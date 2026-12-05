package egress

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"errors"
	"io"
	"math/big"
	"net"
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

	"accesslayer/internal/core"
	"accesslayer/internal/store"
)

type panickingResolver struct {
	t *testing.T
}

func (r panickingResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	r.t.Errorf("local DNS lookup was invoked for %q while Tor SOCKS5 was configured", host)
	return nil, errors.New("local DNS forbidden under Tor")
}

type socks5Call struct {
	offeredMethods []byte
	user           string
	pass           string
	atyp           byte
	host           string
	port           uint16
	clientAddr     string
}

type fakeSOCKS5Mode int

const (
	modeTunnel fakeSOCKS5Mode = iota
	modeRefuse
	modeRejectAuthMethod
	modeRejectAuthStatus
	modeGarbageGreeting
	modeDropMidConnect
)

type fakeSOCKS5 struct {
	ln          net.Listener
	mode        fakeSOCKS5Mode
	refuseRep   byte
	tunnelAddr  string
	mu          sync.Mutex
	calls       []socks5Call
	acceptedCnt atomic.Int32
}

func startFakeSOCKS5(t *testing.T, mode fakeSOCKS5Mode, tunnelAddr string, refuseRep byte) *fakeSOCKS5 {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake SOCKS5: %v", err)
	}
	f := &fakeSOCKS5{
		ln:         ln,
		mode:       mode,
		refuseRep:  refuseRep,
		tunnelAddr: tunnelAddr,
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			f.acceptedCnt.Add(1)
			go f.serve(c)
		}
	}()
	return f
}

func (f *fakeSOCKS5) addr() string { return f.ln.Addr().String() }

func (f *fakeSOCKS5) snapshot() []socks5Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]socks5Call, len(f.calls))
	copy(out, f.calls)
	return out
}

func (f *fakeSOCKS5) serve(c net.Conn) {
	defer c.Close()

	// Phase 1: Greeting.
	var hdr [2]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil {
		return
	}
	if hdr[0] != socks5Version {
		return
	}
	methods := make([]byte, hdr[1])
	if _, err := io.ReadFull(c, methods); err != nil {
		return
	}

	if f.mode == modeGarbageGreeting {
		_, _ = c.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n"))
		return
	}
	if f.mode == modeRejectAuthMethod {
		_, _ = c.Write([]byte{socks5Version, 0xFF})
		return
	}
	_, _ = c.Write([]byte{socks5Version, socks5AuthUserPass})

	// Phase 2: RFC 1929 Username/Password.
	var authHdr [2]byte
	if _, err := io.ReadFull(c, authHdr[:]); err != nil {
		return
	}
	user := make([]byte, authHdr[1])
	if _, err := io.ReadFull(c, user); err != nil {
		return
	}
	var pLen [1]byte
	if _, err := io.ReadFull(c, pLen[:]); err != nil {
		return
	}
	pass := make([]byte, pLen[0])
	if _, err := io.ReadFull(c, pass); err != nil {
		return
	}

	if f.mode == modeRejectAuthStatus {
		_, _ = c.Write([]byte{socks5UserPassVersion, 0x01})
		return
	}
	_, _ = c.Write([]byte{socks5UserPassVersion, 0x00})

	// Phase 3: CONNECT request.
	var reqHdr [4]byte
	if _, err := io.ReadFull(c, reqHdr[:]); err != nil {
		return
	}
	var host string
	switch reqHdr[3] {
	case socks5AtypIPv4:
		var b [4]byte
		if _, err := io.ReadFull(c, b[:]); err != nil {
			return
		}
		host = net.IP(b[:]).String()
	case socks5AtypDomain:
		var l [1]byte
		if _, err := io.ReadFull(c, l[:]); err != nil {
			return
		}
		b := make([]byte, l[0])
		if _, err := io.ReadFull(c, b); err != nil {
			return
		}
		host = string(b)
	case socks5AtypIPv6:
		var b [16]byte
		if _, err := io.ReadFull(c, b[:]); err != nil {
			return
		}
		host = net.IP(b[:]).String()
	default:
		return
	}
	var portBuf [2]byte
	if _, err := io.ReadFull(c, portBuf[:]); err != nil {
		return
	}
	port := binary.BigEndian.Uint16(portBuf[:])

	f.mu.Lock()
	f.calls = append(f.calls, socks5Call{
		offeredMethods: append([]byte(nil), methods...),
		user:           string(user),
		pass:           string(pass),
		atyp:           reqHdr[3],
		host:           host,
		port:           port,
		clientAddr:     c.RemoteAddr().String(),
	})
	f.mu.Unlock()

	if f.mode == modeDropMidConnect {
		return
	}
	if f.mode == modeRefuse {
		rep := f.refuseRep
		if rep == 0 {
			rep = 0x04
		}
		_, _ = c.Write([]byte{socks5Version, rep, 0x00, socks5AtypIPv4, 0, 0, 0, 0, 0, 0})
		return
	}

	// Tunnel mode: pipe TCP bytes to local TLS test server.
	up, err := net.DialTimeout("tcp", f.tunnelAddr, 2*time.Second)
	if err != nil {
		_, _ = c.Write([]byte{socks5Version, 0x05, 0x00, socks5AtypIPv4, 0, 0, 0, 0, 0, 0})
		return
	}
	defer up.Close()
	_, _ = c.Write([]byte{socks5Version, socks5RepSucceeded, 0x00, socks5AtypIPv4, 127, 0, 0, 1, 0, 0})

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(up, c)
		if tc, ok := up.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(c, up)
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	wg.Wait()
}

func startTLSServerForHost(t *testing.T, dnsHost string, handler http.Handler) (addr string, clientTLS *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: dnsHost},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{dnsHost},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)

	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12,
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{der},
			PrivateKey:  key,
		}},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	return srv.Listener.Addr().String(), &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    pool,
	}
}

func TestTorSOCKS5RemoteDNSCircuitIsolationNoKeepAliveAndPurposes(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	journal := storeJournal{st: st}

	const fakeHost = "no-such-host.tor-layer1-test.example"

	var upstreamRemoteAddrs sync.Map
	var upstreamDistinctConns atomic.Int32
	tlsAddr, clientTLS := startTLSServerForHost(t, fakeHost, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, loaded := upstreamRemoteAddrs.LoadOrStore(r.RemoteAddr, struct{}{}); !loaded {
			upstreamDistinctConns.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0xaa36a7"}`))
	}))

	tor := startFakeSOCKS5(t, modeTunnel, tlsAddr, 0)

	makeOpts := func(p Purpose) transportOptions {
		o := defaultTransportOptions()
		o.resolver = panickingResolver{t: t}
		o.tlsConfig = clientTLS
		o.purpose = p
		o.torSOCKS = tor.addr()
		return o
	}

	// 1. ModelEndpoint over Tor (3 sequential calls to prove DisableKeepAlives opens 3 distinct sockets).
	modelEP, err := newModelEndpointWithOpts(ModelEndpointConfig{
		BaseURL:          "https://" + fakeHost + "/v1",
		DestinationLabel: "https://" + fakeHost,
		AllowedRoutes:    []Route{{Method: http.MethodPost, Path: "/chat/completions"}},
		Journal:          journal,
		TorSOCKS:         tor.addr(),
	}, makeOpts(PurposeModel))
	if err != nil {
		t.Fatalf("newModelEndpointWithOpts: %v", err)
	}
	defer modelEP.Close()
	if !modelEP.transport.DisableKeepAlives {
		t.Fatal("expected DisableKeepAlives=true on Tor ModelEndpoint")
	}
	if modelEP.transport.ForceAttemptHTTP2 {
		t.Fatal("expected ForceAttemptHTTP2=false on Tor ModelEndpoint")
	}
	if modelEP.transport.TLSNextProto == nil || len(modelEP.transport.TLSNextProto) != 0 {
		t.Fatalf("expected non-nil empty TLSNextProto map on Tor ModelEndpoint, got %v", modelEP.transport.TLSNextProto)
	}

	corrTurn1 := core.CorrelationID("turn-alpha-1")
	for i := 0; i < 3; i++ {
		resp, err := modelEP.Do(core.WithRef(ctx, corrTurn1), http.MethodPost, "/chat/completions", []byte(`{}`), "application/json")
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("model req %d failed: resp=%+v err=%v", i, resp, err)
		}
	}
	if got := upstreamDistinctConns.Load(); got != 3 {
		t.Fatalf("expected 3 separate upstream TCP connections with DisableKeepAlives, got %d", got)
	}

	// 2. RPCEndpoint (rpc), PurposeSim (sim), PurposeBroadcast (broadcast).
	rpcEP, err := newRPCEndpointWithOpts(RPCEndpointConfig{
		RawURL:   "https://" + fakeHost + "/v2/rpc-secret-key",
		Journal:  journal,
		TorSOCKS: tor.addr(),
	}, makeOpts(PurposeRPC))
	if err != nil {
		t.Fatalf("rpc endpoint: %v", err)
	}
	defer rpcEP.Close()
	if _, err := rpcEP.PostJSON(core.WithRef(ctx, corrTurn1), []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}`)); err != nil {
		t.Fatalf("rpc PostJSON: %v", err)
	}

	simEP, err := newRPCEndpointWithOpts(RPCEndpointConfig{
		RawURL:   "https://" + fakeHost + "/v2/sim-secret-key",
		Journal:  journal,
		TorSOCKS: tor.addr(),
	}, makeOpts(PurposeSim))
	if err != nil {
		t.Fatalf("sim endpoint: %v", err)
	}
	defer simEP.Close()
	if simEP.Purpose() != PurposeSim {
		t.Fatalf("simEP.Purpose() = %q, want sim", simEP.Purpose())
	}
	if _, err := simEP.PostJSON(core.WithRef(ctx, corrTurn1), []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}`)); err != nil {
		t.Fatalf("sim PostJSON: %v", err)
	}
	// Sim call with empty correlation ID must fall back to random hex matching the journal row.
	if _, err := simEP.PostJSON(ctx, []byte(`{"jsonrpc":"2.0","id":2,"method":"eth_blockNumber","params":[]}`)); err != nil {
		t.Fatalf("sim PostJSON (empty corr): %v", err)
	}

	bcastEP, err := newRPCEndpointWithOpts(RPCEndpointConfig{
		RawURL:   "https://" + fakeHost + "/v2/broadcast-secret-key",
		Journal:  journal,
		TorSOCKS: tor.addr(),
	}, makeOpts(PurposeBroadcast))
	if err != nil {
		t.Fatalf("broadcast endpoint: %v", err)
	}
	defer bcastEP.Close()
	if bcastEP.Purpose() != PurposeBroadcast {
		t.Fatalf("bcastEP.Purpose() = %q, want broadcast", bcastEP.Purpose())
	}
	// Two broadcasts with the SAME correlation ID MUST still get distinct fresh random usernames.
	if _, err := bcastEP.PostJSON(core.WithRef(ctx, corrTurn1), []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["0x00"]}`)); err != nil {
		t.Fatalf("broadcast 1: %v", err)
	}
	if _, err := bcastEP.PostJSON(core.WithRef(ctx, corrTurn1), []byte(`{"jsonrpc":"2.0","id":2,"method":"eth_sendRawTransaction","params":["0x01"]}`)); err != nil {
		t.Fatalf("broadcast 2: %v", err)
	}

	// 3. PurposeFetch and PurposeSearch via executeStream over Tor.
	for _, p := range []Purpose{PurposeFetch, PurposeSearch} {
		tr := newClassTransport(ClassPublicHTTPS, makeOpts(p))
		targetURL, _ := url.Parse("https://" + fakeHost + "/" + string(p))
		sr, err := executeStream(core.WithRef(ctx, corrTurn1), executeParams{
			purpose:          p,
			destinationLabel: "https://" + fakeHost,
			journal:          journal,
			transport:        tr,
			method:           http.MethodGet,
			targetURL:        targetURL,
			accept:           "application/json",
		})
		if err != nil {
			t.Fatalf("executeStream(%s): %v", p, err)
		}
		_, _ = io.ReadAll(sr.Body)
		_ = sr.Body.Close()
		tr.CloseIdleConnections()
	}

	// Inspect all recorded SOCKS5 handshakes: 3 model + 1 rpc + 2 sim + 2 broadcast + 1 fetch + 1 search = 10 calls.
	calls := tor.snapshot()
	if len(calls) != 10 {
		t.Fatalf("expected 10 SOCKS5 calls, got %d: %+v", len(calls), calls)
	}

	seenClientAddrs := make(map[string]struct{})
	for i, c := range calls {
		if len(c.offeredMethods) != 1 || c.offeredMethods[0] != socks5AuthUserPass {
			t.Errorf("call %d offered methods %v, want strictly [0x02]", i, c.offeredMethods)
		}
		if c.atyp != socks5AtypDomain || c.host != fakeHost || c.port != 443 {
			t.Errorf("call %d target = (atyp=%d host=%q port=%d), want remote DNS domain %q:443", i, c.atyp, c.host, c.port, fakeHost)
		}
		if c.pass != "x" {
			t.Errorf("call %d pass = %q, want x", i, c.pass)
		}
		seenClientAddrs[c.clientAddr] = struct{}{}
	}
	if len(seenClientAddrs) != 10 {
		t.Fatalf("expected 10 distinct TCP connections to SOCKS5 proxy, got %d", len(seenClientAddrs))
	}

	if calls[0].user != "model-turn-alpha-1" || calls[1].user != "model-turn-alpha-1" || calls[2].user != "model-turn-alpha-1" {
		t.Errorf("model circuit usernames = %q, %q, %q; want model-turn-alpha-1", calls[0].user, calls[1].user, calls[2].user)
	}
	if calls[3].user != "rpc-turn-alpha-1" {
		t.Errorf("rpc circuit username = %q, want rpc-turn-alpha-1", calls[3].user)
	}
	if calls[4].user != "sim-turn-alpha-1" {
		t.Errorf("sim circuit username = %q, want sim-turn-alpha-1", calls[4].user)
	}
	if !strings.HasPrefix(calls[5].user, "sim-") || len(calls[5].user) != len("sim-")+32 {
		t.Errorf("empty-corr sim circuit username = %q, want sim-<32hex>", calls[5].user)
	}
	b1, b2 := calls[6].user, calls[7].user
	if !strings.HasPrefix(b1, "broadcast-") || len(b1) != len("broadcast-")+32 ||
		!strings.HasPrefix(b2, "broadcast-") || len(b2) != len("broadcast-")+32 ||
		b1 == b2 {
		t.Errorf("broadcast circuit usernames = (%q, %q), want two distinct broadcast-<32hex> tokens", b1, b2)
	}
	if calls[8].user != "fetch-turn-alpha-1" {
		t.Errorf("fetch circuit username = %q, want fetch-turn-alpha-1", calls[8].user)
	}
	if calls[9].user != "search-turn-alpha-1" {
		t.Errorf("search circuit username = %q, want search-turn-alpha-1", calls[9].user)
	}

	// Verify all 10 pre-transport egress_attempts rows are persisted with expected purposes and outcome=ok.
	rows, err := st.ListEgressAttempts(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 10 {
		t.Fatalf("expected 10 egress_attempts rows, got %d", len(rows))
	}
	counts := map[store.EgressPurpose]int{}
	for _, r := range rows {
		if r.Outcome != store.EgressOutcomeOK {
			t.Errorf("unexpected non-ok outcome in journal: %+v", r)
		}
		if strings.Contains(r.DestinationLabel, "secret-key") {
			t.Errorf("secret leaked in destination_label: %q", r.DestinationLabel)
		}
		counts[r.Purpose]++
	}
	wantCounts := map[store.EgressPurpose]int{
		store.PurposeModel:     3,
		store.PurposeRPC:       1,
		store.PurposeSim:       2,
		store.PurposeBroadcast: 2,
		store.PurposeFetch:     1,
		store.PurposeSearch:    1,
	}
	for p, want := range wantCounts {
		if counts[p] != want {
			t.Errorf("egress_attempts count[%s] = %d, want %d", p, counts[p], want)
		}
	}
}

func TestTorDownFailsClosedWithZeroDirectFallback(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	journal := storeJournal{st: st}

	// Closed loopback port simulating Tor daemon not running.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadAddr := ln.Addr().String()
	_ = ln.Close()

	checkErrTorDown := func(name, socksAddr string) {
		t.Helper()
		opts := defaultTransportOptions()
		opts.resolver = panickingResolver{t: t}
		opts.torSOCKS = socksAddr
		opts.purpose = PurposeRPC

		ep, err := newRPCEndpointWithOpts(RPCEndpointConfig{
			RawURL:   "https://rpc.example.com/v2/topsecret-tor-key-12345",
			Journal:  journal,
			TorSOCKS: socksAddr,
		}, opts)
		if err != nil {
			t.Fatalf("%s: newRPCEndpointWithOpts: %v", name, err)
		}
		defer ep.Close()

		_, callErr := ep.PostJSON(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}`))
		if !errors.Is(callErr, ErrTorDown) {
			t.Fatalf("%s: err = %v, want ErrTorDown", name, callErr)
		}
		if strings.Contains(callErr.Error(), "topsecret-tor-key") || strings.Contains(callErr.Error(), "rpc.example.com") {
			t.Fatalf("%s: raw URL/secret leaked in error: %q", name, callErr.Error())
		}
	}

	checkErrTorDown("dead_port", deadAddr)
	checkErrTorDown("garbage_greeting", startFakeSOCKS5(t, modeGarbageGreeting, "", 0).addr())
	checkErrTorDown("reject_auth_method", startFakeSOCKS5(t, modeRejectAuthMethod, "", 0).addr())
	checkErrTorDown("reject_auth_status", startFakeSOCKS5(t, modeRejectAuthStatus, "", 0).addr())
	checkErrTorDown("drop_mid_connect", startFakeSOCKS5(t, modeDropMidConnect, "", 0).addr())

	// Also verify ModelEndpoint fails closed with ErrTorDown on dead Tor port.
	mOpts := defaultTransportOptions()
	mOpts.resolver = panickingResolver{t: t}
	mEP, err := newModelEndpointWithOpts(ModelEndpointConfig{
		BaseURL:       "https://openrouter.ai/api/v1",
		AllowedRoutes: []Route{{Method: http.MethodGet, Path: "/models"}},
		Journal:       journal,
		TorSOCKS:      deadAddr,
	}, mOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer mEP.Close()
	if _, err := mEP.Do(ctx, http.MethodGet, "/models", nil, "application/json"); !errors.Is(err, ErrTorDown) {
		t.Fatalf("ModelEndpoint dead Tor err = %v, want ErrTorDown", err)
	}

	// SOCKS5 server alive and authenticated, but exit refuses target (REP=0x04 -> ErrDialFailed, REP=0x06 -> ErrTimeout).
	refuseTor := startFakeSOCKS5(t, modeRefuse, "", 0x04)
	rOpts := defaultTransportOptions()
	rOpts.resolver = panickingResolver{t: t}
	rEP, err := newRPCEndpointWithOpts(RPCEndpointConfig{
		RawURL:   "https://rpc.example.com/v2/key",
		Journal:  journal,
		TorSOCKS: refuseTor.addr(),
	}, rOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer rEP.Close()
	if _, err := rEP.PostJSON(ctx, []byte(`{}`)); !errors.Is(err, ErrDialFailed) || errors.Is(err, ErrTorDown) {
		t.Fatalf("REP=0x04 err = %v, want ErrDialFailed (not ErrTorDown)", err)
	}

	ttlTor := startFakeSOCKS5(t, modeRefuse, "", socks5RepTTLExpired)
	tOpts := defaultTransportOptions()
	tOpts.resolver = panickingResolver{t: t}
	tEP, err := newRPCEndpointWithOpts(RPCEndpointConfig{
		RawURL:   "https://rpc.example.com/v2/key",
		Journal:  journal,
		TorSOCKS: ttlTor.addr(),
	}, tOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer tEP.Close()
	if _, err := tEP.PostJSON(ctx, []byte(`{}`)); !errors.Is(err, ErrTimeout) {
		t.Fatalf("REP=0x06 err = %v, want ErrTimeout", err)
	}

	// Context cancellation mid-SOCKS5 handshake aborts promptly with ErrCanceled.
	stallLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer stallLn.Close()
	stallDone := make(chan struct{})
	defer close(stallDone)
	go func() {
		for {
			c, err := stallLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				<-stallDone
			}(c)
		}
	}()
	cOpts := defaultTransportOptions()
	cOpts.resolver = panickingResolver{t: t}
	cEP, err := newRPCEndpointWithOpts(RPCEndpointConfig{
		RawURL:   "https://rpc.example.com/v2/key",
		Journal:  journal,
		TorSOCKS: stallLn.Addr().String(),
	}, cOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer cEP.Close()
	cancelCtx, cancel := context.WithCancel(ctx)
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	if _, err := cEP.PostJSON(cancelCtx, []byte(`{}`)); !errors.Is(err, ErrCanceled) {
		t.Fatalf("mid-handshake cancel err = %v, want ErrCanceled", err)
	}
}

func TestTorTargetSafetyRefusals(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	journal := storeJournal{st: st}

	// Direct unit check on checkTorTarget covering private/reserved IPs, non-canonical literals,
	// local suffixes, single-label hosts, and .onion targets.
	refusedTargets := []string{
		"127.0.0.1:443",
		"[::1]:443",
		"10.0.0.5:443",
		"172.16.0.1:443",
		"192.168.1.1:443",
		"169.254.169.254:443",
		"100.64.0.1:443",
		"[fc00::1]:443",
		"[fe80::1]:443",
		"[64:ff9b::127.0.0.1]:443",
		"127.1:443",
		"2130706433:443",
		"0x7f.1:443",
		"localhost:443",
		"sub.localhost:443",
		"LOCALHOST.:443",
		"printer.local:443",
		"db.internal:443",
		"nas.lan:443",
		"x.home.arpa:443",
		"router:443",
		"intranet:443",
		"onion:443",
		"hidden.onion:443",
		"SUB.HIDDEN.ONION:443",
		"hidden.onion.:443",
		"hidden.onion..:443",
		".example.com:443",
		"a..example.com:443",
	}
	for _, target := range refusedTargets {
		if err := checkTorTarget(target); !errors.Is(err, ErrNonPublic) {
			t.Errorf("checkTorTarget(%q) = %v, want ErrNonPublic", target, err)
		}
	}

	// Public targets pass checkTorTarget.
	for _, okTarget := range []string{"rpc.example.com:443", "openrouter.ai:443", "1.1.1.1:443", "[2606:4700:4700::1111]:443"} {
		if err := checkTorTarget(okTarget); err != nil {
			t.Errorf("checkTorTarget(%q) = %v, want nil", okTarget, err)
		}
	}

	// End-to-end: refused hostnames MUST fail with ErrNonPublic BEFORE touching Tor SOCKS5.
	tor := startFakeSOCKS5(t, modeRefuse, "", 0x04)
	refusedURLs := []string{
		"https://localhost/v1",
		"https://sub.localhost/v1",
		"https://printer.local/v1",
		"https://db.internal/v1",
		"https://nas.lan/v1",
		"https://x.home.arpa/v1",
		"https://router/v1",
		"https://hiddenservice.onion/v1",
		"https://v3address.ONION./v1",
	}
	for _, rawURL := range refusedURLs {
		opts := defaultTransportOptions()
		opts.resolver = panickingResolver{t: t}
		ep, err := newRPCEndpointWithOpts(RPCEndpointConfig{
			RawURL:   rawURL,
			Journal:  journal,
			TorSOCKS: tor.addr(),
		}, opts)
		if err != nil {
			// If ValidateRPCURL already refused it (e.g. non-public IP), that's also fail-closed.
			if !errors.Is(err, ErrNonPublic) {
				t.Errorf("newRPCEndpoint(%q) unexpected err = %v", rawURL, err)
			}
			continue
		}
		_, callErr := ep.PostJSON(ctx, []byte(`{}`))
		ep.Close()
		if !errors.Is(callErr, ErrNonPublic) {
			t.Errorf("PostJSON(%q) err = %v, want ErrNonPublic", rawURL, callErr)
		}
	}
	if got := tor.acceptedCnt.Load(); got != 0 {
		t.Fatalf("refused targets opened %d connections to fake SOCKS5, want 0", got)
	}
}

func TestTorSOCKSAddressAndPurposeValidation(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	journal := storeJournal{st: st}

	badSOCKS := []string{
		"localhost:9050",
		"127.0.0.1:0",
		"[::1]:0",
		"127.0.0.2:9050",
		"10.0.0.1:9050",
		"192.168.1.1:9050",
		"example.com:9050",
		"9050",
		"127.0.0.1",
		"socks5://127.0.0.1:9050",
		"[127.0.0.1]:9050",
		"127.0.0.1:09050",
		"[::ffff:127.0.0.1]:9050",
		"[::1%lo0]:9050",
	}
	for _, s := range badSOCKS {
		if _, err := NewModelEndpoint(ModelEndpointConfig{
			BaseURL:       "https://openrouter.ai/api/v1",
			AllowedRoutes: []Route{{Method: http.MethodGet, Path: "/models"}},
			Journal:       journal,
			TorSOCKS:      s,
		}); !errors.Is(err, ErrInvalidTorSOCKS) {
			t.Errorf("NewModelEndpoint(TorSOCKS=%q) err = %v, want ErrInvalidTorSOCKS", s, err)
		}
		if _, err := NewRPCEndpoint(RPCEndpointConfig{
			RawURL:   "https://rpc.example.com/v2/key",
			Journal:  journal,
			TorSOCKS: s,
		}); !errors.Is(err, ErrInvalidTorSOCKS) {
			t.Errorf("NewRPCEndpoint(TorSOCKS=%q) err = %v, want ErrInvalidTorSOCKS", s, err)
		}
		// Even on loopback endpoints, an invalid TorSOCKS setting must fail closed at construction.
		if _, err := NewRPCEndpoint(RPCEndpointConfig{
			RawURL:   "http://127.0.0.1:8545",
			Journal:  journal,
			TorSOCKS: s,
		}); !errors.Is(err, ErrInvalidTorSOCKS) {
			t.Errorf("NewRPCEndpoint(loopback, TorSOCKS=%q) err = %v, want ErrInvalidTorSOCKS", s, err)
		}
	}

	for _, good := range []string{"", "127.0.0.1:9050", "[::1]:9150"} {
		ep, err := NewRPCEndpointWithPurpose(RPCEndpointConfig{
			RawURL:   "https://rpc.example.com/v2/key",
			Journal:  journal,
			TorSOCKS: good,
		}, PurposeSim)
		if err != nil {
			t.Errorf("NewRPCEndpointWithPurpose(TorSOCKS=%q) err = %v, want nil", good, err)
			continue
		}
		ep.Close()
	}

	// NewRPCEndpointWithPurpose must reject non-RPC purposes.
	for _, badPurpose := range []Purpose{"", PurposeModel, PurposeFetch, PurposeSearch, Purpose("bogus")} {
		if _, err := NewRPCEndpointWithPurpose(RPCEndpointConfig{
			RawURL:  "https://rpc.example.com/v2/key",
			Journal: journal,
		}, badPurpose); !errors.Is(err, ErrInvalidPurpose) {
			t.Errorf("NewRPCEndpointWithPurpose(%q) err = %v, want ErrInvalidPurpose", badPurpose, err)
		}
	}
}

func TestLoopbackCapabilitiesBypassTorCleanly(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	journal := storeJournal{st: st}

	// Use a DEAD Tor port AND a live fake Tor server to prove loopback capabilities NEVER touch Tor.
	deadLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadTor := deadLn.Addr().String()
	_ = deadLn.Close()

	liveTor := startFakeSOCKS5(t, modeRefuse, "", 0x04)

	localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer localSrv.Close()

	for _, torAddr := range []string{deadTor, liveTor.addr()} {
		mEP, err := NewModelEndpoint(ModelEndpointConfig{
			BaseURL:       localSrv.URL + "/v1",
			AllowedRoutes: []Route{{Method: http.MethodGet, Path: "/models"}},
			Journal:       journal,
			TorSOCKS:      torAddr,
		})
		if err != nil {
			t.Fatalf("NewModelEndpoint loopback with TorSOCKS=%s: %v", torAddr, err)
		}
		if mEP.transport.DisableKeepAlives {
			t.Fatalf("loopback ModelEndpoint should keep keep-alives enabled even with TorSOCKS set")
		}
		resp, err := mEP.Do(ctx, http.MethodGet, "/models", nil, "application/json")
		mEP.Close()
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("loopback ModelEndpoint with TorSOCKS=%s failed: resp=%+v err=%v", torAddr, resp, err)
		}

		rEP, err := NewRPCEndpointWithPurpose(RPCEndpointConfig{
			RawURL:   localSrv.URL,
			Journal:  journal,
			TorSOCKS: torAddr,
		}, PurposeSim)
		if err != nil {
			t.Fatalf("NewRPCEndpoint loopback with TorSOCKS=%s: %v", torAddr, err)
		}
		rResp, err := rEP.PostJSON(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}`))
		rEP.Close()
		if err != nil || rResp.StatusCode != http.StatusOK {
			t.Fatalf("loopback RPCEndpoint with TorSOCKS=%s failed: resp=%+v err=%v", torAddr, rResp, err)
		}
	}

	if got := liveTor.acceptedCnt.Load(); got != 0 {
		t.Fatalf("loopback capabilities touched Tor %d times, want 0", got)
	}
}

func TestProbeLoopbackTCP(t *testing.T) {
	ctx := context.Background()

	// 1. Live 127.0.0.1 listener -> nil.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	liveAddr := ln.Addr().String()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	if err := ProbeLoopbackTCP(ctx, liveAddr); err != nil {
		t.Fatalf("ProbeLoopbackTCP(live %s) = %v, want nil", liveAddr, err)
	}
	_ = ln.Close()

	// 2. Closed 127.0.0.1 port -> ErrDialFailed.
	if err := ProbeLoopbackTCP(ctx, liveAddr); !errors.Is(err, ErrDialFailed) {
		t.Fatalf("ProbeLoopbackTCP(closed %s) = %v, want ErrDialFailed", liveAddr, err)
	}

	// 3. Live [::1] listener when IPv6 loopback is available.
	if ln6, err6 := net.Listen("tcp6", "[::1]:0"); err6 == nil {
		addr6 := ln6.Addr().String()
		go func() {
			for {
				c, err := ln6.Accept()
				if err != nil {
					return
				}
				_ = c.Close()
			}
		}()
		if err := ProbeLoopbackTCP(ctx, addr6); err != nil {
			t.Fatalf("ProbeLoopbackTCP(live %s) = %v, want nil", addr6, err)
		}
		_ = ln6.Close()
	}

	// 4. Non-loopback, hostnames, port 0, and malformed addresses are refused with ErrInvalidURL.
	for _, bad := range []string{
		"",
		"localhost:8545",
		"127.0.0.1:0",
		"[::1]:0",
		"127.0.0.2:8545",
		"10.0.0.1:8545",
		"1.1.1.1:443",
		"example.com:443",
		"127.0.0.1",
		"http://127.0.0.1:8545",
		"[::ffff:127.0.0.1]:8545",
		"[::1%lo0]:8545",
	} {
		if err := ProbeLoopbackTCP(ctx, bad); !errors.Is(err, ErrInvalidURL) {
			t.Errorf("ProbeLoopbackTCP(%q) = %v, want ErrInvalidURL", bad, err)
		}
	}
}

// TestTorSimReusesConnectionsPerCircuit covers the pending DA-12 amendment:
// chain and simulation reads over Tor reuse a connection only within their own
// circuit (<purpose>-<correlationID>); broadcasts and other purposes still open
// one per request.
func TestTorSimReusesConnectionsPerCircuit(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	journal := storeJournal{st: st}

	const fakeHost = "no-such-host.tor-pool-test.example"
	tlsAddr, clientTLS := startTLSServerForHost(t, fakeHost, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`))
	}))
	tor := startFakeSOCKS5(t, modeTunnel, tlsAddr, 0)

	opts := func(p Purpose) transportOptions {
		o := defaultTransportOptions()
		o.resolver = panickingResolver{t: t}
		o.tlsConfig = clientTLS
		o.purpose = p
		o.torSOCKS = tor.addr()
		return o
	}
	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}`)

	simEP, err := newRPCEndpointWithOpts(RPCEndpointConfig{
		RawURL: "https://" + fakeHost + "/v3/sim-secret-key", Journal: journal, TorSOCKS: tor.addr(),
	}, opts(PurposeSim))
	if err != nil {
		t.Fatal(err)
	}
	defer simEP.Close()

	simA := core.WithRef(ctx, core.CorrelationID("sim-run-a"))
	for i := 0; i < 3; i++ {
		if _, err := simEP.PostJSON(simA, body); err != nil {
			t.Fatalf("sim A read %d: %v", i, err)
		}
	}
	if got := len(tor.snapshot()); got != 1 {
		t.Fatalf("3 reads on one circuit opened %d Tor connections, want 1", got)
	}
	if _, err := simEP.PostJSON(core.WithRef(ctx, core.CorrelationID("sim-run-b")), body); err != nil {
		t.Fatalf("sim B read: %v", err)
	}
	// Without a correlation ID the username is random, so nothing is reused.
	for i := 0; i < 2; i++ {
		if _, err := simEP.PostJSON(ctx, body); err != nil {
			t.Fatalf("sim no-corr read %d: %v", i, err)
		}
	}

	rpcEP, err := newRPCEndpointWithOpts(RPCEndpointConfig{
		RawURL: "https://" + fakeHost + "/v3/rpc-secret-key", Journal: journal, TorSOCKS: tor.addr(),
	}, opts(PurposeRPC))
	if err != nil {
		t.Fatal(err)
	}
	defer rpcEP.Close()
	for i := 0; i < 2; i++ {
		if _, err := rpcEP.PostJSON(simA, body); err != nil {
			t.Fatalf("rpc read %d: %v", i, err)
		}
	}

	bcastEP, err := newRPCEndpointWithOpts(RPCEndpointConfig{
		RawURL: "https://" + fakeHost + "/v3/broadcast-secret-key", Journal: journal, TorSOCKS: tor.addr(),
	}, opts(PurposeBroadcast))
	if err != nil {
		t.Fatal(err)
	}
	defer bcastEP.Close()
	for i := 0; i < 2; i++ {
		if _, err := bcastEP.PostJSON(simA, body); err != nil {
			t.Fatalf("broadcast %d: %v", i, err)
		}
	}

	calls := tor.snapshot()
	// 1 (sim A, reused) + 1 (sim B) + 2 (sim, no correlation ID) + 1 (rpc, reused) + 2 (broadcast, never pooled) = 7.
	if len(calls) != 7 {
		t.Fatalf("Tor connections = %d, want 7: %+v", len(calls), calls)
	}
	if calls[0].user != "sim-sim-run-a" || calls[1].user != "sim-sim-run-b" {
		t.Fatalf("circuit usernames = %q, %q; want sim-sim-run-a, sim-sim-run-b", calls[0].user, calls[1].user)
	}
	if calls[2].user == calls[3].user {
		t.Fatalf("requests without a correlation ID shared username %q", calls[2].user)
	}
	if calls[4].user != "rpc-sim-run-a" {
		t.Fatalf("rpc username = %q, want rpc-sim-run-a", calls[4].user)
	}
	if !strings.HasPrefix(calls[5].user, "broadcast-") || calls[5].user == calls[6].user {
		t.Fatalf("broadcast usernames = %q, %q; want two fresh broadcast circuits", calls[5].user, calls[6].user)
	}

	// One journal row per request, pooled or not.
	rows, err := st.ListEgressAttempts(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 10 {
		t.Fatalf("egress_attempts rows = %d, want 10", len(rows))
	}
}

// TestCircuitTransportRefusesAnotherCircuit checks that a pooled circuit
// transport refuses to dial for a request of a different circuit.
func TestCircuitTransportRefusesAnotherCircuit(t *testing.T) {
	o := defaultTransportOptions()
	o.purpose = PurposeSim
	o.torSOCKS = "127.0.0.1:1"
	tr := newCircuitTransport(o, "sim-run-a")
	defer tr.CloseIdleConnections()
	ctx := core.WithRef(context.Background(), core.CorrelationID("sim-run-b"))
	if _, err := tr.DialContext(ctx, "tcp", "example.com:443"); !errors.Is(err, ErrDialFailed) {
		t.Fatalf("dial for another circuit = %v, want ErrDialFailed", err)
	}
}

// Wallet relay reads share one username for the run, with the context the relay really
// has, which carries no correlation ID. Each relay broadcast gets a new one, and a relay
// read never shares the username of an app read.
func TestWalletRelayTorIsolation(t *testing.T) {
	ctx := context.Background()
	name := func(p Purpose, ctx context.Context) string {
		t.Helper()
		u, err := torIsolationUsername(p, ctx)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	read1, read2 := name(PurposeWalletRelay, ctx), name(PurposeWalletRelay, ctx)
	if read1 != read2 || !strings.HasPrefix(read1, "wallet_relay-") {
		t.Fatalf("relay reads use %q and %q; want one wallet_relay- name", read1, read2)
	}
	b1, b2 := name(PurposeWalletRelayBroadcast, ctx), name(PurposeWalletRelayBroadcast, ctx)
	if b1 == b2 || !strings.HasPrefix(b1, "wallet_relay_broadcast-") {
		t.Fatalf("relay broadcasts use %q and %q; want two fresh names", b1, b2)
	}
	id, err := core.NewCorrelationID()
	if err != nil {
		t.Fatal(err)
	}
	for _, app := range []string{name(PurposeRPC, ctx), name(PurposeRPC, core.WithRef(ctx, id)), name(PurposeSim, core.WithRef(ctx, id))} {
		if app == read1 {
			t.Fatalf("an app read shares the relay's name %q", app)
		}
	}
}

// Wallet relay reads with one isolation id reuse one Tor connection, as the app's reads do,
// so a wallet's polling does not build a circuit per request. Relay broadcasts never pool:
// each takes a fresh circuit.
func TestTorWalletRelayReusesReadsAndIsolatesBroadcasts(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	journal := storeJournal{st: st}

	const fakeHost = "no-such-host.tor-relay-test.example"
	tlsAddr, clientTLS := startTLSServerForHost(t, fakeHost, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`))
	}))
	tor := startFakeSOCKS5(t, modeTunnel, tlsAddr, 0)
	opts := func(p Purpose) transportOptions {
		o := defaultTransportOptions()
		o.resolver = panickingResolver{t: t}
		o.tlsConfig = clientTLS
		o.purpose = p
		o.torSOCKS = tor.addr()
		return o
	}
	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}`)
	run := ctx // the relay's context carries no correlation ID

	reads, err := newRPCEndpointWithOpts(RPCEndpointConfig{
		RawURL: "https://" + fakeHost + "/v3/relay-key", Journal: journal, TorSOCKS: tor.addr(),
	}, opts(PurposeWalletRelay))
	if err != nil {
		t.Fatal(err)
	}
	defer reads.Close()
	for i := 0; i < 3; i++ {
		if _, err := reads.PostJSON(run, body); err != nil {
			t.Fatalf("relay read %d: %v", i, err)
		}
	}
	for i := 0; i < 2; i++ {
		bcast, err := newRPCEndpointWithOpts(RPCEndpointConfig{
			RawURL: "https://" + fakeHost + "/v3/relay-key", Journal: journal, TorSOCKS: tor.addr(),
		}, opts(PurposeWalletRelayBroadcast))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := bcast.PostJSON(run, body); err != nil {
			t.Fatalf("relay broadcast %d: %v", i, err)
		}
		bcast.Close()
	}
	calls := tor.snapshot()
	if len(calls) != 3 {
		t.Fatalf("Tor connections = %d, want 1 for the reads and 2 for the broadcasts: %+v", len(calls), calls)
	}
	if want, _ := walletRelayRunName(); calls[0].user != want {
		t.Fatalf("relay read username = %q, want the run's %q", calls[0].user, want)
	}
	if !strings.HasPrefix(calls[1].user, "wallet_relay_broadcast-") || calls[1].user == calls[2].user {
		t.Fatalf("relay broadcast usernames = %q, %q; want two fresh circuits", calls[1].user, calls[2].user)
	}
}

// socksGreeter answers one SOCKS5 method greeting per connection with reply, or closes
// without answering when reply is nil.
func socksGreeter(t *testing.T, reply []byte) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			var greeting [3]byte
			if _, err := io.ReadFull(c, greeting[:]); err == nil && reply != nil {
				_, _ = c.Write(reply)
			}
			_ = c.Close()
		}
	}()
	return ln.Addr().String()
}

func TestProbeTorSOCKS(t *testing.T) {
	ctx := context.Background()
	if err := ProbeTorSOCKS(ctx, socksGreeter(t, []byte{0x05, 0x02})); err != nil {
		t.Fatalf("a SOCKS5 server that takes username/password = %v, want nil", err)
	}
	for name, addr := range map[string]string{
		"no-auth only": socksGreeter(t, []byte{0x05, 0x00}),
		"refuses all":  socksGreeter(t, []byte{0x05, 0xff}),
		"closes":       socksGreeter(t, nil),
		"not SOCKS5":   socksGreeter(t, []byte("HT")),
	} {
		if err := ProbeTorSOCKS(ctx, addr); !errors.Is(err, ErrTorDown) {
			t.Errorf("%s: ProbeTorSOCKS = %v, want ErrTorDown", name, err)
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := ln.Addr().String()
	_ = ln.Close()
	if err := ProbeTorSOCKS(ctx, closed); !errors.Is(err, ErrTorDown) {
		t.Errorf("closed port: ProbeTorSOCKS = %v, want ErrTorDown", err)
	}
	if err := ProbeTorSOCKS(ctx, "192.168.1.5:9050"); !errors.Is(err, ErrInvalidTorSOCKS) {
		t.Errorf("non-loopback: ProbeTorSOCKS = %v, want ErrInvalidTorSOCKS", err)
	}
}
