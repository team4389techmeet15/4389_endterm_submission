package egress

import (
	"context"
	"net/http"
	"sync/atomic"
)

// x402 HTTP transport headers (x402 transports-v2/http.md, checked 2026-11-27; DA-51).
const (
	HeaderPaymentRequired  = "PAYMENT-REQUIRED"
	HeaderPaymentSignature = "PAYMENT-SIGNATURE"
	HeaderPaymentResponse  = "PAYMENT-RESPONSE"
	// MaxPaymentHeaderBytes bounds each x402 header value read or sent.
	MaxPaymentHeaderBytes = 16 << 10
)

type paymentSignatureKey struct{}

type paymentRequest struct {
	signature string
	target    string
	used      atomic.Bool
	result    PaymentResult
}

// PaymentResult holds response metadata for one signed HTTP attempt.
type PaymentResult struct {
	StatusCode int
	Response   string
}

// WithPaymentSignature returns a context whose next app-owned model, fetch or search
// request carries value as its PAYMENT-SIGNATURE header. Only a valid base64 value of at
// most MaxPaymentHeaderBytes is sent; anything else is dropped.
func WithPaymentSignature(ctx context.Context, value string) context.Context {
	ctx, _ = withPaymentSignature(ctx, "", value)
	return ctx
}

// WithPaymentRetry binds a signature to requestURL and captures the response headers.
// Read the returned result after the request completes, including on error.
func WithPaymentRetry(ctx context.Context, requestURL, value string) (context.Context, *PaymentResult) {
	return withPaymentSignature(ctx, requestURL, value)
}

func withPaymentSignature(ctx context.Context, requestURL, value string) (context.Context, *PaymentResult) {
	if !ValidPaymentHeader(value) {
		return ctx, &PaymentResult{}
	}
	p := &paymentRequest{signature: value, target: requestURL}
	return context.WithValue(ctx, paymentSignatureKey{}, p), &p.result
}

// PaymentSignatureFrom returns the PAYMENT-SIGNATURE value WithPaymentSignature set, or "".
func PaymentSignatureFrom(ctx context.Context) string { return paymentSignature(ctx) }

func paymentSignature(ctx context.Context) string {
	if p, _ := ctx.Value(paymentSignatureKey{}).(*paymentRequest); p != nil {
		return p.signature
	}
	return ""
}

// ValidPaymentHeader reports whether v is non-empty standard base64 (with or without
// padding) of at most MaxPaymentHeaderBytes.
func ValidPaymentHeader(v string) bool {
	if v == "" || len(v) > MaxPaymentHeaderBytes {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '+', c == '/', c == '=':
		default:
			return false
		}
	}
	return true
}

// PaymentHeaders are the x402 headers of one response, kept only when valid.
type PaymentHeaders struct {
	// Required is PAYMENT-REQUIRED, kept only on a 402 response.
	Required string
	// RequestURL is the request that received Required. Search queries are omitted.
	RequestURL string
	// Response is PAYMENT-RESPONSE (the settlement result).
	Response string
}

func readPaymentHeaders(purpose Purpose, req *http.Request, status int, h http.Header) PaymentHeaders {
	var out PaymentHeaders
	if !acceptsPayment(purpose, req.Method) {
		return out
	}
	if status == http.StatusPaymentRequired {
		if v := h.Get(HeaderPaymentRequired); ValidPaymentHeader(v) {
			out.Required = v
			out.RequestURL = paymentRequestURL(purpose, req)
		}
	}
	if v := h.Get(HeaderPaymentResponse); ValidPaymentHeader(v) {
		out.Response = v
	}
	return out
}

func paymentRequestURL(purpose Purpose, req *http.Request) string {
	target := *req.URL
	if purpose == PurposeSearch {
		target.RawQuery = ""
		target.ForceQuery = false
	}
	return target.String()
}

func acceptsPayment(purpose Purpose, method string) bool {
	return purpose == PurposeModel && method == http.MethodPost ||
		(purpose == PurposeFetch || purpose == PurposeSearch) && method == http.MethodGet
}

func roundTripWithPayment(ctx context.Context, purpose Purpose, transport *http.Transport, req *http.Request) (*http.Response, PaymentHeaders, error) {
	payment := setPaymentSignature(ctx, purpose, req)
	if payment != nil {
		// Go can replay a GET after a pooled connection closes and retry refused HTTP/2 streams.
		transport = transport.Clone()
		transport.DisableKeepAlives = true
		transport.ForceAttemptHTTP2 = false
		transport.Protocols = new(http.Protocols)
		transport.Protocols.SetHTTP1(true)
		transport.TLSNextProto = nil
		if transport.TLSClientConfig != nil {
			transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
		}
		defer transport.CloseIdleConnections()
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return nil, PaymentHeaders{}, err
	}
	headers := readPaymentHeaders(purpose, req, resp.StatusCode, resp.Header)
	if payment != nil {
		*payment = PaymentResult{StatusCode: resp.StatusCode, Response: headers.Response}
	}
	return resp, headers, nil
}

func setPaymentSignature(ctx context.Context, purpose Purpose, req *http.Request) *PaymentResult {
	p, _ := ctx.Value(paymentSignatureKey{}).(*paymentRequest)
	if p == nil || !acceptsPayment(purpose, req.Method) ||
		p.target != "" && p.target != paymentRequestURL(purpose, req) || !p.used.CompareAndSwap(false, true) {
		return nil
	}
	req.Header.Set(HeaderPaymentSignature, p.signature)
	return &p.result
}
