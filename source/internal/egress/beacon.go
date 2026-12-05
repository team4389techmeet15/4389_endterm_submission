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

// Beacon API reads a BeaconEndpoint may send (design section 6.3): the light
// client paths that Helios syncs from, and the finalized header that gives the
// first checkpoint.
const (
	beaconFinalizedHeaderPath = "/eth/v1/beacon/headers/finalized"
	beaconLightClientPrefix   = "/eth/v1/beacon/light_client/"
	beaconUpdatesPath         = beaconLightClientPrefix + "updates"
	// maxBeaconQueryDigits fits any uint64 period or count.
	maxBeaconQueryDigits = 20
)

// BeaconPathAllowed reports whether relPath, with any query, is a read the
// consensus allow-list permits: exactly the finalized header, or a path under
// the light client prefix made of letters, digits and underscores. Only the
// updates path takes a query, and only start_period=<digits>&count=<digits>.
func BeaconPathAllowed(relPath string) bool {
	path, query, hasQuery := strings.Cut(relPath, "?")
	if path == beaconFinalizedHeaderPath {
		return !hasQuery
	}
	rest, ok := strings.CutPrefix(path, beaconLightClientPrefix)
	if !ok || !validLightClientRest(rest) {
		return false
	}
	if !hasQuery {
		return true
	}
	return path == beaconUpdatesPath && validUpdatesQuery(query)
}

func validLightClientRest(rest string) bool {
	if rest == "" {
		return false
	}
	for _, seg := range strings.Split(rest, "/") {
		if seg == "" {
			return false
		}
		for i := 0; i < len(seg); i++ {
			c := seg[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
				return false
			}
		}
	}
	return true
}

func validUpdatesQuery(query string) bool {
	start, count, ok := strings.Cut(query, "&")
	if !ok {
		return false
	}
	period, ok1 := strings.CutPrefix(start, "start_period=")
	n, ok2 := strings.CutPrefix(count, "count=")
	return ok1 && ok2 && boundedDigits(period) && boundedDigits(n)
}

func boundedDigits(s string) bool {
	if s == "" || len(s) > maxBeaconQueryDigits {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// BeaconEndpointConfig configures a capability-bound BeaconEndpoint handle.
type BeaconEndpointConfig struct {
	BaseURL          string
	DestinationLabel string
	Journal          Journal
	TorSOCKS         string
}

// BeaconEndpoint is a GET-only handle for one beacon chain consensus server
// (PurposeBeacon). It reaches public HTTPS only, checks each dialed address
// with PublicIP, routes through Tor when configured, commits a journal row
// before each request, and never follows redirects. It sends only the reads
// that BeaconPathAllowed permits.
type BeaconEndpoint struct {
	base             *url.URL
	destinationLabel string
	journal          Journal
	transport        *http.Transport
	clock            func() time.Time

	mu     sync.RWMutex
	closed bool
}

// NewBeaconEndpoint validates cfg and returns a BeaconEndpoint.
func NewBeaconEndpoint(cfg BeaconEndpointConfig) (*BeaconEndpoint, error) {
	return newBeaconEndpointWithOpts(cfg, defaultTransportOptions())
}

func newBeaconEndpointWithOpts(cfg BeaconEndpointConfig, opts transportOptions) (*BeaconEndpoint, error) {
	if cfg.Journal == nil {
		return nil, ErrJournalFailed
	}
	if err := ValidateTorSOCKSAddr(cfg.TorSOCKS); err != nil {
		return nil, err
	}
	// validateFetchURL drops a fragment, and a base URL must not carry one.
	if strings.Contains(cfg.BaseURL, "#") {
		return nil, ErrInvalidURL
	}
	dest, err := validateFetchURL(cfg.BaseURL, opts.allowLoopbackForTLSTests)
	if err != nil {
		return nil, err
	}
	if dest.parsed.RawQuery != "" || dest.parsed.ForceQuery {
		return nil, ErrInvalidURL
	}
	base := *dest.parsed
	base.Path = strings.TrimRight(base.Path, "/")
	base.RawPath = ""

	opts.purpose = PurposeBeacon
	opts.torSOCKS = cfg.TorSOCKS
	return &BeaconEndpoint{
		base:             &base,
		destinationLabel: sanitizeDestinationLabel(cfg.DestinationLabel, dest.SafeOrigin, nil),
		journal:          cfg.Journal,
		transport:        newClassTransport(ClassPublicHTTPS, opts),
		clock:            opts.clock,
	}, nil
}

// Close marks the endpoint closed and closes idle transport connections.
func (b *BeaconEndpoint) Close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	b.transport.CloseIdleConnections()
}

// Get sends one bounded GET for relPath, which must pass BeaconPathAllowed.
// A refused path returns ErrUndeclaredRoute before any journal row or network activity.
func (b *BeaconEndpoint) Get(ctx context.Context, relPath string) (*Response, error) {
	if b == nil {
		return nil, ErrDialFailed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !BeaconPathAllowed(relPath) {
		return nil, ErrUndeclaredRoute
	}
	b.mu.RLock()
	closed := b.closed
	b.mu.RUnlock()
	if closed {
		return nil, ErrCanceled
	}

	path, query, _ := strings.Cut(relPath, "?")
	target := *b.base
	target.Path = b.base.Path + path
	target.RawQuery = query

	stream, err := executeStream(ctx, executeParams{
		purpose:          PurposeBeacon,
		destinationLabel: b.destinationLabel,
		journal:          b.journal,
		transport:        b.transport,
		clock:            b.clock,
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
	return &Response{
		StatusCode:  stream.StatusCode,
		ContentType: stream.ContentType,
		Body:        data,
	}, nil
}
