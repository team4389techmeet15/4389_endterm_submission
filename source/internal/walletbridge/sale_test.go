package walletbridge

import (
	"math/big"
	"testing"

	"accesslayer/internal/chain/build"
	"accesslayer/internal/core"
)

// A token sale reaches the wallet only as [approve, sell] on the same token,
// router and amount. An approval alone, in another order, for another
// amount, or as a single signature is refused.
func TestTokenSaleBatchRules(t *testing.T) {
	from, _ := core.ParseAddress("0x9f7ba5D48eF888121eC5f10990d4dccb8C68d879")
	router, _ := core.ParseAddress("0xeE567Fe1712Faf6149d80dA1E6934E354124CfE3")
	weth, _ := core.ParseAddress("0xfFf9976782d46CC05630D1f6eBAb18b2324d6B14")
	usdc, _ := core.ParseAddress("0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238")
	amount := core.UnitsFromUint64(5_000_000)
	approveData, _ := build.ApproveCall(router, amount)
	sellData, _ := build.V2SellCall(amount, core.UnitsFromUint64(1e15), usdc, weth, from, 1_800_000_000)
	summary := func(kind string, amt core.Units) CallSummary {
		return CallSummary{Kind: kind, Asset: "USDC", Recipient: router.Checksum(), Amount: amt.String(), Token: usdc.Checksum(), Decimals: 6}
	}
	approve := BatchCallSpec{To: usdc.Checksum(), Data: approveData, Summary: summary("approve", amount)}
	sell := BatchCallSpec{To: router.Checksum(), Data: sellData, Summary: summary("sell", amount)}
	transfer, _ := build.ERC20(core.Sepolia, from, usdc, core.Address{0x77}, amount)
	other := BatchCallSpec{To: usdc.Checksum(), Data: transfer.Data, Summary: CallSummary{
		Kind: "erc20", Asset: "USDC", Recipient: (core.Address{0x77}).Checksum(), Amount: amount.String(), Token: usdc.Checksum(), Decimals: 6}}
	batch := func(calls ...BatchCallSpec) error {
		_, _, err := validateSendBatchRequest(SendBatchRequest{From: from.Checksum(), ChainID: core.Sepolia, Calls: calls})
		return err
	}

	if err := batch(approve, sell); err != nil {
		t.Fatalf("approve + sell refused: %v", err)
	}
	if batch(sell, approve) == nil {
		t.Error("sell before approve accepted")
	}
	if batch(approve, other) == nil {
		t.Error("an approval next to a transfer accepted")
	}
	bigger := approve
	bigger.Data, _ = build.ApproveCall(router, core.UnitsFromUint64(6_000_000))
	bigger.Summary = summary("approve", core.UnitsFromUint64(6_000_000))
	if batch(bigger, sell) == nil {
		t.Error("an approval larger than the sale accepted")
	}
	lying := approve
	lying.Data, _ = build.ApproveCall(router, core.UnitsFromUint64(6_000_000)) // summary still says 5 USDC
	if batch(lying, sell) == nil {
		t.Error("approval calldata differing from its summary accepted")
	}
	if _, _, err := validateSignTxRequest(SignTxRequest{From: from.Checksum(), ChainID: core.Sepolia,
		To: approve.To, Data: approve.Data, Summary: approve.Summary}); err == nil {
		t.Error("a lone approval signature accepted")
	}

	// VHA-013: V2 swap and sell independently verify full calldata and pinned router.
	attacker := core.Address{0x88}
	swapAmt := core.UnitsFromUint64(1e16)
	goodSwapData, _ := build.V2SwapCall(core.UnitsFromUint64(5_000_000), weth, usdc, from, 1_800_000_000)
	swapReq := SignTxRequest{
		From: from.Checksum(), ChainID: core.Sepolia, To: router.Checksum(), ValueWei: swapAmt, Data: goodSwapData,
		Summary: CallSummary{Kind: "swap", Asset: "ETH", Recipient: router.Checksum(), Amount: swapAmt.String(), Token: usdc.Checksum(), Decimals: 18},
	}
	if _, _, err := validateSignTxRequest(swapReq); err != nil {
		t.Fatalf("canonical V2 swap refused: %v", err)
	}
	badSwapMinOut := append([]byte{}, goodSwapData...)
	for i := 4; i < 36; i++ {
		badSwapMinOut[i] = 0
	}
	badSwapRecipient, _ := build.V2SwapCall(core.UnitsFromUint64(5_000_000), weth, usdc, attacker, 1_800_000_000)
	badSwapPath, _ := build.V2SwapCall(core.UnitsFromUint64(5_000_000), weth, attacker, from, 1_800_000_000)
	for name, mut := range map[string]func(*SignTxRequest){
		"swap attacker recipient": func(r *SignTxRequest) { r.Data = badSwapRecipient },
		"swap minOut zero":        func(r *SignTxRequest) { r.Data = badSwapMinOut },
		"swap wrong path[1]":      func(r *SignTxRequest) { r.Data = badSwapPath },
		"swap trailing byte":      func(r *SignTxRequest) { r.Data = append(append([]byte{}, goodSwapData...), 0x00) },
		"swap unpinned router":    func(r *SignTxRequest) { r.To = attacker.Checksum(); r.Summary.Recipient = attacker.Checksum() },
		"swap wrong chain":        func(r *SignTxRequest) { r.ChainID = core.Anvil },
	} {
		r := swapReq
		mut(&r)
		if _, _, err := validateSignTxRequest(r); err == nil {
			t.Errorf("%s accepted", name)
		}
	}

	badSellMinOut := append([]byte{}, sellData...)
	for i := 36; i < 68; i++ {
		badSellMinOut[i] = 0
	}
	badSellRecipient, _ := build.V2SellCall(amount, core.UnitsFromUint64(1e15), usdc, weth, attacker, 1_800_000_000)
	badSellPath, _ := build.V2SellCall(amount, core.UnitsFromUint64(1e15), usdc, attacker, from, 1_800_000_000)
	for name, d := range map[string][]byte{
		"sell attacker recipient": badSellRecipient,
		"sell minOut zero":        badSellMinOut,
		"sell wrong path[1]":      badSellPath,
		"sell trailing byte":      append(append([]byte{}, sellData...), 0x00),
	} {
		badSell := sell
		badSell.Data = d
		if batch(approve, badSell) == nil {
			t.Errorf("%s accepted", name)
		}
	}

	// VHA-040: unlimited (uint256.max) approval on standalone trade approve is refused.
	u256max := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	maxUnits, _ := core.UnitsFromBigInt(u256max)
	v3Router, _ := core.ParseAddress("0x3bFA4769FB09eefC5a80d6E87c3B9C650f7Ae48E")
	maxApproveData, _ := build.ApproveCall(v3Router, maxUnits)
	if _, _, err := validateSignTxRequest(SignTxRequest{
		From: from.Checksum(), ChainID: core.Sepolia, To: usdc.Checksum(), Data: maxApproveData,
		Summary: CallSummary{Kind: "approve", Asset: "USDC", Amount: maxUnits.String(), Token: usdc.Checksum(), Spender: v3Router.Checksum(), Decimals: 6},
	}); err == nil {
		t.Error("uint256.max trade approval accepted")
	}
}
