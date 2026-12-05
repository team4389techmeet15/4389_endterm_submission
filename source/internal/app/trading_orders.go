package app

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/store"
	"accesslayer/internal/trade/order"
	"accesslayer/internal/trade/price"
	"accesslayer/internal/trade/venue"
)

// Trading orders (DA-84).
// Orders are local. Creating one signs nothing: in Mode A ("wallet") the
// browser wallet approves every fill.

const (
	// twapWindowS is the time-weighted price window for triggers.
	twapWindowS = 600
	// maxOrderLifetime bounds how far ahead an order may expire.
	maxOrderLifetime = 30 * 24 * time.Hour
)

type CreateOrderRequest struct {
	Kind       string `json:"kind"`
	AssetIn    string `json:"assetIn"`
	AssetOut   string `json:"assetOut"`
	AmountIn   string `json:"amountIn"` // whole tokens, plain decimal, per fill
	PriceBase  string `json:"priceBase"`
	PriceQuote string `json:"priceQuote"`
	Op         string `json:"op"`
	Price      string `json:"price"`
	Floor      string `json:"floor"`
	PeriodS    int64  `json:"periodS"`
	Fills      int64  `json:"fills"`
	ExpiresInS int64  `json:"expiresInS"`
	// SlippageBps is how far below the live quote the user lets a fill fall.
	// Zero uses the app default of 50 (0.5%); above 500 is refused.
	SlippageBps int64 `json:"slippageBps"`
}

type orderView struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	AssetIn     string `json:"assetIn"`
	AssetOut    string `json:"assetOut"`
	AmountIn    string `json:"amountIn"` // base units
	DecimalsIn  uint8  `json:"decimalsIn"`
	PriceBase   string `json:"priceBase"`
	PriceQuote  string `json:"priceQuote"`
	Op          string `json:"op"`
	Price       string `json:"price"`
	Floor       string `json:"floor"`
	SlippageBps int64  `json:"slippageBps"`
	PeriodS     int64  `json:"periodS"`
	FillsTotal  int64  `json:"fillsTotal"`
	FillsDone   int64  `json:"fillsDone"`
	NextAtMs    int64  `json:"nextAtMs"`
	ExpiresAtMs int64  `json:"expiresAtMs"`
	State       string `json:"state"`
	Reason      string `json:"reason"`
	OCOGroup    string `json:"ocoGroup,omitempty"`
	UpdatedAtMs int64  `json:"updatedAtMs"`
}

type CreateOrderResponse struct {
	Order orderView `json:"order"`
}

type ListOrdersRequest struct{}

type ListOrdersResponse struct {
	Orders []orderView `json:"orders"`
}

type OrderIDRequest struct {
	ID string `json:"id"`
}

type CancelOrderResponse struct {
	Order orderView `json:"order"`
}

// CreateOrder validates and stores an armed order for the current wallet on the active chain.
func (a *API) CreateOrder(ctx context.Context, req CreateOrderRequest) (CreateOrderResponse, error) {
	owner, profile, err := a.tradeScope(ctx)
	if err != nil {
		return CreateOrderResponse{}, err
	}
	reg, err := registry.Load(profile.ChainID)
	if err != nil {
		return CreateOrderResponse{}, err
	}
	now := a.clock()
	spec, err := specFromRequest(reg, req, now)
	if err != nil {
		return CreateOrderResponse{}, err
	}
	if err := a.requirePrompter(); err != nil {
		return CreateOrderResponse{}, err
	}
	yes, err := a.prompter.Confirm(ctx, ConfirmRequest{
		Title:        "Create order?",
		Message:      describeSpec(spec, reg),
		Detail:       "The app watches the price while it is open. Your browser wallet asks you to approve each fill.",
		ConfirmLabel: "Create order", CancelLabel: "Cancel",
	})
	if err != nil || !yes {
		return CreateOrderResponse{}, NewError("order_declined", "The order was not created.")
	}
	id, err := newOpaqueID("ord_")
	if err != nil {
		return CreateOrderResponse{}, err
	}
	o := store.TradeOrder{
		ID: id, ChainID: profile.ChainID, Owner: owner, Kind: string(spec.Kind),
		AssetIn: spec.AssetIn, AssetOut: spec.AssetOut, AmountIn: spec.AmountIn.String(),
		PriceBase: spec.PriceBase, PriceQuote: spec.PriceQuote, PriceOp: string(spec.Op),
		Price: ratText(spec.Price), FloorPrice: ratText(spec.Floor), SlippageBps: spec.SlippageBps, PeriodS: spec.PeriodS,
		FillsTotal: spec.FillsTotal, ExpiresAtMs: spec.ExpiresAtMs, Mode: "wallet",
		State: string(order.Armed), Revision: 1, CreatedAtMs: now.UnixMilli(), UpdatedAtMs: now.UnixMilli(),
	}
	if spec.Kind == order.KindDCA {
		o.NextAtMs = now.UnixMilli()
	}
	if err := a.store.CreateTradeOrder(ctx, o); err != nil {
		return CreateOrderResponse{}, err
	}
	a.notifyOrders()
	return CreateOrderResponse{toOrderView(o, reg)}, nil
}

type CreateBracketRequest struct {
	AssetIn  string `json:"assetIn"`
	AssetOut string `json:"assetOut"`
	AmountIn string `json:"amountIn"`
	// Prices are PriceQuote per PriceBase, where the pair is the two assets.
	PriceBase  string `json:"priceBase"`
	PriceQuote string `json:"priceQuote"`
	Stop       string `json:"stop"`       // stop-loss trigger
	StopFloor  string `json:"stopFloor"`  // worst acceptable stop fill price
	TakeProfit string `json:"takeProfit"` // take-profit trigger and limit
	ExpiresInS int64  `json:"expiresInS"`
	// SlippageBps applies to both legs; zero uses the app default.
	SlippageBps int64 `json:"slippageBps"`
}

type CreateBracketResponse struct {
	StopLoss   orderView `json:"stopLoss"`
	TakeProfit orderView `json:"takeProfit"`
}

// CreateBracket stores a stop-loss and a take-profit that sell the same amount
// as one one-cancels-other pair. The price
// direction of each leg follows from which asset is sold.
func (a *API) CreateBracket(ctx context.Context, req CreateBracketRequest) (CreateBracketResponse, error) {
	owner, profile, err := a.tradeScope(ctx)
	if err != nil {
		return CreateBracketResponse{}, err
	}
	reg, err := registry.Load(profile.ChainID)
	if err != nil {
		return CreateBracketResponse{}, err
	}
	now := a.clock()
	// Selling the price base: a falling price hurts (stop at or below), a rising
	// price is the target. Selling the quote asset: the reverse.
	down, up := string(order.OpLTE), string(order.OpGTE)
	if strings.TrimSpace(req.PriceBase) != strings.TrimSpace(req.AssetIn) {
		down, up = up, down
	}
	base := CreateOrderRequest{AssetIn: req.AssetIn, AssetOut: req.AssetOut, AmountIn: req.AmountIn,
		PriceBase: req.PriceBase, PriceQuote: req.PriceQuote, ExpiresInS: req.ExpiresInS, SlippageBps: req.SlippageBps}
	stopReq := base
	stopReq.Kind, stopReq.Op, stopReq.Price, stopReq.Floor = string(order.KindStopLoss), down, req.Stop, req.StopFloor
	tpReq := base
	tpReq.Kind, tpReq.Op, tpReq.Price = string(order.KindTakeProfit), up, req.TakeProfit
	stop, err := specFromRequest(reg, stopReq, now)
	if err != nil {
		return CreateBracketResponse{}, err
	}
	tp, err := specFromRequest(reg, tpReq, now)
	if err != nil {
		return CreateBracketResponse{}, err
	}
	// The take-profit must be better than the stop for the seller.
	if !stop.Met(stop.Price) || tp.Met(stop.Price) {
		return CreateBracketResponse{}, NewError("invalid_order", "The take-profit price must be better than the stop.")
	}
	if err := a.requirePrompter(); err != nil {
		return CreateBracketResponse{}, err
	}
	yes, err := a.prompter.Confirm(ctx, ConfirmRequest{
		Title:        "Create stop-loss and take-profit?",
		Message:      describeSpec(stop, reg) + "\n" + describeSpec(tp, reg) + "\nWhen one fills, the other is cancelled.",
		Detail:       "The app watches the price while it is open. Your browser wallet asks you to approve each fill.",
		ConfirmLabel: "Create orders", CancelLabel: "Cancel",
	})
	if err != nil || !yes {
		return CreateBracketResponse{}, NewError("order_declined", "The orders were not created.")
	}
	group, err := newOpaqueID("oco_")
	if err != nil {
		return CreateBracketResponse{}, err
	}
	var out [2]store.TradeOrder
	for i, spec := range []order.Spec{stop, tp} {
		id, err := newOpaqueID("ord_")
		if err != nil {
			return CreateBracketResponse{}, err
		}
		out[i] = store.TradeOrder{
			ID: id, ChainID: profile.ChainID, Owner: owner, Kind: string(spec.Kind),
			AssetIn: spec.AssetIn, AssetOut: spec.AssetOut, AmountIn: spec.AmountIn.String(),
			PriceBase: spec.PriceBase, PriceQuote: spec.PriceQuote, PriceOp: string(spec.Op),
			Price: ratText(spec.Price), FloorPrice: ratText(spec.Floor), SlippageBps: spec.SlippageBps, FillsTotal: 1, ExpiresAtMs: spec.ExpiresAtMs,
			Mode: "wallet", OCOGroup: group, State: string(order.Armed), Revision: 1,
			CreatedAtMs: now.UnixMilli(), UpdatedAtMs: now.UnixMilli(),
		}
		if err := a.store.CreateTradeOrder(ctx, out[i]); err != nil {
			return CreateBracketResponse{}, err
		}
	}
	a.notifyOrders()
	return CreateBracketResponse{toOrderView(out[0], reg), toOrderView(out[1], reg)}, nil
}

// ListOrders returns the current wallet's orders on the active chain, newest first.
func (a *API) ListOrders(ctx context.Context, _ ListOrdersRequest) (ListOrdersResponse, error) {
	owner, profile, err := a.tradeScope(ctx)
	if err != nil {
		return ListOrdersResponse{}, err
	}
	reg, err := registry.Load(profile.ChainID)
	if err != nil {
		return ListOrdersResponse{}, err
	}
	rows, err := a.store.ListTradeOrders(ctx, profile.ChainID, owner, false)
	if err != nil {
		return ListOrdersResponse{}, err
	}
	out := ListOrdersResponse{Orders: []orderView{}}
	for _, o := range rows {
		out.Orders = append(out.Orders, toOrderView(o, reg))
	}
	return out, nil
}

// CancelOrder stops an order that has not started filling.
func (a *API) CancelOrder(ctx context.Context, req OrderIDRequest) (CancelOrderResponse, error) {
	owner, profile, err := a.tradeScope(ctx)
	if err != nil {
		return CancelOrderResponse{}, err
	}
	o, err := a.store.GetTradeOrder(ctx, strings.TrimSpace(req.ID))
	if err != nil || o.Owner != owner || o.ChainID != profile.ChainID {
		return CancelOrderResponse{}, NewError("not_found", "Order not found.")
	}
	if !order.CanMove(order.State(o.State), order.Cancelled) {
		return CancelOrderResponse{}, NewError("order_not_cancellable", "This order can no longer be cancelled.")
	}
	next := o
	next.State, next.Reason, next.UpdatedAtMs = string(order.Cancelled), "user_cancelled", a.clock().UnixMilli()
	updated, err := a.store.UpdateTradeOrder(ctx, next, o.Revision)
	if errors.Is(err, store.ErrStaleOrder) {
		return CancelOrderResponse{}, NewError("order_changed", "The order changed. Refresh and try again.")
	}
	if err != nil {
		return CancelOrderResponse{}, err
	}
	reg, _ := registry.Load(profile.ChainID)
	a.notifyOrders()
	return CancelOrderResponse{toOrderView(updated, reg)}, nil
}

// tradeScope returns the wallet owner and the active RPC profile, which must
// be on a chain with a trading venue.
func (a *API) tradeScope(ctx context.Context) (core.Address, store.RPCProfile, error) {
	if err := a.requireStore(); err != nil {
		return core.Address{}, store.RPCProfile{}, err
	}
	ws, err := a.store.GetWalletState(ctx)
	if err != nil {
		return core.Address{}, store.RPCProfile{}, err
	}
	if ws == nil {
		return core.Address{}, store.RPCProfile{}, NewError("wallet_not_set", "Connect or watch an account first.")
	}
	_, profile, err := a.activeChainProfile(ctx, 0)
	if err != nil {
		return core.Address{}, store.RPCProfile{}, err
	}
	reg, err := registry.Load(profile.ChainID)
	if err != nil {
		return core.Address{}, store.RPCProfile{}, err
	}
	if _, ok := reg.V3TradeVenue(); !ok {
		return core.Address{}, store.RPCProfile{}, NewError("trading_unavailable", "Trading is available on Sepolia only.")
	}
	return ws.Address, profile, nil
}

func (a *API) notifyOrders() {
	if a.notifier != nil {
		a.notifier.Notify(Notice{Kind: "trade.orders", Payload: struct{}{}})
	}
}

// tradeAsset is an order asset resolved against the registry and venue.
type tradeAsset struct {
	Symbol   string
	Decimals uint8
	Native   bool
	Token    core.Address // WETH9 for ETH
}

func resolveTradeAsset(reg registry.Registry, v registry.V3TradeVenue, symbol string) (tradeAsset, error) {
	tok, ok := reg.BySymbol(symbol)
	if !ok {
		return tradeAsset{}, NewError("asset_unknown", "That asset is not available on this network.")
	}
	if tok.IsNative() {
		return tradeAsset{Symbol: tok.Symbol, Decimals: tok.Decimals, Native: true, Token: v.WETH9}, nil
	}
	return tradeAsset{Symbol: tok.Symbol, Decimals: tok.Decimals, Token: tok.Address}, nil
}

func specFromRequest(reg registry.Registry, req CreateOrderRequest, now time.Time) (order.Spec, error) {
	v, _ := reg.V3TradeVenue()
	in, err := resolveTradeAsset(reg, v, strings.TrimSpace(req.AssetIn))
	if err != nil {
		return order.Spec{}, err
	}
	out, err := resolveTradeAsset(reg, v, strings.TrimSpace(req.AssetOut))
	if err != nil {
		return order.Spec{}, err
	}
	if len(v.PoolsFor(in.Token, out.Token)) == 0 {
		return order.Spec{}, NewError("pair_unavailable", "No pool trades this pair on this network.")
	}
	amount, err := decimalToBase(strings.TrimSpace(req.AmountIn), in.Decimals)
	if err != nil {
		return order.Spec{}, NewError("invalid_amount", "Enter the amount as a plain decimal within the asset's precision.")
	}
	if req.ExpiresInS <= 0 || time.Duration(req.ExpiresInS)*time.Second > maxOrderLifetime {
		return order.Spec{}, NewError("invalid_expiry", "Choose an expiry within 30 days.")
	}
	slippage := req.SlippageBps
	if slippage == 0 {
		slippage = defaultSlippageBps
	}
	if slippage < 1 || slippage > maxSlippageBps {
		return order.Spec{}, NewError("invalid_slippage", "Choose slippage from 0.01% to 5%.")
	}
	spec := order.Spec{
		Kind: order.Kind(req.Kind), AssetIn: in.Symbol, AssetOut: out.Symbol, DecIn: in.Decimals, DecOut: out.Decimals,
		AmountIn: amount, PriceBase: strings.TrimSpace(req.PriceBase), PriceQuote: strings.TrimSpace(req.PriceQuote),
		Op: order.Op(req.Op), SlippageBps: slippage, PeriodS: req.PeriodS, FillsTotal: req.Fills,
		ExpiresAtMs: now.Add(time.Duration(req.ExpiresInS) * time.Second).UnixMilli(),
	}
	if spec.FillsTotal == 0 && spec.Kind != order.KindDCA {
		spec.FillsTotal = 1
	}
	if p := strings.TrimSpace(req.Price); p != "" {
		if spec.Price, err = price.ParseDecimal(p); err != nil {
			return order.Spec{}, NewError("invalid_price", "Enter the price as a plain positive decimal.")
		}
	}
	if f := strings.TrimSpace(req.Floor); f != "" {
		if spec.Floor, err = price.ParseDecimal(f); err != nil {
			return order.Spec{}, NewError("invalid_price", "Enter the worst price as a plain positive decimal.")
		}
	}
	if err := spec.Validate(now.UnixMilli()); err != nil {
		return order.Spec{}, NewError("invalid_order", strings.TrimPrefix(err.Error(), "order: invalid order: "))
	}
	return spec, nil
}

// specFromStored rebuilds an order spec from a stored row.
func specFromStored(reg registry.Registry, o store.TradeOrder) (order.Spec, error) {
	in, ok1 := reg.BySymbol(o.AssetIn)
	out, ok2 := reg.BySymbol(o.AssetOut)
	amount, ok3 := new(big.Int).SetString(o.AmountIn, 10)
	if !ok1 || !ok2 || !ok3 {
		return order.Spec{}, fmt.Errorf("app: stored order %s is malformed", o.ID)
	}
	s := order.Spec{
		Kind: order.Kind(o.Kind), AssetIn: o.AssetIn, AssetOut: o.AssetOut, DecIn: in.Decimals, DecOut: out.Decimals,
		AmountIn: amount, PriceBase: o.PriceBase, PriceQuote: o.PriceQuote, Op: order.Op(o.PriceOp),
		SlippageBps: o.SlippageBps, PeriodS: o.PeriodS, FillsTotal: o.FillsTotal, ExpiresAtMs: o.ExpiresAtMs,
	}
	var err error
	if o.Price != "" {
		if s.Price, err = price.ParseDecimal(o.Price); err != nil {
			return order.Spec{}, err
		}
	}
	if o.FloorPrice != "" {
		if s.Floor, err = price.ParseDecimal(o.FloorPrice); err != nil {
			return order.Spec{}, err
		}
	}
	return s, nil
}

// decimalToBase converts a plain decimal of whole tokens to base units, refusing
// more fractional digits than the asset has.
func decimalToBase(s string, dec uint8) (*big.Int, error) {
	r, err := price.ParseDecimal(s)
	if err != nil {
		return nil, err
	}
	r.Mul(r, new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(dec)), nil)))
	if !r.IsInt() {
		return nil, errors.New("app: too many decimals")
	}
	return new(big.Int).Set(r.Num()), nil
}

func ratText(r *big.Rat) string {
	if r == nil {
		return ""
	}
	// Prices come from ParseDecimal, so they have a finite decimal form.
	s := r.FloatString(36)
	s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	return s
}

func describeSpec(s order.Spec, reg registry.Registry) string {
	amount := formatBase(s.AmountIn, s.DecIn)
	cond := ""
	if s.Price != nil {
		word := "at or above"
		if s.Op == order.OpLTE {
			word = "at or below"
		}
		cond = fmt.Sprintf(" when %s is %s %s %s", s.PriceBase, word, ratText(s.Price), s.PriceQuote)
	}
	switch s.Kind {
	case order.KindDCA:
		return fmt.Sprintf("Sell %s %s for %s every %s, %d times%s.", amount, s.AssetIn, s.AssetOut, time.Duration(s.PeriodS)*time.Second, s.FillsTotal, cond)
	case order.KindStopLoss:
		return fmt.Sprintf("Stop-loss: sell %s %s for %s%s, at a price no worse than %s.", amount, s.AssetIn, s.AssetOut, cond, ratText(s.Floor))
	default:
		return fmt.Sprintf("Sell %s %s for %s%s.", amount, s.AssetIn, s.AssetOut, cond)
	}
}

func formatBase(v *big.Int, dec uint8) string {
	u, err := core.UnitsFromBigInt(v)
	if err != nil {
		return v.String()
	}
	return u.FormatDecimals(dec)
}

func toOrderView(o store.TradeOrder, reg registry.Registry) orderView {
	var dec uint8
	if t, ok := reg.BySymbol(o.AssetIn); ok {
		dec = t.Decimals
	}
	return orderView{
		ID: o.ID, Kind: o.Kind, AssetIn: o.AssetIn, AssetOut: o.AssetOut, AmountIn: o.AmountIn, DecimalsIn: dec,
		PriceBase: o.PriceBase, PriceQuote: o.PriceQuote, Op: o.PriceOp, Price: o.Price, Floor: o.FloorPrice,
		SlippageBps: o.SlippageBps, PeriodS: o.PeriodS, FillsTotal: o.FillsTotal, FillsDone: o.FillsDone, NextAtMs: o.NextAtMs,
		ExpiresAtMs: o.ExpiresAtMs, State: o.State, Reason: o.Reason, OCOGroup: o.OCOGroup, UpdatedAtMs: o.UpdatedAtMs,
	}
}

// orderMarket is what the engine reads for one order at one verified block.
type orderMarket struct {
	Quote   venue.Quote
	Twap    *big.Rat // PriceQuote per PriceBase on the quote's pool, time-weighted
	MinOut  *big.Int // nil when the order has no worst price
	Head    read.Head
	ZeroFor bool // AssetIn is the pool's token0
	Pair    price.Pair
}

// readOrderMarket quotes the order amount across pools and reads the
// time-weighted price of the best pool, inside one pinned read pass.
func readOrderMarket(ctx context.Context, p *read.ReadPass, reg registry.Registry, spec order.Spec) (orderMarket, error) {
	v, _ := reg.V3TradeVenue()
	in, err := resolveTradeAsset(reg, v, spec.AssetIn)
	if err != nil {
		return orderMarket{}, err
	}
	out, err := resolveTradeAsset(reg, v, spec.AssetOut)
	if err != nil {
		return orderMarket{}, err
	}
	q, err := venue.BestQuote(ctx, p, v, in.Token, out.Token, spec.AmountIn)
	if err != nil {
		return orderMarket{}, err
	}
	tick, err := venue.ReadMeanTick(ctx, p, q.Pool, twapWindowS)
	if err != nil {
		return orderMarket{}, err
	}
	baseToken := in.Token
	if spec.PriceBase != spec.AssetIn {
		baseToken = out.Token
	}
	d0, d1 := in.Decimals, out.Decimals
	if q.Pool.Token0 != in.Token {
		d0, d1 = out.Decimals, in.Decimals
	}
	pair := price.Pair{Decimals0: d0, Decimals1: d1, BaseIsToken0: q.Pool.Token0 == baseToken}
	twap, err := pair.HumanAtTick(tick)
	if err != nil {
		return orderMarket{}, err
	}
	m := orderMarket{Quote: q, Twap: twap, Head: p.Head, ZeroFor: q.Pool.Token0 == in.Token, Pair: pair}
	if worst := spec.WorstPrice(); worst != nil {
		if m.MinOut, err = spec.MinOut(worst); err != nil {
			return orderMarket{}, err
		}
	}
	return m, nil
}

// orderDecision is what the engine should do with an armed order now.
type orderDecision struct {
	Next   order.State
	Reason string
}

// decideArmed returns the next state for an armed order given the market,
// or Armed with a reason when it should keep waiting.
func decideArmed(spec order.Spec, o store.TradeOrder, m orderMarket, nowMs int64) orderDecision {
	if nowMs >= o.ExpiresAtMs {
		return orderDecision{order.Expired, "expired"}
	}
	if spec.Kind == order.KindDCA && !order.Due(o.NextAtMs, nowMs) {
		return orderDecision{order.Armed, "waiting_period"}
	}
	if !spec.Met(m.Twap) {
		return orderDecision{order.Armed, "waiting_price"}
	}
	if quoteOffTwap(spec, m) {
		return orderDecision{order.Armed, "quote_off_twap"}
	}
	if m.MinOut != nil && m.Quote.AmountOut.Cmp(m.MinOut) < 0 {
		return orderDecision{order.Armed, "quote_below_worst_price"}
	}
	return orderDecision{order.Triggered, "price_reached"}
}

// quoteOffTwap reports whether the live quote is worse than the output at the
// 600-second TWAP by more than the order's tolerance. A pool moved before the read
// then cannot set the bound that the fill follows. A stop-loss is exempt: a
// falling market is its trigger, and its bound is the user's own floor.
func quoteOffTwap(spec order.Spec, m orderMarket) bool {
	if spec.Kind == order.KindStopLoss {
		return false
	}
	if m.Twap == nil {
		return true // fail closed
	}
	atTwap, err := spec.MinOut(m.Twap)
	if err != nil || atTwap == nil {
		return true
	}
	floor := price.FloorBps(atTwap, fillSlippageBps(spec))
	return floor == nil || m.Quote.AmountOut.Cmp(floor) < 0
}
