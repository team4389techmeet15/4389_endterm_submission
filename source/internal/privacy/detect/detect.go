// Package detect is the client for the local privacy detector helper. The helper runs
// outside the app on a loopback port and only proposes spans: the app decides what to
// mask. Every call starts with a challenge that the helper must answer with the pairing
// key before the app sends any text, and both messages carry a MAC under that key. The
// text itself is not encrypted on the loopback socket.
package detect

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"unicode/utf8"

	"accesslayer/internal/egress"
)

// Pinned model and policy. The helper reports both and the client refuses any other.
const (
	ModelID       = "jungroo-ai/redefiner-0.8b"
	ModelRevision = "54c7b831c1020ba1a6712f31dec8ff5ded7ee607"
	// PolicySHA256 is the policy ID that scripts/detector/server.py reports: the SHA-256 of
	// policy.txt, a newline, and the label mapping as sorted JSON.
	PolicySHA256 = "be17281fbcc143eaa019fc848e84b91adbd49e381a9e28f916ef674ce48f3078"
	// Threshold is the minimum confidence the app accepts.
	Threshold = 0.5
)

// Kinds are the span types the helper may return.
var Kinds = map[string]bool{
	"person": true, "email": true, "phone": true, "street_address": true,
	"account_id": true, "order_id": true, "contact_alias": true, "wallet_alias": true,
}

var (
	// ErrNotPaired is returned when no pairing key is configured.
	ErrNotPaired = errors.New("detect: detector is not paired")
	// ErrUnreachable is returned when the helper does not answer.
	ErrUnreachable = errors.New("detect: detector helper is not reachable")
	// ErrNotReady is returned while the helper is still loading its model.
	ErrNotReady = errors.New("detect: detector helper is loading")
	// ErrAuth is returned when the helper cannot prove it holds the pairing key.
	ErrAuth = errors.New("detect: detector helper failed authentication")
	// ErrPolicyMismatch is returned when the helper runs another model or policy.
	ErrPolicyMismatch = errors.New("detect: detector helper runs an unpinned model or policy")
	// ErrResponse is returned for a malformed or unauthenticated helper response.
	ErrResponse = errors.New("detect: invalid detector response")
)

// Span is one proposed private span. Start and End are byte offsets into the text.
type Span struct {
	Start      int
	End        int
	Type       string
	Confidence float64
}

// Status describes the helper after a successful challenge.
type Status struct {
	Model  string
	Policy string
}

// Poster sends one request to a detector route.
type Poster interface {
	Post(ctx context.Context, relPath string, body []byte) (*egress.Response, error)
}

// Client talks to one paired helper.
type Client struct {
	ep  Poster
	key []byte
}

// New returns a client for ep that authenticates with key.
func New(ep Poster, key []byte) (*Client, error) {
	if len(key) < 32 {
		return nil, ErrNotPaired
	}
	return &Client{ep: ep, key: append([]byte(nil), key...)}, nil
}

// ParseKey decodes a pairing token as printed by the helper.
func ParseKey(token string) ([]byte, error) {
	key, err := hex.DecodeString(token)
	if err != nil || len(key) != 32 {
		return nil, errors.New("detect: pairing token must be 64 hex characters")
	}
	return key, nil
}

func (c *Client) mac(parts ...string) string {
	h := hmac.New(sha256.New, c.key)
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

type challengeResponse struct {
	ServerNonce string `json:"server_nonce"`
	Ready       bool   `json:"ready"`
	Model       string `json:"model"`
	Policy      string `json:"policy"`
	Proof       string `json:"proof"`
}

func (c *Client) challenge(ctx context.Context) (string, Status, error) {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", Status{}, err
	}
	clientNonce := hex.EncodeToString(nonce)
	body, _ := json.Marshal(map[string]string{"client_nonce": clientNonce})
	resp, err := c.ep.Post(ctx, egress.DetectorChallengePath, body)
	if err != nil {
		return "", Status{}, fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	if resp.StatusCode != 200 {
		return "", Status{}, fmt.Errorf("%w: challenge status %d", ErrResponse, resp.StatusCode)
	}
	var ch challengeResponse
	if err := strictDecode(resp.Body, &ch); err != nil || len(ch.ServerNonce) != 32 {
		return "", Status{}, ErrResponse
	}
	ready := "false"
	if ch.Ready {
		ready = "true"
	}
	want := c.mac("verity-detector/v1/helper", clientNonce, ch.ServerNonce, ch.Model, ch.Policy, ready)
	if !hmac.Equal([]byte(want), []byte(ch.Proof)) {
		return "", Status{}, ErrAuth
	}
	st := Status{Model: ch.Model, Policy: ch.Policy}
	if ch.Model != ModelID+"@"+ModelRevision || ch.Policy != PolicySHA256 {
		return "", st, ErrPolicyMismatch
	}
	if !ch.Ready {
		return "", st, ErrNotReady
	}
	return ch.ServerNonce, st, nil
}

// Check runs the challenge alone and reports the helper state without sending text.
func (c *Client) Check(ctx context.Context) (Status, error) {
	_, st, err := c.challenge(ctx)
	return st, err
}

type signed struct {
	ServerNonce string `json:"server_nonce,omitempty"`
	Payload     string `json:"payload"`
	MAC         string `json:"mac"`
}

type result struct {
	Results [][]struct {
		Start      int     `json:"start"`
		End        int     `json:"end"`
		Label      string  `json:"label"`
		Confidence float64 `json:"confidence"`
	} `json:"results"`
}

// Detect returns the proposed spans for each text, in byte offsets.
func (c *Client) Detect(ctx context.Context, texts []string) ([][]Span, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	serverNonce, _, err := c.challenge(ctx)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(texts)
	if err != nil {
		return nil, err
	}
	body, _ := json.Marshal(signed{
		ServerNonce: serverNonce,
		Payload:     string(payload),
		MAC:         c.mac("verity-detector/v1/request", serverNonce, digest(string(payload))),
	})
	resp, err := c.ep.Post(ctx, egress.DetectorDetectPath, body)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("%w: detect status %d", ErrResponse, resp.StatusCode)
	}
	var env signed
	if err := strictDecode(resp.Body, &env); err != nil {
		return nil, ErrResponse
	}
	want := c.mac("verity-detector/v1/result", serverNonce, digest(env.Payload))
	if !hmac.Equal([]byte(want), []byte(env.MAC)) {
		return nil, ErrAuth
	}
	var res result
	if err := strictDecode([]byte(env.Payload), &res); err != nil || len(res.Results) != len(texts) {
		return nil, ErrResponse
	}
	out := make([][]Span, len(texts))
	for i, spans := range res.Results {
		offsets := runeOffsets(texts[i])
		for _, s := range spans {
			if s.Start < 0 || s.End > len(offsets)-1 || s.Start >= s.End || !Kinds[s.Label] ||
				math.IsNaN(s.Confidence) || s.Confidence < 0 || s.Confidence > 1 {
				return nil, fmt.Errorf("%w: span [%d,%d) %q", ErrResponse, s.Start, s.End, s.Label)
			}
			out[i] = append(out[i], Span{Start: offsets[s.Start], End: offsets[s.End], Type: s.Label, Confidence: s.Confidence})
		}
	}
	return out, nil
}

// runeOffsets maps each code-point index of text, plus its end, to a byte offset.
func runeOffsets(text string) []int {
	out := make([]int, 0, utf8.RuneCountInString(text)+1)
	for i := range text {
		out = append(out, i)
	}
	return append(out, len(text))
}

func strictDecode(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing data")
	}
	return nil
}
