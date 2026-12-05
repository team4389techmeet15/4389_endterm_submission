package egress

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"accesslayer/internal/core"
)

// Purpose classifies outbound traffic for egress journaling and Tor circuit isolation.
type Purpose string

const (
	PurposeModel     Purpose = "model"
	PurposeRPC       Purpose = "rpc"
	PurposeSim       Purpose = "sim"
	PurposeBroadcast Purpose = "broadcast"
	PurposeFetch     Purpose = "fetch"
	PurposeSearch    Purpose = "search"
	// PurposeDetect is loopback-only traffic to the local privacy detector helper.
	PurposeDetect Purpose = "detect"
	// PurposeBeacon is read-only traffic to a beacon chain consensus server.
	PurposeBeacon Purpose = "beacon"
	// Railgun engine traffic forwarded from the wallet bridge page (DA-52): the Proof of
	// Innocence aggregator, circuit artifact downloads, and the Railgun event indexer.
	PurposePOI      Purpose = "poi"
	PurposeArtifact Purpose = "artifact"
	PurposeIndexer  Purpose = "indexer"
	// Wallet RPC relay traffic (DA-79): requests the browser wallet sends through the app,
	// labeled apart from the app's own reads and broadcasts.
	PurposeWalletRelay          Purpose = "wallet_relay"
	PurposeWalletRelayBroadcast Purpose = "wallet_relay_broadcast"
	// PurposeAttest is GET-only traffic to the Circle Iris sandbox for CCTP attestations (DA-89).
	PurposeAttest Purpose = "attest"
	// PurposeLighter is read-only traffic to Lighter's testnet API (DA-96).
	PurposeLighter Purpose = "lighter"
	// PurposeABI is read-only traffic to the verified source service (Sourcify) for a
	// contract's verification and ABI (docs/design/contract-calls.md).
	PurposeABI Purpose = "abi"
	// PurposeDocread is the app's traffic to the document reader helper on loopback
	// (Proposal DA-140).
	PurposeDocread Purpose = "docread"
	// PurposeWalletConnect is the mobile app's WebSocket to the WalletConnect relay (DA-120).
	PurposeWalletConnect Purpose = "walletconnect"
	// PurposeParse uploads an attached document to LlamaParse on mobile (DA-121).
	PurposeParse Purpose = "parse"
)

// Valid reports whether p is one of the allowed Go egress purposes.
func (p Purpose) Valid() bool {
	switch p {
	case PurposeModel, PurposeRPC, PurposeSim, PurposeBroadcast, PurposeFetch, PurposeSearch, PurposeDetect, PurposeBeacon,
		PurposePOI, PurposeArtifact, PurposeIndexer, PurposeWalletRelay, PurposeWalletRelayBroadcast, PurposeAttest, PurposeLighter, PurposeABI,
		PurposeDocread,
		PurposeWalletConnect,
		PurposeParse:
		return true
	default:
		return false
	}
}

// Outcome classifies the terminal or in-flight state of a journaled egress attempt.
type Outcome string

const (
	OutcomeStarted  Outcome = "started"
	OutcomeOK       Outcome = "ok"
	OutcomeFailed   Outcome = "failed"
	OutcomeCanceled Outcome = "canceled"
	OutcomeTimeout  Outcome = "timeout"
)

// AttemptRecord is committed before any transport activity occurs (fail closed, DA-12).
type AttemptRecord struct {
	AttemptID        string
	Purpose          Purpose
	DestinationLabel string
	CorrelationID    core.CorrelationID
	StartedAtMs      int64
	// Scope is core.ScopeFrom of the request context. Party classes the destination.
	// RequestBytes is the body length and Summary is the content-free RequestSummary JSON
	// of the request (summary.go).
	Scope        string
	Party        Party
	RequestBytes int64
	Summary      string
}

// Journal persists sanitized pre-transport start rows and terminal outcomes.
type Journal interface {
	BeginEgressAttempt(ctx context.Context, rec AttemptRecord) error
	FinishEgressAttempt(ctx context.Context, attemptID string, outcome Outcome, completedAtMs int64) error
}

// Route declares an allowed (Method, RelativePath) pair for a ModelEndpoint.
type Route struct {
	Method string
	Path   string
}

// Response is a bounded, buffered HTTP response returned from a capability handle.
type Response struct {
	StatusCode  int
	ContentType string
	Body        []byte
	// Payment holds the response's x402 headers (DA-51).
	Payment PaymentHeaders
}

// StreamResponse carries a streaming HTTP response whose Close finalizes the egress journal row.
type StreamResponse struct {
	StatusCode  int
	ContentType string
	Body        *TrackedStream
	// Payment holds the response's x402 headers (DA-51).
	Payment PaymentHeaders
}

// TrackedStream wraps an HTTP response body, sanitizes mid-stream transport errors,
// and guarantees exactly one journal completion update.
type TrackedStream struct {
	raw       io.ReadCloser
	journal   Journal
	attemptID string
	clock     func() time.Time

	mu      sync.Mutex
	outcome Outcome
	once    sync.Once
}

func (ts *TrackedStream) Read(p []byte) (int, error) {
	n, err := ts.raw.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		ts.setOutcome(classifyError(err))
		return n, sanitizeTransportError(err)
	}
	return n, err
}

// SetOutcome overrides the terminal journal outcome recorded when Close runs (unless already closed).
func (ts *TrackedStream) SetOutcome(outcome Outcome) {
	ts.setOutcome(outcome)
}

func (ts *TrackedStream) setOutcome(outcome Outcome) {
	ts.mu.Lock()
	if ts.outcome == "" || ts.outcome == OutcomeOK {
		ts.outcome = outcome
	}
	ts.mu.Unlock()
}

// Close closes the underlying response body and commits the terminal egress_attempts outcome once.
func (ts *TrackedStream) Close() error {
	var closeErr error
	ts.once.Do(func() {
		closeErr = ts.raw.Close()
		ts.mu.Lock()
		outcome := ts.outcome
		ts.mu.Unlock()
		if outcome == "" {
			outcome = OutcomeOK
		}
		finishJournalDetached(ts.journal, ts.attemptID, outcome, ts.clock())
	})
	return closeErr
}

const (
	// DefaultMaxResponseBytes bounds buffered JSON/model/RPC responses.
	DefaultMaxResponseBytes int64 = 4 * 1024 * 1024
	// DefaultMaxRequestBytes bounds outbound request bodies.
	DefaultMaxRequestBytes int64 = 4 * 1024 * 1024
	// DefaultModelResponseHeaderTimeout gives non-streaming hosted/reasoning models headroom while callers bound total time with ctx.
	DefaultModelResponseHeaderTimeout = 120 * time.Second
	// DefaultRPCResponseHeaderTimeout bounds RPC response header latency.
	DefaultRPCResponseHeaderTimeout = 30 * time.Second
)

var (
	// ErrJournalFailed indicates pre-transport journaling failed; zero network activity occurred.
	ErrJournalFailed = errors.New("egress: pre-transport journal write failed")
	// ErrUndeclaredRoute indicates a caller attempted a method/path not declared on the capability handle.
	ErrUndeclaredRoute = errors.New("egress: undeclared route refused")
	// ErrRedirectRefused indicates the remote server returned an HTTP 3xx redirect (forbidden by DA-12).
	ErrRedirectRefused = errors.New("egress: HTTP redirect refused")
	// ErrBodyTooLarge indicates a request or response exceeded its configured byte limit.
	ErrBodyTooLarge = errors.New("egress: payload exceeds byte limit")
	// ErrCanceled indicates the caller canceled the request context.
	ErrCanceled = errors.New("egress: request canceled")
	// ErrTimeout indicates a dial, handshake, or response timeout occurred.
	ErrTimeout = errors.New("egress: request timed out")
	// ErrTLSFailed indicates TLS handshake or certificate verification failed.
	ErrTLSFailed = errors.New("egress: TLS handshake failed")
	// ErrDialFailed indicates a network connection or DNS lookup failed.
	ErrDialFailed = errors.New("egress: network connection failed")
	// ErrInvalidCredential indicates a bearer token contains unsafe control characters.
	ErrInvalidCredential = errors.New("egress: invalid credential")
)

type transportOptions struct {
	resolver                 ipResolver
	tlsConfig                *tls.Config
	allowLoopbackForTLSTests bool
	dialTimeout              time.Duration
	responseHeaderTimeout    time.Duration
	clock                    func() time.Time
	torSOCKS                 string
	purpose                  Purpose
	// walletConnectRelay admits PurposeWalletConnect, which only DialWalletConnectRelay sets.
	walletConnectRelay bool
}

func defaultTransportOptions() transportOptions {
	return transportOptions{
		resolver:              net.DefaultResolver,
		dialTimeout:           8 * time.Second,
		responseHeaderTimeout: DefaultRPCResponseHeaderTimeout,
		clock:                 time.Now,
	}
}

func newClassTransport(class DestinationClass, opts transportOptions) *http.Transport {
	dialer := &net.Dialer{
		Timeout:   opts.dialTimeout,
		KeepAlive: 30 * time.Second,
	}

	var tlsCfg *tls.Config
	if opts.tlsConfig != nil {
		tlsCfg = opts.tlsConfig.Clone()
		if tlsCfg.MinVersion < tls.VersionTLS12 {
			tlsCfg.MinVersion = tls.VersionTLS12
		}
	} else {
		tlsCfg = &tls.Config{
			MinVersion: tls.VersionTLS12,
		}
	}

	t := &http.Transport{
		// Explicitly refuse ambient HTTP_PROXY / HTTPS_PROXY / NO_PROXY environment variables (DA-12).
		Proxy:                 nil,
		TLSClientConfig:       tlsCfg,
		TLSHandshakeTimeout:   8 * time.Second,
		ResponseHeaderTimeout: opts.responseHeaderTimeout,
		IdleConnTimeout:       30 * time.Second,
		MaxIdleConns:          8,
		MaxIdleConnsPerHost:   4,
		ForceAttemptHTTP2:     true,
	}

	switch class {
	case ClassLoopbackHTTP:
		// Loopback capabilities (llama-server, local Anvil, local Helios) NEVER route through Tor.
		t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, portStr, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, ErrInvalidURL
			}
			ip, err := netip.ParseAddr(host)
			if err != nil || ip.Zone() != "" || !ip.IsLoopback() {
				return nil, ErrNonPublic
			}
			port, err := parsePort(portStr)
			if err != nil {
				return nil, ErrInvalidURL
			}
			return dialer.DialContext(ctx, network, netip.AddrPortFrom(ip.Unmap(), port).String())
		}
	case ClassPublicHTTPS:
		if opts.torSOCKS != "" {
			// Force fresh connections per request and disable HTTP/2 multiplexing so
			// pooled sockets can never cross-contaminate Tor circuits (IsolateSOCKSAuth).
			t.DisableKeepAlives = true
			t.ForceAttemptHTTP2 = false
			t.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)
			torAddr := opts.torSOCKS
			purpose := opts.purpose
			t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				if network != "tcp" && network != "tcp4" && network != "tcp6" {
					return nil, ErrDialFailed
				}
				if err := checkTorTarget(addr); err != nil {
					return nil, err
				}
				user, err := torIsolationUsername(purpose, ctx)
				if err != nil {
					return nil, err
				}
				return dialSOCKS5(ctx, dialer, torAddr, user, "x", addr)
			}
			return t
		}
		t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if opts.allowLoopbackForTLSTests {
				host, _, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, ErrInvalidURL
				}
				ip, err := netip.ParseAddr(host)
				if err == nil && ip.Zone() == "" && ip.IsLoopback() {
					return dialer.DialContext(ctx, network, addr)
				}
			}
			addrs, port, err := resolvePublic(ctx, opts.resolver, addr)
			if err != nil {
				return nil, err
			}
			var lastErr error
			for _, ip := range addrs {
				conn, dErr := dialer.DialContext(ctx, network, netip.AddrPortFrom(ip.Unmap(), port).String())
				if dErr == nil {
					return conn, nil
				}
				lastErr = dErr
			}
			return nil, lastErr
		}
	}
	return t
}

func parsePort(portStr string) (uint16, error) {
	var p uint64
	for i := 0; i < len(portStr); i++ {
		if portStr[i] < '0' || portStr[i] > '9' {
			return 0, ErrInvalidURL
		}
		p = p*10 + uint64(portStr[i]-'0')
		if p > 65535 {
			return 0, ErrInvalidURL
		}
	}
	if p == 0 {
		return 0, ErrInvalidURL
	}
	return uint16(p), nil
}

// ModelEndpointConfig configures a capability-bound ModelEndpoint handle.
type ModelEndpointConfig struct {
	BaseURL          string
	DestinationLabel string
	BearerToken      []byte
	// AuthHeaderName overrides "Authorization" (with "Bearer " prefix) when set, e.g. "x-api-key".
	AuthHeaderName        string
	ExtraHeaders          map[string]string
	AllowedRoutes         []Route
	Journal               Journal
	MaxResponseBytes      int64
	ResponseHeaderTimeout time.Duration
	TorSOCKS              string
	// ForwardsRemote is the user's mark that a loopback endpoint forwards to a remote
	// provider. Its journal rows then carry PartyForwarding.
	ForwardsRemote bool
}

// ModelEndpoint is a capability-bound outbound handle for a single model destination.
// Callers never see *http.Client, *http.Transport, raw URLs, or credentials.
type ModelEndpoint struct {
	dest             ParsedDestination
	destinationLabel string
	routes           map[Route]struct{}
	journal          Journal
	transport        *http.Transport
	maxRespBytes     int64
	clock            func() time.Time
	authHeaderName   string
	extraHeaders     map[string]string
	purpose          Purpose
	forwards         bool

	mu          sync.RWMutex
	bearerToken []byte
	closed      bool
}

// NewModelEndpoint validates cfg and returns a capability-bound ModelEndpoint.
func NewModelEndpoint(cfg ModelEndpointConfig) (*ModelEndpoint, error) {
	opts := defaultTransportOptions()
	if cfg.ResponseHeaderTimeout > 0 {
		opts.responseHeaderTimeout = cfg.ResponseHeaderTimeout
	} else {
		opts.responseHeaderTimeout = DefaultModelResponseHeaderTimeout
	}
	return newModelEndpointWithOpts(cfg, opts)
}

func newModelEndpointWithOpts(cfg ModelEndpointConfig, opts transportOptions) (*ModelEndpoint, error) {
	if cfg.Journal == nil {
		return nil, ErrJournalFailed
	}
	if err := ValidateTorSOCKSAddr(cfg.TorSOCKS); err != nil {
		return nil, err
	}
	dest, err := ValidateModelBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	if len(cfg.AllowedRoutes) == 0 {
		return nil, ErrUndeclaredRoute
	}
	for _, b := range cfg.BearerToken {
		if b < 0x20 || b == 0x7f {
			return nil, ErrInvalidCredential
		}
	}
	routes := make(map[Route]struct{}, len(cfg.AllowedRoutes))
	for _, r := range cfg.AllowedRoutes {
		method := strings.ToUpper(strings.TrimSpace(r.Method))
		if (method != http.MethodGet && method != http.MethodPost) || !strings.HasPrefix(r.Path, "/") {
			return nil, ErrUndeclaredRoute
		}
		if _, err := joinModelRoute(dest.parsed, r.Path); err != nil {
			return nil, err
		}
		routes[Route{Method: method, Path: r.Path}] = struct{}{}
	}

	label := sanitizeDestinationLabel(cfg.DestinationLabel, dest.SafeOrigin, cfg.BearerToken)
	maxResp := cfg.MaxResponseBytes
	if maxResp <= 0 {
		maxResp = DefaultMaxResponseBytes
	}

	var tokenCopy []byte
	if len(cfg.BearerToken) > 0 {
		tokenCopy = make([]byte, len(cfg.BearerToken))
		copy(tokenCopy, cfg.BearerToken)
	}

	opts.purpose = PurposeModel
	opts.torSOCKS = cfg.TorSOCKS

	var extraHeaders map[string]string
	if len(cfg.ExtraHeaders) > 0 {
		extraHeaders = make(map[string]string, len(cfg.ExtraHeaders))
		for k, v := range cfg.ExtraHeaders {
			extraHeaders[k] = v
		}
	}

	return &ModelEndpoint{
		dest:             dest,
		destinationLabel: label,
		routes:           routes,
		journal:          cfg.Journal,
		transport:        newClassTransport(dest.Class, opts),
		maxRespBytes:     maxResp,
		clock:            opts.clock,
		authHeaderName:   strings.TrimSpace(cfg.AuthHeaderName),
		extraHeaders:     extraHeaders,
		purpose:          opts.purpose,
		forwards:         cfg.ForwardsRemote,
		bearerToken:      tokenCopy,
	}, nil
}

// Class returns LoopbackHTTP or PublicHTTPS.
func (m *ModelEndpoint) Class() DestinationClass { return m.dest.Class }

// SafeOrigin returns scheme://host[:port] with no path, query, or credential.
func (m *ModelEndpoint) SafeOrigin() string { return m.dest.SafeOrigin }

// HasCredential reports whether requests on this endpoint carry a bearer credential.
func (m *ModelEndpoint) HasCredential() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.bearerToken) > 0
}

// DestinationLabel returns the sanitized label written to egress_attempts.
func (m *ModelEndpoint) DestinationLabel() string { return m.destinationLabel }

// MaxResponseBytes returns the byte limit that Do applies to a buffered response.
func (m *ModelEndpoint) MaxResponseBytes() int64 { return m.maxRespBytes }

// Close closes idle connections and zeroes any retained bearer token.
func (m *ModelEndpoint) Close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.closed = true
	clear(m.bearerToken)
	m.bearerToken = nil
	m.mu.Unlock()
	m.transport.CloseIdleConnections()
}

// Do executes one bounded non-streaming request against an allow-listed route.
func (m *ModelEndpoint) Do(ctx context.Context, method, relPath string, body []byte, accept string) (*Response, error) {
	stream, err := m.DoStream(ctx, method, relPath, body, accept)
	if err != nil {
		return nil, err
	}

	limited := io.LimitReader(stream.Body, m.maxRespBytes+1)
	data, rErr := io.ReadAll(limited)
	if rErr != nil {
		stream.Body.SetOutcome(classifyError(rErr))
		_ = stream.Body.Close()
		return nil, sanitizeTransportError(rErr)
	}
	if int64(len(data)) > m.maxRespBytes {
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

// DoStream executes one streaming request against an allow-listed route.
// The caller must Close StreamResponse.Body to record the terminal egress journal outcome.
func (m *ModelEndpoint) DoStream(ctx context.Context, method, relPath string, body []byte, accept string) (*StreamResponse, error) {
	if m == nil {
		return nil, ErrDialFailed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	method = strings.ToUpper(strings.TrimSpace(method))
	if _, ok := m.routes[Route{Method: method, Path: relPath}]; !ok {
		return nil, ErrUndeclaredRoute
	}
	if int64(len(body)) > DefaultMaxRequestBytes {
		return nil, ErrBodyTooLarge
	}
	targetURL, err := joinModelRoute(m.dest.parsed, relPath)
	if err != nil {
		return nil, err
	}

	m.mu.RLock()
	closed := m.closed
	var authHeaderName, authHeaderVal string
	if len(m.bearerToken) > 0 {
		if m.authHeaderName != "" {
			authHeaderName = m.authHeaderName
			authHeaderVal = string(m.bearerToken)
		} else {
			authHeaderName = "Authorization"
			authHeaderVal = "Bearer " + string(m.bearerToken)
		}
	}
	m.mu.RUnlock()
	if closed {
		return nil, ErrCanceled
	}

	return executeStream(ctx, executeParams{
		purpose:          m.purpose,
		destinationLabel: m.destinationLabel,
		journal:          m.journal,
		transport:        m.transport,
		clock:            m.clock,
		method:           method,
		targetURL:        targetURL,
		forwards:         m.forwards,
		body:             body,
		accept:           accept,
		authHeaderName:   authHeaderName,
		authHeader:       authHeaderVal,
		extraHeaders:     m.extraHeaders,
	})
}

// DetectorEndpoint is a capability-bound handle to the local privacy detector helper on
// a literal loopback port. It never routes through Tor and has two fixed routes.
type DetectorEndpoint struct {
	m *ModelEndpoint
}

// Detector helper routes.
const (
	DetectorChallengePath = "/v1/challenge"
	DetectorDetectPath    = "/v1/detect"
)

// NewDetectorEndpoint returns the detector handle for 127.0.0.1:port.
func NewDetectorEndpoint(port uint16, journal Journal) (*DetectorEndpoint, error) {
	if port < 1024 {
		return nil, ErrInvalidURL
	}
	opts := defaultTransportOptions()
	opts.responseHeaderTimeout = 30 * time.Second
	m, err := newModelEndpointWithOpts(ModelEndpointConfig{
		BaseURL:          "http://127.0.0.1:" + strconv.Itoa(int(port)),
		DestinationLabel: "local privacy detector",
		Journal:          journal,
		AllowedRoutes: []Route{
			{Method: http.MethodPost, Path: DetectorChallengePath},
			{Method: http.MethodPost, Path: DetectorDetectPath},
		},
	}, opts)
	if err != nil {
		return nil, err
	}
	if m.dest.Class != ClassLoopbackHTTP {
		m.Close()
		return nil, ErrNonPublic
	}
	m.purpose = PurposeDetect
	// Keep-alive usually reuses the challenged connection for the text, but Go redials if
	// it dropped, so a process that takes over the port between the two requests could
	// read that one payload. The response MAC still keeps its answer from being used.
	m.transport.MaxConnsPerHost = 1
	m.transport.ForceAttemptHTTP2 = false
	return &DetectorEndpoint{m: m}, nil
}

// Post sends one bounded JSON request to a detector route.
func (d *DetectorEndpoint) Post(ctx context.Context, relPath string, body []byte) (*Response, error) {
	return d.m.Do(ctx, http.MethodPost, relPath, body, "application/json")
}

// Close releases the connection.
func (d *DetectorEndpoint) Close() { d.m.Close() }

// RPCEndpointConfig configures a capability-bound RPCEndpoint handle.
type RPCEndpointConfig struct {
	RawURL                string
	DestinationLabel      string
	Journal               Journal
	MaxResponseBytes      int64
	ResponseHeaderTimeout time.Duration
	TorSOCKS              string
}

// RPCEndpoint is a capability-bound outbound handle for one configured Ethereum JSON-RPC endpoint.
type RPCEndpoint struct {
	dest             ParsedDestination
	destinationLabel string
	purpose          Purpose
	journal          Journal
	transport        *http.Transport
	wsTransport      *http.Transport // HTTP/1.1-only transport for RFC 6455 wss:// upgrades (Non-TOB #1)
	maxRespBytes     int64
	clock            func() time.Time

	// circuitPool is set for a PurposeRPC, PurposeSim or PurposeWalletRelay
	// endpoint routed through Tor. Each Tor circuit (isolation username) then gets its own
	// keep-alive transport, so one review's or simulation's reads reuse
	// connections on their own circuit and no connection ever carries another
	// circuit's traffic. Broadcasts never pool: each gets a fresh circuit.
	circuitPool bool
	poolOpts    transportOptions
	poolMu      sync.Mutex
	pools       map[string]*http.Transport
	poolOrder   []string

	mu     sync.RWMutex
	closed bool
}

// maxCircuitPools bounds how many per-circuit transports one endpoint keeps.
// A chain runtime runs a few simulations at most.
const maxCircuitPools = 8

// NewRPCEndpoint validates cfg and returns a capability-bound RPCEndpoint for PurposeRPC.
func NewRPCEndpoint(cfg RPCEndpointConfig) (*RPCEndpoint, error) {
	return NewRPCEndpointWithPurpose(cfg, PurposeRPC)
}

// NewRPCEndpointWithPurpose validates cfg and returns a capability-bound RPCEndpoint
// pinned to one of PurposeRPC, PurposeSim, or PurposeBroadcast.
func NewRPCEndpointWithPurpose(cfg RPCEndpointConfig, purpose Purpose) (*RPCEndpoint, error) {
	if !isAllowedRPCPurpose(purpose) {
		return nil, ErrInvalidPurpose
	}
	opts := defaultTransportOptions()
	if cfg.ResponseHeaderTimeout > 0 {
		opts.responseHeaderTimeout = cfg.ResponseHeaderTimeout
	}
	opts.purpose = purpose
	return newRPCEndpointWithOpts(cfg, opts)
}

func isAllowedRPCPurpose(p Purpose) bool {
	return p == PurposeRPC || p == PurposeSim || p == PurposeBroadcast || p == PurposePOI || p == PurposeIndexer ||
		p == PurposeWalletRelay || p == PurposeWalletRelayBroadcast
}

func newRPCEndpointWithOpts(cfg RPCEndpointConfig, opts transportOptions) (*RPCEndpoint, error) {
	if cfg.Journal == nil {
		return nil, ErrJournalFailed
	}
	if err := ValidateTorSOCKSAddr(cfg.TorSOCKS); err != nil {
		return nil, err
	}
	purpose := opts.purpose
	if purpose == "" {
		purpose = PurposeRPC
	}
	// PurposeWalletConnect reaches only the relay, through DialWalletConnectRelay.
	if !isAllowedRPCPurpose(purpose) && !(purpose == PurposeWalletConnect && opts.walletConnectRelay) {
		return nil, ErrInvalidPurpose
	}
	dest, err := ValidateRPCURL(cfg.RawURL)
	if err != nil {
		return nil, err
	}
	label := sanitizeDestinationLabel(cfg.DestinationLabel, dest.SafeOrigin, nil)
	maxResp := cfg.MaxResponseBytes
	if maxResp <= 0 {
		maxResp = DefaultMaxResponseBytes
	}
	opts.purpose = purpose
	opts.torSOCKS = cfg.TorSOCKS
	wsTransport := newClassTransport(dest.Class, opts)
	wsTransport.ForceAttemptHTTP2 = false
	wsTransport.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)
	return &RPCEndpoint{
		dest:             dest,
		destinationLabel: label,
		purpose:          purpose,
		journal:          cfg.Journal,
		transport:        newClassTransport(dest.Class, opts),
		wsTransport:      wsTransport,
		maxRespBytes:     maxResp,
		clock:            opts.clock,
		circuitPool:      (purpose == PurposeSim || purpose == PurposeRPC || purpose == PurposeWalletRelay) && cfg.TorSOCKS != "" && dest.Class == ClassPublicHTTPS,
		poolOpts:         opts,
	}, nil
}

// transportFor returns the transport for one request. Chain reads and
// simulation reads over Tor that carry a valid correlation ID share a
// keep-alive transport bound to that circuit (pending DA-12 amendment).
// Everything else uses the endpoint's transport: over Tor that one opens a
// fresh connection per request.
func (r *RPCEndpoint) transportFor(ctx context.Context) *http.Transport {
	if !r.circuitPool {
		return r.transport
	}
	// Wallet relay reads have one username per run (walletRelayRunName) and pool without
	// a correlation ID.
	if corrID := core.RefOf(ctx); r.purpose != PurposeWalletRelay && (corrID == "" || corrID.Validate() != nil) {
		return r.transport // a random username per request: nothing to reuse
	}
	user, err := torIsolationUsername(r.purpose, ctx)
	if err != nil {
		return r.transport
	}
	r.poolMu.Lock()
	defer r.poolMu.Unlock()
	if t, ok := r.pools[user]; ok {
		return t
	}
	if r.pools == nil {
		r.pools = make(map[string]*http.Transport)
	}
	if len(r.poolOrder) >= maxCircuitPools {
		oldest := r.poolOrder[0]
		r.poolOrder = r.poolOrder[1:]
		r.pools[oldest].CloseIdleConnections()
		delete(r.pools, oldest)
	}
	t := newCircuitTransport(r.poolOpts, user)
	r.pools[user] = t
	r.poolOrder = append(r.poolOrder, user)
	return t
}

// newCircuitTransport builds a keep-alive Tor transport pinned to one
// isolation username. Every dial re-derives the username from the request
// context and refuses a mismatch, so a pooled connection can only ever carry
// requests of its own circuit. HTTP/2 stays off, as for all Tor traffic.
func newCircuitTransport(opts transportOptions, user string) *http.Transport {
	t := newClassTransport(ClassPublicHTTPS, opts)
	t.DisableKeepAlives = false
	t.MaxIdleConns = 16
	t.MaxIdleConnsPerHost = 16
	dial := t.DialContext
	purpose := opts.purpose
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		got, err := torIsolationUsername(purpose, ctx)
		if err != nil || got != user {
			return nil, ErrDialFailed
		}
		return dial(ctx, network, addr)
	}
	return t
}

// Class returns LoopbackHTTP or PublicHTTPS.
func (r *RPCEndpoint) Class() DestinationClass { return r.dest.Class }

// SafeOrigin returns scheme://host[:port] with path and query credentials stripped.
func (r *RPCEndpoint) SafeOrigin() string { return r.dest.SafeOrigin }

// DestinationLabel returns the sanitized label written to egress_attempts.
func (r *RPCEndpoint) DestinationLabel() string { return r.destinationLabel }

// Purpose returns the capability-bound egress purpose (rpc, sim, or broadcast).
func (r *RPCEndpoint) Purpose() Purpose {
	if r == nil || r.purpose == "" {
		return PurposeRPC
	}
	return r.purpose
}

// Close marks the endpoint closed and closes idle transport connections.
func (r *RPCEndpoint) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	if r.transport != nil {
		r.transport.CloseIdleConnections()
	}
	if r.wsTransport != nil {
		r.wsTransport.CloseIdleConnections()
	}
	r.poolMu.Lock()
	for _, t := range r.pools {
		t.CloseIdleConnections()
	}
	r.pools, r.poolOrder = nil, nil
	r.poolMu.Unlock()
}

// PostJSON sends one JSON-RPC POST request directly to the configured RPC endpoint.
func (r *RPCEndpoint) PostJSON(ctx context.Context, body []byte) (*Response, error) {
	if r == nil {
		return nil, ErrDialFailed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.RLock()
	closed := r.closed
	r.mu.RUnlock()
	if closed {
		return nil, ErrCanceled
	}
	if int64(len(body)) > DefaultMaxRequestBytes {
		return nil, ErrBodyTooLarge
	}

	stream, err := executeStream(ctx, executeParams{
		purpose:          r.Purpose(),
		destinationLabel: r.destinationLabel,
		journal:          r.journal,
		transport:        r.transportFor(ctx),
		clock:            r.clock,
		method:           http.MethodPost,
		targetURL:        r.dest.parsed,
		body:             body,
		accept:           "application/json",
	})
	if err != nil {
		return nil, err
	}

	limited := io.LimitReader(stream.Body, r.maxRespBytes+1)
	data, rErr := io.ReadAll(limited)
	if rErr != nil {
		stream.Body.SetOutcome(classifyError(rErr))
		_ = stream.Body.Close()
		return nil, sanitizeTransportError(rErr)
	}
	if int64(len(data)) > r.maxRespBytes {
		stream.Body.SetOutcome(OutcomeFailed)
		_ = stream.Body.Close()
		return nil, ErrBodyTooLarge
	}
	_ = stream.Body.Close()
	return &Response{
		StatusCode:  stream.StatusCode,
		ContentType: stream.ContentType,
		Body:        data,
	}, nil
}

type executeParams struct {
	purpose          Purpose
	destinationLabel string
	journal          Journal
	transport        *http.Transport
	clock            func() time.Time
	method           string
	targetURL        *url.URL
	forwards         bool
	body             []byte
	accept           string
	authHeaderName   string
	authHeader       string
	extraHeaders     map[string]string
}

func executeStream(ctx context.Context, p executeParams) (*StreamResponse, error) {
	if p.journal == nil {
		return nil, ErrJournalFailed
	}
	if !p.purpose.Valid() {
		return nil, ErrInvalidPurpose
	}
	if err := ctx.Err(); err != nil {
		return nil, sanitizeTransportError(err)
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
	reqCtx := core.WithRef(ctx, corrID)

	nowFn := p.clock
	if nowFn == nil {
		nowFn = time.Now
	}

	// Commit pre-transport start row BEFORE handing the request to http.Transport (DA-12).
	// If this write fails, zero network activity occurs.
	if err := p.journal.BeginEgressAttempt(ctx, AttemptRecord{
		AttemptID:        attemptID,
		Purpose:          p.purpose,
		DestinationLabel: p.destinationLabel,
		CorrelationID:    corrID,
		StartedAtMs:      nowFn().UnixMilli(),
		Scope:            core.ScopeFrom(ctx),
		Party:            partyOfMarked(p.targetURL, p.forwards),
		RequestBytes:     int64(len(p.body)),
		Summary:          summarizeRequestIn(ctx, p.purpose, p.targetURL, p.body),
	}); err != nil {
		return nil, ErrJournalFailed
	}

	var bodyReader io.Reader
	if len(p.body) > 0 {
		bodyReader = bytes.NewReader(p.body)
	}
	req, err := http.NewRequestWithContext(reqCtx, p.method, p.targetURL.String(), bodyReader)
	if err != nil {
		finishJournalDetached(p.journal, attemptID, OutcomeFailed, nowFn())
		return nil, ErrInvalidURL
	}
	// Disable GetBody so http.Transport never automatically replays request bodies (DA-12).
	req.GetBody = nil
	if len(p.body) > 0 {
		req.ContentLength = int64(len(p.body))
		req.Header.Set("Content-Type", "application/json")
	}
	if p.accept != "" {
		req.Header.Set("Accept", p.accept)
	}
	if p.authHeader != "" {
		hdr := p.authHeaderName
		if hdr == "" {
			hdr = "Authorization"
		}
		req.Header.Set(hdr, p.authHeader)
	}
	for k, v := range p.extraHeaders {
		req.Header.Set(k, v)
	}
	// No User-Agent is set, so Go's default applies: a value that names this app would
	// mark its users to every destination, also over Tor (DA-30).
	// RoundTrip handles one response without following redirects.
	resp, headers, err := roundTripWithPayment(ctx, p.purpose, p.transport, req)
	if err != nil {
		finishJournalDetached(p.journal, attemptID, classifyError(err), nowFn())
		return nil, sanitizeTransportError(err)
	}
	// Refuse all HTTP 3xx redirects explicitly (DA-12).
	if resp.StatusCode >= 300 && resp.StatusCode <= 399 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		finishJournalDetached(p.journal, attemptID, OutcomeFailed, nowFn())
		return nil, ErrRedirectRefused
	}

	return &StreamResponse{
		StatusCode:  resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type"),
		Payment:     headers,
		Body: &TrackedStream{
			raw:       resp.Body,
			journal:   p.journal,
			attemptID: attemptID,
			clock:     nowFn,
		},
	}, nil
}

func finishJournalDetached(journal Journal, attemptID string, outcome Outcome, now time.Time) {
	if journal == nil || attemptID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = journal.FinishEgressAttempt(ctx, attemptID, outcome, now.UnixMilli())
}

func newAttemptID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// sanitizeDestinationLabel guarantees egress_attempts.destination_label never persists
// raw path-keyed URLs, queries, fragments, userinfo, control chars, or configured credentials.
func sanitizeDestinationLabel(label, fallbackOrigin string, secretToken []byte) string {
	clean := strings.TrimSpace(label)
	if clean == "" || len(clean) > 256 {
		return fallbackOrigin
	}
	for i := 0; i < len(clean); i++ {
		c := clean[i]
		if c < 0x20 || c == 0x7f || c == '?' || c == '#' || c == '@' {
			return fallbackOrigin
		}
	}
	if len(secretToken) > 0 && strings.Contains(clean, string(secretToken)) {
		return fallbackOrigin
	}
	if strings.Contains(clean, "://") {
		for _, tok := range strings.Fields(clean) {
			if !strings.Contains(tok, "://") {
				continue
			}
			u, err := url.Parse(tok)
			if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
				return fallbackOrigin
			}
			if u.Path != "" && u.Path != "/" {
				return fallbackOrigin
			}
		}
	}
	return clean
}

func classifyError(err error) Outcome {
	if err == nil {
		return OutcomeOK
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, ErrCanceled) {
		return OutcomeCanceled
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrTimeout) {
		return OutcomeTimeout
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return OutcomeTimeout
	}
	return OutcomeFailed
}

// sanitizeTransportError strips raw URLs, credentials, query strings, and upstream bodies (DA-12).
// It is idempotent when called on already-sanitized egress sentinel errors.
func sanitizeTransportError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, ErrTorDown):
		return ErrTorDown
	case errors.Is(err, ErrInvalidTorSOCKS):
		return ErrInvalidTorSOCKS
	case errors.Is(err, ErrInvalidPurpose):
		return ErrInvalidPurpose
	case errors.Is(err, ErrNonPublic):
		return ErrNonPublic
	case errors.Is(err, ErrRedirectRefused):
		return ErrRedirectRefused
	case errors.Is(err, ErrBodyTooLarge):
		return ErrBodyTooLarge
	case errors.Is(err, ErrUndeclaredRoute):
		return ErrUndeclaredRoute
	case errors.Is(err, ErrJournalFailed):
		return ErrJournalFailed
	case errors.Is(err, ErrInvalidURL):
		return ErrInvalidURL
	case errors.Is(err, ErrInvalidCredential):
		return ErrInvalidCredential
	case errors.Is(err, ErrCanceled), errors.Is(err, context.Canceled):
		return ErrCanceled
	case errors.Is(err, ErrTimeout), errors.Is(err, context.DeadlineExceeded):
		return ErrTimeout
	case errors.Is(err, ErrTLSFailed):
		return ErrTLSFailed
	case errors.Is(err, ErrDialFailed):
		return ErrDialFailed
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return ErrTimeout
	}
	var tlsRecordErr tls.RecordHeaderError
	var tlsAlertErr tls.AlertError
	if errors.As(err, &tlsRecordErr) || errors.As(err, &tlsAlertErr) ||
		strings.Contains(strings.ToLower(err.Error()), "x509:") ||
		strings.Contains(strings.ToLower(err.Error()), "tls:") {
		return ErrTLSFailed
	}
	return fmt.Errorf("%w", ErrDialFailed)
}
