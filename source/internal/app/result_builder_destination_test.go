package app

import (
	"math/big"
	"regexp"
	"testing"

	"accesslayer/internal/privacy/thread"
)

// A cross-chain draft names what arrives as "USDC on Base Sepolia" (action_bridge.go). In a
// mode that hides amounts, the amount is held under its plain symbol and the network stays
// in the text, so the result screens and the turn goes on instead of ending with
// REPLY_SCREEN_FAILED.
func TestCallSimulationScreensAnAmountOnAnotherNetwork(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	coord, err := thread.Open(ctx, h.store, newConversation(t, h), thread.Config{Mode: thread.ModeHostedStrict})
	if err != nil {
		t.Fatal(err)
	}
	b := newResultBuilder(thread.ModeHostedStrict, coord, 1)
	out, err := b.callSimulation(ctx, "cctp_send", callPrepared{},
		[]callAmount{{big.NewInt(100_000_000), 6, "USDC"}}, []callAmount{{big.NewInt(99_900_000), 6, "USDC on Base Sepolia"}})
	if err != nil {
		t.Fatalf("callSimulation: %v", err)
	}
	if !regexp.MustCompile(`^\[AMT_[1-9][0-9]*\] USDC on Base Sepolia$`).MatchString(out.Receives[0]) {
		t.Fatalf("receives = %q, want a handle, then USDC on Base Sepolia", out.Receives)
	}
	if !regexp.MustCompile(`^\[AMT_[1-9][0-9]*\] USDC$`).MatchString(out.Sends[0]) {
		t.Fatalf("sends = %q", out.Sends)
	}
}
