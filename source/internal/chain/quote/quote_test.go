package quote

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"golang.org/x/crypto/sha3"
)

const (
	testWETH   = "0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2"
	testUSDC   = "0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48"
	testRouter = "0x68b3465833fb72A70ecDF485E0e4C7bD8665Fc45"
	testQuoter = "0x61fFE014bA17989E743c5F6cB21bF9697530B21e"
	testPool   = "0x87870Bca3F3fD6335C3F4ce8392D69350B4fA4E2"
	testOwner  = "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"

	uint256Max = "115792089237316195423570985008687907853269984665640564039457584007913129639935"
)

func addr(t testing.TB, raw string) core.Address {
	t.Helper()
	a, err := registry.ParseChecksumAddress(raw)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func units(t testing.TB, raw string) core.Units {
	t.Helper()
	u, err := core.ParseUnits(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// words packs decimal uint256 values into return data.
func words(t testing.TB, values ...string) []byte {
	t.Helper()
	var out []byte
	for _, v := range values {
		out = append(out, unitsWord(units(t, v))...)
	}
	return out
}

type scriptedCall struct {
	to   core.Address
	data string
}

// scriptedCaller answers each call from a fixed script and records it. An
// unscripted call fails the test.
type scriptedCaller struct {
	t       *testing.T
	answers map[scriptedCall]func() ([]byte, error)
	calls   []scriptedCall
}

func (s *scriptedCaller) CallContract(_ context.Context, to core.Address, data []byte) ([]byte, error) {
	call := scriptedCall{to, hex.EncodeToString(data)}
	s.calls = append(s.calls, call)
	answer, ok := s.answers[call]
	if !ok {
		s.t.Fatalf("unscripted call to %s with %s", to, call.data)
	}
	return answer()
}

var errReverted = fmt.Errorf("%w: test", read.ErrReverted)

// quoteCalldata is the exact QuoterV2 calldata for one fee tier.
// The fee 500 exact-input form and the fee 3000 exact-output form were recorded
// with cast 1.8.7 on 2026-11-26:
//
//	cast calldata "quoteExactInputSingle((address,address,uint256,uint24,uint160))" "(WETH,USDC,1000000000000000000,500,0)"
//	cast calldata "quoteExactOutputSingle((address,address,uint256,uint24,uint160))" "(WETH,USDC,1000000000,3000,0)"
func quoteCalldata(selector, amountWord string, fee uint32) string {
	return selector +
		"000000000000000000000000c02aaa39b223fe8d0a0e5c4f27ead9083c756cc2" +
		"000000000000000000000000a0b86991c6218b36c1d19d4a2e9eb0ce3606eb48" +
		amountWord +
		fmt.Sprintf("%064x", fee) +
		"0000000000000000000000000000000000000000000000000000000000000000"
}

const (
	oneEtherWord    = "0000000000000000000000000000000000000000000000000de0b6b3a7640000"
	thousandUSDWord = "000000000000000000000000000000000000000000000000000000003b9aca00"
)

func testUniswap(t testing.TB) registry.UniswapV3 {
	return registry.UniswapV3{
		Router02: addr(t, testRouter),
		QuoterV2: addr(t, testQuoter),
		FeeTiers: []uint32{500, 3000, 100, 10000},
	}
}

func TestSelectorsMatchSignatures(t *testing.T) {
	for sig, selector := range map[string][4]byte{
		"quoteExactInputSingle((address,address,uint256,uint24,uint160))":  selectorQuoteExactInputSingle,
		"quoteExactOutputSingle((address,address,uint256,uint24,uint160))": selectorQuoteExactOutputSingle,
		"getUserAccountData(address)":                                      selectorGetUserAccountData,
		"getReserveData(address)":                                          selectorGetReserveData,
		"getUserConfiguration(address)":                                    selectorGetUserConfiguration,
		"getUserEMode(address)":                                            selectorGetUserEMode,
		"getEModeCategoryCollateralConfig(uint8)":                          selectorGetEModeCategoryCollateralCfg,
		"getEModeCategoryCollateralBitmap(uint8)":                          selectorGetEModeCategoryCollateralBits,
		"getEModeCategoryData(uint8)":                                      selectorGetEModeCategoryData,
		"ADDRESSES_PROVIDER()":                                             selectorAddressesProvider,
		"getPriceOracle()":                                                 selectorGetPriceOracle,
		"getAssetPrice(address)":                                           selectorGetAssetPrice,
		"balanceOf(address)":                                               selectorBalanceOf,
		"allowance(address,address)":                                       selectorAllowance,
		"getAmountsOut(uint256,address[])":                                 selectorGetAmountsOut,
	} {
		h := sha3.NewLegacyKeccak256()
		_, _ = h.Write([]byte(sig))
		if got := [4]byte(h.Sum(nil)[:4]); got != selector {
			t.Errorf("selector %x, keccak256(%q)[:4] = %x", selector, sig, got)
		}
	}
}

func TestQuoteCalldataMatchesCast(t *testing.T) {
	const castIn = "c6a5026a000000000000000000000000c02aaa39b223fe8d0a0e5c4f27ead9083c756cc2000000000000000000000000a0b86991c6218b36c1d19d4a2e9eb0ce3606eb480000000000000000000000000000000000000000000000000de0b6b3a764000000000000000000000000000000000000000000000000000000000000000001f40000000000000000000000000000000000000000000000000000000000000000"
	const castOut = "bd21704a000000000000000000000000c02aaa39b223fe8d0a0e5c4f27ead9083c756cc2000000000000000000000000a0b86991c6218b36c1d19d4a2e9eb0ce3606eb48000000000000000000000000000000000000000000000000000000003b9aca000000000000000000000000000000000000000000000000000000000000000bb80000000000000000000000000000000000000000000000000000000000000000"
	if got := quoteCalldata("c6a5026a", oneEtherWord, 500); got != castIn {
		t.Fatalf("exact-input template\n got %s\nwant %s", got, castIn)
	}
	if got := quoteCalldata("bd21704a", thousandUSDWord, 3000); got != castOut {
		t.Fatalf("exact-output template\n got %s\nwant %s", got, castOut)
	}
}

func TestUniswapExactInPicksLargestOutput(t *testing.T) {
	quoter := addr(t, testQuoter)
	ok := func(amount string) func() ([]byte, error) {
		return func() ([]byte, error) { return words(t, amount, "7", "1", "90000"), nil }
	}
	reverted := func() ([]byte, error) { return nil, errReverted }
	call := func(fee uint32) scriptedCall {
		return scriptedCall{quoter, quoteCalldata("c6a5026a", oneEtherWord, fee)}
	}

	cases := []struct {
		name    string
		answers map[uint32]func() ([]byte, error)
		wantFee uint32
		wantOut string
		wantErr error
	}{
		{"largest of four", map[uint32]func() ([]byte, error){500: ok("1686227087"), 3000: ok("1681767314"), 100: ok("1685445247"), 10000: ok("1657556699")}, 500, "1686227087", nil},
		{"later tier is better", map[uint32]func() ([]byte, error){500: ok("1000"), 3000: ok("1200"), 100: ok("1100"), 10000: ok("1199")}, 3000, "1200", nil},
		{"last tier is best", map[uint32]func() ([]byte, error){500: ok("1"), 3000: ok("2"), 100: ok("3"), 10000: ok("4")}, 10000, "4", nil},
		{"first tier wins a tie", map[uint32]func() ([]byte, error){500: ok("5"), 3000: ok("9"), 100: ok("9"), 10000: ok("9")}, 3000, "9", nil},
		{"missing pools are skipped", map[uint32]func() ([]byte, error){500: reverted, 3000: reverted, 100: ok("42"), 10000: reverted}, 100, "42", nil},
		{"zero output is skipped", map[uint32]func() ([]byte, error){500: ok("0"), 3000: ok("17"), 100: ok("0"), 10000: reverted}, 3000, "17", nil},
		{"no pool at all", map[uint32]func() ([]byte, error){500: reverted, 3000: reverted, 100: reverted, 10000: reverted}, 0, "", ErrNoRoute},
		{"only empty pools", map[uint32]func() ([]byte, error){500: ok("0"), 3000: ok("0"), 100: ok("0"), 10000: ok("0")}, 0, "", ErrNoRoute},
		{"uint256 max output", map[uint32]func() ([]byte, error){500: ok("1"), 3000: ok(uint256Max), 100: reverted, 10000: reverted}, 3000, uint256Max, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &scriptedCaller{t: t, answers: map[scriptedCall]func() ([]byte, error){}}
			for fee, answer := range tc.answers {
				s.answers[call(fee)] = answer
			}
			got, err := UniswapExactIn(context.Background(), s, testUniswap(t), addr(t, testWETH), addr(t, testUSDC), units(t, "1000000000000000000"))
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || got != (Quote{}) {
					t.Fatalf("got %+v, err = %v, want %v", got, err, tc.wantErr)
				}
			} else {
				want := Quote{Fee: tc.wantFee, AmountIn: units(t, "1000000000000000000"), AmountOut: units(t, tc.wantOut)}
				if err != nil || got != want {
					t.Fatalf("got %+v, err = %v, want %+v", got, err, want)
				}
			}
			// Every pinned tier is asked once, in registry order, at the quoter only.
			wantCalls := []scriptedCall{call(500), call(3000), call(100), call(10000)}
			if len(s.calls) != len(wantCalls) {
				t.Fatalf("calls = %d, want %d", len(s.calls), len(wantCalls))
			}
			for i := range wantCalls {
				if s.calls[i] != wantCalls[i] {
					t.Fatalf("call %d = %+v, want %+v", i, s.calls[i], wantCalls[i])
				}
			}
		})
	}
}

func TestUniswapExactOutPicksSmallestInput(t *testing.T) {
	quoter := addr(t, testQuoter)
	ok := func(amount string) func() ([]byte, error) {
		return func() ([]byte, error) { return words(t, amount, "7", "1", "90000"), nil }
	}
	reverted := func() ([]byte, error) { return nil, errReverted }
	call := func(fee uint32) scriptedCall {
		return scriptedCall{quoter, quoteCalldata("bd21704a", thousandUSDWord, fee)}
	}
	cases := []struct {
		name    string
		answers map[uint32]func() ([]byte, error)
		wantFee uint32
		wantIn  string
		wantErr error
	}{
		{"smallest of four", map[uint32]func() ([]byte, error){500: ok("593030490884107610"), 3000: ok("594607890641189391"), 100: ok("593253649284990384"), 10000: ok("602629495874490031")}, 500, "593030490884107610", nil},
		{"later tier is cheaper", map[uint32]func() ([]byte, error){500: ok("900"), 3000: ok("800"), 100: ok("700"), 10000: ok("701")}, 100, "700", nil},
		{"first tier wins a tie", map[uint32]func() ([]byte, error){500: ok("9"), 3000: ok("5"), 100: ok("5"), 10000: ok("5")}, 3000, "5", nil},
		{"pools that cannot fill are skipped", map[uint32]func() ([]byte, error){500: reverted, 3000: ok("77"), 100: reverted, 10000: ok("78")}, 3000, "77", nil},
		{"zero input is skipped", map[uint32]func() ([]byte, error){500: ok("0"), 3000: ok("12"), 100: reverted, 10000: reverted}, 3000, "12", nil},
		{"no pool at all", map[uint32]func() ([]byte, error){500: reverted, 3000: reverted, 100: reverted, 10000: reverted}, 0, "", ErrNoRoute},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &scriptedCaller{t: t, answers: map[scriptedCall]func() ([]byte, error){}}
			for fee, answer := range tc.answers {
				s.answers[call(fee)] = answer
			}
			got, err := UniswapExactOut(context.Background(), s, testUniswap(t), addr(t, testWETH), addr(t, testUSDC), units(t, "1000000000"))
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || got != (Quote{}) {
					t.Fatalf("got %+v, err = %v, want %v", got, err, tc.wantErr)
				}
				return
			}
			want := Quote{Fee: tc.wantFee, AmountIn: units(t, tc.wantIn), AmountOut: units(t, "1000000000")}
			if err != nil || got != want {
				t.Fatalf("got %+v, err = %v, want %+v", got, err, want)
			}
			if len(s.calls) != 4 {
				t.Fatalf("calls = %d, want 4", len(s.calls))
			}
		})
	}
}

func TestUniswapQuoteFailsClosed(t *testing.T) {
	quoter := addr(t, testQuoter)
	weth, usdc := addr(t, testWETH), addr(t, testUSDC)
	amount := units(t, "1000000000000000000")
	transport := errors.New("connection reset")
	good := func() ([]byte, error) { return words(t, "1686227087", "7", "1", "90000"), nil }

	failing := []struct {
		name   string
		answer func() ([]byte, error)
		want   error
	}{
		{"transport error", func() ([]byte, error) { return nil, transport }, transport},
		{"reorged head", func() ([]byte, error) { return nil, read.ErrReorg }, read.ErrReorg},
		{"empty return data", func() ([]byte, error) { return nil, nil }, ErrBadResponse},
		{"one word only", func() ([]byte, error) { return words(t, "1"), nil }, ErrBadResponse},
		{"five words", func() ([]byte, error) { return words(t, "1", "2", "3", "4", "5"), nil }, ErrBadResponse},
		{"one byte short", func() ([]byte, error) { return words(t, "1", "2", "3", "4")[:127], nil }, ErrBadResponse},
	}
	for _, tc := range failing {
		t.Run(tc.name, func(t *testing.T) {
			// The failure is on the second tier, after a usable first quote: it must not be skipped.
			s := &scriptedCaller{t: t, answers: map[scriptedCall]func() ([]byte, error){
				{quoter, quoteCalldata("c6a5026a", oneEtherWord, 500)}:  good,
				{quoter, quoteCalldata("c6a5026a", oneEtherWord, 3000)}: tc.answer,
			}}
			got, err := UniswapExactIn(context.Background(), s, testUniswap(t), weth, usdc, amount)
			if !errors.Is(err, tc.want) || got != (Quote{}) {
				t.Fatalf("got %+v, err = %v, want %v", got, err, tc.want)
			}
			if len(s.calls) != 2 {
				t.Fatalf("calls = %d, want 2", len(s.calls))
			}
		})
	}

	// Invalid requests are refused before any call.
	s := &scriptedCaller{t: t}
	uni := testUniswap(t)
	noQuoter, noTiers := uni, uni
	noQuoter.QuoterV2 = core.Address{}
	noTiers.FeeTiers = nil
	invalid := map[string]func() (Quote, error){
		"nil caller":   func() (Quote, error) { return UniswapExactIn(context.Background(), nil, uni, weth, usdc, amount) },
		"zero quoter":  func() (Quote, error) { return UniswapExactIn(context.Background(), s, noQuoter, weth, usdc, amount) },
		"no fee tiers": func() (Quote, error) { return UniswapExactIn(context.Background(), s, noTiers, weth, usdc, amount) },
		"zero tokenIn": func() (Quote, error) {
			return UniswapExactIn(context.Background(), s, uni, core.Address{}, usdc, amount)
		},
		"zero tokenOut": func() (Quote, error) {
			return UniswapExactIn(context.Background(), s, uni, weth, core.Address{}, amount)
		},
		"same token": func() (Quote, error) { return UniswapExactIn(context.Background(), s, uni, weth, weth, amount) },
		"zero amountIn": func() (Quote, error) {
			return UniswapExactIn(context.Background(), s, uni, weth, usdc, core.ZeroUnits())
		},
		"zero amountOut": func() (Quote, error) {
			return UniswapExactOut(context.Background(), s, uni, weth, usdc, core.ZeroUnits())
		},
		"out same token": func() (Quote, error) { return UniswapExactOut(context.Background(), s, uni, usdc, usdc, amount) },
	}
	for name, call := range invalid {
		if got, err := call(); !errors.Is(err, ErrInvalid) || got != (Quote{}) {
			t.Errorf("%s: got %+v, err = %v, want ErrInvalid", name, got, err)
		}
	}
	if len(s.calls) != 0 {
		t.Fatalf("invalid requests made %d calls", len(s.calls))
	}
}

func TestAaveAccount(t *testing.T) {
	pool, owner := addr(t, testPool), addr(t, testOwner)
	// cast calldata "getUserAccountData(address)" OWNER
	call := scriptedCall{pool, "bf92857c00000000000000000000000070997970c51812dc3a010c7d01b50e0d17dc79c8"}

	s := &scriptedCaller{t: t, answers: map[scriptedCall]func() ([]byte, error){
		call: func() ([]byte, error) {
			return words(t, "168622708700", "16862270870", "119723123177", "8400", "8100", "8400000000000000000"), nil
		},
	}}
	got, err := AaveAccount(context.Background(), s, pool, owner)
	want := Account{
		CollateralBase:       units(t, "168622708700"),
		DebtBase:             units(t, "16862270870"),
		AvailableBorrowsBase: units(t, "119723123177"),
		LiquidationThreshold: units(t, "8400"),
		LTV:                  units(t, "8100"),
		HealthFactor:         units(t, "8400000000000000000"),
	}
	if err != nil || got != want {
		t.Fatalf("got %+v, err = %v, want %+v", got, err, want)
	}

	// An account with no debt reports a uint256 max health factor.
	s.answers[call] = func() ([]byte, error) { return words(t, "0", "0", "0", "0", "0", uint256Max), nil }
	got, err = AaveAccount(context.Background(), s, pool, owner)
	if err != nil || got != (Account{HealthFactor: units(t, uint256Max)}) {
		t.Fatalf("no-debt account: %+v, err = %v", got, err)
	}

	for name, answer := range map[string]func() ([]byte, error){
		"five words":  func() ([]byte, error) { return words(t, "1", "2", "3", "4", "5"), nil },
		"seven words": func() ([]byte, error) { return words(t, "1", "2", "3", "4", "5", "6", "7"), nil },
		"empty":       func() ([]byte, error) { return nil, nil },
	} {
		s.answers[call] = answer
		if got, err := AaveAccount(context.Background(), s, pool, owner); !errors.Is(err, ErrBadResponse) || got != (Account{}) {
			t.Errorf("%s: got %+v, err = %v, want ErrBadResponse", name, got, err)
		}
	}
	s.answers[call] = func() ([]byte, error) { return nil, errReverted }
	if _, err := AaveAccount(context.Background(), s, pool, owner); !errors.Is(err, read.ErrReverted) {
		t.Fatalf("reverted read err = %v, want read.ErrReverted", err)
	}

	before := len(s.calls)
	for name, call := range map[string]func() (Account, error){
		"nil caller": func() (Account, error) { return AaveAccount(context.Background(), nil, pool, owner) },
		"zero pool":  func() (Account, error) { return AaveAccount(context.Background(), s, core.Address{}, owner) },
		"zero user":  func() (Account, error) { return AaveAccount(context.Background(), s, pool, core.Address{}) },
	} {
		if _, err := call(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
	if len(s.calls) != before {
		t.Fatal("invalid requests made calls")
	}
}

func TestAaveReserveWithdrawState(t *testing.T) {
	pool, asset, owner := addr(t, testPool), addr(t, testWETH), addr(t, testOwner)
	provider := core.Address{0xaa, 0x01}
	oracle := core.Address{0xbb, 0x02}
	aToken := core.Address{0xcc, 0x03}

	reserveData := func(ltBps uint64, legacyEMode uint64, reserveID uint64, atok core.Address) []byte {
		cfg := new(big.Int).Lsh(big.NewInt(int64(ltBps)), 16)
		if legacyEMode != 0 {
			cfg.Or(cfg, new(big.Int).Lsh(big.NewInt(int64(legacyEMode)), 168))
		}
		out := make([]byte, 15*wordSize)
		cfg.FillBytes(out[:wordSize])
		big.NewInt(int64(reserveID)).FillBytes(out[7*wordSize : 8*wordSize])
		copy(out[8*wordSize+12:9*wordSize], atok[:])
		return out
	}

	callReserve := scriptedCall{pool, hex.EncodeToString(append(selectorGetReserveData[:], addressWord(asset)...))}
	callUserCfg := scriptedCall{pool, hex.EncodeToString(append(selectorGetUserConfiguration[:], addressWord(owner)...))}
	callEMode := scriptedCall{pool, hex.EncodeToString(append(selectorGetUserEMode[:], addressWord(owner)...))}
	callEModeBits := scriptedCall{pool, hex.EncodeToString(append(selectorGetEModeCategoryCollateralBits[:], uint64Word(1)...))}
	callEModeCfg := scriptedCall{pool, hex.EncodeToString(append(selectorGetEModeCategoryCollateralCfg[:], uint64Word(1)...))}
	callEModeData := scriptedCall{pool, hex.EncodeToString(append(selectorGetEModeCategoryData[:], uint64Word(1)...))}
	callProvider := scriptedCall{pool, hex.EncodeToString(selectorAddressesProvider[:])}
	callOracle := scriptedCall{provider, hex.EncodeToString(selectorGetPriceOracle[:])}
	callPrice := scriptedCall{oracle, hex.EncodeToString(append(selectorGetAssetPrice[:], addressWord(asset)...))}

	// 1. Standard collateral reserve (reserveID=2, LT=8250, eMode=0) reads Aave oracle price.
	userCfgCol := new(big.Int).Lsh(big.NewInt(1), 2*2+1) // bit 5 = collateral for reserveID 2
	s := &scriptedCaller{t: t, answers: map[scriptedCall]func() ([]byte, error){
		callReserve:  func() ([]byte, error) { return reserveData(8250, 0, 2, aToken), nil },
		callUserCfg:  func() ([]byte, error) { return words(t, userCfgCol.String()), nil },
		callEMode:    func() ([]byte, error) { return words(t, "0"), nil },
		callProvider: func() ([]byte, error) { return addressWord(provider), nil },
		callOracle:   func() ([]byte, error) { return addressWord(oracle), nil },
		callPrice:    func() ([]byte, error) { return words(t, "300000000000"), nil }, // $3000.00
	}}
	got, err := AaveReserveWithdrawState(context.Background(), s, pool, asset, owner)
	want := AaveWithdrawState{
		UsingAsCollateral:    true,
		LiquidationThreshold: units(t, "8250"),
		AssetPriceBase:       units(t, "300000000000"),
	}
	if err != nil || got != want {
		t.Fatalf("collateral reserve: got %+v, err = %v, want %+v", got, err, want)
	}

	// 2. Non-collateral reserve (only borrowing bit set, collateral bit clear) stops before oracle.
	userCfgBorrowOnly := new(big.Int).Lsh(big.NewInt(1), 2*2) // bit 4 = borrowing, bit 5 = 0
	sNoCol := &scriptedCaller{t: t, answers: map[scriptedCall]func() ([]byte, error){
		callReserve: func() ([]byte, error) { return reserveData(8250, 0, 2, aToken), nil },
		callUserCfg: func() ([]byte, error) { return words(t, userCfgBorrowOnly.String()), nil },
	}}
	got, err = AaveReserveWithdrawState(context.Background(), sNoCol, pool, asset, owner)
	if err != nil || got.UsingAsCollateral || !got.AssetPriceBase.IsZero() {
		t.Fatalf("non-collateral reserve: got %+v, err = %v", got, err)
	}

	// 3. Active Aave v3.2 eMode overrides reserve LT with eMode collateral LT (9500).
	sEMode := &scriptedCaller{t: t, answers: map[scriptedCall]func() ([]byte, error){
		callReserve:   func() ([]byte, error) { return reserveData(8250, 0, 2, aToken), nil },
		callUserCfg:   func() ([]byte, error) { return words(t, userCfgCol.String()), nil },
		callEMode:     func() ([]byte, error) { return words(t, "1"), nil },
		callEModeBits: func() ([]byte, error) { return words(t, "4"), nil }, // bit 2 = reserveID 2
		callEModeCfg:  func() ([]byte, error) { return words(t, "9300", "9500", "10100"), nil },
		callProvider:  func() ([]byte, error) { return addressWord(provider), nil },
		callOracle:    func() ([]byte, error) { return addressWord(oracle), nil },
		callPrice:     func() ([]byte, error) { return words(t, "300000000000"), nil },
	}}
	got, err = AaveReserveWithdrawState(context.Background(), sEMode, pool, asset, owner)
	if err != nil || !got.UsingAsCollateral || got.LiquidationThreshold != units(t, "9500") {
		t.Fatalf("v3.2 eMode reserve: got %+v, err = %v", got, err)
	}

	// 4. Pre-v3.2 fallback uses config bits 168..175 and getEModeCategoryData when v3.2 selectors revert.
	sLegacy := &scriptedCaller{t: t, answers: map[scriptedCall]func() ([]byte, error){
		callReserve:   func() ([]byte, error) { return reserveData(8250, 1, 2, aToken), nil },
		callUserCfg:   func() ([]byte, error) { return words(t, userCfgCol.String()), nil },
		callEMode:     func() ([]byte, error) { return words(t, "1"), nil },
		callEModeBits: func() ([]byte, error) { return nil, errReverted },
		callEModeCfg:  func() ([]byte, error) { return nil, errReverted },
		callEModeData: func() ([]byte, error) { return words(t, "32", "9200", "9400", "10100"), nil },
		callProvider:  func() ([]byte, error) { return addressWord(provider), nil },
		callOracle:    func() ([]byte, error) { return addressWord(oracle), nil },
		callPrice:     func() ([]byte, error) { return words(t, "300000000000"), nil },
	}}
	got, err = AaveReserveWithdrawState(context.Background(), sLegacy, pool, asset, owner)
	if err != nil || !got.UsingAsCollateral || got.LiquidationThreshold != units(t, "9400") {
		t.Fatalf("legacy eMode reserve: got %+v, err = %v", got, err)
	}

	// 5. Zero oracle price is refused as ErrBadResponse.
	s.answers[callPrice] = func() ([]byte, error) { return words(t, "0"), nil }
	if _, err := AaveReserveWithdrawState(context.Background(), s, pool, asset, owner); !errors.Is(err, ErrBadResponse) {
		t.Fatalf("zero price err = %v, want ErrBadResponse", err)
	}

	// 6. AaveAssetPrice validates arguments and reads pool -> provider -> oracle -> price.
	s.answers[callPrice] = func() ([]byte, error) { return words(t, "6000000000000"), nil }
	if price, err := AaveAssetPrice(context.Background(), s, pool, asset); err != nil || price != units(t, "6000000000000") {
		t.Fatalf("AaveAssetPrice = %v, %v, want 6000000000000", price, err)
	}
	if _, err := AaveAssetPrice(context.Background(), nil, pool, asset); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil caller AaveAssetPrice err = %v, want ErrInvalid", err)
	}
}

func TestERC20BalanceAndAllowance(t *testing.T) {
	usdc, owner, router := addr(t, testUSDC), addr(t, testOwner), addr(t, testRouter)
	// cast calldata "balanceOf(address)" OWNER
	balanceCall := scriptedCall{usdc, "70a0823100000000000000000000000070997970c51812dc3a010c7d01b50e0d17dc79c8"}
	// cast calldata "allowance(address,address)" OWNER ROUTER (pinned cast 1.10.0, 2026-11-27)
	allowanceCall := scriptedCall{usdc, "dd62ed3e00000000000000000000000070997970c51812dc3a010c7d01b50e0d17dc79c800000000000000000000000068b3465833fb72a70ecdf485e0e4c7bd8665fc45"}

	s := &scriptedCaller{t: t, answers: map[scriptedCall]func() ([]byte, error){
		balanceCall:   func() ([]byte, error) { return words(t, "1686227087"), nil },
		allowanceCall: func() ([]byte, error) { return words(t, uint256Max), nil },
	}}
	if got, err := ERC20Balance(context.Background(), s, usdc, owner); err != nil || got != units(t, "1686227087") {
		t.Fatalf("balance = %s, err = %v", got, err)
	}
	if got, err := ERC20Allowance(context.Background(), s, usdc, owner, router); err != nil || got != units(t, uint256Max) {
		t.Fatalf("allowance = %s, err = %v", got, err)
	}

	// A token that answers with anything but one word is refused (USDT-style
	// empty returns, bool-sized junk, or two words).
	for name, out := range map[string][]byte{
		"empty":     nil,
		"31 bytes":  bytes.Repeat([]byte{0}, 31),
		"two words": words(t, "1", "2"),
	} {
		s.answers[balanceCall] = func() ([]byte, error) { return out, nil }
		s.answers[allowanceCall] = func() ([]byte, error) { return out, nil }
		if _, err := ERC20Balance(context.Background(), s, usdc, owner); !errors.Is(err, ErrBadResponse) {
			t.Errorf("balance %s: err = %v, want ErrBadResponse", name, err)
		}
		if _, err := ERC20Allowance(context.Background(), s, usdc, owner, router); !errors.Is(err, ErrBadResponse) {
			t.Errorf("allowance %s: err = %v, want ErrBadResponse", name, err)
		}
	}
	s.answers[balanceCall] = func() ([]byte, error) { return nil, errReverted }
	if _, err := ERC20Balance(context.Background(), s, usdc, owner); !errors.Is(err, read.ErrReverted) {
		t.Fatalf("reverted balance err = %v", err)
	}

	before := len(s.calls)
	var none core.Address
	for name, err := range map[string]error{
		"balance nil caller":     second(ERC20Balance(context.Background(), nil, usdc, owner)),
		"balance zero token":     second(ERC20Balance(context.Background(), s, none, owner)),
		"balance zero owner":     second(ERC20Balance(context.Background(), s, usdc, none)),
		"allowance nil caller":   second(ERC20Allowance(context.Background(), nil, usdc, owner, router)),
		"allowance zero token":   second(ERC20Allowance(context.Background(), s, none, owner, router)),
		"allowance zero owner":   second(ERC20Allowance(context.Background(), s, usdc, none, router)),
		"allowance zero spender": second(ERC20Allowance(context.Background(), s, usdc, owner, none)),
	} {
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
	if len(s.calls) != before {
		t.Fatal("invalid requests made calls")
	}
}

func second(_ core.Units, err error) error { return err }

func TestMinOutAndMaxIn(t *testing.T) {
	for _, tc := range []struct {
		amount  string
		bps     uint32
		minOut  string
		maxIn   string
		comment string
	}{
		{"1686227087", 50, "1677795951", "1694658223", "0.5% of a live quote: 1677795951.565 down, 1694658222.435 up"},
		{"1000000", 0, "1000000", "1000000", "no tolerance"},
		{"1000000", 1, "999900", "1000100", "one basis point, exact"},
		{"999999", 1, "999899", "1000099", "999899.0001 down, 1000098.9999 up"},
		{"3", 3333, "2", "4", "2.0001 down, 3.9999 up"},
		{"1", 50, "1", "2", "0.995 rounds down to 0 and is raised to 1; 1.005 rounds up to 2"},
		{"1", 9999, "1", "2", "floor is 0, raised to 1"},
		{"10000", 9999, "1", "19999", "largest accepted tolerance"},
		{"1000000000000000000000000000000", 250, "975000000000000000000000000000", "1025000000000000000000000000000", "above uint64"},
	} {
		amount := units(t, tc.amount)
		if got, err := MinOut(amount, tc.bps); err != nil || got != units(t, tc.minOut) {
			t.Errorf("MinOut(%s, %d) = %s, %v, want %s (%s)", tc.amount, tc.bps, got, err, tc.minOut, tc.comment)
		}
		if got, err := MaxIn(amount, tc.bps); err != nil || got != units(t, tc.maxIn) {
			t.Errorf("MaxIn(%s, %d) = %s, %v, want %s (%s)", tc.amount, tc.bps, got, err, tc.maxIn, tc.comment)
		}
	}

	// The bounds never move against the user: min out is at most the quote and
	// at least 1, max in is at least the quote, and both are exact integer
	// floor and ceiling of amount * (10000 -/+ bps) / 10000.
	for _, raw := range []string{"1", "2", "9999", "10000", "10001", "123456789", "1000000000000000000", "340282366920938463463374607431768211455"} {
		amount := units(t, raw)
		for _, bps := range []uint32{0, 1, 5, 30, 50, 100, 500, 3333, 9999} {
			minOut, err := MinOut(amount, bps)
			if err != nil {
				t.Fatalf("MinOut(%s, %d): %v", raw, bps, err)
			}
			maxIn, err := MaxIn(amount, bps)
			if err != nil {
				t.Fatalf("MaxIn(%s, %d): %v", raw, bps, err)
			}
			ten := big.NewInt(10_000)
			floor := new(big.Int).Mul(amount.BigInt(), big.NewInt(int64(10_000-bps)))
			floor.Quo(floor, ten)
			if floor.Sign() == 0 {
				floor.SetInt64(1)
			}
			ceil := new(big.Int).Mul(amount.BigInt(), big.NewInt(int64(10_000+bps)))
			rem := new(big.Int)
			ceil.QuoRem(ceil, ten, rem)
			if rem.Sign() != 0 {
				ceil.Add(ceil, big.NewInt(1))
			}
			if minOut.BigInt().Cmp(floor) != 0 || minOut.Cmp(amount) > 0 || minOut.IsZero() {
				t.Errorf("MinOut(%s, %d) = %s, want %s", raw, bps, minOut, floor)
			}
			if maxIn.BigInt().Cmp(ceil) != 0 || maxIn.Cmp(amount) < 0 {
				t.Errorf("MaxIn(%s, %d) = %s, want %s", raw, bps, maxIn, ceil)
			}
		}
	}

	for name, err := range map[string]error{
		"min out of zero":        second(MinOut(core.ZeroUnits(), 50)),
		"min out at 100 percent": second(MinOut(units(t, "100"), 10_000)),
		"min out over 100":       second(MinOut(units(t, "100"), 10_001)),
		"max in of zero":         second(MaxIn(core.ZeroUnits(), 50)),
		"max in at 100 percent":  second(MaxIn(units(t, "100"), 10_000)),
		"max in over uint256":    second(MaxIn(units(t, uint256Max), 1)),
	} {
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
	// uint256 max with no tolerance still fits.
	if got, err := MaxIn(units(t, uint256Max), 0); err != nil || got != units(t, uint256Max) {
		t.Fatalf("MaxIn(uint256 max, 0) = %s, %v", got, err)
	}
}

// getAmountsOut calldata of 1 ether along [WETH, USDC], recorded with the pinned cast 1.10.0
// on 2026-11-27:
//
//	cast calldata "getAmountsOut(uint256,address[])" 1000000000000000000 "[WETH,USDC]"
const castAmountsOut = "d06ca61f" +
	"0000000000000000000000000000000000000000000000000de0b6b3a7640000" +
	"0000000000000000000000000000000000000000000000000000000000000040" +
	"0000000000000000000000000000000000000000000000000000000000000002" +
	"000000000000000000000000c02aaa39b223fe8d0a0e5c4f27ead9083c756cc2" +
	"000000000000000000000000a0b86991c6218b36c1d19d4a2e9eb0ce3606eb48"

const testV2Router = "0x7a250d5630B4cF539739dF2C5dAcb4c659F2488D"

func testV2(t testing.TB) registry.UniswapV2 {
	return registry.UniswapV2{Router02: addr(t, testV2Router), Pairs: [][2]string{{"WETH", "USDC"}}}
}

func TestV2AmountsOut(t *testing.T) {
	router := addr(t, testV2Router)
	call := scriptedCall{router, castAmountsOut}
	path := [2]core.Address{addr(t, testWETH), addr(t, testUSDC)}
	amount := units(t, "1000000000000000000")
	s := &scriptedCaller{t: t, answers: map[scriptedCall]func() ([]byte, error){
		call: func() ([]byte, error) { return words(t, "32", "2", "1000000000000000000", "1686227087"), nil },
	}}
	got, err := V2AmountsOut(context.Background(), s, testV2(t), amount, path)
	if err != nil || got != units(t, "1686227087") {
		t.Fatalf("V2AmountsOut = %s, %v", got, err)
	}
	s.answers[call] = func() ([]byte, error) { return words(t, "32", "2", "1000000000000000000", "0"), nil }
	if _, err := V2AmountsOut(context.Background(), s, testV2(t), amount, path); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("zero output: err = %v, want ErrNoRoute", err)
	}
	s.answers[call] = func() ([]byte, error) { return nil, errReverted }
	if _, err := V2AmountsOut(context.Background(), s, testV2(t), amount, path); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("reverted quote: err = %v, want ErrNoRoute", err)
	}
	before := len(s.calls)
	var none core.Address
	for name, err := range map[string]error{
		"nil caller":     second(V2AmountsOut(context.Background(), nil, testV2(t), amount, path)),
		"zero router":    second(V2AmountsOut(context.Background(), s, registry.UniswapV2{}, amount, path)),
		"zero amount":    second(V2AmountsOut(context.Background(), s, testV2(t), core.ZeroUnits(), path)),
		"zero token":     second(V2AmountsOut(context.Background(), s, testV2(t), amount, [2]core.Address{none, path[1]})),
		"same token":     second(V2AmountsOut(context.Background(), s, testV2(t), amount, [2]core.Address{path[0], path[0]})),
		"uint256 max in": second(V2AmountsOut(context.Background(), s, testV2(t), units(t, uint256Max), path)),
	} {
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
	if len(s.calls) != before {
		t.Fatal("invalid requests made calls")
	}
}

func TestV2AmountsOutRefusesShortReturn(t *testing.T) {
	router := addr(t, testV2Router)
	call := scriptedCall{router, castAmountsOut}
	path := [2]core.Address{addr(t, testWETH), addr(t, testUSDC)}
	amount := units(t, "1000000000000000000")
	for name, out := range map[string][]byte{
		"empty":           nil,
		"three words":     words(t, "32", "2", "1000000000000000000"),
		"one byte short":  words(t, "32", "2", "1000000000000000000", "5")[:127],
		"five words":      words(t, "32", "2", "1000000000000000000", "5", "6"),
		"other offset":    words(t, "64", "2", "1000000000000000000", "5"),
		"three amounts":   words(t, "32", "3", "1000000000000000000", "5"),
		"other amount in": words(t, "32", "2", "999999999999999999", "5"),
	} {
		s := &scriptedCaller{t: t, answers: map[scriptedCall]func() ([]byte, error){
			call: func() ([]byte, error) { return out, nil },
		}}
		if got, err := V2AmountsOut(context.Background(), s, testV2(t), amount, path); !errors.Is(err, ErrBadResponse) || !got.IsZero() {
			t.Errorf("%s: got %s, err = %v, want ErrBadResponse", name, got, err)
		}
	}
}

// pinnedRPC is a read.Caller that serves one fixture head and records the block argument
// of every eth_call, so a test can check that every read sits at the pass head.
type pinnedRPC struct {
	t       *testing.T
	head    json.RawMessage
	answers map[scriptedCall]func() ([]byte, error)
	blocks  []any
	other   []string
}

func (r *pinnedRPC) Call(_ context.Context, method string, args ...any) (json.RawMessage, error) {
	switch method {
	case "eth_chainId":
		return json.RawMessage(`"0x7a69"`), nil
	case "eth_getBlockByNumber":
		return r.head, nil
	case "eth_call":
		obj := args[0].(map[string]any)
		r.blocks = append(r.blocks, args[1])
		to, err := core.ParseAddress(obj["to"].(string))
		if err != nil {
			r.t.Fatal(err)
		}
		answer, ok := r.answers[scriptedCall{to, strings.TrimPrefix(obj["data"].(string), "0x")}]
		if !ok {
			r.t.Fatalf("unscripted eth_call to %s", to.Checksum())
		}
		out, err := answer()
		if err != nil {
			return nil, err
		}
		return json.Marshal("0x" + hex.EncodeToString(out))
	}
	r.other = append(r.other, method)
	return nil, errors.New("unexpected method " + method)
}

// passCaller is the Caller that a quote gets from a read pass.
func passCaller(pass *read.ReadPass) Caller { return pass }

// TestQuoteUsesPinnedHead runs every quote of one read pass through a real read.ReadPass
// and checks that each eth_call carries the pass head as an EIP-1898 block hash.
func TestQuoteUsesPinnedHead(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "read", "testdata", "anvil-amsterdam-block.json"))
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	quoter, router := addr(t, testQuoter), addr(t, testV2Router)
	quoted := func() ([]byte, error) { return words(t, "1686227087", "7", "1", "90000"), nil }
	rpc := &pinnedRPC{t: t, head: env.Result, answers: map[scriptedCall]func() ([]byte, error){
		{quoter, quoteCalldata("c6a5026a", oneEtherWord, 500)}:   quoted,
		{quoter, quoteCalldata("c6a5026a", oneEtherWord, 3000)}:  quoted,
		{quoter, quoteCalldata("c6a5026a", oneEtherWord, 100)}:   quoted,
		{quoter, quoteCalldata("c6a5026a", oneEtherWord, 10000)}: quoted,
		{router, castAmountsOut}:                                 func() ([]byte, error) { return words(t, "32", "2", "1000000000000000000", "5"), nil },
	}}
	reader, err := read.NewReader(rpc, core.Anvil, read.ProfileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	head, err := reader.RunPass(context.Background(), func(ctx context.Context, pass *read.ReadPass) error {
		c := passCaller(pass)
		if q, err := UniswapExactIn(ctx, c, testUniswap(t), addr(t, testWETH), addr(t, testUSDC), units(t, "1000000000000000000")); err != nil || q.Fee != 500 {
			return fmt.Errorf("exact in = %+v, %w", q, err)
		}
		_, err := V2AmountsOut(ctx, c, testV2(t), units(t, "1000000000000000000"), [2]core.Address{addr(t, testWETH), addr(t, testUSDC)})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	want := read.BlockHashParam{BlockHash: head.Hash.Hex(), RequireCanonical: true}
	if len(rpc.blocks) != 5 {
		t.Fatalf("eth_calls = %d, want 5", len(rpc.blocks))
	}
	for i, block := range rpc.blocks {
		if block != want {
			t.Errorf("eth_call %d at %#v, want the pass head %#v", i, block, want)
		}
	}
}

// getAmountsIn(1686227087, [WETH, USDC]): 1686227087 USDC units out.
const castAmountsIn = "1f00ca74" +
	"000000000000000000000000000000000000000000000000000000006481c88f" +
	"0000000000000000000000000000000000000000000000000000000000000040" +
	"0000000000000000000000000000000000000000000000000000000000000002" +
	"000000000000000000000000c02aaa39b223fe8d0a0e5c4f27ead9083c756cc2" +
	"000000000000000000000000a0b86991c6218b36c1d19d4a2e9eb0ce3606eb48"

func TestV2AmountsIn(t *testing.T) {
	router := addr(t, testV2Router)
	call := scriptedCall{router, castAmountsIn}
	path := [2]core.Address{addr(t, testWETH), addr(t, testUSDC)}
	out := units(t, "1686227087")
	s := &scriptedCaller{t: t, answers: map[scriptedCall]func() ([]byte, error){
		call: func() ([]byte, error) { return words(t, "32", "2", "1000000000000000000", "1686227087"), nil },
	}}
	got, err := V2AmountsIn(context.Background(), s, router, out, path)
	if err != nil || got != units(t, "1000000000000000000") {
		t.Fatalf("V2AmountsIn = %s, %v", got, err)
	}
	for name, answer := range map[string]func() ([]byte, error){
		"reverted":   func() ([]byte, error) { return nil, errReverted },
		"zero input": func() ([]byte, error) { return words(t, "32", "2", "0", "1686227087"), nil },
	} {
		s.answers[call] = answer
		if _, err := V2AmountsIn(context.Background(), s, router, out, path); !errors.Is(err, ErrNoRoute) {
			t.Errorf("%s: err = %v, want ErrNoRoute", name, err)
		}
	}
	for name, answer := range map[string][]byte{
		"other amount out": words(t, "32", "2", "1000000000000000000", "1686227086"),
		"three words":      words(t, "32", "2", "1000000000000000000"),
	} {
		s.answers[call] = func() ([]byte, error) { return answer, nil }
		if _, err := V2AmountsIn(context.Background(), s, router, out, path); !errors.Is(err, ErrBadResponse) {
			t.Errorf("%s: err = %v, want ErrBadResponse", name, err)
		}
	}
	if _, err := V2AmountsIn(context.Background(), s, router, core.ZeroUnits(), path); !errors.Is(err, ErrInvalid) {
		t.Fatalf("zero amount: err = %v, want ErrInvalid", err)
	}
}
