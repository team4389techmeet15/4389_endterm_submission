package xchain

import (
	"math/big"
	"testing"

	"accesslayer/internal/chain/decode"
	"accesslayer/internal/core"
)

func TestBuildDepositAndIndependentDecode(t *testing.T) {
	owner := must("0x1111111111111111111111111111111111111111")
	for _, id := range []uint64{BaseSepolia, OPSepolia} {
		c, err := BuildDeposit(core.Sepolia, id, owner, big.NewInt(10_000_000_000_000_000))
		if err != nil {
			t.Fatal(err)
		}
		if err := DecodeDeposit(id, owner, c); err != nil {
			t.Fatal(err)
		}
		if err := decode.BridgeDeposit(c.Data, owner); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDepositGuards(t *testing.T) {
	owner := must("0x1111111111111111111111111111111111111111")
	for _, tc := range []struct {
		chain  core.ChainID
		dest   uint64
		amount *big.Int
	}{{core.Anvil, BaseSepolia, big.NewInt(1e14)}, {core.Sepolia, 1, big.NewInt(1e14)}, {core.Sepolia, BaseSepolia, big.NewInt(0)}, {core.Sepolia, BaseSepolia, big.NewInt(-1)}} {
		if _, err := BuildDeposit(tc.chain, tc.dest, owner, tc.amount); err == nil {
			t.Fatal("accepted invalid deposit")
		}
	}
}

func TestDepositAcceptsAnyPositiveAmount(t *testing.T) {
	owner := must("0x1111111111111111111111111111111111111111")
	big1000 := new(big.Int).Mul(big.NewInt(1000), big.NewInt(1e18))
	for _, amount := range []*big.Int{big.NewInt(1), big.NewInt(1e17 + 1), big1000} {
		if _, err := BuildDeposit(core.Sepolia, BaseSepolia, owner, amount); err != nil {
			t.Errorf("amount %s refused: %v", amount, err)
		}
	}
}
