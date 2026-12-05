package venue

import (
	"math/big"
	"testing"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

// A token-in fill decodes without its approval only through DecodeFillWithAllowance; the
// strict DecodeFill still refuses it.
func TestDecodeFillWithAllowance(t *testing.T) {
	reg, _ := registry.Load(core.Sepolia)
	v, _ := reg.V3TradeVenue()
	usdc, _ := reg.BySymbol("USDC")
	user := core.Address{19: 7}
	f := Fill{Shape: ShapeETHOut, Pool: v.Pools[1], TokenIn: usdc.Address, TokenOut: v.WETH9, AmountIn: big.NewInt(5_000_000),
		MinOut: big.NewInt(1), SqrtLimit: new(big.Int), Recipient: user, Deadline: 1_900_000_000}
	approve, call, err := BuildFill(v, f)
	if err != nil || approve == nil {
		t.Fatal(err)
	}
	if _, err := DecodeFill(v, nil, call); err == nil {
		t.Fatal("the strict decoder accepted a token-in fill without its approval")
	}
	back, err := DecodeFillWithAllowance(v, call)
	if err != nil || back.AmountIn.Cmp(f.AmountIn) != 0 || back.Recipient != user || back.TokenIn != usdc.Address {
		t.Fatalf("decoded %+v, %v", back, err)
	}
	call.To = usdc.Address
	if _, err := DecodeFillWithAllowance(v, call); err == nil {
		t.Fatal("a call to another target decoded")
	}
}
