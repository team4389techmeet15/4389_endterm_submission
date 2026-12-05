package app

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"sort"
	"strings"

	"accesslayer/internal/core"
	"accesslayer/internal/morpho"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
	"accesslayer/internal/xchain"
	"time"
)

// The reads of defi_read and the watcher tools (DA-84 to DA-99, Proposal DA-115). Each one
// returns typed facts with closed codes for states and outcomes. Every token amount goes
// through the result builder, so a masked mode sees [AMT_N] handles, and an on-chain ID
// that names the owner reaches the model only as a P or O ref.

// gmxRefDomain is the owner ref domain of a GMX position: its market, collateral token and side.
const gmxRefDomain = "gmx"

// baseAmount queues an amount in base units. Text that is not an integer leaves the field empty.
func baseAmount(a *amountBatch, base string, decimals uint8, symbol string, set func(string)) {
	if u, ok := new(big.Int).SetString(base, 10); ok && u.Sign() >= 0 {
		a.exact(u, decimals, symbol, set)
	}
}

// decimalAmount queues an amount given as a decimal of whole tokens. Text that is not a
// decimal leaves the field empty.
func decimalAmount(a *amountBatch, text string, decimals uint8, symbol string, set func(string)) {
	if u, err := lpDecimal(text, decimals); err == nil {
		a.exact(u, decimals, symbol, set)
	}
}

// usdCents queues a USD value with the given decimals as an amount in cents.
func usdCents(a *amountBatch, v *big.Int, decimals int, set func(string)) {
	if v == nil {
		return
	}
	cents := new(big.Int).Quo(v, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals-2)), nil))
	a.exact(cents, 2, "USD", set)
}

// fieldScreen shows the address, hash and free-text fields of one result through the
// privacy layer and keeps the first error. Codes, names and numbers need no screen, and
// amounts go through the amount batch.
type fieldScreen struct {
	s   *toolScope
	ctx context.Context
	err error
}

func (s *toolScope) fields(ctx context.Context) *fieldScreen { return &fieldScreen{s: s, ctx: ctx} }

// addr is an address as its handle. Text that is not an address is screened as text.
func (f *fieldScreen) addr(text string) string {
	addr, err := core.ParseAddress(text)
	if err != nil {
		return f.text(text)
	}
	if f.s.privacy == nil {
		if f.s.out.requiresPrivacy() {
			f.keep(screenError{errors.New("app: privacy coordinator unavailable")})
			return ""
		}
		return f.text(text)
	}
	if f.s.out == nil {
		f.keep(screenError{errors.New("app: result builder unavailable")})
		return ""
	}
	h, err := f.s.out.address(f.ctx, addr, nil)
	f.keep(err)
	return h
}

// tx is a transaction hash as its handle.
func (f *fieldScreen) tx(hash string) string {
	if hash == "" {
		return ""
	}
	if f.s.privacy == nil {
		if f.s.out.requiresPrivacy() {
			f.keep(screenError{errors.New("app: privacy coordinator unavailable")})
			return ""
		}
		return hash
	}
	if f.s.out == nil {
		f.keep(screenError{errors.New("app: result builder unavailable")})
		return ""
	}
	h, _, err := f.s.out.txHash(f.ctx, hash)
	f.keep(err)
	return h
}

// text is free text of the user's records, such as a note or a contact label.
func (f *fieldScreen) text(text string) string {
	if text == "" {
		return ""
	}
	if f.s.privacy == nil {
		if f.s.out.requiresPrivacy() {
			f.keep(screenError{errors.New("app: privacy coordinator unavailable")})
			return ""
		}
		return text
	}
	if f.s.out == nil {
		f.keep(screenError{errors.New("app: result builder unavailable")})
		return ""
	}
	safe, err := f.s.out.privateText(f.ctx, text)
	if err != nil {
		f.keep(err)
	}
	return safe
}

func (f *fieldScreen) keep(err error) {
	if f.err == nil {
		f.err = err
	}
}

// facts is the JSON of a result whose fields passed the screen.
func (f *fieldScreen) facts(v any) (json.RawMessage, error) {
	if f.err != nil {
		return nil, f.err
	}
	return json.Marshal(v)
}

// finish registers the amount handles of a result and returns its facts.
func (f *fieldScreen) finish(a *amountBatch, note *string, facts any) (json.RawMessage, error) {
	n, err := a.register(f.ctx)
	if err != nil {
		return nil, err
	}
	*note = n
	return f.facts(facts)
}

// walletOwner is the checksum address of the connected or watched wallet.
func (s *toolScope) walletOwner(ctx context.Context) (string, error) {
	if err := s.api.requireStore(); err != nil {
		return "", readFailure(err)
	}
	w, err := s.api.store.GetWalletState(ctx)
	if err != nil {
		return "", readFailure(err)
	}
	if w == nil {
		return "", readFailure(NewError("wallet_not_set", ""))
	}
	return w.Address.Checksum(), nil
}

func (s *toolScope) flashHistoryFacts(ctx context.Context) (json.RawMessage, error) {
	sc := s.fields(ctx)
	owner, err := s.walletOwner(ctx)
	if err != nil {
		return nil, err
	}
	p, err := s.api.flashProfile(ctx)
	if err != nil {
		return nil, readFailure(err)
	}
	rows, err := s.api.store.FlashHistory(ctx, owner, p.ChainID)
	if err != nil {
		return nil, readFailure(err)
	}
	type run struct {
		Kind   string `json:"kind"`
		Amount string `json:"amount,omitempty"`
		Profit string `json:"profit,omitempty"`
		Status string `json:"status"`
		Tx     string `json:"tx,omitempty"`
	}
	out := struct {
		Chain string `json:"chain"`
		Runs  []run  `json:"runs"`
		Note  string `json:"note,omitempty"`
	}{Chain: p.ChainID.Name(), Runs: []run{}}
	amounts := s.out.amounts()
	for _, r := range rows[:min(5, len(rows))] {
		out.Runs = append(out.Runs, run{Kind: r.Kind, Status: r.Status, Tx: sc.tx(r.Hash)})
		i := len(out.Runs) - 1
		if r.Kind == "deploy" {
			continue
		}
		decimals := uint8(18)
		if r.Token == "USDC" {
			decimals = 6
		}
		baseAmount(amounts, r.Amount, decimals, r.Token, func(v string) { out.Runs[i].Amount = v })
		if r.Status == "confirmed" && r.RealizedProfit != "" {
			baseAmount(amounts, r.RealizedProfit, decimals, r.Token, func(v string) { out.Runs[i].Profit = v })
		}
	}
	return sc.finish(amounts, &out.Note, out)
}

func (s *toolScope) flashStatusFacts(ctx context.Context) (json.RawMessage, error) {
	sc := s.fields(ctx)
	st, err := s.api.GetFlashStatus(ctx, struct{}{})
	if err != nil {
		return nil, readFailure(err)
	}
	return sc.facts(struct {
		Chain    string  `json:"chain"`
		Receiver string  `json:"receiver"`
		Deployed bool    `json:"deployed"`
		Valid    bool    `json:"valid"`
		Block    *uint64 `json:"block,omitempty"`
	}{st.Chain, sc.addr(st.Receiver), st.Deployed, st.Valid, s.out.block(st.Block)})
}

// flashQuoteFacts quotes the best flash arbitrage route for amount of asset, by default
// 2000 USDC from any source.
func (s *toolScope) flashQuoteFacts(ctx context.Context, asset, amount, source string) (json.RawMessage, error) {
	sc := s.fields(ctx)
	if asset == "" {
		asset = "USDC"
	}
	if amount == "" {
		amount = "2000"
	}
	if source == "" {
		source = "auto"
	}
	decimals := uint8(6)
	if asset == "WETH" {
		decimals = 18
	}
	base, err := decimalToBase(amount, decimals)
	if err != nil || base.Sign() <= 0 {
		return nil, errInvalidAmount
	}
	o, err := s.api.FindFlashArb(ctx, FlashArbRequest{Token: asset, Amount: base.String(), Source: source})
	if err != nil {
		return nil, readFailure(err)
	}
	out := struct {
		Chain      string  `json:"chain"`
		Block      *uint64 `json:"block,omitempty"`
		Profitable bool    `json:"profitable"`
		Source     string  `json:"source,omitempty"`
		BuyFee     uint32  `json:"buy_fee_tier,omitempty"`
		SellFee    uint32  `json:"sell_fee_tier,omitempty"`
		Profit     string  `json:"profit_before_gas,omitempty"`
		Note       string  `json:"note,omitempty"`
	}{Chain: o.ChainID.Name(), Block: s.out.block(o.Block), Profitable: o.Profitable}
	amounts := s.out.amounts()
	if o.Profitable {
		out.Source, out.BuyFee, out.SellFee = o.Source, o.BuyFee, o.SellFee
		baseAmount(amounts, o.NetProfit, decimals, o.Token, func(v string) { out.Profit = v })
	}
	return sc.finish(amounts, &out.Note, out)
}

func (s *toolScope) bridgeHistoryFacts(ctx context.Context) (json.RawMessage, error) {
	sc := s.fields(ctx)
	h, err := s.api.GetBridgeTransfers(ctx, struct{}{})
	if err != nil {
		return nil, readFailure(err)
	}
	type transfer struct {
		Amount      string `json:"amount"`
		Destination string `json:"destination"`
		Status      string `json:"status"`
		Tx          string `json:"tx,omitempty"`
		DestTx      string `json:"destination_tx,omitempty"`
	}
	out := struct {
		Transfers []transfer `json:"transfers"`
		Note      string     `json:"note,omitempty"`
	}{Transfers: []transfer{}}
	amounts := s.out.amounts()
	for _, r := range h.Transfers[:min(5, len(h.Transfers))] {
		destination := core.ChainID(r.DestChain).Name()
		out.Transfers = append(out.Transfers, transfer{Destination: destination, Status: r.Status, Tx: sc.tx(r.Hash), DestTx: sc.tx(r.DestHash)})
		i := len(out.Transfers) - 1
		asset, decimals := "ETH", uint8(18)
		if r.Asset == "USDC" {
			asset, decimals = "USDC", 6
		}
		baseAmount(amounts, r.Amount, decimals, asset, func(v string) { out.Transfers[i].Amount = v })
	}
	return sc.finish(amounts, &out.Note, out)
}

func (s *toolScope) destinationBalanceFacts(ctx context.Context, destination string) (json.RawMessage, error) {
	sc := s.fields(ctx)
	if err := s.api.requireStore(); err != nil {
		return nil, readFailure(err)
	}
	w, err := s.api.store.GetWalletState(ctx)
	if err != nil || w == nil {
		return nil, readFailure(NewError("wallet_not_set", ""))
	}
	chain := map[string]uint64{"Base Sepolia": xchain.BaseSepolia, "OP Sepolia": xchain.OPSepolia, "Arbitrum Sepolia": xchain.ArbitrumSepolia}[destination]
	balance, err := s.api.destinationBalance(ctx, chain, w.Address)
	if err != nil {
		return nil, readFailure(err)
	}
	out := struct {
		Destination string `json:"destination"`
		Balance     string `json:"balance"`
		Note        string `json:"note,omitempty"`
	}{Destination: destination}
	amounts := s.out.amounts()
	amounts.balance(balance, 18, "ETH", func(v string) { out.Balance = v })
	return sc.finish(amounts, &out.Note, out)
}

// gmxSide is the closed side code of a GMX order or position.
func gmxSide(long bool) string {
	if long {
		return "long"
	}
	return "short"
}

func (s *toolScope) gmxOrderFacts(ctx context.Context) (json.RawMessage, error) {
	sc := s.fields(ctx)
	owner, err := s.walletOwner(ctx)
	if err != nil {
		return nil, err
	}
	orders, err := s.api.store.GMXHistory(ctx, owner)
	if err != nil {
		return nil, readFailure(err)
	}
	type row struct {
		Market     string `json:"market"`
		Side       string `json:"side"`
		Kind       string `json:"kind"`
		Status     string `json:"status"`
		Error      string `json:"error,omitempty"`
		SizeUSD    string `json:"size_usd,omitempty"`
		Collateral string `json:"collateral,omitempty"`
		PriceLimit string `json:"price_limit_usd,omitempty"`
		Tx         string `json:"tx,omitempty"`
	}
	out := struct {
		Chain  string `json:"chain"`
		Orders []row  `json:"orders"`
		Note   string `json:"note,omitempty"`
	}{Chain: core.ChainID(xchain.ArbitrumSepolia).Name(), Orders: []row{}}
	amounts := s.out.amounts()
	for _, o := range orders[:min(5, len(orders))] {
		market := gmxMarketName(o.Market)
		out.Orders = append(out.Orders, row{Market: market, Side: gmxSide(o.IsLong), Kind: o.Kind, Status: o.Status, Error: o.ErrorCode, Tx: sc.tx(o.Hash)})
		i := len(out.Orders) - 1
		if size, ok := new(big.Int).SetString(o.SizeUSD, 10); ok {
			usdCents(amounts, size, 30, func(v string) { out.Orders[i].SizeUSD = v })
		}
		if o.Kind == "increase" {
			baseAmount(amounts, o.CollateralWei, 18, "ETH", func(v string) { out.Orders[i].Collateral = v })
		}
		if limit, ok := new(big.Int).SetString(o.AcceptablePrice, 10); ok {
			decimals := 18
			if market == "BTC" {
				decimals = 8
			}
			out.Orders[i].PriceLimit = s.out.exactOnly(gmxUSDText(limit, 30-decimals))
		}
	}
	return sc.finish(amounts, &out.Note, out)
}

// gmxPositionFacts reads the live GMX positions, each with its P ref. byRisk sorts the
// riskiest first, for the liquidation risk read. The mark price is a market price and stays
// exact; entry and liquidation prices, P&L, leverage and the distance to liquidation would
// give the position's amounts away, so they are exact only when amounts are.
func (s *toolScope) gmxPositionFacts(ctx context.Context, byRisk bool) (json.RawMessage, error) {
	sc := s.fields(ctx)
	views, err := s.api.watchGMXPositions(ctx)
	if err != nil {
		return nil, readFailure(err)
	}
	if byRisk {
		rank := map[string]int{gmxHealthLiquidatable: 0, gmxHealthCritical: 1, gmxHealthWarning: 2, gmxHealthOK: 3, "": 4}
		views = append([]GMXPosition(nil), views...)
		sort.SliceStable(views, func(i, j int) bool { return rank[views[i].Health] < rank[views[j].Health] })
	}
	type row struct {
		Position    string `json:"position"`
		Market      string `json:"market"`
		Side        string `json:"side"`
		SizeUSD     string `json:"size_usd,omitempty"`
		Collateral  string `json:"collateral,omitempty"`
		MarkPrice   string `json:"mark_price_usd,omitempty"`
		EntryPrice  string `json:"entry_price_usd,omitempty"`
		PnL         string `json:"pnl_usd,omitempty"`
		Leverage    string `json:"leverage,omitempty"`
		Liquidation string `json:"liquidation_price_usd,omitempty"`
		Health      string `json:"health,omitempty"`
		DistancePct string `json:"distance_pct,omitempty"`
	}
	out := struct {
		Chain     string `json:"chain"`
		Positions []row  `json:"positions"`
		Note      string `json:"note,omitempty"`
	}{Chain: core.ChainID(xchain.ArbitrumSepolia).Name(), Positions: []row{}}
	amounts := s.out.amounts()
	for _, p := range views {
		ref, err := s.api.store.GiveOwnerRef(ctx, s.privacy.ConversationID(), store.RefPosition, gmxRefDomain, p.key, s.api.clock().UnixMilli())
		if err != nil {
			return nil, err
		}
		out.Positions = append(out.Positions, row{
			Position: ref, Market: p.Market, Side: gmxSide(p.long), MarkPrice: p.MarkPrice, Health: p.Health,
			EntryPrice: s.out.exactOnly(p.EntryPrice), PnL: s.out.exactOnly(p.PnL), Leverage: s.out.exactOnly(p.Leverage),
			Liquidation: s.out.exactOnly(p.LiquidationPrice), DistancePct: s.out.exactOnly(p.DistancePct),
		})
		i := len(out.Positions) - 1
		usdCents(amounts, p.sizeUSD, 30, func(v string) { out.Positions[i].SizeUSD = v })
		if p.nativeCollateral {
			decimalAmount(amounts, p.Collateral, 18, "ETH", func(v string) { out.Positions[i].Collateral = v })
		}
	}
	return sc.finish(amounts, &out.Note, out)
}

func (s *toolScope) watchAlertFacts(ctx context.Context) (json.RawMessage, error) {
	sc := s.fields(ctx)
	owner, err := s.api.watchOwner(ctx)
	if err != nil {
		return nil, readFailure(err)
	}
	open, err := s.api.store.ListWatchAlerts(ctx, owner, true, 20)
	if err != nil {
		return nil, readFailure(err)
	}
	type alert struct {
		ID       int64  `json:"id"`
		Chain    string `json:"chain"`
		Rule     string `json:"rule"`
		Kind     string `json:"kind"`
		Severity string `json:"severity"`
		Holds    string `json:"holds_venue,omitempty"`
		Tx       string `json:"tx,omitempty"`
	}
	out := struct {
		Alerts []alert `json:"open_alerts"`
	}{Alerts: []alert{}}
	for _, al := range open {
		out.Alerts = append(out.Alerts, alert{al.ID, core.ChainID(al.ChainID).Name(), al.RuleID, al.Kind, al.Severity, al.HoldVenue, sc.tx(al.TxHash)})
	}
	return sc.facts(out)
}

func (s *toolScope) watchStatusFacts(ctx context.Context) (json.RawMessage, error) {
	sc := s.fields(ctx)
	view, err := s.api.GetWatchStatus(ctx, struct{}{})
	if err != nil {
		return nil, readFailure(err)
	}
	type chain struct {
		Chain     string `json:"chain"`
		State     string `json:"state"`
		Mode      string `json:"mode"`
		CheckedMs int64  `json:"checked_at_ms"`
		Failing   bool   `json:"failing,omitempty"`
	}
	out := struct {
		Running    bool     `json:"running"`
		Chains     []chain  `json:"chains"`
		OpenAlerts int      `json:"open_alerts"`
		HeldVenues []string `json:"held_venues"`
	}{Running: view.Running, Chains: []chain{}, OpenAlerts: view.OpenAlerts, HeldVenues: view.HeldVenues}
	for _, c := range view.Chains {
		out.Chains = append(out.Chains, chain{c.Name, c.State, c.Mode, c.CheckedMs, c.Error != ""})
	}
	if out.HeldVenues == nil {
		out.HeldVenues = []string{}
	}
	return sc.facts(out)
}

func (s *toolScope) watchActivityFacts(ctx context.Context) (json.RawMessage, error) {
	sc := s.fields(ctx)
	view, err := s.api.ListWatchActivity(ctx, ListWatchActivityRequest{Limit: 20})
	if err != nil {
		return nil, readFailure(err)
	}
	type row struct {
		Chain        string  `json:"chain"`
		Block        *uint64 `json:"block,omitempty"`
		Kind         string  `json:"kind"`
		Counterparty string  `json:"counterparty,omitempty"`
		Label        string  `json:"label,omitempty"`
		Token        string  `json:"token,omitempty"`
		NFT          bool    `json:"nft,omitempty"`
		Amount       string  `json:"amount,omitempty"`
		Unlimited    bool    `json:"unlimited,omitempty"`
		Failed       bool    `json:"failed,omitempty"`
		Flag         string  `json:"flag,omitempty"`
		// Unverified says the token contract is not in the chain's pinned registry, so its
		// own symbol was withheld and the row shows TOKEN with the token's address handle.
		Unverified bool   `json:"unverified_token,omitempty"`
		Tx         string `json:"tx"`
	}
	out := struct {
		Activity []row  `json:"activity"`
		Note     string `json:"note,omitempty"`
	}{Activity: []row{}}
	amounts := s.out.amounts()
	for _, x := range view.Activity {
		r := row{Chain: core.ChainID(x.ChainID).Name(), Block: s.out.block(x.Block), Kind: x.Kind, Counterparty: sc.addr(x.Counterparty), Label: sc.text(x.Label), Failed: !x.OK, Flag: x.Flag, Tx: sc.tx(x.TxHash)}
		// A token contract's own symbol() is outside text: a scam token airdropped to the
		// wallet can call itself USDC, end in "NFT", or write an instruction for the model.
		// Only the pinned registry's symbol of the exact contract reaches the model; event
		// names come from the closed allowlist.
		var symbol string
		sym := strings.TrimSpace(x.Symbol)
		switch {
		case x.Kind == "event":
			// Event kinds use the closed watchEventNames allowlist; guard unexpected values.
			ev := sym
			if !allowedWatchEventNames[ev] {
				ev = "an event"
			}
			r.Kind = "event_" + ev
		case x.Kind == "tx_sent" || x.Kind == "tx_received":
			symbol = "ETH"
		default:
			if pinned, ok := pinnedTokenSymbol(core.ChainID(x.ChainID), x.Token); ok {
				symbol = pinned
			} else if x.Kind != "approval" && x.Decimals == 0 && (sym == "NFT" || strings.HasSuffix(sym, " NFT")) {
				r.NFT = true
				symbol = "NFT"
				r.Unverified = true
				r.Token = sc.addr(x.Token)
				turn.MarkUntrustedData(ctx)
			} else {
				symbol, r.Unverified = unverifiedSymbol, true
				r.Token = sc.addr(x.Token)
				turn.MarkUntrustedData(ctx)
			}
		}
		out.Activity = append(out.Activity, r)
		i := len(out.Activity) - 1
		switch {
		case x.Kind == "event":
			// Kind already set above; no numeric amount.
		case x.Kind == "approval" && len(x.Amount) > 70:
			out.Activity[i].Unlimited = true
		default:
			baseAmount(amounts, x.Amount, uint8(x.Decimals), symbol, func(v string) { out.Activity[i].Amount = v })
		}
	}
	return sc.finish(amounts, &out.Note, out)
}

// expectationFacts lists expected payments under key: the amount expected and the amount
// received so far are amounts, and the status is open, met, overdue or cancelled.
func (s *toolScope) expectationFacts(ctx context.Context, key string, list []store.WatchExpectation) (json.RawMessage, error) {
	sc := s.fields(ctx)
	type row struct {
		ID         int64  `json:"id"`
		Chain      string `json:"chain"`
		Asset      string `json:"asset"`
		Amount     string `json:"amount,omitempty"`
		From       string `json:"from,omitempty"`
		Note       string `json:"note,omitempty"`
		Status     string `json:"status"`
		Received   string `json:"received,omitempty"`
		DeadlineMs int64  `json:"deadline_ms,omitempty"`
		MetTx      string `json:"met_tx,omitempty"`
	}
	rows := []row{}
	amounts := s.out.amounts()
	for _, e := range list {
		rows = append(rows, row{ID: e.ID, Chain: core.ChainID(e.ChainID).Name(), Asset: e.Symbol, From: sc.addr(e.Sender), Note: sc.text(e.Note), Status: e.Status, DeadlineMs: e.DeadlineMs, MetTx: sc.tx(e.MetTx)})
		i := len(rows) - 1
		if e.Amount != "" {
			// The token's decimals are known once a payment arrives; until then the
			// expected decimal keeps its own precision.
			decimals := uint8(e.Decimals)
			if _, frac, _ := strings.Cut(e.Amount, "."); decimals == 0 {
				decimals = uint8(len(frac))
			}
			decimalAmount(amounts, e.Amount, decimals, e.Symbol, func(v string) { rows[i].Amount = v })
		}
		if e.Received != "" && e.Received != "0" {
			baseAmount(amounts, e.Received, uint8(e.Decimals), e.Symbol, func(v string) { rows[i].Received = v })
		}
	}
	note, err := amounts.register(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]any{key: rows}
	if key == "expectation" && len(rows) == 1 {
		out[key] = rows[0]
	}
	if note != "" {
		out["note"] = note
	}
	return sc.facts(out)
}

func (s *toolScope) liquidityHistoryFacts(ctx context.Context) (json.RawMessage, error) {
	sc := s.fields(ctx)
	owner, err := s.walletOwner(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.api.store.LPActions(ctx, owner, false)
	if err != nil {
		return nil, readFailure(err)
	}
	type action struct {
		Position string `json:"position,omitempty"`
		Kind     string `json:"kind"`
		Status   string `json:"status"`
		Error    string `json:"error,omitempty"`
		Tx       string `json:"tx,omitempty"`
	}
	out := struct {
		Actions []action `json:"actions"`
	}{Actions: []action{}}
	for _, r := range rows[:min(5, len(rows))] {
		a := action{Kind: r.Kind, Status: r.Status, Error: r.ErrorCode, Tx: sc.tx(r.Hash)}
		if r.TokenID != "" {
			if a.Position, err = s.api.store.GiveOwnerRef(ctx, s.privacy.ConversationID(), store.RefPosition, lpRefDomain, r.TokenID, s.api.clock().UnixMilli()); err != nil {
				return nil, err
			}
		}
		out.Actions = append(out.Actions, a)
	}
	return sc.facts(out)
}

// lpFee is the V3 fee of a fee tier in percent, such as 500 for "0.05".
func lpFee(tier string) uint32 {
	fee, _ := decimalToBase(tier, 4)
	if fee == nil || fee.BitLen() > 24 {
		return 0
	}
	return uint32(fee.Uint64())
}

func (s *toolScope) poolStateFacts(ctx context.Context, tier string) (json.RawMessage, error) {
	sc := s.fields(ctx)
	p, err := s.api.GetPoolState(ctx, V3PoolRequest{Fee: lpFee(tier)})
	if err != nil {
		return nil, readFailure(err)
	}
	out := struct {
		FeeTier   string  `json:"fee_tier"`
		Price     string  `json:"price_usdc_per_weth"`
		Tick      int32   `json:"tick"`
		Liquidity string  `json:"active_liquidity"`
		WETH      string  `json:"weth"`
		USDC      string  `json:"usdc"`
		Block     *uint64 `json:"block,omitempty"`
		Note      string  `json:"note,omitempty"`
	}{FeeTier: tier, Price: p.Price, Tick: p.Tick, Liquidity: p.Liquidity, Block: s.out.block(p.Block)}
	amounts := s.out.amounts()
	decimalAmount(amounts, p.WETH, 18, "WETH", func(v string) { out.WETH = v })
	decimalAmount(amounts, p.USDC, 6, "USDC", func(v string) { out.USDC = v })
	return sc.finish(amounts, &out.Note, out)
}

func (s *toolScope) poolQuoteFacts(ctx context.Context, tier, asset, amount string) (json.RawMessage, error) {
	sc := s.fields(ctx)
	assetOut, decimals := "USDC", uint8(6)
	if asset == "USDC" {
		assetOut, decimals = "WETH", 18
	}
	q, err := s.api.GetQuote(ctx, V3QuoteRequest{Fee: lpFee(tier), AssetIn: asset, AssetOut: assetOut, AmountIn: amount})
	if err != nil {
		return nil, readFailure(err)
	}
	out := struct {
		FeeTier   string  `json:"fee_tier"`
		AssetIn   string  `json:"asset_in"`
		AmountOut string  `json:"amount_out"`
		Block     *uint64 `json:"block,omitempty"`
		Note      string  `json:"note,omitempty"`
	}{FeeTier: tier, AssetIn: asset, Block: s.out.block(q.Block)}
	amounts := s.out.amounts()
	decimalAmount(amounts, q.AmountOut, decimals, q.AssetOut, func(v string) { out.AmountOut = v })
	return sc.finish(amounts, &out.Note, out)
}

// morphoFacts reads Morpho at one block for what: vaults, markets, positions or my_vaults.
// Rates, fees and the oracle price are public market values and stay exact.
func (s *toolScope) morphoFacts(ctx context.Context, what string) (json.RawMessage, error) {
	sc := s.fields(ctx)
	view, err := s.api.GetMorpho(ctx, struct{}{})
	if err != nil {
		return nil, readFailure(err)
	}
	amounts := s.out.amounts()
	type allocation struct {
		Market      string `json:"market"`
		Cap         string `json:"cap"`
		Supplied    string `json:"supplied"`
		InQueue     bool   `json:"in_queue"`
		PendingCap  string `json:"pending_cap,omitempty"`
		PendingAtMs int64  `json:"pending_at_ms,omitempty"`
	}
	type vault struct {
		Key          string       `json:"key"`
		Name         string       `json:"name"`
		Version      int          `json:"version"`
		Own          bool         `json:"own,omitempty"`
		Address      string       `json:"address,omitempty"`
		Asset        string       `json:"asset"`
		Total        string       `json:"total_deposits,omitempty"`
		APYPct       string       `json:"apy_pct,omitempty"`
		FeePct       string       `json:"fee_pct"`
		Markets      int          `json:"markets,omitempty"`
		TimelockSec  uint64       `json:"timelock_s"`
		Held         string       `json:"held,omitempty"`
		Withdrawable string       `json:"withdrawable,omitempty"`
		Allocations  []allocation `json:"allocations,omitempty"`
	}
	type market struct {
		Key            string `json:"key"`
		Name           string `json:"name,omitempty"`
		Loan           string `json:"loan_asset"`
		Collateral     string `json:"collateral_asset"`
		TotalSupplied  string `json:"total_supplied,omitempty"`
		TotalBorrowed  string `json:"total_borrowed,omitempty"`
		Available      string `json:"available,omitempty"`
		UtilizationPct string `json:"utilization_pct,omitempty"`
		SupplyAPYPct   string `json:"supply_apy_pct"`
		BorrowAPYPct   string `json:"borrow_apy_pct"`
		LLTVPct        string `json:"lltv_pct,omitempty"`
		OraclePrice    string `json:"oracle_price,omitempty"`
		Lent           string `json:"lent,omitempty"`
		Posted         string `json:"collateral,omitempty"`
		Borrowed       string `json:"borrowed,omitempty"`
		HealthFactor   string `json:"health_factor,omitempty"`
		Liquidation    string `json:"liquidation_price,omitempty"`
		CanBorrow      string `json:"can_borrow_more,omitempty"`
	}
	out := struct {
		Block     *uint64  `json:"block,omitempty"`
		Vaults    []vault  `json:"vaults,omitempty"`
		Markets   []market `json:"markets,omitempty"`
		Creatable []string `json:"creatable_markets,omitempty"`
		Note      string   `json:"note,omitempty"`
	}{Block: s.out.block(view.Block)}
	loanDec := map[string]uint8{}
	for _, m := range view.Markets {
		loanDec[m.Key] = m.loanDec
	}
	for _, v := range view.Vaults {
		held := v.Shares != "" && v.Shares != "0"
		switch {
		case what == "my_vaults" && !v.Own, what == "positions" && !held:
			continue
		}
		out.Vaults = append(out.Vaults, vault{Key: v.Key, Name: sc.text(v.Name), Version: v.Version, Own: v.Own, Asset: v.Asset, FeePct: v.FeePct, TimelockSec: v.TimelockSec})
		i := len(out.Vaults) - 1
		if what != "positions" {
			out.Vaults[i].APYPct, out.Vaults[i].Markets = v.APYPct, v.Markets
			decimalAmount(amounts, v.TotalAssets, v.dec, v.Asset, func(x string) { out.Vaults[i].Total = x })
		}
		if held {
			decimalAmount(amounts, v.Value, v.dec, v.Asset, func(x string) { out.Vaults[i].Held = x })
			decimalAmount(amounts, v.CanWithdraw, v.dec, v.Asset, func(x string) { out.Vaults[i].Withdrawable = x })
		}
		if what != "my_vaults" {
			continue
		}
		out.Vaults[i].Address = sc.addr(v.Address)
		for _, al := range v.Allocations {
			out.Vaults[i].Allocations = append(out.Vaults[i].Allocations, allocation{Market: al.Market, InQueue: al.InQueue, PendingAtMs: int64(al.PendingAtSec) * 1000})
			j, dec := len(out.Vaults[i].Allocations)-1, loanDec[al.Market]
			decimalAmount(amounts, al.Cap, dec, v.Asset, func(x string) { out.Vaults[i].Allocations[j].Cap = x })
			decimalAmount(amounts, al.Supplied, dec, v.Asset, func(x string) { out.Vaults[i].Allocations[j].Supplied = x })
			if al.PendingCap != "" {
				decimalAmount(amounts, al.PendingCap, dec, v.Asset, func(x string) { out.Vaults[i].Allocations[j].PendingCap = x })
			}
		}
	}
	for _, m := range view.Markets {
		position := !isZeroDecimal(m.Supplied) || !isZeroDecimal(m.Borrowed) || !isZeroDecimal(m.Collateral)
		switch {
		case what == "vaults" || what == "my_vaults", what == "positions" && !position:
			continue
		}
		out.Markets = append(out.Markets, market{Key: m.Key, Loan: m.LoanAsset, Collateral: m.CollateralAsset, SupplyAPYPct: m.SupplyAPYPct, BorrowAPYPct: m.BorrowAPYPct})
		i := len(out.Markets) - 1
		if what == "markets" {
			r := &out.Markets[i]
			r.Name, r.UtilizationPct, r.LLTVPct, r.OraclePrice = m.Name, m.UtilizationPct, m.LLTVPct, m.OraclePrice
			decimalAmount(amounts, m.SupplyAssets, m.loanDec, m.LoanAsset, func(x string) { out.Markets[i].TotalSupplied = x })
			decimalAmount(amounts, m.BorrowAssets, m.loanDec, m.LoanAsset, func(x string) { out.Markets[i].TotalBorrowed = x })
			decimalAmount(amounts, m.Liquidity, m.loanDec, m.LoanAsset, func(x string) { out.Markets[i].Available = x })
			continue
		}
		decimalAmount(amounts, m.Supplied, m.loanDec, m.LoanAsset, func(x string) { out.Markets[i].Lent = x })
		decimalAmount(amounts, m.Collateral, m.collDec, m.CollateralAsset, func(x string) { out.Markets[i].Posted = x })
		decimalAmount(amounts, m.Borrowed, m.loanDec, m.LoanAsset, func(x string) { out.Markets[i].Borrowed = x })
		decimalAmount(amounts, m.MaxBorrowExtra, m.loanDec, m.LoanAsset, func(x string) { out.Markets[i].CanBorrow = x })
		if hf, err := lpDecimal(m.HealthFactor, 18); err == nil && m.HealthFactor != "" {
			out.Markets[i].HealthFactor = s.out.healthFactorWad(hf)
			out.Markets[i].Liquidation = s.out.exactOnly(m.LiquidationAt)
		}
	}
	if what == "markets" {
		out.Creatable = view.Creatable
	}
	return sc.finish(amounts, &out.Note, out)
}

func (s *toolScope) morphoHistoryFacts(ctx context.Context) (json.RawMessage, error) {
	sc := s.fields(ctx)
	owner, err := s.api.watchOwner(ctx)
	if err != nil {
		return nil, readFailure(err)
	}
	rows, err := s.api.store.MorphoActions(ctx, owner, false)
	if err != nil {
		return nil, readFailure(err)
	}
	type action struct {
		Action string `json:"action"`
		Target string `json:"target"`
		Amount string `json:"amount,omitempty"`
		FeePct string `json:"fee_pct,omitempty"`
		Status string `json:"status"`
		Tx     string `json:"tx,omitempty"`
	}
	out := struct {
		Actions []action `json:"actions"`
		Note    string   `json:"note,omitempty"`
	}{Actions: []action{}}
	amounts := s.out.amounts()
	for _, r := range rows[:min(10, len(rows))] {
		out.Actions = append(out.Actions, action{Action: r.Action, Target: r.TargetKey, Status: r.Status, Tx: sc.tx(r.Hash)})
		i := len(out.Actions) - 1
		decimals := uint8(6)
		if tok, ok := morpho.TokenBySymbol(r.Asset); ok {
			decimals = tok.Decimals
		} else if strings.HasPrefix(r.Action, "collateral_") {
			decimals = 18
		}
		switch r.Action {
		case "create_market", "create_vault", "vault_accept_cap", "vault_rename":
		case "vault_fee":
			out.Actions[i].FeePct = r.Amount
		case "vault_cap":
			decimalAmount(amounts, r.Amount, decimals, r.Asset, func(v string) { out.Actions[i].Amount = v })
		default:
			if r.Amount == "all" {
				out.Actions[i].Amount = "all"
				continue
			}
			baseAmount(amounts, r.Amount, decimals, r.Asset, func(v string) { out.Actions[i].Amount = v })
		}
	}
	return sc.finish(amounts, &out.Note, out)
}

func (s *toolScope) morphoLiquidationFacts(ctx context.Context) (json.RawMessage, error) {
	sc := s.fields(ctx)
	list, err := s.api.GetMorphoLiquidations(ctx, struct{}{})
	if err != nil {
		return nil, readFailure(err)
	}
	type borrower struct {
		Borrower     string `json:"borrower"`
		Market       string `json:"market"`
		Borrowed     string `json:"borrowed"`
		Collateral   string `json:"collateral"`
		HealthFactor string `json:"health_factor"`
		Liquidatable bool   `json:"liquidatable"`
	}
	out := struct {
		ScannedBlocks int        `json:"scanned_blocks"`
		Borrowers     []borrower `json:"borrowers"`
		Note          string     `json:"note,omitempty"`
	}{ScannedBlocks: morphoScanBlocks, Borrowers: []borrower{}}
	amounts := s.out.amounts()
	for _, c := range list[:min(15, len(list))] {
		out.Borrowers = append(out.Borrowers, borrower{Borrower: sc.addr(c.Borrower), Market: c.Market, Liquidatable: c.Liquidatable})
		i := len(out.Borrowers) - 1
		if c.factor != nil {
			out.Borrowers[i].HealthFactor = s.out.healthFactorWad(c.factor)
		}
		decimalAmount(amounts, c.Borrowed, c.loanDec, c.loanSymbol, func(v string) { out.Borrowers[i].Borrowed = v })
		decimalAmount(amounts, c.Collateral, c.collDec, c.collSymbol, func(v string) { out.Borrowers[i].Collateral = v })
	}
	return sc.finish(amounts, &out.Note, out)
}

// ethPriceFacts reads the active network's pinned Chainlink ETH/USD feed at a header-verified
// canonical block and returns the public USD price per ETH (or price_unavailable when the
// network has no configured feed, such as plain local Anvil).
func (s *toolScope) ethPriceFacts(ctx context.Context) (json.RawMessage, error) {
	if s.rpcProfile.ChainID == 0 {
		return nil, failPriceUnavailable
	}
	q, err := s.readUSDQuote(ctx, s.rpcProfile)
	if err != nil {
		return nil, err
	}
	rate := q.Answer.String()
	if units, err := core.UnitsFromBigInt(q.Answer); err == nil {
		rate = units.FormatDecimals(q.Decimals)
	}
	return json.Marshal(struct {
		Asset       string `json:"asset"`
		PriceUSD    string `json:"price_usd"`
		Description string `json:"description"`
		Source      string `json:"source"`
		Block       uint64 `json:"block"`
		UpdatedAt   string `json:"updated_at"`
	}{
		Asset:       usdFeedAsset,
		PriceUSD:    rate,
		Description: q.Description,
		Source:      "chainlink_feed",
		Block:       q.Block.Number,
		UpdatedAt:   q.UpdatedAt.UTC().Format(time.RFC3339),
	})
}
