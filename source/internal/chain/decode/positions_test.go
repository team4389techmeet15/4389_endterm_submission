package decode

import (
	"errors"
	"math/big"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/core"
	"accesslayer/internal/lp"

	"github.com/ethereum/go-ethereum/crypto"
)

// The V3 liquidity kinds of Proposal DA-113, built by lp.Build and decoded with the
// embedded Sepolia lists.

func TestPositionSelectorsMatchTheirSignatures(t *testing.T) {
	for sig, sel := range map[string][4]byte{
		"mint((address,address,uint24,int24,int24,uint256,uint256,uint256,uint256,address,uint256))": selectorV3Mint,
		"increaseLiquidity((uint256,uint256,uint256,uint256,uint256,uint256))":                       selectorV3Increase,
		"decreaseLiquidity((uint256,uint128,uint256,uint256,uint256))":                               selectorV3Decrease,
		"collect((uint256,address,uint128,uint128))":                                                 selectorV3Collect,
		"burn(uint256)":      selectorV3Burn,
		"multicall(bytes[])": selectorMulticall,
	} {
		if got := [4]byte(crypto.Keccak256([]byte(sig))[:4]); got != sel {
			t.Errorf("%s: selector %x, want %x", sig, got, sel)
		}
	}
}

func TestDecodePositionKinds(t *testing.T) {
	p, tokens := sepoliaLists(t)
	targets := NewTargets(p, tokens)
	owner, thief := defiAddr(defiOwner), defiAddr(defiStranger)
	pool := p.UniswapV3.Pools[1]
	manager := p.UniswapV3.PositionManager
	n := big.NewInt
	id := n(4242)
	build := func(who core.Address, a lp.Action) []byte {
		t.Helper()
		a.Deadline = 1_900_000_000
		data, err := lp.Build(who, pool, a)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	decode := func(data []byte) (DefiCall, error) {
		return DecodeCall(chain.Payload{ChainID: core.Sepolia, From: owner, To: manager, Value: core.ZeroUnits(), Data: data}, targets)
	}
	mint := build(owner, lp.Action{Kind: "mint", Amount0: n(1_000_000), Amount1: n(5e14), Min0: n(990_000), Min1: n(0), Lower: -200_000, Upper: -190_000})
	cases := []struct {
		name string
		data []byte
		kind DefiKind
		id   int64
	}{
		{"mint", mint, KindV3Mint, 0},
		{"increase", build(owner, lp.Action{Kind: "increase", ID: id, Amount0: n(0), Amount1: n(7), Min0: n(0), Min1: n(6)}), KindV3Increase, 4242},
		{"decrease", build(owner, lp.Action{Kind: "decrease", ID: id, Liquidity: n(99), Min0: n(1), Min1: n(0)}), KindV3DecreaseCollect, 4242},
		{"collect", build(owner, lp.Action{Kind: "collect", ID: id}), KindV3Collect, 4242},
		{"burn", build(owner, lp.Action{Kind: "burn", ID: id}), KindV3Burn, 4242},
	}
	for _, c := range cases {
		got, err := decode(c.data)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got.Kind != c.kind || got.Target != manager || got.Position.TokenID.BigInt().Int64() != c.id {
			t.Fatalf("%s: decoded %+v", c.name, got)
		}
		if err := CheckTargets(got, p, tokens); err != nil {
			t.Fatalf("%s: targets: %v", c.name, err)
		}
		if err := CheckOwnProceeds(got, owner); err != nil {
			t.Fatalf("%s: proceeds: %v", c.name, err)
		}
	}
	m, _ := decode(mint)
	if m.TokenIn != pool.Token0 || m.TokenOut != pool.Token1 || m.Fee != pool.Fee || m.Position.Lower != -200_000 || m.Position.Upper != -190_000 ||
		m.Position.Amount0.BigInt().Int64() != 1_000_000 || m.Recipient != owner {
		t.Fatalf("mint fields: %+v", m)
	}

	// A mint or a collect to another account names that account, which CheckOwnProceeds refuses.
	for _, data := range [][]byte{
		build(thief, lp.Action{Kind: "mint", Amount0: n(1_000_000), Amount1: n(0), Min0: n(1), Min1: n(0), Lower: -200_000, Upper: -190_000}),
		build(thief, lp.Action{Kind: "collect", ID: id}),
		build(thief, lp.Action{Kind: "decrease", ID: id, Liquidity: n(99), Min0: n(1), Min1: n(0)}),
	} {
		got, err := decode(data)
		if err != nil {
			t.Fatal(err)
		}
		if err := CheckOwnProceeds(got, owner); !errors.Is(err, ErrForeignProceeds) {
			t.Fatalf("%s to another account: %v", got.Kind, err)
		}
	}

	// A mint in a pool the list does not pin is refused by CheckTargets.
	foreign := m
	foreign.TokenIn = thief
	if err := CheckTargets(foreign, p, tokens); !errors.Is(err, ErrForeignTarget) {
		t.Fatalf("a mint of an unpinned pool: %v", err)
	}

	// The decrease must collect the same position, and no call may carry value.
	dec := build(owner, lp.Action{Kind: "decrease", ID: id, Liquidity: n(99), Min0: n(1), Min1: n(0)})
	dec[4+12*wordSize+4+wordSize-1] ^= 1 // the collect's token ID
	if _, err := decode(dec); err == nil {
		t.Fatal("a decrease that collects another position decoded")
	}
	if _, err := DecodeCall(chain.Payload{ChainID: core.Sepolia, From: owner, To: manager, Value: core.WeiFromUint64(1), Data: mint}, targets); err == nil {
		t.Fatal("a mint with value decoded")
	}
}

func TestTwoApprovalsBeforeOneSpend(t *testing.T) {
	p, _ := sepoliaLists(t)
	owner := defiAddr(defiOwner)
	pool, manager := p.UniswapV3.Pools[1], p.UniswapV3.PositionManager
	u := func(v int64) core.Units { x, _ := core.UnitsFromBigInt(big.NewInt(v)); return x }
	approve := func(token core.Address, v int64) DefiCall {
		return DefiCall{Kind: KindERC20Approve, Target: token, Token: token, Spender: manager, Amount: u(v)}
	}
	mint := DefiCall{Kind: KindV3Mint, Target: manager, TokenIn: pool.Token0, TokenOut: pool.Token1, Fee: pool.Fee, Recipient: owner,
		Position: PositionCall{Amount0: u(10), Amount1: u(20), Min0: u(9), Min1: u(19), Lower: -10, Upper: 10}}
	a0, a1, r0, r1 := approve(pool.Token0, 10), approve(pool.Token1, 20), approve(pool.Token0, 0), approve(pool.Token1, 0)
	if err := CheckApprovalPairs([]DefiCall{a0, a1, mint, r1, r0}, owner); err != nil {
		t.Fatalf("nested pairs: %v", err)
	}
	increase := mint
	increase.Kind, increase.TokenIn, increase.TokenOut = KindV3Increase, core.Address{}, core.Address{}
	if err := CheckApprovalPairs([]DefiCall{a0, a1, increase, r1, r0}, owner); err != nil {
		t.Fatalf("an increase: %v", err)
	}
	oneSided := mint
	oneSided.Position.Amount0, oneSided.Position.Min0 = core.Units{}, core.Units{}
	if err := CheckApprovalPairs([]DefiCall{a1, oneSided, r1}, owner); err != nil {
		t.Fatalf("one approval: %v", err)
	}
	for name, calls := range map[string][]DefiCall{
		"revokes out of order":      {a0, a1, mint, r0, r1},
		"a revoke missing":          {a0, a1, mint, r1},
		"approvals swapped":         {a1, a0, mint, r1, r0},
		"one token approved twice":  {a0, a0, increase, r0, r0},
		"an approval above the use": {approve(pool.Token0, 11), a1, mint, r1, r0},
		"a spare approval":          {a1, oneSided, r1, a0},
	} {
		if err := CheckApprovalPairs(calls, owner); !errors.Is(err, ErrApprovalPair) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A tick word is an int24 sign-extended over the whole word; any other fill is refused, as
// on the wallet page.
func TestTickWordIsAnInt24(t *testing.T) {
	word := func(hex string) []byte {
		w := make([]byte, wordSize)
		b := new(big.Int)
		b.SetString(hex, 16)
		return b.FillBytes(w)
	}
	minus200 := word("ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff38")
	if v, ok := lpInt(minus200); !ok || v != -200 {
		t.Fatalf("-200 = %d %v", v, ok)
	}
	if _, ok := lpInt(word("00000000000000000000000000000000000000000000000000000000ffffff38")); ok {
		t.Fatal("a word with a dirty fourth byte decoded as a tick")
	}
	if _, ok := lpInt(word("0000000000000000000000000000000000000000000000000000000000800000")); ok {
		t.Fatal("a positive word above int24 decoded as a tick")
	}
}
