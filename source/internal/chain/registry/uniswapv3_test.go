package registry

import (
	"bytes"
	"testing"

	"accesslayer/internal/core"
)

func TestUniswapV3SepoliaVenue(t *testing.T) {
	reg, err := Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	v, ok := reg.V3TradeVenue()
	if !ok {
		t.Fatal("Sepolia has no Uniswap V3 venue")
	}
	usdc, ok := reg.BySymbol("USDC")
	if !ok {
		t.Fatal("Sepolia registry has no USDC")
	}
	if len(v.Pools) != 4 {
		t.Fatalf("pools = %d, want 4", len(v.Pools))
	}
	seen := map[uint32]bool{}
	for _, p := range v.Pools {
		if bytes.Compare(p.Token0[:], p.Token1[:]) >= 0 {
			t.Errorf("pool %s: token0 must sort below token1", p.Address.Checksum())
		}
		if !p.Has(usdc.Address) || !p.Has(v.WETH9) {
			t.Errorf("pool %s does not pair registry USDC with WETH9", p.Address.Checksum())
		}
		if seen[p.Fee] {
			t.Errorf("fee %d listed twice", p.Fee)
		}
		seen[p.Fee] = true
	}
	if got := v.PoolsFor(usdc.Address, v.WETH9); len(got) != 4 {
		t.Errorf("PoolsFor(USDC, WETH9) = %d pools, want 4", len(got))
	}
	if got := v.PoolsFor(usdc.Address, usdc.Address); len(got) != 0 {
		t.Errorf("PoolsFor(USDC, USDC) = %d pools, want 0", len(got))
	}
	// The returned venue is a copy: editing it must not change the registry.
	v.Pools[0].Fee = 1
	again, _ := reg.V3TradeVenue()
	if again.Pools[0].Fee == 1 {
		t.Error("V3TradeVenue returned a shared pool slice")
	}
}

func TestUniswapV3AnvilHasNoVenue(t *testing.T) {
	reg, err := Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reg.V3TradeVenue(); ok {
		t.Fatal("Anvil must not offer a Uniswap V3 venue")
	}
}
