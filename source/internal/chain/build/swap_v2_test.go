package build_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/core"
	"golang.org/x/crypto/sha3"
)

// Recorded with the pinned cast 1.10.0 on 2026-11-27:
//
//	cast calldata "swapExactETHForTokens(uint256,address[],address,uint256)" 1677795951 "[WETH,USDC]" OWNER 1900000000
//	cast calldata "swapExactTokensForETH(uint256,uint256,address[],address,uint256)" 1000000000 500000000000000000 "[USDC,WETH]" OWNER 1900000000
const (
	castV2ETHForTokens = "7ff36ab5000000000000000000000000000000000000000000000000000000006401226f000000000000000000000000000000000000000000000000000000000000008000000000000000000000000070997970c51812dc3a010c7d01b50e0d17dc79c800000000000000000000000000000000000000000000000000000000713fb3000000000000000000000000000000000000000000000000000000000000000002000000000000000000000000c02aaa39b223fe8d0a0e5c4f27ead9083c756cc2000000000000000000000000a0b86991c6218b36c1d19d4a2e9eb0ce3606eb48"
	castV2TokensForETH = "18cbafe5000000000000000000000000000000000000000000000000000000003b9aca0000000000000000000000000000000000000000000000000006f05b59d3b2000000000000000000000000000000000000000000000000000000000000000000a000000000000000000000000070997970c51812dc3a010c7d01b50e0d17dc79c800000000000000000000000000000000000000000000000000000000713fb3000000000000000000000000000000000000000000000000000000000000000002000000000000000000000000a0b86991c6218b36c1d19d4a2e9eb0ce3606eb48000000000000000000000000c02aaa39b223fe8d0a0e5c4f27ead9083c756cc2"
)

func TestV2RoundTrip(t *testing.T) {
	protocols, tokens, targets := swapTargets(t)
	owner := mustAddr(t, defiOwner)
	weth, usdc, router := protocols.WETH, mustAddr(t, defiUSDC), protocols.UniswapV2.Router02
	buy, err := build.V2EthForTokens(core.Anvil, owner, router, weth, usdc, mustUnits(t, "1000000000000000000"), mustUnits(t, "1677795951"), 1900000000)
	if err != nil {
		t.Fatal(err)
	}
	sell, err := build.V2TokensForEth(core.Anvil, owner, router, weth, usdc, mustUnits(t, "1000000000"), mustUnits(t, "500000000000000000"), 1900000000)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		payload chain.Payload
		cast    string
		value   string
		want    decode.DefiCall
	}{
		{"eth for tokens", buy, castV2ETHForTokens, "1000000000000000000", decode.DefiCall{
			Kind: decode.KindUniswapV2ETHForTokens, Target: router, ValueWei: mustUnits(t, "1000000000000000000"),
			AmountIn: mustUnits(t, "1000000000000000000"), MinOut: mustUnits(t, "1677795951"),
			TokenIn: weth, TokenOut: usdc, Recipient: owner, Deadline: 1900000000,
		}},
		{"tokens for eth", sell, castV2TokensForETH, "0", decode.DefiCall{
			Kind: decode.KindUniswapV2TokensForETH, Target: router, AmountIn: mustUnits(t, "1000000000"),
			MinOut: mustUnits(t, "500000000000000000"), TokenIn: usdc, TokenOut: weth, Recipient: owner, Deadline: 1900000000,
		}},
	} {
		want, _ := hex.DecodeString(tc.cast)
		if !bytes.Equal(tc.payload.Data, want) {
			t.Fatalf("%s calldata\n got %x\nwant %x", tc.name, tc.payload.Data, want)
		}
		if tc.payload.To != router || tc.payload.From != owner || tc.payload.Value != mustUnits(t, tc.value) {
			t.Fatalf("%s envelope = %+v", tc.name, tc.payload)
		}
		got, err := decode.DecodeCall(tc.payload, targets)
		if err != nil || got != tc.want {
			t.Fatalf("%s decoded %+v, %v\nwant %+v", tc.name, got, err, tc.want)
		}
		if err := decode.CheckTargets(got, protocols, tokens); err != nil {
			t.Fatalf("%s: CheckTargets: %v", tc.name, err)
		}
	}
	for sig, got := range map[string][]byte{
		"swapExactETHForTokens(uint256,address[],address,uint256)":         buy.Data[:4],
		"swapExactTokensForETH(uint256,uint256,address[],address,uint256)": sell.Data[:4],
	} {
		h := sha3.NewLegacyKeccak256()
		_, _ = h.Write([]byte(sig))
		if want := h.Sum(nil)[:4]; !bytes.Equal(got, want) {
			t.Errorf("%s: selector %x, want %x", sig, got, want)
		}
	}
}

func TestV2BuildersRefuseInvalidInputs(t *testing.T) {
	from := mustAddr(t, defiOwner)
	weth, usdc := mustAddr(t, defiWETH), mustAddr(t, defiUSDC)
	router := mustAddr(t, "0x7a250d5630B4cF539739dF2C5dAcb4c659F2488D")
	one, zero, maxUnits := mustUnits(t, "1"), core.ZeroUnits(), mustUnits(t, uint256Max)
	var none core.Address
	for name, call := range map[string]func() (chain.Payload, error){
		"buy mainnet": func() (chain.Payload, error) {
			return build.V2EthForTokens(core.Mainnet, from, router, weth, usdc, one, one, 1)
		},
		"buy zero value": func() (chain.Payload, error) {
			return build.V2EthForTokens(core.Anvil, from, router, weth, usdc, zero, one, 1)
		},
		"buy max value": func() (chain.Payload, error) {
			return build.V2EthForTokens(core.Anvil, from, router, weth, usdc, maxUnits, one, 1)
		},
		"buy zero minimum": func() (chain.Payload, error) {
			return build.V2EthForTokens(core.Anvil, from, router, weth, usdc, one, zero, 1)
		},
		"buy same token": func() (chain.Payload, error) {
			return build.V2EthForTokens(core.Anvil, from, router, weth, weth, one, one, 1)
		},
		"buy zero token": func() (chain.Payload, error) {
			return build.V2EthForTokens(core.Anvil, from, router, weth, none, one, one, 1)
		},
		"buy zero weth": func() (chain.Payload, error) {
			return build.V2EthForTokens(core.Anvil, from, router, none, usdc, one, one, 1)
		},
		"buy zero deadline": func() (chain.Payload, error) {
			return build.V2EthForTokens(core.Anvil, from, router, weth, usdc, one, one, 0)
		},
		"buy zero sender": func() (chain.Payload, error) {
			return build.V2EthForTokens(core.Anvil, none, router, weth, usdc, one, one, 1)
		},
		"sell zero amount": func() (chain.Payload, error) {
			return build.V2TokensForEth(core.Anvil, from, router, weth, usdc, zero, one, 1)
		},
		"sell zero minimum": func() (chain.Payload, error) {
			return build.V2TokensForEth(core.Anvil, from, router, weth, usdc, one, zero, 1)
		},
		"sell same token": func() (chain.Payload, error) {
			return build.V2TokensForEth(core.Anvil, from, router, usdc, usdc, one, one, 1)
		},
		"sell zero router": func() (chain.Payload, error) {
			return build.V2TokensForEth(core.Anvil, from, none, weth, usdc, one, one, 1)
		},
		"sell zero deadline": func() (chain.Payload, error) {
			return build.V2TokensForEth(core.Anvil, from, router, weth, usdc, one, one, 0)
		},
	} {
		payload, err := call()
		if !errors.Is(err, build.ErrInvalidCall) || payload.Data != nil {
			t.Errorf("%s: payload %+v, err = %v, want ErrInvalidCall", name, payload, err)
		}
	}
}
