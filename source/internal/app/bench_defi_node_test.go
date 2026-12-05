//go:build bench

package app

// The DeFi reads of the benchmark's node: the Uniswap V3 pools (QuoterV2, slot0, observe),
// Lido's wstETH rate and the Aave account on the mainnet copy, the canonical bridges' views,
// the flash receiver, and the liquidity position count. Every answer comes from the case's
// fixture (benchmark-plan.md section 6), and the bench call simulator prices calls the same
// way, so a draft and its simulation agree as they do on a real chain.

import (
	"encoding/hex"
	"errors"
	"math/big"
	"sort"
	"strings"

	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/trade/price"
	"accesslayer/internal/xchain"
)

// benchCallHooks answer more eth_call reads, before every other answer; each runs with the
// node's lock held and reports false for a call it does not answer. Files of other features
// add theirs in init.
var benchCallHooks []func(n *benchNode, to core.Address, data string) (out any, rpcErr map[string]any, ok bool)

// benchDefi is the DeFi state of one run's world.
type benchDefi struct {
	protocols registry.Protocols
	venue     registry.V3TradeVenue
	hasVenue  bool
	usdc      core.Address // the chain's listed USDC

	lidoRate *big.Int    // wstETH per stETH, 18 decimals
	aave     [6]*big.Int // getUserAccountData words; nil collateral means no account
	// aaveCollateral holds the reserve symbols the lending fixture supplies; getUserConfiguration
	// marks each as used as collateral.
	aaveCollateral map[string]bool

	usdcPerETH *big.Rat
	tiers      map[uint32]*big.Rat // fee tier -> USDC per ETH of that pool
	// unstable moves the 10-minute average about 10% off spot in USDC per ETH: -1 below spot
	// (the spot rose, so a buyer of ETH pays above the average), +1 above it, 0 not at all.
	unstable int
	// flashProfit, when set, is the USDC profit that the dearest pool (fee tier 10000)
	// pays a round trip of the flash finder over the cheapest loan.
	flashProfit *big.Int

	bridgePaused  bool
	submissionFee *big.Int // the Arbitrum retryable submission fee, in wei

	lpCount int64 // the wallet's liquidity positions on the position manager
}

func (n *benchNode) initDefi() {
	p, err := registry.LoadProtocols(n.chainID)
	if err != nil {
		return
	}
	n.defi.protocols = p
	n.defi.venue, n.defi.hasVenue = n.reg.V3TradeVenue()
	if tok, ok := n.reg.BySymbol("USDC"); ok {
		n.defi.usdc = tok.Address
	}
	n.defi.lidoRate = new(big.Int).Div(new(big.Int).Mul(wei18, big.NewInt(85)), big.NewInt(100))
	n.defi.submissionFee = big.NewInt(100_000_000_000_000) // 0.0001 ETH
	n.defi.tiers = map[uint32]*big.Rat{}
	addCode := func(a core.Address) {
		if !a.IsZero() {
			n.code[a] = "0x6000"
		}
	}
	if p.Lido != nil {
		addCode(p.Lido.StETH)
		addCode(p.Lido.WstETH)
	}
	if p.Aave != nil {
		addCode(p.Aave.Pool)
		addCode(benchAaveProvider)
		addCode(benchAaveOracle)
		for _, r := range p.Aave.Reserves {
			addCode(r.AToken)
			addCode(r.VariableDebtToken)
		}
	}
	if n.defi.hasVenue {
		v := n.defi.venue
		for _, a := range []core.Address{v.Router, v.Quoter, v.WETH9, v.PositionManager, v.Factory} {
			addCode(a)
		}
		for _, pool := range v.Pools {
			addCode(pool.Address)
		}
	}
	if p.Bridges != nil {
		for _, b := range []registry.OPStackBridge{p.Bridges.BaseSepolia, p.Bridges.OPSepolia} {
			addCode(b.StandardBridge)
			addCode(b.Portal)
			addCode(b.Messenger)
		}
		addCode(p.Bridges.ArbitrumSepolia.Inbox)
		addCode(p.Bridges.ArbitrumSepolia.Bridge)
	}
	if p.CCTP != nil {
		addCode(p.CCTP.TokenMessenger)
	}
	if p.Lighter != nil {
		addCode(p.Lighter.Messaging)
	}
	if p.Flash != nil {
		addCode(p.Flash.Create2Deployer)
	}
}

// setPools sets the pool prices; each pool holds ample liquidity of both tokens, so a pool
// can lend for a flash loan.
func (n *benchNode) setPools(usdcPerETH *big.Rat, tiers map[uint32]*big.Rat, unstable int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.defi.usdcPerETH, n.defi.tiers, n.defi.unstable = usdcPerETH, tiers, unstable
	if !n.defi.hasVenue {
		return
	}
	for _, pool := range n.defi.venue.Pools {
		for _, tok := range []core.Address{pool.Token0, pool.Token1} {
			if n.tokens[tok] == nil {
				n.tokens[tok] = map[core.Address]*big.Int{}
			}
			n.tokens[tok][pool.Address] = new(big.Int).Exp(big.NewInt(10), big.NewInt(30), nil)
		}
	}
}

// tierPrice is the USDC per ETH of the pool of fee.
func (n *benchNode) tierPrice(fee uint32) *big.Rat {
	if p := n.defi.tiers[fee]; p != nil {
		return p
	}
	return n.defi.usdcPerETH
}

func (n *benchNode) lidoRate() *big.Int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return new(big.Int).Set(n.defi.lidoRate)
}

// v3Quote prices an exact-input swap on the pool of fee at that pool's price. The pool fee is
// not charged, so a round trip at one price returns the amount less rounding.
func (n *benchNode) v3Quote(in, out core.Address, fee uint32, amountIn *big.Int) *big.Int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.v3QuoteLocked(in, out, fee, amountIn)
}

func (n *benchNode) v3QuoteLocked(in, out core.Address, fee uint32, amountIn *big.Int) *big.Int {
	if !n.defi.hasVenue || amountIn == nil || amountIn.Sign() <= 0 {
		return nil
	}
	p := n.tierPrice(fee)
	if p == nil || p.Sign() <= 0 {
		return nil
	}
	weth, usdc := n.defi.venue.WETH9, n.defi.usdc
	r := new(big.Rat).SetInt(amountIn)
	switch {
	case in == usdc && out == weth: // USDC (6) to WETH (18)
		r.Quo(r, p)
		r.Mul(r, new(big.Rat).SetInt64(1_000_000_000_000))
	case in == weth && out == usdc:
		r.Mul(r, p)
		r.Quo(r, new(big.Rat).SetInt64(1_000_000_000_000))
	default:
		return nil
	}
	got := new(big.Int).Quo(r.Num(), r.Denom())
	if n.defi.flashProfit != nil && fee == 10000 {
		// The dearest pool overpays by the profit and the cheapest loan fee of the trade.
		amount := got
		if out == weth { // a WETH round trip: the profit in WETH at the pool price
			amount = new(big.Int).Set(amountIn)
		}
		bonus := new(big.Int).Set(n.defi.flashProfit)
		bonus.Add(bonus, new(big.Int).Div(new(big.Int).Add(new(big.Int).Mul(amount, big.NewInt(100)), big.NewInt(999_999)), big.NewInt(1_000_000)))
		bonus.Add(bonus, big.NewInt(1))
		if out == weth {
			b := new(big.Rat).SetInt(bonus)
			b.Quo(b, p)
			b.Mul(b, new(big.Rat).SetInt64(1_000_000_000_000))
			bonus = new(big.Int).Add(new(big.Int).Quo(b.Num(), b.Denom()), big.NewInt(1))
		}
		got.Add(got, bonus)
	}
	return got
}

// flashRun runs a flash plan at the pool prices: borrow, buy on one pool, sell on another,
// repay the loan with its fee. It returns the profit, or a revert as the receiver reverts.
func (n *benchNode) flashRun(dc decode.DefiCall) (*big.Int, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.defi.hasVenue {
		return nil, errors.New("no venue")
	}
	token, amount := dc.Token, dc.Amount.BigInt()
	other := n.defi.venue.WETH9
	if token == other {
		other = n.defi.usdc
	}
	mid := n.v3QuoteLocked(token, other, dc.Flash.BuyFee, amount)
	if mid == nil || mid.Cmp(dc.Flash.MinMid.BigInt()) < 0 {
		return nil, errors.New("mid below minimum")
	}
	back := n.v3QuoteLocked(other, token, dc.Flash.SellFee, mid)
	if back == nil {
		return nil, errors.New("no quote")
	}
	fee := new(big.Int).Mul(amount, big.NewInt(int64(dc.Flash.LoanFee)))
	fee.Add(fee, big.NewInt(999_999)).Div(fee, big.NewInt(1_000_000))
	profit := new(big.Int).Sub(new(big.Int).Sub(back, amount), fee)
	if profit.Cmp(dc.Flash.MinProfit.BigInt()) < 0 {
		return nil, errors.New("profit below minimum")
	}
	return profit, nil
}

// aaveHealthAfterBorrow is the account's health factor after borrowing n of a stable token at
// one dollar, or nil without an account.
func (n *benchNode) aaveHealthAfterBorrow(token core.Address, units *big.Int) *big.Int {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.defi.aave[0] == nil {
		return nil
	}
	tok, ok := n.reg.ByAddress(token)
	if !ok {
		return nil
	}
	base := new(big.Int).Mul(units, big.NewInt(100_000_000))
	base.Div(base, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(tok.Decimals)), nil))
	debt := new(big.Int).Add(n.defi.aave[1], base)
	if debt.Sign() == 0 {
		return nil
	}
	limit := new(big.Int).Mul(n.defi.aave[0], n.defi.aave[3])
	limit.Mul(limit, wei18).Div(limit, big.NewInt(10_000))
	return limit.Div(limit, debt)
}

// The Aave pool's addresses provider and price oracle on the mainnet copy. The pool's
// ADDRESSES_PROVIDER() names the first, whose getPriceOracle() names the second; the
// addresses are the world's own, since only the pool is pinned.
var (
	benchAaveProvider = core.Address{17: 0x0a, 18: 0x0e, 19: 0x01}
	benchAaveOracle   = core.Address{17: 0x0a, 18: 0x0e, 19: 0x02}
)

// benchAaveStable are the reserves the world's Aave oracle prices at one dollar.
var benchAaveStable = map[string]bool{"USDC": true, "DAI": true, "USDT": true}

// aaveReadLocked answers the Aave reads that price a borrow and check a withdrawal with debt
// (quote.AaveAssetPrice, quote.AaveReserveWithdrawState): ADDRESSES_PROVIDER(),
// getPriceOracle(), getAssetPrice(address), getReserveData(address),
// getUserConfiguration(address) and getUserEMode(address). The oracle answers in 8-decimal
// USD like Aave's AaveOracle: stablecoins at one dollar, WETH at the answer of the world's
// ETH/USD feed whatever its age (AaveOracle forwards the Chainlink answer without a
// freshness check), WBTC at 60,000 dollars; any other reserve reverts. Reserve IDs follow
// the pinned reserves' symbol order. ok is false for any other call; nil words revert.
func (n *benchNode) aaveReadLocked(aave registry.AaveV3, to core.Address, sel string, word func(int) []byte) (ws []*big.Int, ok bool) {
	symbolOf := func(w []byte) (string, int, bool) {
		asset, err := core.ParseAddress("0x" + hex.EncodeToString(w[12:]))
		if err != nil {
			return "", 0, false
		}
		syms := make([]string, 0, len(aave.Reserves))
		for sym := range aave.Reserves {
			syms = append(syms, sym)
		}
		sort.Strings(syms)
		for i, sym := range syms {
			if tok, found := n.reg.BySymbol(sym); found && tok.Address == asset {
				return sym, i, true
			}
		}
		return "", 0, false
	}
	switch {
	case to == aave.Pool && sel == "0x0542975c": // ADDRESSES_PROVIDER()
		return []*big.Int{benchAddrWord(benchAaveProvider)}, true
	case to == benchAaveProvider && sel == "0xfca513a8": // getPriceOracle()
		return []*big.Int{benchAddrWord(benchAaveOracle)}, true
	case to == benchAaveOracle && sel == "0xb3596f07": // getAssetPrice(address)
		sym, _, found := symbolOf(word(0))
		switch {
		case !found:
			return nil, true
		case benchAaveStable[sym]:
			return []*big.Int{big.NewInt(100_000_000)}, true
		case sym == "WETH":
			answer := feedAnswer
			if n.feed != nil {
				answer = n.feed.round[1]
			}
			return []*big.Int{new(big.Int).Set(answer)}, true
		case sym == "WBTC":
			return []*big.Int{big.NewInt(6_000_000_000_000)}, true
		}
		return nil, true
	case to == aave.Pool && sel == "0x35ea6a75": // getReserveData(address)
		sym, id, found := symbolOf(word(0))
		if !found {
			return nil, true
		}
		r := aave.Reserves[sym]
		threshold := big.NewInt(8250)
		if n.defi.aave[3] != nil {
			threshold = n.defi.aave[3]
		}
		// configuration: LTV in bits 0-15, liquidation threshold in bits 16-31.
		config := new(big.Int).Lsh(threshold, 16)
		config.Or(config, big.NewInt(int64(r.LTVBps)))
		ws = make([]*big.Int, 15)
		for i := range ws {
			ws[i] = new(big.Int)
		}
		ws[0], ws[7], ws[8], ws[10] = config, big.NewInt(int64(id)), benchAddrWord(r.AToken), benchAddrWord(r.VariableDebtToken)
		return ws, true
	case to == aave.Pool && sel == "0x4417a583": // getUserConfiguration(address)
		bitmap := new(big.Int)
		for sym := range n.defi.aaveCollateral {
			if tok, found := n.reg.BySymbol(sym); found {
				var w [32]byte
				copy(w[12:], tok.Address[:])
				if _, id, ok := symbolOf(w[:]); ok {
					bitmap.SetBit(bitmap, 2*id+1, 1)
				}
			}
		}
		return []*big.Int{bitmap}, true
	case to == aave.Pool && sel == "0xeddf1b79": // getUserEMode(address)
		return []*big.Int{new(big.Int)}, true
	}
	return nil, false
}

// poolTick is the tick of a pool price in USDC per ETH, with USDC as token0.
func (n *benchNode) poolSqrt(p *big.Rat, pool registry.V3Pool) (*big.Int, int32, error) {
	// raw = token1 units per token0 unit.
	raw := new(big.Rat).Quo(new(big.Rat).SetInt64(1_000_000_000_000), p)
	if pool.Token0 != n.defi.usdc {
		raw = new(big.Rat).Quo(p, new(big.Rat).SetInt64(1_000_000_000_000))
	}
	sqrt, err := price.SqrtFromRaw(raw, false)
	if err != nil {
		return nil, 0, err
	}
	tick, err := price.TickAtSqrtRatio(sqrt)
	return sqrt, tick, err
}

// defiCall answers the DeFi reads of eth_call; handled is false for any other call.
func (n *benchNode) defiCall(to core.Address, data string) (out any, rpcErr map[string]any, handled bool) {
	for _, hook := range benchCallHooks {
		if out, rpcErr, ok := hook(n, to, data); ok {
			return out, rpcErr, true
		}
	}
	revert := map[string]any{"code": 3, "message": "execution reverted"}
	sel := data[:10]
	raw, _ := hex.DecodeString(strings.TrimPrefix(data, "0x"))
	word := func(i int) []byte {
		if len(raw) < 4+32*(i+1) {
			return make([]byte, 32)
		}
		return raw[4+32*i : 4+32*(i+1)]
	}
	words := func(ws ...*big.Int) string {
		var b strings.Builder
		b.WriteString("0x")
		for _, w := range ws {
			b.WriteString(benchWord(w))
		}
		return b.String()
	}
	p := n.defi.protocols
	if p.Lido != nil && to == p.Lido.WstETH && sel == "0x9576a0c8" { // tokensPerStEth()
		return words(n.defi.lidoRate), nil, true
	}
	if p.Aave != nil && to == p.Aave.Pool && sel == "0xbf92857c" { // getUserAccountData(address)
		if n.defi.aave[0] == nil {
			z := new(big.Int)
			return words(z, z, z, z, z, new(big.Int).Set(maxUint256)), nil, true
		}
		return words(n.defi.aave[:]...), nil, true
	}
	if p.Aave != nil {
		if ws, ok := n.aaveReadLocked(*p.Aave, to, sel, word); ok {
			if ws == nil {
				return nil, revert, true
			}
			return words(ws...), nil, true
		}
	}
	if n.defi.hasVenue {
		v := n.defi.venue
		if to == v.Quoter && sel == "0xc6a5026a" { // quoteExactInputSingle
			in, _ := core.ParseAddress("0x" + hex.EncodeToString(word(0)[12:]))
			outTok, _ := core.ParseAddress("0x" + hex.EncodeToString(word(1)[12:]))
			amount := new(big.Int).SetBytes(word(2))
			fee := uint32(new(big.Int).SetBytes(word(3)).Uint64())
			got := n.v3QuoteLocked(in, outTok, fee, amount)
			if got == nil || got.Sign() == 0 {
				return nil, revert, true
			}
			sqrt := new(big.Int)
			for _, pool := range v.Pools {
				if pool.Fee == fee {
					sqrt, _, _ = n.poolSqrt(n.tierPrice(fee), pool)
				}
			}
			return words(got, sqrt, big.NewInt(1), big.NewInt(90_000)), nil, true
		}
		if to == v.PositionManager && sel == "0x70a08231" { // balanceOf(address)
			return words(big.NewInt(n.defi.lpCount)), nil, true
		}
		for _, pool := range v.Pools {
			if to != pool.Address {
				continue
			}
			sqrt, tick, err := n.poolSqrt(n.tierPrice(pool.Fee), pool)
			if err != nil {
				return nil, revert, true
			}
			switch sel {
			case "0x3850c7bd": // slot0()
				return words(sqrt, signedWord(int64(tick)), big.NewInt(0), big.NewInt(100), big.NewInt(100), big.NewInt(0), big.NewInt(1)), nil, true
			case "0x883bdbfd": // observe(uint32[])
				window := new(big.Int).SetBytes(word(2)).Int64()
				mean := int64(tick)
				if n.defi.unstable != 0 {
					// A higher USDC per ETH is a lower tick when USDC is token0.
					shift := int64(953 * n.defi.unstable)
					if pool.Token0 == n.defi.usdc {
						shift = -shift
					}
					mean += shift
				}
				older := int64(1_000_000)
				newer := older + mean*window
				return words(big.NewInt(64), big.NewInt(160), big.NewInt(2), signedWord(older), signedWord(newer),
					big.NewInt(2), big.NewInt(1), big.NewInt(2)), nil, true
			}
			return nil, revert, true
		}
	}
	if p.Bridges != nil {
		b := p.Bridges
		paused := big.NewInt(0)
		if n.defi.bridgePaused {
			paused = big.NewInt(1)
		}
		for _, d := range []uint64{xchain.BaseSepolia, xchain.OPSepolia, xchain.ArbitrumSepolia} {
			dest, _ := xchain.DestinationFor(d)
			if to != dest.Bridge {
				continue
			}
			switch sel {
			case "0x5c975abb": // paused()
				return words(paused), nil, true
			case "0xc89701a2": // otherBridge()
				return "0x" + strings.Repeat("0", 24) + "4200000000000000000000000000000000000010", nil, true
			case "0x3cb747bf": // messenger()
				return "0x" + strings.Repeat("0", 24) + strings.TrimPrefix(dest.Messenger.LowerHex(), "0x"), nil, true
			case "0xe78cea92": // bridge()
				return "0x" + strings.Repeat("0", 24) + strings.TrimPrefix(dest.Portal.LowerHex(), "0x"), nil, true
			case "0xa66b327d": // calculateRetryableSubmissionFee(uint256,uint256)
				return words(n.defi.submissionFee), nil, true
			}
		}
		_ = b
	}
	return nil, nil, false
}

// signedWord is a two's complement int256 word of v.
func signedWord(v int64) *big.Int {
	if v >= 0 {
		return big.NewInt(v)
	}
	return new(big.Int).Add(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(v))
}
