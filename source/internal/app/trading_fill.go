package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/trade/order"
	"accesslayer/internal/trade/price"
	"accesslayer/internal/trade/venue"
	"accesslayer/internal/walletbridge"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

// Mode A fills (DA-84).
//
// A triggered order becomes a fill only through two user actions:
// PrepareOrderFill builds the fill, decodes it independently, and simulates
// it on the chain's own RPC with eth_simulateV1; ApproveOrderFill shows a
// native dialog and opens the browser wallet. The engine then follows the
// transaction to a confirmed receipt and records the fill from its logs.

const (
	tradeReviewTTL   = 2 * time.Minute
	fillDeadline     = 10 * time.Minute
	fillConfirmDepth = 2
	// defaultSlippageBps bounds a fill against its live quote when the user did
	// not choose a tolerance: 0.5% below it. A fill also refuses a quote that is
	// this far from the pool's 600-second average unless the user allowed more.
	defaultSlippageBps = 50
	// maxSlippageBps caps a chosen tolerance at 5%, so no request can sign a
	// bound that gives away more than that.
	maxSlippageBps = 500
)

// fillSlippageBps is the tolerance stored with the order, or the default when
// the order predates the column or a test built the spec directly.
func fillSlippageBps(spec order.Spec) int64 {
	if spec.SlippageBps >= 1 && spec.SlippageBps <= maxSlippageBps {
		return spec.SlippageBps
	}
	return defaultSlippageBps
}

var (
	topicWETHDeposit    = mustTopic("e1fffcc4923d04b559f4d29a8bfc6cda04eb5b0d3c460751c2402c5c5cc9109c")
	topicWETHWithdrawal = mustTopic("7fcf532c15f0a6db0bd6d0e038bea71d30d808c7d98cb3bf7268a95bf5081b65")
)

type tradeReview struct {
	orderID  string
	revision int64
	owner    core.Address
	fill     venue.Fill
	approve  *venue.Call
	call     venue.Call
	sim      sim.TradeResult
	riskHash [32]byte
	created  time.Time
	view     fillReviewView
}

type fillReviewView struct {
	OrderID          string   `json:"orderId"`
	AssetIn          string   `json:"assetIn"`
	AssetOut         string   `json:"assetOut"`
	DecimalsIn       uint8    `json:"decimalsIn"`
	DecimalsOut      uint8    `json:"decimalsOut"`
	AmountIn         string   `json:"amountIn"`
	MinOut           string   `json:"minOut"`
	SlippageBps      int64    `json:"slippageBps"`
	SimulatedOut     string   `json:"simulatedOut"`
	PoolFee          uint32   `json:"poolFee"`
	PriceLimited     bool     `json:"priceLimited"`
	MaxNetworkFeeWei string   `json:"maxNetworkFeeWei"`
	Calls            int      `json:"calls"`
	Block            uint64   `json:"block"`
	Warnings         []string `json:"warnings"`
	RiskHash         string   `json:"riskHash"`
	ExpiresAtMs      int64    `json:"expiresAtMs"`
	// UsesAllowance: the order's approved budget covers the fill, so only the swap is
	// signed (DA-104).
	UsesAllowance bool `json:"usesAllowance,omitempty"`
}

type PrepareOrderFillResponse struct {
	Review fillReviewView `json:"review"`
}

type ApproveOrderFillRequest struct {
	ID       string `json:"id"`
	RiskHash string `json:"riskHash"`
}

type ApproveOrderFillResponse struct {
	Operation WalletOperationInfo `json:"operation"`
}

// PrepareOrderFill builds, decodes, and simulates the fill of a triggered order.
func (a *API) PrepareOrderFill(ctx context.Context, req OrderIDRequest) (PrepareOrderFillResponse, error) {
	// DA-99: a pinned contract that changed on chain holds the venue until the user
	// acknowledges the watcher alert.
	if err := a.checkVenueHold(ctx, venueUniswap); err != nil {
		return PrepareOrderFillResponse{}, err
	}
	owner, profile, err := a.tradeScope(ctx)
	if err != nil {
		return PrepareOrderFillResponse{}, err
	}
	o, err := a.store.GetTradeOrder(ctx, strings.TrimSpace(req.ID))
	if err != nil || o.Owner != owner || o.ChainID != profile.ChainID {
		return PrepareOrderFillResponse{}, NewError("not_found", "Order not found.")
	}
	if o.State != string(order.Triggered) {
		return PrepareOrderFillResponse{}, NewError("order_not_triggered", "This order is not waiting for approval.")
	}
	rt, err := a.openChain(ctx, profile.ChainID)
	if err != nil {
		return PrepareOrderFillResponse{}, paymentError(err)
	}
	defer rt.close()
	spec, err := specFromStored(rt.registry, o)
	if err != nil {
		return PrepareOrderFillResponse{}, err
	}
	var m orderMarket
	if _, err := rt.reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		var err error
		m, err = readOrderMarket(ctx, p, rt.registry, spec)
		return err
	}); err != nil {
		return PrepareOrderFillResponse{}, mapChainAPIError(err)
	}
	if !spec.Met(m.Twap) || m.MinOut != nil && m.Quote.AmountOut.Cmp(m.MinOut) < 0 {
		a.moveOrder(ctx, o, order.Armed, "price_moved")
		return PrepareOrderFillResponse{}, NewError("price_moved", "The price moved away from the order. It is watching again.")
	}
	// A quote far from the pool's 10-minute average is not a market the fill may
	// follow: the minimum output built from it would follow a moved price too.
	if quoteOffTwap(spec, m) {
		a.moveOrder(ctx, o, order.Armed, "quote_off_twap")
		return PrepareOrderFillResponse{}, NewError("price_unstable", "The pool price is far from its 10-minute average. The order is watching again. Nothing was sent.")
	}
	v, _ := rt.registry.V3TradeVenue()
	f, err := buildOrderFill(rt.registry, spec, m, owner)
	if err != nil {
		return PrepareOrderFillResponse{}, err
	}
	approve, call, err := venue.BuildFill(v, f)
	if err != nil {
		return PrepareOrderFillResponse{}, NewError("fill_invalid", "The fill could not be built.")
	}
	// DA-104: a standing allowance to the router that covers the fill makes it one swap,
	// with no approval to sign; the simulation checks the allowance drops by exactly the
	// amount in.
	var allowanceLeft *big.Int
	if approve != nil {
		if allowance, err := a.routerAllowance(ctx, rt, f.TokenIn, owner, v.Router); err == nil && allowance.Cmp(f.AmountIn) >= 0 {
			approve, allowanceLeft = nil, new(big.Int).Sub(allowance, f.AmountIn)
		}
	}
	decode := func() (venue.Fill, error) { return venue.DecodeFill(v, approve, call) }
	if allowanceLeft != nil {
		decode = func() (venue.Fill, error) { return venue.DecodeFillWithAllowance(v, call) }
	}
	if back, err := decode(); err != nil || !sameFill(back, f) {
		return PrepareOrderFillResponse{}, NewError("fill_invalid", "The built fill did not decode to the reviewed trade.")
	}
	simClient, _, err := a.tradeSimClient(ctx, rt, m.Head)
	if err != nil {
		return PrepareOrderFillResponse{}, err
	}
	tr := sim.TradeRequest{
		ChainID: rt.registry.ChainID, Head: m.Head, From: owner, Registry: rt.registry,
		Spender: v.Router, AmountIn: f.AmountIn, MinOut: f.MinOut, AllowanceLeft: allowanceLeft,
	}
	if approve != nil {
		tr.Calls = append(tr.Calls, sim.TradeCall{To: approve.To, Value: approve.Value, Data: approve.Data})
	}
	tr.Calls = append(tr.Calls, sim.TradeCall{To: call.To, Value: call.Value, Data: call.Data})
	if f.Shape != venue.ShapeETHIn {
		tr.TokenIn = f.TokenIn
	}
	if f.Shape != venue.ShapeETHOut {
		tr.TokenOut = f.TokenOut
	}
	res, err := sim.SimulateTrade(ctx, simClient, tr)
	if err != nil {
		return PrepareOrderFillResponse{}, tradeSimError(err)
	}

	inTok, _ := rt.registry.BySymbol(spec.AssetIn)
	outTok, _ := rt.registry.BySymbol(spec.AssetOut)
	now := a.clock()
	r := &tradeReview{orderID: o.ID, revision: o.Revision, owner: owner, fill: f, approve: approve, call: call, sim: res, created: now}
	r.view = fillReviewView{
		OrderID: o.ID, AssetIn: spec.AssetIn, AssetOut: spec.AssetOut, DecimalsIn: inTok.Decimals, DecimalsOut: outTok.Decimals,
		AmountIn: f.AmountIn.String(), MinOut: f.MinOut.String(), SlippageBps: fillSlippageBps(spec), SimulatedOut: res.AmountOut.String(),
		PoolFee: f.Pool.Fee, PriceLimited: f.SqrtLimit.Sign() > 0, MaxNetworkFeeWei: res.Fees.MaxTotalFeeWei.String(),
		Calls: len(tr.Calls), Block: res.BlockNumber, ExpiresAtMs: now.Add(tradeReviewTTL).UnixMilli(),
		UsesAllowance: allowanceLeft != nil,
	}
	for _, w := range res.Warnings {
		if w.Code == sim.WarningCodeRPCTrusted && rt.anvil != nil {
			continue // the local Anvil copy ran it, so no provider was trusted
		}
		r.view.Warnings = append(r.view.Warnings, w.Message)
	}
	r.riskHash = reviewHash(r)
	r.view.RiskHash = hex.EncodeToString(r.riskHash[:])
	a.tradeMu.Lock()
	if a.tradeReviews == nil {
		a.tradeReviews = map[string]*tradeReview{}
	}
	a.tradeReviews[o.ID] = r
	a.tradeMu.Unlock()
	return PrepareOrderFillResponse{r.view}, nil
}

// ApproveOrderFill confirms a prepared fill natively and opens the browser wallet.
func (a *API) ApproveOrderFill(ctx context.Context, req ApproveOrderFillRequest) (ApproveOrderFillResponse, error) {
	// DA-99: a pinned contract that changed on chain holds the venue until the user
	// acknowledges the watcher alert.
	if err := a.checkVenueHold(ctx, venueUniswap); err != nil {
		return ApproveOrderFillResponse{}, err
	}
	if a.actionBridge == nil || a.prompter == nil {
		return ApproveOrderFillResponse{}, NewError("bridge_unavailable", "The browser wallet bridge is unavailable.")
	}
	owner, profile, err := a.tradeScope(ctx)
	if err != nil {
		return ApproveOrderFillResponse{}, err
	}
	id := strings.TrimSpace(req.ID)
	a.tradeMu.Lock()
	r := a.tradeReviews[id]
	a.tradeMu.Unlock()
	if r == nil || r.owner != owner || hex.EncodeToString(r.riskHash[:]) != strings.TrimSpace(req.RiskHash) {
		return ApproveOrderFillResponse{}, NewError("review_changed", "Prepare the fill again.")
	}
	if a.clock().Sub(r.created) >= tradeReviewTTL {
		return ApproveOrderFillResponse{}, NewError("review_expired", "The review expired. Prepare the fill again.")
	}
	o, err := a.store.GetTradeOrder(ctx, id)
	if err != nil || o.State != string(order.Triggered) || o.Revision != r.revision {
		return ApproveOrderFillResponse{}, NewError("review_changed", "The order changed. Prepare the fill again.")
	}
	ws, err := a.store.GetWalletState(ctx)
	if err != nil {
		return ApproveOrderFillResponse{}, err
	}
	if ws == nil || ws.Source != store.WalletSourceBridge || ws.ReportedChainID == nil {
		return ApproveOrderFillResponse{}, NewError("wallet_required", "Connect a browser wallet before approving a fill.")
	}
	if ws.Address != owner {
		return ApproveOrderFillResponse{}, NewError("signer_mismatch", "The connected wallet account is not the order's account.")
	}
	if core.ChainID(*ws.ReportedChainID) != profile.ChainID {
		return ApproveOrderFillResponse{}, NewError("wallet_wrong_chain", "Your browser wallet is on a different network than the active RPC ("+profile.ChainID.Name()+"). Switch the wallet to "+profile.ChainID.Name()+", or select an RPC on the wallet's network in Settings.")
	}
	browser, err := a.resolveWalletBrowser(ctx)
	if err != nil {
		return ApproveOrderFillResponse{}, err
	}
	v := r.view
	lines := []string{
		fmt.Sprintf("Sell %s %s for at least %s %s.", formatBaseString(v.AmountIn, v.DecimalsIn), v.AssetIn, formatBaseString(v.MinOut, v.DecimalsOut), v.AssetOut),
		fmt.Sprintf("Simulation returned %s %s on the %s pool.", formatBaseString(v.SimulatedOut, v.DecimalsOut), v.AssetOut, feeText(v.PoolFee)),
		"Allows up to " + slippagePercent(v.SlippageBps) + " slippage below the quote.",
		"Quoted maximum network fee " + formatBaseString(v.MaxNetworkFeeWei, 18) + " ETH.",
	}
	if v.UsesAllowance {
		lines = append(lines, "Uses the budget you approved for this order: only the swap is signed.")
	}
	lines = append(lines, v.Warnings...)
	yes, err := a.prompter.Confirm(ctx, ConfirmRequest{
		Title: "Open wallet to fill order?", Message: strings.Join(lines, "\n"),
		Detail:       "Network " + profile.ChainID.Name() + " from " + owner.Checksum() + ".",
		ConfirmLabel: "Open wallet", CancelLabel: "Cancel",
	})
	if err != nil || !yes {
		return ApproveOrderFillResponse{}, NewError("approval_declined", "Wallet approval was not opened.")
	}
	if err := a.recheckWalletAction(ctx, r.created, tradeReviewTTL, owner, profile.ChainID, &profile, venueUniswap); err != nil {
		return ApproveOrderFillResponse{}, err
	}
	filling, ok := a.moveOrder(ctx, o, order.Filling, "awaiting_wallet")
	if !ok {
		return ApproveOrderFillResponse{}, NewError("review_changed", "The order changed. Prepare the fill again.")
	}
	a.tradeMu.Lock()
	delete(a.tradeReviews, id)
	a.tradeMu.Unlock()

	bind := func(ctx context.Context, op walletbridge.Operation) error {
		next := filling
		next.PendingOp, next.UpdatedAtMs = op.OperationID, a.clock().UnixMilli()
		_, err := a.store.UpdateTradeOrder(ctx, next, filling.Revision)
		return err
	}
	op, err := a.openTradeWallet(ctx, browser, r, bind)
	if err != nil {
		if cur, gErr := a.store.GetTradeOrder(ctx, id); gErr == nil {
			a.moveOrder(ctx, cur, order.Armed, "wallet_open_failed")
		}
		return ApproveOrderFillResponse{}, NewError("wallet_open_failed", "The browser wallet could not be opened.")
	}
	return ApproveOrderFillResponse{WalletOperationInfo{OperationID: op.OperationID, Kind: string(op.Kind), MatchingCode: op.MatchingCode, TargetChainID: uint64(op.TargetChainID), ExpiresAtMs: op.ExpiresAt.UnixMilli()}}, nil
}

func (a *API) openTradeWallet(ctx context.Context, browser string, r *tradeReview, bind func(context.Context, walletbridge.Operation) error) (walletbridge.Operation, error) {
	f, v := r.fill, r.view
	units := func(b *big.Int) core.Units { u, _ := core.UnitsFromBigInt(b); return u }
	summary := walletbridge.CallSummary{
		Kind: "trade", Asset: v.AssetIn, Amount: f.AmountIn.String(), Token: f.TokenIn.Checksum(), Decimals: v.DecimalsIn,
		Recipient: r.owner.Checksum(), AssetOut: v.AssetOut, TokenOut: f.TokenOut.Checksum(), MinOut: f.MinOut.String(),
		DecimalsOut: v.DecimalsOut, Spender: r.call.To.Checksum(),
	}
	trade := walletbridge.BatchCallSpec{To: r.call.To.Checksum(), ValueWei: units(r.call.Value), Data: r.call.Data, Summary: summary}
	if r.approve == nil {
		return a.actionBridge.StartSignTx(ctx, browser, walletbridge.SignTxRequest{
			From: r.owner.Checksum(), To: trade.To, ChainID: core.Sepolia, ValueWei: trade.ValueWei, Data: trade.Data,
			Summary: summary, BeforeOpen: bind,
		})
	}
	approve := walletbridge.BatchCallSpec{
		To: r.approve.To.Checksum(), ValueWei: core.ZeroUnits(), Data: r.approve.Data,
		Summary: walletbridge.CallSummary{Kind: "approve", Asset: v.AssetIn, Amount: f.AmountIn.String(), Token: f.TokenIn.Checksum(), Decimals: v.DecimalsIn, Spender: r.call.To.Checksum()},
	}
	return a.actionBridge.StartSendBatch(ctx, browser, walletbridge.SendBatchRequest{
		From: r.owner.Checksum(), ChainID: core.Sepolia, Calls: []walletbridge.BatchCallSpec{approve, trade}, BeforeOpen: bind,
	})
}

// recordTradeWalletResult stores the wallet's answer for a trade fill. It
// reports false when the operation belongs to no order.
func recordTradeWalletResult(ctx context.Context, a *API, res walletbridge.Result) (bool, error) {
	if a.store == nil {
		return false, nil
	}
	o, err := a.store.GetTradeOrderByOperation(ctx, res.OperationID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	var hash [32]byte
	if res.SignTx != nil {
		hash = res.SignTx.TxHash
	} else if res.SendBatch != nil {
		hash = res.SendBatch.TxHash
	}
	if res.Status == walletbridge.StatusOK && hash != ([32]byte{}) && o.State == string(order.Filling) {
		next := o
		next.PendingTx, next.Reason, next.UpdatedAtMs = hash, "submitted", a.clock().UnixMilli()
		_, err = a.store.UpdateTradeOrder(ctx, next, o.Revision)
	} else if o.State == string(order.Filling) {
		next := o
		next.PendingOp, next.PendingTx = "", [32]byte{}
		if walletSentNothing(res.Status) {
			a.moveOrder(ctx, next, order.Armed, "wallet_"+string(res.Status))
		} else {
			// An error, or an ok without a hash, can hide a transaction that the wallet sent.
			// Watching again could offer the same fill twice, so the order ends here.
			a.moveOrder(ctx, next, order.Failed, "wallet_unknown")
		}
	}
	if a.notifier != nil {
		a.notifier.Notify(Notice{Kind: "wallet.result", Payload: WalletResultNotice{
			OperationID: res.OperationID, Kind: string(res.Kind), Status: string(res.Status),
			TargetChainID: uint64(res.TargetChainID), ProviderName: res.ProviderName, ErrorCode: res.ErrorCode,
		}})
	}
	a.notifyOrders()
	return true, err
}

// walletSentNothing reports whether a wallet answer proves that no transaction was sent:
// the user rejected it, or the wallet could not take the request at all.
func walletSentNothing(s walletbridge.ResultStatus) bool {
	switch s {
	case walletbridge.StatusRejected, walletbridge.StatusNoProvider, walletbridge.StatusUnrecognizedChain, walletbridge.StatusAtomicUnsupported:
		return true
	}
	return false
}

// trackFill follows a filling order's transaction to a confirmed receipt and
// records the fill from its logs.
func (a *API) trackFill(ctx context.Context, rt *chainRuntime, o store.TradeOrder) error {
	if o.PendingTx == ([32]byte{}) {
		return nil
	}
	raw, err := rt.rpc.Call(ctx, "eth_getTransactionReceipt", "0x"+hex.EncodeToString(o.PendingTx[:]))
	if err != nil {
		return err
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil // not mined yet
	}
	var rc struct {
		Status            string `json:"status"`
		BlockNumber       string `json:"blockNumber"`
		TransactionIndex  string `json:"transactionIndex"`
		From              string `json:"from"`
		GasUsed           string `json:"gasUsed"`
		EffectiveGasPrice string `json:"effectiveGasPrice"`
		Logs              []struct {
			Address string   `json:"address"`
			Topics  []string `json:"topics"`
			Data    string   `json:"data"`
		} `json:"logs"`
	}
	if err := json.Unmarshal(raw, &rc); err != nil {
		return err
	}
	block, ok1 := new(big.Int).SetString(strings.TrimPrefix(rc.BlockNumber, "0x"), 16)
	index, ok2 := new(big.Int).SetString(strings.TrimPrefix(rc.TransactionIndex, "0x"), 16)
	gas, ok3 := new(big.Int).SetString(strings.TrimPrefix(rc.GasUsed, "0x"), 16)
	price, ok4 := new(big.Int).SetString(strings.TrimPrefix(rc.EffectiveGasPrice, "0x"), 16)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return errors.New("app: malformed receipt")
	}
	head, err := rt.reader.RunPass(ctx, func(context.Context, *read.ReadPass) error { return nil })
	if err != nil {
		return err
	}
	if head.Number < block.Uint64()+fillConfirmDepth {
		return nil // wait for confirmations
	}
	from, err := core.ParseAddress(rc.From)
	if err != nil {
		return errors.New("app: malformed receipt")
	}
	if rc.Status != "0x1" {
		next := o
		next.PendingOp, next.PendingTx = "", [32]byte{}
		a.moveOrder(ctx, next, order.Armed, "fill_reverted")
		return nil
	}
	spec, err := specFromStored(rt.registry, o)
	if err != nil {
		return err
	}
	logs := make([]fillLog, 0, len(rc.Logs))
	for _, l := range rc.Logs {
		addr, err := core.ParseAddress(l.Address)
		if err != nil {
			continue
		}
		data, _ := hex.DecodeString(strings.TrimPrefix(l.Data, "0x"))
		var topics [][32]byte
		for _, t := range l.Topics {
			b, err := hex.DecodeString(strings.TrimPrefix(t, "0x"))
			if err != nil || len(b) != 32 {
				break
			}
			topics = append(topics, [32]byte(b))
		}
		logs = append(logs, fillLog{addr, topics, data})
	}
	pool, in, out, err := fillAmounts(rt.registry, spec, o.Owner, from == o.Owner, logs)
	if err != nil {
		return err
	}
	fee := new(big.Int).Mul(gas, price)
	if err := a.store.RecordTradeFill(ctx, store.TradeFill{
		ID: "fill_" + hex.EncodeToString(o.PendingTx[:8]), OrderID: o.ID, ChainID: o.ChainID, Owner: o.Owner,
		TxHash: o.PendingTx, BlockNumber: block.Uint64(), Seq: int64(block.Uint64())*1_000_000 + index.Int64(),
		Pool: pool, AssetIn: spec.AssetIn, AmountIn: in.String(), AssetOut: spec.AssetOut, AmountOut: out.String(),
		FeeWei: fee.String(), CreatedAtMs: a.clock().UnixMilli(),
	}); err != nil {
		return err
	}
	next, to := afterFill(o, spec.Kind, a.clock().UnixMilli())
	moved, ok := a.moveOrder(ctx, next, to, "filled")
	if ok && to == order.Filled {
		a.cancelOCOSiblings(ctx, moved)
	}
	if a.notifier != nil {
		a.notifier.Notify(Notice{Kind: "trade.filled", Payload: struct {
			OrderID string `json:"orderId"`
		}{o.ID}})
	}
	return nil
}

type fillLog struct {
	addr   core.Address
	topics [][32]byte
	data   []byte
}

// fillAmounts reads what left and what reached the trader from a fill's logs: the
// trader's token moving into an allowed pool, the pool's token moving back to the trader,
// and for an ETH side the WETH Deposit (ETH in) or Withdrawal (ETH out) of the router.
// The fill may come from another sender than the trader, as a smart account's batch does,
// because the token transfers name the trader. An ETH side names nobody, so a fill with
// one counts only when the trader sent it (sentByOwner).
func fillAmounts(reg registry.Registry, spec order.Spec, owner core.Address, sentByOwner bool, logs []fillLog) (core.Address, *big.Int, *big.Int, error) {
	v, _ := reg.V3TradeVenue()
	in, err := resolveTradeAsset(reg, v, spec.AssetIn)
	if err != nil {
		return core.Address{}, nil, nil, err
	}
	out, err := resolveTradeAsset(reg, v, spec.AssetOut)
	if err != nil {
		return core.Address{}, nil, nil, err
	}
	if (in.Native || out.Native) && !sentByOwner {
		return core.Address{}, nil, nil, errors.New("app: a fill with an ETH side must be sent by the order's account")
	}
	topicAddr := func(t [32]byte) core.Address { var x core.Address; copy(x[:], t[12:]); return x }
	allowed := func(a core.Address) bool { _, ok := v.Pool(a); return ok }
	amount := func(d []byte) *big.Int {
		if len(d) != 32 {
			return nil
		}
		return new(big.Int).SetBytes(d)
	}
	var pool core.Address
	amIn, amOut := new(big.Int), new(big.Int)
	for _, l := range logs {
		if _, ok := v.Pool(l.addr); ok && pool.IsZero() {
			pool = l.addr
		}
		if len(l.topics) == 0 {
			continue
		}
		switch {
		case l.topics[0] == registry.TopicTransfer && len(l.topics) == 3:
			n := amount(l.data)
			if n == nil {
				continue
			}
			if !in.Native && l.addr == in.Token && topicAddr(l.topics[1]) == owner && allowed(topicAddr(l.topics[2])) {
				amIn.Add(amIn, n)
			}
			if !out.Native && l.addr == out.Token && allowed(topicAddr(l.topics[1])) && topicAddr(l.topics[2]) == owner {
				amOut.Add(amOut, n)
			}
		case l.addr == v.WETH9 && len(l.topics) == 2 && topicAddr(l.topics[1]) == v.Router:
			n := amount(l.data)
			if n == nil {
				continue
			}
			if in.Native && l.topics[0] == topicWETHDeposit {
				amIn.Add(amIn, n)
			}
			if out.Native && l.topics[0] == topicWETHWithdrawal {
				amOut.Add(amOut, n)
			}
		}
	}
	if pool.IsZero() || amIn.Sign() == 0 || amOut.Sign() == 0 {
		return core.Address{}, nil, nil, errors.New("app: fill receipt does not show a trade on an allowed pool")
	}
	return pool, amIn, amOut, nil
}

// cancelOCOSiblings cancels the other open orders of a filled order's
// one-cancels-other group.
func (a *API) cancelOCOSiblings(ctx context.Context, filled store.TradeOrder) {
	if filled.OCOGroup == "" {
		return
	}
	open, err := a.store.ListTradeOrders(ctx, filled.ChainID, filled.Owner, true)
	if err != nil {
		return
	}
	for _, o := range open {
		if o.ID != filled.ID && o.OCOGroup == filled.OCOGroup {
			a.moveOrder(ctx, o, order.Cancelled, "oco_filled")
		}
	}
}

func buildOrderFill(reg registry.Registry, spec order.Spec, m orderMarket, owner core.Address) (venue.Fill, error) {
	v, _ := reg.V3TradeVenue()
	in, err := resolveTradeAsset(reg, v, spec.AssetIn)
	if err != nil {
		return venue.Fill{}, err
	}
	out, err := resolveTradeAsset(reg, v, spec.AssetOut)
	if err != nil {
		return venue.Fill{}, err
	}
	f := venue.Fill{
		Shape: venue.ShapeTokens, Pool: m.Quote.Pool, TokenIn: in.Token, TokenOut: out.Token,
		AmountIn: new(big.Int).Set(spec.AmountIn), SqrtLimit: new(big.Int), Recipient: owner,
		Deadline: m.Head.TimeUnix + uint64(fillDeadline/time.Second),
	}
	switch {
	case in.Native:
		f.Shape = venue.ShapeETHIn
	case out.Native:
		f.Shape = venue.ShapeETHOut
	}
	if f.MinOut, err = orderFillMinOut(spec, m); err != nil {
		return venue.Fill{}, err
	}
	if worst := spec.WorstPrice(); worst != nil {
		if f.SqrtLimit, err = order.SqrtLimit(worst, m.Pair, m.ZeroFor); err != nil {
			return venue.Fill{}, NewError("fill_invalid", "The price limit is outside the pool's range.")
		}
	}
	return f, nil
}

// orderFillMinOut returns the least output a fill accepts. A stop-loss keeps
// the user's floor: in a falling market a bound tied to the live quote could
// refuse the exit the user asked for. Every other order takes the larger of
// its own floor and the live quote less the user's tolerance, so the price
// improvement between the trigger and the fill cannot be taken whole.
func orderFillMinOut(spec order.Spec, m orderMarket) (*big.Int, error) {
	live := price.FloorBps(m.Quote.AmountOut, fillSlippageBps(spec))
	if live == nil {
		return nil, NewError("invalid_amount", "The amount is too small to trade.")
	}
	if spec.WorstPrice() == nil {
		return live, nil
	}
	if m.MinOut == nil {
		return nil, NewError("fill_invalid", "The order has no minimum output.")
	}
	if spec.Kind == order.KindStopLoss || m.MinOut.Cmp(live) >= 0 {
		return new(big.Int).Set(m.MinOut), nil
	}
	return live, nil
}

// tradeSimClient picks where a DeFi simulation at the pinned head runs (A-10): the local
// Anvil fork when one is configured, else the RPC provider only when Settings allow RPC
// simulation. The note names the choice for the review dialog. With neither, the action
// stops before any unsigned transaction leaves the Mac.
func (a *API) tradeSimClient(ctx context.Context, rt *chainRuntime, head read.Head) (read.Caller, string, error) {
	if rt.anvil != nil {
		return anvilSimCaller{anvil: rt.anvil, head: head, reads: rt.rpc}, "Simulated on a local Anvil copy", nil
	}
	if !rt.config.AllowRPCSimulationFallback {
		return nil, "", NewError("simulation_unavailable", "No local simulator is ready, and RPC simulation is off in Settings. Nothing was sent to the RPC provider.")
	}
	url, err := a.loadChainURL(ctx, rt.profile)
	if err != nil {
		return nil, "", err
	}
	defer secrets.Wipe(url)
	ep, err := a.addChainEndpoint(ctx, rt, string(url), rt.profile.SafeOrigin, egress.PurposeSim)
	if err != nil {
		return nil, "", err
	}
	c, err := rpc.New(ep)
	return c, "RPC-trusted simulation", err
}

// anvilSimCaller sends eth_simulateV1 to the local Anvil fork at the pinned head, and the
// helpers' other reads (fees, balances at that block) to the runtime's read RPC.
type anvilSimCaller struct {
	anvil *sim.AnvilSimulator
	head  read.Head
	reads read.Caller
}

func (c anvilSimCaller) Call(ctx context.Context, method string, params ...any) (json.RawMessage, error) {
	if method != "eth_simulateV1" {
		return c.reads.Call(ctx, method, params...)
	}
	if len(params) != 2 || params[1] != hexutil.EncodeUint64(c.head.Number) {
		return nil, fmt.Errorf("%w: simulation off the pinned block", sim.ErrUnavailable)
	}
	return c.anvil.SimulateV1(ctx, c.head, params[0])
}

func tradeSimError(err error) error {
	switch {
	case errors.Is(err, sim.ErrEffects):
		return NewError("simulation_effects", "The simulated fill did not deliver what the order requires. It was not offered for approval.")
	case errors.Is(err, sim.ErrReverted):
		return NewError("simulation_reverted", "The fill reverted in simulation. It was not offered for approval.")
	case errors.Is(err, sim.ErrGasFunds):
		return NewError("insufficient_funds", "The account lacks the amount or the network fee for this fill.")
	default:
		return NewError("simulation_unavailable", "The fill could not be simulated on the network RPC. Try again.")
	}
}

func sameFill(a, b venue.Fill) bool {
	return a.Shape == b.Shape && a.Pool == b.Pool && a.TokenIn == b.TokenIn && a.TokenOut == b.TokenOut &&
		a.Recipient == b.Recipient && a.Deadline == b.Deadline && a.AmountIn.Cmp(b.AmountIn) == 0 &&
		a.MinOut.Cmp(b.MinOut) == 0 && a.SqrtLimit.Cmp(b.SqrtLimit) == 0
}

func reviewHash(r *tradeReview) [32]byte {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%d|%s|", r.orderID, r.revision, r.owner.LowerHex())
	if r.approve != nil {
		fmt.Fprintf(h, "%s|%x|", r.approve.To.LowerHex(), r.approve.Data)
	}
	fmt.Fprintf(h, "%s|%s|%x|%s|%d|%d", r.call.To.LowerHex(), r.call.Value, r.call.Data, r.sim.Fees.MaxTotalFeeWei, r.sim.BlockNumber, r.created.UnixMilli())
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func formatBaseString(v string, dec uint8) string {
	n, ok := new(big.Int).SetString(v, 10)
	if !ok {
		return v
	}
	return formatBase(n, dec)
}

func feeText(fee uint32) string {
	return new(big.Rat).SetFrac64(int64(fee), 10_000).FloatString(2) + "%"
}

func mustTopic(s string) [32]byte {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 32 {
		panic("app: bad topic " + s)
	}
	return [32]byte(b)
}

// afterFill returns an order's next row and state once a fill is recorded:
// a DCA with fills left waits for its next period (missed periods are
// skipped); everything else is filled.
func afterFill(o store.TradeOrder, kind order.Kind, nowMs int64) (store.TradeOrder, order.State) {
	next := o
	next.FillsDone++
	next.PendingOp, next.PendingTx = "", [32]byte{}
	if kind == order.KindDCA && next.FillsDone < o.FillsTotal {
		next.NextAtMs = order.NextAt(o.NextAtMs, o.PeriodS, nowMs)
		return next, order.Armed
	}
	return next, order.Filled
}
