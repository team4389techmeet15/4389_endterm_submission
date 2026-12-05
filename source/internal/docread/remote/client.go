package remote

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"accesslayer/internal/docread"
)

// Poster sends one JSON request to a helper route and returns the status and the body.
// The app's egress handle for the helper's loopback port implements it.
type Poster interface {
	Post(ctx context.Context, path string, body []byte) (status int, respBody []byte, err error)
}

// Client reads documents through the helper. Its methods match docread.Reader's.
type Client struct {
	p   Poster
	key []byte
}

// NewClient returns a client that authenticates with key, 32 bytes.
func NewClient(p Poster, key []byte) (*Client, error) {
	if len(key) != 32 {
		return nil, errors.New("docreader: the session key must be 32 bytes")
	}
	return &Client{p: p, key: append([]byte(nil), key...)}, nil
}

// ReadTextLayer is docread.Reader.ReadTextLayer in the helper.
func (c *Client) ReadTextLayer(ctx context.Context, data []byte) (*docread.Document, error) {
	r, err := c.read(ctx, readRequest{Op: OpTextLayer, Data: data})
	if err != nil {
		return nil, err
	}
	return r.Document, nil
}

// ReadOCR is docread.Reader.ReadOCR in the helper.
func (c *Client) ReadOCR(ctx context.Context, data []byte, pages []int, total int) (*docread.Document, error) {
	r, err := c.read(ctx, readRequest{Op: OpOCR, Data: data, Pages: pages, Total: total})
	if err != nil {
		return nil, err
	}
	return r.Document, nil
}

// ReadPage is docread.Reader.ReadPage in the helper.
func (c *Client) ReadPage(ctx context.Context, data []byte, page, dpi int) (*docread.Page, error) {
	r, err := c.read(ctx, readRequest{Op: OpPage, Data: data, Page: page, DPI: dpi})
	if err != nil {
		return nil, err
	}
	return r.Page, nil
}

// ReadEnhancedImage is docread.Reader.ReadEnhancedImage in the helper.
func (c *Client) ReadEnhancedImage(ctx context.Context, data []byte, scale int) (*docread.Page, error) {
	r, err := c.read(ctx, readRequest{Op: OpEnhanced, Data: data, Scale: scale})
	if err != nil {
		return nil, err
	}
	return r.Page, nil
}

// Close releases nothing: the helper keeps its compiled module for the next read.
func (c *Client) Close(context.Context) error { return nil }

func (c *Client) challenge(ctx context.Context) (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	client := hex.EncodeToString(raw)
	body, _ := json.Marshal(challengeRequest{ClientNonce: client})
	status, resp, err := c.p.Post(ctx, ChallengePath, body)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if status != 200 {
		return "", ErrProtocol
	}
	var ch challengeResponse
	if err := strict(resp, &ch); err != nil || len(ch.ServerNonce) != 32 {
		return "", ErrProtocol
	}
	if !hmac.Equal([]byte(mac(c.key, labelHelper, client, ch.ServerNonce)), []byte(ch.Proof)) {
		return "", ErrAuth
	}
	return ch.ServerNonce, nil
}

func (c *Client) read(ctx context.Context, req readRequest) (*readResult, error) {
	if len(req.Data) > docread.MaxBytes {
		return nil, docread.ErrTooLarge
	}
	nonce, err := c.challenge(ctx)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	body, _ := json.Marshal(signed{ServerNonce: nonce, Payload: string(payload), MAC: mac(c.key, labelRequest, nonce, digest(string(payload)))})
	status, resp, err := c.p.Post(ctx, ReadPath, body)
	if err != nil {
		if ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return nil, ctx.Err()
			}
			return nil, docread.ErrTimeout
		}
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if status != 200 {
		return nil, ErrProtocol
	}
	var env signed
	if err := strict(resp, &env); err != nil {
		return nil, ErrProtocol
	}
	if !hmac.Equal([]byte(mac(c.key, labelResult, nonce, digest(env.Payload))), []byte(env.MAC)) {
		return nil, ErrAuth
	}
	var res readResult
	if err := strict([]byte(env.Payload), &res); err != nil {
		return nil, ErrProtocol
	}
	if res.Error != "" {
		return nil, codeError(res.Error)
	}
	if (req.Op == OpTextLayer || req.Op == OpOCR) != (res.Document != nil) || (res.Document == nil) == (res.Page == nil) {
		return nil, ErrProtocol
	}
	return &res, nil
}

func strict(data []byte, v any) error {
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
