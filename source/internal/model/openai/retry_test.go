package openai

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"accesslayer/internal/egress"
	"accesslayer/internal/model"
)

// countingJournal records the egress journal rows begun, in order, and the outcome each
// finished with.
type countingJournal struct {
	mu       sync.Mutex
	order    []string
	outcomes map[string]egress.Outcome
}

func (j *countingJournal) BeginEgressAttempt(_ context.Context, rec egress.AttemptRecord) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.order = append(j.order, rec.AttemptID)
	return nil
}

func (j *countingJournal) FinishEgressAttempt(_ context.Context, id string, outcome egress.Outcome, _ int64) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.outcomes == nil {
		j.outcomes = make(map[string]egress.Outcome)
	}
	j.outcomes[id] = outcome
	return nil
}

func (j *countingJournal) begun() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.order)
}

func (j *countingJournal) finished() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.outcomes)
}

// outcome is the outcome of the i-th row begun, or "" while it is open.
func (j *countingJournal) outcome(i int) egress.Outcome {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.outcomes[j.order[i]]
}

// adapterPath is one POST path of the three adapters: a preset, the request's stream flag,
// a complete 200 reply, and a 200 reply that breaks after its first bytes.
type adapterPath struct {
	name   string
	preset string
	stream bool
	ok     http.HandlerFunc
	broken http.HandlerFunc
}

const anthropicOKStream = "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1}}}\n\n" +
	"data: {\"type\":\"content_block_start\",\"content_block\":{\"type\":\"text\"}}\n\n" +
	"data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n" +
	"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n" +
	"data: {\"type\":\"message_stop\"}\n\n"

func adapterPaths() []adapterPath {
	responsesOK := sse(`{"type":"response.output_text.delta","delta":"ok"}`,
		`{"type":"response.completed","response":{"output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}]}}`)
	return []adapterPath{
		{"chat completions stream", "custom", true, sseResponder(contentSSE("ok")), breakAfter("text/event-stream", string(contentDelta("ok")))},
		{"chat completions json", "custom", false, jsonResponder(nonStreamReply("ok")), breakAfter("application/json", `{"choices":[{"finish_reason":"stop","message":{"content":"o`)},
		{"anthropic stream", "anthropic", true, rawResponder("text/event-stream", anthropicOKStream), breakAfter("text/event-stream", "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1}}}\n\n")},
		{"anthropic json", "anthropic", false, jsonResponder([]byte(`{"type":"message","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`)), breakAfter("application/json", `{"type":"message","content":[{"type":"te`)},
		{"responses", ChatGPTPresetID, true, rawResponder("text/event-stream", responsesOK), breakAfter("text/event-stream", sse(`{"type":"response.output_text.delta","delta":"o"}`))},
	}
}

func rawResponder(contentType, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write([]byte(body))
	}
}

// breakAfter answers 200 with the first bytes of a reply, then drops the connection.
func breakAfter(contentType, head string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Length", strconv.Itoa(len(head)+4096))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(head))
		w.(http.Flusher).Flush()
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}
}

func statusResponder(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(`{"error":{"code":"scripted"}}`))
	}
}

func retryRequest(stream bool) model.Request {
	return model.Request{ModelID: "m", History: userTurn("hi"), Stream: stream}
}

// retryRun is one Step through the real egress path against a server that plays script, one
// handler per request (the last repeats). sleep records each wait and returns at once.
type retryRun struct {
	out      model.Outcome
	err      error
	requests int32
	journal  *countingJournal
	slept    []time.Duration
}

func runRetries(t *testing.T, ctx context.Context, path adapterPath, profile model.Profile, sleep func(context.Context, time.Duration) error, script ...http.HandlerFunc) retryRun {
	t.Helper()
	var run retryRun
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(n.Add(1)) - 1
		script[min(i, len(script)-1)](w, r)
	}))
	defer srv.Close()
	run.journal = &countingJournal{}
	base := srv.URL + "/v1"
	ep, err := egress.NewModelEndpoint(egress.ModelEndpointConfig{
		BaseURL:       base,
		AllowedRoutes: ResolveRoutes(path.preset, base).AllowedRoutes(),
		Journal:       run.journal,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()
	var mu sync.Mutex
	c := &Client{sleep: func(ctx context.Context, d time.Duration) error {
		mu.Lock()
		run.slept = append(run.slept, d)
		mu.Unlock()
		if sleep != nil {
			return sleep(ctx, d)
		}
		return nil
	}}
	run.out, run.err = c.Step(ctx, ep, path.preset, base, profile, retryRequest(path.stream), nil, NewRedactor(nil, nil))
	run.requests = n.Load()
	return run
}

func TestRetriesBeforeTheFirstByte(t *testing.T) {
	hosted := model.HostedNative()
	for _, path := range adapterPaths() {
		t.Run(path.name, func(t *testing.T) {
			for _, tc := range []struct {
				name     string
				script   []http.HandlerFunc
				requests int32
				want     error
			}{
				{"429 then 200", []http.HandlerFunc{statusResponder(http.StatusTooManyRequests), path.ok}, 2, nil},
				{"503 then 200", []http.HandlerFunc{statusResponder(http.StatusServiceUnavailable), path.ok}, 2, nil},
				{"500 twice then 200", []http.HandlerFunc{statusResponder(500), statusResponder(502), path.ok}, 3, nil},
				{"5xx exhausts the retries", []http.HandlerFunc{statusResponder(500)}, 3, ErrProviderError},
				{"429 exhausts the retries", []http.HandlerFunc{statusResponder(http.StatusTooManyRequests)}, 3, ErrRateLimited},
				{"400 is not retried", []http.HandlerFunc{statusResponder(http.StatusBadRequest), path.ok}, 1, ErrProviderError},
				{"401 is not retried", []http.HandlerFunc{statusResponder(http.StatusUnauthorized), path.ok}, 1, ErrAuthFailed},
				{"402 is not retried", []http.HandlerFunc{statusResponder(http.StatusPaymentRequired), path.ok}, 1, ErrProviderError},
				{"404 is not retried", []http.HandlerFunc{statusResponder(http.StatusNotFound), path.ok}, 1, ErrEndpointNotFound},
				{"a 200 that breaks is not retried", []http.HandlerFunc{path.broken, path.ok}, 1, errAny},
			} {
				t.Run(tc.name, func(t *testing.T) {
					run := runRetries(t, context.Background(), path, hosted, nil, tc.script...)
					if run.requests != tc.requests {
						t.Fatalf("server saw %d requests, want %d (err %v)", run.requests, tc.requests, run.err)
					}
					switch {
					case tc.want == nil && (run.err != nil || run.out.Text != "ok"):
						t.Fatalf("outcome %+v, %v; want the 200 reply", run.out, run.err)
					case tc.want == errAny && run.err == nil:
						t.Fatalf("outcome %+v; want the broken reply's error", run.out)
					case tc.want != nil && tc.want != errAny && !errors.Is(run.err, tc.want):
						t.Fatalf("err = %v, want %v", run.err, tc.want)
					}
					// Every attempt is its own egress request with its own journal row, every row
					// that began also finished, and a retried attempt records a failure.
					if got := run.journal.begun(); got != int(tc.requests) || run.journal.finished() != got {
						t.Fatalf("%d journal rows begun and %d finished for %d requests", got, run.journal.finished(), tc.requests)
					}
					for i := range int(tc.requests) - 1 {
						if got := run.journal.outcome(i); got != egress.OutcomeFailed {
							t.Fatalf("retried attempt %d recorded %q, want %q", i, got, egress.OutcomeFailed)
						}
					}
					wantSlept := hosted.Retries.Backoff[:tc.requests-1]
					if !slices.Equal(run.slept, wantSlept) {
						t.Fatalf("waits %v, want %v", run.slept, wantSlept)
					}
				})
			}
		})
	}
}

// errAny marks a case that must fail without naming the error.
var errAny = errors.New("any error")

// A connection that fails before any reply is a transient error: the retry reaches a server
// that started during the wait.
func TestRetriesADialError(t *testing.T) {
	for _, path := range adapterPaths() {
		t.Run(path.name, func(t *testing.T) {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := l.Addr().String()
			_ = l.Close()
			var requests atomic.Int32
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				path.ok(w, r)
			}))
			defer srv.Close()
			journal := &countingJournal{}
			base := "http://" + addr + "/v1"
			ep, err := egress.NewModelEndpoint(egress.ModelEndpointConfig{
				BaseURL:       base,
				AllowedRoutes: ResolveRoutes(path.preset, base).AllowedRoutes(),
				Journal:       journal,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer ep.Close()
			c := &Client{sleep: func(context.Context, time.Duration) error {
				ln, err := net.Listen("tcp", addr)
				if err != nil {
					return err
				}
				srv.Listener = ln
				srv.Start()
				return nil
			}}
			out, err := c.Step(context.Background(), ep, path.preset, base, model.LocalNative(), retryRequest(path.stream), nil, NewRedactor(nil, nil))
			if err != nil || out.Text != "ok" || requests.Load() != 1 || journal.begun() != 2 || journal.finished() != 2 {
				t.Fatalf("outcome %+v, %v; server saw %d requests, %d journal rows; want the retry to succeed", out, err, requests.Load(), journal.begun())
			}
		})
	}
}

// The retry rule: a connection that drops before any reply byte is sent again, even when the
// server read the whole request first. The second answer is used.
func TestRetriesAConnectionDroppedBeforeAnyReply(t *testing.T) {
	dropAfterRequest := func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			t.Errorf("read request: %v", err)
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}
	for _, path := range adapterPaths() {
		t.Run(path.name, func(t *testing.T) {
			run := runRetries(t, context.Background(), path, model.HostedNative(), nil, dropAfterRequest, path.ok)
			if run.err != nil || run.out.Text != "ok" || run.requests != 2 || len(run.slept) != 1 {
				t.Fatalf("outcome %+v, %v; server saw %d requests, waits %v; want the second answer", run.out, run.err, run.requests, run.slept)
			}
			if run.journal.begun() != 2 || run.journal.finished() != 2 || run.journal.outcome(0) != egress.OutcomeFailed {
				t.Fatalf("journal: %d begun, %d finished, first %q", run.journal.begun(), run.journal.finished(), run.journal.outcome(0))
			}
		})
	}
}

// A non-streaming reply is read under the endpoint's response limit, as egress.Do read it:
// a body over the limit returns ErrBodyTooLarge and records a failed outcome.
func TestPostBoundsTheReplyToTheEndpointLimit(t *testing.T) {
	for _, path := range adapterPaths() {
		if path.stream {
			continue
		}
		t.Run(path.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			path.ok(rec, httptest.NewRequest(http.MethodPost, "/", nil))
			size := int64(rec.Body.Len())
			for _, tc := range []struct {
				limit int64
				want  error
			}{{size, nil}, {size - 1, egress.ErrBodyTooLarge}} {
				srv := httptest.NewServer(path.ok)
				base := srv.URL + "/v1"
				journal := &countingJournal{}
				ep, err := egress.NewModelEndpoint(egress.ModelEndpointConfig{
					BaseURL:          base,
					AllowedRoutes:    ResolveRoutes(path.preset, base).AllowedRoutes(),
					Journal:          journal,
					MaxResponseBytes: tc.limit,
				})
				if err != nil {
					t.Fatal(err)
				}
				out, err := NewClient().Step(context.Background(), ep, path.preset, base, model.HostedNative(), retryRequest(false), nil, NewRedactor(nil, nil))
				ep.Close()
				srv.Close()
				if tc.want == nil && (err != nil || out.Text != "ok" || journal.outcome(0) != egress.OutcomeOK) {
					t.Fatalf("limit %d (body %d): outcome %+v, %v, journal %q; want the reply", tc.limit, size, out, err, journal.outcome(0))
				}
				if tc.want != nil && (!errors.Is(err, tc.want) || journal.outcome(0) != egress.OutcomeFailed) {
					t.Fatalf("limit %d (body %d): err %v, journal %q; want %v and a failed outcome", tc.limit, size, err, journal.outcome(0), tc.want)
				}
				if journal.begun() != 1 || journal.finished() != 1 {
					t.Fatalf("journal: %d begun, %d finished", journal.begun(), journal.finished())
				}
			}
		})
	}
}

// A reply that does not start within the response-header timeout is not retried: the
// provider may have received the request and still be running it.
func TestRetriesSkipAHeaderTimeout(t *testing.T) {
	for _, path := range adapterPaths() {
		t.Run(path.name, func(t *testing.T) {
			var requests atomic.Int32
			stepDone := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 1 {
					select {
					case <-r.Context().Done():
					case <-stepDone:
					}
					return
				}
				path.ok(w, r)
			}))
			defer srv.Close()
			base := srv.URL + "/v1"
			ep, err := egress.NewModelEndpoint(egress.ModelEndpointConfig{
				BaseURL:               base,
				AllowedRoutes:         ResolveRoutes(path.preset, base).AllowedRoutes(),
				Journal:               noopJournal{},
				ResponseHeaderTimeout: 200 * time.Millisecond,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer ep.Close()
			var slept int
			c := &Client{sleep: func(context.Context, time.Duration) error { slept++; return nil }}
			out, err := c.Step(context.Background(), ep, path.preset, base, model.HostedNative(), retryRequest(path.stream), nil, NewRedactor(nil, nil))
			close(stepDone)
			if !errors.Is(err, egress.ErrTimeout) || requests.Load() != 1 || slept != 0 {
				t.Fatalf("header timeout: outcome %+v, %v; server saw %d requests, %d waits; want ErrTimeout after one request", out, err, requests.Load(), slept)
			}
		})
	}
}

// A request that carries an x402 payment signature is sent once, so it is never paid twice.
func TestRetriesSkipAPaidRequest(t *testing.T) {
	for _, path := range adapterPaths() {
		t.Run(path.name, func(t *testing.T) {
			ctx := egress.WithPaymentSignature(context.Background(), "c2ln")
			run := runRetries(t, ctx, path, model.HostedNative(), nil, statusResponder(http.StatusServiceUnavailable), path.ok)
			if run.requests != 1 || !errors.Is(run.err, ErrProviderError) || len(run.slept) != 0 {
				t.Fatalf("paid request: %d requests, waits %v, err %v; want one request", run.requests, run.slept, run.err)
			}
		})
	}
}

// A context that ends during the wait ends the wait at once and stops the step.
func TestRetryWaitEndsWithTheContext(t *testing.T) {
	long := model.Profile{Wire: model.WireNative, Retries: model.Retries{Backoff: []time.Duration{time.Hour}}}
	for _, path := range adapterPaths() {
		t.Run(path.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cancelThenWait := func(ctx context.Context, d time.Duration) error {
				cancel()
				return sleepContext(ctx, d)
			}
			start := time.Now()
			run := runRetries(t, ctx, path, long, cancelThenWait, statusResponder(http.StatusServiceUnavailable), path.ok)
			if time.Since(start) > 10*time.Second {
				t.Fatalf("the wait outlived the context: %v", time.Since(start))
			}
			if run.requests != 1 || run.err != nil || !run.out.Stopped {
				t.Fatalf("canceled wait: %d requests, outcome %+v, %v; want Stopped after one request", run.requests, run.out, run.err)
			}
		})
	}
}

func TestSleepContext(t *testing.T) {
	if err := sleepContext(context.Background(), 0); err != nil {
		t.Fatalf("zero wait = %v", err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if err := sleepContext(canceled, time.Hour); !errors.Is(err, egress.ErrCanceled) || time.Since(start) > 5*time.Second {
		t.Fatalf("canceled wait = %v after %v", err, time.Since(start))
	}
	expired, cancel2 := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel2()
	if err := sleepContext(expired, time.Hour); !errors.Is(err, egress.ErrTimeout) {
		t.Fatalf("expired wait = %v", err)
	}
}

// The zero profile, which the settings test prompt uses, sends one request.
func TestZeroProfileSendsOneRequest(t *testing.T) {
	path := adapterPaths()[0]
	run := runRetries(t, context.Background(), path, model.Profile{}, nil, statusResponder(http.StatusServiceUnavailable), path.ok)
	if run.requests != 1 || !errors.Is(run.err, ErrProviderError) {
		t.Fatalf("zero profile: %d requests, %v", run.requests, run.err)
	}
}
