package app

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"accesslayer/internal/egress"
	"accesslayer/internal/model"
	"accesslayer/internal/model/openai"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

type captureEffortAdapter struct {
	mu       sync.Mutex
	profiles []model.Profile
	reqs     []model.Request
}

func (a *captureEffortAdapter) Probe(context.Context, *egress.ModelEndpoint, string, string, *openai.Redactor) (openai.ProbeResult, error) {
	return openai.ProbeResult{OK: true}, nil
}

func (a *captureEffortAdapter) Step(_ context.Context, _ *egress.ModelEndpoint, _, _ string, profile model.Profile, req model.Request, _ func(string), _ *openai.Redactor) (model.Outcome, error) {
	a.mu.Lock()
	a.profiles = append(a.profiles, profile)
	a.reqs = append(a.reqs, req)
	a.mu.Unlock()
	return model.Outcome{Text: "ok", Finish: "stop"}, nil
}

func (a *captureEffortAdapter) last() (model.Profile, model.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.profiles[len(a.profiles)-1], a.reqs[len(a.reqs)-1]
}

func TestParseReasoningEffortValidation(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want model.Effort
	}{
		{"", model.EffortBalanced},
		{"balanced", model.EffortBalanced},
		{"fast", model.EffortFast},
		{"thorough", model.EffortThorough},
	} {
		got, err := parseReasoningEffort(tc.raw)
		if err != nil || got != tc.want {
			t.Fatalf("parseReasoningEffort(%q) = (%q, %v), want (%q, nil)", tc.raw, got, err, tc.want)
		}
	}
	for _, bad := range []string{"max", "FAST", "ultra", "low"} {
		if _, err := parseReasoningEffort(bad); err == nil {
			t.Fatalf("parseReasoningEffort(%q) succeeded, want invalid_params error", bad)
		} else {
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Code != "invalid_params" {
				t.Fatalf("parseReasoningEffort(%q) error = %v, want invalid_params", bad, err)
			}
		}
	}
}

func TestSystemPromptForEffort(t *testing.T) {
	base := turn.SystemPrompt()
	if got := systemPromptForEffort(base, model.EffortBalanced); got != base {
		t.Fatalf("balanced altered system prompt")
	}
	fast := systemPromptForEffort(base, model.EffortFast)
	if !strings.HasPrefix(fast, base) || !strings.Contains(fast, "Keep replies concise and avoid unnecessary extra read calls.") {
		t.Fatalf("fast prompt missing guidance: %q", fast)
	}
	thorough := systemPromptForEffort(base, model.EffortThorough)
	if !strings.HasPrefix(thorough, base) || !strings.Contains(thorough, "Double-check balances, allowances, and recipient details with read tools before answering or drafting actions.") {
		t.Fatalf("thorough prompt missing guidance: %q", thorough)
	}
}

func TestSendChatReasoningEffortWiring(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	adapter := &captureEffortAdapter{}
	h.api.modelAdapter = adapter

	nowMs := h.clock().UnixMilli()
	mc := store.ModelConnection{
		ID:            "mdl_effort",
		Label:         "Local model",
		Adapter:       "openai",
		Preset:        "llama-server",
		BaseURL:       "http://127.0.0.1:18080/v1",
		SafeOrigin:    "http://127.0.0.1:18080",
		ModelID:       "qwen-test",
		AuthKind:      store.AuthNone,
		StreamEnabled: false,
		CreatedAtMs:   nowMs,
		UpdatedAtMs:   nowMs,
	}
	if err := h.store.UpsertModelConnection(ctx, mc, true); err != nil {
		t.Fatalf("UpsertModelConnection: %v", err)
	}
	convRes, err := h.api.CreateConversation(ctx, CreateConversationRequest{Name: "Effort Test"})
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	convID := convRes.Conversation.ID

	// Reject unknown reasoningEffort before starting any turn.
	if _, err := h.api.SendChat(ctx, SendChatRequest{
		ConversationID:  convID,
		Text:            "hello",
		ReasoningEffort: "turbo",
	}); err == nil {
		t.Fatal("expected error for invalid reasoningEffort")
	} else {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Code != "invalid_params" {
			t.Fatalf("err = %v, want invalid_params", err)
		}
	}

	cases := []struct {
		effort        string
		wantReasoning string
		wantSteps     int
		wantTools     int
		wantOut       int
		wantSubstr    string
	}{
		{"fast", "low", 4, 6, 2048, "Keep replies concise and avoid unnecessary extra read calls."},
		{"", "", 8, 12, 0, ""},
		{"thorough", "high", 12, 18, 8192, "Double-check balances, allowances, and recipient details with read tools before answering or drafting actions."},
	}
	for _, tc := range cases {
		res, err := h.api.SendChat(ctx, SendChatRequest{
			ConversationID:  convID,
			Text:            "hello " + tc.effort,
			ReasoningEffort: tc.effort,
		})
		if err != nil {
			t.Fatalf("SendChat(%q): %v", tc.effort, err)
		}
		done := h.notifier.waitDone(t)
		if done.Status != string(store.StatusComplete) {
			t.Fatalf("SendChat(%q) done = %+v", tc.effort, done)
		}
		profile, req := adapter.last()
		if profile.ReasoningEffort != tc.wantReasoning ||
			profile.Budgets.MaxModelSteps != tc.wantSteps ||
			profile.Budgets.MaxToolCalls != tc.wantTools ||
			profile.Tokens.MaxOutputTokens != tc.wantOut {
			t.Fatalf("SendChat(%q) profile = %+v, want reasoning=%q steps=%d tools=%d out=%d",
				tc.effort, profile, tc.wantReasoning, tc.wantSteps, tc.wantTools, tc.wantOut)
		}
		if tc.wantSubstr == "" {
			if req.System != turn.SystemPrompt() {
				t.Fatalf("balanced turn altered system prompt")
			}
		} else if !strings.Contains(req.System, tc.wantSubstr) {
			t.Fatalf("SendChat(%q) system prompt missing %q", tc.effort, tc.wantSubstr)
		}
		// Verify recorded diagnostics reflect effort budgets too.
		diag, err := h.store.GetTurnDiagnostics(ctx, res.TurnID)
		if err != nil {
			t.Fatalf("GetTurnDiagnostics(%q): %v", tc.effort, err)
		}
		if diag.MaxModelSteps != tc.wantSteps || diag.MaxToolCalls != tc.wantTools {
			t.Fatalf("diagnostics(%q) steps=%d tools=%d, want %d/%d", tc.effort, diag.MaxModelSteps, diag.MaxToolCalls, tc.wantSteps, tc.wantTools)
		}
	}
}
