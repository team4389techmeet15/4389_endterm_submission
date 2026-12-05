package egress

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// LlamaParse (Proposal DA-121). On mobile an attached document is read by LlamaParse, with the
// user's own API key, after the user approves each upload. A ParseEndpoint reaches one fixed
// host and sends only three requests: the upload, and the job read with or without its
// text and items. It goes through Tor when Tor is on, commits a journal row before each
// request, and never follows redirects.

// LlamaParseOrigin is the only host a ParseEndpoint reaches: LlamaParse's North America
// region, where its API keys are made by default.
const LlamaParseOrigin = "https://api.cloud.llamaindex.ai"

const (
	parseUploadPath = "/api/v2/parse/upload"
	parseJobPath    = "/api/v2/parse/"
	// ParseExpand is the one expand a job read may ask for: the per-page text and the
	// layout items with their boxes.
	ParseExpand = "text,items"
	// MaxParseResponseBytes bounds one reply; a result holds every page's text and items.
	MaxParseResponseBytes = 16 << 20
)

var (
	parseJobID    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	parseFileName = regexp.MustCompile(`^document_[0-9]{1,3}\.(pdf|png|jpg|webp|tiff|heic)$`)
)

// ParseEndpointConfig configures a ParseEndpoint.
type ParseEndpointConfig struct {
	Journal  Journal
	TorSOCKS string
}

// ParseEndpoint is the LlamaParse handle.
type ParseEndpoint struct {
	base      *url.URL
	journal   Journal
	transport *http.Transport
	clock     func() time.Time

	mu     sync.RWMutex
	closed bool
}

// NewParseEndpoint returns a ParseEndpoint for LlamaParseOrigin.
func NewParseEndpoint(cfg ParseEndpointConfig) (*ParseEndpoint, error) {
	return newParseEndpointWithOpts(LlamaParseOrigin, cfg, defaultTransportOptions())
}

func newParseEndpointWithOpts(origin string, cfg ParseEndpointConfig, opts transportOptions) (*ParseEndpoint, error) {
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
	opts.purpose = PurposeParse
	opts.torSOCKS = cfg.TorSOCKS
	return &ParseEndpoint{base: &base, journal: cfg.Journal, transport: newClassTransport(ClassPublicHTTPS, opts), clock: opts.clock}, nil
}

// Close marks the endpoint closed and closes idle connections.
func (p *ParseEndpoint) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.transport.CloseIdleConnections()
}

// Upload sends one document with its parse configuration (a JSON object). fileName must
// be a neutral name such as document_1.pdf: the file's own name never leaves the device.
func (p *ParseEndpoint) Upload(ctx context.Context, key []byte, fileName, contentType string, data, configuration []byte) (*Response, error) {
	if !parseFileName.MatchString(fileName) || len(data) == 0 || !validParseKey(key) || !strings.HasPrefix(contentType, "application/pdf") && !strings.HasPrefix(contentType, "image/") {
		return nil, ErrInvalidURL
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="file"; filename="`+fileName+`"`)
	h.Set("Content-Type", contentType)
	fw, err := mw.CreatePart(h)
	if err != nil {
		return nil, err
	}
	if _, err := fw.Write(data); err != nil {
		return nil, err
	}
	if err := mw.WriteField("configuration", string(configuration)); err != nil {
		return nil, err
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}
	target := *p.base
	target.Path = parseUploadPath
	return p.send(ctx, key, http.MethodPost, &target, body.Bytes(), mw.FormDataContentType())
}

// Job reads one parse job. expand is "" for its status, or ParseExpand for its result.
func (p *ParseEndpoint) Job(ctx context.Context, key []byte, jobID, expand string) (*Response, error) {
	if !parseJobID.MatchString(jobID) || (expand != "" && expand != ParseExpand) || !validParseKey(key) {
		return nil, ErrUndeclaredRoute
	}
	target := *p.base
	target.Path = parseJobPath + jobID
	if expand != "" {
		target.RawQuery = "expand=" + url.QueryEscape(expand)
	}
	return p.send(ctx, key, http.MethodGet, &target, nil, "")
}

// validParseKey accepts a printable key without spaces, so it can only form one header.
func validParseKey(key []byte) bool {
	if len(key) < 8 || len(key) > 256 {
		return false
	}
	for _, c := range key {
		if c <= 0x20 || c >= 0x7f {
			return false
		}
	}
	return true
}

func (p *ParseEndpoint) send(ctx context.Context, key []byte, method string, target *url.URL, body []byte, contentType string) (*Response, error) {
	if p == nil {
		return nil, ErrDialFailed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.RLock()
	closed := p.closed
	p.mu.RUnlock()
	if closed {
		return nil, ErrCanceled
	}
	params := executeParams{
		purpose:          PurposeParse,
		destinationLabel: "LlamaParse",
		journal:          p.journal,
		transport:        p.transport,
		clock:            p.clock,
		method:           method,
		targetURL:        target,
		body:             body,
		accept:           "application/json",
		authHeader:       "Bearer " + string(key),
	}
	if contentType != "" {
		params.extraHeaders = map[string]string{"Content-Type": contentType}
	}
	stream, err := executeStream(ctx, params)
	if err != nil {
		return nil, err
	}
	data, rErr := io.ReadAll(io.LimitReader(stream.Body, MaxParseResponseBytes+1))
	if rErr != nil {
		stream.Body.SetOutcome(classifyError(rErr))
		_ = stream.Body.Close()
		return nil, sanitizeTransportError(rErr)
	}
	if int64(len(data)) > MaxParseResponseBytes {
		stream.Body.SetOutcome(OutcomeFailed)
		_ = stream.Body.Close()
		return nil, ErrBodyTooLarge
	}
	_ = stream.Body.Close()
	return &Response{StatusCode: stream.StatusCode, ContentType: stream.ContentType, Body: data}, nil
}
