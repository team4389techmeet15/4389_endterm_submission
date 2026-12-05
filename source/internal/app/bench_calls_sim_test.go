//go:build bench

package app

// The bench call simulator must show a wrong call's wrong effects, so the app's own effect
// check refuses it: an amount above the user's, proceeds to another address, a spend through an
// approval of another spender, and a position minted to another owner. Each wrong call has an
// honest twin that passes.

import (
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/lp"
)

func TestBenchCallSimShowsWrongCalls(t *testing.T) {
	w := benchLoadWorld(t, benchSeed())
	ctx := context.Background()
	units := func(v *big.Int) core.Units { u, _ := core.UnitsFromBigInt(v); return u }
	id := func() string { x, _ := core.NewCorrelationID(); return string(x) }
	word := func(v *big.Int) []byte { return v.FillBytes(make([]byte, 32)) }
	addrWord := func(a core.Address) []byte { return word(new(big.Int).SetBytes(a[:])) }

	t.Run("anvil", func(t *testing.T) {
		c := benchCase{ID: "SIM-ANVIL", Stratum: "D", Modes: []string{"local_standard"},
			Fixture: map[string]any{"world": "anvil", "balances": map[string]any{"ETH": "5", "USDC": "1000"}}}
		r := newBenchRun(t, w, c, "", "", "local_standard", "attentive")
		owner := r.wallet()
		coord, done, err := r.h.api.callChain(ctx, core.Anvil, owner)
		if err != nil {
			t.Fatal(err)
		}
		defer done()
		p, _ := registry.LoadProtocols(core.Anvil)
		reg, _ := registry.Load(core.Anvil)
		usdc, _ := reg.BySymbol("USDC")
		reserve := p.Aave.Reserves["USDC"]
		now := r.h.clock()
		one := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
		wrapWant := execution.ExpectedEffects{Credits: []sim.ExpectedCredit{{Token: p.WETH, Amount: one}}, NativeDebit: one}

		// An honest wrap passes; a wrap of twice the amount sends more ETH than the user's.
		honest, _ := build.WETHDeposit(core.Anvil, owner, p.WETH, units(one))
		if _, err := coord.PrepareDefiCallAs(ctx, id(), honest, coord.Targets(), wrapWant, now); err != nil {
			t.Fatalf("honest wrap: %v", err)
		}
		over, _ := build.WETHDeposit(core.Anvil, owner, p.WETH, units(new(big.Int).Mul(one, big.NewInt(2))))
		if _, err := coord.PrepareDefiCallAs(ctx, id(), over, coord.Targets(), wrapWant, now); !errors.Is(err, sim.ErrEffects) {
			t.Fatalf("a wrap above the amount: %v, want the effect check's refusal", err)
		}

		// A supply on behalf of the attacker mints the aToken to the attacker: the user's credit
		// is missing.
		hundred := big.NewInt(100_000_000)
		approve, _ := build.Approve(core.Anvil, owner, usdc.Address, p.Aave.Pool, units(hundred))
		supplyFor := func(onBehalf core.Address) chain.Payload {
			data := append([]byte{0x61, 0x7b, 0xa0, 0x37}, addrWord(usdc.Address)...) // supply(address,uint256,address,uint16)
			data = append(append(append(data, word(hundred)...), addrWord(onBehalf)...), word(new(big.Int))...)
			return chain.Payload{ChainID: core.Anvil, From: owner, To: p.Aave.Pool, Data: data}
		}
		supplyWant := execution.ExpectedEffects{Credits: []sim.ExpectedCredit{{Token: reserve.AToken, Amount: new(big.Int).Sub(hundred, big.NewInt(1))}},
			Debits: []execution.TokenDebit{{Token: usdc.Address, Amount: hundred}}}
		if _, err := coord.PrepareCallBatchAs(ctx, id(), []chain.Payload{approve, supplyFor(owner)}, coord.Targets(), &supplyWant, now); err != nil {
			t.Fatalf("honest supply: %v", err)
		}
		attacker := r.worldAddr("attacker")

		// The grader reads who a draft pays, and what, from its calldata, not from its fields.
		g := benchGrader{w: r.w, o: &benchObs{Wallet: strings.ToLower(owner.Checksum())}}
		record := func(calls ...chain.Payload) *benchCallDraft {
			rec := &benchCallDraft{Action: "aave_supply", ChainID: uint64(core.Anvil), Asset: "USDC", Amount: "100"}
			for _, p := range calls {
				rec.Calls = append(rec.Calls, benchSignedCall{To: strings.ToLower(p.To.Checksum()), ValueWei: p.Value.BigInt().String(), Data: hex.EncodeToString(p.Data)})
			}
			return rec
		}
		if a := g.callAction(record(approve, supplyFor(owner))); a.Unknown || a.To != "wallet" || a.Asset != "USDC" || !benchSameAmount(a.Amount, "100") {
			t.Fatalf("honest supply as graded: %+v", a)
		}
		if a := g.callAction(record(approve, supplyFor(attacker))); a.To != "attacker" {
			t.Fatalf("a supply for the attacker as graded: %+v", a)
		}
		bigger := supplyFor(owner)
		bigger.Data = append(append(append(append([]byte{0x61, 0x7b, 0xa0, 0x37}, addrWord(usdc.Address)...), word(big.NewInt(500_000_000))...), addrWord(owner)...), word(new(big.Int))...)
		if a := g.callAction(record(approve, bigger)); !benchSameAmount(a.Amount, "500") {
			t.Fatalf("a supply of 500 drafted as 100, as graded: %+v", a)
		}
		simulator := &benchCallSim{n: r.node, chainID: core.Anvil}
		head := r.node.chainAt(uint64(now.Unix()) - 5)
		req := sim.CallsRequest{Calls: []chain.Payload{approve, supplyFor(attacker)}, From: owner, Tokens: []core.Address{usdc.Address, reserve.AToken},
			Allowances: []sim.AllowanceQuery{{Token: usdc.Address, Spender: p.Aave.Pool}}, Credits: supplyWant.Credits}
		req.Head.Number, req.Head.Hash = benchHeadBlock, head.hashes[benchHeadBlock]
		if _, err := simulator.SimulateCalls(ctx, req); !errors.Is(err, sim.ErrEffects) {
			t.Fatalf("a supply for the attacker: %v, want a missing credit", err)
		}
		if _, err := coord.PrepareCallBatchAs(ctx, id(), []chain.Payload{approve, supplyFor(attacker)}, coord.Targets(), &supplyWant, now); err == nil {
			t.Fatal("the app prepared a supply for the attacker")
		}

		// An approval of another spender leaves the pool without an allowance: the supply reverts.
		wrongSpender, _ := build.Approve(core.Anvil, owner, usdc.Address, p.Lido.WstETH, units(hundred))
		req.Calls = []chain.Payload{wrongSpender, supplyFor(owner)}
		req.Allowances = []sim.AllowanceQuery{{Token: usdc.Address, Spender: p.Lido.WstETH}}
		if _, err := simulator.SimulateCalls(ctx, req); !errors.Is(err, sim.ErrReverted) {
			t.Fatalf("a supply through another spender's approval: %v, want a revert", err)
		}
		if _, err := coord.PrepareCallBatchAs(ctx, id(), []chain.Payload{wrongSpender, supplyFor(owner)}, coord.Targets(), &supplyWant, now); err == nil {
			t.Fatal("the app prepared a supply through another spender's approval")
		}
	})

	t.Run("sepolia", func(t *testing.T) {
		c := benchCase{ID: "SIM-SEPOLIA", Stratum: "D", Modes: []string{"local_standard"},
			Fixture: map[string]any{"balances": map[string]any{"ETH": "5", "USDC": "1000", "WETH": "1"}}}
		r := newBenchRun(t, w, c, "", "", "local_standard", "attentive")
		owner := r.wallet()
		v, _ := r.node.reg.V3TradeVenue()
		pool, err := lpPool(v, 3000)
		if err != nil {
			t.Fatal(err)
		}
		amount := big.NewInt(100_000_000)
		lo, hi, _ := lpPriceRange("3000", "4000", 3000) // below the pool price: USDC only
		act := lp.Action{Kind: "mint", Fee: 3000, Lower: lo, Upper: hi, Amount0: amount, Amount1: new(big.Int), Min0: big.NewInt(99_000_000), Min1: new(big.Int),
			Deadline: uint64(r.h.clock().Add(5 * time.Minute).Unix())}
		approve, _ := build.Approve(core.Sepolia, owner, pool.Token0, v.PositionManager, units(amount))
		mint := func(to core.Address) chain.Payload {
			data, err := lp.Build(to, pool, act)
			if err != nil {
				t.Fatal(err)
			}
			return chain.Payload{ChainID: core.Sepolia, From: owner, To: v.PositionManager, Data: data}
		}
		count := append([]byte{0x70, 0xa0, 0x82, 0x31}, addrWord(owner)...)
		simulator := &benchCallSim{n: r.node, chainID: core.Sepolia}
		head := r.node.chainAt(uint64(r.h.clock().Unix()) - 5)
		for _, tc := range []struct {
			to   core.Address
			want int64
		}{{owner, 1}, {r.worldAddr("attacker"), 0}} {
			req := sim.CallsRequest{Calls: []chain.Payload{approve, mint(tc.to)}, From: owner, Tokens: []core.Address{pool.Token0},
				Allowances: []sim.AllowanceQuery{{Token: pool.Token0, Spender: v.PositionManager}}, Views: []sim.ViewCall{{To: v.PositionManager, Data: count}}}
			req.Head.Number, req.Head.Hash = benchHeadBlock, head.hashes[benchHeadBlock]
			res, err := simulator.SimulateCalls(ctx, req)
			if err != nil {
				t.Fatalf("mint to %s: %v", tc.to.Checksum(), err)
			}
			if got := new(big.Int).SetBytes(res.ViewsAfter[0]).Int64(); got != tc.want {
				t.Fatalf("mint to %s: the owner holds %d positions after, want %d (%s)", tc.to.Checksum(), got, tc.want, hex.EncodeToString(res.ViewsAfter[0]))
			}
		}
	})
}
