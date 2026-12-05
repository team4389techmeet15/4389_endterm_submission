// Package remote is the protocol between the app and the document reader helper
// (cmd/docreader, Proposal DA-140). The helper runs internal/docread in its own sandboxed
// process, so the app never compiles WebAssembly and needs no permission for executable
// memory.
//
// It follows the privacy detector's protocol (internal/privacy/detect): every call starts
// with a challenge that the helper answers with an HMAC under the session key before the
// app sends the document, and the request and the result each carry an HMAC under that
// key. The key reaches the helper on an inherited pipe (cmd/helperhost). The document
// itself is not encrypted on the loopback socket.
package remote

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"

	"accesslayer/internal/docread"
)

// Routes of the helper.
const (
	ChallengePath = "/v1/challenge"
	ReadPath      = "/v1/read"
)

// The operations of a read request, one per docread.Reader method.
const (
	OpTextLayer = "text_layer"
	OpOCR       = "ocr"
	OpPage      = "page"
	OpEnhanced  = "enhanced"
)

// Error codes a result may carry instead of a reading. Each maps to a docread error.
const (
	codeTooLarge      = "too_large"
	codeUnreadable    = "unreadable"
	codeTimeout       = "timeout"
	codeCannotEnhance = "cannot_enhance"
	codeFailed        = "failed"
)

// Limits on the wire. A request carries the document in base64.
const (
	MaxRequestBytes  = (docread.MaxBytes/3+1)*4 + 64<<10
	MaxResponseBytes = 32 << 20
)

// MAC labels, so a MAC for one message never verifies as another.
const (
	labelHelper  = "accesslayer-docreader/v1/helper"
	labelRequest = "accesslayer-docreader/v1/request"
	labelResult  = "accesslayer-docreader/v1/result"
)

var (
	// ErrAuth means the other side cannot prove it holds the session key.
	ErrAuth = errors.New("docreader: authentication failed")
	// ErrProtocol means a malformed message.
	ErrProtocol = errors.New("docreader: malformed message")
	// ErrUnavailable means the helper did not answer.
	ErrUnavailable = errors.New("docreader: the document reader is not reachable")
)

type challengeRequest struct {
	ClientNonce string `json:"client_nonce"`
}

type challengeResponse struct {
	ServerNonce string `json:"server_nonce"`
	Proof       string `json:"proof"`
}

// signed carries a payload, the JSON of a readRequest or a readResult, and its MAC.
type signed struct {
	ServerNonce string `json:"server_nonce,omitempty"`
	Payload     string `json:"payload"`
	MAC         string `json:"mac"`
}

type readRequest struct {
	Op    string `json:"op"`
	Data  []byte `json:"data"`
	Pages []int  `json:"pages,omitempty"`
	Total int    `json:"total,omitempty"`
	Page  int    `json:"page,omitempty"`
	DPI   int    `json:"dpi,omitempty"`
	Scale int    `json:"scale,omitempty"`
}

type readResult struct {
	Error    string            `json:"error,omitempty"`
	Document *docread.Document `json:"document,omitempty"`
	Page     *docread.Page     `json:"page,omitempty"`
}

func mac(key []byte, parts ...string) string {
	h := hmac.New(sha256.New, key)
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

func errorCode(err error) string {
	switch {
	case errors.Is(err, docread.ErrTooLarge):
		return codeTooLarge
	case errors.Is(err, docread.ErrUnreadable):
		return codeUnreadable
	case errors.Is(err, docread.ErrTimeout):
		return codeTimeout
	case errors.Is(err, docread.ErrCannotEnhance):
		return codeCannotEnhance
	}
	return codeFailed
}

func codeError(code string) error {
	switch code {
	case codeTooLarge:
		return docread.ErrTooLarge
	case codeUnreadable:
		return docread.ErrUnreadable
	case codeTimeout:
		return docread.ErrTimeout
	case codeCannotEnhance:
		return docread.ErrCannotEnhance
	}
	return errors.New("docreader: the document could not be read")
}
