package sim

import (
	"math/big"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/core"
)

// CheckSell accepts a correct token sale and catches each way one can go
// wrong: too little ETH back, a different amount of the token sold, another
// listed token moving, or an allowance left behind for the router.
func TestCheckSell(t *testing.T) {
	usdc, other := core.Address{0x1c}, core.Address{0x2d}
	pay := chain.Payment{Asset: "USDC", Token: usdc, Amount: core.UnitsFromUint64(5_000_000), Decimals: 6}
	fees := FeeQuote{GasLimit: 300_000, GasUsed: 200_000, EffectiveGasPrice: big.NewInt(10)}
	fee := big.NewInt(2_000_000) // 200_000 gas * 10 wei
	minOut := big.NewInt(1e15)
	sw := Swap{Token: usdc, MinOut: minOut, Sell: true}

	before := AccountState{Nonce: 3, ETH: big.NewInt(1e18), Tokens: map[core.Address]*big.Int{usdc: big.NewInt(9_000_000), other: big.NewInt(7)}}
	good := func() AccountState {
		eth := new(big.Int).Sub(before.ETH, fee)
		eth.Add(eth, minOut)
		return AccountState{Nonce: 4, ETH: eth, Tokens: map[core.Address]*big.Int{usdc: big.NewInt(4_000_000), other: big.NewInt(7)}}
	}
	run := func(after AccountState, allowance *big.Int) []Difference {
		return CheckSell(pay, sw, Effects{SenderBefore: before, SenderAfter: after}, fees, allowance)
	}

	if d := run(good(), big.NewInt(0)); len(d) != 0 {
		t.Fatalf("correct sale: %v", d)
	}
	less := good()
	less.ETH = new(big.Int).Sub(less.ETH, big.NewInt(1))
	if len(run(less, big.NewInt(0))) == 0 {
		t.Error("less than the minimum ETH accepted")
	}
	wrongAmount := good()
	wrongAmount.Tokens[usdc] = big.NewInt(3_000_000)
	if len(run(wrongAmount, big.NewInt(0))) == 0 {
		t.Error("a different amount sold accepted")
	}
	moved := good()
	moved.Tokens[other] = big.NewInt(6)
	if len(run(moved, big.NewInt(0))) == 0 {
		t.Error("another token moving accepted")
	}
	if len(run(good(), big.NewInt(1))) == 0 {
		t.Error("a leftover allowance accepted")
	}
	if len(run(good(), nil)) == 0 {
		t.Error("an unread allowance accepted")
	}
}
