package app

import (
	"testing"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

// Swaps on Sepolia go through the Uniswap V2 router; Anvil has none.
func TestSwapRouter(t *testing.T) {
	reg, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	v2, _ := reg.V2Venue()
	if got, ok := swapRouter(reg); !ok || got != v2.Router || got.Checksum() != "0xeE567Fe1712Faf6149d80dA1E6934E354124CfE3" {
		t.Fatalf("router %s, %v", got.Checksum(), ok)
	}
	anvil, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := swapRouter(anvil); ok {
		t.Fatal("Anvil has a router")
	}
}
