package app

import (
	"errors"
	"fmt"
	"testing"

	"accesslayer/internal/chain/sim"
)

// A simulation Anvil pinned to another chain is a setup problem, not a changed review:
// it must not be reported as review_changed, which tells the person to retry.
func TestPaymentErrorSimulationChainMismatch(t *testing.T) {
	err := fmt.Errorf("prepare: %w", fmt.Errorf("%w: %w: fork chain 31337 != expected 11155111", sim.ErrBlockChanged, sim.ErrForkChainMismatch))
	var apiErr *APIError
	if !errors.As(paymentError(err), &apiErr) || apiErr.Code != "simulation_chain_mismatch" {
		t.Fatalf("paymentError = %v, want simulation_chain_mismatch", paymentError(err))
	}
	if !errors.As(paymentError(sim.ErrBlockChanged), &apiErr) || apiErr.Code != "review_changed" {
		t.Fatalf("a plain block change must stay review_changed, got %v", apiErr)
	}
}
