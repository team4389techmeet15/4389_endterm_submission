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
	"accesslayer/internal/staking"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

// Lido liquid staking on Ethereum Sepolia (DA-86).
// The Staking card is the only entry point: no
// chat path can start a staking action.

type StakingPosition struct {
	ETH            string                  `json:"eth"`        // wei
	StETH          string                  `json:"steth"`      // stETH base units
	Shares         string                  `json:"shares"`     // Lido shares
	WstETH         string                  `json:"wsteth"`     // wstETH base units
	Allowance      string                  `json:"allowance"`  // stETH allowance to wstETH
	StakeLimit     string                  `json:"stakeLimit"` // wei that can be staked now
	Paused         bool                    `json:"paused"`
	StETHPerWstETH string                  `json:"stethPerWsteth"` // stETH base units for 1 wstETH
	Block          uint64                  `json:"block"`
	History        []store.StakingActivity `json:"history"`
}

type StakingActionRequest struct {
	Action string `json:"action"` // submit, approve, wrap, unwrap
	Amount string `json:"amount"` // base units (wei, stETH, or wstETH)
}

// stakingState is what one verified read pass sees for an owner.
type stakingState struct {
	eth, steth, shares, wsteth, allowance, limit, rate *big.Int
	paused                                             bool
}

func readStakingState(ctx context.Context, p *read.ReadPass, l staking.Lido, owner core.Address) (stakingState, error) {
	var st stakingState
	// wstETH must still point at the pinned stETH.
	got, err := p.CallContract(ctx, l.WstETH, staking.SelStETH)
	if err != nil {
		return st, err
	}
	if !bytes.Equal(got, append(make([]byte, 12), l.StETH[:]...)) {
		return st, NewError("staking_changed", "The Lido contracts could not be verified.")
	}
	word := func(to core.Address, sel []byte, args ...[]byte) (*big.Int, error) {
		d := append([]byte{}, sel...)
		for _, a := range args {
			d = append(d, a...)
		}
		out, err := p.CallContract(ctx, to, d)
		if err != nil {
			return nil, err
		}
		if len(out) != 32 {
			return nil, NewError("staking_read", "Lido returned an invalid value.")
		}
		return new(big.Int).SetBytes(out), nil
	}
	ownerWord := append(make([]byte, 12), owner[:]...)
	wstWord := append(make([]byte, 12), l.WstETH[:]...)
	oneEther := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil).FillBytes(make([]byte, 32))
	balanceOf, allowance := []byte{0x70, 0xa0, 0x82, 0x31}, []byte{0xdd, 0x62, 0xed, 0x3e}
	wei, err := p.Balance(ctx, owner)
	if err != nil {
		return st, err
	}
	st.eth = wei.BigInt()
	reads := []struct {
		out  **big.Int
		to   core.Address
		sel  []byte
		args [][]byte
	}{
		{&st.steth, l.StETH, balanceOf, [][]byte{ownerWord}},
		{&st.shares, l.StETH, staking.SelSharesOf, [][]byte{ownerWord}},
		{&st.wsteth, l.WstETH, balanceOf, [][]byte{ownerWord}},
		{&st.allowance, l.StETH, allowance, [][]byte{ownerWord, wstWord}},
		{&st.limit, l.StETH, staking.SelGetCurrentStakeLimit, nil},
		{&st.rate, l.WstETH, staking.SelGetStETHByWstETH, [][]byte{oneEther}},
	}
	for _, r := range reads {
		if *r.out, err = word(r.to, r.sel, r.args...); err != nil {
			return st, err
		}
	}
	paused, err := word(l.StETH, staking.SelIsStakingPaused)
	if err != nil {
		return st, err
	}
	st.paused = paused.Sign() != 0
	return st, nil
}

// GetStakingPosition reads the wallet's Lido position on Ethereum Sepolia.
func (a *API) GetStakingPosition(ctx context.Context, _ struct{}) (StakingPosition, error) {
	var out StakingPosition
	if err := a.requireStore(); err != nil {
		return out, err
	}
	ws, err := a.store.GetWalletState(ctx)
	if err != nil {
		return out, err
	}
	if ws == nil {
		return out, NewError("wallet_not_set", "Connect or watch a wallet to see staking.")
	}
	rt, err := a.openChain(ctx, 0)
	if err != nil {
		return out, paymentError(err)
	}
	defer rt.close()
	l, err := staking.Sepolia(rt.registry.ChainID)
	if err != nil {
		return out, NewError("unsupported_chain", err.Error())
	}
	var st stakingState
	head, err := rt.reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		var err error
		st, err = readStakingState(ctx, p, l, ws.Address)
		return err
	})
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			return out, apiErr
		}
		return out, mapChainAPIError(err)
	}
	out = StakingPosition{
		ETH: st.eth.String(), StETH: st.steth.String(), Shares: st.shares.String(), WstETH: st.wsteth.String(),
		Allowance: st.allowance.String(), StakeLimit: st.limit.String(), Paused: st.paused,
		StETHPerWstETH: st.rate.String(), Block: head.Number,
	}
	if out.History, err = a.reconcileStakingHistory(ctx, rt, ws.Address, head.Number); err != nil {
		return StakingPosition{}, err
	}
	return out, nil
}

// RequestStakingAction checks, simulates, reviews natively, and opens the
// browser wallet for one Lido action on Ethereum Sepolia.
func (a *API) RequestStakingAction(ctx context.Context, req StakingActionRequest) (WalletOperationInfo, error) {
	// DA-99: a pinned contract that changed on chain holds the venue until the user
	// acknowledges the watcher alert.
	if err := a.checkVenueHold(ctx, venueLido); err != nil {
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
	amount, err := core.ParseUnits(strings.TrimSpace(req.Amount))
	if err != nil || amount.IsZero() {
		return empty, NewError("invalid_amount", "Enter a positive amount.")
	}
	call, err := staking.Build(core.Sepolia, req.Action, ws.Address, amount)
	if err != nil {
		return empty, NewError("invalid_staking_action", "Choose stake, approve, wrap, or unwrap with a positive amount.")
	}
	rt, err := a.openChain(ctx, core.Sepolia)
	if err != nil {
		return empty, paymentError(err)
	}
	defer rt.close()
	l, err := staking.Sepolia(rt.registry.ChainID)
	if err != nil {
		return empty, NewError("unsupported_chain", err.Error())
	}
	n := amount.BigInt()
	// batch says a wrap goes to the wallet with its own exact approval in one atomic batch,
	// because the current allowance is not exactly the wrap amount.
	batch := false
	head, err := rt.reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {

		st, err := readStakingState(ctx, p, l, ws.Address)
		if err != nil {
			return err
		}
		switch req.Action {
		case staking.ActionStake:
			if st.paused {
				return NewError("staking_paused", "Lido staking is paused on Sepolia.")
			}
			if st.limit.Cmp(n) < 0 {
				return NewError("stake_limit", "That is above Lido's current stake limit.")
			}
			if st.eth.Cmp(n) < 0 {
				return NewError("insufficient_funds", "The wallet holds less ETH than that.")
			}
		case staking.ActionApprove, staking.ActionWrap:
			if st.steth.Cmp(n) < 0 {
				return NewError("insufficient_steth", "The wallet holds less stETH than that.")
			}
			batch = req.Action == staking.ActionWrap && st.allowance.Cmp(n) != 0
		case staking.ActionUnwrap:
			if st.wsteth.Cmp(n) < 0 {
				return NewError("insufficient_wsteth", "The wallet holds less wstETH than that.")
			}
		}
		return nil
	})
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			return empty, apiErr
		}
		return empty, mapChainAPIError(err)
	}
	client, simNote, err := a.tradeSimClient(ctx, rt, head)
	if err != nil {
		return empty, err
	}
	var res sim.TradeResult
	if batch {
		res, err = sim.SimulateApproveAndWrap(ctx, client, head, core.Sepolia, ws.Address, amount)
	} else {
		res, err = sim.SimulateStaking(ctx, client, head, core.Sepolia, ws.Address, req.Action, amount)
	}
	if err != nil {
		switch {
		case errors.Is(err, sim.ErrEffects):
			return empty, NewError("simulation_effects", "The simulated action did not have the expected effect. For a wrap, approve exactly the wrap amount first and wait for it to confirm.")
		case errors.Is(err, sim.ErrGasFunds):
			return empty, NewError("insufficient_funds", "Sepolia ETH is needed for the amount and gas.")
		case errors.Is(err, sim.ErrReverted):
			return empty, NewError("simulation_reverted", "The staking call reverted in simulation.")
		default:
			return empty, NewError("simulation_unavailable", "The RPC could not simulate this transaction.")
		}
	}
	browser, err := a.resolveWalletBrowser(ctx)
	if err != nil {
		return empty, err
	}
	asset := stakingAsset(req.Action)
	verb := map[string]string{staking.ActionStake: "Stake", staking.ActionApprove: "Approve for wrapping", staking.ActionWrap: "Wrap", staking.ActionUnwrap: "Unwrap"}[req.Action]
	outAsset := map[string]string{staking.ActionStake: "stETH", staking.ActionApprove: "", staking.ActionWrap: "wstETH", staking.ActionUnwrap: "stETH"}[req.Action]
	if batch {
		verb = "Approve and wrap"
	}
	msg := fmt.Sprintf("%s %s %s on Ethereum Sepolia.", verb, formatBaseString(amount.String(), 18), asset)
	if batch {
		msg += "\nOne atomic wallet batch: approve exactly this amount for wstETH, then wrap it."
	}
	if outAsset != "" {
		msg += fmt.Sprintf("\nSimulated to receive %s %s.", formatBaseString(res.AmountOut.String(), 18), outAsset)
	}
	msg += fmt.Sprintf("\nContract %s\nAccount %s", call.To.Checksum(), ws.Address.Checksum())
	reviewed := a.clock()
	profile := rt.profile
	rt.close()
	yes, err := a.prompter.Confirm(ctx, ConfirmRequest{
		Title: "Review Lido staking transaction", Message: msg,
		Detail:       fmt.Sprintf("%s at block %d. Maximum network fee %s ETH.", simNote, head.Number, formatBaseString(res.Fees.MaxTotalFeeWei.String(), 18)),
		ConfirmLabel: "Open wallet", CancelLabel: "Cancel",
	})
	if err != nil || !yes {
		return empty, NewError("approval_declined", "Staking transaction cancelled.")
	}
	if err := a.recheckWalletAction(ctx, reviewed, tradeReviewTTL, ws.Address, core.Sepolia, &profile, venueLido); err != nil {
		return empty, err
	}
	value, _ := core.UnitsFromBigInt(call.Value)
	summary := func(action string) walletbridge.CallSummary {
		return walletbridge.CallSummary{
			Kind: "stake_" + action, Asset: stakingAsset(action), Amount: amount.String(), Decimals: 18,
			Recipient: ws.Address.Checksum(), Token: l.StETH.Checksum(), Spender: l.WstETH.Checksum(),
		}
	}
	var operation string
	before := func(ctx context.Context, op walletbridge.Operation) error {
		operation = op.OperationID
		return a.store.BeginStaking(ctx, operation, ws.Address.Checksum(), req.Action, amount.String())
	}
	var op walletbridge.Operation
	if batch {
		approve, aErr := staking.Build(core.Sepolia, staking.ActionApprove, ws.Address, amount)
		if aErr != nil {
			return empty, NewError("invalid_staking_action", "Choose stake, approve, wrap, or unwrap with a positive amount.")
		}
		op, err = a.actionBridge.StartSendBatch(ctx, browser, walletbridge.SendBatchRequest{
			From: ws.Address.Checksum(), ChainID: core.Sepolia, BeforeOpen: before,
			Calls: []walletbridge.BatchCallSpec{
				{To: approve.To.Checksum(), Data: approve.Data, Summary: summary(staking.ActionApprove)},
				{To: call.To.Checksum(), ValueWei: value, Data: call.Data, Summary: summary(req.Action)},
			},
		})
	} else {
		op, err = a.actionBridge.StartSignTx(ctx, browser, walletbridge.SignTxRequest{
			ChainID: core.Sepolia, From: ws.Address.Checksum(), To: call.To.Checksum(), ValueWei: value, Data: call.Data,
			Summary: summary(req.Action), BeforeOpen: before,
		})
	}
	if err != nil {
		if operation != "" {
			_, _ = a.store.UpdateStaking(ctx, operation, "awaiting_wallet", "open_failed", "")
		}
		return empty, NewError("wallet_open_failed", "The browser wallet could not be opened.")
	}
	return WalletOperationInfo{OperationID: op.OperationID, Kind: string(op.Kind), MatchingCode: op.MatchingCode, TargetChainID: uint64(op.TargetChainID), ExpiresAtMs: op.ExpiresAt.UnixMilli()}, nil
}

func stakingAsset(action string) string {
	switch action {
	case staking.ActionStake:
		return "ETH"
	case staking.ActionUnwrap:
		return "wstETH"
	default:
		return "stETH"
	}
}

// recordStakingResult stores the wallet's answer for a staking operation. It
// reports false when the operation is not a staking action.
func recordStakingResult(ctx context.Context, a *API, r walletbridge.Result) (bool, error) {
	if a.store == nil || (r.Kind != walletbridge.KindSignTx && r.Kind != walletbridge.KindSendBatch) {
		return false, nil
	}
	status, hash := string(r.Status), ""
	if r.Status == walletbridge.StatusOK {
		var txHash [32]byte
		switch {
		case r.SignTx != nil:
			txHash = r.SignTx.TxHash
		case r.SendBatch != nil:
			txHash = r.SendBatch.TxHash
		}
		if txHash == ([32]byte{}) {
			status = "invalid_response"
		} else {
			status, hash = "submitted", hexutil.Encode(txHash[:])
		}
	}
	return a.store.UpdateStaking(ctx, r.OperationID, "awaiting_wallet", status, hash)
}

func (a *API) reconcileStakingHistory(ctx context.Context, rt *chainRuntime, owner core.Address, head uint64) ([]store.StakingActivity, error) {
	history, err := a.store.StakingHistory(ctx, owner.Checksum())
	if err != nil {
		return nil, err
	}
	for i, x := range history {
		if x.Status != "submitted" {
			continue
		}
		status, err := a.reconcileStaking(ctx, rt, owner, x, head)
		if err != nil {
			return nil, err
		}
		if status != x.Status {
			if _, err := a.store.UpdateStaking(ctx, x.Operation, x.Status, status, x.Hash); err != nil {
				return nil, err
			}
			history[i].Status = status
		}
	}
	return history, nil
}

// reconcilePendingStaking runs in the background engine and opens the chain
// only when the wallet has a submitted staking action.
func (a *API) reconcilePendingStaking(ctx context.Context, owner core.Address) error {
	history, err := a.store.StakingHistory(ctx, owner.Checksum())
	if err != nil {
		return err
	}
	pending := false
	for _, x := range history {
		pending = pending || x.Status == "submitted"
	}
	if !pending {
		return nil
	}
	rt, err := a.openChain(ctx, core.Sepolia)
	if err != nil {
		return err
	}
	defer rt.close()
	head, err := rt.reader.RunPass(ctx, func(context.Context, *read.ReadPass) error { return nil })
	if err != nil {
		return err
	}
	after, err := a.reconcileStakingHistory(ctx, rt, owner, head.Number)
	if err != nil {
		return err
	}
	for i, x := range after {
		if i < len(history) && history[i].Status != x.Status && a.notifier != nil {
			a.notifier.Notify(Notice{Kind: "staking.updated", Payload: struct{}{}})
			break
		}
	}
	return nil
}

// reconcileStaking confirms a submitted action only from a canonical receipt
// with two confirmations whose transaction matches the reviewed call exactly.
func (a *API) reconcileStaking(ctx context.Context, rt *chainRuntime, owner core.Address, x store.StakingActivity, head uint64) (string, error) {
	amt, err := core.ParseUnits(x.Amount)
	if err != nil {
		return "", err
	}
	call, err := staking.Build(core.Sepolia, x.Action, owner, amt)
	if err != nil {
		return "", err
	}
	raw, err := rt.rpc.Call(ctx, "eth_getTransactionReceipt", x.Hash)
	if err != nil {
		return "", err
	}
	var rc *types.Receipt
	if err = json.Unmarshal(raw, &rc); err != nil || rc == nil {
		return x.Status, nil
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
	if err != nil || tx.ChainId().Cmp(big.NewInt(int64(core.Sepolia))) != 0 || tx.Hash() != rc.TxHash {
		return "transaction_mismatch", nil
	}
	direct := bytes.Equal(sender.Bytes(), owner[:]) && tx.To() != nil && bytes.Equal(tx.To().Bytes(), call.To[:]) &&
		bytes.Equal(tx.Data(), call.Data) && tx.Value().Cmp(call.Value) == 0
	// A wrap sent with its approval as one atomic batch is not the plain wrap call. An
	// EIP-7702 account sends the batch itself, and a smart account (ERC-4337) has a bundler
	// send it, so the sender can be another address. The receipt must then hold the exact
	// approval and the wrap for the owner, checked below with the wrap's own events.
	batched := !direct && x.Action == staking.ActionWrap && tx.Value().Sign() == 0
	if !direct && !batched {
		return "transaction_mismatch", nil
	}
	if rc.Status != 1 {
		return "reverted", nil
	}
	l, err := staking.Sepolia(core.Sepolia)
	if err != nil {
		return "", err
	}
	logs := make([]staking.Log, 0, len(rc.Logs))
	for _, g := range rc.Logs {
		if g == nil || g.Removed {
			continue
		}
		var addr core.Address
		copy(addr[:], g.Address[:])
		var topics [][32]byte
		for _, t := range g.Topics {
			topics = append(topics, [32]byte(t))
		}
		logs = append(logs, staking.Log{Address: addr, Topics: topics, Data: g.Data})
	}
	if !staking.MatchesReceipt(l, x.Action, owner, amt, logs) ||
		(batched && !staking.MatchesReceipt(l, staking.ActionApprove, owner, amt, logs)) {
		return "receipt_mismatch", nil
	}
	return "confirmed", nil
}
