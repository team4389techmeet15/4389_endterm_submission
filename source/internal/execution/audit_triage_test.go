package execution_test

import (
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/walletbridge"
)

// H-SURV-02: A normal 1-block EIP-1559 base fee rise (<=20%) must not abort call dispatch,
// while a gas-limit rise still requires re-review.
func TestDispatchCallAllowsSmallEIP1559BaseFeeTick(t *testing.T) {
	l := newLifecycle(t)
	review, err := l.coord.PrepareCall(t.Context(), execution.CallRevokeAllowance, l.revoke(t, core.Address{0x99}), l.coord.Targets(), l.now)
	if err != nil {
		t.Fatal(err)
	}
	// +12.5% MaxFee tick (standard single EIP-1559 full block): 2 gwei -> 2.25 gwei.
	l.calls.setQuote(46_000, 2_250_000_000, 1_100_000_000)
	bridge := &fakeCallBridge{}
	if _, err := l.coord.DispatchCall(t.Context(), review, bridge, "browser", l.clock); err != nil {
		t.Fatalf("expected <=20%% fee tick to pass DispatchCall, got: %v", err)
	}
	if bridge.opened != 1 {
		t.Fatalf("bridge.opened = %d, want 1", bridge.opened)
	}
}

// H-PART-01: StatusUnrecognizedChain closes a call action as not sent instead of stranding
// it active for 30 minutes.
func TestRememberCallResultClosesOnUnrecognizedChain(t *testing.T) {
	l := newLifecycle(t)
	review, err := l.coord.PrepareCall(t.Context(), execution.CallRevokeAllowance, l.revoke(t, core.Address{0x99}), l.coord.Targets(), l.now)
	if err != nil {
		t.Fatal(err)
	}
	bridge := &fakeCallBridge{}
	op, err := l.coord.DispatchCall(t.Context(), review, bridge, "browser", l.clock)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.coord.RememberCallResult(t.Context(), walletbridge.Result{
		OperationID: op.OperationID,
		Kind:        walletbridge.KindSignCall,
		Status:      walletbridge.StatusUnrecognizedChain,
	}, l.now); err != nil {
		t.Fatalf("RememberCallResult(StatusUnrecognizedChain): %v", err)
	}
	after, err := l.store.GetCallAction(t.Context(), review.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Active {
		t.Fatalf("call action remained active after StatusUnrecognizedChain: %+v", after)
	}
}
