package egress

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// DocreaderEndpoint is the app's handle to the document reader helper (cmd/docreader,
// Proposal DA-140) on a literal loopback port. It never routes through Tor, has two fixed
// routes, and commits a journal row before each request. Its size limits fit a 20 MB
// document in base64, which the default request limit does not.
type DocreaderEndpoint struct {
	base      *url.URL
	journal   Journal
	transport *http.Transport
	clock     func() time.Time

	mu     sync.RWMutex
	closed bool
}

// Document reader helper routes (internal/docread/remote).
const (
	DocreaderChallengePath = "/v1/challenge"
	DocreaderReadPath      = "/v1/read"
	// docreaderMaxRequest and docreaderMaxResponse bound one exchange: a 20 MB document
	// in base64, and every page's lines.
	docreaderMaxRequest  = 28 << 20
	docreaderMaxResponse = 32 << 20
	// docreaderWait bounds the wait for a reply: a whole document may take 15 minutes.
	docreaderWait = 16 * time.Minute
)

// NewDocreaderEndpoint returns the handle for 127.0.0.1:port.
func NewDocreaderEndpoint(port uint16, journal Journal) (*DocreaderEndpoint, error) {
	if journal == nil {
		return nil, ErrJournalFailed
	}
	if port < 1024 {
		return nil, ErrInvalidURL
	}
	dest, err := ValidateRPCURL("http://127.0.0.1:" + strconv.Itoa(int(port)))
	if err != nil || dest.Class != ClassLoopbackHTTP {
		return nil, ErrInvalidURL
	}
	opts := defaultTransportOptions()
	opts.responseHeaderTimeout = docreaderWait
	opts.purpose = PurposeDocread
	t := newClassTransport(ClassLoopbackHTTP, opts)
	// One connection, as the detector's: the challenged connection usually carries the
	// document, and the result's MAC keeps a process that took the port from being believed.
	t.MaxConnsPerHost = 1
	t.ForceAttemptHTTP2 = false
	base := *dest.parsed
	base.Path, base.RawPath, base.RawQuery = "", "", ""
	return &DocreaderEndpoint{base: &base, journal: journal, transport: t, clock: opts.clock}, nil
}

// Post sends one JSON request to a helper route and returns the status and the body.
func (d *DocreaderEndpoint) Post(ctx context.Context, path string, body []byte) (int, []byte, error) {
	if path != DocreaderChallengePath && path != DocreaderReadPath {
		return 0, nil, ErrUndeclaredRoute
	}
	if len(body) > docreaderMaxRequest {
		return 0, nil, ErrBodyTooLarge
	}
	d.mu.RLock()
	closed := d.closed
	d.mu.RUnlock()
	if closed {
		return 0, nil, ErrCanceled
	}
	target := *d.base
	target.Path = path
	stream, err := executeStream(ctx, executeParams{
		purpose:          PurposeDocread,
		destinationLabel: "document reader on this Mac",
		journal:          d.journal,
		transport:        d.transport,
		clock:            d.clock,
		method:           http.MethodPost,
		targetURL:        &target,
		body:             body,
		accept:           "application/json",
	})
	if err != nil {
		return 0, nil, err
	}
	data, rErr := io.ReadAll(io.LimitReader(stream.Body, docreaderMaxResponse+1))
	if rErr != nil {
		stream.Body.SetOutcome(classifyError(rErr))
		_ = stream.Body.Close()
		return 0, nil, sanitizeTransportError(rErr)
	}
	if len(data) > docreaderMaxResponse {
		stream.Body.SetOutcome(OutcomeFailed)
		_ = stream.Body.Close()
		return 0, nil, ErrBodyTooLarge
	}
	_ = stream.Body.Close()
	return stream.StatusCode, data, nil
}

// Close closes idle connections; later calls fail.
func (d *DocreaderEndpoint) Close() {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	d.transport.CloseIdleConnections()
}
