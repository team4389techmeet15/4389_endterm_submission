package app

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/chain/query"
	"accesslayer/internal/core"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

func TestWalletReadHonorsModelArgsAndDefaultsToAllAssets(t *testing.T) {
	scope, catalog := walletReadTestScope(t, "whats my current balance")
	if !offered(catalog, chainBalanceTool) {
		t.Fatal("chain_get_balance not offered for casual phrasing")
	}
	if env := scope.environment(t.Context(), ""); !strings.Contains(env, "\nwallet: "+vault.MyWalletHandle+"\n") {
		t.Fatalf("environment missing [MY_WALLET]: %q", env)
	}

	// Empty assets defaults to all deployed/registered assets on active chain.
	req, applied, err := scope.prepareRead(t.Context(), query.KindBalance, chainToolArgs{Account: vault.MyWalletHandle})
	if err != nil || !slices.Equal(req.Assets, scope.assets) || !slices.Equal(applied.Assets, scope.assets) {
		t.Fatalf("default balance = %+v, %+v, %v; want %v", req, applied, err, scope.assets)
	}

	// Explicit model-chosen assets are honored.
	req, applied, err = scope.prepareRead(t.Context(), query.KindBalance, chainToolArgs{Account: vault.MyWalletHandle, Assets: []string{"usdc", "ETH"}})
	if err != nil || !slices.Equal(req.Assets, []string{"USDC", "ETH"}) || !slices.Equal(applied.Assets, []string{"USDC", "ETH"}) {
		t.Fatalf("explicit assets = %+v, %+v, %v; want [USDC ETH]", req, applied, err)
	}

	// Unregistered asset returns a clean recoverable error.
	var rec turn.RecoverableError
	if _, _, err := scope.prepareRead(t.Context(), query.KindBalance, chainToolArgs{Account: vault.MyWalletHandle, Assets: []string{"NOTATOKEN"}}); !errors.As(err, &rec) || rec.Code != "unsupported_asset" {
		t.Fatalf("unsupported asset err = %v, want unsupported_asset RecoverableError", err)
	}

	// Read tools stay allowed after web taint while proposals lock.
	for _, name := range []string{chainBalanceTool, chainActivityTool, chainExplainTxTool} {
		if !allowedAfterPageText(catalog, name) {
			t.Fatalf("tainted turn denied the read tool %s", name)
		}
	}
	if allowedAfterPageText(catalog, draftTransferTool) {
		t.Fatal("tainted turn allowed the proposal tool")
	}
}

func TestWalletReadHonorsActivityFiltersAndResolverBounds(t *testing.T) {
	scope, _ := walletReadTestScope(t, "Check Alice's history")
	contactHandle := ""
	for h, ent := range scope.ingress.Inventory.Addresses {
		if strings.HasPrefix(h, "[CONTACT_") && ent.Address == aliceAddr {
			contactHandle = h
		}
	}
	if contactHandle == "" {
		t.Fatalf("missing [CONTACT_N] for Alice in %+v", scope.ingress.Inventory.Addresses)
	}

	req, applied, err := scope.prepareRead(t.Context(), query.KindActivity, chainToolArgs{
		Account:      vault.MyWalletHandle,
		Asset:        "USDC",
		Since:        "2026-11-20",
		Until:        "2026-11-25",
		Counterparty: contactHandle,
		OutgoingOnly: true,
	})
	if err != nil {
		t.Fatalf("prepareRead activity: %v", err)
	}
	wantSince := time.Date(2026, time.November, 20, 0, 0, 0, 0, time.Local)
	wantUntil := time.Date(2026, time.November, 25, 0, 0, 0, 0, time.Local)
	if req.Asset != "USDC" || req.Counterparty != aliceAddr || !req.OutgoingOnly ||
		!req.Since.Equal(wantSince) || !req.Until.Equal(wantUntil) ||
		applied.Counterparty != contactHandle || applied.Since != "2026-11-20" || applied.UntilBefore != "2026-11-25" || !applied.OutgoingOnly {
		t.Fatalf("activity = %+v, applied = %+v", req, applied)
	}

	// Inverted dates return invalid_date_range recoverable error.
	var rec turn.RecoverableError
	if _, _, err := scope.prepareRead(t.Context(), query.KindActivity, chainToolArgs{
		Account: vault.MyWalletHandle, Since: "2026-11-25", Until: "2026-11-20",
	}); !errors.As(err, &rec) || rec.Code != "invalid_date_range" {
		t.Fatalf("inverted date err = %v, want invalid_date_range", err)
	}
}

func TestWalletReadTransactionHashResolvesViaResolver(t *testing.T) {
	hash := sha256.Sum256([]byte("declared transaction"))
	raw := fmt.Sprintf("0x%x", hash)
	scope, catalog := walletReadTestScope(t, "Explain "+raw, raw)
	if !offered(catalog, chainExplainTxTool) {
		t.Fatal("chain_explain_tx not offered")
	}
	req, err := scope.chainRequest(t.Context(), query.KindExplainTx, chainToolArgs{Transaction: "[TX_1]"})
	if err != nil || req.Hash != hash {
		t.Fatalf("explain tx [TX_1] = %x, %v", req.Hash, err)
	}
	var txErr turn.RecoverableError
	if _, err := scope.chainRequest(t.Context(), query.KindExplainTx, chainToolArgs{Transaction: "[TX_99]"}); !errors.As(err, &txErr) || txErr.Code != "unknown_tx" {
		t.Fatalf("unknown tx [TX_99] returned %v, want RecoverableError(unknown_tx)", err)
	}
}

func TestWalletReadResolverBlocksUntrustedAccounts(t *testing.T) {
	scope, _ := walletReadTestScope(t, "Show my Work balance")
	for _, kind := range []string{query.KindBalance, query.KindActivity} {
		for _, bad := range []string{"[EXT_ADDR_1]", "[PERSON_1]", "[ADDR_99]", "[CONTACT_99]"} {
			var recErr turn.RecoverableError
			if _, _, err := scope.prepareRead(t.Context(), kind, chainToolArgs{Account: bad}); !errors.As(err, &recErr) || recErr.Code != "untrusted_handle" {
				t.Errorf("%s(%s) = %v, want RecoverableError(untrusted_handle)", kind, bad, err)
			}
		}
	}
}

func walletReadTestScope(t *testing.T, prompt string, declaredTx ...string) (*toolScope, turn.Catalog) {
	t.Helper()
	ctx := t.Context()
	h := newTestHarness(t)
	if err := h.store.UpsertRPCProfile(ctx, store.RPCProfile{
		ID: "read-scope", Label: "Anvil", ChainID: core.Anvil, SafeOrigin: "http://127.0.0.1:8545",
		SecretRef: "00000000000000000000000000000001",
	}, true); err != nil {
		t.Fatal(err)
	}
	wallet := core.Address{0x32}
	if _, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: wallet.Checksum()}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.AddContact(ctx, AddContactRequest{Label: "Alice", Address: aliceAddr.Checksum()}); err != nil {
		t.Fatal(err)
	}
	detector := &lexiconDetector{surfaces: map[string]vault.Kind{"Alice": vault.KindPerson, "Work": vault.KindPerson}}
	conv := newConversation(t, h)
	for _, hash := range declaredTx {
		coord, err := thread.Open(ctx, h.store, conv, thread.Config{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := coord.RegisterUserDeclaredTxHash(ctx, 1, hash); err != nil {
			t.Fatal(err)
		}
	}
	coord, res, err := h.api.screenUserTurnResult(ctx, conv, 1, prompt, nil, detector, true)
	if err != nil {
		t.Fatal(err)
	}
	inv, err := h.api.buildInventory(ctx, coord, res.Text)
	if err != nil {
		t.Fatal(err)
	}
	scope := &toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 1), screened: res.Text, seq: 1,
		ingress: IngressTurn{ScreenedText: res.Text, Spans: res.Spans, Inventory: inv}}
	if _, err := scope.bindTurnAliases(ctx, prompt, nil); err != nil {
		t.Fatal(err)
	}
	catalog, err := scope.catalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return scope, catalog
}
