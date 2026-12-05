package model

import (
	"strings"
	"time"
)

// Effort selects how much reasoning depth and step/tool budget a turn receives.
type Effort string

const (
	EffortFast     Effort = "fast"
	EffortBalanced Effort = "balanced"
	EffortThorough Effort = "thorough"
)

// NormalizeEffort maps raw effort text to a known Effort, defaulting to EffortBalanced.
func NormalizeEffort(s string) Effort {
	switch Effort(strings.ToLower(strings.TrimSpace(s))) {
	case EffortFast:
		return EffortFast
	case EffortThorough:
		return EffortThorough
	default:
		return EffortBalanced
	}
}

// Wire is how a model step sends the tool catalog.
type Wire string

const (
	// WireNative sends the catalog as provider tools and accepts several calls in a step.
	WireNative Wire = "native"
	// WireJSONFallback asks for exactly one JSON object per step: a reply or one call. It is
	// for servers and models without native tool calling.
	WireJSONFallback Wire = "json_fallback"
)

// Names of the built-in profiles.
const (
	ProfileHostedNative = "hosted_native"
	ProfileLocalNative  = "local_native"
	ProfileJSONFallback = "json_fallback"
)

// PromptDefault is the only system prompt variant.
const PromptDefault = "default"

// Profile is the static configuration of one model connection: its tool wire, the bounds of
// a turn and of each model call, and the retries of a request that failed before any reply.
type Profile struct {
	Name string
	Wire Wire
	// MaxCallsPerStep is how many calls of one step the turn runs; each later call gets a
	// not_run result. Zero means no cap.
	MaxCallsPerStep int
	Budgets         Budgets
	Tokens          TokenLimits
	Sampling        Sampling
	Retries         Retries
	PromptVariant   string
	// ReasoningEffort is the provider reasoning-effort level ("low", "medium", "high") sent to
	// reasoning-capable models. Empty keeps the provider's balanced default.
	ReasoningEffort string
}

// Budgets bound one turn and each model call in it.
type Budgets struct {
	MaxModelSteps int
	MaxToolCalls  int
	// WebMaxModelSteps and WebMaxToolCalls are the budgets of a turn once page text entered
	// it (turn.Turn); zero keeps the plain budgets.
	WebMaxModelSteps int
	WebMaxToolCalls  int
	TurnTimeout      time.Duration
	CallTimeout      time.Duration
}

// TokenLimits are token counts of the connection's model. Zero means unset.
type TokenLimits struct {
	// ContextWindow is the model's context size, 0 when not known. No built-in profile sets
	// it; the turn engine compacts near it (internal/turn/compact.go).
	ContextWindow int
	// MaxOutputTokens caps the output of one model call. Zero sends no cap, except to a
	// provider that requires one.
	MaxOutputTokens int
}

// Sampling holds optional sampling parameters. A nil field is not sent.
type Sampling struct {
	Temperature *float64
	TopP        *float64
}

// Retries is the schedule of retries for a request that failed before any reply byte:
// Backoff[i] is the wait before retry i+1, so len(Backoff) is the retry count.
type Retries struct {
	Backoff []time.Duration
}

// builtinBudgets are the turn and call bounds of every built-in profile. A turn that reads
// web text gets the web budgets (DA-118): one search, two or three fetches and three or four
// reads of each page is about 12 calls and 13 model steps, and the web budgets leave room for
// twice that. The repeat guard and the failure pause still stop a loop early.
var builtinBudgets = Budgets{
	MaxModelSteps:    8,
	MaxToolCalls:     12,
	WebMaxModelSteps: 24,
	WebMaxToolCalls:  32,
	TurnTimeout:      5 * time.Minute,
	CallTimeout:      5 * time.Minute,
}

// HostedNative is the built-in profile of a hosted model with native tool calls.
func HostedNative() Profile {
	return Profile{
		Name:            ProfileHostedNative,
		Wire:            WireNative,
		MaxCallsPerStep: 8,
		Budgets:         builtinBudgets,
		Retries:         Retries{Backoff: []time.Duration{500 * time.Millisecond, 2 * time.Second}},
		PromptVariant:   PromptDefault,
	}
}

// LocalNative is the built-in profile of a model server on this computer with native tool
// calls.
func LocalNative() Profile {
	return Profile{
		Name:            ProfileLocalNative,
		Wire:            WireNative,
		MaxCallsPerStep: 4,
		Budgets:         builtinBudgets,
		Retries:         Retries{Backoff: []time.Duration{500 * time.Millisecond}},
		PromptVariant:   PromptDefault,
	}
}

// JSONFallback is the built-in profile of a server or model that only answers with one JSON
// object per step.
func JSONFallback() Profile {
	return Profile{
		Name:            ProfileJSONFallback,
		Wire:            WireJSONFallback,
		MaxCallsPerStep: 1,
		Budgets:         builtinBudgets,
		Retries:         Retries{Backoff: []time.Duration{500 * time.Millisecond}},
		PromptVariant:   PromptDefault,
	}
}

// WithEffort returns a copy of p with its reasoning depth, turn step/tool budgets, and
// output token cap adjusted for e. EffortBalanced leaves the profile's default budgets and
// reasoning effort unchanged.
func (p Profile) WithEffort(e Effort) Profile {
	switch NormalizeEffort(string(e)) {
	case EffortFast:
		p.ReasoningEffort = "low"
		p.Budgets.MaxModelSteps = 4
		p.Budgets.MaxToolCalls = 6
		p.Budgets.WebMaxModelSteps = 12
		p.Budgets.WebMaxToolCalls = 16
		p.Tokens.MaxOutputTokens = 2048
	case EffortThorough:
		p.ReasoningEffort = "high"
		p.Budgets.MaxModelSteps = 12
		p.Budgets.MaxToolCalls = 18
		p.Budgets.WebMaxModelSteps = 32
		p.Budgets.WebMaxToolCalls = 40
		p.Tokens.MaxOutputTokens = 8192
	default:
		// EffortBalanced preserves the profile's built-in defaults.
	}
	return p
}
