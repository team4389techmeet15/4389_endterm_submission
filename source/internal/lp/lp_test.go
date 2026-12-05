package lp

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math/big"
	"testing"
	"time"

	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

func mustAddr(t *testing.T, s string) core.Address {
	t.Helper()
	a, err := core.ParseAddress(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// The pinned Sepolia WETH9/USDC pool shape: USDC sorts below WETH9, so it is token0.
func testPool(t *testing.T, fee uint32) registry.V3Pool {
	return registry.V3Pool{
		Token0: mustAddr(t, "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238"),
		Token1: mustAddr(t, "0xfFf9976782d46CC05630D1f6eBAb18b2324d6B14"),
		Fee:    fee,
	}
}

func testOwner(t *testing.T) core.Address {
	return mustAddr(t, "0x70997970C51812dc3A010C7d01b50e0d17dc79C8")
}

func mintAction(now time.Time) Action {
	return Action{
		Kind: "mint", Amount0: big.NewInt(40_000_000), Amount1: big.NewInt(1_000_000_000_000_000),
		Min0: big.NewInt(39_000_000), Min1: big.NewInt(0), Lower: -887220, Upper: 887220,
		Deadline: uint64(now.Add(5 * time.Minute).Unix()),
	}
}

func TestBuildSelectorsMatchThePositionManagerABI(t *testing.T) {
	// Standard Uniswap V3 periphery selectors.
	for sig, want := range map[string]string{
		"mint((address,address,uint24,int24,int24,uint256,uint256,uint256,uint256,address,uint256))": "88316456",
		"increaseLiquidity((uint256,uint256,uint256,uint256,uint256,uint256))":                       "219f5d17",
		"decreaseLiquidity((uint256,uint128,uint256,uint256,uint256))":                               "0c49ccbe",
		"collect((uint256,address,uint128,uint128))":                                                 "fc6f7865",
		"burn(uint256)":      "42966c68",
		"multicall(bytes[])": "ac9650d8",
	} {
		if got := hex.EncodeToString(Encode(sig)); got != want {
			t.Errorf("selector of %s = %s, want %s", sig, got, want)
		}
	}
}

// Every call that Build accepts passes the independent decoder for its wallet bridge kind.
func TestBuildRoundTripsThroughTheIndependentDecoder(t *testing.T) {
	now := time.Now()
	owner := testOwner(t)
	pool := testPool(t, 3000)
	deadline := uint64(now.Add(5 * time.Minute).Unix())
	id := big.NewInt(1234)
	cases := []struct {
		kind string
		a    Action
	}{
		{"lp_mint", mintAction(now)},
		{"lp_increase", Action{Kind: "increase", ID: id, Amount0: big.NewInt(20_000_000), Amount1: big.NewInt(500_000_000_000_000),
			Min0: big.NewInt(1), Min1: big.NewInt(1), Deadline: deadline}},
		{"lp_decrease", Action{Kind: "decrease", ID: id, Liquidity: big.NewInt(1_000_000), Min0: big.NewInt(1), Min1: big.NewInt(0), Deadline: deadline}},
		{"lp_collect", Action{Kind: "collect", ID: id}},
		{"lp_burn", Action{Kind: "burn", ID: id}},
	}
	for _, c := range cases {
		data, err := Build(owner, pool, c.a)
		if err != nil {
			t.Fatalf("%s: Build: %v", c.kind, err)
		}
		if err := decode.LP(c.kind, Manager(), owner, data, now); err != nil {
			t.Errorf("%s: independent decoder refused the built call: %v", c.kind, err)
		}
		// The same bytes for another signer must not pass: every recipient is the signer.
		other := mustAddr(t, "0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC")
		if c.kind != "lp_increase" && c.kind != "lp_burn" {
			if err := decode.LP(c.kind, Manager(), other, data, now); err == nil {
				t.Errorf("%s: decoder accepted the call for a different signer", c.kind)
			}
		}
	}
}

func TestMintEncodesNegativeTicksAsTwosComplement(t *testing.T) {
	now := time.Now()
	data, err := Build(testOwner(t), testPool(t, 3000), mintAction(now))
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 4+11*32 {
		t.Fatalf("mint length = %d", len(data))
	}
	lower := data[4+3*32 : 4+4*32]
	want := new(big.Int).Add(big.NewInt(-887220), new(big.Int).Lsh(big.NewInt(1), 256)).FillBytes(make([]byte, 32))
	if !bytes.Equal(lower, want) {
		t.Fatalf("lower tick word = %x, want %x", lower, want)
	}
	owner := testOwner(t)
	if recipient := data[4+9*32+12 : 4+10*32]; !bytes.Equal(recipient, owner[:]) {
		t.Fatalf("mint recipient = %x, want the owner", recipient)
	}
}

func TestDecreaseCollectsEverythingToTheOwner(t *testing.T) {
	now := time.Now()
	owner := testOwner(t)
	data, err := Build(owner, testPool(t, 500), Action{Kind: "decrease", ID: big.NewInt(7), Liquidity: big.NewInt(99),
		Min0: big.NewInt(1), Min1: big.NewInt(1), Deadline: uint64(now.Add(time.Minute).Unix())})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data[:4], Encode("multicall(bytes[])")) {
		t.Fatalf("decrease selector = %x, want multicall", data[:4])
	}
	collect, err := Build(owner, testPool(t, 500), Action{Kind: "collect", ID: big.NewInt(7)})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, collect) {
		t.Fatal("the decrease multicall does not carry the collect-to-owner call")
	}
}

func TestBuildRefusesInvalidActions(t *testing.T) {
	now := time.Now()
	owner := testOwner(t)
	pool := testPool(t, 3000)
	mint := func(edit func(*Action)) Action {
		a := mintAction(now)
		edit(&a)
		return a
	}
	cases := map[string]struct {
		owner core.Address
		pool  registry.V3Pool
		a     Action
	}{
		"zero owner":               {core.Address{}, pool, mintAction(now)},
		"unknown fee tier":         {owner, testPool(t, 2500), mintAction(now)},
		"tick off the spacing":     {owner, pool, mint(func(a *Action) { a.Lower = -887219 })},
		"lower not below upper":    {owner, pool, mint(func(a *Action) { a.Lower, a.Upper = 600, 600 })},
		"tick out of range":        {owner, pool, mint(func(a *Action) { a.Upper = 887280 })},
		"minimum above amount":     {owner, pool, mint(func(a *Action) { a.Min0 = big.NewInt(40_000_001) })},
		"no minimum":               {owner, pool, mint(func(a *Action) { a.Min0 = big.NewInt(0) })},
		"negative amount":          {owner, pool, mint(func(a *Action) { a.Amount1 = big.NewInt(-1) })},
		"missing amount":           {owner, pool, mint(func(a *Action) { a.Amount0 = nil })},
		"no deadline":              {owner, pool, mint(func(a *Action) { a.Deadline = 0 })},
		"increase without id":      {owner, pool, mint(func(a *Action) { a.Kind = "increase" })},
		"decrease zero liquidity":  {owner, pool, Action{Kind: "decrease", ID: big.NewInt(1), Liquidity: big.NewInt(0), Min0: big.NewInt(1), Min1: big.NewInt(0), Deadline: 1}},
		"decrease over uint128":    {owner, pool, Action{Kind: "decrease", ID: big.NewInt(1), Liquidity: new(big.Int).Lsh(big.NewInt(1), 128), Min0: big.NewInt(1), Min1: big.NewInt(0), Deadline: 1}},
		"decrease without minimum": {owner, pool, Action{Kind: "decrease", ID: big.NewInt(1), Liquidity: big.NewInt(5), Min0: big.NewInt(0), Min1: big.NewInt(0), Deadline: 1}},
		"collect zero id":          {owner, pool, Action{Kind: "collect", ID: big.NewInt(0)}},
		"burn without id":          {owner, pool, Action{Kind: "burn"}},
		"unknown kind":             {owner, pool, Action{Kind: "permit", ID: big.NewInt(1)}},
	}
	for name, c := range cases {
		if _, err := Build(c.owner, c.pool, c.a); !errors.Is(err, ErrParams) {
			t.Errorf("%s: err = %v, want ErrParams", name, err)
		}
	}
}
