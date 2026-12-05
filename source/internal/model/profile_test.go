package model

import (
	"slices"
	"testing"
	"time"
)

func TestBuiltinProfiles(t *testing.T) {
	ms := time.Millisecond
	for _, tc := range []struct {
		got     Profile
		name    string
		wire    Wire
		calls   int
		backoff []time.Duration
	}{
		{HostedNative(), ProfileHostedNative, WireNative, 8, []time.Duration{500 * ms, 2 * time.Second}},
		{LocalNative(), ProfileLocalNative, WireNative, 4, []time.Duration{500 * ms}},
		{JSONFallback(), ProfileJSONFallback, WireJSONFallback, 1, []time.Duration{500 * ms}},
	} {
		p := tc.got
		if p.Name != tc.name || p.Wire != tc.wire || p.MaxCallsPerStep != tc.calls || !slices.Equal(p.Retries.Backoff, tc.backoff) {
			t.Errorf("%s = %+v", tc.name, p)
		}
		// The turn and call bounds keep the values the app used before profiles; a turn that
		// reads web text gets room to read stored pages in chunks (DA-118).
		if p.Budgets != (Budgets{MaxModelSteps: 8, MaxToolCalls: 12, WebMaxModelSteps: 24, WebMaxToolCalls: 32, TurnTimeout: 5 * time.Minute, CallTimeout: 5 * time.Minute}) {
			t.Errorf("%s budgets = %+v", tc.name, p.Budgets)
		}
		// Sampling and the output cap stay at the provider's default; nothing reads the
		// context window yet.
		if p.Tokens != (TokenLimits{}) || p.Sampling.Temperature != nil || p.Sampling.TopP != nil || p.PromptVariant != PromptDefault {
			t.Errorf("%s tokens %+v, sampling %+v, prompt %q", tc.name, p.Tokens, p.Sampling, p.PromptVariant)
		}
	}
	// Each call returns a fresh value, so changing one profile changes no other.
	p := HostedNative()
	p.Retries.Backoff[0] = time.Hour
	if HostedNative().Retries.Backoff[0] != 500*ms {
		t.Fatal("a built-in profile shares its retry schedule")
	}
}

func TestNormalizeEffort(t *testing.T) {
	cases := map[string]Effort{
		"":           EffortBalanced,
		"  ":         EffortBalanced,
		"balanced":   EffortBalanced,
		"BALANCED":   EffortBalanced,
		"fast":       EffortFast,
		" Fast ":     EffortFast,
		"thorough":   EffortThorough,
		"THOROUGH":   EffortThorough,
		"unknown":    EffortBalanced,
		"super-high": EffortBalanced,
	}
	for in, want := range cases {
		if got := NormalizeEffort(in); got != want {
			t.Errorf("NormalizeEffort(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestProfileWithEffort(t *testing.T) {
	base := HostedNative()

	balanced := base.WithEffort(EffortBalanced)
	if balanced.ReasoningEffort != "" || balanced.Budgets != base.Budgets || balanced.Tokens != base.Tokens {
		t.Fatalf("EffortBalanced altered defaults: got %+v, base %+v", balanced, base)
	}

	fast := base.WithEffort(EffortFast)
	if fast.ReasoningEffort != "low" ||
		fast.Budgets.MaxModelSteps != 4 || fast.Budgets.MaxToolCalls != 6 ||
		fast.Budgets.WebMaxModelSteps != 12 || fast.Budgets.WebMaxToolCalls != 16 ||
		fast.Tokens.MaxOutputTokens != 2048 {
		t.Fatalf("EffortFast = %+v", fast)
	}
	if fast.Budgets.TurnTimeout != base.Budgets.TurnTimeout || fast.Budgets.CallTimeout != base.Budgets.CallTimeout {
		t.Fatalf("EffortFast altered timeouts: %+v", fast.Budgets)
	}

	thorough := base.WithEffort(EffortThorough)
	if thorough.ReasoningEffort != "high" ||
		thorough.Budgets.MaxModelSteps != 12 || thorough.Budgets.MaxToolCalls != 18 ||
		thorough.Budgets.WebMaxModelSteps != 32 || thorough.Budgets.WebMaxToolCalls != 40 ||
		thorough.Tokens.MaxOutputTokens != 8192 {
		t.Fatalf("EffortThorough = %+v", thorough)
	}

	// Base profile remains untouched.
	if base.ReasoningEffort != "" || base.Budgets.MaxModelSteps != 8 || base.Tokens.MaxOutputTokens != 0 {
		t.Fatalf("base profile mutated: %+v", base)
	}
}
