package quote

import (
	"context"
	"encoding/hex"
	"errors"
	"testing"

	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/registry"
	"golang.org/x/crypto/sha3"
)

const (
	testStETH       = "0xae7ab96520DE3A18E5e111B5EaAb095312D7fE84"
	testWstETH      = "0x7f39C581F595B53c5cb19bD0b3f8dA6c935E2Ca0"
	testStorage     = "0x1d8f8f00cfa6758d7bE78336684788Fb0ee0Fa46"
	testDepositPool = "0xCE15294273CFb9D9b628F4D61636623decDF4fdC"
	testRETH        = "0xae78736Cd615f374D3085123A210448E74Fc6393"
	testSettings    = "0x52908400098527886E0F7030069857D2E4169EE7"
)

func testLido(t testing.TB) registry.Lido {
	return registry.Lido{StETH: addr(t, testStETH), WstETH: addr(t, testWstETH)}
}

func testRocket(t testing.TB) registry.RocketPool {
	return registry.RocketPool{Storage: addr(t, testStorage), DepositPool: addr(t, testDepositPool), RETH: addr(t, testRETH)}
}

func selectorHex(sig string) string {
	h := sha3.NewLegacyKeccak256()
	_, _ = h.Write([]byte(sig))
	return hex.EncodeToString(h.Sum(nil)[:4])
}

func addressReturn(t testing.TB, raw string) []byte {
	a := addr(t, raw)
	return append(make([]byte, 12), a[:]...)
}

func TestStakeSelectorsMatchSignatures(t *testing.T) {
	for sig, selector := range map[string][4]byte{
		"isStakingPaused()":         selectorIsStakingPaused,
		"getCurrentStakeLimit()":    selectorGetCurrentStakeLimit,
		"tokensPerStEth()":          selectorTokensPerStEth,
		"getAddress(bytes32)":       selectorGetAddress,
		"getDepositEnabled()":       selectorGetDepositEnabled,
		"getMinimumDeposit()":       selectorGetMinimumDeposit,
		"getDepositFee()":           selectorGetDepositFee,
		"getMaximumDepositAmount()": selectorGetMaximumDepositAmount,
		"getExchangeRate()":         selectorGetExchangeRate,
	} {
		if got := selectorHex(sig); got != hex.EncodeToString(selector[:]) {
			t.Errorf("selector %x, keccak256(%q)[:4] = %s", selector, sig, got)
		}
	}
}

// TestRocketKeysMatchStrings recomputes each RocketStorage key from its contract name.
func TestRocketKeysMatchStrings(t *testing.T) {
	for name, key := range map[string][32]byte{
		"rocketDepositPool":                rocketKeyDepositPool,
		"rocketDAOProtocolSettingsDeposit": rocketKeySettingsDeposit,
	} {
		h := sha3.NewLegacyKeccak256()
		_, _ = h.Write([]byte("contract.address" + name))
		if got := [32]byte(h.Sum(nil)); got != key {
			t.Errorf("%s: key %x, keccak256(\"contract.address\" + name) = %x", name, key, got)
		}
	}
}

func TestLidoState(t *testing.T) {
	steth := addr(t, testStETH)
	paused := scriptedCall{steth, selectorHex("isStakingPaused()")}
	limit := scriptedCall{steth, selectorHex("getCurrentStakeLimit()")}
	s := &scriptedCaller{t: t, answers: map[scriptedCall]func() ([]byte, error){
		paused: func() ([]byte, error) { return words(t, "0"), nil },
		limit:  func() ([]byte, error) { return words(t, "150000000000000000000000"), nil },
	}}
	p, l, err := LidoState(context.Background(), s, testLido(t))
	if err != nil || p || l != units(t, "150000000000000000000000") {
		t.Fatalf("LidoState = %v %s %v", p, l, err)
	}
	s.answers[paused] = func() ([]byte, error) { return words(t, "1"), nil }
	if p, _, err := LidoState(context.Background(), s, testLido(t)); err != nil || !p {
		t.Fatalf("paused LidoState = %v %v", p, err)
	}
	s.answers[paused] = func() ([]byte, error) { return words(t, "2"), nil }
	if _, _, err := LidoState(context.Background(), s, testLido(t)); !errors.Is(err, ErrBadResponse) {
		t.Fatalf("bool of 2: %v, want ErrBadResponse", err)
	}
	if _, _, err := LidoState(context.Background(), nil, testLido(t)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil caller: %v", err)
	}
	if _, _, err := LidoState(context.Background(), s, registry.Lido{}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("no stETH: %v", err)
	}
}

func TestWstETHPerStETH(t *testing.T) {
	s := &scriptedCaller{t: t, answers: map[scriptedCall]func() ([]byte, error){
		{addr(t, testWstETH), selectorHex("tokensPerStEth()")}: func() ([]byte, error) { return words(t, "820000000000000000"), nil },
	}}
	if got, err := WstETHPerStETH(context.Background(), s, testLido(t)); err != nil || got != units(t, "820000000000000000") {
		t.Fatalf("WstETHPerStETH = %s %v", got, err)
	}
}

func rocketScript(t *testing.T, pool string) *scriptedCaller {
	storage, settings := addr(t, testStorage), addr(t, testSettings)
	key := func(k [32]byte) string { return selectorHex("getAddress(bytes32)") + hex.EncodeToString(k[:]) }
	return &scriptedCaller{t: t, answers: map[scriptedCall]func() ([]byte, error){
		{storage, key(rocketKeyDepositPool)}:                      func() ([]byte, error) { return addressReturn(t, pool), nil },
		{storage, key(rocketKeySettingsDeposit)}:                  func() ([]byte, error) { return addressReturn(t, testSettings), nil },
		{settings, selectorHex("getDepositEnabled()")}:            func() ([]byte, error) { return words(t, "1"), nil },
		{settings, selectorHex("getMinimumDeposit()")}:            func() ([]byte, error) { return words(t, "10000000000000000"), nil },
		{settings, selectorHex("getDepositFee()")}:                func() ([]byte, error) { return words(t, "500000000000000"), nil },
		{addr(t, pool), selectorHex("getMaximumDepositAmount()")}: func() ([]byte, error) { return words(t, "3000000000000000000000"), nil },
		{addr(t, testRETH), selectorHex("getExchangeRate()")}:     func() ([]byte, error) { return words(t, "1130000000000000000"), nil },
	}}
}

func TestRocketState(t *testing.T) {
	got, err := RocketState(context.Background(), rocketScript(t, testDepositPool), testRocket(t))
	want := RocketStateView{
		DepositPool: addr(t, testDepositPool), DepositEnabled: true,
		MinDeposit: units(t, "10000000000000000"), MaxDeposit: units(t, "3000000000000000000000"),
		FeeBps: 5, RETHRate: units(t, "1130000000000000000"),
	}
	if err != nil || got != want {
		t.Fatalf("RocketState = %+v %v\nwant %+v", got, err, want)
	}
	// The deposit pool resolves now, so a moved pool is read and reported, not hidden.
	moved, err := RocketState(context.Background(), rocketScript(t, testSettings), testRocket(t))
	if err != nil || moved.DepositPool != addr(t, testSettings) {
		t.Fatalf("moved pool = %+v %v", moved, err)
	}
	s := rocketScript(t, testDepositPool)
	s.answers[scriptedCall{addr(t, testSettings), selectorHex("getDepositFee()")}] = func() ([]byte, error) {
		return words(t, "1000000000000000001"), nil
	}
	if _, err := RocketState(context.Background(), s, testRocket(t)); !errors.Is(err, ErrBadResponse) {
		t.Fatalf("fee above 100%%: %v, want ErrBadResponse", err)
	}
	if _, err := RocketState(context.Background(), s, registry.RocketPool{}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("no RocketStorage: %v", err)
	}
}

func TestCheckStake(t *testing.T) {
	pinned := testRocket(t)
	open := LidoStateView{StakeLimit: units(t, "100")}
	rp := RocketStateView{
		DepositPool: pinned.DepositPool, DepositEnabled: true,
		MinDeposit: units(t, "10"), MaxDeposit: units(t, "1000"),
	}
	movedRP := rp
	movedRP.DepositPool = addr(t, testSettings)
	closedRP := rp
	closedRP.DepositEnabled = false
	for _, tc := range []struct {
		name   string
		kind   decode.DefiKind
		amount string
		lido   LidoStateView
		rp     RocketStateView
		want   error
	}{
		{"submit within the limit", decode.KindLidoSubmit, "100", open, rp, nil},
		{"stake wrap within the limit", decode.KindLidoStakeWrap, "1", open, rp, nil},
		{"submit while paused", decode.KindLidoSubmit, "1", LidoStateView{Paused: true, StakeLimit: units(t, "100")}, rp, ErrStakingPaused},
		{"stake wrap while paused", decode.KindLidoStakeWrap, "1", LidoStateView{Paused: true, StakeLimit: units(t, "100")}, rp, ErrStakingPaused},
		{"submit above the limit", decode.KindLidoSubmit, "101", open, rp, ErrAboveStakeLimit},
		{"stake wrap above the limit", decode.KindLidoStakeWrap, "101", open, rp, ErrAboveStakeLimit},
		{"deposit within bounds", decode.KindRocketPoolDeposit, "10", open, rp, nil},
		{"deposit at the maximum", decode.KindRocketPoolDeposit, "1000", open, rp, nil},
		{"deposit below the minimum", decode.KindRocketPoolDeposit, "9", open, rp, ErrDepositBounds},
		{"deposit above the maximum", decode.KindRocketPoolDeposit, "1001", open, rp, ErrDepositBounds},
		{"deposit to a moved pool", decode.KindRocketPoolDeposit, "10", open, movedRP, ErrDepositPoolMoved},
		{"deposit while disabled", decode.KindRocketPoolDeposit, "10", open, closedRP, ErrStakingPaused},
		{"wrap needs no stake check", decode.KindWstETHWrap, "5000", LidoStateView{Paused: true}, RocketStateView{}, nil},
		{"not a staking kind", decode.KindAaveSupply, "1", open, rp, ErrInvalid},
		{"zero amount", decode.KindLidoSubmit, "0", open, rp, ErrInvalid},
	} {
		err := CheckStake(tc.kind, units(t, tc.amount), tc.lido, tc.rp, pinned)
		if (tc.want == nil) != (err == nil) || (tc.want != nil && !errors.Is(err, tc.want)) {
			t.Errorf("%s: CheckStake = %v, want %v", tc.name, err, tc.want)
		}
	}
	if err := CheckStake(decode.KindRocketPoolDeposit, units(t, "10"), open, rp, registry.RocketPool{}); !errors.Is(err, ErrDepositPoolMoved) {
		t.Fatalf("no pinned pool: %v, want ErrDepositPoolMoved", err)
	}
}

// A deposit fee between two basis points rounds up, so the quote never shows less fee
// than Rocket Pool takes.
func TestRocketFeeRoundsUp(t *testing.T) {
	s := rocketScript(t, testDepositPool)
	s.answers[scriptedCall{addr(t, testSettings), selectorHex("getDepositFee()")}] = func() ([]byte, error) {
		return words(t, "500000000000001"), nil
	}
	got, err := RocketState(context.Background(), s, testRocket(t))
	if err != nil || got.FeeBps != 6 {
		t.Fatalf("fee bps for a fee 1 wei above 5 bps = %d, %v; want 6", got.FeeBps, err)
	}
}
