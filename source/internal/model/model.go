// Package model holds the provider-agnostic types for one model step and a
// checker for the JSON-schema subset that tool schemas use.
// It makes no network calls; provider adapters live in subpackages.
package model

import (
	"encoding/json"
	"errors"
)

// Role is the author of one history message.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// Call is one tool call. ID is minted by the turn, never taken from a provider.
type Call struct {
	ID   string
	Name string
	Args json.RawMessage
}

// Message is one history entry.
// A user message carries Text. An assistant message carries Text, Calls, or both.
// A tool message carries the CallID of an earlier assistant call and its Result.
type Message struct {
	Role   Role
	Text   string
	Calls  []Call
	CallID string
	Result json.RawMessage
}

// Tool is one static catalog entry.
type Tool struct {
	Name        string
	Description string
	Params      json.RawMessage
}

// Request is the input to one model step.
type Request struct {
	ModelID string
	System  string
	History []Message
	// Catalog is the tool list of the turn: stable, ordered and the same on every step.
	// The reply choice of the grammar wire is implicit and never listed.
	Catalog        []Tool
	MaxOutputBytes int
	Stream         bool
	// PriorMessages is the number of leading History messages that replay earlier turns.
	// They stay the same on every step of the turn, so an adapter may mark their end as a
	// prompt-cache breakpoint.
	PriorMessages int
	// CacheKey is a stable key for the conversation, for providers that route prompt
	// caching by a key. It names no user and no conversation outside this app.
	CacheKey string
}

// ErrContextLength reports a provider that refused the prompt because it does not fit the
// model's context window. Adapters wrap their provider error with it.
var ErrContextLength = errors.New("model: prompt exceeds the model's context window")

// ContextLengthError is a provider's refusal of a prompt that does not fit the context
// window. Window and PromptTokens are the provider's own numbers, or 0 when it gave none.
// errors.Is matches ErrContextLength and the provider error it wraps.
type ContextLengthError struct {
	Window       int
	PromptTokens int
	Err          error
}

func (e *ContextLengthError) Error() string { return ErrContextLength.Error() }

func (e *ContextLengthError) Unwrap() []error { return []error{ErrContextLength, e.Err} }

// Usage is the token count a provider reported, when it reported one. PromptTokens is the
// whole prompt, cached or not.
type Usage struct {
	PromptTokens int
	OutputTokens int
}

// Outcome is the result of one model step.
type Outcome struct {
	// Text is display text that already went through the stream redactor.
	Text string
	// Calls are the tool calls of the step in the order the model gave them. Their IDs are
	// empty; the turn assigns them. Their arguments are not checked against any schema.
	Calls       []Call
	Finish      string
	Streamed    bool
	Stopped     bool
	Interrupted bool
	Usage       Usage
	Diag        Diag
}

// Diag is what an adapter measured about one model step, for diagnostics only. A nil field was
// not measured or not reported; a zero is a measured zero.
type Diag struct {
	// FirstByteMs is the time from the start of the adapter call to the first stream event.
	// It is nil for a call that does not stream.
	FirstByteMs *int64
	// Retries is how many requests were sent before the last one, which answered or failed.
	Retries *int
	// CachedTokens is the cached prompt token count of the provider's usage report.
	CachedTokens *int
}

// Finish classes: the closed set that FinishClass maps every wire's finish string to.
const (
	FinishStop          = "stop"
	FinishLength        = "length"
	FinishToolCalls     = "tool_calls"
	FinishContentFilter = "content_filter"
	FinishOther         = "other"
)

// FinishClass maps the finish string of any wire to its finish class. An empty finish, which
// no wire reported, maps to "". A string it does not list maps to FinishOther, so the
// provider's own string is never kept.
func FinishClass(finish string) string {
	switch finish {
	case "":
		return ""
	case "stop", "end_turn", "stop_sequence":
		return FinishStop
	case "length", "max_tokens", "max_output_tokens", "model_context_window_exceeded":
		return FinishLength
	case "tool_calls", "function_call", "tool_use":
		return FinishToolCalls
	case "content_filter", "refusal":
		return FinishContentFilter
	}
	return FinishOther
}

// ErrMalformedOutput reports structured output that cannot be decoded: a grammar-wire
// object that fails the strict decode, or a call whose name is not a plain tool name.
// ValidateArgs also wraps it for arguments outside a schema.
var ErrMalformedOutput = errors.New("model: malformed structured output")
