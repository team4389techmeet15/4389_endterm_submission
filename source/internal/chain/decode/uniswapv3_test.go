package decode

import (
	"encoding/hex"
	"errors"
	"testing"

	"accesslayer/internal/core"
)

// Reference calldata produced with Foundry cast 1.5.1 on 2026-11-26 (the same
// bytes internal/trade/venue tests against; the two decoders share no code).
const (
	v3GoldenETHIn   = "5ae401dc000000000000000000000000000000000000000000000000000000006955b900000000000000000000000000000000000000000000000000000000000000004000000000000000000000000000000000000000000000000000000000000000020000000000000000000000000000000000000000000000000000000000000040000000000000000000000000000000000000000000000000000000000000016000000000000000000000000000000000000000000000000000000000000000e404e45aaf000000000000000000000000fff9976782d46cc05630d1f6ebab18b2324d6b140000000000000000000000001c7d4b196cb0c7b01d743fbc6116a902379c723800000000000000000000000000000000000000000000000000000000000001f400000000000000000000000090f79bf6eb2c4f870365e785982e1f101e93b906000000000000000000000000000000000000000000000000002386f26fc10000000000000000000000000000000000000000000000000000000000001a862940000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000412210e8a00000000000000000000000000000000000000000000000000000000"
	v3GoldenETHOut  = "5ae401dc000000000000000000000000000000000000000000000000000000006955b900000000000000000000000000000000000000000000000000000000000000004000000000000000000000000000000000000000000000000000000000000000020000000000000000000000000000000000000000000000000000000000000040000000000000000000000000000000000000000000000000000000000000016000000000000000000000000000000000000000000000000000000000000000e404e45aaf0000000000000000000000001c7d4b196cb0c7b01d743fbc6116a902379c7238000000000000000000000000fff9976782d46cc05630d1f6ebab18b2324d6b140000000000000000000000000000000000000000000000000000000000000bb800000000000000000000000000000000000000000000000000000000000000020000000000000000000000000000000000000000000000000000000005f5e1000000000000000000000000000000000000000000000000000007cd1f6a87be40000000000000000000000000000000000000126913a23d15be7dd9292c174e2e00000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000004449404b7c0000000000000000000000000000000000000000000000000007cd1f6a87be4000000000000000000000000090f79bf6eb2c4f870365e785982e1f101e93b90600000000000000000000000000000000000000000000000000000000"
	v3GoldenApprove = "095ea7b30000000000000000000000003bfa4769fb09eefc5a80d6e87c3b9c650f7ae48e0000000000000000000000000000000000000000000000000000000005f5e100"
)

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestUniswapV3FillGoldens(t *testing.T) {
	user, _ := core.ParseAddress("0x90F79bf6EB2c4f870365E785982E1f101E93b906")
	weth, _ := core.ParseAddress("0xfFf9976782d46CC05630D1f6eBAb18b2324d6B14")
	usdc, _ := core.ParseAddress("0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238")

	in, err := UniswapV3Fill(mustHex(t, v3GoldenETHIn))
	if err != nil {
		t.Fatal(err)
	}
	if !in.RefundETH || in.Unwrap || in.TokenIn != weth || in.TokenOut != usdc || in.Fee != 500 || in.Recipient != user ||
		in.AmountIn.String() != "10000000000000000" || in.MinOut.String() != "445000000" || in.SqrtLimit.Sign() != 0 || in.Deadline != 1767225600 {
		t.Errorf("ETH in = %+v", in)
	}
	out, err := UniswapV3Fill(mustHex(t, v3GoldenETHOut))
	if err != nil {
		t.Fatal(err)
	}
	if !out.Unwrap || out.RefundETH || out.TokenIn != usdc || out.TokenOut != weth || out.Fee != 3000 || out.Recipient != user ||
		out.AmountIn.String() != "100000000" || out.MinOut.String() != "2195859651935808" ||
		out.SqrtLimit.String() != "373408406279362669651211121544750" {
		t.Errorf("ETH out = %+v", out)
	}
	spender, amount, err := ApproveRaw(mustHex(t, v3GoldenApprove))
	if err != nil || spender.Checksum() != "0x3bFA4769FB09eefC5a80d6E87c3B9C650f7Ae48E" || amount.String() != "100000000" {
		t.Errorf("Approve = %s %v %v", spender.Checksum(), amount, err)
	}
}

func TestUniswapV3FillRefusesTampering(t *testing.T) {
	base := mustHex(t, v3GoldenETHIn)
	unwrap := mustHex(t, v3GoldenETHOut)
	mut := func(b []byte, i int, v byte) []byte {
		c := append([]byte{}, b...)
		c[i] = v
		return c
	}
	cases := map[string][]byte{
		"empty":            nil,
		"wrong selector":   mut(base, 0, 0x00),
		"trailing byte":    append(append([]byte{}, base...), 0),
		"nonzero padding":  mut(base, len(base)-1, 1),
		"dirty address":    mut(base, 200, 1), // high byte of the tokenIn word
		"truncated":        base[:len(base)-32],
		"unwrap min lower": mut(unwrap, len(unwrap)-28-32-1, 0x00), // last byte of the unwrap minimum
	}
	for name, data := range cases {
		if _, err := UniswapV3Fill(data); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, _, err := ApproveRaw(mustHex(t, v3GoldenApprove)[:67]); err == nil {
		t.Error("short approve accepted")
	}
	// VHA-040: ApproveRaw rejects unlimited approvals (>= 2^128 including uint256.max).
	u256max := append([]byte{}, mustHex(t, v3GoldenApprove)...)
	for i := 4 + 32; i < len(u256max); i++ {
		u256max[i] = 0xff
	}
	if _, _, err := ApproveRaw(u256max); !errors.Is(err, ErrMalformed) {
		t.Errorf("uint256.max approve: err = %v, want ErrMalformed", err)
	}
	u128Bound := append([]byte{}, mustHex(t, v3GoldenApprove)...)
	for i := 4 + 32; i < len(u128Bound); i++ {
		u128Bound[i] = 0
	}
	u128Bound[4+32+15] = 0x01 // 2^128
	if _, _, err := ApproveRaw(u128Bound); !errors.Is(err, ErrMalformed) {
		t.Errorf("2^128 approve: err = %v, want ErrMalformed", err)
	}
	u128Max := make([]byte, len(u128Bound))
	copy(u128Max, u128Bound)
	u128Max[4+32+15] = 0x00
	for i := 4 + 32 + 16; i < len(u128Max); i++ {
		u128Max[i] = 0xff // 2^128 - 1
	}
	if _, got, err := ApproveRaw(u128Max); err != nil || got.BitLen() != 128 {
		t.Errorf("2^128 - 1 approve: got=%v err=%v, want accepted 128-bit value", got, err)
	}
}
