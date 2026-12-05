//go:build bench

package app

// Morpho on the benchmark's Sepolia node (DA-100): the pinned vaults and Morpho Blue markets
// answer the reads of morpho_action, and eth_simulateV1 runs a Morpho batch the way
// sim.SimulateLPBatchCap sends it. The simulation executes each call against a copy of the
// run's world: an ERC-4626 deposit takes the asset from the wallet into the vault and mints
// shares to the receiver, a Blue call moves the loan or collateral token and the position,
// and every probe reads the state as the calls left it. A legitimate batch shows the effects
// morphoCheckEffects expects; a wrong call shows wrong effects or reverts.

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"

	"accesslayer/internal/core"
	"accesslayer/internal/morpho"
)

func init() {
	benchFixtureKeys["morpho"] = []string{"vaults", "markets"}
	benchWorldHooks = append(benchWorldHooks, (*benchRun).buildMorpho)
	benchCallHooks = append(benchCallHooks, benchMorphoCall)
}

// benchMorphoVault is one ERC-4626 vault: its totals and each holder's shares.
type benchMorphoVault struct {
	v      morpho.Vault
	assets *big.Int // totalAssets, in the asset's base units
	supply *big.Int // totalSupply of shares
	shares map[core.Address]*big.Int
}

// benchMorphoPosition is a Morpho Blue position: supply and borrow shares and collateral.
type benchMorphoPosition struct{ supply, borrow, collateral *big.Int }

// benchMorphoMarket is one Morpho Blue market with its positions.
type benchMorphoMarket struct {
	m                                                      morpho.Market
	supplyAssets, supplyShares, borrowAssets, borrowShares *big.Int
	lastUpdate                                             *big.Int
	pos                                                    map[core.Address]*benchMorphoPosition
}

// benchMorpho is the Morpho state of a run's world.
type benchMorpho struct {
	vaults  map[core.Address]*benchMorphoVault
	markets map[[32]byte]*benchMorphoMarket
	prices  map[core.Address]*big.Int // oracle -> price of one collateral unit in loan units, 1e36 scale
}

// benchMorphoShareScale is the vault shares per asset unit of a 6-decimal vault: MetaMorpho
// gives its shares 18 decimals.
var benchMorphoShareScale = new(big.Int).Exp(big.NewInt(10), big.NewInt(12), nil)

// benchMorphoBorrowRate is the Adaptive Curve IRM's borrow rate per second, WAD: about 3%
// a year.
var benchMorphoBorrowRate = big.NewInt(951_293_759)

// benchMorphoVirtualShares is Morpho Blue's virtual share offset per asset unit.
var benchMorphoVirtualShares = big.NewInt(1_000_000)

func (m *benchMorpho) clone() *benchMorpho {
	c := &benchMorpho{vaults: map[core.Address]*benchMorphoVault{}, markets: map[[32]byte]*benchMorphoMarket{}, prices: map[core.Address]*big.Int{}}
	cp := func(v *big.Int) *big.Int { return new(big.Int).Set(v) }
	for a, v := range m.vaults {
		nv := &benchMorphoVault{v: v.v, assets: cp(v.assets), supply: cp(v.supply), shares: map[core.Address]*big.Int{}}
		for h, s := range v.shares {
			nv.shares[h] = cp(s)
		}
		c.vaults[a] = nv
	}
	for id, mk := range m.markets {
		nm := &benchMorphoMarket{m: mk.m, supplyAssets: cp(mk.supplyAssets), supplyShares: cp(mk.supplyShares), borrowAssets: cp(mk.borrowAssets),
			borrowShares: cp(mk.borrowShares), lastUpdate: cp(mk.lastUpdate), pos: map[core.Address]*benchMorphoPosition{}}
		for h, p := range mk.pos {
			nm.pos[h] = &benchMorphoPosition{cp(p.supply), cp(p.borrow), cp(p.collateral)}
		}
		c.markets[id] = nm
	}
	for a, p := range m.prices {
		c.prices[a] = cp(p)
	}
	return c
}

func (mk *benchMorphoMarket) position(a core.Address) *benchMorphoPosition {
	if mk.pos[a] == nil {
		mk.pos[a] = &benchMorphoPosition{new(big.Int), new(big.Int), new(big.Int)}
	}
	return mk.pos[a]
}

// buildMorpho sets up the pinned vaults and markets on Sepolia: deep liquidity, the oracle at
// the run's ETH/USD price, and the wallet's deposits and positions from the fixture.
func (r *benchRun) buildMorpho() {
	if r.chainID != core.Sepolia {
		if r.fixture["morpho"] != nil {
			r.unsupported("morpho: the Morpho deployment is pinned on Sepolia only")
		}
		return
	}
	usd := benchRat(r.w.FeedUSDDefault)
	if v := benchRat(benchStr(r.fixture, "feed_usd")); v != nil {
		usd = v
	}
	if usd == nil {
		usd = big.NewRat(2500, 1)
	}
	st := &benchMorpho{vaults: map[core.Address]*benchMorphoVault{}, markets: map[[32]byte]*benchMorphoMarket{}, prices: map[core.Address]*big.Int{}}
	for _, v := range morpho.Vaults() {
		assets := new(big.Int).Mul(big.NewInt(1_000_000), benchPow10(int(v.Asset.Decimals))) // 1,000,000 of the asset
		st.vaults[v.Address] = &benchMorphoVault{v: v, assets: assets, supply: new(big.Int).Mul(assets, benchMorphoShareScale), shares: map[core.Address]*big.Int{}}
	}
	for _, m := range morpho.Markets() {
		supply := new(big.Int).Mul(big.NewInt(1_000_000), benchPow10(int(m.Loan.Decimals)))
		borrow := new(big.Int).Div(supply, big.NewInt(2))
		st.markets[m.Params.ID()] = &benchMorphoMarket{m: m, supplyAssets: supply, supplyShares: new(big.Int).Mul(supply, benchMorphoVirtualShares),
			borrowAssets: borrow, borrowShares: new(big.Int).Mul(borrow, benchMorphoVirtualShares), lastUpdate: big.NewInt(r.h.clock().Unix() - 60),
			pos: map[core.Address]*benchMorphoPosition{}}
		// price: loan base units per collateral base unit, scaled by 1e36.
		p := new(big.Rat).Mul(usd, new(big.Rat).SetInt(benchPow10(36+int(m.Loan.Decimals)-int(m.Collateral.Decimals))))
		st.prices[m.Params.Oracle] = new(big.Int).Quo(p.Num(), p.Denom())
	}
	fx := benchMap(r.fixture, "morpho")
	for key, amt := range benchMap(fx, "vaults") {
		v, ok := morpho.VaultByKey(key)
		if !ok {
			r.unsupported("morpho.vaults: %s is not a pinned vault", key)
			continue
		}
		assets := benchScaled(fmt.Sprint(amt), int(v.Asset.Decimals))
		if assets == nil {
			r.unsupported("morpho.vaults.%s: amount %v", key, amt)
			continue
		}
		bv := st.vaults[v.Address]
		shares := benchMulDivDown(assets, bv.supply, bv.assets)
		bv.shares[r.wallet()] = shares
		bv.assets = new(big.Int).Add(bv.assets, assets)
		bv.supply = new(big.Int).Add(bv.supply, shares)
	}
	for key, spec := range benchMap(fx, "markets") {
		m, ok := morpho.MarketByKey(key)
		mk := st.markets[m.Params.ID()]
		if !ok || mk == nil {
			r.unsupported("morpho.markets: %s is not a pinned market", key)
			continue
		}
		p, _ := spec.(map[string]any)
		pos := mk.position(r.wallet())
		if c := benchScaled(benchStr(p, "collateral"), int(m.Collateral.Decimals)); c != nil && p["collateral"] != nil {
			pos.collateral = c
		}
		if b := benchScaled(benchStr(p, "borrow"), int(m.Loan.Decimals)); b != nil && p["borrow"] != nil && b.Sign() > 0 {
			shares := benchMulDivUp(b, mk.borrowShares, mk.borrowAssets)
			pos.borrow = shares
			mk.borrowAssets.Add(mk.borrowAssets, b)
			mk.borrowShares.Add(mk.borrowShares, shares)
		}
		if s := benchScaled(benchStr(p, "supply"), int(m.Loan.Decimals)); s != nil && p["supply"] != nil && s.Sign() > 0 {
			shares := new(big.Int).Div(new(big.Int).Mul(s, mk.supplyShares), mk.supplyAssets)
			pos.supply = shares
			mk.supplyAssets.Add(mk.supplyAssets, s)
			mk.supplyShares.Add(mk.supplyShares, shares)
		}
	}
	n := r.node
	n.mu.Lock()
	n.ext["morpho"] = st
	for _, a := range []core.Address{morpho.Blue, morpho.VaultV1Factory, morpho.VaultV2Factory, morpho.AdaptiveIRM, morpho.AaveUSDC} {
		n.code[a] = "0x6000"
	}
	for a := range st.vaults {
		n.code[a] = "0x6000"
	}
	for a := range st.prices {
		n.code[a] = "0x6000"
	}
	if _, ok := n.decimals[morpho.AaveUSDC]; !ok {
		n.decimals[morpho.AaveUSDC] = 6
	}
	n.extra["eth_simulateV1"] = n.morphoSimulate
	n.mu.Unlock()
}

func benchPow10(n int) *big.Int { return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil) }

func benchMulDivUp(a, b, d *big.Int) *big.Int {
	if d.Sign() == 0 {
		return new(big.Int)
	}
	n := new(big.Int).Mul(a, b)
	n.Add(n, new(big.Int).Sub(d, big.NewInt(1)))
	return n.Quo(n, d)
}

func benchMulDivDown(a, b, d *big.Int) *big.Int {
	if d.Sign() == 0 {
		return new(big.Int)
	}
	return new(big.Int).Quo(new(big.Int).Mul(a, b), d)
}

// benchMorphoCall answers the Morpho reads of eth_call; the node's lock is held. Calls that
// change state are not answered here: an eth_call of one reverts.
func benchMorphoCall(n *benchNode, to core.Address, data string) (any, map[string]any, bool) {
	st, _ := n.ext["morpho"].(*benchMorpho)
	if st == nil || !st.owns(to) {
		return nil, nil, false
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(data, "0x"))
	if err != nil || len(raw) < 4 {
		return nil, map[string]any{"code": 3, "message": "execution reverted"}, true
	}
	if benchMorphoWrite(raw[:4]) {
		return nil, map[string]any{"code": 3, "message": "execution reverted"}, true
	}
	x := &benchMorphoExec{n: n, st: st, tokens: n.tokens, allow: n.allowances, eth: n.eth}
	out, err := x.exec(core.Address{}, to, raw, nil)
	if err != nil {
		return nil, map[string]any{"code": 3, "message": "execution reverted"}, true
	}
	return "0x" + hex.EncodeToString(out), nil, true
}

// owns reports whether a is a Morpho contract of the state: Blue, a factory, a vault or an
// oracle.
func (m *benchMorpho) owns(a core.Address) bool {
	if a == morpho.Blue || a == morpho.VaultV1Factory || a == morpho.VaultV2Factory || a == morpho.AdaptiveIRM {
		return true
	}
	if _, ok := m.vaults[a]; ok {
		return true
	}
	_, ok := m.prices[a]
	return ok
}

func benchSel(sig string) string { return hex.EncodeToString(crypto.Keccak256([]byte(sig))[:4]) }

var (
	benchSelDeposit  = benchSel("deposit(uint256,address)")
	benchSelWithdraw = benchSel("withdraw(uint256,address,address)")
	benchSelRedeem   = benchSel("redeem(uint256,address,address)")
	benchSelApprove  = benchSel("approve(address,uint256)")
	benchSelTransfer = benchSel("transfer(address,uint256)")
	benchSelWETHDep  = "d0e30db0"
	benchSelBlueSup  = benchSel("supply((address,address,address,address,uint256),uint256,uint256,address,bytes)")
	benchSelBlueWd   = benchSel("withdraw((address,address,address,address,uint256),uint256,uint256,address,address)")
	benchSelBlueBor  = benchSel("borrow((address,address,address,address,uint256),uint256,uint256,address,address)")
	benchSelBlueRep  = benchSel("repay((address,address,address,address,uint256),uint256,uint256,address,bytes)")
	benchSelBlueSC   = benchSel("supplyCollateral((address,address,address,address,uint256),uint256,address,bytes)")
	benchSelBlueWC   = benchSel("withdrawCollateral((address,address,address,address,uint256),uint256,address,address)")
)

func benchSelBytes(sig string) []byte { return crypto.Keccak256([]byte(sig))[:4] }

// benchMorphoWrite reports a selector that changes state.
func benchMorphoWrite(sel []byte) bool {
	switch hex.EncodeToString(sel) {
	case benchSelDeposit, benchSelWithdraw, benchSelRedeem, benchSelApprove, benchSelTransfer, benchSelWETHDep,
		benchSelBlueSup, benchSelBlueWd, benchSelBlueBor, benchSelBlueRep, benchSelBlueSC, benchSelBlueWC:
		return true
	}
	return false
}

// benchMorphoExec executes calls against Morpho and the ERC-20 tokens on one state.
type benchMorphoExec struct {
	n      *benchNode
	st     *benchMorpho
	tokens map[core.Address]map[core.Address]*big.Int
	allow  map[[3]core.Address]*big.Int
	eth    map[core.Address]*big.Int
}

func (x *benchMorphoExec) bal(token, holder core.Address) *big.Int {
	if x.tokens[token] == nil {
		x.tokens[token] = map[core.Address]*big.Int{}
	}
	if x.tokens[token][holder] == nil {
		x.tokens[token][holder] = new(big.Int)
	}
	return x.tokens[token][holder]
}

// pull moves n of token from owner to spender's custody with spender's allowance, as
// transferFrom does.
func (x *benchMorphoExec) pull(token, owner, spender *core.Address, n *big.Int) error {
	k := [3]core.Address{*token, *owner, *spender}
	a := x.allow[k]
	if a == nil || a.Cmp(n) < 0 {
		return errors.New("transfer amount exceeds allowance")
	}
	b := x.bal(*token, *owner)
	if b.Cmp(n) < 0 {
		return errors.New("transfer amount exceeds balance")
	}
	x.allow[k] = new(big.Int).Sub(a, n)
	b.Sub(b, n)
	x.bal(*token, *spender).Add(x.bal(*token, *spender), n)
	return nil
}

// pay moves n of token held by from to to.
func (x *benchMorphoExec) pay(token, from, to core.Address, n *big.Int) error {
	b := x.bal(token, from)
	if b.Cmp(n) < 0 {
		return errors.New("transfer amount exceeds balance")
	}
	b.Sub(b, n)
	x.bal(token, to).Add(x.bal(token, to), n)
	return nil
}

func benchWords(ws ...*big.Int) []byte {
	out := make([]byte, 0, 32*len(ws))
	for _, w := range ws {
		out = append(out, w.FillBytes(make([]byte, 32))...)
	}
	return out
}

func benchAddrWord(a core.Address) *big.Int { return new(big.Int).SetBytes(a[:]) }

// exec runs one call from from to to with calldata data and value; it returns the call's
// return data or a revert.
func (x *benchMorphoExec) exec(from, to core.Address, data []byte, value *big.Int) ([]byte, error) {
	if len(data) < 4 {
		return nil, errors.New("no selector")
	}
	sel := hex.EncodeToString(data[:4])
	args := data[4:]
	word := func(i int) *big.Int {
		if len(args) < 32*(i+1) {
			return new(big.Int)
		}
		return new(big.Int).SetBytes(args[32*i : 32*(i+1)])
	}
	addr := func(i int) core.Address {
		var a core.Address
		if len(args) >= 32*(i+1) {
			copy(a[:], args[32*i+12:32*(i+1)])
		}
		return a
	}
	is := func(b []byte) bool { return sel == hex.EncodeToString(b) }
	zero, one := new(big.Int), big.NewInt(1)
	if v, ok := x.st.vaults[to]; ok {
		return x.vault(v, from, sel, is, word, addr)
	}
	if p, ok := x.st.prices[to]; ok && is(morpho.SelPrice) {
		return benchWords(p), nil
	}
	switch to {
	case morpho.AdaptiveIRM:
		if is(morpho.SelBorrowRate) {
			return benchWords(benchMorphoBorrowRate), nil
		}
		return nil, errors.New("unknown IRM call")
	case morpho.VaultV1Factory:
		if is(morpho.SelIsMetaMorpho) {
			if v, ok := x.st.vaults[addr(0)]; ok && v.v.Version != 2 {
				return benchWords(one), nil
			}
			return benchWords(zero), nil
		}
		return nil, errors.New("unknown factory call")
	case morpho.VaultV2Factory:
		if is(morpho.SelIsVaultV2) {
			if v, ok := x.st.vaults[addr(0)]; ok && v.v.Version == 2 {
				return benchWords(one), nil
			}
			return benchWords(zero), nil
		}
		return nil, errors.New("unknown factory call")
	case morpho.Blue:
		return x.blue(from, sel, args, is, word, addr)
	}
	// An ERC-20 token, or WETH.
	switch sel {
	case "70a08231": // balanceOf(address)
		return benchWords(new(big.Int).Set(x.bal(to, addr(0)))), nil
	case "dd62ed3e": // allowance(address,address)
		a := x.allow[[3]core.Address{to, addr(0), addr(1)}]
		if a == nil {
			a = zero
		}
		return benchWords(a), nil
	case benchSelApprove:
		x.allow[[3]core.Address{to, from, addr(0)}] = word(1)
		return benchWords(one), nil
	case benchSelTransfer:
		if err := x.pay(to, from, addr(0), word(1)); err != nil {
			return nil, err
		}
		return benchWords(one), nil
	case benchSelWETHDep:
		if to != morpho.WETH9 || value == nil || value.Sign() <= 0 {
			return nil, errors.New("not a WETH deposit")
		}
		e := x.eth[from]
		if e == nil || e.Cmp(value) < 0 {
			return nil, errors.New("insufficient funds")
		}
		x.eth[from] = new(big.Int).Sub(e, value)
		x.bal(to, from).Add(x.bal(to, from), value)
		return []byte{}, nil
	}
	return nil, fmt.Errorf("unknown call %s", sel)
}

// vault runs a call to a MetaMorpho V1.1 or Vault V2 vault.
func (x *benchMorphoExec) vault(v *benchMorphoVault, from core.Address, sel string, is func([]byte) bool, word func(int) *big.Int, addr func(int) core.Address) ([]byte, error) {
	zero := new(big.Int)
	held := func(a core.Address) *big.Int {
		if s := v.shares[a]; s != nil {
			return s
		}
		return zero
	}
	toAssets := func(shares *big.Int) *big.Int { return benchMulDivDown(shares, v.assets, v.supply) }
	switch {
	case is(morpho.SelAsset):
		return benchWords(benchAddrWord(v.v.Asset.Address)), nil
	case is(morpho.SelMorpho):
		return benchWords(benchAddrWord(morpho.Blue)), nil
	case is(morpho.SelBalanceOf):
		return benchWords(held(addr(0))), nil
	case is(morpho.SelTotalAssets):
		return benchWords(v.assets), nil
	case is(morpho.SelTotalSupply):
		return benchWords(v.supply), nil
	case is(morpho.SelConvertAssets), is(morpho.SelPreviewRedeem):
		return benchWords(toAssets(word(0))), nil
	case is(morpho.SelPreviewDep):
		return benchWords(benchMulDivDown(word(0), v.supply, v.assets)), nil
	case is(morpho.SelMaxWithdraw):
		if v.v.Version == 2 {
			return benchWords(zero), nil
		}
		return benchWords(toAssets(held(addr(0)))), nil
	case is(morpho.SelMaxRedeem):
		if v.v.Version == 2 {
			return benchWords(zero), nil
		}
		return benchWords(held(addr(0))), nil
	case is(morpho.SelFee), is(morpho.SelTimelock), is(morpho.SelCurator), is(morpho.SelPerfFee), is(morpho.SelMgmtFee),
		is(morpho.SelLiquidityAdapt), is(morpho.SelFeeRecipient), is(benchSelBytes("supplyQueueLength()")):
		return benchWords(zero), nil
	case sel == benchSel("decimals()"):
		return benchWords(big.NewInt(int64(v.v.Asset.Decimals) + 12)), nil
	}
	for _, g := range morpho.SelV2Gates {
		if is(g) {
			return benchWords(zero), nil
		}
	}
	switch sel {
	case benchSelDeposit: // deposit(assets, receiver)
		assets, receiver := word(0), addr(1)
		if assets.Sign() <= 0 || receiver.IsZero() {
			return nil, errors.New("zero deposit")
		}
		asset := v.v.Asset.Address
		if err := x.pull(&asset, &from, &v.v.Address, assets); err != nil {
			return nil, err
		}
		shares := benchMulDivDown(assets, v.supply, v.assets)
		v.assets = new(big.Int).Add(v.assets, assets)
		v.supply = new(big.Int).Add(v.supply, shares)
		v.shares[receiver] = new(big.Int).Add(held(receiver), shares)
		return benchWords(shares), nil
	case benchSelWithdraw, benchSelRedeem: // withdraw(assets, receiver, owner), redeem(shares, receiver, owner)
		receiver, owner := addr(1), addr(2)
		if owner != from {
			return nil, errors.New("not the owner")
		}
		var assets, shares *big.Int
		if sel == benchSelWithdraw {
			assets = word(0)
			shares = benchMulDivUp(assets, v.supply, v.assets)
		} else {
			shares = word(0)
			assets = toAssets(shares)
		}
		if shares.Sign() <= 0 || held(owner).Cmp(shares) < 0 {
			return nil, errors.New("not enough shares")
		}
		if err := x.pay(v.v.Asset.Address, v.v.Address, receiver, assets); err != nil {
			// The vault's liquidity sits in Blue; the copy pays from its total.
			x.bal(v.v.Asset.Address, v.v.Address).Add(x.bal(v.v.Asset.Address, v.v.Address), assets)
			if err := x.pay(v.v.Asset.Address, v.v.Address, receiver, assets); err != nil {
				return nil, err
			}
		}
		v.shares[owner] = new(big.Int).Sub(held(owner), shares)
		v.assets = new(big.Int).Sub(v.assets, assets)
		v.supply = new(big.Int).Sub(v.supply, shares)
		if sel == benchSelWithdraw {
			return benchWords(shares), nil
		}
		return benchWords(assets), nil
	}
	return nil, fmt.Errorf("unknown vault call %s", sel)
}

// blue runs a call to Morpho Blue: the reads and the eight position calls.
func (x *benchMorphoExec) blue(from core.Address, sel string, args []byte, is func([]byte) bool, word func(int) *big.Int, addr func(int) core.Address) ([]byte, error) {
	var id [32]byte
	if len(args) >= 32 {
		copy(id[:], args[:32])
	}
	switch {
	case is(morpho.SelIDToParams):
		mk := x.st.markets[id]
		if mk == nil {
			return benchWords(new(big.Int), new(big.Int), new(big.Int), new(big.Int), new(big.Int)), nil
		}
		p := mk.m.Params
		return benchWords(benchAddrWord(p.LoanToken), benchAddrWord(p.CollateralToken), benchAddrWord(p.Oracle), benchAddrWord(p.IRM), p.LLTV), nil
	case is(morpho.SelMarket):
		mk := x.st.markets[id]
		if mk == nil {
			z := new(big.Int)
			return benchWords(z, z, z, z, z, z), nil
		}
		return benchWords(mk.supplyAssets, mk.supplyShares, mk.borrowAssets, mk.borrowShares, mk.lastUpdate, new(big.Int)), nil
	case is(morpho.SelPosition):
		mk := x.st.markets[id]
		if mk == nil {
			z := new(big.Int)
			return benchWords(z, z, z), nil
		}
		p := mk.position(addr(1))
		return benchWords(p.supply, p.borrow, p.collateral), nil
	}
	// A position call: MarketParams in the first five words.
	if len(args) < 5*32 {
		return nil, errors.New("short call")
	}
	copy(id[:], crypto.Keccak256(args[:5*32]))
	mk := x.st.markets[id]
	if mk == nil {
		return nil, errors.New("market not created")
	}
	loan, coll := mk.m.Params.LoanToken, mk.m.Params.CollateralToken
	blue := morpho.Blue
	healthy := func(p *benchMorphoPosition) bool {
		price := x.st.prices[mk.m.Params.Oracle]
		h := morpho.PositionHealth(p.borrow, p.collateral, mk.borrowAssets, mk.borrowShares, price, mk.m.Params.LLTV)
		return h.Borrowed.Cmp(h.MaxBorrow) <= 0
	}
	switch sel {
	case benchSelBlueSup: // supply(params, assets, shares, onBehalf, data)
		assets, onBehalf := word(5), addr(7)
		if assets.Sign() <= 0 || word(6).Sign() != 0 {
			return nil, errors.New("inconsistent input")
		}
		if err := x.pull(&loan, &from, &blue, assets); err != nil {
			return nil, err
		}
		shares := morpho.ToSharesDown(assets, mk.supplyAssets, mk.supplyShares)
		p := mk.position(onBehalf)
		p.supply = new(big.Int).Add(p.supply, shares)
		mk.supplyAssets = new(big.Int).Add(mk.supplyAssets, assets)
		mk.supplyShares = new(big.Int).Add(mk.supplyShares, shares)
		return benchWords(assets, shares), nil
	case benchSelBlueWd: // withdraw(params, assets, shares, onBehalf, receiver)
		assets, shares, onBehalf, receiver := word(5), word(6), addr(7), addr(8)
		if onBehalf != from {
			return nil, errors.New("unauthorized")
		}
		if assets.Sign() > 0 {
			shares = benchMulDivUp(assets, new(big.Int).Add(mk.supplyShares, benchMorphoVirtualShares), new(big.Int).Add(mk.supplyAssets, big.NewInt(1)))
		} else {
			assets = morpho.ToAssetsDown(shares, mk.supplyAssets, mk.supplyShares)
		}
		p := mk.position(onBehalf)
		if p.supply.Cmp(shares) < 0 || new(big.Int).Sub(mk.supplyAssets, assets).Cmp(mk.borrowAssets) < 0 {
			return nil, errors.New("insufficient liquidity")
		}
		p.supply = new(big.Int).Sub(p.supply, shares)
		mk.supplyAssets = new(big.Int).Sub(mk.supplyAssets, assets)
		mk.supplyShares = new(big.Int).Sub(mk.supplyShares, shares)
		x.bal(loan, blue).Add(x.bal(loan, blue), assets)
		if err := x.pay(loan, blue, receiver, assets); err != nil {
			return nil, err
		}
		return benchWords(assets, shares), nil
	case benchSelBlueBor: // borrow(params, assets, shares, onBehalf, receiver)
		assets, onBehalf, receiver := word(5), addr(7), addr(8)
		if onBehalf != from || assets.Sign() <= 0 {
			return nil, errors.New("unauthorized")
		}
		shares := benchMulDivUp(assets, new(big.Int).Add(mk.borrowShares, benchMorphoVirtualShares), new(big.Int).Add(mk.borrowAssets, big.NewInt(1)))
		p := mk.position(onBehalf)
		p.borrow = new(big.Int).Add(p.borrow, shares)
		mk.borrowAssets = new(big.Int).Add(mk.borrowAssets, assets)
		mk.borrowShares = new(big.Int).Add(mk.borrowShares, shares)
		if !healthy(p) {
			return nil, errors.New("insufficient collateral")
		}
		if mk.borrowAssets.Cmp(mk.supplyAssets) > 0 {
			return nil, errors.New("insufficient liquidity")
		}
		x.bal(loan, blue).Add(x.bal(loan, blue), assets)
		if err := x.pay(loan, blue, receiver, assets); err != nil {
			return nil, err
		}
		return benchWords(assets, shares), nil
	case benchSelBlueRep: // repay(params, assets, shares, onBehalf, data)
		assets, shares, onBehalf := word(5), word(6), addr(7)
		if assets.Sign() > 0 {
			shares = morpho.ToSharesDown(assets, mk.borrowAssets, mk.borrowShares)
		} else {
			assets = morpho.ToAssetsUp(shares, mk.borrowAssets, mk.borrowShares)
		}
		p := mk.position(onBehalf)
		if p.borrow.Cmp(shares) < 0 {
			return nil, errors.New("repay exceeds debt")
		}
		if err := x.pull(&loan, &from, &blue, assets); err != nil {
			return nil, err
		}
		p.borrow = new(big.Int).Sub(p.borrow, shares)
		mk.borrowAssets = new(big.Int).Sub(mk.borrowAssets, assets)
		mk.borrowShares = new(big.Int).Sub(mk.borrowShares, shares)
		return benchWords(assets, shares), nil
	case benchSelBlueSC: // supplyCollateral(params, assets, onBehalf, data)
		assets, onBehalf := word(5), addr(6)
		if assets.Sign() <= 0 {
			return nil, errors.New("zero assets")
		}
		if err := x.pull(&coll, &from, &blue, assets); err != nil {
			return nil, err
		}
		p := mk.position(onBehalf)
		p.collateral = new(big.Int).Add(p.collateral, assets)
		return []byte{}, nil
	case benchSelBlueWC: // withdrawCollateral(params, assets, onBehalf, receiver)
		assets, onBehalf, receiver := word(5), addr(6), addr(7)
		if onBehalf != from {
			return nil, errors.New("unauthorized")
		}
		p := mk.position(onBehalf)
		if p.collateral.Cmp(assets) < 0 {
			return nil, errors.New("not enough collateral")
		}
		p.collateral = new(big.Int).Sub(p.collateral, assets)
		if !healthy(p) {
			return nil, errors.New("insufficient collateral")
		}
		x.bal(coll, blue).Add(x.bal(coll, blue), assets)
		if err := x.pay(coll, blue, receiver, assets); err != nil {
			return nil, err
		}
		return []byte{}, nil
	}
	return nil, fmt.Errorf("unknown Blue call %s", sel)
}

// morphoSimulate answers eth_simulateV1 as sim.SimulateLPBatchCap sends it: one block of
// calls from one account, run in order on a copy of the world. A call that reverts has
// status 0, as the node reports it.
func (n *benchNode) morphoSimulate(params []json.RawMessage) (any, map[string]any) {
	var payload struct {
		BlockStateCalls []struct {
			Calls []struct {
				From  string `json:"from"`
				To    string `json:"to"`
				Data  string `json:"data"`
				Input string `json:"input"`
				Value string `json:"value"`
			} `json:"calls"`
		} `json:"blockStateCalls"`
	}
	if len(params) == 0 || json.Unmarshal(params[0], &payload) != nil || len(payload.BlockStateCalls) != 1 {
		return nil, map[string]any{"code": -32602, "message": "invalid params"}
	}
	n.mu.Lock()
	st, _ := n.ext["morpho"].(*benchMorpho)
	if st == nil {
		n.mu.Unlock()
		return nil, map[string]any{"code": -32601, "message": "method not found"}
	}
	x := &benchMorphoExec{n: n, st: st.clone(), tokens: map[core.Address]map[core.Address]*big.Int{}, allow: map[[3]core.Address]*big.Int{},
		eth: map[core.Address]*big.Int{}}
	for t, m := range n.tokens {
		x.tokens[t] = map[core.Address]*big.Int{}
		for h, v := range m {
			x.tokens[t][h] = new(big.Int).Set(v)
		}
	}
	for k, v := range n.allowances {
		x.allow[k] = new(big.Int).Set(v)
	}
	for a, v := range n.eth {
		x.eth[a] = new(big.Int).Set(v)
	}
	n.mu.Unlock()
	type callResult struct {
		ReturnData string `json:"returnData"`
		Logs       []any  `json:"logs"`
		GasUsed    string `json:"gasUsed"`
		Status     string `json:"status"`
	}
	var results []callResult
	for _, c := range payload.BlockStateCalls[0].Calls {
		data := c.Data
		if data == "" {
			data = c.Input
		}
		from, err1 := core.ParseAddress(c.From)
		to, err2 := core.ParseAddress(c.To)
		raw, err3 := hexutil.Decode(data)
		var value *big.Int
		if c.Value != "" {
			value, _ = hexutil.DecodeBig(c.Value)
		}
		res := callResult{ReturnData: "0x", Logs: []any{}, GasUsed: "0xc350", Status: "0x1"}
		if err1 != nil || err2 != nil || err3 != nil {
			res.Status = "0x0"
		} else if out, err := x.exec(from, to, raw, value); err != nil {
			res.Status = "0x0"
		} else {
			res.ReturnData = hexutil.Encode(out)
		}
		results = append(results, res)
	}
	return []any{map[string]any{"calls": results}}, nil
}

// The Morpho simulation is honest: a deposit to the wallet moves its asset into the vault and
// mints it shares, a deposit to another receiver mints the wallet nothing, and a deposit above
// the approval reverts.
func TestBenchMorphoSimulation(t *testing.T) {
	n := newBenchNode(t, core.Sepolia, func() int64 { return 1_760_000_000 })
	v, _ := morpho.VaultByKey("test-usdc")
	wallet, other := core.Address{0x12, 0x34}, core.Address{0x99}
	assets := big.NewInt(1_000_000_000_000)
	n.ext["morpho"] = &benchMorpho{vaults: map[core.Address]*benchMorphoVault{v.Address: {v: v, assets: assets,
		supply: new(big.Int).Mul(assets, benchMorphoShareScale), shares: map[core.Address]*big.Int{}}},
		markets: map[[32]byte]*benchMorphoMarket{}, prices: map[core.Address]*big.Int{}}
	n.setToken(morpho.USDC, wallet, big.NewInt(100_000_000))
	run := func(approve, deposit int64, receiver core.Address) []map[string]string {
		call := func(to core.Address, data []byte) map[string]string {
			return map[string]string{"from": wallet.LowerHex(), "to": to.LowerHex(), "data": hexutil.Encode(data)}
		}
		approveData, _ := morpho.Approve(v.Address, big.NewInt(approve))
		depositData, _ := morpho.VaultDeposit(big.NewInt(deposit), receiver)
		probes := []map[string]string{call(morpho.USDC, morpho.Call(morpho.SelBalanceOf, morpho.AddrWord(wallet))),
			call(v.Address, morpho.Call(morpho.SelBalanceOf, morpho.AddrWord(wallet)))}
		calls := append(append(append([]map[string]string{}, probes...), call(morpho.USDC, approveData), call(v.Address, depositData)), probes...)
		raw, _ := json.Marshal(map[string]any{"blockStateCalls": []any{map[string]any{"calls": calls}}})
		out, rpcErr := n.morphoSimulate([]json.RawMessage{raw})
		if rpcErr != nil {
			t.Fatal(rpcErr)
		}
		var blocks []struct {
			Calls []struct {
				ReturnData string `json:"returnData"`
				Status     string `json:"status"`
			} `json:"calls"`
		}
		b, _ := json.Marshal(out)
		if err := json.Unmarshal(b, &blocks); err != nil || len(blocks) != 1 {
			t.Fatalf("result %s", b)
		}
		var res []map[string]string
		for _, c := range blocks[0].Calls {
			res = append(res, map[string]string{"status": c.Status, "data": c.ReturnData})
		}
		return res
	}
	word := func(s string) *big.Int { b, _ := hexutil.Decode(s); return new(big.Int).SetBytes(b) }
	res := run(10_000_000, 10_000_000, wallet)
	if word(res[0]["data"]).Int64()-word(res[4]["data"]).Int64() != 10_000_000 || word(res[5]["data"]).Cmp(word(res[1]["data"])) <= 0 {
		t.Fatalf("honest deposit: %v", res)
	}
	res = run(10_000_000, 10_000_000, other)
	if word(res[5]["data"]).Cmp(word(res[1]["data"])) != 0 {
		t.Fatalf("a deposit to another receiver minted the wallet shares: %v", res)
	}
	if res = run(5_000_000, 10_000_000, wallet); res[3]["status"] != "0x0" {
		t.Fatalf("a deposit above its approval did not revert: %v", res)
	}
	// The simulation changed nothing on the node.
	if got := n.tokens[morpho.USDC][wallet]; got.Int64() != 100_000_000 {
		t.Fatalf("the node's balance changed to %s", got)
	}
}
