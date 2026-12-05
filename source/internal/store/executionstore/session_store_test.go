package executionstore

import (
	"errors"
	"testing"
	"time"

	"accesslayer/internal/chain/build"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/grants"
	"accesslayer/internal/secrets"
	"accesslayer/internal/session"
)

func TestSessionDelegateAndPendingNonceSurviveReopen(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	st, err := openTestStore(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	owner := core.Address{1}
	secretStore := secrets.NewMemoryStore()
	keys, err := session.NewKeyManager(secretStore)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := st.EnsureSessionDelegate(ctx, keys, core.Anvil, owner)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	tx := session.PendingTx{
		ChainID: core.Anvil, Signer: signer, Nonce: 7, TxHash: [32]byte{1},
		PayloadHash: [32]byte{2}, RawTx: []byte{3}, StagedAt: now,
		DispatchKeys: []string{"period:fixture:0"},
	}
	if err := st.StageTransaction(ctx, tx, 7); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	st, err = openTestStore(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	coord := secrets.NewCoordinator(st.Locker(), secretStore)
	pruned, err := coord.PruneOrphans(ctx, func() (map[string]struct{}, error) { return st.ReferencedSecretRefs(ctx) })
	if err != nil || pruned != 0 {
		t.Fatalf("orphan cleanup pruned %d keys: %v", pruned, err)
	}
	gotAddr, err := st.EnsureSessionDelegate(ctx, keys, core.Anvil, owner)
	if err != nil || signer != gotAddr {
		t.Fatalf("delegate key changed across reopen: %v, %v", gotAddr, err)
	}
	state, err := st.LoadNonceState(ctx, core.Anvil, signer)
	if err != nil || state.NextNonce != 8 || len(state.Pending) != 1 ||
		state.Pending[0].Acknowledged || state.Pending[0].TxHash != tx.TxHash {
		t.Fatalf("pending state after reopen: %+v, %v", state, err)
	}

	next := tx
	next.Nonce++
	next.TxHash = [32]byte{3}
	if err := st.StageTransaction(ctx, next, 7); !errors.Is(err, session.ErrUnresolvedBroadcast) {
		t.Fatalf("staged past unresolved transaction: %v", err)
	}
	if err := st.AcknowledgeTransaction(ctx, core.Anvil, signer, tx.Nonce, tx.TxHash); err != nil {
		t.Fatal(err)
	}
	if err := st.StageTransaction(ctx, next, 7); !errors.Is(err, session.ErrAlreadyDispatched) {
		t.Fatalf("staged a duplicate period after reopen: %v", err)
	}
	next.DispatchKeys = []string{"period:fixture:1"}
	if err := st.StageTransaction(ctx, next, 7); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkConfirmed(ctx, core.Anvil, signer, 8); err != nil {
		t.Fatal(err)
	}
	state, err = st.LoadNonceState(ctx, core.Anvil, signer)
	if err != nil || state.NextNonce != 9 || len(state.Pending) != 1 || state.Pending[0].TxHash != next.TxHash {
		t.Fatalf("pending state after confirmation: %+v, %v", state, err)
	}
	claimed, err := st.HasDispatchKey(ctx, core.Anvil, signer, tx.DispatchKeys[0])
	if err != nil || !claimed {
		t.Fatalf("confirmed period disappeared: %v, %v", claimed, err)
	}
}

// VHA-002: StageTransaction atomically refuses any session-key redemption whose
// GrantID has an active disable_grant call_action in SQLite.
func TestStageTransactionRefusesActiveDisableGrant(t *testing.T) {
	ctx := t.Context()
	st, err := openTestStore(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	owner := core.Address{2}
	secretStore := secrets.NewMemoryStore()
	keys, err := session.NewKeyManager(secretStore)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := st.EnsureSessionDelegate(ctx, keys, core.Anvil, owner)
	if err != nil {
		t.Fatal(err)
	}
	const grantID = "grant-revoking-atomic"
	nonceVal, saltVal := core.ZeroUnits(), core.UnitsFromUint64(1)
	terms := build.Grant{
		Owner: owner, Session: signer, Recipients: []core.Address{{0x34}},
		PeriodAmount: core.UnitsFromUint64(1_000_000), PeriodSeconds: 86_400,
		Start: 1_700_000_000, Expiry: 1_800_000_000, Nonce: &nonceVal, Salt: &saltVal,
	}
	del, err := terms.Delegation()
	if err != nil {
		t.Fatal(err)
	}
	vg := grants.VerifiedGrant{
		ID: grantID, ChainID: core.Anvil, Asset: "ETH", Decimals: 18,
		Grant: terms, Delegation: del, DelegationHash: del.Hash(),
	}
	if err := st.SaveVerifiedGrant(ctx, StoredGrant{Grant: vg, RiskHash: [32]byte{1}}); err != nil {
		t.Fatal(err)
	}
	action := execution.CallAction{
		ID:          "act-disable-1",
		Kind:        execution.CallDisableGrant,
		GrantID:     grantID,
		ChainID:     core.Anvil,
		Sender:      owner,
		Nonce:       1,
		State:       "dispatching",
		Active:      true,
		Snapshot:    []byte("{}"),
		CreatedAtMs: 100,
		UpdatedAtMs: 100,
	}
	if err := st.BeginCallAction(ctx, action); err != nil {
		t.Fatal(err)
	}
	tx := session.PendingTx{
		ChainID:      core.Anvil,
		Signer:       signer,
		Nonce:        3,
		TxHash:       [32]byte{0x22},
		PayloadHash:  [32]byte{0x33},
		RawTx:        []byte{0x44},
		StagedAt:     time.Now().UTC(),
		DispatchKeys: []string{"period:" + grantID + ":0"},
		GrantIDs:     []string{grantID},
	}
	if err := st.StageTransaction(ctx, tx, 3); !errors.Is(err, session.ErrGrantRevoking) {
		t.Fatalf("StageTransaction with active disable_grant = %v, want ErrGrantRevoking", err)
	}
	// Nonce state must remain untouched after refusal.
	state, err := st.LoadNonceState(ctx, core.Anvil, signer)
	if err != nil || len(state.Pending) != 0 {
		t.Fatalf("nonce state after refusal = %+v, %v", state, err)
	}
	// Once the revoke action is discarded/inactive, staging succeeds.
	if err := st.DiscardCallAction(ctx, action.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.StageTransaction(ctx, tx, 3); err != nil {
		t.Fatalf("StageTransaction after revoke discarded = %v, want nil", err)
	}
}
