package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"accesslayer/internal/egress"
	"accesslayer/internal/urlgate"
)

type fakeGate struct {
	trusted map[string]bool
	domain  map[string]string
	calls   []string
}

func (g *fakeGate) Check(_ context.Context, raw string) (urlgate.Verdict, error) {
	g.calls = append(g.calls, raw)
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return urlgate.Verdict{Reason: urlgate.ReasonBadScheme}, nil
	}
	d := g.domain[u.Host]
	if d == "" {
		d = u.Host
	}
	v := urlgate.Verdict{Fetchable: true, Host: u.Host, Domain: d, URL: raw, Reason: urlgate.ReasonUnknown}
	if g.trusted[u.Host] {
		v.Trusted, v.Reason = true, urlgate.ReasonSafeBrand
	}
	return v, nil
}

type fakeHopEndpoint struct {
	calls     []string
	responses map[string]*egress.FetchResponse
	errs      map[string]error
	handler   func(rawURL string) (*egress.FetchResponse, error)
}

func (f *fakeHopEndpoint) Get(_ context.Context, rawURL string) (*egress.FetchResponse, error) {
	f.calls = append(f.calls, rawURL)
	if f.handler != nil {
		return f.handler(rawURL)
	}
	if err, ok := f.errs[rawURL]; ok {
		return nil, err
	}
	if resp, ok := f.responses[rawURL]; ok {
		return resp, nil
	}
	return &egress.FetchResponse{StatusCode: 404, ContentType: "text/plain", Body: []byte("not found")}, nil
}

// tlsHopEndpoint sends each hop to an httptest TLS server as a real HTTPS request, whatever
// host the URL names, so a test sees what the server receives. Like egress, it first refuses
// any URL that egress.ValidateFetchURL refuses, which includes every http URL.
type tlsHopEndpoint struct {
	transport *http.Transport
	calls     []string

	mu       sync.Mutex
	received []string // each request as the server saw it
}

// newTLSHopEndpoint serves h over TLS. Its certificate is valid for example.com only.
func newTLSHopEndpoint(t *testing.T, h http.HandlerFunc) *tlsHopEndpoint {
	t.Helper()
	e := &tlsHopEndpoint{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.received = append(e.received, fmt.Sprintf("tls=%v host=%s uri=%s", r.TLS != nil, r.Host, r.RequestURI))
		e.mu.Unlock()
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	tr := srv.Client().Transport.(*http.Transport).Clone()
	addr := srv.Listener.Addr().String()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	t.Cleanup(tr.CloseIdleConnections)
	e.transport = tr
	return e
}

// takeReceived returns the requests the server has received since the last call.
func (e *tlsHopEndpoint) takeReceived() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	got := e.received
	e.received = nil
	return got
}

func (e *tlsHopEndpoint) Get(ctx context.Context, rawURL string) (*egress.FetchResponse, error) {
	e.calls = append(e.calls, rawURL)
	dest, err := egress.ValidateFetchURL(rawURL)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dest.CanonicalURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := e.transport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode <= 399 {
		loc, err := req.URL.Parse(resp.Header.Get("Location"))
		if err != nil {
			return nil, egress.ErrRedirectRefused
		}
		return &egress.FetchResponse{StatusCode: resp.StatusCode, Redirect: &egress.RedirectResponse{StatusCode: resp.StatusCode, Location: loc.String()}}, nil
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return &egress.FetchResponse{StatusCode: resp.StatusCode, ContentType: resp.Header.Get("Content-Type"), Body: body}, nil
}

// serveText answers every request with body as text/plain.
func serveText(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(body))
	}
}

type noopJournal struct{}

func (noopJournal) BeginEgressAttempt(context.Context, egress.AttemptRecord) error { return nil }
func (noopJournal) FinishEgressAttempt(context.Context, string, egress.Outcome, int64) error {
	return nil
}

func TestFetchReturnsText(t *testing.T) {
	ep := &fakeHopEndpoint{
		responses: map[string]*egress.FetchResponse{
			"https://docs.example.com/guide": {
				StatusCode:  200,
				ContentType: "text/html; charset=utf-8",
				Body:        []byte("<script>x</script><p>Hi <b>there</b></p>"),
			},
		},
	}
	g := &fakeGate{
		domain:  map[string]string{"docs.example.com": "example.com"},
		trusted: map[string]bool{"docs.example.com": true},
	}
	f := &Fetcher{Endpoint: ep, Gate: g}
	p := f.Fetch(context.Background(), "u_aaaaaa", "https://docs.example.com/guide#top", nil)
	if p.Status != StatusOK || p.Text != "Hi there" || p.Ref != "u_aaaaaa" || p.Domain != "example.com" || p.Truncated {
		t.Fatalf("page = %+v", p)
	}
	if len(ep.calls) != 1 || ep.calls[0] != "https://docs.example.com/guide" {
		t.Fatalf("endpoint calls = %v", ep.calls)
	}
}

func TestFetchUntrustedInitialURLPausesBeforeEgress(t *testing.T) {
	ep := &fakeHopEndpoint{}
	g := &fakeGate{domain: map[string]string{"unknown.example": "unknown.example"}}
	f := &Fetcher{Endpoint: ep, Gate: g}

	p := f.Fetch(context.Background(), "u_111111", "https://unknown.example/", nil)
	if p.Status != StatusNeedsApproval || p.Redirect == nil || p.Redirect.Domain != "unknown.example" {
		t.Fatalf("page = %+v redirect=%+v", p, p.Redirect)
	}
	if len(ep.calls) != 0 {
		t.Fatalf("unapproved initial URL triggered egress: %v", ep.calls)
	}
}

func TestRedirectToUnapprovedPausesBeforeNextHop(t *testing.T) {
	ep := &fakeHopEndpoint{
		responses: map[string]*egress.FetchResponse{
			"https://good.example/start": {
				StatusCode: 302,
				Redirect:   &egress.RedirectResponse{StatusCode: 302, Location: "https://evil.example/x"},
			},
			"https://evil.example/x": {
				StatusCode:  200,
				ContentType: "text/plain",
				Body:        []byte("must never be fetched"),
			},
		},
	}
	g := &fakeGate{domain: map[string]string{"good.example": "good.example", "evil.example": "evil.example"}}
	f := &Fetcher{Endpoint: ep, Gate: g}

	// good.example was approved by the user; evil.example was not.
	p := f.Fetch(context.Background(), "u_aaaaaa", "https://good.example/start", []string{"good.example"})
	if p.Status != StatusNeedsApproval || p.Redirect == nil || p.Redirect.Host != "evil.example" || p.Redirect.Domain != "evil.example" {
		t.Fatalf("page = %+v redirect=%+v", p, p.Redirect)
	}
	if p.Text != "" {
		t.Fatalf("text leaked: %q", p.Text)
	}
	if len(ep.calls) != 1 || ep.calls[0] != "https://good.example/start" {
		t.Fatalf("unapproved redirect target was fetched: calls=%v", ep.calls)
	}
	if len(g.calls) != 2 || g.calls[1] != "https://evil.example/x" {
		t.Fatalf("gate did not check redirect hop: %v", g.calls)
	}
}

func TestRedirectToLookalikeWithRealURLGatePausesAndForbidsRemember(t *testing.T) {
	gate, err := urlgate.Load("", nil)
	if err != nil {
		t.Fatal(err)
	}
	ep := &fakeHopEndpoint{
		responses: map[string]*egress.FetchResponse{
			"https://uniswap.org/start": {
				StatusCode: 302,
				Redirect:   &egress.RedirectResponse{StatusCode: 302, Location: "https://xn--uniswp-7nf.org/steal"},
			},
		},
	}
	f := &Fetcher{Endpoint: ep, Gate: gate}

	p := f.Fetch(context.Background(), "u_phish1", "https://uniswap.org/start", nil)
	if p.Status != StatusNeedsApproval || p.Redirect == nil {
		t.Fatalf("expected NeedsApproval pause, got %+v", p)
	}
	if p.Redirect.Reason != urlgate.ReasonHomoglyph || !p.Redirect.MustType || urlgate.CanRemember(*p.Redirect) {
		t.Fatalf("unexpected homoglyph redirect verdict: %+v", p.Redirect)
	}
	if len(ep.calls) != 1 {
		t.Fatalf("expected 1 hop before pause, got %v", ep.calls)
	}
}

func TestRedirectToApprovedOrTrustedContinues(t *testing.T) {
	ep := &fakeHopEndpoint{
		responses: map[string]*egress.FetchResponse{
			"https://a.example/": {
				StatusCode: 301,
				Redirect:   &egress.RedirectResponse{StatusCode: 301, Location: "https://b.example/land"},
			},
			"https://b.example/land": {
				StatusCode:  200,
				ContentType: "text/plain",
				Body:        []byte("landed"),
			},
			"https://mid.example/": {
				StatusCode: 302,
				Redirect:   &egress.RedirectResponse{StatusCode: 302, Location: "https://trusted.example/ok"},
			},
			"https://trusted.example/ok": {
				StatusCode:  200,
				ContentType: "text/plain",
				Body:        []byte("trusted"),
			},
		},
	}
	g := &fakeGate{
		domain: map[string]string{
			"a.example":       "a.example",
			"b.example":       "b.example",
			"mid.example":     "mid.example",
			"trusted.example": "trusted.example",
		},
		trusted: map[string]bool{"trusted.example": true},
	}
	f := &Fetcher{Endpoint: ep, Gate: g}

	p := f.Fetch(context.Background(), "u_aaaaaa", "https://a.example/", []string{"a.example", "b.example"})
	if p.Status != StatusOK || p.Text != "landed" || p.Domain != "b.example" {
		t.Fatalf("approved hop: page = %+v", p)
	}
	p = f.Fetch(context.Background(), "u_bbbbbb", "https://mid.example/", []string{"mid.example"})
	if p.Status != StatusOK || p.Text != "trusted" || p.Domain != "trusted.example" {
		t.Fatalf("trusted hop: page = %+v", p)
	}
}

func TestRedirectLimitMaxFiveHops(t *testing.T) {
	// Exactly 5 redirects (6 GETs total) succeeds.
	ep5 := &fakeHopEndpoint{
		handler: func(rawURL string) (*egress.FetchResponse, error) {
			var n int
			_, _ = fmt.Sscanf(rawURL, "https://hop.example/%d", &n)
			if n < 5 {
				return &egress.FetchResponse{
					StatusCode: 302,
					Redirect:   &egress.RedirectResponse{StatusCode: 302, Location: fmt.Sprintf("https://hop.example/%d", n+1)},
				}, nil
			}
			return &egress.FetchResponse{StatusCode: 200, ContentType: "text/plain", Body: []byte("done5")}, nil
		},
	}
	g := &fakeGate{trusted: map[string]bool{"hop.example": true}}
	p := (&Fetcher{Endpoint: ep5, Gate: g}).Fetch(context.Background(), "u_5hops", "https://hop.example/0", nil)
	if p.Status != StatusOK || p.Text != "done5" || len(ep5.calls) != 6 {
		t.Fatalf("5 redirects: page=%+v calls=%d", p, len(ep5.calls))
	}

	// 6th redirect exceeds maxRedirects and fails.
	ep6 := &fakeHopEndpoint{
		handler: func(rawURL string) (*egress.FetchResponse, error) {
			return &egress.FetchResponse{
				StatusCode: 302,
				Redirect:   &egress.RedirectResponse{StatusCode: 302, Location: rawURL + "x"},
			}, nil
		},
	}
	p = (&Fetcher{Endpoint: ep6, Gate: g}).Fetch(context.Background(), "u_6hops", "https://hop.example/loop", nil)
	if p.Status != StatusFailed || len(ep6.calls) != 6 {
		t.Fatalf("redirect loop: page=%+v calls=%d", p, len(ep6.calls))
	}
}

func TestRedirectToNonHTTPSOrBadSchemeFails(t *testing.T) {
	for _, loc := range []string{"http://downgrade.example/", "ftp://example.com/", "javascript:alert(1)"} {
		ep := &fakeHopEndpoint{
			responses: map[string]*egress.FetchResponse{
				"https://start.example/": {
					StatusCode: 302,
					Redirect:   &egress.RedirectResponse{StatusCode: 302, Location: loc},
				},
			},
		}
		g := &fakeGate{trusted: map[string]bool{"start.example": true}}
		p := (&Fetcher{Endpoint: ep, Gate: g}).Fetch(context.Background(), "u_badredir", "https://start.example/", nil)
		if p.Status != StatusFailed {
			t.Errorf("redirect to %q: status = %s, want failed", loc, p.Status)
		}
	}
}

// A user or a search result may give an http link. The fetcher sends it as https to the same
// host, path and query, and the URL that the user approves is the https URL that is sent.
func TestFetchSendsHTTPLinkAsHTTPS(t *testing.T) {
	ep := newTLSHopEndpoint(t, serveText("guide"))
	g := &fakeGate{trusted: map[string]bool{"example.com": true}}
	f := &Fetcher{Endpoint: ep, Gate: g}
	const sent = "https://example.com/guide?x=1"
	for _, raw := range []string{
		"http://example.com/guide?x=1#top",
		"HTTP://example.com:80/guide?x=1",
		"http://user:pw@example.com/guide?x=1",
	} {
		ep.calls, g.calls = nil, nil
		var approved []string
		p, err := f.FetchAuthorized(t.Context(), "[URL_1]", raw, func(_ context.Context, exactURL string, _ urlgate.Verdict) (bool, error) {
			approved = append(approved, exactURL)
			return true, nil
		})
		if err != nil || p.Status != StatusOK || p.Text != "guide" {
			t.Errorf("%s: page=%+v err=%v", raw, p, err)
		}
		if want := []string{sent}; !slices.Equal(g.calls, want) || !slices.Equal(approved, want) || !slices.Equal(ep.calls, want) {
			t.Errorf("%s: gated %v, approved %v, sent %v, want %s each", raw, g.calls, approved, ep.calls, sent)
		}
		if got, want := ep.takeReceived(), []string{"tls=true host=example.com uri=/guide?x=1"}; !slices.Equal(got, want) {
			t.Errorf("%s: server received %q, want %q", raw, got, want)
		}
	}
}

// An https page that redirects to http asks for a downgrade. The fetcher refuses it, also when
// the user's link was http and only the first request was upgraded.
func TestFetchRefusesRedirectFromHTTPSToHTTP(t *testing.T) {
	ep := newTLSHopEndpoint(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://example.com/plain", http.StatusFound)
	})
	f := &Fetcher{Endpoint: ep, Gate: &fakeGate{trusted: map[string]bool{"example.com": true}}}
	for _, raw := range []string{"https://example.com/start", "http://example.com/start"} {
		ep.calls = nil
		p := f.Fetch(t.Context(), "[URL_1]", raw, nil)
		if p.Status != StatusFailed || p.Text != "" || !slices.Equal(ep.calls, []string{"https://example.com/start"}) {
			t.Errorf("%s: page=%+v sent=%v, want failed after one request", raw, p, ep.calls)
		}
		if got, want := ep.takeReceived(), []string{"tls=true host=example.com uri=/start"}; !slices.Equal(got, want) {
			t.Errorf("%s: server received %q, want only %q", raw, got, want)
		}
	}
}

// An http link to a non-public host is upgraded like any other link, and egress still refuses
// it before it connects, even though the user approved the request.
func TestFetchHTTPLinkToNonPublicHostIsStillRefused(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var accepted atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			_ = c.Close()
		}
	}()
	ep, err := egress.NewFetchEndpoint(egress.FetchEndpointConfig{Journal: noopJournal{}})
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()
	f := &Fetcher{Endpoint: ep, Gate: &fakeGate{}}
	port := ln.Addr().(*net.TCPAddr).Port
	for _, host := range []string{"127.0.0.1", "localhost"} {
		raw := fmt.Sprintf("http://%s:%d/admin", host, port)
		var approved []string
		p, err := f.FetchAuthorized(t.Context(), "[URL_1]", raw, func(_ context.Context, exactURL string, _ urlgate.Verdict) (bool, error) {
			approved = append(approved, exactURL)
			return true, nil
		})
		want := fmt.Sprintf("https://%s:%d/admin", host, port)
		if p.Status != StatusUnreachable || !errors.Is(err, egress.ErrNonPublic) || !slices.Equal(approved, []string{want}) {
			t.Errorf("%s: page=%+v err=%v approved=%v, want unreachable after approving %s", raw, p, err, approved, want)
		}
	}
	if n := accepted.Load(); n != 0 {
		t.Fatalf("a refused request opened %d connections to the loopback server", n)
	}
}

func TestRejectsNonTextNon2xxAndBodyTextCaps(t *testing.T) {
	g := &fakeGate{trusted: map[string]bool{"site.example": true}}

	// Non-text content type.
	ep := &fakeHopEndpoint{
		responses: map[string]*egress.FetchResponse{
			"https://site.example/bin": {StatusCode: 200, ContentType: "application/octet-stream", Body: []byte("bin")},
			"https://site.example/404": {StatusCode: 404, ContentType: "text/html", Body: []byte("<p>nope</p>")},
			"https://site.example/big": {StatusCode: 200, ContentType: "text/plain", Body: []byte(strings.Repeat("a", (2<<20)+1))},
			"https://site.example/utf": {StatusCode: 200, ContentType: "text/plain; charset=utf-8", Body: []byte("\xff" + strings.Repeat("é€", maxText/5+1000))},
		},
	}
	f := &Fetcher{Endpoint: ep, Gate: g}

	if p := f.Fetch(context.Background(), "r1", "https://site.example/bin", nil); p.Status != StatusFailed {
		t.Errorf("binary: %+v", p)
	}
	if p := f.Fetch(context.Background(), "r2", "https://site.example/404", nil); p.Status != StatusFailed {
		t.Errorf("404: %+v", p)
	}
	if p := f.Fetch(context.Background(), "r3", "https://site.example/big", nil); p.Status != StatusFailed || p.Text != "" {
		t.Errorf("oversize body: status=%s len=%d", p.Status, len(p.Text))
	}
	p := f.Fetch(context.Background(), "r4", "https://site.example/utf", nil)
	if p.Status != StatusOK || len(p.Text) > maxText || len(p.Text) < maxText-10 || !p.Truncated || !utf8.ValidString(p.Text) {
		t.Fatalf("truncated utf8: status=%s len=%d truncated=%v valid=%v", p.Status, len(p.Text), p.Truncated, utf8.ValidString(p.Text))
	}
}

func TestFetchStripsUserinfoAndRejectsUnsupportedSchemes(t *testing.T) {
	ep := &fakeHopEndpoint{
		responses: map[string]*egress.FetchResponse{
			"https://site.example/page": {StatusCode: 200, ContentType: "text/plain", Body: []byte("clean")},
		},
	}
	g := &fakeGate{trusted: map[string]bool{"site.example": true}}
	f := &Fetcher{Endpoint: ep, Gate: g}

	p := f.Fetch(context.Background(), "r1", "https://user:pass@site.example/page#frag", nil)
	if p.Status != StatusOK || p.Text != "clean" {
		t.Fatalf("userinfo strip: %+v", p)
	}
	if len(ep.calls) != 1 || ep.calls[0] != "https://site.example/page" {
		t.Fatalf("userinfo leaked to endpoint: %v", ep.calls)
	}

	for _, bad := range []string{
		"ftp://example.com/",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"://bad",
		"https://",
		"http://",
		`https://evil.com\@uniswap.org/`,
		`http://evil.com\@uniswap.org/`,
		"https://unis%77ap.org/",
		"http://unis%77ap.org/",
	} {
		if p := f.Fetch(context.Background(), "bad", bad, nil); p.Status != StatusUnsupported {
			t.Errorf("%q: status = %s, want unsupported", bad, p.Status)
		}
	}
}

func TestFetchWithRealEgressEndpointRefusesLoopbackAndDeadTor(t *testing.T) {
	ep, err := egress.NewFetchEndpoint(egress.FetchEndpointConfig{Journal: noopJournal{}})
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()

	// Even if a mock gate trusts a loopback IP, real FetchEndpoint enforces PublicIP -> StatusUnreachable.
	g := &fakeGate{trusted: map[string]bool{"127.0.0.1:8443": true, "docs.example.com": true}}
	f := &Fetcher{Endpoint: ep, Gate: g}

	if p := f.Fetch(context.Background(), "loop", "https://127.0.0.1:8443/", nil); p.Status != StatusUnreachable {
		t.Fatalf("loopback https: got %+v, want unreachable", p)
	}

	// Dead Tor SOCKS5 port fails closed with StatusUnreachable.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadTor := ln.Addr().String()
	_ = ln.Close()

	torEP, err := egress.NewFetchEndpoint(egress.FetchEndpointConfig{Journal: noopJournal{}, TorSOCKS: deadTor})
	if err != nil {
		t.Fatal(err)
	}
	defer torEP.Close()

	fTor := &Fetcher{Endpoint: torEP, Gate: g}
	if p := fTor.Fetch(context.Background(), "tor", "https://docs.example.com/", nil); p.Status != StatusUnreachable {
		t.Fatalf("dead tor: got %+v, want unreachable", p)
	}
}

func TestFetchAuthorizedChecksEveryRequestBeforeEgress(t *testing.T) {
	const first = "https://example.com/docs"
	const next = "https://example.com/reference"
	ep := &fakeHopEndpoint{responses: map[string]*egress.FetchResponse{
		first: {StatusCode: 302, Redirect: &egress.RedirectResponse{Location: next}},
		next:  {StatusCode: 200, ContentType: "text/plain", Body: []byte("reference")},
	}}
	f := Fetcher{Endpoint: ep, Gate: &fakeGate{trusted: map[string]bool{"example.com": true}}}
	var approved []string
	page, err := f.FetchAuthorized(t.Context(), "[URL_1]", first, func(_ context.Context, exactURL string, _ urlgate.Verdict) (bool, error) {
		approved = append(approved, exactURL)
		return exactURL == first, nil
	})
	if err != nil || page.Status != StatusSkipped || !slices.Equal(approved, []string{first, next}) ||
		!slices.Equal(ep.calls, []string{first}) {
		t.Fatalf("page=%+v err=%v reviewed=%v sent=%v", page, err, approved, ep.calls)
	}
}
