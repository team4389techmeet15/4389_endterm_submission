package egress

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sync"
	"time"
)

// SourcifyBaseURL is the verified source service that contract lookups read
// (docs/design/contract-calls.md, section 4). Only Go builds its paths.
const SourcifyBaseURL = "https://sourcify.dev/server"

// sourcifyFields are the fields a contract read asks for: the ABI, the contract name,
// Sourcify's proxy resolution and the deployed code it verified.
const sourcifyFields = "fields=abi,compilation.name,proxyResolution,runtimeBytecode.onchainBytecode"

// maxSourcifyBytes bounds one answer. A large contract's ABI and metadata stay well under it.
const maxSourcifyBytes = 4 << 20

var sourcifyPathRe = regexp.MustCompile(`^/v2/contract/(1|11155111)/0x[0-9a-fA-F]{40}$`)

// SourcifyPathAllowed reports whether relPath is a contract read for mainnet (the source of
// the local mainnet copy) or Sepolia: /v2/contract/<chain>/<address>, with no query.
func SourcifyPathAllowed(relPath string) bool { return sourcifyPathRe.MatchString(relPath) }

// SourcifyEndpointConfig configures a SourcifyEndpoint.
type SourcifyEndpointConfig struct {
	Journal  Journal
	TorSOCKS string
}

// SourcifyEndpoint is a GET-only handle for Sourcify contract reads (PurposeABI). It reaches
// public HTTPS only, checks each dialed address with PublicIP, routes through Tor when
// configured, commits a journal row before each request, and never follows redirects. It
// sends only the reads that SourcifyPathAllowed permits, so nothing the model writes reaches
// the service.
type SourcifyEndpoint struct {
	base      *url.URL
	label     string
	journal   Journal
	transport *http.Transport
	clock     func() time.Time

	mu     sync.RWMutex
	closed bool
}

// NewSourcifyEndpoint validates cfg and returns a SourcifyEndpoint.
func NewSourcifyEndpoint(cfg SourcifyEndpointConfig) (*SourcifyEndpoint, error) {
	return newSourcifyEndpointWithOpts(cfg, SourcifyBaseURL, defaultTransportOptions())
}

func newSourcifyEndpointWithOpts(cfg SourcifyEndpointConfig, baseURL string, opts transportOptions) (*SourcifyEndpoint, error) {
	if cfg.Journal == nil {
		return nil, ErrJournalFailed
	}
	if err := ValidateTorSOCKSAddr(cfg.TorSOCKS); err != nil {
		return nil, err
	}
	dest, err := validateFetchURL(baseURL, opts.allowLoopbackForTLSTests)
	if err != nil {
		return nil, err
	}
	base := *dest.parsed
	opts.purpose = PurposeABI
	opts.torSOCKS = cfg.TorSOCKS
	return &SourcifyEndpoint{
		base:      &base,
		label:     dest.SafeOrigin,
		journal:   cfg.Journal,
		transport: newClassTransport(ClassPublicHTTPS, opts),
		clock:     opts.clock,
	}, nil
}

// Close marks the endpoint closed and closes idle transport connections.
func (s *SourcifyEndpoint) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.transport.CloseIdleConnections()
}

// Get sends one bounded GET for relPath, which must pass SourcifyPathAllowed. A refused path
// returns ErrUndeclaredRoute before any journal row or network activity.
func (s *SourcifyEndpoint) Get(ctx context.Context, relPath string) (*Response, error) {
	if s == nil {
		return nil, ErrDialFailed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !SourcifyPathAllowed(relPath) {
		return nil, ErrUndeclaredRoute
	}
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	if closed {
		return nil, ErrCanceled
	}
	target := *s.base
	target.Path = s.base.Path + relPath
	target.RawQuery = sourcifyFields

	stream, err := executeStream(ctx, executeParams{
		purpose:          PurposeABI,
		destinationLabel: s.label,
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
	data, rErr := io.ReadAll(io.LimitReader(stream.Body, maxSourcifyBytes+1))
	if rErr != nil {
		stream.Body.SetOutcome(classifyError(rErr))
		_ = stream.Body.Close()
		return nil, sanitizeTransportError(rErr)
	}
	if len(data) > maxSourcifyBytes {
		stream.Body.SetOutcome(OutcomeFailed)
		_ = stream.Body.Close()
		return nil, ErrBodyTooLarge
	}
	_ = stream.Body.Close()
	return &Response{StatusCode: stream.StatusCode, ContentType: stream.ContentType, Body: data}, nil
}
