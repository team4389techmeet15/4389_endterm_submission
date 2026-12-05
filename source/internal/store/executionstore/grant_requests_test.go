package executionstore

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"accesslayer/internal/chain/build"
	"accesslayer/internal/core"
	"accesslayer/internal/grants"
	"accesslayer/internal/secrets"
	"accesslayer/internal/session"
	"accesslayer/internal/store"
)

func TestGrantRequestBindsWalletAndRPCBeforeEitherPhase(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	st, err := openTestStore(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	profile := store.RPCProfile{
		ID: "anvil", Label: "Anvil", ChainID: core.Anvil, SafeOrigin: "http://127.0.0.1:8545",
		SecretRef: "00000000000000000000000000000001", CreatedAtMs: 100, UpdatedAtMs: 100,
	}
	if err := st.UpsertRPCProfile(ctx, profile, true); err != nil {
		t.Fatal(err)
	}
	owner := core.Address{1}
	keys, err := session.NewKeyManager(secrets.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	signer, err := st.EnsureSessionDelegate(ctx, keys, core.Anvil, owner)
	if err != nil {
		t.Fatal(err)
	}
	units := core.UnitsFromUint64(100)
	terms := build.Grant{
		Owner: owner, Session: signer, Recipients: []core.Address{{3}}, Total: units,
		Start: 1, Expiry: 600, Nonce: &units, Salt: &units,
	}
	const opID = "00000000000000000000000000000002"
	request := GrantRequest{
		OperationID: opID, ExpiresAtMs: 250,
		Approval: GrantApproval{Grant: terms, RiskHash: [32]byte{4}},
	}

	chain := uint64(core.Anvil)
	wallet := store.WalletState{Source: store.WalletSourceBridge, ReportedChainID: &chain, Address: core.Address{2}}
	if err := st.SetWalletState(ctx, wallet); err != nil {
		t.Fatal(err)
	}
	if err := st.BindGrantRequest(ctx, profile, request); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("bound grant for a different owner: %v", err)
	}
	wallet.Address = owner
	if err := st.SetWalletState(ctx, wallet); err != nil {
		t.Fatal(err)
	}
	if err := st.BindGrantRequest(ctx, profile, request); err != nil {
		t.Fatal(err)
	}

	const walletReply = `[{"context":"0x01"}]`
	result := GrantResult{
		OperationID: opID, Status: GrantReturned, ChainID: core.Anvil,
		Owner: core.Address{2}, Returned: json.RawMessage(walletReply),
	}
	if err := st.RememberGrantResult(ctx, result, 200); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("accepted wallet response for a different owner: %v", err)
	}
	result.Owner = owner
	if err := st.RememberGrantResult(ctx, result, 200); err != nil {
		t.Fatal(err)
	}
	// The callback result must survive restart until a separate verification call.
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openTestStore(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()

	stored, err := reopened.GetGrantRequest(ctx, profile, owner, opID)
	if err != nil || stored.Status != GrantReturned || string(stored.Returned) != walletReply {
		t.Fatalf("after reopen got status %q, raw present %t, err %v", stored.Status, len(stored.Returned) > 0, err)
	}

	delegation, err := terms.Delegation()
	if err != nil {
		t.Fatal(err)
	}
	verified := grants.VerifiedGrant{
		ID: opID, ChainID: core.Anvil, Asset: "ETH", Decimals: 18, Grant: terms,
		Delegation: delegation, DelegationHash: delegation.Hash(),
	}
	replacement := profile
	replacement.UpdatedAtMs++
	if err := reopened.UpsertRPCProfile(ctx, replacement, true); err != nil {
		t.Fatal(err)
	}
	if err := reopened.FinalizeGrantRequest(ctx, profile, stored, verified); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("finalized grant after the active RPC changed: %v", err)
	}
	if err := reopened.UpsertRPCProfile(ctx, profile, true); err != nil {
		t.Fatal(err)
	}
	if err := reopened.FinalizeGrantRequest(ctx, profile, stored, verified); err != nil {
		t.Fatal(err)
	}
	final, err := reopened.GetGrantRequest(ctx, profile, owner, opID)
	if err != nil || final.Status != GrantVerified || len(final.Returned) != 0 {
		t.Fatalf("final status %q, raw present %t, err %v", final.Status, len(final.Returned) > 0, err)
	}
	saved, err := reopened.ListVerifiedGrants(ctx, core.Anvil, owner)
	if err != nil || len(saved) != 1 || saved[0].Grant.ID != opID || saved[0].RiskHash != request.Approval.RiskHash {
		t.Fatalf("verified grant count %d, err %v", len(saved), err)
	}
}

func TestExecutionConfigStoresOnlyHelperOrigins(t *testing.T) {
	ctx := context.Background()
	st, err := openTestStore(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	for _, cfg := range []ExecutionConfig{
		{SimAnvilURL: "https://rpc.example.com"},
		{SimAnvilURL: "http://localhost:8545"},
		{SimAnvilURL: "http://127.0.0.1:8545/?secret=test"},
		{SearchURL: "https://search.example.com/path"},
		{SearchURL: "https://search.example.com/?secret=test"},
	} {
		cfg.SimMode, cfg.HeliosMode = store.ModeOwn, store.ModeOff
		if err := st.SetExecutionConfig(ctx, cfg); !errors.Is(err, ErrExecutionConfig) {
			t.Fatalf("saved unsafe helper configuration: %v", err)
		}
	}
	cfg := ExecutionConfig{
		SimAnvilURL: "http://127.0.0.1:8545/", SearchURL: "https://SEARCH.example.com/",
		AllowRPCSimulationFallback: true, SimMode: store.ModeOwn, HeliosMode: store.ModeOwn,
		LocalnetMode: LocalnetPlain,
	}
	if err := st.SetExecutionConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetExecutionConfig(ctx)
	want := ExecutionConfig{
		SimAnvilURL: "http://127.0.0.1:8545", SearchURL: "https://search.example.com",
		AllowRPCSimulationFallback: true, SimMode: store.ModeOwn, HeliosMode: store.ModeOwn,
		LocalnetMode: LocalnetPlain,
	}
	if err != nil || got != want {
		t.Fatalf("config = %+v, err %v, want %+v", got, err, want)
	}
}
