// Package rpc implements a strict read-only Ethereum JSON-RPC 2.0 client and a
// separate purpose-isolated broadcast client, both bound exclusively to
// capability handles from internal/egress (DA-12, DA-13).
package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"accesslayer/internal/egress"
)

const (
	maxRequestBytes  = 64 << 10
	maxResponseBytes = 4 << 20
)

var (
	// ErrEndpoint indicates a missing, nil, or wrong-purpose capability RPCEndpoint handle.
	ErrEndpoint = errors.New("chain RPC: invalid endpoint")
	// ErrMethod indicates a JSON-RPC method outside the read-only allow-list.
	ErrMethod = errors.New("chain RPC: method is not allowed")
	// ErrUnavailable indicates a transport or network failure reaching the RPC.
	ErrUnavailable = errors.New("chain RPC: unavailable")
	// ErrBatchRefused is CallBatchStrict's answer when the RPC does not take batch arrays.
	ErrBatchRefused = errors.New("chain RPC: batch requests refused")
	// ErrResponse indicates a malformed, oversized, or mismatched JSON-RPC envelope.
	ErrResponse = errors.New("chain RPC: invalid response")
	// ErrRemote indicates the RPC returned a JSON-RPC error object (see RemoteError.Code).
	ErrRemote = errors.New("chain RPC: remote error")
	// ErrAuthFailed indicates an HTTP 401 or 403 response from the RPC endpoint.
	ErrAuthFailed = errors.New("chain RPC: authentication failed")
	// ErrRateLimited indicates an HTTP 429 response from the RPC endpoint.
	ErrRateLimited = errors.New("chain RPC: rate limited")
	// ErrHTTPStatus indicates a non-200 HTTP response from the RPC endpoint.
	ErrHTTPStatus = errors.New("chain RPC: unexpected HTTP status")
	// ErrInvalidSignedTx indicates a malformed signed raw transaction hex payload.
	ErrInvalidSignedTx = errors.New("chain RPC: invalid signed transaction hex")
)

// RemoteError represents a JSON-RPC 2.0 error response with untrusted message text stripped (DA-13).
// Data holds the revert data of a failed call (code 3, or -32000 on some nodes) when the
// node sent it as hex of at most maxRevertData bytes. It is bytes for a selector check and
// never text: Error() never shows it.
type RemoteError struct {
	Code int
	Data []byte
}

// RevertData returns the revert data of a failed contract call, or nil.
func (e *RemoteError) RevertData() []byte {
	if e == nil || (e.Code != revertCode && e.Code != revertCodeAlt) {
		return nil
	}
	return e.Data
}

func (e *RemoteError) Error() string {
	return fmt.Sprintf("chain RPC: remote error (code %d)", e.Code)
}

func (e *RemoteError) Unwrap() error {
	return ErrRemote
}

// HTTPStatusError represents a non-200 HTTP response from the RPC endpoint with upstream body stripped.
type HTTPStatusError struct {
	StatusCode int
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("chain RPC: HTTP status %d", e.StatusCode)
}

func (e *HTTPStatusError) Unwrap() error {
	switch e.StatusCode {
	case 401, 403:
		return ErrAuthFailed
	case 429:
		return ErrRateLimited
	default:
		return ErrHTTPStatus
	}
}

// Strict 20-method read-only JSON-RPC allow-list (DA-13).
// Write/broadcast methods (eth_sendRawTransaction, eth_sendTransaction, signing)
// are strictly excluded from the read Client.
var readMethods = map[string]bool{
	"eth_chainId":               true,
	"eth_blockNumber":           true,
	"eth_getBlockByNumber":      true,
	"eth_getBlockByHash":        true,
	"eth_getBalance":            true,
	"eth_getCode":               true,
	"eth_getStorageAt":          true,
	"eth_getTransactionCount":   true,
	"eth_call":                  true,
	"eth_estimateGas":           true,
	"eth_feeHistory":            true,
	"eth_gasPrice":              true,
	"eth_maxPriorityFeePerGas":  true,
	"eth_getLogs":               true,
	"eth_getTransactionByHash":  true,
	"eth_getTransactionReceipt": true,
	"eth_getBlockReceipts":      true, // the contract watcher's wallet activity (DA-99)
	"eth_createAccessList":      true,
	"eth_simulateV1":            true,
	"eth_config":                true,
	"net_version":               true,
}

// AllowedRead reports whether method is permitted on the read-only RPC client.
func AllowedRead(method string) bool { return readMethods[method] }

// Poster is the narrow transport capability satisfied by *egress.RPCEndpoint.
type Poster interface {
	PostJSON(ctx context.Context, body []byte) (*egress.Response, error)
}

// BatchCall describes one allow-listed read-only JSON-RPC 2.0 request in a batch.
type BatchCall struct {
	Method string
	Args   []any
}

// BatchResult holds the raw JSON result or typed error for one call in a batch.
type BatchResult struct {
	Result json.RawMessage
	Err    error
}

type jsonRPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      uint64 `json:"id"`
	Method  string `json:"method"`
	Params  []any  `json:"params"`
}

// Client is a strict read-only JSON-RPC 2.0 client bound to one egress.RPCEndpoint.
type Client struct {
	ep      Poster
	next    atomic.Uint64
	noBatch atomic.Bool
}

// New binds a read-only JSON-RPC client strictly to a capability *egress.RPCEndpoint
// with PurposeRPC or PurposeSim (broadcast endpoints are refused).
func New(ep *egress.RPCEndpoint) (*Client, error) {
	if ep == nil {
		return nil, ErrEndpoint
	}
	if ep.Purpose() == egress.PurposeBroadcast {
		return nil, fmt.Errorf("%w: %w", ErrEndpoint, egress.ErrInvalidPurpose)
	}
	return &Client{ep: ep}, nil
}

func newWithPoster(p Poster) (*Client, error) {
	if p == nil {
		return nil, ErrEndpoint
	}
	return &Client{ep: p}, nil
}

// Call executes one allow-listed read-only JSON-RPC 2.0 request and returns its raw JSON result.
// Untrusted upstream error messages and HTTP bodies are never included in returned errors.
func (c *Client) Call(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
	raw, err := c.callOnce(ctx, method, args...)
	// Public RPCs balance requests across nodes that lag each other by a block, so a
	// simulation pinned to a head another node just reported can fail with -32000 "block
	// not found" (seen on a public Sepolia endpoint on 2026-11-29: 13 of 24 attempts). A
	// simulation is a read with no effect, and a call that reverts is reported inside its
	// result, not as this top-level error, so a short retry cannot hide a failing
	// transaction. Only eth_simulateV1 retries, at most twice.
	for attempt := 1; attempt <= simRetries && method == "eth_simulateV1" && isLaggingNodeError(err); attempt++ {
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(time.Duration(attempt) * simRetryDelay):
		}
		raw, err = c.callOnce(ctx, method, args...)
	}
	// Metered providers limit requests per second, and a burst of reads such as an allowance
	// scan's eth_getLogs calls crosses it. A read has no effect, so it waits and tries again.
	for attempt := 1; attempt <= rateLimitRetries && isRateLimited(err); attempt++ {
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(time.Duration(attempt) * rateLimitDelay):
		}
		raw, err = c.callOnce(ctx, method, args...)
	}
	return raw, err
}

// Retry bounds of a read the provider refused for its rate limit: waits of 1 s, then 2 s.
const rateLimitRetries = 2

var rateLimitDelay = time.Second // a var so tests can shorten it

// isRateLimited is an HTTP 429 or JSON-RPC -32005 "limit exceeded".
func isRateLimited(err error) bool {
	var re *RemoteError
	return errors.Is(err, ErrRateLimited) || (errors.As(err, &re) && re.Code == -32005)
}

// Retry bounds of a simulation that a lagging node refused.
const (
	simRetries    = 2
	simRetryDelay = 700 * time.Millisecond
)

// isLaggingNodeError is a top-level -32000 with no revert data: the shape of a node that
// does not have the requested block yet.
func isLaggingNodeError(err error) bool {
	var re *RemoteError
	return errors.As(err, &re) && re.Code == -32000 && len(re.Data) == 0
}

func (c *Client) callOnce(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
	if c == nil || c.ep == nil {
		return nil, ErrEndpoint
	}
	if !AllowedRead(method) {
		return nil, ErrMethod
	}

	params := args
	if params == nil {
		params = []any{}
	}
	id := c.next.Add(1)
	body, err := json.Marshal(jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	})
	if err != nil || len(body) > maxRequestBytes {
		return nil, ErrResponse
	}

	resp, err := c.ep.PostJSON(ctx, body)
	if err != nil {
		return nil, mapTransportError(err)
	}
	if resp == nil {
		return nil, ErrUnavailable
	}
	if resp.StatusCode != 200 {
		return nil, &HTTPStatusError{StatusCode: resp.StatusCode}
	}
	if len(resp.Body) > maxResponseBytes {
		return nil, ErrResponse
	}
	return decodeResponse(resp.Body, id)
}

// CallBatch executes allow-listed read-only JSON-RPC 2.0 calls as one JSON-RPC
// batch array. If the upstream RPC refuses batch arrays (via HTTP 400/405/415/422
// or a single JSON-RPC error object in place of an array), Client permanently
// falls back to sequential single calls for this and future batches.
//
// Malformed JSON-RPC batch arrays (duplicate keys, mismatched/missing/duplicate IDs,
// trailing data) fail immediately with ErrResponse without retrying.
func (c *Client) CallBatch(ctx context.Context, calls []BatchCall) ([]BatchResult, error) {
	return c.callBatch(ctx, calls, true)
}

// CallBatchStrict is CallBatch without the fallback to single calls: when the RPC does
// not take batch arrays, now or before, it sends nothing more and returns ErrBatchRefused.
// A caller that batches only to save requests uses it, so a refusal costs one request.
func (c *Client) CallBatchStrict(ctx context.Context, calls []BatchCall) ([]BatchResult, error) {
	return c.callBatch(ctx, calls, false)
}

func (c *Client) callBatch(ctx context.Context, calls []BatchCall, sequential bool) ([]BatchResult, error) {
	if c == nil || c.ep == nil {
		return nil, ErrEndpoint
	}
	if len(calls) == 0 {
		return nil, nil
	}
	for _, cl := range calls {
		if !AllowedRead(cl.Method) {
			return nil, ErrMethod
		}
	}
	if !sequential && c.noBatch.Load() {
		return nil, ErrBatchRefused
	}
	if len(calls) == 1 || c.noBatch.Load() {
		return c.callSequential(ctx, calls)
	}

	reqs := make([]jsonRPCRequest, len(calls))
	ids := make([]uint64, len(calls))
	for i, cl := range calls {
		params := cl.Args
		if params == nil {
			params = []any{}
		}
		id := c.next.Add(1)
		ids[i] = id
		reqs[i] = jsonRPCRequest{
			JSONRPC: "2.0",
			ID:      id,
			Method:  cl.Method,
			Params:  params,
		}
	}
	body, err := json.Marshal(reqs)
	if err != nil {
		return nil, ErrResponse
	}
	if len(body) > maxRequestBytes {
		if !sequential {
			return nil, ErrBatchRefused
		}
		return c.callSequential(ctx, calls)
	}

	resp, err := c.ep.PostJSON(ctx, body)
	if err != nil {
		return nil, mapTransportError(err)
	}
	if resp == nil {
		return nil, ErrUnavailable
	}
	if resp.StatusCode != 200 {
		switch resp.StatusCode {
		case 400, 405, 415, 422:
			c.noBatch.Store(true)
			if !sequential {
				return nil, ErrBatchRefused
			}
			return c.callSequential(ctx, calls)
		default:
			return nil, &HTTPStatusError{StatusCode: resp.StatusCode}
		}
	}
	if len(resp.Body) > maxResponseBytes {
		return nil, ErrResponse
	}

	trimmed := bytes.TrimSpace(resp.Body)
	if len(trimmed) == 0 {
		return nil, ErrResponse
	}
	if trimmed[0] == '{' {
		if isBatchRefusalObject(trimmed) {
			c.noBatch.Store(true)
			if !sequential {
				return nil, ErrBatchRefused
			}
			return c.callSequential(ctx, calls)
		}
		return nil, ErrResponse
	}
	return decodeBatchResponse(trimmed, ids)
}

func (c *Client) callSequential(ctx context.Context, calls []BatchCall) ([]BatchResult, error) {
	out := make([]BatchResult, len(calls))
	for i, cl := range calls {
		res, err := c.Call(ctx, cl.Method, cl.Args...)
		if err != nil {
			var rem *RemoteError
			if errors.As(err, &rem) {
				out[i] = BatchResult{Err: rem}
				continue
			}
			return nil, err
		}
		out[i] = BatchResult{Result: res}
	}
	return out, nil
}

// BroadcastClient submits signed transactions strictly over a PurposeBroadcast
// capability handle (ensuring fresh per-broadcast Tor circuits on public RPCs).
type BroadcastClient struct {
	ep   Poster
	next atomic.Uint64
}

// NewBroadcast binds a BroadcastClient strictly to an *egress.RPCEndpoint whose
// Purpose() == egress.PurposeBroadcast. Passing a PurposeRPC or PurposeSim
// endpoint is refused with ErrEndpoint / egress.ErrInvalidPurpose.
func NewBroadcast(ep *egress.RPCEndpoint) (*BroadcastClient, error) {
	if ep == nil {
		return nil, ErrEndpoint
	}
	if ep.Purpose() != egress.PurposeBroadcast {
		return nil, fmt.Errorf("%w: %w", ErrEndpoint, egress.ErrInvalidPurpose)
	}
	return &BroadcastClient{ep: ep}, nil
}

// SendRawTransaction submits a 0x-prefixed signed RLP/EIP-2718 transaction hex
// string via eth_sendRawTransaction and returns the validated 32-byte lowercase
// transaction hash.
func (b *BroadcastClient) SendRawTransaction(ctx context.Context, signedTxHex string) (string, error) {
	if b == nil || b.ep == nil {
		return "", ErrEndpoint
	}
	if !isValidHexBytes(signedTxHex) {
		return "", ErrInvalidSignedTx
	}

	id := b.next.Add(1)
	body, err := json.Marshal(jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  "eth_sendRawTransaction",
		Params:  []any{signedTxHex},
	})
	if err != nil || len(body) > maxRequestBytes {
		return "", ErrResponse
	}

	resp, err := b.ep.PostJSON(ctx, body)
	if err != nil {
		return "", mapTransportError(err)
	}
	if resp == nil {
		return "", ErrUnavailable
	}
	if resp.StatusCode != 200 {
		return "", &HTTPStatusError{StatusCode: resp.StatusCode}
	}
	if len(resp.Body) > maxResponseBytes {
		return "", ErrResponse
	}

	raw, err := decodeResponse(resp.Body, id)
	if err != nil {
		return "", err
	}
	var hash string
	if err := json.Unmarshal(raw, &hash); err != nil || !isValidHashHex(hash) {
		return "", ErrResponse
	}
	return "0x" + strings.ToLower(hash[2:]), nil
}

func isValidHexBytes(s string) bool {
	if len(s) < 4 || len(s)%2 != 0 || s[0] != '0' || s[1] != 'x' {
		return false
	}
	for i := 2; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func isValidHashHex(s string) bool {
	if len(s) != 66 || s[0] != '0' || s[1] != 'x' {
		return false
	}
	for i := 2; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func mapTransportError(err error) error {
	switch {
	case errors.Is(err, egress.ErrTorDown),
		errors.Is(err, egress.ErrInvalidTorSOCKS),
		errors.Is(err, egress.ErrInvalidPurpose),
		errors.Is(err, egress.ErrNonPublic),
		errors.Is(err, egress.ErrRedirectRefused),
		errors.Is(err, egress.ErrBodyTooLarge),
		errors.Is(err, egress.ErrJournalFailed),
		errors.Is(err, egress.ErrCanceled),
		errors.Is(err, egress.ErrTimeout),
		errors.Is(err, egress.ErrTLSFailed),
		errors.Is(err, egress.ErrDialFailed),
		errors.Is(err, egress.ErrInvalidURL):
		return err
	case errors.Is(err, context.Canceled):
		return egress.ErrCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return egress.ErrTimeout
	default:
		return ErrUnavailable
	}
}
