package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
)

// CorrelationID links an application request to its outbound egress journal rows.
// It carries only opaque identifiers, never prompts, URLs, or secrets.
type CorrelationID string

type correlationKey struct{}

// ErrInvalidCorrelationID is returned when a correlation ID is empty or unsafe.
var ErrInvalidCorrelationID = errors.New("invalid correlation id")

// NewCorrelationID generates a 128-bit cryptographically random hex identifier.
func NewCorrelationID() (CorrelationID, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return CorrelationID(hex.EncodeToString(raw[:])), nil
}

// Validate reports whether id is a safe ASCII identifier (1..64 bytes of [A-Za-z0-9_-]).
func (id CorrelationID) Validate() error {
	if len(id) == 0 || len(id) > 64 {
		return ErrInvalidCorrelationID
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		ok := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-' || c == '_'
		if !ok {
			return ErrInvalidCorrelationID
		}
	}
	return nil
}

// WithRef returns a child context carrying the given CorrelationID.
func WithRef(ctx context.Context, id CorrelationID) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, correlationKey{}, id)
}

// RefOf extracts the CorrelationID from ctx, or returns "" when absent.
func RefOf(ctx context.Context) CorrelationID {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(correlationKey{}).(CorrelationID)
	return id
}
