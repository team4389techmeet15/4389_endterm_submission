package decode_test

import (
	"encoding/hex"
	"testing"

	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

func TestReadV2SellRoundTrip(t *testing.T) {
	reg, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	v, _ := reg.V2Venue()
	usdc, _ := reg.BySymbol("USDC")
	from := core.Address{0x12}
	amountIn, minOut := core.UnitsFromUint64(5_000_000), core.UnitsFromUint64(1e15)
	data, err := build.V2SellCall(amountIn, minOut, usdc.Address, v.WETH, from, 1_800_000_000)
	if err != nil {
		t.Fatal(err)
	}
	got, diffs := decode.ReadV2Sell(v.Router, core.Units{}, data, v, usdc.Address, from, amountIn)
	if len(diffs) != 0 || got.MinOut.Cmp(minOut.BigInt()) != 0 || got.Deadline != 1_800_000_000 {
		t.Fatalf("got %+v, diffs %v", got, diffs)
	}

	// Each change is caught: another amount, another recipient, ETH sent along,
	// another router, or the buy call in place of the sell call.
	if _, d := decode.ReadV2Sell(v.Router, core.Units{}, data, v, usdc.Address, from, core.UnitsFromUint64(1)); len(d) == 0 {
		t.Error("another amount accepted")
	}
	if _, d := decode.ReadV2Sell(v.Router, core.Units{}, data, v, usdc.Address, core.Address{0x34}, amountIn); len(d) == 0 {
		t.Error("another recipient accepted")
	}
	if _, d := decode.ReadV2Sell(v.Router, core.UnitsFromUint64(1), data, v, usdc.Address, from, amountIn); len(d) == 0 {
		t.Error("ETH value accepted")
	}
	if _, d := decode.ReadV2Sell(core.Address{0x56}, core.Units{}, data, v, usdc.Address, from, amountIn); len(d) == 0 {
		t.Error("another router accepted")
	}
	buy, _ := build.V2SwapCall(minOut, v.WETH, usdc.Address, from, 1_800_000_000)
	if _, d := decode.ReadV2Sell(v.Router, core.Units{}, buy, v, usdc.Address, from, amountIn); len(d) == 0 {
		t.Error("buy call accepted as a sale")
	}
}

func TestApproveRoundTrip(t *testing.T) {
	spender, amount := core.Address{0xab}, core.UnitsFromUint64(5_000_000)
	data, err := build.ApproveCall(spender, amount)
	if err != nil {
		t.Fatal(err)
	}
	gotSpender, gotAmount, err := decode.Approve(data)
	if err != nil || gotSpender != spender || gotAmount != amount {
		t.Fatalf("got %s %s %v", gotSpender.Checksum(), gotAmount, err)
	}
	if _, _, err := decode.Approve(append(data, 0)); err == nil {
		t.Error("trailing byte accepted")
	}
	if _, err := build.ApproveCall(spender, core.Units{}); err == nil {
		t.Error("zero approval built")
	}
}

// The encodings match Foundry's ABI encoder (cast calldata), byte for byte.
func TestSellEncodingMatchesABI(t *testing.T) {
	reg, _ := registry.Load(core.Sepolia)
	v, _ := reg.V2Venue()
	usdc, _ := reg.BySymbol("USDC")
	sell, err := build.V2SellCall(core.UnitsFromUint64(5_000_000), core.UnitsFromUint64(1e15), usdc.Address, v.WETH, core.Address{0x12}, 1_800_000_000)
	if err != nil || "0x"+hex.EncodeToString(sell) != "0x18cbafe500000000000000000000000000000000000000000000000000000000004c4b4000000000000000000000000000000000000000000000000000038d7ea4c6800000000000000000000000000000000000000000000000000000000000000000a00000000000000000000000001200000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000006b49d20000000000000000000000000000000000000000000000000000000000000000020000000000000000000000001c7d4b196cb0c7b01d743fbc6116a902379c7238000000000000000000000000fff9976782d46cc05630d1f6ebab18b2324d6b14" {
		t.Errorf("sell = 0x%x, %v", sell, err)
	}
	approve, err := build.ApproveCall(v.Router, core.UnitsFromUint64(5_000_000))
	if err != nil || "0x"+hex.EncodeToString(approve) != "0x095ea7b3000000000000000000000000ee567fe1712faf6149d80da1e6934e354124cfe300000000000000000000000000000000000000000000000000000000004c4b40" {
		t.Errorf("approve = 0x%x, %v", approve, err)
	}
}
