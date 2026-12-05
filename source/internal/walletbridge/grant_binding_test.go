package walletbridge

import (
	"context"
	"errors"
	"testing"

	"accesslayer/internal/core"
)

func TestRequestGrantRequiresBindingBeforeOpeningBrowser(t *testing.T) {
	ctx := context.Background()
	refused := errors.New("binding unavailable")
	opened := false
	b := newTestInProcessBridge(t, Config{
		OpenURL: func(context.Context, string, string) error {
			opened = true
			return nil
		},
	})
	_, err := b.StartRequestGrant(ctx, "com.google.Chrome", RequestGrantRequest{
		From: testAddrValid, SessionSigner: testSessionValid, ChainID: core.Sepolia,
		PermissionType: GrantERC20Allowance, Asset: "USDC", Token: testTokenUSDC, Decimals: 6,
		Recipients: []string{testRecipientValid}, AllowanceAmount: core.UnitsFromUint64(1_000_000),
		StartTime: 1790000000, Expiry: 1792592000,
		BeforeOpen: func(_ context.Context, op Operation) error {
			if opened || b.ActiveOperation() != nil || op.Kind != KindRequestGrant || op.OperationID == "" {
				t.Fatalf("operation published before binding: %+v", op)
			}
			return refused
		},
	})
	if !errors.Is(err, refused) || opened || b.ActiveOperation() != nil {
		t.Fatalf("unbound grant launched: opened=%t, err=%v", opened, err)
	}
}
