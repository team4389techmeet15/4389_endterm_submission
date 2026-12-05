package morpho

import (
	"bytes"
	"encoding/hex"
	"math/big"
	"strings"
	"testing"

	"accesslayer/internal/core"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
)

// The market IDs computed here equal the IDs Morpho Blue emitted in CreateMarket on
// Sepolia (eth_getLogs, 2026-11-29).
func TestPinnedMarketIDsMatchTheChain(t *testing.T) {
	want := map[string]string{
		"weth-usdc":      "e73c28cc082a88c884f1da35d1dbefac24998638af8ce63af50f92af0752ef1e",
		"weth-aave-usdc": "387940b567ef6ad3b66bb2023f0a2ab55c227ee406de36677d23477f5741c8b5",
	}
	for _, m := range Markets() {
		id := m.Params.ID()
		if hex.EncodeToString(id[:]) != want[m.Key] {
			t.Errorf("%s: id %x, want %s", m.Key, id, want[m.Key])
		}
	}
	if len(Markets()) != len(want) {
		t.Fatalf("pinned markets %d", len(Markets()))
	}
}

const morphoABI = `[
{"name":"supply","type":"function","inputs":[{"name":"p","type":"tuple","components":[{"name":"loanToken","type":"address"},{"name":"collateralToken","type":"address"},{"name":"oracle","type":"address"},{"name":"irm","type":"address"},{"name":"lltv","type":"uint256"}]},{"name":"assets","type":"uint256"},{"name":"shares","type":"uint256"},{"name":"onBehalf","type":"address"},{"name":"data","type":"bytes"}]},
{"name":"withdraw","type":"function","inputs":[{"name":"p","type":"tuple","components":[{"name":"loanToken","type":"address"},{"name":"collateralToken","type":"address"},{"name":"oracle","type":"address"},{"name":"irm","type":"address"},{"name":"lltv","type":"uint256"}]},{"name":"assets","type":"uint256"},{"name":"shares","type":"uint256"},{"name":"onBehalf","type":"address"},{"name":"receiver","type":"address"}]},
{"name":"borrow","type":"function","inputs":[{"name":"p","type":"tuple","components":[{"name":"loanToken","type":"address"},{"name":"collateralToken","type":"address"},{"name":"oracle","type":"address"},{"name":"irm","type":"address"},{"name":"lltv","type":"uint256"}]},{"name":"assets","type":"uint256"},{"name":"shares","type":"uint256"},{"name":"onBehalf","type":"address"},{"name":"receiver","type":"address"}]},
{"name":"repay","type":"function","inputs":[{"name":"p","type":"tuple","components":[{"name":"loanToken","type":"address"},{"name":"collateralToken","type":"address"},{"name":"oracle","type":"address"},{"name":"irm","type":"address"},{"name":"lltv","type":"uint256"}]},{"name":"assets","type":"uint256"},{"name":"shares","type":"uint256"},{"name":"onBehalf","type":"address"},{"name":"data","type":"bytes"}]},
{"name":"supplyCollateral","type":"function","inputs":[{"name":"p","type":"tuple","components":[{"name":"loanToken","type":"address"},{"name":"collateralToken","type":"address"},{"name":"oracle","type":"address"},{"name":"irm","type":"address"},{"name":"lltv","type":"uint256"}]},{"name":"assets","type":"uint256"},{"name":"onBehalf","type":"address"},{"name":"data","type":"bytes"}]},
{"name":"withdrawCollateral","type":"function","inputs":[{"name":"p","type":"tuple","components":[{"name":"loanToken","type":"address"},{"name":"collateralToken","type":"address"},{"name":"oracle","type":"address"},{"name":"irm","type":"address"},{"name":"lltv","type":"uint256"}]},{"name":"assets","type":"uint256"},{"name":"onBehalf","type":"address"},{"name":"receiver","type":"address"}]},
{"name":"deposit","type":"function","inputs":[{"name":"assets","type":"uint256"},{"name":"receiver","type":"address"}]},
{"name":"withdraw4626","type":"function","inputs":[{"name":"assets","type":"uint256"},{"name":"receiver","type":"address"},{"name":"owner","type":"address"}]},
{"name":"redeem","type":"function","inputs":[{"name":"shares","type":"uint256"},{"name":"receiver","type":"address"},{"name":"owner","type":"address"}]},
{"name":"approve","type":"function","inputs":[{"name":"spender","type":"address"},{"name":"amount","type":"uint256"}]}
]`

type abiParams struct {
	LoanToken       common.Address
	CollateralToken common.Address
	Oracle          common.Address
	Irm             common.Address
	Lltv            *big.Int
}

// Every builder's calldata equals go-ethereum's ABI encoding of the same call.
func TestBuildersMatchTheABIEncoder(t *testing.T) {
	parsed, err := abi.JSON(strings.NewReader(morphoABI))
	if err != nil {
		t.Fatal(err)
	}
	m, _ := MarketByKey("weth-usdc")
	p := abiParams{common.Address(m.Params.LoanToken), common.Address(m.Params.CollateralToken), common.Address(m.Params.Oracle), common.Address(m.Params.IRM), m.Params.LLTV}
	owner := core.Address{19: 0x42}
	o := common.Address(owner)
	amt, zero := big.NewInt(1_234_567), new(big.Int)
	pack := func(name string, args ...any) []byte {
		b, err := parsed.Pack(name, args...)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	sel := func(sig string) []byte { return selector(sig) }
	// withdraw4626 is named apart only for the ABI table; swap in the real selector.
	withSel := func(b []byte, s []byte) []byte { return append(append([]byte{}, s...), b[4:]...) }
	for name, c := range map[string]struct {
		got  func() ([]byte, error)
		want []byte
	}{
		"supply":              {func() ([]byte, error) { return Supply(m.Params, amt, owner) }, pack("supply", p, amt, zero, o, []byte{})},
		"withdraw by assets":  {func() ([]byte, error) { return Withdraw(m.Params, amt, zero, owner, owner) }, pack("withdraw", p, amt, zero, o, o)},
		"withdraw by shares":  {func() ([]byte, error) { return Withdraw(m.Params, zero, amt, owner, owner) }, pack("withdraw", p, zero, amt, o, o)},
		"borrow":              {func() ([]byte, error) { return Borrow(m.Params, amt, owner, owner) }, pack("borrow", p, amt, zero, o, o)},
		"repay by shares":     {func() ([]byte, error) { return Repay(m.Params, zero, amt, owner) }, pack("repay", p, zero, amt, o, []byte{})},
		"supply collateral":   {func() ([]byte, error) { return SupplyCollateral(m.Params, amt, owner) }, pack("supplyCollateral", p, amt, o, []byte{})},
		"withdraw collateral": {func() ([]byte, error) { return WithdrawCollateral(m.Params, amt, owner, owner) }, pack("withdrawCollateral", p, amt, o, o)},
		"vault deposit":       {func() ([]byte, error) { return VaultDeposit(amt, owner) }, pack("deposit", amt, o)},
		"vault withdraw":      {func() ([]byte, error) { return VaultWithdraw(amt, owner, owner) }, withSel(pack("withdraw4626", amt, o, o), sel("withdraw(uint256,address,address)"))},
		"vault redeem":        {func() ([]byte, error) { return VaultRedeem(amt, owner, owner) }, pack("redeem", amt, o, o)},
		"approve":             {func() ([]byte, error) { return Approve(Blue, amt) }, pack("approve", common.Address(Blue), amt)},
	} {
		got, err := c.got()
		if err != nil || !bytes.Equal(got, c.want) {
			t.Errorf("%s:\n got  %x (%v)\n want %x", name, got, err, c.want)
		}
	}
}

func TestBuildersRefuseBadArguments(t *testing.T) {
	m, _ := MarketByKey("weth-usdc")
	owner := core.Address{19: 1}
	zero, one := new(big.Int), big.NewInt(1)
	for name, err := range map[string]error{
		"supply zero":         errOf(Supply(m.Params, zero, owner)),
		"supply no owner":     errOf(Supply(m.Params, one, core.Address{})),
		"withdraw both":       errOf(Withdraw(m.Params, one, one, owner, owner)),
		"withdraw neither":    errOf(Withdraw(m.Params, zero, zero, owner, owner)),
		"repay both":          errOf(Repay(m.Params, one, one, owner)),
		"borrow zero":         errOf(Borrow(m.Params, zero, owner, owner)),
		"deposit no receiver": errOf(VaultDeposit(one, core.Address{})),
		"approve no spender":  errOf(Approve(core.Address{}, one)),
		"approve negative":    errOf(Approve(Blue, big.NewInt(-1))),
	} {
		if err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if _, err := Approve(Blue, zero); err != nil {
		t.Errorf("a reset approval was refused: %v", err)
	}
}

func errOf(_ []byte, err error) error { return err }

// Shares math matches Morpho Blue's SharesMathLib, including the virtual offsets.
func TestSharesMath(t *testing.T) {
	// An empty market: 1 asset is 1e6 shares.
	if got := ToSharesDown(big.NewInt(1), new(big.Int), new(big.Int)); got.Int64() != 1_000_000 {
		t.Errorf("shares of 1 asset in an empty market = %s", got)
	}
	// 1,000 assets over 1e9 shares: 999,999 shares are 999,999 * 1,001 / (1e9 + 1e6) = 0.999998, so 0 down, 1 up.
	ta, ts, s := big.NewInt(1000), big.NewInt(1_000_000_000), big.NewInt(999_999)
	if ToAssetsDown(s, ta, ts).Int64() != 0 || ToAssetsUp(s, ta, ts).Int64() != 1 {
		t.Errorf("rounding: down %s up %s", ToAssetsDown(s, ta, ts), ToAssetsUp(s, ta, ts))
	}
}

// Health follows _isHealthy: maxBorrow = collateral * price / 1e36 * lltv / 1e18.
func TestPositionHealth(t *testing.T) {
	m, _ := MarketByKey("weth-usdc")
	// Price 1,624.05 USDC per WETH, as the pinned oracle reported: 1624.05e6 * 1e36 / 1e18.
	price, _ := new(big.Int).SetString("1624050000000000000000000000", 10)
	collateral := new(big.Int).Exp(big.NewInt(10), big.NewInt(16), nil) // 0.01 WETH
	// Borrow 7 USDC with shares = assets * 1e6 in a fresh market.
	h := PositionHealth(big.NewInt(7_000_000_000_000), collateral, big.NewInt(7_000_000), big.NewInt(7_000_000_000_000), price, m.Params.LLTV)
	// maxBorrow = 0.01 * 1624.05 * 0.86 = 13.966830 USDC.
	if h.MaxBorrow.Int64() != 13_966_830 || h.Borrowed.Int64() != 7_000_000 {
		t.Fatalf("health = %+v", h)
	}
	if f := h.Factor.String(); !strings.HasPrefix(f, "1995261") {
		t.Errorf("factor = %s, want about 1.995e18", f)
	}
	// Liquidation price: 7 / (0.01 * 0.86) = 813.95 USDC per WETH.
	if got := OraclePriceUSD(h.LiquidationP, 18, 6); got != "813.95" {
		t.Errorf("liquidation price = %s", got)
	}
	if got := OraclePriceUSD(price, 18, 6); got != "1624.05" {
		t.Errorf("oracle price = %s", got)
	}
	if none := PositionHealth(new(big.Int), collateral, big.NewInt(1), big.NewInt(1), price, m.Params.LLTV); none.Factor != nil || none.LiquidationP != nil {
		t.Errorf("no debt has a factor: %+v", none)
	}
}

const tier3ABI = `[
{"name":"createMarket","type":"function","inputs":[{"name":"p","type":"tuple","components":[{"name":"loanToken","type":"address"},{"name":"collateralToken","type":"address"},{"name":"oracle","type":"address"},{"name":"irm","type":"address"},{"name":"lltv","type":"uint256"}]}]},
{"name":"liquidate","type":"function","inputs":[{"name":"p","type":"tuple","components":[{"name":"loanToken","type":"address"},{"name":"collateralToken","type":"address"},{"name":"oracle","type":"address"},{"name":"irm","type":"address"},{"name":"lltv","type":"uint256"}]},{"name":"borrower","type":"address"},{"name":"seizedAssets","type":"uint256"},{"name":"repaidShares","type":"uint256"},{"name":"data","type":"bytes"}]},
{"name":"createMetaMorpho","type":"function","inputs":[{"name":"owner","type":"address"},{"name":"timelock","type":"uint256"},{"name":"asset","type":"address"},{"name":"name","type":"string"},{"name":"symbol","type":"string"},{"name":"salt","type":"bytes32"}]},
{"name":"submitCap","type":"function","inputs":[{"name":"p","type":"tuple","components":[{"name":"loanToken","type":"address"},{"name":"collateralToken","type":"address"},{"name":"oracle","type":"address"},{"name":"irm","type":"address"},{"name":"lltv","type":"uint256"}]},{"name":"cap","type":"uint256"}]},
{"name":"acceptCap","type":"function","inputs":[{"name":"p","type":"tuple","components":[{"name":"loanToken","type":"address"},{"name":"collateralToken","type":"address"},{"name":"oracle","type":"address"},{"name":"irm","type":"address"},{"name":"lltv","type":"uint256"}]}]},
{"name":"setSupplyQueue","type":"function","inputs":[{"name":"ids","type":"bytes32[]"}]},
{"name":"reallocate","type":"function","inputs":[{"name":"a","type":"tuple[]","components":[{"name":"marketParams","type":"tuple","components":[{"name":"loanToken","type":"address"},{"name":"collateralToken","type":"address"},{"name":"oracle","type":"address"},{"name":"irm","type":"address"},{"name":"lltv","type":"uint256"}]},{"name":"assets","type":"uint256"}]}]},
{"name":"setFee","type":"function","inputs":[{"name":"fee","type":"uint256"}]},
{"name":"setFeeRecipient","type":"function","inputs":[{"name":"r","type":"address"}]},
{"name":"setName","type":"function","inputs":[{"name":"n","type":"string"}]},
{"name":"setSymbol","type":"function","inputs":[{"name":"s","type":"string"}]}
]`

// The creation, curation, and liquidation builders equal go-ethereum's ABI encoding.
func TestTier3BuildersMatchTheABIEncoder(t *testing.T) {
	parsed, err := abi.JSON(strings.NewReader(tier3ABI))
	if err != nil {
		t.Fatal(err)
	}
	owner := core.Address{19: 0x42}
	m, _ := MarketByKey("weth-usdc-77")
	m2, _ := MarketByKey("weth-usdc")
	ap := func(p MarketParams) abiParams {
		return abiParams{common.Address(p.LoanToken), common.Address(p.CollateralToken), common.Address(p.Oracle), common.Address(p.IRM), p.LLTV}
	}
	type alloc struct {
		MarketParams abiParams
		Assets       *big.Int
	}
	var salt [32]byte
	salt[31] = 7
	check := func(name string, got []byte, err error, args ...any) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		want, err := parsed.Pack(name, args...)
		if err != nil {
			t.Fatalf("%s pack: %v", name, err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s:\n got %x\nwant %x", name, got, want)
		}
	}
	got, err := CreateMarket(m.Params)
	check("createMarket", got, err, ap(m.Params))
	got, err = Liquidate(m.Params, owner, big.NewInt(5), new(big.Int))
	check("liquidate", got, err, ap(m.Params), common.Address(owner), big.NewInt(5), new(big.Int), []byte{})
	for _, name := range []string{"V", "My Vault", strings.Repeat("x", 32), strings.Repeat("y", 33)} {
		got, err = CreateMetaMorpho(owner, big.NewInt(86400), USDC, name, "mvUSDC", salt)
		check("createMetaMorpho", got, err, common.Address(owner), big.NewInt(86400), common.Address(USDC), name, "mvUSDC", salt)
	}
	got, err = SubmitCap(m.Params, big.NewInt(100_000_000))
	check("submitCap", got, err, ap(m.Params), big.NewInt(100_000_000))
	got, err = AcceptCap(m.Params)
	check("acceptCap", got, err, ap(m.Params))
	ids := [][32]byte{m.Params.ID(), m2.Params.ID()}
	got, err = SetSupplyQueue(ids)
	check("setSupplyQueue", got, err, ids)
	got, err = Reallocate([]Allocation{{m2.Params, big.NewInt(3)}, {m.Params, MaxAssets}})
	check("reallocate", got, err, []alloc{{ap(m2.Params), big.NewInt(3)}, {ap(m.Params), MaxAssets}})
	got, err = SetFee(big.NewInt(5e16))
	check("setFee", got, err, big.NewInt(5e16))
	got, err = SetFeeRecipient(owner)
	check("setFeeRecipient", got, err, common.Address(owner))
	got, err = SetName("My USDC Vault")
	check("setName", got, err, "My USDC Vault")
	got, err = SetSymbol("mvUSDC")
	check("setSymbol", got, err, "mvUSDC")
	for _, bad := range []string{"", "[PERSON_1]\"", strings.Repeat("x", MaxNameLength+1)} {
		if _, err := SetName(bad); err == nil {
			t.Errorf("name %q was encoded", bad)
		}
	}

	if _, err := SetFee(new(big.Int).Add(MaxFee, big.NewInt(1))); err == nil {
		t.Error("a fee above 50% was encoded")
	}
	if _, err := CreateMetaMorpho(owner, new(big.Int).Add(MaxTimelock, big.NewInt(1)), USDC, "V", "S", salt); err == nil {
		t.Error("a timelock above two weeks was encoded")
	}
	if _, err := CreateMetaMorpho(owner, big.NewInt(0), USDC, `bad"name`, "S", salt); err == nil {
		t.Error("a name with a quote was encoded")
	}
}

// The creation space: every enabled LLTV for both loan tokens, the 86% ones pinned, and
// every key resolves to its own params.
func TestMarketSpace(t *testing.T) {
	all := AllMarkets()
	if len(all) != 2+2*(len(EnabledLLTVs)-1) {
		t.Fatalf("markets %d", len(all))
	}
	seen := map[[32]byte]bool{}
	for _, m := range all {
		id := m.Params.ID()
		if seen[id] {
			t.Errorf("duplicate market %s", m.Key)
		}
		seen[id] = true
		got, ok := MarketByKey(m.Key)
		if !ok || got.Params.ID() != id {
			t.Errorf("key %s does not resolve", m.Key)
		}
		if LLTVPercent(m.Params.LLTV) == "" {
			t.Errorf("%s lltv", m.Key)
		}
	}
	if m, ok := MarketByKey("weth-usdc-91.5%"); !ok || m.Key != "weth-usdc-91p5" || LLTVPercent(m.Params.LLTV) != "91.5" || m.Params.LLTV.String() != "915000000000000000" {
		t.Fatalf("91.5: %+v", m)
	}
	if m, _ := MarketByKey("weth-usdc-86"); m.Key != "weth-usdc" {
		t.Fatalf("86 alias = %s", m.Key)
	}
}

// LIF matches Morpho Blue: 1.15 cap at low LLTV, 1/(1-0.3*(1-lltv)) above it.
func TestLiquidationIncentive(t *testing.T) {
	l86, _ := LLTVFromPercent("86")
	if got := LiquidationIncentive(l86).String(); got != "1043841336116910229" { // 1/(1-0.042)
		t.Errorf("LIF 86%% = %s", got)
	}
	l385, _ := LLTVFromPercent("38.5")
	if got := LiquidationIncentive(l385).String(); got != "1150000000000000000" {
		t.Errorf("LIF 38.5%% = %s", got)
	}
}
