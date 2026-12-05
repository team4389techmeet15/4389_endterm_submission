package egress

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// LighterTestnetOrigin is the only host a LighterEndpoint reaches: Lighter's testnet API,
// which settles on Sepolia (DA-96). The mainnet host is never a destination.
const LighterTestnetOrigin = "https://api.testnet.lighter.xyz"

// The public Lighter reads a LighterEndpoint may send (DA-96).
const (
	lighterL1InfoPath     = "/api/v1/layer1BasicInfo"
	lighterMarketsPath    = "/api/v1/orderBookDetails"
	lighterAccountPath    = "/api/v1/account"
	lighterAccountByOwner = "by=l1_address&value="
)

// LighterPathAllowed reports whether relPath is a read the Lighter allow-list permits:
// the L1 contract list, the market details, or one account by a 0x-prefixed 20-byte
// owner address.
func LighterPathAllowed(relPath string) bool {
	path, query, hasQuery := strings.Cut(relPath, "?")
	switch path {
	case lighterL1InfoPath, lighterMarketsPath:
		return !hasQuery
	case lighterAccountPath:
		addr, ok := strings.CutPrefix(query, lighterAccountByOwner)
		return ok && isHexAddress(addr)
	}
	return false
}

func isHexAddress(s string) bool {
	hex, ok := strings.CutPrefix(s, "0x")
	if !ok || len(hex) != 40 {
		return false
	}
	for i := 0; i < len(hex); i++ {
		c := hex[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

// LighterEndpointConfig configures a LighterEndpoint.
type LighterEndpointConfig struct {
	Journal  Journal
	TorSOCKS string
}

// LighterEndpoint is a GET-only handle for Lighter's testnet API (PurposeLighter). It
// reaches LighterTestnetOrigin only, checks each dialed address with PublicIP, routes
// through Tor when configured, commits a journal row before each request, and never
// follows redirects. It sends only the reads that LighterPathAllowed permits.
type LighterEndpoint struct {
	base      *url.URL
	journal   Journal
	transport *http.Transport
	clock     func() time.Time

	mu     sync.RWMutex
	closed bool
}

// NewLighterEndpoint returns a LighterEndpoint for the testnet origin.
func NewLighterEndpoint(cfg LighterEndpointConfig) (*LighterEndpoint, error) {
	return newLighterEndpointWithOpts(LighterTestnetOrigin, cfg, defaultTransportOptions())
}

func newLighterEndpointWithOpts(origin string, cfg LighterEndpointConfig, opts transportOptions) (*LighterEndpoint, error) {
	if cfg.Journal == nil {
		return nil, ErrJournalFailed
	}
	if err := ValidateTorSOCKSAddr(cfg.TorSOCKS); err != nil {
		return nil, err
	}
	dest, err := validateFetchURL(origin, opts.allowLoopbackForTLSTests)
	if err != nil {
		return nil, err
	}
	base := *dest.parsed
	base.Path, base.RawPath, base.RawQuery = "", "", ""
	opts.purpose = PurposeLighter
	opts.torSOCKS = cfg.TorSOCKS
	return &LighterEndpoint{
		base:      &base,
		journal:   cfg.Journal,
		transport: newClassTransport(ClassPublicHTTPS, opts),
		clock:     opts.clock,
	}, nil
}

// Close marks the endpoint closed and closes idle transport connections.
func (l *LighterEndpoint) Close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
	l.transport.CloseIdleConnections()
}

// Get sends one bounded GET for relPath, which must pass LighterPathAllowed. A refused
// path returns ErrUndeclaredRoute before any journal row or network activity.
func (l *LighterEndpoint) Get(ctx context.Context, relPath string) (*Response, error) {
	if l == nil {
		return nil, ErrDialFailed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !LighterPathAllowed(relPath) {
		return nil, ErrUndeclaredRoute
	}
	l.mu.RLock()
	closed := l.closed
	l.mu.RUnlock()
	if closed {
		return nil, ErrCanceled
	}
	path, query, _ := strings.Cut(relPath, "?")
	target := *l.base
	target.Path = path
	target.RawQuery = query
	stream, err := executeStream(ctx, executeParams{
		purpose:          PurposeLighter,
		destinationLabel: "Lighter testnet",
		journal:          l.journal,
		transport:        l.transport,
		clock:            l.clock,
		method:           http.MethodGet,
		targetURL:        &target,
		accept:           "application/json",
	})
	if err != nil {
		return nil, err
	}
	data, rErr := io.ReadAll(io.LimitReader(stream.Body, DefaultMaxResponseBytes+1))
	if rErr != nil {
		stream.Body.SetOutcome(classifyError(rErr))
		_ = stream.Body.Close()
		return nil, sanitizeTransportError(rErr)
	}
	if int64(len(data)) > DefaultMaxResponseBytes {
		stream.Body.SetOutcome(OutcomeFailed)
		_ = stream.Body.Close()
		return nil, ErrBodyTooLarge
	}
	_ = stream.Body.Close()
	return &Response{StatusCode: stream.StatusCode, ContentType: stream.ContentType, Body: data}, nil
}
