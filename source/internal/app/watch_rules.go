package app

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"strings"

	"accesslayer/internal/cctp"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/flash"
	"accesslayer/internal/gmx"
	"accesslayer/internal/lending"
	"accesslayer/internal/lp"
	"accesslayer/internal/morpho"
	"accesslayer/internal/railgun"
	"accesslayer/internal/staking"
	"accesslayer/internal/store"
	"accesslayer/internal/watch"
	"accesslayer/internal/xchain"

	"github.com/ethereum/go-ethereum/crypto"
)

// Venues a contract change holds (plan section 4.1). Request* methods check them.
const (
	venueUniswap = "uniswap"
	venueAave    = "aave"
	venueLido    = "lido"
	venueGMX     = "gmx"
	venueCCTP    = "cctp"
	venueBridge  = "bridge"
	venueFlash   = "flash"
)

var venueNames = map[string]string{
	venueUniswap: "Uniswap", venueAave: "Aave V3", venueLido: "Lido", venueGMX: "GMX V2",
	venueCCTP: "Circle CCTP", venueBridge: "the canonical bridges", venueFlash: "flash arbitrage",
	venueMorpho: "Morpho",
}

// watchTarget is one pinned contract the integrity rule follows.
type watchTarget struct {
	Address core.Address
	Name    string
	Venues  []string
}

// watchTargets lists every contract the app sends calls to on chain, from the pinned sets.
func watchTargets(chain uint64) []watchTarget {
	byAddr := map[core.Address]*watchTarget{}
	var order []core.Address
	add := func(addr core.Address, name, venue string) {
		if addr.IsZero() {
			return
		}
		if t, ok := byAddr[addr]; ok {
			for _, v := range t.Venues {
				if v == venue {
					return
				}
			}
			t.Venues = append(t.Venues, venue)
			return
		}
		byAddr[addr] = &watchTarget{Address: addr, Name: name, Venues: []string{venue}}
		order = append(order, addr)
	}
	switch chain {
	case uint64(core.Sepolia):
		if reg, err := registry.Load(core.Sepolia); err == nil {
			if v, ok := reg.V3TradeVenue(); ok {
				add(v.Router, "Uniswap SwapRouter02", venueUniswap)
				add(v.Quoter, "Uniswap QuoterV2", venueUniswap)
				add(v.Factory, "Uniswap V3 factory", venueUniswap)
				add(v.WETH9, "WETH9", venueUniswap)
				for _, p := range v.Pools {
					add(p.Address, fmt.Sprintf("Uniswap V3 pool (fee %d)", p.Fee), venueUniswap)
				}
			}
			if v2, ok := reg.V2Venue(); ok {
				add(v2.Router, "Uniswap V2 router", venueUniswap)
			}
		}
		add(lp.Manager(), "Uniswap V3 position manager", venueUniswap)
		if reserves, err := lending.Reserves(core.Sepolia); err == nil {
			for _, m := range reserves {
				add(m.Pool, "Aave V3 pool", venueAave)
				add(m.Underlying, "Aave "+m.Symbol+" reserve token", venueAave)
				add(m.Receipt, "Aave a"+m.Symbol, venueAave)
			}
		}
		if l, err := staking.Sepolia(core.Sepolia); err == nil {
			add(l.StETH, "Lido stETH", venueLido)
			add(l.WstETH, "Lido wstETH", venueLido)
		}
		add(cctp.Messenger, "CCTP TokenMessenger", venueCCTP)
		add(cctp.USDC, "USDC", venueCCTP)
		add(cctp.USDC, "USDC", venueUniswap)
		for _, id := range []uint64{xchain.BaseSepolia, xchain.OPSepolia, xchain.ArbitrumSepolia} {
			if d, ok := xchain.DestinationFor(id); ok {
				add(d.Bridge, d.Name+" bridge", venueBridge)
				add(d.Portal, d.Name+" portal", venueBridge)
				add(d.Messenger, d.Name+" messenger", venueBridge)
			}
		}
		add(morpho.Blue, "Morpho Blue", venueMorpho)
		add(morpho.AdaptiveIRM, "Morpho adaptive IRM", venueMorpho)
		add(morpho.VaultV1Factory, "MetaMorpho Factory V1.1", venueMorpho)
		add(morpho.VaultV2Factory, "Morpho VaultV2Factory", venueMorpho)
		add(morpho.OracleFactory, "Morpho Chainlink oracle factory", venueMorpho)
		for _, m := range morpho.Markets() {
			add(m.Params.Oracle, "Morpho "+m.Key+" oracle", venueMorpho)
			add(m.Loan.Address, m.Loan.Symbol, venueMorpho)
			add(m.Collateral.Address, m.Collateral.Symbol, venueMorpho)
		}
		for _, v := range morpho.Vaults() {
			add(v.Address, "Morpho vault "+v.Name, venueMorpho)
		}
		if d, err := flash.Sepolia(core.Sepolia); err == nil {
			add(d.Vault, "Balancer V2 vault", venueFlash)
			add(d.Router, "Uniswap SwapRouter02", venueFlash)
			for _, fee := range []uint32{100, 500, 3000, 10000} {
				add(d.Pools[fee], fmt.Sprintf("Uniswap V3 pool (fee %d)", fee), venueFlash)
			}
		}
	case xchain.ArbitrumSepolia:
		for _, c := range []struct {
			addr core.Address
			name string
		}{{gmx.ExchangeRouter, "GMX ExchangeRouter"}, {gmx.OrderVault, "GMX OrderVault"}, {gmx.DataStore, "GMX DataStore"}, {gmx.Reader, "GMX Reader"},
			{gmx.OrderHandler, "GMX OrderHandler"}, {gmx.RoleStore, "GMX RoleStore"}, {gmx.EventEmitter, "GMX EventEmitter"},
			{gmx.ETHMarket, "GMX ETH market"}, {gmx.BTCMarket, "GMX BTC market"}} {
			add(c.addr, c.name, venueGMX)
		}
	}
	out := make([]watchTarget, 0, len(order))
	for _, addr := range order {
		out = append(out, *byAddr[addr])
	}
	return out
}

// integrity checks the next batch of pinned contracts: code hash and the ERC-1967
// implementation, admin and beacon slots against the recorded baseline. The first read of
// a contract records its baseline without alerting. A change raises one critical alert per
// venue the contract serves, and each holds its venue until acknowledged. The baseline is
// not moved: acknowledging the alert records the new state the alert reports.
func (r *watchPassBuilder) integrity() {
	targets := watchTargets(r.chain)
	if r.chain == uint64(core.Sepolia) {
		r.flashReceiver()
	}
	if len(targets) == 0 {
		return
	}
	w := r.a.watchRT
	w.mu.Lock()
	start := w.integrityPos[r.chain] % len(targets)
	w.integrityPos[r.chain] = start + watchIntegrityBatch
	w.mu.Unlock()
	for i := 0; i < watchIntegrityBatch && i < len(targets); i++ {
		t := targets[(start+i)%len(targets)]
		now, err := watch.ReadBaseline(r.ctx, r.src, t.Address, r.at)
		if err != nil {
			r.fail("integrity", err)
			continue
		}
		recorded, ok, err := r.a.store.GetWatchBaseline(r.ctx, r.chain, t.Address.LowerHex())
		if err != nil {
			r.fail("integrity", err)
			continue
		}
		before := watch.Baseline{CodeHash: recorded.CodeHash, Impl: recorded.Impl, Admin: recorded.Admin, Beacon: recorded.Beacon}
		source := "the state Access Layer recorded"
		if !ok {
			// First read on this install: compare with the shipped baseline when there is one,
			// and record the chain's state only when it matches or none was shipped.
			pinned, shipped := watchPinnedLookup(r.chain, t.Address.LowerHex())
			if !shipped || len(pinned.Changes(now)) == 0 {
				r.pass.Baselines = append(r.pass.Baselines, storeBaseline(r.chain, t.Address, now))
				continue
			}
			before, source = pinned, "the known-good state Access Layer ships with"
		}
		changes := before.Changes(now)
		if len(changes) == 0 {
			continue
		}
		detail, _ := json.Marshal(storeBaseline(r.chain, t.Address, now))
		for _, venue := range t.Venues {
			msg := fmt.Sprintf("%s (%s) differs from %s: %s. New reviews for %s are blocked until you review and acknowledge this alert. If you did not expect an upgrade, do not use %s.",
				t.Name, t.Address.Checksum(), source, strings.Join(changes, ", "), venueNames[venue], venueNames[venue])
			r.alert("integrity", "contract_changed", watch.Critical, t.Address.Checksum(), msg, venue, string(detail), "", r.at,
				venue, t.Address.LowerHex(), now.CodeHash, now.Impl, now.Admin, now.Beacon)
		}
	}
}

func storeBaseline(chain uint64, addr core.Address, b watch.Baseline) store.WatchBaseline {
	return store.WatchBaseline{ChainID: chain, Address: addr.LowerHex(), CodeHash: b.CodeHash, Impl: b.Impl, Admin: b.Admin, Beacon: b.Beacon, RecordedBlock: b.Block}
}

// flashReceiver compares the user's own FlashArb receiver, when deployed, with the exact
// runtime the app expects for this owner. Any difference holds flash arbitrage at once.
func (r *watchPassBuilder) flashReceiver() {
	receiver, err := flash.Create2Address(r.owner, flash.CreationCode())
	if err != nil {
		return
	}
	got, err := watch.CodeHash(r.ctx, r.src, receiver, r.at)
	if err != nil {
		r.fail("integrity", err)
		return
	}
	if got == "" {
		return
	}
	want := "0x" + fmt.Sprintf("%x", crypto.Keccak256(flash.ExpectedRuntime(r.owner)))
	if strings.EqualFold(got, want) {
		return
	}
	r.alert("integrity", "flash_receiver_mismatch", watch.Critical, receiver.Checksum(),
		fmt.Sprintf("Your flash arbitrage receiver (%s) holds code that differs from the contract Access Layer deploys. Flash arbitrage is blocked until you acknowledge this alert.", receiver.Checksum()),
		venueFlash, "", "", r.at, venueFlash, receiver.LowerHex(), got)
}

// watchApprovalTokens are the tokens whose approvals the rule follows, with the spenders
// the app itself approves. Any other spender of an approval above zero is unknown.
func watchApprovalTokens() (tokens []core.Address, spenders map[core.Address]string, pairs []watchPair) {
	spenders = map[core.Address]string{}
	seen := map[core.Address]bool{}
	addToken := func(a core.Address) {
		if !a.IsZero() && !seen[a] {
			seen[a] = true
			tokens = append(tokens, a)
		}
	}
	reg, err := registry.Load(core.Sepolia)
	var v3 registry.V3TradeVenue
	var hasV3 bool
	if err == nil {
		for _, t := range reg.Tokens() {
			if !t.Address.IsZero() {
				addToken(t.Address)
			}
		}
		if v3, hasV3 = reg.V3TradeVenue(); hasV3 {
			spenders[v3.Router] = "Uniswap SwapRouter02"
			addToken(v3.WETH9)
		}
		if v2, ok := reg.V2Venue(); ok {
			spenders[v2.Router] = "Uniswap V2 router"
		}
	}
	spenders[lp.Manager()] = "Uniswap V3 position manager"
	spenders[cctp.Messenger] = "CCTP TokenMessenger"
	// A shield approves the token to the Railgun proxy, which takes it in the same batch.
	spenders[railgun.SepoliaProxy] = "Railgun proxy"
	addToken(cctp.USDC)
	if reserves, err := lending.Reserves(core.Sepolia); err == nil {
		for _, m := range reserves {
			spenders[m.Pool] = "Aave V3 pool"
			addToken(m.Underlying)
			pairs = append(pairs, watchPair{m.Underlying, m.Pool, "Aave " + m.Symbol})
		}
	}
	if l, err := staking.Sepolia(core.Sepolia); err == nil {
		spenders[l.WstETH] = "Lido wstETH"
		addToken(l.StETH)
		addToken(l.WstETH)
		pairs = append(pairs, watchPair{l.StETH, l.WstETH, "stETH"})
	}
	if hasV3 {
		pairs = append(pairs, watchPair{cctp.USDC, v3.Router, "USDC"}, watchPair{v3.WETH9, v3.Router, "WETH"},
			watchPair{cctp.USDC, lp.Manager(), "USDC"}, watchPair{v3.WETH9, lp.Manager(), "WETH"})
	}
	pairs = append(pairs, watchPair{cctp.USDC, cctp.Messenger, "USDC"})
	// Morpho (DA-100): Morpho Blue and the pinned vaults are spenders the app approves.
	spenders[morpho.Blue] = "Morpho Blue"
	for _, t := range []morpho.Token{morpho.TokenUSDC, morpho.TokenAaveUSDC, morpho.TokenWETH} {
		addToken(t.Address)
		pairs = append(pairs, watchPair{t.Address, morpho.Blue, t.Symbol})
	}
	for _, v := range morpho.Vaults() {
		spenders[v.Address] = "Morpho vault " + v.Name
		pairs = append(pairs, watchPair{v.Asset.Address, v.Address, v.Asset.Symbol})
	}
	return tokens, spenders, pairs
}

// withOwnMorphoVaults adds the user's own Morpho vaults, which the app also approves.
func (r *watchPassBuilder) withOwnMorphoVaults(spenders map[core.Address]string, pairs []watchPair) []watchPair {
	own, err := r.a.store.MorphoVaults(r.ctx, r.ownerKey)
	if err != nil {
		return pairs
	}
	for _, v := range own {
		addr, err1 := core.ParseAddress(v.Address)
		asset, err2 := core.ParseAddress(v.Asset)
		tok, ok := morpho.TokenByAddress(asset)
		if err1 != nil || err2 != nil || !ok {
			continue
		}
		spenders[addr] = "your Morpho vault " + v.Name
		pairs = append(pairs, watchPair{asset, addr, tok.Symbol})
	}
	return pairs
}

type watchPair struct {
	Token, Spender core.Address
	Label          string
}

// approvals scans Approval logs from the user's address on the pinned tokens. An approval
// above zero to a spender the app never approves raises a critical alert. It holds no venue:
// approvals are the user's own wallet actions, and the alert says how to revoke one.
func (r *watchPassBuilder) approvals() {
	const rule = "approvals"
	tokens, spenders, pairs := watchApprovalTokens()
	_ = r.withOwnMorphoVaults(spenders, pairs)
	cursor, ok, err := r.a.store.GetWatchCursor(r.ctx, r.chain, rule, r.ownerKey)
	if err != nil {
		r.fail(rule, err)
		return
	}
	if !ok {
		cursor.NextBlock = 0
		if r.at > watchApprovalBackfill {
			cursor.NextBlock = r.at - watchApprovalBackfill
		}
	}
	// Reorg check: the hash of the last scanned block must still be the chain's.
	if cursor.LastHash != "" && cursor.NextBlock > 0 {
		b, err := watch.BlockAt(r.ctx, r.src, cursor.NextBlock-1)
		if err != nil {
			r.fail(rule, err)
			return
		}
		if watch.CheckReorg(cursor.LastHash, b.Hash) {
			cursor.NextBlock, cursor.LastHash = watch.Rewind(cursor.NextBlock, watch.ReorgRewind, 0), ""
		}
	}
	chunk := uint64(watchLogChunk)
	topics := []any{watch.ApprovalTopic, watch.AddressTopic(r.owner)}
	saved := cursor
	for i := 0; i < watch.MaxChunksPerPass; i++ {
		from, to, ok := watch.NextRange(cursor.NextBlock, r.head.Number, watch.ConfirmDepth, chunk)
		if !ok {
			break
		}
		logs, err := watch.Logs(r.ctx, r.src, tokens, topics, from, to)
		if err == watch.ErrRangeTooLarge && chunk > watch.MinChunk {
			chunk = max(chunk/2, watch.MinChunk)
			i--
			continue
		}
		if err != nil {
			saved.LastError = watchErrorText(err)
			r.fail(rule, err)
			break
		}
		for _, l := range logs {
			ap, ok := watch.DecodeApproval(l)
			if !ok || ap.Owner != r.owner || ap.Value.Sign() == 0 {
				continue
			}
			if _, known := spenders[ap.Spender]; known {
				continue
			}
			amount := "an unlimited amount"
			if ap.Value.Cmp(new(big.Int).Lsh(big.NewInt(1), 255)) < 0 {
				meta := r.tokenInfo(ap.Token)
				amount = formatBaseString(ap.Value.String(), uint8(meta.decimals)) + " " + tokenLabel(meta)
			}
			r.alert(rule, "approval_unknown_spender", watch.Critical, ap.Spender.Checksum(),
				fmt.Sprintf("Your wallet approved %s (an unknown spender) to spend %s (token %s) in block %d. Access Layer never approves this spender. If you did not mean to, revoke it in your wallet now by approving 0.",
					ap.Spender.Checksum(), amount, ap.Token.Checksum(), l.Block()),
				"", "", l.TxHash, l.Block(), l.BlockHash, l.TxHash, strconv.FormatUint(l.Index(), 10))
		}
		end, err := watch.BlockAt(r.ctx, r.src, to)
		if err != nil {
			r.fail(rule, err)
			break
		}
		cursor.NextBlock, cursor.LastHash = to+1, end.Hash
		saved = cursor
		saved.LastError = ""
	}
	if _, _, more := watch.NextRange(saved.NextBlock, r.head.Number, watch.ConfirmDepth, chunk); more && saved.LastError == "" && r.ch != nil {
		r.ch.catchingUp = true
	}
	saved.ChainID, saved.RuleID, saved.Owner, saved.UpdatedMs = r.chain, rule, r.ownerKey, r.now.UnixMilli()
	r.pass.Cursors = append(r.pass.Cursors, saved)
}

var selAllowance = crypto.Keccak256([]byte("allowance(address,address)"))[:4]

// leftoverAllowances warns once about an allowance from the user to an app spender that
// stays above zero for watchLeftoverWait. The app approves exact amounts, so a leftover
// means an action did not use its whole approval.
func (r *watchPassBuilder) leftoverAllowances() {
	const rule = "leftover"
	_, spenders, pairs := watchApprovalTokens()
	pairs = r.withOwnMorphoVaults(spenders, pairs)
	state, err := r.a.store.ListWatchState(r.ctx, r.ownerKey, "allow/")
	if err != nil {
		r.fail(rule, err)
		return
	}
	for _, p := range pairs {
		key := "allow/" + p.Token.LowerHex() + "/" + p.Spender.LowerHex()
		data := append(append([]byte{}, selAllowance...), gmxAddrWord(r.owner)...)
		data = append(data, gmxAddrWord(p.Spender)...)
		v, err := watch.CallUint(r.ctx, r.src, p.Token, data, r.at)
		if err != nil {
			r.fail(rule, err)
			continue
		}
		if v.Sign() == 0 {
			if _, ok := state[key]; ok {
				r.deleteState(key)
			}
			continue
		}
		first, ok := state[key]
		if !ok {
			r.setState(key, strconv.FormatInt(r.now.UnixMilli(), 10))
			continue
		}
		since, _ := strconv.ParseInt(first, 10, 64)
		if r.now.UnixMilli()-since < watchLeftoverWait.Milliseconds() {
			continue
		}
		r.alert(rule, "leftover_approval", watch.Warning, p.Spender.Checksum(),
			fmt.Sprintf("A %s approval to %s (%s) is still above zero (%s %s left) after its action. Access Layer approves exact amounts, so an action may not have used all of it. Only that contract can spend it. You can revoke it in your wallet by approving 0.",
				p.Label, watchSpenderName(spenders, p.Spender), p.Spender.Checksum(), formatBaseString(v.String(), uint8(r.tokenInfo(p.Token).decimals)), p.Label),
			"", "", "", r.at, p.Token.LowerHex(), p.Spender.LowerHex(), v.String())
	}
}

// Aave health factor thresholds with 18 decimals (plan section 4.4).
var (
	aaveWarningHF  = new(big.Int).Mul(big.NewInt(12), new(big.Int).Exp(big.NewInt(10), big.NewInt(17), nil))  // 1.2
	aaveCriticalHF = new(big.Int).Mul(big.NewInt(105), new(big.Int).Exp(big.NewInt(10), big.NewInt(16), nil)) // 1.05
	aaveRecoverHF  = new(big.Int).Exp(big.NewInt(10), big.NewInt(17), nil)                                    // +0.1
	selUserAccount = []byte{0xbf, 0x92, 0x85, 0x7c}                                                           // getUserAccountData(address)
)

// aaveHealthLevel maps a health factor to a level, with hysteresis from prev: a level only
// improves once the factor clears its threshold by 0.1.
func aaveHealthLevel(prev string, hf *big.Int) string {
	level := gmxHealthOK
	switch {
	case hf.Cmp(big.NewInt(1e18)) < 0:
		level = gmxHealthLiquidatable
	case hf.Cmp(aaveCriticalHF) < 0:
		level = gmxHealthCritical
	case hf.Cmp(aaveWarningHF) < 0:
		level = gmxHealthWarning
	}
	rank := map[string]int{gmxHealthOK: 0, gmxHealthWarning: 1, gmxHealthCritical: 2, gmxHealthLiquidatable: 3}
	if rank[level] >= rank[prev] {
		return level
	}
	if prev != gmxHealthWarning && hf.Cmp(new(big.Int).Add(aaveCriticalHF, aaveRecoverHF)) < 0 {
		return gmxHealthCritical
	}
	if hf.Cmp(new(big.Int).Add(aaveWarningHF, aaveRecoverHF)) < 0 {
		return gmxHealthWarning
	}
	return level
}

// aaveHealth follows the Aave V3 health factor of the user. With no debt there is nothing
// to liquidate and no alert.
func (r *watchPassBuilder) aaveHealth() {
	const (
		rule = "aave_health"
		key  = "aave/health"
	)
	reserves, err := lending.Reserves(core.Sepolia)
	if err != nil || len(reserves) == 0 {
		return
	}
	pool := reserves[0].Pool
	raw, err := r.src.Call(r.ctx, "eth_call", map[string]string{"to": pool.LowerHex(), "data": "0x" + fmt.Sprintf("%x", append(append([]byte{}, selUserAccount...), gmxAddrWord(r.owner)...))}, "0x"+strconv.FormatUint(r.at, 16))
	if err != nil {
		r.fail(rule, err)
		return
	}
	words, err := decodeWords(raw, 6)
	if err != nil {
		r.fail(rule, err)
		return
	}
	debt, hf := words[1], words[5]
	state, _ := r.a.store.ListWatchState(r.ctx, r.ownerKey, key)
	prev := watchLevelState(state[key])
	if debt.Sign() == 0 {
		if state[key] != "" {
			r.deleteState(key)
		}
		return
	}
	level := aaveHealthLevel(prev.Level, hf)
	next := watchLevel{Level: level, Episode: prev.Episode}
	if level == gmxHealthOK && prev.Level != "" && prev.Level != gmxHealthOK {
		next.Episode++
	}
	r.setState(key, next.encode())
	if healthRank(level) <= healthRank(prev.Level) || level == gmxHealthOK {
		return
	}
	sev := watch.Warning
	if level != gmxHealthWarning {
		sev = watch.Critical
	}
	hfUnits, _ := core.UnitsFromBigInt(hf)
	hfText := hfUnits.FormatDecimals(18)
	r.alert(rule, "aave_health", sev, pool.Checksum(),
		fmt.Sprintf("Aave V3 health factor is %s (%s). Below 1 the position can be liquidated. Repay debt or supply more collateral to raise it.", trimDecimals(hfText, 2), strings.ToUpper(level)),
		"", "", "", r.at, level, strconv.Itoa(next.Episode))
}

// lpRange raises an info alert when a Uniswap V3 position leaves its price range, so it
// earns no fees. Returning to range clears the state; the next exit alerts again.
func (r *watchPassBuilder) lpRange() {
	const rule = "lp_range"
	positions, ticks, err := r.a.watchLPPositions(r.ctx)
	if err != nil {
		r.fail(rule, err)
		return
	}
	state, err := r.a.store.ListWatchState(r.ctx, r.ownerKey, "lp/")
	if err != nil {
		r.fail(rule, err)
		return
	}
	for _, out := range evaluateLPRange(positions, ticks, state) {
		if out.Delete {
			r.deleteState(out.Key)
			continue
		}
		r.setState(out.Key, out.Value)
		if out.AlertID != "" {
			r.alert(rule, "lp_out_of_range", watch.Info, out.TokenID, out.Message, "", "", "", r.at, out.TokenID, out.AlertID)
		}
	}
}

type lpRangeResult struct {
	Key, Value, TokenID, AlertID, Message string
	Delete                                bool
}

// evaluateLPRange is the pure LP range rule. A position is in range while the pool tick is
// at or above its lower tick and below its upper tick (Uniswap V3 semantics).
func evaluateLPRange(positions []LPPositionView, ticks map[uint32]int32, state map[string]string) []lpRangeResult {
	var out []lpRangeResult
	live := map[string]bool{}
	for _, p := range positions {
		if p.Liquidity == "" || p.Liquidity == "0" {
			continue
		}
		tick, ok := ticks[p.Fee]
		if !ok {
			continue
		}
		key := "lp/" + p.TokenID
		live[key] = true
		prev := watchLevelState(state[key])
		in := tick >= p.TickLower && tick < p.TickUpper
		switch {
		case in && prev.Level == "out":
			out = append(out, lpRangeResult{Key: key, Value: watchLevel{Level: "in", Episode: prev.Episode + 1}.encode()})
		case in && prev.Level == "":
			out = append(out, lpRangeResult{Key: key, Value: watchLevel{Level: "in"}.encode()})
		case !in && prev.Level != "out":
			side := "below"
			if tick >= p.TickUpper {
				side = "above"
			}
			out = append(out, lpRangeResult{Key: key, Value: watchLevel{Level: "out", Episode: prev.Episode}.encode(), TokenID: p.TokenID,
				AlertID: strconv.Itoa(prev.Episode),
				Message: fmt.Sprintf("Uniswap V3 position %s (fee %s) is out of range: the pool price moved %s its range, so it earns no fees until the price returns.", p.TokenID, feeTierText(p.Fee), side)})
		}
	}
	keys := make([]string, 0, len(state))
	for k := range state {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if strings.HasPrefix(k, "lp/") && !live[k] {
			out = append(out, lpRangeResult{Key: k, Delete: true})
		}
	}
	return out
}

func feeTierText(fee uint32) string { return gmxPercentText(int64(fee)/100) + "%" }

// watchLPPositions lists the user's V3 positions and the current tick of each fee tier.
func (a *API) watchLPPositions(ctx context.Context) ([]LPPositionView, map[uint32]int32, error) {
	if a.watchLP != nil {
		return a.watchLP(ctx)
	}
	var all []LPPositionView
	var offset uint64
	for page := 0; page < 5; page++ {
		list, err := a.ListMyPositions(ctx, LPListRequest{Offset: offset})
		if err != nil {
			return nil, nil, err
		}
		all = append(all, list.Positions...)
		if !list.HasMore {
			break
		}
		offset += uint64(len(list.Positions))
	}
	ticks := map[uint32]int32{}
	for _, p := range all {
		if _, ok := ticks[p.Fee]; ok {
			continue
		}
		state, err := a.GetPoolState(ctx, V3PoolRequest{Fee: p.Fee})
		if err != nil {
			return nil, nil, err
		}
		ticks[p.Fee] = state.Tick
	}
	return all, ticks, nil
}

// gmxHealth follows each GMX position's liquidation health with hysteresis, alerts when it
// worsens, and alerts when a position disappears without a close the app recorded.
func (r *watchPassBuilder) gmxHealth() {
	const rule = "gmx_health"
	positions, err := r.a.watchGMXPositions(r.ctx)
	if err != nil {
		// A failed read never counts as a closed position.
		r.fail(rule, err)
		return
	}
	state, err := r.a.store.ListWatchState(r.ctx, r.ownerKey, "gmx/")
	if err != nil {
		r.fail(rule, err)
		return
	}
	orders, err := r.a.store.GMXHistory(r.ctx, r.ownerKey)
	if err != nil {
		r.fail(rule, err)
		return
	}
	for _, out := range evaluateGMXHealth(positions, state, orders, r.at) {
		switch {
		case out.Delete:
			r.deleteState(out.Key)
		default:
			r.setState(out.Key, out.Value)
		}
		if out.Kind == "gmx_position_gone" {
			out = r.confirmGMXClose(out)
		}
		if out.Kind != "" {
			r.alert(rule, out.Kind, out.Severity, out.Subject, out.Message, "", "", "", r.at, out.DedupeParts...)
		}
	}
}

type gmxHealthResult struct {
	Key, Value  string
	Prev        watchLevel // for a gone position: its last saved state
	Delete      bool
	Kind        string
	Severity    watch.Severity
	Subject     string
	Message     string
	DedupeParts []string
}

// gmxClosingKinds are app orders that reduce or close a position when executed.
var gmxClosingKinds = map[string]bool{"decrease": true, "stop_loss": true, "take_profit": true}

func gmxClosedCount(orders []store.GMXOrder, market core.Address, long bool) int {
	n := 0
	for _, o := range orders {
		if gmxClosingKinds[o.Kind] && o.Status == "executed" && o.IsLong == long && strings.EqualFold(o.Market, market.Checksum()) {
			n++
		}
	}
	return n
}

// evaluateGMXHealth is the pure GMX health rule (plan section 4.3).
func evaluateGMXHealth(positions []GMXPosition, state map[string]string, orders []store.GMXOrder, at uint64) []gmxHealthResult {
	var out []gmxHealthResult
	live := map[string]bool{}
	for _, p := range positions {
		key := "gmx/" + p.key
		live[key] = true
		prev := watchLevelState(state[key])
		next := watchLevel{Level: prev.Level, Episode: prev.Episode, Closed: gmxClosedCount(orders, p.marketAddr, p.long), Market: p.Market, Side: p.Side, MarketAddr: p.marketAddr.Checksum(), Seen: at}
		if p.Health == "" {
			out = append(out, gmxHealthResult{Key: key, Value: next.encode()})
			continue
		}
		level := gmxHealthWithHysteresis(prev.Level, p.health)
		if level == gmxHealthOK && prev.Level != "" && prev.Level != gmxHealthOK {
			next.Episode++
		}
		next.Level = level
		res := gmxHealthResult{Key: key, Value: next.encode()}
		if level != gmxHealthOK && healthRank(level) > healthRank(prev.Level) {
			res.Kind, res.Severity = "gmx_liquidation_risk", watch.Warning
			if level != gmxHealthWarning {
				res.Severity = watch.Critical
			}
			res.Subject = p.Side + " " + p.Market
			res.Message = fmt.Sprintf("GMX %s %s: mark %s USD, estimated liquidation price %s USD. %s", p.Side, p.Market, p.MarkPrice, p.LiquidationPrice, gmxHealthSentence(p.Market, p.long, p.health))
			res.DedupeParts = []string{p.key, level, strconv.Itoa(next.Episode)}
		}
		out = append(out, res)
	}
	keys := make([]string, 0, len(state))
	for k := range state {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !strings.HasPrefix(k, "gmx/") || live[k] {
			continue
		}
		prev := watchLevelState(state[k])
		res := gmxHealthResult{Key: k, Delete: true, Prev: prev}
		market, _ := core.ParseAddress(prev.MarketAddr)
		if gmxClosedCount(orders, market, strings.EqualFold(prev.Side, "Long")) <= prev.Closed {
			res.Kind, res.Severity, res.Subject = "gmx_position_gone", watch.Critical, prev.Side+" "+prev.Market
			res.Message = fmt.Sprintf("Your GMX %s %s position is gone, and Access Layer recorded no close for it. It was closed outside the app or possibly liquidated. Check GMX positions and your Arbitrum Sepolia balance.", prev.Side, prev.Market)
			res.DedupeParts = []string{strings.TrimPrefix(k, "gmx/"), "gone", strconv.Itoa(prev.Episode)}
		}
		out = append(out, res)
	}
	return out
}

// watchGMXPositions reads the user's GMX positions with liquidation estimates.
func (a *API) watchGMXPositions(ctx context.Context) ([]GMXPosition, error) {
	if a.watchGMX != nil {
		return a.watchGMX(ctx)
	}
	return a.readGMXPositions(ctx, true)
}

// watchLevel is a rule's saved state for one position.
type watchLevel struct {
	Level      string `json:"level"`
	Episode    int    `json:"episode,omitempty"`
	Closed     int    `json:"closed,omitempty"`
	Market     string `json:"market,omitempty"`
	Side       string `json:"side,omitempty"`
	MarketAddr string `json:"marketAddr,omitempty"`
	// Seen is the last block a position was read at, where a search for its close starts.
	Seen uint64 `json:"seen,omitempty"`
}

func (l watchLevel) encode() string {
	b, _ := json.Marshal(l)
	return string(b)
}

func watchLevelState(raw string) watchLevel {
	var l watchLevel
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &l)
	}
	return l
}

func healthRank(level string) int {
	return map[string]int{gmxHealthOK: 0, gmxHealthWarning: 1, gmxHealthCritical: 2, gmxHealthLiquidatable: 3}[level]
}

func decodeWords(raw json.RawMessage, n int) ([]*big.Int, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil || !strings.HasPrefix(s, "0x") {
		return nil, fmt.Errorf("malformed call result")
	}
	b, err := decodeHexString(s)
	if err != nil || len(b) < n*32 {
		return nil, fmt.Errorf("malformed call result")
	}
	out := make([]*big.Int, n)
	for i := range out {
		out[i] = new(big.Int).SetBytes(b[i*32 : (i+1)*32])
	}
	return out, nil
}

func decodeHexString(s string) ([]byte, error) {
	s = strings.TrimPrefix(s, "0x")
	out := make([]byte, len(s)/2)
	if len(s)%2 != 0 {
		return nil, fmt.Errorf("odd hex")
	}
	for i := 0; i < len(out); i++ {
		v, err := strconv.ParseUint(s[2*i:2*i+2], 16, 8)
		if err != nil {
			return nil, err
		}
		out[i] = byte(v)
	}
	return out, nil
}

func trimDecimals(s string, n int) string {
	whole, frac, ok := strings.Cut(s, ".")
	if !ok {
		return s + ".00"
	}
	frac += strings.Repeat("0", n)
	return whole + "." + frac[:n]
}

// GMX close search bounds on Arbitrum Sepolia: about four blocks a second, so a search
// covers the pass gap easily and at most a day after the app was closed.
const (
	gmxCloseChunk     = 50_000
	gmxCloseMaxChunks = 6
)

// confirmGMXClose looks up the PositionDecrease that closed a position the app did not
// close, newest block first, from the block the position was last seen. A liquidation
// order confirms a liquidation; any other order means the position was closed outside
// Access Layer. Without a matching event, or if the search fails, the alert keeps saying
// "possibly liquidated".
func (r *watchPassBuilder) confirmGMXClose(out gmxHealthResult) gmxHealthResult {
	prev := out.Prev
	parts := strings.SplitN(strings.TrimPrefix(out.Key, "gmx/"), "/", 3)
	market, errM := core.ParseAddress(prev.MarketAddr)
	if len(parts) != 3 || errM != nil {
		return out
	}
	collateral, err := core.ParseAddress(parts[1])
	if err != nil {
		return out
	}
	long := strings.EqualFold(prev.Side, "Long")
	from := prev.Seen + 1
	if prev.Seen == 0 || r.at < from {
		return out
	}
	topics := []any{gmxEventLog1, gmxPositionDecreaseTopic, watch.AddressTopic(r.owner)}
	to := r.at
	for i := 0; i < gmxCloseMaxChunks && to >= from; i++ {
		lo := from
		if to-from+1 > gmxCloseChunk {
			lo = to - gmxCloseChunk + 1
		}
		logs, err := watch.Logs(r.ctx, r.src, []core.Address{gmx.EventEmitter}, topics, lo, to)
		if err != nil {
			r.fail("gmx_health", err)
			return out
		}
		for j := len(logs) - 1; j >= 0; j-- {
			l := logs[j]
			d, ok := decodeGMXPositionDecrease(gmxEventLog{Address: l.Address, Topics: l.Topics, Data: l.Data}, r.owner, l.Block(), l.TxHash)
			if !ok || d.Market != market || d.CollateralToken != collateral || d.Long != long || d.SizeAfterUSD.Sign() != 0 {
				continue
			}
			if d.Liquidation() {
				out.Kind, out.Severity = "gmx_liquidated", watch.Critical
				out.Message = fmt.Sprintf("Your GMX %s %s position was liquidated in Arbitrum Sepolia block %d (transaction %s). This is confirmed by GMX's own event log. The remaining collateral, if any, went back to your wallet.",
					prev.Side, prev.Market, d.Block, d.TxHash)
			} else {
				out.Kind, out.Severity = "gmx_closed_outside", watch.Warning
				out.Message = fmt.Sprintf("Your GMX %s %s position was closed outside Access Layer in Arbitrum Sepolia block %d (transaction %s, GMX order type %d). It was not liquidated.",
					prev.Side, prev.Market, d.Block, d.TxHash, d.OrderType)
			}
			out.DedupeParts = []string{strings.TrimPrefix(out.Key, "gmx/"), "closed", d.TxHash}
			return out
		}
		if lo == from {
			break
		}
		to = lo - 1
	}
	return out
}

// morphoHealth follows the health factor of each Morpho Blue market of the app's set the user
// borrows in, with the same levels and hysteresis as Aave. With no debt there is nothing
// to liquidate and no alert.
func (r *watchPassBuilder) morphoHealth() {
	const rule = "morpho_health"
	block := "0x" + strconv.FormatUint(r.at, 16)
	call := func(to core.Address, data []byte, words int) ([]*big.Int, error) {
		raw, err := r.src.Call(r.ctx, "eth_call", map[string]string{"to": to.LowerHex(), "data": fmt.Sprintf("0x%x", data)}, block)
		if err != nil {
			return nil, err
		}
		return decodeWords(raw, words)
	}
	for _, m := range morpho.AllMarkets() {
		key := "morpho/health/" + m.Key
		id := m.Params.ID()
		pos, err := call(morpho.Blue, morpho.Call(morpho.SelPosition, morpho.IDWord(id), morpho.AddrWord(r.owner)), 3)
		if err != nil {
			r.fail(rule, err)
			return
		}
		state, _ := r.a.store.ListWatchState(r.ctx, r.ownerKey, key)
		prev := watchLevelState(state[key])
		if pos[1].Sign() == 0 {
			if state[key] != "" {
				r.deleteState(key)
			}
			continue
		}
		mkt, err := call(morpho.Blue, morpho.Call(morpho.SelMarket, morpho.IDWord(id)), 6)
		if err != nil {
			r.fail(rule, err)
			return
		}
		price, err := call(m.Params.Oracle, morpho.SelPrice, 1)
		if err != nil {
			r.fail(rule, err)
			return
		}
		h := morpho.PositionHealth(pos[1], pos[2], mkt[2], mkt[3], price[0], m.Params.LLTV)
		if h.Factor == nil {
			continue
		}
		level := aaveHealthLevel(prev.Level, h.Factor)
		next := watchLevel{Level: level, Episode: prev.Episode}
		if level == gmxHealthOK && prev.Level != "" && prev.Level != gmxHealthOK {
			next.Episode++
		}
		r.setState(key, next.encode())
		if healthRank(level) <= healthRank(prev.Level) || level == gmxHealthOK {
			continue
		}
		sev := watch.Warning
		if level != gmxHealthWarning {
			sev = watch.Critical
		}
		hf := trimDecimals(formatBaseString(h.Factor.String(), 18), 2)
		liq := morpho.OraclePriceUSD(h.LiquidationP, m.Collateral.Decimals, m.Loan.Decimals)
		r.alert(rule, "morpho_health", sev, morpho.Blue.Checksum(),
			fmt.Sprintf("Morpho %s health factor is %s (%s); liquidation if %s falls to %s %s. Below 1 the position can be liquidated. Repay debt or add collateral, for example `repay all on Morpho %s`.",
				m.Key, hf, strings.ToUpper(level), m.Collateral.Symbol, liq, m.Loan.Symbol, m.Key),
			"", "", "", r.at, m.Key, level, strconv.Itoa(next.Episode))
	}
}

func watchSpenderName(spenders map[core.Address]string, a core.Address) string {
	if n, ok := spenders[a]; ok {
		return n
	}
	return "unknown"
}
