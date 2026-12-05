package app

import (
	"context"
	"fmt"
	"testing"

	"accesslayer/internal/egress"
	"accesslayer/internal/model/openai"
)

// The Claude Code companion listens on loopback but forwards to Anthropic, so every
// privacy decision must treat it as hosted (rounded balances, "leaves this Mac" copy,
// activation confirmation), while other loopback servers stay local.
func TestClaudeCodeCompanionCountsAsHosted(t *testing.T) {
	if !isHostedOrigin("http://127.0.0.1:42874") {
		t.Fatal("companion origin must count as hosted")
	}
	if isHostedOrigin("http://127.0.0.1:8080") {
		t.Fatal("llama-server origin must stay local")
	}
	relay := &resolvedModelCandidate{class: egress.ClassLoopbackHTTP, canonicalBaseURL: "http://127.0.0.1:42874/v1"}
	local := &resolvedModelCandidate{class: egress.ClassLoopbackHTTP, canonicalBaseURL: "http://127.0.0.1:8080/v1"}
	if !relay.hosted() || local.hosted() {
		t.Fatalf("hosted(): relay=%v local=%v, want true/false", relay.hosted(), local.hosted())
	}
}

// The privacy detector (DA-21) defaults to 127.0.0.1:42873. The companion must use
// another fixed port, or the two helpers collide and Verity would treat the detector
// as the hosted Claude relay.
func TestClaudeCodeCompanionPortDiffersFromDetectorDefault(t *testing.T) {
	h := newTestHarness(t)
	cfg, err := h.api.store.GetDetectorConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	detector := fmt.Sprintf("127.0.0.1:%d", cfg.Port)
	if detector == openai.ClaudeCodeCompanionHostPort {
		t.Fatalf("companion and detector both default to %s", detector)
	}
	if isHostedOrigin("http://" + detector) {
		t.Fatalf("the detector's default origin %s must not count as a hosted relay", detector)
	}
}
