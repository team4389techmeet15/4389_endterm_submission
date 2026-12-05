package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"accesslayer/internal/chain/build"
	"accesslayer/internal/core"
	"accesslayer/internal/grants"
	"accesslayer/internal/store/executionstore"
)

// Pay Due stops with a clear error, instead of spinning, when another chain
// operation holds the chain for longer than its bound.
func TestPayDueStopsWhenTheChainStaysBusy(t *testing.T) {
	f := newX402Fixture(t)
	ctx := context.Background()
	a := f.h.api

	// A plain 5 USDC per day schedule from the same owner and delegate as the x402 grant.
	saved, err := a.executionStore.ListVerifiedGrants(ctx, core.Sepolia, f.owner)
	if err != nil || len(saved) != 1 {
		t.Fatalf("saved %d, %v", len(saved), err)
	}
	g := saved[0].Grant.Grant
	g.X402, g.Recipients = false, []core.Address{{0x50, 0x02}}
	salt := core.UnitsFromUint64(2)
	g.Salt = &salt
	d, err := g.Delegation()
	if err != nil {
		t.Fatal(err)
	}
	pc, _ := build.PermissionContext(d)
	vg := grants.VerifiedGrant{ID: "grant-periodic", ChainID: core.Sepolia, Asset: "USDC", Decimals: 6, Grant: g, Delegation: d,
		DelegationHash: d.Hash(), PermissionContext: pc, OwnerSmartAccount: true}
	if grants.KindOf(g) != grants.KindPeriodic {
		t.Fatal("fixture grant is not periodic")
	}
	if err := a.executionStore.SaveVerifiedGrant(ctx, executionstore.StoredGrant{Grant: vg, RiskHash: sha256.Sum256([]byte("p"))}); err != nil {
		t.Fatal(err)
	}

	a.payDueLimit = 200 * time.Millisecond
	a.chainGate <- struct{}{} // an operation that does not finish in time
	defer func() { <-a.chainGate }()

	start := time.Now()
	out, err := a.PayDue(ctx, PayDueRequest{FeeCapETH: "0.01"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "pay_due_timeout" {
		t.Fatalf("err %v, want pay_due_timeout", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("took %s", took)
	}
	if len(out.Payments) != 0 || out.Canceled {
		t.Fatalf("response %+v", out)
	}
	if n := len(f.h.prompter.confirms()); n != 0 {
		t.Fatalf("%d confirmations, want 0 (preview timed out before dialog)", n)
	}
	if a.chainWaiters.Load() != 0 {
		t.Fatalf("%d waiters left behind", a.chainWaiters.Load())
	}
}

// A user action that gives up waiting for the chain leaves no waiter behind,
// so autopay does not keep deferring to it.
func TestChainWaitGiveUpLeavesNoWaiter(t *testing.T) {
	f := newX402Fixture(t)
	a := f.h.api
	a.payDueLimit = time.Minute
	a.chainGate <- struct{}{}
	defer func() { <-a.chainGate }()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, _, err := a.runPayDue(ctx, mustScope(t, a), mustConfig(t, a), core.UnitsFromUint64(1), nil, nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err %v", err)
	}
	if a.chainWaiters.Load() != 0 {
		t.Fatalf("%d waiters left behind", a.chainWaiters.Load())
	}
}

func mustScope(t *testing.T, a *API) grantScope {
	t.Helper()
	s, err := a.grantScope(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func mustConfig(t *testing.T, a *API) executionstore.ExecutionConfig {
	t.Helper()
	c, err := a.executionStore.GetExecutionConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return c
}
