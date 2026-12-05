package egress

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/store"
)

func openTestStore(t *testing.T) (*store.Store, storeJournal) {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, storeJournal{st: st}
}

func TestValidateFetchURL(t *testing.T) {
	valid := []struct {
		raw        string
		wantOrigin string
		wantCanon  string
	}{
		{
			raw:        "https://uniswap.org/",
			wantOrigin: "https://uniswap.org",
			wantCanon:  "https://uniswap.org/",
		},
		{
			raw:        "HTTPS://Docs.Uniswap.ORG:443/v4/guide?lang=en#intro",
			wantOrigin: "https://docs.uniswap.org",
			wantCanon:  "https://docs.uniswap.org/v4/guide?lang=en",
		},
		{
			raw:        "https://docs.uniswap.org:8443/v4",
			wantOrigin: "https://docs.uniswap.org:8443",
			wantCanon:  "https://docs.uniswap.org:8443/v4",
		},
		{
			raw:        "https://1.1.1.1/dns-query",
			wantOrigin: "https://1.1.1.1",
			wantCanon:  "https://1.1.1.1/dns-query",
		},
		{
			raw:        "https://[2606:4700:4700::1111]/",
			wantOrigin: "https://[2606:4700:4700::1111]",
			wantCanon:  "https://[2606:4700:4700::1111]/",
		},
	}
	for _, tc := range valid {
		d, err := ValidateFetchURL(tc.raw)
		if err != nil {
			t.Errorf("ValidateFetchURL(%q) unexpected err: %v", tc.raw, err)
			continue
		}
		if d.Class != ClassPublicHTTPS || d.SafeOrigin != tc.wantOrigin || d.CanonicalURL != tc.wantCanon {
			t.Errorf("ValidateFetchURL(%q) = %+v, want origin=%q canon=%q", tc.raw, d, tc.wantOrigin, tc.wantCanon)
		}
	}

	invalidURL := []string{
		"",
		"http://example.com/",
		"http://127.0.0.1:8080/",
		"ftp://example.com/",
		"javascript:alert(1)",
		"https://",
		"https://user:pass@example.com/",
		"https://user@example.com/",
		"https://@example.com/",
		"https://example.com:0/",
		"https://example.com:99999/",
		"https://example.com/\x00",
		"https://evil.com\\@uniswap.org/",
		"https://example.com/" + strings.Repeat("a", 2050),
	}
	for _, raw := range invalidURL {
		if _, err := ValidateFetchURL(raw); !errors.Is(err, ErrInvalidURL) {
			t.Errorf("ValidateFetchURL(%q) err = %v, want ErrInvalidURL", raw, err)
		}
	}

	nonPublic := []string{
		"https://127.0.0.1/",
		"https://127.0.0.1:8443/",
		"https://[::1]/",
		"https://10.0.0.1/",
		"https://172.16.0.1/",
		"https://192.168.1.1/",
		"https://169.254.169.254/latest/meta-data/",
		"https://100.64.0.1/",
		"https://127.1/",
		"https://2130706433/",
		"https://0x7f.1/",
		"https://localhost/",
		"https://sub.localhost/",
		"https://printer.local/",
		"https://svc.internal/",
		"https://nas.lan/",
		"https://router.home.arpa/",
		"https://intranet/",
		"https://duckduckgo.onion/",
		"https://onion/",
	}
	for _, raw := range nonPublic {
		if _, err := ValidateFetchURL(raw); !errors.Is(err, ErrNonPublic) {
			t.Errorf("ValidateFetchURL(%q) err = %v, want ErrNonPublic", raw, err)
		}
	}
}

func TestFetchEndpointHTTPSOnlyAndRedirectResponse(t *testing.T) {
	st, journal := openTestStore(t)

	// Production FetchEndpoint strictly rejects plain HTTP and loopback HTTPS before journaling.
	prodEP, err := NewFetchEndpoint(FetchEndpointConfig{Journal: journal})
	if err != nil {
		t.Fatalf("NewFetchEndpoint: %v", err)
	}
	defer prodEP.Close()

	if _, err := prodEP.Get(context.Background(), "http://example.com/"); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("plain http err = %v, want ErrInvalidURL", err)
	}
	if _, err := prodEP.Get(context.Background(), "https://user:pass@example.com/"); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("userinfo err = %v, want ErrInvalidURL", err)
	}
	if _, err := prodEP.Get(context.Background(), "https://127.0.0.1:8443/"); !errors.Is(err, ErrNonPublic) {
		t.Fatalf("loopback https err = %v, want ErrNonPublic", err)
	}
	rows, err := st.ListEgressAttempts(context.Background(), 20)
	if err != nil || len(rows) != 0 {
		t.Fatalf("rejected URLs wrote journal rows: len=%d err=%v", len(rows), err)
	}

	// Set up two local TLS 1.2+ servers: start redirects to target.
	var targetHits atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = fmt.Fprint(w, "target reached")
	}))
	defer target.Close()

	var gotReferer, gotCookie, gotAuth, gotAccept string
	start := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotReferer = r.Header.Get("Referer")
		gotCookie = r.Header.Get("Cookie")
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		switch r.URL.Path {
		case "/ok":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprint(w, "<p>hello</p>")
		case "/redir-rel":
			w.Header().Set("Location", "/next?foo=bar#frag")
			w.WriteHeader(http.StatusFound)
		case "/redir-userinfo":
			w.Header().Set("Location", "https://secretuser:secretpass@"+strings.TrimPrefix(target.URL, "https://")+"/land#sec")
			w.WriteHeader(http.StatusMovedPermanently)
		case "/redir-empty":
			w.WriteHeader(http.StatusFound)
		case "/redir-backslash":
			w.Header().Set("Location", `https://evil.com\@uniswap.org/x`)
			w.WriteHeader(http.StatusFound)
		case "/redir-toolong":
			w.Header().Set("Location", "https://example.com/"+strings.Repeat("a", 2100))
			w.WriteHeader(http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer start.Close()

	opts := defaultTransportOptions()
	opts.allowLoopbackForTLSTests = true
	opts.tlsConfig = start.Client().Transport.(*http.Transport).TLSClientConfig.Clone()

	ep, err := newFetchEndpointWithOpts(FetchEndpointConfig{
		Journal: journal,
	}, opts)
	if err != nil {
		t.Fatalf("newFetchEndpointWithOpts: %v", err)
	}
	defer ep.Close()

	corrID, err := core.NewCorrelationID()
	if err != nil {
		t.Fatal(err)
	}
	ctx := core.WithRef(context.Background(), corrID)

	// 1. Normal 200 OK fetch.
	resp, err := ep.Get(ctx, start.URL+"/ok?secret_query=1#frag")
	if err != nil {
		t.Fatalf("Get /ok: %v", err)
	}
	if resp.StatusCode != http.StatusOK || resp.Redirect != nil || string(resp.Body) != "<p>hello</p>" {
		t.Fatalf("unexpected /ok response: %+v", resp)
	}
	if gotReferer != "" || gotCookie != "" || gotAuth != "" || gotAccept != DefaultFetchAccept {
		t.Fatalf("unexpected headers: referer=%q cookie=%q auth=%q accept=%q", gotReferer, gotCookie, gotAuth, gotAccept)
	}

	// 2. Relative 302 redirect returns structured RedirectResponse with zero auto-follow.
	resp, err = ep.Get(ctx, start.URL+"/redir-rel")
	if err != nil {
		t.Fatalf("Get /redir-rel: %v", err)
	}
	if resp.Redirect == nil || resp.Redirect.StatusCode != http.StatusFound || resp.Redirect.Location != start.URL+"/next?foo=bar" {
		t.Fatalf("unexpected /redir-rel response: %+v", resp)
	}
	if len(resp.Body) != 0 {
		t.Fatalf("redirect response should have empty body, got %d bytes", len(resp.Body))
	}

	// 3. Cross-origin 301 redirect strips userinfo and fragment, never auto-follows target.
	resp, err = ep.Get(ctx, start.URL+"/redir-userinfo")
	if err != nil {
		t.Fatalf("Get /redir-userinfo: %v", err)
	}
	if resp.Redirect == nil || resp.Redirect.StatusCode != http.StatusMovedPermanently || resp.Redirect.Location != target.URL+"/land" {
		t.Fatalf("unexpected /redir-userinfo response: %+v", resp)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("FetchEndpoint auto-followed redirect to target (%d hits)", targetHits.Load())
	}

	// 4. Malformed redirects fail closed with ErrRedirectRefused.
	for _, p := range []string{"/redir-empty", "/redir-backslash", "/redir-toolong"} {
		if _, err := ep.Get(ctx, start.URL+p); !errors.Is(err, ErrRedirectRefused) {
			t.Errorf("Get %s err = %v, want ErrRedirectRefused", p, err)
		}
	}

	// Verify sanitizeRedirectLocation also rejects raw control chars directly.
	baseURL, _ := ValidateFetchURL("https://example.com/start")
	for _, badLoc := range []string{"", "https://example.com/\x00", "https://example.com/\x7f", "https://example.com/\n"} {
		if _, err := sanitizeRedirectLocation(baseURL.parsed, badLoc); !errors.Is(err, ErrInvalidURL) {
			t.Errorf("sanitizeRedirectLocation(%q) err = %v, want ErrInvalidURL", badLoc, err)
		}
	}

	// Verify egress_attempts rows recorded sanitized SafeOrigin (no query/path/userinfo) and PurposeFetch.
	rows, err = st.ListEgressAttempts(context.Background(), 20)
	if err != nil {
		t.Fatalf("ListEgressAttempts: %v", err)
	}
	if len(rows) != 6 {
		t.Fatalf("expected 6 egress_attempts rows, got %d", len(rows))
	}
	for _, row := range rows {
		if row.Purpose != store.EgressPurpose(PurposeFetch) {
			t.Errorf("row purpose = %q, want %q", row.Purpose, PurposeFetch)
		}
		if row.DestinationLabel != start.URL {
			t.Errorf("row destination_label = %q, want SafeOrigin %q", row.DestinationLabel, start.URL)
		}
		if strings.Contains(row.DestinationLabel, "secret_query") || strings.Contains(row.DestinationLabel, "/ok") {
			t.Errorf("destination_label leaked path/query: %q", row.DestinationLabel)
		}
		if row.CorrelationID != corrID {
			t.Errorf("row correlation_id = %q, want %q", row.CorrelationID, corrID)
		}
	}
}

func TestFetchEndpointBodyCapTimeoutAndTLS12Minimum(t *testing.T) {
	st, journal := openTestStore(t)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/exact":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(strings.Repeat("a", 1024)))
		case "/over":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(strings.Repeat("b", 1025)))
		case "/slow":
			time.Sleep(3 * time.Second)
			w.Header().Set("Content-Type", "text/plain")
			_, _ = fmt.Fprint(w, "late")
		}
	}))
	defer srv.Close()

	opts := defaultTransportOptions()
	opts.allowLoopbackForTLSTests = true
	opts.tlsConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()

	ep, err := newFetchEndpointWithOpts(FetchEndpointConfig{
		Journal:          journal,
		MaxResponseBytes: 1024,
		// The timeout covers a loopback TLS handshake under -race on a loaded machine; /slow stays far past it.
		RequestTimeout: time.Second,
	}, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()

	resp, err := ep.Get(context.Background(), srv.URL+"/exact")
	if err != nil || len(resp.Body) != 1024 {
		t.Fatalf("/exact got resp=%+v err=%v", resp, err)
	}
	if _, err := ep.Get(context.Background(), srv.URL+"/over"); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("/over err = %v, want ErrBodyTooLarge", err)
	}
	if _, err := ep.Get(context.Background(), srv.URL+"/slow"); !errors.Is(err, ErrTimeout) {
		t.Fatalf("/slow err = %v, want ErrTimeout", err)
	}

	// Verify TLS < 1.2 is rejected even when server only speaks TLS 1.1.
	tls11Srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, "old tls")
	}))
	tls11Srv.TLS = &tls.Config{
		MinVersion: tls.VersionTLS11,
		MaxVersion: tls.VersionTLS11,
	}
	tls11Srv.StartTLS()
	defer tls11Srv.Close()

	opts11 := defaultTransportOptions()
	opts11.allowLoopbackForTLSTests = true
	opts11.tlsConfig = &tls.Config{
		RootCAs:    tls11Srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs,
		MinVersion: tls.VersionTLS10, // newClassTransport must clamp this up to TLS 1.2!
	}
	ep11, err := newFetchEndpointWithOpts(FetchEndpointConfig{Journal: journal}, opts11)
	if err != nil {
		t.Fatal(err)
	}
	defer ep11.Close()

	if _, err := ep11.Get(context.Background(), tls11Srv.URL+"/"); !errors.Is(err, ErrTLSFailed) {
		t.Fatalf("TLS 1.1 server err = %v, want ErrTLSFailed", err)
	}

	rows, err := st.ListEgressAttempts(context.Background(), 20)
	if err != nil || len(rows) != 4 {
		t.Fatalf("expected 4 egress_attempts rows, got %d (err=%v)", len(rows), err)
	}
}

func TestFetchEndpointPreTransportJournalFailClosed(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = fmt.Fprint(w, "should never be hit")
	}))
	defer srv.Close()

	opts := defaultTransportOptions()
	opts.allowLoopbackForTLSTests = true
	opts.tlsConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()

	ep, err := newFetchEndpointWithOpts(FetchEndpointConfig{
		Journal: failingJournal{err: errors.New("disk full")},
	}, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()

	if _, err := ep.Get(context.Background(), srv.URL+"/"); !errors.Is(err, ErrJournalFailed) {
		t.Fatalf("err = %v, want ErrJournalFailed", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("upstream received %d requests despite pre-transport journal failure", hits.Load())
	}
}

func TestFetchEndpointTorRoutingIsolationAndFailClosed(t *testing.T) {
	st, journal := openTestStore(t)

	const targetHost = "docs.fetch-tor-test.example"
	tlsAddr, clientTLS := startTLSServerForHost(t, targetHost, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hop1":
			w.Header().Set("Location", "https://"+targetHost+"/hop2")
			w.WriteHeader(http.StatusFound)
		case "/hop2":
			w.Header().Set("Content-Type", "text/html")
			_, _ = fmt.Fprint(w, "<p>via tor</p>")
		}
	}))
	tor := startFakeSOCKS5(t, modeTunnel, tlsAddr, 0)

	opts := defaultTransportOptions()
	opts.resolver = panickingResolver{t: t}
	opts.tlsConfig = clientTLS

	ep, err := newFetchEndpointWithOpts(FetchEndpointConfig{
		Journal:  journal,
		TorSOCKS: tor.addr(),
	}, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()
	if !ep.TorEnabled() {
		t.Fatal("expected TorEnabled() == true")
	}

	corrID, err := core.NewCorrelationID()
	if err != nil {
		t.Fatal(err)
	}
	ctx := core.WithRef(context.Background(), corrID)

	// Hop 1 returns RedirectResponse.
	r1, err := ep.Get(ctx, "https://"+targetHost+"/hop1")
	if err != nil {
		t.Fatalf("hop1: %v", err)
	}
	if r1.Redirect == nil || r1.Redirect.Location != "https://"+targetHost+"/hop2" {
		t.Fatalf("hop1 redirect = %+v", r1.Redirect)
	}

	// Hop 2 opens a fresh journaled hop over Tor.
	r2, err := ep.Get(ctx, r1.Redirect.Location)
	if err != nil {
		t.Fatalf("hop2: %v", err)
	}
	if r2.Redirect != nil || string(r2.Body) != "<p>via tor</p>" {
		t.Fatalf("hop2 resp = %+v", r2)
	}

	calls := tor.snapshot()
	if len(calls) != 2 {
		t.Fatalf("expected 2 SOCKS5 calls, got %d", len(calls))
	}
	wantUser := "fetch-" + string(corrID)
	for i, c := range calls {
		if c.atyp != socks5AtypDomain || c.host != targetHost || c.port != 443 {
			t.Errorf("call[%d] target = atyp=0x%x host=%q port=%d", i, c.atyp, c.host, c.port)
		}
		if c.user != wantUser {
			t.Errorf("call[%d] SOCKS5 user = %q, want %q", i, c.user, wantUser)
		}
	}

	// .onion refused BEFORE touching Tor SOCKS5.
	beforeCount := tor.acceptedCnt.Load()
	if _, err := ep.Get(ctx, "https://hidden.onion/"); !errors.Is(err, ErrNonPublic) {
		t.Fatalf(".onion err = %v, want ErrNonPublic", err)
	}
	if tor.acceptedCnt.Load() != beforeCount {
		t.Fatal(".onion contacted Tor SOCKS5")
	}

	// Verify 2 journal rows for the 2 hops.
	rows, err := st.ListEgressAttempts(context.Background(), 20)
	if err != nil || len(rows) != 2 {
		t.Fatalf("expected 2 egress_attempts rows, got %d (err=%v)", len(rows), err)
	}

	// Closed Tor SOCKS5 port fails closed with ErrTorDown (zero direct fallback).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadPort := ln.Addr().String()
	_ = ln.Close()

	downOpts := defaultTransportOptions()
	downOpts.resolver = panickingResolver{t: t}
	downOpts.tlsConfig = clientTLS
	downEP, err := newFetchEndpointWithOpts(FetchEndpointConfig{
		Journal:  journal,
		TorSOCKS: deadPort,
	}, downOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer downEP.Close()

	if _, err := downEP.Get(ctx, "https://"+targetHost+"/hop2"); !errors.Is(err, ErrTorDown) {
		t.Fatalf("dead Tor err = %v, want ErrTorDown", err)
	}
}

func TestSearchEndpointLoopbackRemoteTorAndJournaling(t *testing.T) {
	st, journal := openTestStore(t)

	// Invalid SearchEndpoint base URLs rejected at construction.
	badBases := []string{
		"",
		"http://example.com",
		"http://localhost:8888",
		"http://10.0.0.1:8888",
		"https://user:pass@search.example.com",
		"https://search.example.com?q=1",
		"https://search.example.com#frag",
		"https://search.onion",
		"https://127.0.0.1:8443",
		"https://box.local",
		"ftp://127.0.0.1:8888",
	}
	for _, b := range badBases {
		if _, err := NewSearchEndpoint(SearchEndpointConfig{BaseURL: b, Journal: journal}); err == nil {
			t.Errorf("NewSearchEndpoint(%q) succeeded, want error", b)
		}
	}

	// 1. Local loopback SearXNG (ClassLoopbackHTTP) NEVER routes through Tor even when TorSOCKS is set.
	var gotPath, gotQ, gotFormat, gotAccept string
	var redirectTargetHits atomic.Int32
	redirTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectTargetHits.Add(1)
		_, _ = fmt.Fprint(w, `{"results":[]}`)
	}))
	defer redirTarget.Close()

	localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQ = r.URL.Query().Get("q")
		gotFormat = r.URL.Query().Get("format")
		gotAccept = r.Header.Get("Accept")
		if gotQ == "trigger-redirect" {
			http.Redirect(w, r, redirTarget.URL+"/x", http.StatusFound)
			return
		}
		if gotQ == "oversize" {
			_, _ = fmt.Fprintf(w, `{"results":[],"pad":"%s"}`, strings.Repeat("x", 2048))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"results":[{"title":"Uniswap","url":"https://uniswap.org","content":"DEX"}]}`)
	}))
	defer localSrv.Close()

	// Closed Tor address proves loopback SearXNG never dials Tor.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadTor := ln.Addr().String()
	_ = ln.Close()

	localEP, err := NewSearchEndpoint(SearchEndpointConfig{
		BaseURL:          localSrv.URL + "/searx/",
		Journal:          journal,
		MaxResponseBytes: 1024,
		TorSOCKS:         deadTor,
	})
	if err != nil {
		t.Fatalf("NewSearchEndpoint loopback: %v", err)
	}
	defer localEP.Close()
	if localEP.Class() != ClassLoopbackHTTP || localEP.TorEnabled() {
		t.Fatalf("loopback class=%s torEnabled=%v", localEP.Class(), localEP.TorEnabled())
	}

	// Reject invalid queries before journaling or network.
	for _, badQ := range []string{"", "   ", "bad\nquery", strings.Repeat("a", 201)} {
		if _, err := localEP.SearchJSON(context.Background(), badQ); !errors.Is(err, ErrInvalidQuery) {
			t.Errorf("SearchJSON(%q) err = %v, want ErrInvalidQuery", badQ, err)
		}
	}

	corrID, err := core.NewCorrelationID()
	if err != nil {
		t.Fatal(err)
	}
	ctx := core.WithRef(context.Background(), corrID)

	resp, err := localEP.SearchJSON(ctx, "uniswap v4 docs")
	if err != nil {
		t.Fatalf("loopback SearchJSON: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(resp.Body), "Uniswap") {
		t.Fatalf("unexpected loopback resp: %+v", resp)
	}
	if gotPath != "/searx/search" || gotQ != "uniswap v4 docs" || gotFormat != "json" || gotAccept != "application/json" {
		t.Fatalf("unexpected request: path=%q q=%q format=%q accept=%q", gotPath, gotQ, gotFormat, gotAccept)
	}

	// Zero redirects on SearchEndpoint.
	if _, err := localEP.SearchJSON(ctx, "trigger-redirect"); !errors.Is(err, ErrRedirectRefused) {
		t.Fatalf("redirect err = %v, want ErrRedirectRefused", err)
	}
	if redirectTargetHits.Load() != 0 {
		t.Fatal("SearchEndpoint followed redirect")
	}

	// Body cap on SearchEndpoint.
	if _, err := localEP.SearchJSON(ctx, "oversize"); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("oversize err = %v, want ErrBodyTooLarge", err)
	}

	// 2. Remote HTTPS SearXNG with Tor SOCKS5 routing + search-<corrID> isolation.
	const remoteHost = "searx.search-tor-test.example"
	tlsAddr, clientTLS := startTLSServerForHost(t, remoteHost, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search" || r.URL.Query().Get("format") != "json" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"results":[{"title":"Ethereum","url":"https://ethereum.org","content":"Docs"}]}`)
	}))
	tor := startFakeSOCKS5(t, modeTunnel, tlsAddr, 0)

	remoteOpts := defaultTransportOptions()
	remoteOpts.resolver = panickingResolver{t: t}
	remoteOpts.tlsConfig = clientTLS

	remoteEP, err := newSearchEndpointWithOpts(SearchEndpointConfig{
		BaseURL:  "https://" + remoteHost,
		Journal:  journal,
		TorSOCKS: tor.addr(),
	}, remoteOpts)
	if err != nil {
		t.Fatalf("newSearchEndpointWithOpts remote: %v", err)
	}
	defer remoteEP.Close()
	if remoteEP.Class() != ClassPublicHTTPS || !remoteEP.TorEnabled() {
		t.Fatalf("remote class=%s torEnabled=%v", remoteEP.Class(), remoteEP.TorEnabled())
	}

	remoteResp, err := remoteEP.SearchJSON(ctx, "sensitive-search-phrase")
	if err != nil {
		t.Fatalf("remote SearchJSON: %v", err)
	}
	if remoteResp.StatusCode != http.StatusOK || !strings.Contains(string(remoteResp.Body), "Ethereum") {
		t.Fatalf("unexpected remote resp: %+v", remoteResp)
	}

	calls := tor.snapshot()
	if len(calls) != 1 {
		t.Fatalf("expected 1 SOCKS5 call, got %d", len(calls))
	}
	if calls[0].atyp != socks5AtypDomain || calls[0].host != remoteHost || calls[0].user != "search-"+string(corrID) {
		t.Fatalf("unexpected SOCKS5 call: %+v", calls[0])
	}

	// Remote HTTPS SearXNG when Tor is down fails closed with ErrTorDown and omits query from error.
	downOpts := defaultTransportOptions()
	downOpts.resolver = panickingResolver{t: t}
	downOpts.tlsConfig = clientTLS
	downRemoteEP, err := newSearchEndpointWithOpts(SearchEndpointConfig{
		BaseURL:  "https://" + remoteHost,
		Journal:  journal,
		TorSOCKS: deadTor,
	}, downOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer downRemoteEP.Close()

	_, err = downRemoteEP.SearchJSON(ctx, "never-echo-this-query")
	if !errors.Is(err, ErrTorDown) {
		t.Fatalf("dead Tor remote search err = %v, want ErrTorDown", err)
	}
	if strings.Contains(err.Error(), "never-echo-this-query") {
		t.Fatalf("search query leaked in error: %v", err)
	}

	// Verify egress_attempts rows recorded PurposeSearch and NEVER leaked any query text.
	rows, err := st.ListEgressAttempts(context.Background(), 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 5 {
		t.Fatalf("expected 5 egress_attempts rows, got %d", len(rows))
	}
	for _, row := range rows {
		if row.Purpose != store.EgressPurpose(PurposeSearch) {
			t.Errorf("row purpose = %q, want %q", row.Purpose, PurposeSearch)
		}
		if strings.Contains(row.DestinationLabel, "uniswap") ||
			strings.Contains(row.DestinationLabel, "sensitive-search-phrase") ||
			strings.Contains(row.DestinationLabel, "never-echo") {
			t.Errorf("destination_label leaked query: %q", row.DestinationLabel)
		}
	}
}

func TestFetchEndpointPurposeIsFetchOrArtifact(t *testing.T) {
	_, journal := openTestStore(t)
	for _, p := range []Purpose{"", PurposeFetch, PurposeArtifact} {
		ep, err := NewFetchEndpoint(FetchEndpointConfig{Journal: journal, Purpose: p})
		if err != nil {
			t.Fatalf("purpose %q: %v", p, err)
		}
		want := p
		if want == "" {
			want = PurposeFetch
		}
		if ep.purpose != want {
			t.Fatalf("purpose %q stored as %q", p, ep.purpose)
		}
		ep.Close()
	}
	for _, p := range []Purpose{PurposeRPC, PurposeModel, PurposePOI, "other"} {
		if _, err := NewFetchEndpoint(FetchEndpointConfig{Journal: journal, Purpose: p}); !errors.Is(err, ErrInvalidPurpose) {
			t.Errorf("purpose %q: err = %v", p, err)
		}
	}
	for _, p := range []Purpose{PurposePOI, PurposeIndexer} {
		if !p.Valid() || !isAllowedRPCPurpose(p) {
			t.Errorf("%q not an RPC purpose", p)
		}
	}
	if isAllowedRPCPurpose(PurposeArtifact) {
		t.Error("artifact allowed as an RPC purpose")
	}
}
