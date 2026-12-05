package app

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/grants"
)

// scopeRecorder records the record scope of each simulation it passes on.
type scopeRecorder struct {
	inner  sim.CallsSimulator
	mu     sync.Mutex
	scopes []string
}

func (r *scopeRecorder) SimulateCalls(ctx context.Context, req sim.CallsRequest) (sim.CallsResult, error) {
	r.mu.Lock()
	r.scopes = append(r.scopes, core.ScopeFrom(ctx))
	r.mu.Unlock()
	return r.inner.SimulateCalls(ctx, req)
}

// scopedChain wraps the typed-call chain of a fixture: it records the scope that opens it
// and the scope of each simulation.
func scopedChain(h *testHarness) (*scopeRecorder, *[]string) {
	inner := h.api.callChain
	rec := &scopeRecorder{}
	var opened []string
	h.api.callChain = func(ctx context.Context, chainID core.ChainID, sender core.Address) (*execution.Coordinator, func(), error) {
		opened = append(opened, core.ScopeFrom(ctx))
		coord, done, err := inner(ctx, chainID, sender)
		if err == nil {
			rec.inner, coord.CallSimulator = coord.CallSimulator, rec
		}
		return coord, done, err
	}
	return rec, &opened
}

// Each click on a panel read files its requests under a scope of its own, which the
// response names for the panel's Record button.
func TestPanelReadsFileUnderARecordOfTheirOwn(t *testing.T) {
	t.Run("allowances", func(t *testing.T) {
		h, _, _ := revokeFixture(t)
		first := listAllowances(t, h)
		if first.RecordID == "" || core.CorrelationID(first.RecordID).Validate() != nil {
			t.Fatalf("record id = %q", first.RecordID)
		}
		requireAllScoped(t, h.store, first.RecordID)
		second := listAllowances(t, h)
		if second.RecordID == first.RecordID {
			t.Fatal("two reads share one record")
		}
		for _, row := range egressScopes(t, h.store) {
			if row[1] != first.RecordID && row[1] != second.RecordID {
				t.Fatalf("egress rows = %v", egressScopes(t, h.store))
			}
		}
		if rec, err := h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: second.RecordID}); err != nil || len(rec.ReachedExternal) == 0 {
			t.Fatalf("the record of the read = %+v, %v", rec, err)
		}
	})
	t.Run("account safety", func(t *testing.T) {
		h := newTestHarness(t)
		serveAccountWorld(t, h, &accountWorld{head: makeFreshTestHeaderJSON(t, 9_000, uint64(h.clock().Unix())-5)})
		view, err := h.api.GetAccountSafety(t.Context(), GetAccountSafetyRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if view.RecordID == "" {
			t.Fatal("the safety read names no record")
		}
		requireAllScoped(t, h.store, view.RecordID)
	})
	t.Run("grant states", func(t *testing.T) {
		h := grantFixture(t)
		var scopes []string
		h.api.grantStates = func(ctx context.Context, _ grantScope, vgs []grants.VerifiedGrant) ([]grants.OnchainState, error) {
			scopes = append(scopes, core.ScopeFrom(ctx))
			return make([]grants.OnchainState, len(vgs)), nil
		}
		empty, err := h.api.ListGrants(t.Context(), ListGrantsRequest{})
		if err != nil || empty.RecordID != "" || len(scopes) != 0 {
			t.Fatalf("a list with no grant = %+v, %v, read under %v", empty, err, scopes)
		}
		seedGrant(t, h, "grant-scope", false, true, core.Address{0x34})
		out, err := h.api.ListGrants(t.Context(), ListGrantsRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if out.RecordID == "" || !slices.Equal(scopes, []string{out.RecordID}) {
			t.Fatalf("record id %q, state read under %v", out.RecordID, scopes)
		}
	})
}

// A revoke's own review at the click files under its call action, as its dispatch and
// tracking do, so the call action's Record shows every request of the revoke.
func TestRevokeReviewFilesUnderItsCallAction(t *testing.T) {
	t.Run("allowance", func(t *testing.T) {
		h, _, usdc := revokeFixture(t)
		listAllowances(t, h)
		rec, opened := scopedChain(h)
		out, err := h.api.RevokeAllowance(t.Context(), RevokeAllowanceRequest{Token: usdc.Address.Checksum(), Spender: allowanceStranger.Checksum()})
		if err != nil {
			t.Fatal(err)
		}
		if len(*opened) == 0 || len(rec.scopes) < 2 || slices.ContainsFunc(append(*opened, rec.scopes...), func(s string) bool { return s != out.ActionID }) {
			t.Fatalf("chain opened under %v, simulations under %v, want each under %s", *opened, rec.scopes, out.ActionID)
		}
	})
	t.Run("grant", func(t *testing.T) {
		h := grantFixture(t)
		vg := seedGrant(t, h, "grant-revoke-scope", false, true, core.Address{0x34})
		h.api.actionBridge = &grantBridge{}
		rec, opened := scopedChain(h)
		out, err := h.api.RevokeGrant(t.Context(), RevokeGrantRequest{GrantID: vg.ID})
		if err != nil {
			t.Fatal(err)
		}
		if len(*opened) == 0 || len(rec.scopes) < 2 || slices.ContainsFunc(append(*opened, rec.scopes...), func(s string) bool { return s != out.ActionID }) {
			t.Fatalf("chain opened under %v, simulations under %v, want each under %s", *opened, rec.scopes, out.ActionID)
		}
	})
}

// gatedChain makes a fixture's typed-call chain hold the desktop chain gate while it is
// open, as the production chain access does.
func gatedChain(h *testHarness) {
	inner := h.api.callChain
	h.api.callChain = func(ctx context.Context, chainID core.ChainID, sender core.Address) (*execution.Coordinator, func(), error) {
		select {
		case h.api.chainGate <- struct{}{}:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
		coord, done, err := inner(ctx, chainID, sender)
		if err != nil {
			<-h.api.chainGate
			return nil, nil, err
		}
		return coord, func() { done(); <-h.api.chainGate }, nil
	}
}

// openChainDuringDialog reports, from inside the native dialog, whether other chain work,
// such as a background payment review, can take the desktop chain gate while the dialog
// waits. With full set it opens a whole read runtime, as that work does.
func openChainDuringDialog(t *testing.T, h *testHarness, full bool) *bool {
	t.Helper()
	opened := new(bool)
	h.prompter.mu.Lock()
	h.prompter.onConfirm = func(ConfirmRequest) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if !full {
			select {
			case h.api.chainGate <- struct{}{}:
				<-h.api.chainGate
				*opened = true
			case <-ctx.Done():
				t.Error("the chain gate stayed taken while the dialog was open")
			}
			return
		}
		rt, err := h.api.openChain(ctx, core.Anvil)
		if err != nil {
			t.Errorf("the chain could not open while the dialog was open: %v", err)
			return
		}
		rt.close()
		*opened = true
	}
	h.prompter.mu.Unlock()
	return opened
}

// A revoke releases the desktop chain gate while its native dialog waits, and takes it
// again for the dispatch, which prepares the call again at a fresh head.
func TestRevokeDialogDoesNotHoldTheChainGate(t *testing.T) {
	t.Run("allowance", func(t *testing.T) {
		h, bridge, usdc := revokeFixture(t)
		listAllowances(t, h)
		gatedChain(h)
		opened := openChainDuringDialog(t, h, true)
		if _, err := h.api.RevokeAllowance(t.Context(), RevokeAllowanceRequest{Token: usdc.Address.Checksum(), Spender: allowanceStranger.Checksum()}); err != nil {
			t.Fatal(err)
		}
		if !*opened || len(bridge.signs) != 1 {
			t.Fatalf("chain opened during the dialog %v, sign_call opened %d", *opened, len(bridge.signs))
		}
	})
	t.Run("grant", func(t *testing.T) {
		h := grantFixture(t)
		vg := seedGrant(t, h, "grant-gate", false, true, core.Address{0x34})
		bridge := &grantBridge{}
		h.api.actionBridge = bridge
		gatedChain(h)
		opened := openChainDuringDialog(t, h, false)
		if _, err := h.api.RevokeGrant(t.Context(), RevokeGrantRequest{GrantID: vg.ID}); err != nil {
			t.Fatal(err)
		}
		if !*opened || len(bridge.disables) != 1 {
			t.Fatalf("chain opened during the dialog %v, disable_grant opened %d", *opened, len(bridge.disables))
		}
	})
}
