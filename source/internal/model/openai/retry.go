package openai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"accesslayer/internal/egress"
)

// poster sends the POST of one model step through egress. Before any reply byte arrived, it
// sends the request again after the next wait of backoff when the attempt failed with a
// connection that failed or dropped, or with HTTP 429 or HTTP 5xx. A failed or dropped
// connection is egress.ErrDialFailed, which egress also returns for a connection the server
// closed or reset before replying, so a dropped connection can follow a request the server
// received. A timeout is not retried: a non-streaming model sends its headers only after it
// finished generating, so a timeout can mean the provider is still running, and billing, the
// request. TLS, Tor, redirect and journal failures are not retried either. Each attempt is a
// new egress request with its own journal row; egress itself never retries (DA-12). A
// request that carries an x402 payment signature is sent once, so this layer never pays
// twice. Nothing is sent again once a 2xx reply arrived, so a stream that breaks is not
// retried.
type poster struct {
	ep      *egress.ModelEndpoint
	path    string
	backoff []time.Duration
	// sleep waits between attempts; nil means sleepContext.
	sleep func(context.Context, time.Duration) error
	// diag counts the attempts and marks the first stream event; nil records nothing.
	diag *stepDiag
}

// stream sends body and returns the reply of the last attempt, which the caller closes and
// classifies. A context that ends during a wait returns egress.ErrCanceled or
// egress.ErrTimeout, as a request that the context ended does.
func (p poster) stream(ctx context.Context, body []byte, accept string) (*egress.StreamResponse, error) {
	for attempt := 0; ; attempt++ {
		if p.diag != nil {
			p.diag.attempts++
		}
		resp, err := p.ep.DoStream(ctx, http.MethodPost, p.path, body, accept)
		again := attempt < len(p.backoff) && ctx.Err() == nil && egress.PaymentSignatureFrom(ctx) == ""
		switch {
		case err != nil:
			if !again || !errors.Is(err, egress.ErrDialFailed) {
				return nil, err
			}
		case again && retryableStatus(resp.StatusCode):
			resp.Body.SetOutcome(egress.OutcomeFailed)
			_ = resp.Body.Close()
		case resp.StatusCode == http.StatusPaymentRequired && resp.Payment.Required != "":
			resp.Body.SetOutcome(egress.OutcomeFailed)
			_ = resp.Body.Close()
			return nil, &PaymentRequiredError{Header: resp.Payment.Required, RequestURL: resp.Payment.RequestURL}
		default:
			return resp, nil
		}
		sleep := p.sleep
		if sleep == nil {
			sleep = sleepContext
		}
		if err := sleep(ctx, p.backoff[attempt]); err != nil {
			return nil, err
		}
	}
}

// post sends body for a JSON reply and reads the reply whole under the endpoint's response
// limit, as egress.ModelEndpoint.Do does.
func (p poster) post(ctx context.Context, body []byte) (*egress.Response, error) {
	resp, err := p.stream(ctx, body, "application/json")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	limit := p.ep.MaxResponseBytes()
	// A read error is already sanitized and recorded by the tracked stream.
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		resp.Body.SetOutcome(egress.OutcomeFailed)
		return nil, egress.ErrBodyTooLarge
	}
	return &egress.Response{StatusCode: resp.StatusCode, ContentType: resp.ContentType, Body: data, Payment: resp.Payment}, nil
}

func retryableStatus(code int) bool {
	return code == http.StatusTooManyRequests || code >= 500 && code <= 599
}

// sleepContext waits for d, and ends at once when ctx ends.
func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.Canceled) {
			return egress.ErrCanceled
		}
		return egress.ErrTimeout
	}
}
