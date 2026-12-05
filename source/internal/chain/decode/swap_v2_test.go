package decode

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"accesslayer/internal/core"
)

// The Uniswap V2 vectors were recorded with the pinned cast 1.10.0 on 2026-11-27:
//
//	cast calldata "swapExactETHForTokens(uint256,address[],address,uint256)" 1677795951 "[WETH,USDC]" OWNER 1900000000
//	cast calldata "swapExactTokensForETH(uint256,uint256,address[],address,uint256)" 1000000000 500000000000000000 "[USDC,WETH]" OWNER 1900000000
var v2Vectors = []defiVector{
	{
		name: "uniswap_v2_eth_for_tokens", target: defiV2Router, value: "1000000000000000000",
		hex: "7ff36ab5" +
			"000000000000000000000000000000000000000000000000000000006401226f" +
			"0000000000000000000000000000000000000000000000000000000000000080" +
			"00000000000000000000000070997970c51812dc3a010c7d01b50e0d17dc79c8" +
			"00000000000000000000000000000000000000000000000000000000713fb300" +
			"0000000000000000000000000000000000000000000000000000000000000002" +
			"000000000000000000000000c02aaa39b223fe8d0a0e5c4f27ead9083c756cc2" +
			"000000000000000000000000a0b86991c6218b36c1d19d4a2e9eb0ce3606eb48",
		want: DefiCall{
			Kind: KindUniswapV2ETHForTokens, Target: defiAddr(defiV2Router),
			ValueWei: defiUnits("1000000000000000000"), AmountIn: defiUnits("1000000000000000000"),
			TokenIn: defiAddr(defiWETH), TokenOut: defiAddr(defiUSDC), MinOut: defiUnits("1677795951"),
			Recipient: defiAddr(defiOwner), Deadline: 1900000000,
		},
		words: []string{"MinOut", "", "Recipient", "Deadline", "", "TokenIn", "TokenOut"},
	},
	{
		name: "uniswap_v2_tokens_for_eth", target: defiV2Router, value: "0",
		hex: "18cbafe5" +
			"000000000000000000000000000000000000000000000000000000003b9aca00" +
			"00000000000000000000000000000000000000000000000006f05b59d3b20000" +
			"00000000000000000000000000000000000000000000000000000000000000a0" +
			"00000000000000000000000070997970c51812dc3a010c7d01b50e0d17dc79c8" +
			"00000000000000000000000000000000000000000000000000000000713fb300" +
			"0000000000000000000000000000000000000000000000000000000000000002" +
			"000000000000000000000000a0b86991c6218b36c1d19d4a2e9eb0ce3606eb48" +
			"000000000000000000000000c02aaa39b223fe8d0a0e5c4f27ead9083c756cc2",
		want: DefiCall{
			Kind: KindUniswapV2TokensForETH, Target: defiAddr(defiV2Router),
			AmountIn: defiUnits("1000000000"), MinOut: defiUnits("500000000000000000"),
			TokenIn: defiAddr(defiUSDC), TokenOut: defiAddr(defiWETH),
			Recipient: defiAddr(defiOwner), Deadline: 1900000000,
		},
		words: []string{"AmountIn", "MinOut", "", "Recipient", "Deadline", "", "TokenIn", "TokenOut"},
	},
}

const defiV2Router = "0x7a250d5630B4cF539739dF2C5dAcb4c659F2488D"

func TestV2RoundTrip(t *testing.T) {
	protocols, tokens := defiRegistries(t)
	targets := NewTargets(protocols, tokens)
	for _, v := range v2Vectors {
		got, err := DecodeCall(v.payload(t), targets)
		if err != nil || got != v.want {
			t.Fatalf("%s: decoded %+v, %v\nwant %+v", v.name, got, err, v.want)
		}
		if err := CheckOwnProceeds(got, defiAddr(defiOwner)); err != nil {
			t.Fatalf("%s: CheckOwnProceeds: %v", v.name, err)
		}
		if err := CheckTargets(got, protocols, tokens); err != nil {
			t.Fatalf("%s: CheckTargets: %v", v.name, err)
		}
	}
}

// TestV2RefusesThreeTokenPath keeps the V2 codec to one pair: a path of three tokens, even
// with canonical offsets, is refused.
func TestV2RefusesThreeTokenPath(t *testing.T) {
	targets := defiTargets(t)
	dai := defiAddr("0x6B175474E89094C44Da98b954EedeAC495271d0F")
	for _, v := range v2Vectors {
		p := v.payload(t)
		lenAt := 4 + 32*(len(v.words)-3)
		data := bytes.Clone(p.Data[:lenAt])
		data = append(data, uintWord(3)...)
		data = append(data, p.Data[lenAt+32:]...)
		data = append(data, append(make([]byte, 12), dai[:]...)...)
		p.Data = data
		if got, err := DecodeCall(p, targets); !errors.Is(err, ErrMalformed) {
			t.Fatalf("%s with three tokens: %+v, %v, want ErrMalformed", v.name, got, err)
		}
	}
}

func TestV2RefusesNonCanonicalCalls(t *testing.T) {
	targets := defiTargets(t)
	stranger := defiAddr(defiStranger)
	buy, sell := "uniswap_v2_eth_for_tokens", "uniswap_v2_tokens_for_eth"
	cases := []struct {
		name, vector string
		edit         func(*testing.T, []byte)
		why          string
	}{
		{"buy path offset", buy, func(_ *testing.T, d []byte) { d[4+32+31] = 0xa0 }, "path is not in place"},
		{"sell path offset", sell, func(_ *testing.T, d []byte) { d[4+64+31] = 0x80 }, "path is not in place"},
		{"buy to another account", buy, func(_ *testing.T, d []byte) { copy(d[4+64+12:], stranger[:]) }, "recipient is not the sender"},
		{"sell to another account", sell, func(_ *testing.T, d []byte) { copy(d[4+96+12:], stranger[:]) }, "recipient is not the sender"},
		{"buy path not from WETH", buy, func(_ *testing.T, d []byte) { copy(d[4+5*32:4+6*32], d[4+6*32:4+7*32]) }, "path does not start at WETH"},
		{"sell path not to WETH", sell, func(_ *testing.T, d []byte) { copy(d[4+7*32:4+8*32], d[4+6*32:4+7*32]) }, "path does not end at WETH"},
		{"buy zero minimum", buy, func(_ *testing.T, d []byte) { copy(d[4:36], make([]byte, 32)) }, "zero amount"},
		{"sell zero amount", sell, func(_ *testing.T, d []byte) { copy(d[4:36], make([]byte, 32)) }, "zero amount"},
		{"buy deadline above u64", buy, func(_ *testing.T, d []byte) { d[4+96+23] = 0x01 }, "high bytes in uint64"},
		{"sell dirty token padding", sell, func(_ *testing.T, d []byte) { d[4+6*32] = 0x01 }, "high bytes in address"},
	}
	for _, tc := range cases {
		p := vectorByName(t, tc.vector).payload(t)
		tc.edit(t, p.Data)
		if got, err := DecodeCall(p, targets); !errors.Is(err, ErrMalformed) || !strings.Contains(err.Error(), tc.why) {
			t.Errorf("%s: %+v, %v, want %q", tc.name, got, err, tc.why)
		}
	}
	// A buy without value and a sale with value are refused.
	noValue := vectorByName(t, buy).payload(t)
	noValue.Value = core.ZeroUnits()
	if _, err := DecodeCall(noValue, targets); !errors.Is(err, ErrMalformed) {
		t.Errorf("buy without value: %v", err)
	}
	withValue := vectorByName(t, sell).payload(t)
	withValue.Value = core.UnitsFromUint64(1)
	if _, err := DecodeCall(withValue, targets); !errors.Is(err, ErrMalformed) {
		t.Errorf("sale with value: %v", err)
	}
}
