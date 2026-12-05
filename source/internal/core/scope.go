package core

import "context"

type scopeKey struct{}

// WithScope returns a child context whose outbound requests belong to the user-visible
// unit of work id: a chat turn, or a payment named by the id of the turn that proposed it,
// or a grant request named by its wallet operation id. The egress journal stores it next to
// each request. An id that is not 1..64 bytes of [A-Za-z0-9_-] clears the scope instead, so
// a request is never filed under the parent's unit by mistake.
func WithScope(ctx context.Context, id string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if !ValidScope(id) {
		id = ""
	}
	return context.WithValue(ctx, scopeKey{}, id)
}

// ScopeFrom returns the scope id of ctx, or "" outside any scope.
func ScopeFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(scopeKey{}).(string)
	return id
}

// ValidScope reports whether id is a safe scope id: 1..64 bytes of [A-Za-z0-9_-].
func ValidScope(id string) bool {
	return CorrelationID(id).Validate() == nil
}
