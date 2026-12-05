package app

import (
	"strings"
	"testing"
)

// Each read reaches the wallet API and, with no wallet, fails with a closed code.
func TestWalletFeatureToolsReachTheWalletAPI(t *testing.T) {
	h := newTestHarness(t)
	h.api.actionBridge = &fakeActionBridge{}

	for _, test := range []struct{ name, tool, args, want string }{
		{"GMX positions", "defi_read", `{"what":"gmx_positions"}`, "read_unavailable"},
		{"bridge history", "defi_read", `{"what":"bridge_history"}`, "wallet_not_set"},
		{"destination balance", "defi_read", `{"what":"destination_balance","destination":"Arbitrum Sepolia"}`, "wallet_not_set"},
		{"flash history", "defi_read", `{"what":"flash_history"}`, "wallet_not_set"},
		{"flash status", "defi_read", `{"what":"flash_status"}`, "wallet_not_set"},
		{"flash quote", "defi_read", `{"what":"flash_quote","asset":"USDC","amount":"100","source":"uniswap"}`, "wallet_not_set"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := runDefiTool(t, h, test.tool, test.args); !strings.Contains(got, test.want) {
				t.Fatalf("reply %q, want %q", got, test.want)
			}
		})
	}
}
