package app

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"sync"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/morpho"
	"accesslayer/internal/store"
	"accesslayer/internal/trade/order"
	"accesslayer/internal/trade/venue"
	"accesslayer/internal/walletbridge"
)

// Order filling with a standing allowance (DA-104). When the user creates an order that
// sells a token, they can approve the pinned SwapRouter02 once for the order's whole
// remaining budget. Each fill then signs only the swap: PrepareOrderFill reads the router
// allowance and drops the per-fill approval when it covers the amount. The router spends
// only its caller's tokens, so the allowance is used only by trades the user signs. The
// Allowances panel resets it to 0.

// OrderBudgetRequest asks to approve the router for an order's remaining budget.
type OrderBudgetRequest struct {
	ID string `json:"id"`
}

// budgetOperations maps a budget approval's wallet operation to its order, and an account
// upgrade's to the tool name, so its result is recorded here: it is not a payment, so the
// payment path has no record of it.
var budgetOperations sync.Map

// recordBudgetResult takes the wallet's answer to a budget approval. It reports false
// for any other operation.
func recordBudgetResult(a *API, result walletbridge.Result) bool {
	if _, ok := budgetOperations.LoadAndDelete(result.OperationID); !ok {
		return false
	}
	if a.notifier != nil {
		a.notifier.Notify(Notice{Kind: "wallet.result", Payload: WalletResultNotice{OperationID: result.OperationID, Kind: string(result.Kind),
			Status: string(result.Status), TargetChainID: uint64(result.TargetChainID), ProviderName: result.ProviderName, ErrorCode: result.ErrorCode}})
	}
	return true
}

// routerAllowance reads token.allowance(owner, router) at a verified block.
func (a *API) routerAllowance(ctx context.Context, rt *chainRuntime, token, owner, router core.Address) (*big.Int, error) {
	var out *big.Int
	_, err := rt.reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		raw, err := p.CallContract(ctx, token, morpho.Call(morpho.SelAllowance, morpho.AddrWord(owner), morpho.AddrWord(router)))
		if err != nil {
			return err
		}
		if len(raw) != 32 {
			return fmt.Errorf("allowance: short return")
		}
		out = new(big.Int).SetBytes(raw)
		return nil
	})
	return out, err
}

// orderBudget is what an order may still sell: its amount for each fill left.
func orderBudget(o store.TradeOrder) (*big.Int, bool) {
	amount, ok := new(big.Int).SetString(o.AmountIn, 10)
	if !ok || amount.Sign() <= 0 {
		return nil, false
	}
	left := int64(1)
	if o.FillsTotal > 0 {
		left = o.FillsTotal - o.FillsDone
	}
	if left <= 0 {
		return nil, false
	}
	return amount.Mul(amount, big.NewInt(left)), true
}

// ApproveOrderBudget approves the pinned router for an open token-selling order's
// remaining budget, after a native review, and opens the browser wallet. Nothing is
// approved beyond that budget.
func (a *API) ApproveOrderBudget(ctx context.Context, req OrderBudgetRequest) (WalletOperationInfo, error) {
	var empty WalletOperationInfo
	if err := a.checkVenueHold(ctx, venueUniswap); err != nil {
		return empty, err
	}
	if a.actionBridge == nil || a.prompter == nil {
		return empty, NewError("bridge_unavailable", "The browser wallet bridge is unavailable.")
	}
	owner, profile, err := a.tradeScope(ctx)
	if err != nil {
		return empty, err
	}
	o, err := a.store.GetTradeOrder(ctx, strings.TrimSpace(req.ID))
	if err != nil || o.Owner != owner || o.ChainID != profile.ChainID {
		return empty, NewError("not_found", "Order not found.")
	}
	if o.State != string(order.Armed) && o.State != string(order.Triggered) {
		return empty, NewError("order_closed", "Only an open order needs a budget.")
	}
	if strings.EqualFold(o.AssetIn, "ETH") {
		return empty, NewError("no_budget_needed", "This order sells ETH, which needs no approval: each fill is one transaction already.")
	}
	budget, ok := orderBudget(o)
	if !ok {
		return empty, NewError("no_budget_needed", "This order has nothing left to sell.")
	}
	ws, err := a.store.GetWalletState(ctx)
	if err != nil {
		return empty, err
	}
	if ws == nil || ws.Source != store.WalletSourceBridge || ws.ReportedChainID == nil || ws.Address != owner {
		return empty, NewError("wallet_required", "Connect the order's browser wallet first.")
	}
	if core.ChainID(*ws.ReportedChainID) != profile.ChainID {
		return empty, NewError("wallet_wrong_chain", "Your browser wallet is on a different network than the active RPC ("+profile.ChainID.Name()+"). Switch the wallet to "+profile.ChainID.Name()+", or select an RPC on the wallet's network in Settings.")
	}
	rt, err := a.openChain(ctx, profile.ChainID)
	if err != nil {
		return empty, paymentError(err)
	}
	defer rt.close()
	v, ok := rt.registry.V3TradeVenue()
	tok, okTok := rt.registry.BySymbol(o.AssetIn)
	if !ok || !okTok || tok.Address.IsZero() {
		return empty, NewError("venue_unavailable", "Trading is not available on this network.")
	}
	var cur *big.Int
	head, err := rt.reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		raw, err := p.CallContract(ctx, tok.Address, morpho.Call(morpho.SelAllowance, morpho.AddrWord(owner), morpho.AddrWord(v.Router)))
		if err != nil {
			return err
		}
		if len(raw) != 32 {
			return fmt.Errorf("allowance: short return")
		}
		cur = new(big.Int).SetBytes(raw)
		return nil
	})
	if err != nil {
		return empty, mapChainAPIError(err)
	}
	if cur.Cmp(budget) >= 0 {
		return empty, NewError("budget_already_approved", fmt.Sprintf("The router may already spend %s %s, which covers this order. Each fill is one signature.", formatBaseString(cur.String(), tok.Decimals), tok.Symbol))
	}
	approveData := venue.EncodeApprove(v.Router, budget)
	allowProbe := morpho.Call(morpho.SelAllowance, morpho.AddrWord(owner), morpho.AddrWord(v.Router))
	client, simNote, err := a.tradeSimClient(ctx, rt, head)
	if err != nil {
		return empty, err
	}
	simRes, err := sim.SimulateLPBatch(ctx, client, head, owner, []sim.LPCall{
		{To: tok.Address, Data: approveData},
		{To: tok.Address, Data: allowProbe},
	})
	if err != nil {
		return empty, simulationFailure(err, "The budget approval did not simulate successfully.")
	}
	if len(simRes.ReturnData) < 2 || len(simRes.ReturnData[1]) != 32 || new(big.Int).SetBytes(simRes.ReturnData[1]).Cmp(budget) != 0 {
		return empty, NewError("simulation_effects", "The simulated budget approval did not set the expected router allowance. Nothing was sent.")
	}
	reviewed := a.clock()
	profile = rt.profile
	// Release the chain gate before showing the blocking confirmation dialog.
	rt.close()
	amountText := formatBaseString(budget.String(), tok.Decimals) + " " + tok.Symbol
	yes, err := a.prompter.Confirm(ctx, ConfirmRequest{
		Title: "Approve this order's budget?",
		Message: strings.Join([]string{
			fmt.Sprintf("Let the Uniswap router spend up to %s from your wallet, the rest of this order.", amountText),
			"Each fill is then one signature: the swap, with no approval step.",
			"The router can only spend tokens in swaps that you sign. Reset it to 0 any time in Wallet > Allowances.",
		}, "\n"),
		Detail: fmt.Sprintf("Router %s on %s, from %s. %s at block %d. Maximum network fee %s ETH.",
			v.Router.Checksum(), profile.ChainID.Name(), owner.Checksum(), simNote, head.Number, formatBaseString(simRes.Fees.MaxTotalFeeWei.String(), 18)),
		ConfirmLabel: "Open wallet", CancelLabel: "Cancel",
	})
	if err != nil || !yes {
		return empty, NewError("approval_declined", "Nothing was approved.")
	}
	if err := a.recheckWalletAction(ctx, reviewed, tradeReviewTTL, owner, profile.ChainID, &profile, venueUniswap); err != nil {
		return empty, err
	}
	if latest, gErr := a.store.GetTradeOrder(ctx, o.ID); gErr != nil || latest.Owner != owner || latest.ChainID != profile.ChainID ||
		(latest.State != string(order.Armed) && latest.State != string(order.Triggered)) || latest.Revision != o.Revision {
		return empty, NewError("review_changed", "The order changed while the dialog was open. Review the budget again.")
	}
	browser, err := a.resolveWalletBrowser(ctx)
	if err != nil {
		return empty, err
	}
	amount, _ := core.UnitsFromBigInt(budget)
	op, err := a.actionBridge.StartSignTx(ctx, browser, walletbridge.SignTxRequest{
		From: owner.Checksum(), To: tok.Address.Checksum(), ChainID: profile.ChainID, ValueWei: core.ZeroUnits(),
		Data: approveData,
		Summary: walletbridge.CallSummary{Kind: "approve", Asset: tok.Symbol, Amount: amount.String(), Token: tok.Address.Checksum(),
			Decimals: tok.Decimals, Spender: v.Router.Checksum()},
	})
	if err != nil {
		return empty, NewError("wallet_open_failed", "The browser wallet could not be opened.")
	}
	budgetOperations.Store(op.OperationID, o.ID)
	return WalletOperationInfo{OperationID: op.OperationID, Kind: string(op.Kind), MatchingCode: op.MatchingCode, TargetChainID: uint64(op.TargetChainID), ExpiresAtMs: op.ExpiresAt.UnixMilli()}, nil
}
