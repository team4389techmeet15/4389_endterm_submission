package openai

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"accesslayer/internal/egress"
	"accesslayer/internal/model"
)

const (
	defaultMaxOutputBytes = 2 * 1024 * 1024  // 2 MiB max assistant reply text
	minMaxRawWireBytes    = 16 * 1024 * 1024 // 16 MiB raw SSE wire cap (blocks comment/reasoning DoS)
	maxSSELineBytes       = 256 * 1024       // 256 KiB single SSE frame cap
	maxSSEEventBytes      = 512 * 1024       // 512 KiB buffered multi-line event cap
	// OpenRouter alone lists several hundred models; the bound keeps the WebView payload small.
	maxDiscoveredModels = 1000
	maxModelIDLen       = 160
	defaultProbeTimeout = 30 * time.Second
	defaultGenTimeout   = 5 * time.Minute
)

var (
	// ErrAuthFailed indicates the provider rejected authentication (HTTP 401/403).
	ErrAuthFailed = errors.New("model: authentication failed")
	// ErrEndpointNotFound indicates the model route returned HTTP 404.
	ErrEndpointNotFound = errors.New("model: endpoint or model not found")
	// ErrRateLimited indicates the provider returned HTTP 429.
	ErrRateLimited = errors.New("model: provider rate limit exceeded")
	// ErrProviderError indicates an upstream HTTP 4xx/5xx or malformed provider response.
	ErrProviderError = errors.New("model: provider returned an error")
	// ErrMidStreamError indicates the SSE stream emitted a provider error object.
	ErrMidStreamError = errors.New("model: provider reported a mid-stream error")
	// ErrIncompleteStream indicates the SSE stream hit EOF without a [DONE] terminator.
	ErrIncompleteStream = errors.New("model: stream ended before completion marker")
	// ErrOutputTooLarge indicates the model output or raw stream exceeded the configured byte cap.
	ErrOutputTooLarge = errors.New("model: output exceeded maximum size")
)

// ProbeResult summarizes a safe provider connectivity/auth probe and discovered models.
type ProbeResult struct {
	OK           bool   `json:"ok"`
	AuthVerified bool   `json:"authVerified"`
	SafeStatus   string `json:"safeStatus"`
	// ModelsTruncated is true when the server listed more models than DiscoveredModels holds.
	ModelsTruncated  bool     `json:"modelsTruncated"`
	DiscoveredModels []string `json:"discoveredModels"`
	// ContextWindows maps a listed model ID to the context window its listing states, as
	// context_length (OpenRouter, Together), top_provider.context_length (OpenRouter) or
	// context_window (Groq). It is nil when the listing states none.
	ContextWindows map[string]int `json:"-"`
}

// parseContextWindows reads the context window of each model of a models listing.
func parseContextWindows(body []byte) map[string]int {
	var list struct {
		Data []struct {
			ID            string `json:"id"`
			ContextLength int    `json:"context_length"`
			ContextWindow int    `json:"context_window"`
			TopProvider   struct {
				ContextLength int `json:"context_length"`
			} `json:"top_provider"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &list) != nil {
		return nil
	}
	out := map[string]int{}
	for _, m := range list.Data {
		// A router can list a model's own window and a smaller one for the provider it routes
		// to; the smallest stated window is the one a prompt must fit.
		n := 0
		for _, w := range []int{m.ContextLength, m.TopProvider.ContextLength, m.ContextWindow} {
			if w > 0 && (n == 0 || w < n) {
				n = w
			}
		}
		if n > 0 && m.ID != "" && len(out) < maxDiscoveredModels {
			out[m.ID] = n
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// Adapter is the model provider interface consumed by internal/app (DA-09).
type Adapter interface {
	Probe(ctx context.Context, ep *egress.ModelEndpoint, presetID, canonicalBaseURL string, redactor *Redactor) (ProbeResult, error)
	Step(ctx context.Context, ep *egress.ModelEndpoint, presetID, canonicalBaseURL string, profile model.Profile, req model.Request, onText func(string), redactor *Redactor) (model.Outcome, error)
}

// Client implements Adapter for OpenAI-compatible Chat Completions endpoints.
type Client struct {
	// sleep waits between retries of a model request; nil waits on a timer (sleepContext).
	sleep func(context.Context, time.Duration) error
}

// NewClient constructs an OpenAI-compatible Client.
func NewClient() *Client {
	return &Client{}
}

// Probe verifies provider reachability and authentication (OpenRouter GET /api/v1/key;
// other providers GET /models) and returns sanitized discovered model IDs.
func (c *Client) Probe(
	ctx context.Context,
	ep *egress.ModelEndpoint,
	presetID, canonicalBaseURL string,
	redactor *Redactor,
) (ProbeResult, error) {
	if ep == nil {
		return ProbeResult{}, errors.New("model: nil endpoint")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultProbeTimeout)
		defer cancel()
	}

	routes := ResolveRoutes(presetID, canonicalBaseURL)

	if IsOpenRouter(presetID, canonicalBaseURL) {
		// OpenRouter requires authenticated GET /api/v1/key because /api/v1/models answers unauthenticated (DA-09).
		keyResp, err := ep.Do(ctx, http.MethodGet, routes.AuthProbePath, nil, "application/json")
		if err != nil {
			return ProbeResult{}, err
		}
		if keyResp.StatusCode != http.StatusOK {
			return ProbeResult{}, classifyHTTPStatus(keyResp.StatusCode)
		}
		var keyPayload struct {
			Error json.RawMessage `json:"error"`
			Data  json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(keyResp.Body, &keyPayload); err != nil {
			return ProbeResult{}, ErrProviderError
		}
		if len(keyPayload.Error) > 0 && string(keyPayload.Error) != "null" {
			return ProbeResult{}, ErrProviderError
		}
		if len(keyPayload.Data) == 0 || string(keyPayload.Data) == "null" {
			return ProbeResult{}, ErrProviderError
		}

		// Best-effort model list discovery after authenticated key verification succeeds.
		models := []string{}
		truncated := false
		var windows map[string]int
		if modResp, mErr := ep.Do(ctx, http.MethodGet, routes.ModelsPath, nil, "application/json"); mErr == nil && modResp.StatusCode == http.StatusOK {
			if parsedModels, cut, pErr := parseSanitizedModelIDs(modResp.Body, redactor); pErr == nil {
				models, truncated = parsedModels, cut
			}
			windows = parseContextWindows(modResp.Body)
		}
		return ProbeResult{
			OK:               true,
			AuthVerified:     true,
			SafeStatus:       "API key accepted",
			DiscoveredModels: models,
			ModelsTruncated:  truncated,
			ContextWindows:   windows,
		}, nil
	}

	resp, err := ep.Do(ctx, http.MethodGet, routes.ModelsPath, nil, "application/json")
	if err != nil {
		return ProbeResult{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return ProbeResult{}, classifyHTTPStatus(resp.StatusCode)
	}
	models, truncated, err := parseSanitizedModelIDs(resp.Body, redactor)
	if err != nil {
		return ProbeResult{}, ErrProviderError
	}
	// Many servers answer the models route without checking auth, so a 200 there shows only
	// that the server took the request with the key attached, not that the key is valid.
	authVerified := ep.HasCredential()
	status := "Server reachable"
	if authVerified {
		status = "Server reachable with your key"
	}
	return ProbeResult{
		OK:               true,
		AuthVerified:     authVerified,
		SafeStatus:       status,
		DiscoveredModels: models,
		ModelsTruncated:  truncated,
		ContextWindows:   parseContextWindows(resp.Body),
	}, nil
}

// parseSanitizedModelIDs returns the sorted, de-duplicated model IDs, at most
// maxDiscoveredModels of them, and whether the list was cut to that bound.
func parseSanitizedModelIDs(body []byte, redactor *Redactor) ([]string, bool, error) {
	var parsed struct {
		Error json.RawMessage `json:"error"`
		Data  []struct {
			ID string `json:"id"`
		} `json:"data"`
		// Ollama-style {"models":[{"name"}]} and the ChatGPT plan route's
		// {"models":[{"slug","display_name","visibility"}]}.
		Models []struct {
			ID         string `json:"id"`
			Name       string `json:"name"`
			Slug       string `json:"slug"`
			Visibility string `json:"visibility"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, false, ErrProviderError
	}
	if len(parsed.Error) > 0 && string(parsed.Error) != "null" {
		return nil, false, ErrProviderError
	}

	seen := make(map[string]struct{})
	out := make([]string, 0, len(parsed.Data))
	add := func(raw string) {
		clean := stripFilesystemPath(sanitizeDiscoveryField(raw, redactor))
		if clean == "" {
			return
		}
		if _, dup := seen[clean]; dup {
			return
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}

	for _, item := range parsed.Data {
		add(item.ID)
	}
	for _, item := range parsed.Models {
		// The ChatGPT plan route marks models a client should offer with
		// visibility "list"; others are hidden from pickers.
		if item.Visibility != "" && item.Visibility != "list" {
			continue
		}
		if item.Slug != "" {
			add(item.Slug)
		} else if item.ID != "" {
			add(item.ID)
		} else if item.Name != "" {
			add(item.Name)
		}
	}
	slices.Sort(out)
	if len(out) > maxDiscoveredModels {
		return out[:maxDiscoveredModels], true, nil
	}
	return out, false, nil
}

func sanitizeDiscoveryField(raw string, redactor *Redactor) string {
	s := strings.TrimSpace(raw)
	if s == "" || !utf8.ValidString(s) {
		return ""
	}
	// Strip ASCII/C1 control characters and Unicode format/bidi/line-separator runes.
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.TrimSpace(b.String())
	if redactor != nil {
		cleaned = redactor.RedactString(cleaned)
	}
	return truncateUTF8(cleaned, maxModelIDLen)
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

type sseEventState struct {
	eventType string
	dataLines []string
	dataBytes int
}

func (s *sseEventState) reset() {
	s.eventType = ""
	s.dataLines = s.dataLines[:0]
	s.dataBytes = 0
}

// textSink publishes provider text through the leaked-XML filter and stream redactor under the display byte cap.
type textSink struct {
	xml    toolXMLFilter
	sr     *StreamRedactor
	full   strings.Builder
	maxOut int
	onText func(string)
}

func newTextSink(redactor *Redactor, maxOut int, onText func(string)) *textSink {
	return &textSink{sr: redactor.NewStream(), maxOut: maxOut, onText: onText}
}

func (t *textSink) write(raw string) error {
	filtered := t.xml.Write(raw)
	if filtered == "" {
		return nil
	}
	return t.emit(t.sr.Write(filtered))
}

func (t *textSink) flush() error {
	if tail := t.xml.Flush(); tail != "" {
		if err := t.emit(t.sr.Write(tail)); err != nil {
			return err
		}
	}
	return t.emit(t.sr.Flush())
}

func (t *textSink) emit(safe string) error {
	if safe == "" {
		return nil
	}
	if t.full.Len()+len(safe) > t.maxOut {
		return ErrOutputTooLarge
	}
	t.full.WriteString(safe)
	if t.onText != nil {
		t.onText(safe)
	}
	return nil
}

// openStream posts payload for an SSE response. canceled reports a request the caller
// canceled before the response arrived.
func openStream(ctx context.Context, p poster, payload []byte) (body *egress.TrackedStream, canceled bool, err error) {
	streamResp, err := p.stream(ctx, payload, "text/event-stream")
	if err != nil {
		if errors.Is(err, egress.ErrCanceled) || errors.Is(err, context.Canceled) {
			return nil, true, nil
		}
		return nil, false, err
	}
	if streamResp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(streamResp.Body, 16*1024))
		streamResp.Body.SetOutcome(egress.OutcomeFailed)
		_ = streamResp.Body.Close()
		return nil, false, classifyHTTPError(streamResp.StatusCode, errBody)
	}
	return streamResp.Body, false, nil
}

// readSSE reads an SSE chat completion stream and passes each data payload other than
// [DONE] to onPayload. It owns the stream rules of Step: comment pings,
// event: error, a raw JSON body, line, event and wire byte caps, [DONE], EOF without [DONE],
// cancellation, timeouts, and the egress outcome. onFlush drains held-back display text; it
// runs when the stream ends and, ignoring its error, before an interruption that is not a
// size cap. A canceled stream returns stopped and no error.
func readSSE(
	ctx context.Context,
	body *egress.TrackedStream,
	maxOut int,
	onPayload func(string) error,
	onFlush func() error,
) (stopped bool, err error) {
	maxRawWire := int64(maxOut) * 8
	if maxRawWire < minMaxRawWireBytes {
		maxRawWire = minMaxRawWireBytes
	}
	wireLimited := &io.LimitedReader{R: body, N: maxRawWire + 1}
	reader := bufio.NewReaderSize(wireLimited, 16*1024)
	sawDone := false
	var evState sseEventState

	fail := func(err error) (bool, error) {
		if !errors.Is(err, ErrOutputTooLarge) {
			_ = onFlush()
		}
		body.SetOutcome(egress.OutcomeFailed)
		return false, err
	}

	flushEvent := func() (bool, error) {
		if len(evState.dataLines) == 0 {
			if strings.EqualFold(evState.eventType, "error") {
				evState.reset()
				return false, ErrMidStreamError
			}
			evState.reset()
			return false, nil
		}
		evType := evState.eventType
		joined := strings.TrimSpace(strings.Join(evState.dataLines, "\n"))
		evState.reset()
		if joined == "" {
			if strings.EqualFold(evType, "error") {
				return false, ErrMidStreamError
			}
			return false, nil
		}
		if strings.EqualFold(evType, "error") {
			return false, ErrMidStreamError
		}
		if joined == "[DONE]" {
			return true, nil
		}
		return false, onPayload(joined)
	}

	handleLine := func(line string) (bool, error) {
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			return flushEvent()
		}
		if strings.HasPrefix(trimmed, ":") {
			// SSE comment ping (e.g. ": OPENROUTER PROCESSING").
			return false, nil
		}
		if strings.HasPrefix(trimmed, "{") {
			// Raw non-SSE JSON body on HTTP 200 (e.g. {"error": ...}) fails closed immediately.
			return false, ErrMidStreamError
		}
		if strings.HasPrefix(trimmed, "event:") {
			evState.eventType = strings.TrimSpace(strings.TrimPrefix(trimmed, "event:"))
			return false, nil
		}
		if strings.HasPrefix(trimmed, "data:") {
			val := strings.TrimPrefix(trimmed, "data:")
			if strings.HasPrefix(val, " ") {
				val = val[1:]
			}
			if evState.dataBytes+len(val) > maxSSEEventBytes {
				return false, ErrOutputTooLarge
			}
			evState.dataLines = append(evState.dataLines, val)
			evState.dataBytes += len(val)
			// Immediately detect single-line [DONE] sentinel even without a trailing blank line.
			if strings.TrimSpace(val) == "[DONE]" && len(evState.dataLines) == 1 {
				evState.reset()
				return true, nil
			}
			return false, nil
		}
		// Ignore standard non-data SSE fields (id:, retry:).
		return false, nil
	}

	for {
		line, rErr := readBoundedLine(reader, maxSSELineBytes)
		if wireLimited.N <= 0 {
			body.SetOutcome(egress.OutcomeFailed)
			return false, ErrOutputTooLarge
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				if len(line) > 0 {
					done, pErr := handleLine(line)
					if pErr != nil {
						return fail(pErr)
					}
					if done {
						sawDone = true
					}
				}
				if !sawDone {
					done, pErr := flushEvent()
					if pErr != nil {
						return fail(pErr)
					}
					if done {
						sawDone = true
					}
				}
				break
			}
			if !errors.Is(rErr, ErrOutputTooLarge) {
				_ = onFlush()
			}
			if errors.Is(rErr, context.Canceled) || errors.Is(rErr, egress.ErrCanceled) || ctx.Err() == context.Canceled {
				body.SetOutcome(egress.OutcomeCanceled)
				return true, nil
			}
			if errors.Is(rErr, context.DeadlineExceeded) || errors.Is(rErr, egress.ErrTimeout) || ctx.Err() == context.DeadlineExceeded {
				body.SetOutcome(egress.OutcomeTimeout)
				return false, egress.ErrTimeout
			}
			body.SetOutcome(egress.OutcomeFailed)
			return false, rErr
		}

		done, pErr := handleLine(line)
		if pErr != nil {
			return fail(pErr)
		}
		if done {
			sawDone = true
			break
		}
	}

	if fErr := onFlush(); fErr != nil {
		body.SetOutcome(egress.OutcomeFailed)
		return false, fErr
	}

	if sawDone {
		body.SetOutcome(egress.OutcomeOK)
		return false, nil
	}
	if ctx.Err() == context.Canceled {
		body.SetOutcome(egress.OutcomeCanceled)
		return true, nil
	}
	if ctx.Err() == context.DeadlineExceeded {
		body.SetOutcome(egress.OutcomeTimeout)
		return false, egress.ErrTimeout
	}
	// EOF without [DONE] is treated as an incomplete/interrupted stream (DA-09, Spec Section 6).
	body.SetOutcome(egress.OutcomeFailed)
	return false, ErrIncompleteStream
}

func readBoundedLine(r *bufio.Reader, maxBytes int) (string, error) {
	var buf []byte
	for {
		frag, isPrefix, err := r.ReadLine()
		if len(frag) > 0 {
			if len(buf)+len(frag) > maxBytes {
				return "", ErrOutputTooLarge
			}
			buf = append(buf, frag...)
		}
		if err != nil {
			return string(buf), err
		}
		if !isPrefix {
			return string(buf), nil
		}
	}
}

type chunkChoice struct {
	FinishReason *string         `json:"finish_reason"`
	Error        json.RawMessage `json:"error"`
	Delta        struct {
		Content   *string         `json:"content"`
		ToolCalls json.RawMessage `json:"tool_calls"`
	} `json:"delta"`
}

// decodeChunk parses one streamed chunk, applies the mid-stream error rules and records
// the finish reason. It returns the first choice, or nil when the chunk has none, and the
// raw usage object. Tool calls and usage stay raw for the wire that reads them.
func decodeChunk(payload string, finishReason *string) (*chunkChoice, json.RawMessage, error) {
	var evt struct {
		Error   json.RawMessage `json:"error"`
		Choices []chunkChoice   `json:"choices"`
		Usage   json.RawMessage `json:"usage"`
	}
	if err := json.Unmarshal([]byte(payload), &evt); err != nil {
		return nil, nil, ErrProviderError
	}
	if len(evt.Error) > 0 && string(evt.Error) != "null" {
		return nil, nil, ErrMidStreamError
	}
	if len(evt.Choices) == 0 {
		return nil, evt.Usage, nil
	}

	ch := &evt.Choices[0]
	if len(ch.Error) > 0 && string(ch.Error) != "null" {
		return nil, nil, ErrMidStreamError
	}
	if ch.FinishReason != nil && *ch.FinishReason != "" {
		*finishReason = *ch.FinishReason
		if *ch.FinishReason == "error" {
			return nil, nil, ErrMidStreamError
		}
	}
	return ch, evt.Usage, nil
}

// PaymentRequiredError reports a provider's HTTP 402 with an x402 PAYMENT-REQUIRED
// header (DA-51). The caller may pay and retry the same request once.
type PaymentRequiredError struct {
	Header     string
	RequestURL string
	// Reason is a fixed sentence that the caller sets when it did not pay.
	Reason string
}

func (e *PaymentRequiredError) Error() string { return "model: provider requires an x402 payment" }
func (e *PaymentRequiredError) Unwrap() error { return ErrProviderError }

// classifyHTTPError classifies a non-200 reply and keeps the provider's error code and
// parameter name from an OpenAI- or Anthropic-style {"error":{...}} body, when present.
func classifyHTTPError(status int, body []byte) error {
	var payload struct {
		Error providerErrorObject `json:"error"`
	}
	_ = json.Unmarshal(body, &payload)
	err := withProviderDetail(classifyHTTPStatus(status), payload.Error)
	if status == http.StatusBadRequest || status == http.StatusRequestEntityTooLarge {
		if ctxErr, ok := contextLengthError(payload.Error, err); ok {
			return ctxErr
		}
	}
	return err
}

// Context-length error shapes that this recognises. They are not yet checked against live
// providers (docs/design/web-results-and-caching.md, open items): code
// context_length_exceeded (OpenAI style); type exceed_context_size_error with n_ctx and
// n_prompt_tokens (llama-server); "prompt is too long: N tokens > M maximum" and "input
// length and max_tokens exceed context limit: N + O > M" (Anthropic); "maximum context
// length is M tokens" (OpenAI-style servers and OpenRouter). Any other 400 whose message
// names the context length, window, size or limit also counts.
var (
	ctxTooLongRe = regexp.MustCompile(`(?i)prompt is too long: (\d+) tokens > (\d+)`)
	ctxLimitRe   = regexp.MustCompile(`(?i)exceed context limit: (\d+) \+ (\d+) > (\d+)`)
	ctxMaxRe     = regexp.MustCompile(`(?i)maximum context length is (\d+)`)
	ctxAskedRe   = regexp.MustCompile(`(?i)(?:resulted in|requested(?: about)?) (\d+) tokens`)
	ctxWordsRe   = regexp.MustCompile(`(?i)context[ _]length|context window|context size|context limit|too many tokens|prompt is too long`)
)

// contextLengthError recognises a provider's refusal of a prompt that does not fit the
// context window and wraps base in a model.ContextLengthError with the window and prompt
// size the provider named, when it named them.
func contextLengthError(obj providerErrorObject, base error) (error, bool) {
	code := strings.ToLower(obj.code())
	msg := obj.Message
	if len(msg) > 4096 {
		msg = msg[:4096]
	}
	if code != "context_length_exceeded" && code != "exceed_context_size_error" &&
		!strings.EqualFold(obj.Type, "exceed_context_size_error") && !ctxWordsRe.MatchString(msg) {
		return nil, false
	}
	e := &model.ContextLengthError{Window: obj.NCtx, PromptTokens: obj.NPromptTokens, Err: base}
	if m := ctxTooLongRe.FindStringSubmatch(msg); m != nil {
		e.PromptTokens, _ = strconv.Atoi(m[1])
		e.Window, _ = strconv.Atoi(m[2])
	}
	if m := ctxLimitRe.FindStringSubmatch(msg); m != nil && e.Window == 0 {
		e.PromptTokens, _ = strconv.Atoi(m[1])
		e.Window, _ = strconv.Atoi(m[3])
	}
	if m := ctxMaxRe.FindStringSubmatch(msg); m != nil && e.Window == 0 {
		e.Window, _ = strconv.Atoi(m[1])
	}
	if m := ctxAskedRe.FindStringSubmatch(msg); m != nil && e.PromptTokens == 0 {
		e.PromptTokens, _ = strconv.Atoi(m[1])
	}
	return e, true
}

func classifyHTTPStatus(code int) error {
	switch {
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return ErrAuthFailed
	case code == http.StatusNotFound:
		return ErrEndpointNotFound
	case code == http.StatusTooManyRequests:
		return ErrRateLimited
	default:
		return ErrProviderError
	}
}

// stripFilesystemPath reduces a model ID that is an absolute filesystem path to its file
// name. llama-server reports the loaded GGUF path as its model ID, which would put a home
// folder (and so an OS username) into the UI, SQLite and screenshots. In single-model mode
// llama-server ignores the requested model name, so the file name works as the ID.
func stripFilesystemPath(id string) string {
	if !LooksLikeFilesystemPath(id) {
		return id
	}
	trimmed := strings.TrimRight(id, `/\`)
	if i := strings.LastIndexAny(trimmed, `/\`); i >= 0 {
		return trimmed[i+1:]
	}
	return ""
}

// LooksLikeFilesystemPath reports whether s is an absolute Unix, home-relative, or Windows path.
func LooksLikeFilesystemPath(s string) bool {
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, "~") || strings.HasPrefix(s, `\\`) {
		return true
	}
	return len(s) >= 3 && s[1] == ':' && (s[2] == '\\' || s[2] == '/') &&
		((s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= 'a' && s[0] <= 'z'))
}
