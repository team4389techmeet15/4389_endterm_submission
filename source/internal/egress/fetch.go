package egress

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"accesslayer/internal/core"
)

const (
	// DefaultMaxFetchBytes bounds web page response bodies (2 MiB).
	DefaultMaxFetchBytes int64 = 2 << 20
	// DefaultFetchTimeout bounds a single web fetch hop (header and body read).
	DefaultFetchTimeout = 10 * time.Second
	// DefaultMaxSearchBytes bounds SearXNG JSON response bodies (1 MiB).
	DefaultMaxSearchBytes int64 = 1 << 20
	// DefaultSearchTimeout bounds a single search request.
	DefaultSearchTimeout = 10 * time.Second
	// DefaultFetchAccept is the Accept header sent on web page fetches.
	DefaultFetchAccept = "text/html, text/plain, text/markdown"
	// maxSearchQueryBytes bounds raw search queries dispatched by SearchEndpoint.
	maxSearchQueryBytes = 200
)

// ErrInvalidQuery indicates a search query failed basic bounds or syntax validation.
var ErrInvalidQuery = errors.New("egress: invalid search query")

// RedirectResponse describes an HTTP 3xx redirect returned by an upstream server.
// FetchEndpoint never follows redirects automatically; callers must gate Location
// and explicitly open a fresh FetchEndpoint hop.
type RedirectResponse struct {
	StatusCode int
	Location   string
}

// FetchResponse holds the bounded result of one FetchEndpoint HTTP hop.
// When Redirect is non-nil, the upstream returned a 3xx status and Body is empty.
type FetchResponse struct {
	StatusCode  int
	ContentType string
	Body        []byte
	Redirect    *RedirectResponse
	// Payment holds the response's x402 headers (DA-51).
	Payment PaymentHeaders
}

// ValidateFetchURL validates a web fetch hop URL under DA-12:
// strict HTTPS-only (no plain HTTP), rejects userinfo, control chars, backslashes
// in authority, non-public IP literals, non-canonical numeric literals, local-only
// hostnames, single-label names, and .onion addresses. Fragments are stripped.
func ValidateFetchURL(raw string) (ParsedDestination, error) {
	return validateFetchURL(raw, false)
}

func validateFetchURL(raw string, allowLoopbackForTLSTests bool) (ParsedDestination, error) {
	if raw == "" || len(raw) > 2048 {
		return ParsedDestination{}, ErrInvalidURL
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] == 0x7f {
			return ParsedDestination{}, ErrInvalidURL
		}
	}

	schemeSep := strings.Index(raw, "://")
	if schemeSep <= 0 {
		return ParsedDestination{}, ErrInvalidURL
	}
	afterScheme := raw[schemeSep+3:]
	authEnd := strings.IndexAny(afterScheme, "/?#")
	rawAuthority := afterScheme
	if authEnd >= 0 {
		rawAuthority = afterScheme[:authEnd]
	}
	if strings.Contains(rawAuthority, `\`) {
		return ParsedDestination{}, ErrInvalidURL
	}

	u, err := url.Parse(raw)
	if err != nil {
		return ParsedDestination{}, ErrInvalidURL
	}
	if u.User != nil {
		return ParsedDestination{}, ErrInvalidURL
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" {
		return ParsedDestination{}, ErrInvalidURL
	}

	hostname := u.Hostname()
	if hostname == "" || len(hostname) > 255 || hasControlOrSpace(hostname) || strings.Contains(hostname, `\`) {
		return ParsedDestination{}, ErrInvalidURL
	}

	portStr := u.Port()
	effectivePort := "443"
	if portStr != "" {
		p, pErr := parsePort(portStr)
		if pErr != nil {
			return ParsedDestination{}, ErrInvalidURL
		}
		portStr = strconv.FormatUint(uint64(p), 10)
		effectivePort = portStr
	}

	dialAddr := net.JoinHostPort(hostname, effectivePort)
	if allowLoopbackForTLSTests {
		if ip, parseErr := netip.ParseAddr(hostname); parseErr == nil {
			if ip.Zone() != "" || (!ip.IsLoopback() && !PublicIP(ip)) {
				return ParsedDestination{}, ErrNonPublic
			}
		} else if err := checkTorTarget(dialAddr); err != nil {
			return ParsedDestination{}, err
		}
	} else {
		if err := checkTorTarget(dialAddr); err != nil {
			return ParsedDestination{}, err
		}
	}

	normHost := strings.ToLower(hostname)
	if ip, parseErr := netip.ParseAddr(hostname); parseErr == nil {
		normHost = ip.Unmap().String()
	}
	hostPort := normHost
	if strings.Contains(normHost, ":") {
		hostPort = "[" + normHost + "]"
	}
	if portStr != "" && portStr != "443" {
		hostPort = net.JoinHostPort(normHost, portStr)
	}

	safeOrigin := "https://" + hostPort

	cleanURL := *u
	cleanURL.Scheme = "https"
	cleanURL.User = nil
	cleanURL.Host = hostPort
	cleanURL.Fragment = ""

	return ParsedDestination{
		Class:        ClassPublicHTTPS,
		SafeOrigin:   safeOrigin,
		CanonicalURL: cleanURL.String(),
		parsed:       &cleanURL,
	}, nil
}

// ValidateSearchBaseURL validates a configured SearXNG base URL under DA-12:
// permits literal loopback HTTP (127.0.0.1 / [::1]) or public HTTPS (refusing
// userinfo, queries, fragments, control chars, non-public IP literals, local
// hostnames, and .onion addresses).
func ValidateSearchBaseURL(raw string) (ParsedDestination, error) {
	if strings.Contains(raw, `\`) {
		return ParsedDestination{}, ErrInvalidURL
	}
	dest, err := parseDestinationURL(raw, false)
	if err != nil {
		return ParsedDestination{}, err
	}
	if dest.Class == ClassPublicHTTPS {
		hostname := dest.parsed.Hostname()
		port := dest.parsed.Port()
		if port == "" {
			port = "443"
		}
		if err := checkTorTarget(net.JoinHostPort(hostname, port)); err != nil {
			return ParsedDestination{}, err
		}
	}
	return dest, nil
}

// FetchEndpointConfig configures a capability-bound FetchEndpoint handle for PurposeFetch.
type FetchEndpointConfig struct {
	// Purpose is PurposeFetch (the default) or PurposeArtifact for Railgun circuit
	// downloads (DA-52).
	Purpose               Purpose
	Journal               Journal
	MaxResponseBytes      int64
	ResponseHeaderTimeout time.Duration
	RequestTimeout        time.Duration
	TorSOCKS              string
}

// FetchEndpoint is a capability-bound outbound handle for public HTTPS web page
// fetches (PurposeFetch). It enforces HTTPS-only TLS >= 1.2, rejects userinfo and
// private/local/.onion destinations, commits a pre-transport egress_attempts row
// per HTTP hop, routes through Tor with fetch-<corrID> isolation when configured,
// and never follows HTTP redirects automatically.
type FetchEndpoint struct {
	purpose                  Purpose
	journal                  Journal
	transport                *http.Transport
	maxRespBytes             int64
	requestTimeout           time.Duration
	clock                    func() time.Time
	torSOCKS                 string
	allowLoopbackForTLSTests bool

	mu     sync.RWMutex
	closed bool
}

// NewFetchEndpoint validates cfg and returns a capability-bound FetchEndpoint.
func NewFetchEndpoint(cfg FetchEndpointConfig) (*FetchEndpoint, error) {
	opts := defaultTransportOptions()
	if cfg.ResponseHeaderTimeout > 0 {
		opts.responseHeaderTimeout = cfg.ResponseHeaderTimeout
	} else {
		opts.responseHeaderTimeout = DefaultFetchTimeout
	}
	return newFetchEndpointWithOpts(cfg, opts)
}

func newFetchEndpointWithOpts(cfg FetchEndpointConfig, opts transportOptions) (*FetchEndpoint, error) {
	if cfg.Journal == nil {
		return nil, ErrJournalFailed
	}
	if err := ValidateTorSOCKSAddr(cfg.TorSOCKS); err != nil {
		return nil, err
	}
	maxResp := cfg.MaxResponseBytes
	if maxResp <= 0 {
		maxResp = DefaultMaxFetchBytes
	}
	reqTimeout := cfg.RequestTimeout
	if reqTimeout <= 0 {
		reqTimeout = DefaultFetchTimeout
	}
	purpose := cfg.Purpose
	switch {
	case purpose == "" && opts.purpose == PurposeAttest:
		// Only NewAttestEndpoint presets this purpose; a config cannot ask for it.
		purpose = PurposeAttest
	case purpose == "":
		purpose = PurposeFetch
	case purpose == PurposeFetch || purpose == PurposeArtifact:
	default:
		return nil, ErrInvalidPurpose
	}
	opts.purpose = purpose
	opts.torSOCKS = cfg.TorSOCKS
	return &FetchEndpoint{
		purpose:                  purpose,
		journal:                  cfg.Journal,
		transport:                newClassTransport(ClassPublicHTTPS, opts),
		maxRespBytes:             maxResp,
		requestTimeout:           reqTimeout,
		clock:                    opts.clock,
		torSOCKS:                 cfg.TorSOCKS,
		allowLoopbackForTLSTests: opts.allowLoopbackForTLSTests,
	}, nil
}

// NewAttestEndpoint returns a fixed-host, GET-only Circle Iris sandbox
// capability. Callers cannot use it for arbitrary web fetching.
func NewAttestEndpoint(cfg FetchEndpointConfig) (*FetchEndpoint, error) {
	opts := defaultTransportOptions()
	opts.responseHeaderTimeout = DefaultFetchTimeout
	opts.purpose = PurposeAttest
	return newFetchEndpointWithOpts(cfg, opts)
}

// TorEnabled reports whether this FetchEndpoint routes through Tor SOCKS5.
func (f *FetchEndpoint) TorEnabled() bool { return f != nil && f.torSOCKS != "" }

// Close marks the endpoint closed and closes idle transport connections.
func (f *FetchEndpoint) Close() {
	if f == nil {
		return
	}
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	if f.transport != nil {
		f.transport.CloseIdleConnections()
	}
}

// Get executes a single bounded HTTPS GET hop for rawURL with zero automatic
// redirects, zero cookies, and zero Referer header. If the server responds with
// 3xx, Get returns a FetchResponse with Redirect populated and Body nil.
func (f *FetchEndpoint) Get(ctx context.Context, rawURL string) (*FetchResponse, error) {
	if f == nil {
		return nil, ErrDialFailed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	f.mu.RLock()
	closed := f.closed
	f.mu.RUnlock()
	if closed {
		return nil, ErrCanceled
	}
	if err := ctx.Err(); err != nil {
		return nil, sanitizeTransportError(err)
	}

	dest, err := validateFetchURL(rawURL, f.allowLoopbackForTLSTests)
	if err != nil {
		return nil, err
	}
	if f.purpose == PurposeAttest && (dest.parsed.Hostname() != "iris-api-sandbox.circle.com" || (!strings.HasPrefix(dest.parsed.Path, "/v2/burn/USDC/fees/") && !strings.HasPrefix(dest.parsed.Path, "/v2/messages/"))) {
		return nil, ErrUndeclaredRoute
	}

	attemptID, err := newAttemptID()
	if err != nil {
		return nil, ErrJournalFailed
	}
	corrID := core.RefOf(ctx)
	if corrID == "" || corrID.Validate() != nil {
		corrID, err = core.NewCorrelationID()
		if err != nil {
			return nil, ErrJournalFailed
		}
	}

	hopCtx, cancel := context.WithTimeout(core.WithRef(ctx, corrID), f.requestTimeout)
	defer cancel()

	nowFn := f.clock
	if nowFn == nil {
		nowFn = time.Now
	}

	// Commit pre-transport start row BEFORE handing the request to http.Transport (DA-12).
	if err := f.journal.BeginEgressAttempt(ctx, AttemptRecord{
		AttemptID:        attemptID,
		Purpose:          f.purpose,
		DestinationLabel: dest.SafeOrigin,
		CorrelationID:    corrID,
		StartedAtMs:      nowFn().UnixMilli(),
		Scope:            core.ScopeFrom(ctx),
		Party:            partyOf(dest.parsed),
		Summary:          summarizeRequest(PurposeFetch, dest.parsed, nil),
	}); err != nil {
		return nil, ErrJournalFailed
	}

	req, err := http.NewRequestWithContext(hopCtx, http.MethodGet, dest.parsed.String(), nil)
	if err != nil {
		finishJournalDetached(f.journal, attemptID, OutcomeFailed, nowFn())
		return nil, ErrInvalidURL
	}
	req.GetBody = nil
	req.Header.Set("Accept", DefaultFetchAccept)
	// No User-Agent is set, so Go's default applies: a value that names this app would
	// mark its users to every destination, also over Tor (DA-30).
	resp, headers, err := roundTripWithPayment(ctx, f.purpose, f.transport, req)
	if err != nil {
		finishJournalDetached(f.journal, attemptID, classifyError(err), nowFn())
		return nil, sanitizeTransportError(err)
	}
	defer resp.Body.Close()

	// Zero automatic redirects: return a structured RedirectResponse with Location
	// sanitized and resolved against the hop URL so the caller can gate it.
	if resp.StatusCode >= 300 && resp.StatusCode <= 399 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		loc, locErr := sanitizeRedirectLocation(dest.parsed, resp.Header.Get("Location"))
		if locErr != nil {
			finishJournalDetached(f.journal, attemptID, OutcomeFailed, nowFn())
			return nil, ErrRedirectRefused
		}
		finishJournalDetached(f.journal, attemptID, OutcomeOK, nowFn())
		return &FetchResponse{
			StatusCode:  resp.StatusCode,
			ContentType: resp.Header.Get("Content-Type"),
			Redirect: &RedirectResponse{
				StatusCode: resp.StatusCode,
				Location:   loc,
			},
		}, nil
	}

	limited := io.LimitReader(resp.Body, f.maxRespBytes+1)
	data, rErr := io.ReadAll(limited)
	if rErr != nil {
		finishJournalDetached(f.journal, attemptID, classifyError(rErr), nowFn())
		return nil, sanitizeTransportError(rErr)
	}
	if int64(len(data)) > f.maxRespBytes {
		finishJournalDetached(f.journal, attemptID, OutcomeFailed, nowFn())
		return nil, ErrBodyTooLarge
	}

	finishJournalDetached(f.journal, attemptID, OutcomeOK, nowFn())
	return &FetchResponse{
		StatusCode:  resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type"),
		Body:        data,
		Payment:     headers,
	}, nil
}

func sanitizeRedirectLocation(base *url.URL, rawLoc string) (string, error) {
	for i := 0; i < len(rawLoc); i++ {
		if rawLoc[i] < 0x20 || rawLoc[i] == 0x7f {
			return "", ErrInvalidURL
		}
	}
	loc := strings.Trim(rawLoc, " ")
	if loc == "" || len(loc) > 2048 || strings.Contains(loc, `\`) {
		return "", ErrInvalidURL
	}
	ref, err := url.Parse(loc)
	if err != nil {
		return "", ErrInvalidURL
	}
	resolved := base.ResolveReference(ref)
	resolved.Scheme = strings.ToLower(resolved.Scheme)
	resolved.User = nil
	resolved.Fragment = ""
	out := resolved.String()
	if len(out) > 2048 {
		return "", ErrInvalidURL
	}
	return out, nil
}

// SearchEndpointConfig configures a capability-bound SearchEndpoint handle for PurposeSearch.
type SearchEndpointConfig struct {
	BaseURL               string
	DestinationLabel      string
	Journal               Journal
	MaxResponseBytes      int64
	ResponseHeaderTimeout time.Duration
	RequestTimeout        time.Duration
	TorSOCKS              string
}

// SearchEndpoint is a capability-bound outbound handle for a configured SearXNG
// search endpoint (ClassLoopbackHTTP for local SearXNG or ClassPublicHTTPS for
// remote HTTPS SearXNG, with Tor search-<corrID> isolation when remote and Tor
// is enabled, zero redirects, and pre-transport egress_attempts journaling).
type SearchEndpoint struct {
	dest             ParsedDestination
	destinationLabel string
	journal          Journal
	transport        *http.Transport
	maxRespBytes     int64
	requestTimeout   time.Duration
	clock            func() time.Time
	torSOCKS         string

	mu     sync.RWMutex
	closed bool
}

// NewSearchEndpoint validates cfg and returns a capability-bound SearchEndpoint.
func NewSearchEndpoint(cfg SearchEndpointConfig) (*SearchEndpoint, error) {
	opts := defaultTransportOptions()
	if cfg.ResponseHeaderTimeout > 0 {
		opts.responseHeaderTimeout = cfg.ResponseHeaderTimeout
	} else {
		opts.responseHeaderTimeout = DefaultSearchTimeout
	}
	return newSearchEndpointWithOpts(cfg, opts)
}

func newSearchEndpointWithOpts(cfg SearchEndpointConfig, opts transportOptions) (*SearchEndpoint, error) {
	if cfg.Journal == nil {
		return nil, ErrJournalFailed
	}
	if err := ValidateTorSOCKSAddr(cfg.TorSOCKS); err != nil {
		return nil, err
	}
	dest, err := ValidateSearchBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	label := sanitizeDestinationLabel(cfg.DestinationLabel, dest.SafeOrigin, nil)
	maxResp := cfg.MaxResponseBytes
	if maxResp <= 0 {
		maxResp = DefaultMaxSearchBytes
	}
	reqTimeout := cfg.RequestTimeout
	if reqTimeout <= 0 {
		reqTimeout = DefaultSearchTimeout
	}
	opts.purpose = PurposeSearch
	opts.torSOCKS = cfg.TorSOCKS
	return &SearchEndpoint{
		dest:             dest,
		destinationLabel: label,
		journal:          cfg.Journal,
		transport:        newClassTransport(dest.Class, opts),
		maxRespBytes:     maxResp,
		requestTimeout:   reqTimeout,
		clock:            opts.clock,
		torSOCKS:         cfg.TorSOCKS,
	}, nil
}

// Class returns LoopbackHTTP or PublicHTTPS.
func (s *SearchEndpoint) Class() DestinationClass { return s.dest.Class }

// SafeOrigin returns scheme://host[:port] with no path, query, or credential.
func (s *SearchEndpoint) SafeOrigin() string { return s.dest.SafeOrigin }

// DestinationLabel returns the sanitized label written to egress_attempts.
func (s *SearchEndpoint) DestinationLabel() string { return s.destinationLabel }

// TorEnabled reports whether this SearchEndpoint routes remote HTTPS traffic through Tor.
func (s *SearchEndpoint) TorEnabled() bool {
	return s != nil && s.dest.Class == ClassPublicHTTPS && s.torSOCKS != ""
}

// Close marks the endpoint closed and closes idle transport connections.
func (s *SearchEndpoint) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	if s.transport != nil {
		s.transport.CloseIdleConnections()
	}
}

// SearchJSON issues a single bounded GET <base>/search?format=json&q=<query>
// request with zero redirects, pre-transport journaling, and sanitized errors
// that never echo the query.
func (s *SearchEndpoint) SearchJSON(ctx context.Context, query string) (*Response, error) {
	if s == nil {
		return nil, ErrDialFailed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	if closed {
		return nil, ErrCanceled
	}
	if !validSearchQueryBasic(query) {
		return nil, ErrInvalidQuery
	}

	target := *s.dest.parsed
	target.Path = strings.TrimRight(target.Path, "/") + "/search"
	target.RawPath = ""
	q := url.Values{}
	q.Set("q", query)
	q.Set("format", "json")
	target.RawQuery = q.Encode()
	target.Fragment = ""

	reqCtx, cancel := context.WithTimeout(ctx, s.requestTimeout)
	defer cancel()

	stream, err := executeStream(reqCtx, executeParams{
		purpose:          PurposeSearch,
		destinationLabel: s.destinationLabel,
		journal:          s.journal,
		transport:        s.transport,
		clock:            s.clock,
		method:           http.MethodGet,
		targetURL:        &target,
		accept:           "application/json",
	})
	if err != nil {
		return nil, err
	}

	limited := io.LimitReader(stream.Body, s.maxRespBytes+1)
	data, rErr := io.ReadAll(limited)
	if rErr != nil {
		stream.Body.SetOutcome(classifyError(rErr))
		_ = stream.Body.Close()
		return nil, sanitizeTransportError(rErr)
	}
	if int64(len(data)) > s.maxRespBytes {
		stream.Body.SetOutcome(OutcomeFailed)
		_ = stream.Body.Close()
		return nil, ErrBodyTooLarge
	}
	_ = stream.Body.Close()
	return &Response{
		StatusCode:  stream.StatusCode,
		ContentType: stream.ContentType,
		Body:        data,
		Payment:     stream.Payment,
	}, nil
}

func validSearchQueryBasic(q string) bool {
	if q == "" || len(q) > maxSearchQueryBytes || !utf8.ValidString(q) {
		return false
	}
	if strings.TrimSpace(q) == "" {
		return false
	}
	for _, r := range q {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return false
		}
	}
	return true
}
