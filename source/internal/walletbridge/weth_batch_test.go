package walletbridge

import (
	"testing"

	"accesslayer/internal/core"
)

// A batched WETH wrap targets the Sepolia WETH address, so a batch on another chain is refused
// in Go too, not only by the page.
func TestBatchedWrapNeedsSepolia(t *testing.T) {
	amt := core.UnitsFromUint64(1_000_000_000_000_000)
	wrap := BatchCallSpec{To: sepoliaWETH.Checksum(), ValueWei: amt, Data: []byte{0xd0, 0xe3, 0x0d, 0xb0},
		Summary: CallSummary{Kind: "weth_wrap", Asset: "WETH", Amount: amt.String(), Decimals: 18}}
	eth := BatchCallSpec{To: testRecipientValid, ValueWei: amt,
		Summary: CallSummary{Kind: "eth", Asset: "ETH", Recipient: testRecipientValid, Amount: amt.String(), Decimals: 18}}
	if _, _, err := validateSendBatchRequest(SendBatchRequest{From: testAddrValid, ChainID: core.Anvil, Calls: []BatchCallSpec{wrap, eth}}); err == nil {
		t.Fatal("a WETH wrap batch on Anvil was accepted")
	}
}
