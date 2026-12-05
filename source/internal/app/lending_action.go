package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/lending"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

type LendingActionRequest struct {
	Action string `json:"action"`
	Asset  string `json:"asset"`  // USDC, WETH, or LINK; empty means USDC
	Amount string `json:"amount"` // base units
}

func (a *API) RequestLendingAction(ctx context.Context, req LendingActionRequest) (WalletOperationInfo, error) {
	// DA-99: a pinned contract that changed on chain holds the venue until the user
	// acknowledges the watcher alert.
	if err := a.checkVenueHold(ctx, venueAave); err != nil {
		return WalletOperationInfo{}, err
	}
	var empty WalletOperationInfo
	if a.actionBridge == nil || a.prompter == nil {
		return empty, NewError("bridge_unavailable", "Connect a browser wallet.")
	}
	if err := a.requireStore(); err != nil {
		return empty, err
	}
	ws, err := a.store.GetWalletState(ctx)
	if err != nil {
		return empty, err
	}
	if ws == nil || ws.Source != store.WalletSourceBridge || ws.ReportedChainID == nil || core.ChainID(*ws.ReportedChainID) != core.Sepolia {
		return empty, NewError("wallet_required", "Connect your browser wallet on Ethereum Sepolia.")
	}
	amount, err := core.ParseUnits(req.Amount)
	if err != nil || amount.IsZero() {
		return empty, NewError("invalid_amount", "Enter a positive amount.")
	}
	symbol := req.Asset
	if symbol == "" {
		symbol = "USDC"
	}
	market, err := lending.Reserve(core.Sepolia, symbol)
	if err != nil {
		return empty, NewError("asset_unknown", "That asset has no approved Aave reserve.")
	}
	target, data, err := lending.Build(market, req.Action, ws.Address, amount)
	if err != nil {
		return empty, NewError("invalid_lending_action", "Choose approve, supply, or withdraw with a positive amount.")
	}
	rt, err := a.openChain(ctx, core.Sepolia)
	if err != nil {
		return empty, paymentError(err)
	}
	defer rt.close()
	head, err := rt.reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {

		if err := verifyLendingReserve(market)(ctx, p); err != nil {
			return err
		}
		if req.Action == "withdraw" {
			// Refuse a withdrawal larger than the aToken balance before simulating (plan L3).
			supplied, err := lendingBalance(ctx, p, market.Receipt, ws.Address)
			if err != nil {
				return err
			}
			if supplied.Cmp(amount.BigInt()) < 0 {
				return NewError("withdraw_exceeds_supplied", "That is more than you have supplied to this reserve.")
			}
		} else {
			room, err := market.SupplyRoom(ctx, p)
			if err != nil {
				return err
			}
			if room != nil && room.Cmp(amount.BigInt()) < 0 {
				return NewError("reserve_capacity", "This Aave reserve cannot accept that supply amount at the current block.")
			}
		}
		return nil
	})
	if err != nil {
		var appErr *APIError
		if errors.As(err, &appErr) {
			return empty, err
		}
		return empty, mapChainAPIError(err)
	}
	client, simNote, err := a.tradeSimClient(ctx, rt, head)
	if err != nil {
		return empty, err
	}
	res, err := sim.SimulateLending(ctx, client, head, rt.registry, market, ws.Address, req.Action, amount)
	if err != nil {
		switch {
		case errors.Is(err, sim.ErrEffects):
			return empty, NewError("simulation_effects", "Unexpected balances or allowance. For supply, confirm an approval for the exact amount first.")
		case errors.Is(err, sim.ErrGasFunds):
			return empty, NewError("insufficient_funds", "Sepolia ETH is needed for gas.")
		case errors.Is(err, sim.ErrReverted):
			return empty, NewError("simulation_reverted", "The lending call reverted in simulation.")
		default:
			return empty, NewError("simulation_unavailable", "The RPC could not simulate this transaction.")
		}
	}
	browser, err := a.resolveWalletBrowser(ctx)
	if err != nil {
		return empty, err
	}
	reviewed := a.clock()
	profile := rt.profile
	rt.close()
	yes, err := a.prompter.Confirm(ctx, ConfirmRequest{Title: "Review Aave lending transaction", Message: fmt.Sprintf("%s %s Aave %s on Ethereum Sepolia.\nPool %s\nAccount %s", req.Action, formatBaseString(amount.String(), market.Decimals), market.Symbol, market.Pool.Checksum(), ws.Address.Checksum()), Detail: fmt.Sprintf("%s at block %d. Maximum network fee %s ETH.", simNote, head.Number, formatBaseString(res.Fees.MaxTotalFeeWei.String(), 18)), ConfirmLabel: "Open wallet", CancelLabel: "Cancel"})
	if err != nil || !yes {
		return empty, NewError("approval_declined", "Lending transaction cancelled.")
	}
	if err := a.recheckWalletAction(ctx, reviewed, tradeReviewTTL, ws.Address, core.Sepolia, &profile, venueAave); err != nil {
		return empty, err
	}
	var operation string
	op, err := a.actionBridge.StartSignTx(ctx, browser, walletbridge.SignTxRequest{ChainID: core.Sepolia, From: ws.Address.Checksum(), To: target.Checksum(), Data: data, Summary: walletbridge.CallSummary{Kind: "lend_" + req.Action, Asset: market.Symbol, Amount: amount.String(), Decimals: market.Decimals, Recipient: ws.Address.Checksum(), Token: market.Underlying.Checksum(), Spender: market.Pool.Checksum()}, BeforeOpen: func(ctx context.Context, op walletbridge.Operation) error {
		operation = op.OperationID
		return a.store.BeginLending(ctx, operation, ws.Address.Checksum(), market.Symbol, req.Action, amount.String())
	}})
	if err != nil {
		if operation != "" {
			_, _ = a.store.UpdateLending(ctx, operation, "awaiting_wallet", "open_failed", "")
		}
		return empty, err
	}
	return WalletOperationInfo{OperationID: op.OperationID, Kind: string(op.Kind), MatchingCode: op.MatchingCode, TargetChainID: uint64(op.TargetChainID), ExpiresAtMs: op.ExpiresAt.UnixMilli()}, nil
}

func recordLendingResult(ctx context.Context, a *API, r walletbridge.Result) (bool, error) {
	if a.store == nil || r.Kind != walletbridge.KindSignTx {
		return false, nil
	}
	status := string(r.Status)
	hash := ""
	if r.Status == walletbridge.StatusOK {
		if r.SignTx == nil || r.SignTx.TxHash == ([32]byte{}) {
			status = "invalid_response"
		} else {
			status = "submitted"
			hash = hexutil.Encode(r.SignTx.TxHash[:])
		}
	}
	return a.store.UpdateLending(ctx, r.OperationID, "awaiting_wallet", status, hash)
}

// Compare the mined call to the reviewed call and require a canonical block
// with two descendants before presenting a transaction as confirmed.
func (a *API) reconcileLending(ctx context.Context, rt *chainRuntime, owner core.Address, x store.LendingActivity, head uint64) (string, error) {
	amt, err := core.ParseUnits(x.Amount)
	if err != nil {
		return "", err
	}
	market, err := lending.Reserve(core.Sepolia, x.Asset)
	if err != nil {
		return "", err
	}
	target, data, err := lending.Build(market, x.Action, owner, amt)
	if err != nil {
		return "", err
	}
	raw, err := rt.rpc.Call(ctx, "eth_getTransactionReceipt", x.Hash)
	if err != nil {
		return "", err
	}
	var rc *types.Receipt
	if err = json.Unmarshal(raw, &rc); err != nil || rc == nil {
		return x.Status, err
	}
	if rc.BlockNumber == nil || !rc.BlockNumber.IsUint64() || head < rc.BlockNumber.Uint64() || head-rc.BlockNumber.Uint64() < 2 {
		return x.Status, nil
	}
	raw, err = rt.rpc.Call(ctx, "eth_getBlockByNumber", hexutil.EncodeBig(rc.BlockNumber), false)
	if err != nil {
		return "", err
	}
	var h types.Header
	if err = json.Unmarshal(raw, &h); err != nil {
		return "", err
	}
	if h.Hash() != rc.BlockHash || !strings.EqualFold(rc.TxHash.Hex(), x.Hash) {
		return x.Status, nil
	}
	raw, err = rt.rpc.Call(ctx, "eth_getTransactionByHash", x.Hash)
	if err != nil {
		return "", err
	}
	var tx types.Transaction
	if err = json.Unmarshal(raw, &tx); err != nil {
		return "", err
	}
	sender, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), &tx)
	if err != nil || tx.ChainId().Cmp(big.NewInt(int64(core.Sepolia))) != 0 || tx.Hash() != rc.TxHash || tx.To() == nil || !bytes.Equal(tx.To().Bytes(), target[:]) || !bytes.Equal(sender.Bytes(), owner[:]) || !bytes.Equal(tx.Data(), data) || tx.Value().Sign() != 0 {
		return "transaction_mismatch", nil
	}
	if rc.Status != 1 {
		return "reverted", nil
	}
	if !lending.MatchesEvent(rc.Logs, market, owner, x.Action, amt) {
		return "receipt_mismatch", nil
	}
	return "confirmed", nil
}
