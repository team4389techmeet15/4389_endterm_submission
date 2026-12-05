package build_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"golang.org/x/crypto/sha3"
)

func swapTargets(t *testing.T) (registry.Protocols, registry.Registry, decode.Targets) {
	t.Helper()
	protocols, err := registry.LoadProtocols(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	return protocols, tokens, decode.NewTargets(protocols, tokens)
}

// Recorded with the pinned cast 1.10.0 on 2026-11-27:
//
//	in=$(cast calldata "exactInputSingle((address,address,uint24,address,uint256,uint256,uint160))" "(WETH,USDC,500,OWNER,1000000000000000000,1677795951,0)")
//	cast calldata "multicall(uint256,bytes[])" 1900000000 "[$in]"
//	in=$(cast calldata "exactOutputSingle((address,address,uint24,address,uint256,uint256,uint160))" "(WETH,USDC,3000,OWNER,1000000000,597580930094395338,0)")
//	cast calldata "multicall(uint256,bytes[])" 1900000000 "[$in]"
const (
	castRouter02ExactIn  = "5ae401dc00000000000000000000000000000000000000000000000000000000713fb30000000000000000000000000000000000000000000000000000000000000000400000000000000000000000000000000000000000000000000000000000000001000000000000000000000000000000000000000000000000000000000000002000000000000000000000000000000000000000000000000000000000000000e404e45aaf000000000000000000000000c02aaa39b223fe8d0a0e5c4f27ead9083c756cc2000000000000000000000000a0b86991c6218b36c1d19d4a2e9eb0ce3606eb4800000000000000000000000000000000000000000000000000000000000001f400000000000000000000000070997970c51812dc3a010c7d01b50e0d17dc79c80000000000000000000000000000000000000000000000000de0b6b3a7640000000000000000000000000000000000000000000000000000000000006401226f000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000"
	castRouter02ExactOut = "5ae401dc00000000000000000000000000000000000000000000000000000000713fb30000000000000000000000000000000000000000000000000000000000000000400000000000000000000000000000000000000000000000000000000000000001000000000000000000000000000000000000000000000000000000000000002000000000000000000000000000000000000000000000000000000000000000e45023b4df000000000000000000000000c02aaa39b223fe8d0a0e5c4f27ead9083c756cc2000000000000000000000000a0b86991c6218b36c1d19d4a2e9eb0ce3606eb480000000000000000000000000000000000000000000000000000000000000bb800000000000000000000000070997970c51812dc3a010c7d01b50e0d17dc79c8000000000000000000000000000000000000000000000000000000003b9aca00000000000000000000000000000000000000000000000000084b08b096d2efca000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000"
)

func TestSwapRouter02RoundTrip(t *testing.T) {
	protocols, tokens, targets := swapTargets(t)
	owner := mustAddr(t, defiOwner)
	weth, usdc, router := mustAddr(t, defiWETH), mustAddr(t, defiUSDC), protocols.UniswapV3.Router02
	exactIn, err := build.UniswapExactInputSingle(core.Anvil, owner, router, weth, usdc, 500, 1900000000,
		mustUnits(t, "1000000000000000000"), mustUnits(t, "1677795951"))
	if err != nil {
		t.Fatal(err)
	}
	exactOut, err := build.UniswapExactOutputSingle(core.Anvil, owner, router, weth, usdc, 3000, 1900000000,
		mustUnits(t, "1000000000"), mustUnits(t, "597580930094395338"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		payload chain.Payload
		cast    string
		want    decode.DefiCall
	}{
		{"exact in", exactIn, castRouter02ExactIn, decode.DefiCall{
			Kind: decode.KindUniswapV3ExactIn, Target: router, TokenIn: weth, TokenOut: usdc, Fee: 500,
			Recipient: owner, Deadline: 1900000000, AmountIn: mustUnits(t, "1000000000000000000"), MinOut: mustUnits(t, "1677795951"),
		}},
		{"exact out", exactOut, castRouter02ExactOut, decode.DefiCall{
			Kind: decode.KindUniswapV3ExactOut, Target: router, TokenIn: weth, TokenOut: usdc, Fee: 3000,
			Recipient: owner, Deadline: 1900000000, AmountOut: mustUnits(t, "1000000000"), MaxIn: mustUnits(t, "597580930094395338"),
		}},
	} {
		want, _ := hex.DecodeString(tc.cast)
		if !bytes.Equal(tc.payload.Data, want) {
			t.Fatalf("%s calldata\n got %x\nwant %x", tc.name, tc.payload.Data, want)
		}
		if tc.payload.To != router || tc.payload.From != owner || !tc.payload.Value.IsZero() || tc.payload.ChainID != core.Anvil {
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
}

func TestSwapBuildersRefuseInvalidInputs(t *testing.T) {
	from := mustAddr(t, defiOwner)
	weth, usdc, router := mustAddr(t, defiWETH), mustAddr(t, defiUSDC), mustAddr(t, defiRouter)
	one, zero, maxUnits := mustUnits(t, "1"), core.ZeroUnits(), mustUnits(t, uint256Max)
	var none core.Address
	const deadline = 1900000000
	for name, call := range map[string]func() (chain.Payload, error){
		"mainnet": func() (chain.Payload, error) {
			return build.UniswapExactInputSingle(core.Mainnet, from, router, weth, usdc, 500, deadline, one, one)
		},
		"zero sender": func() (chain.Payload, error) {
			return build.UniswapExactInputSingle(core.Anvil, none, router, weth, usdc, 500, deadline, one, one)
		},
		"zero router": func() (chain.Payload, error) {
			return build.UniswapExactInputSingle(core.Anvil, from, none, weth, usdc, 500, deadline, one, one)
		},
		"router is sender": func() (chain.Payload, error) {
			return build.UniswapExactInputSingle(core.Anvil, from, from, weth, usdc, 500, deadline, one, one)
		},
		"zero tokenIn": func() (chain.Payload, error) {
			return build.UniswapExactInputSingle(core.Anvil, from, router, none, usdc, 500, deadline, one, one)
		},
		"zero tokenOut": func() (chain.Payload, error) {
			return build.UniswapExactInputSingle(core.Anvil, from, router, weth, none, 500, deadline, one, one)
		},
		"same token": func() (chain.Payload, error) {
			return build.UniswapExactInputSingle(core.Anvil, from, router, weth, weth, 500, deadline, one, one)
		},
		"zero fee": func() (chain.Payload, error) {
			return build.UniswapExactInputSingle(core.Anvil, from, router, weth, usdc, 0, deadline, one, one)
		},
		"fee over uint24": func() (chain.Payload, error) {
			return build.UniswapExactInputSingle(core.Anvil, from, router, weth, usdc, 1<<24, deadline, one, one)
		},
		"zero deadline": func() (chain.Payload, error) {
			return build.UniswapExactInputSingle(core.Anvil, from, router, weth, usdc, 500, 0, one, one)
		},
		"zero amountIn": func() (chain.Payload, error) {
			return build.UniswapExactInputSingle(core.Anvil, from, router, weth, usdc, 500, deadline, zero, one)
		},
		"max amountIn": func() (chain.Payload, error) {
			return build.UniswapExactInputSingle(core.Anvil, from, router, weth, usdc, 500, deadline, maxUnits, one)
		},
		"zero minOut": func() (chain.Payload, error) {
			return build.UniswapExactInputSingle(core.Anvil, from, router, weth, usdc, 500, deadline, one, zero)
		},
		"out zero maxIn": func() (chain.Payload, error) {
			return build.UniswapExactOutputSingle(core.Anvil, from, router, weth, usdc, 500, deadline, one, zero)
		},
		"out same token": func() (chain.Payload, error) {
			return build.UniswapExactOutputSingle(core.Anvil, from, router, usdc, usdc, 500, deadline, one, one)
		},
		"out zero amount": func() (chain.Payload, error) {
			return build.UniswapExactOutputSingle(core.Anvil, from, router, weth, usdc, 500, deadline, zero, one)
		},
	} {
		payload, err := call()
		if !errors.Is(err, build.ErrInvalidCall) || payload.Data != nil {
			t.Errorf("%s: payload %+v, err = %v, want ErrInvalidCall", name, payload, err)
		}
	}
}

func TestSwapBuilderSelectorsMatchSignatures(t *testing.T) {
	p, err := build.UniswapExactInputSingle(core.Anvil, mustAddr(t, defiOwner), mustAddr(t, defiRouter),
		mustAddr(t, defiWETH), mustAddr(t, defiUSDC), 500, 1900000000, mustUnits(t, "1"), mustUnits(t, "1"))
	if err != nil {
		t.Fatal(err)
	}
	q, err := build.UniswapExactOutputSingle(core.Anvil, mustAddr(t, defiOwner), mustAddr(t, defiRouter),
		mustAddr(t, defiWETH), mustAddr(t, defiUSDC), 500, 1900000000, mustUnits(t, "1"), mustUnits(t, "1"))
	if err != nil {
		t.Fatal(err)
	}
	for sig, got := range map[string][]byte{
		"multicall(uint256,bytes[])": p.Data[:4],
		"exactInputSingle((address,address,uint24,address,uint256,uint256,uint160))":  p.Data[164:168],
		"exactOutputSingle((address,address,uint24,address,uint256,uint256,uint160))": q.Data[164:168],
	} {
		h := sha3.NewLegacyKeccak256()
		_, _ = h.Write([]byte(sig))
		if want := h.Sum(nil)[:4]; !bytes.Equal(got, want) {
			t.Errorf("%s: selector %x, want %x", sig, got, want)
		}
	}
}
