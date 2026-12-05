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
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
	"accesslayer/internal/walletbridge"
	"accesslayer/internal/xchain"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

type BridgeDepositRequest struct {
	Destination string `json:"destination"`
	Amount      string `json:"amount"`
}
type BridgeTransfers struct {
	Transfers []store.BridgeTransfer `json:"transfers"`
}

func (a *API) GetBridgeTransfers(ctx context.Context, _ struct{}) (BridgeTransfers, error) {
	var out BridgeTransfers
	if err := a.requireStore(); err != nil {
		return out, err
	}
	ws, err := a.store.GetWalletState(ctx)
	if err != nil {
		return out, err
	}
	if ws == nil {
		return out, NewError("wallet_not_set", "Connect or watch a wallet.")
	}
	out.Transfers, err = a.store.BridgeHistory(ctx, ws.Address.Checksum())
	return out, err
}

func (a *API) RequestBridgeDeposit(ctx context.Context, req BridgeDepositRequest) (WalletOperationInfo, error) {
	// DA-99: a pinned contract that changed on chain holds the venue until the user
	// acknowledges the watcher alert.
	if err := a.checkVenueHold(ctx, venueBridge); err != nil {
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
	dest := xchain.BaseSepolia
	if strings.EqualFold(req.Destination, "OP Sepolia") || strings.EqualFold(req.Destination, "Optimism") {
		dest = xchain.OPSepolia
	} else if strings.EqualFold(req.Destination, "Arbitrum Sepolia") || strings.EqualFold(req.Destination, "Arbitrum") {
		dest = xchain.ArbitrumSepolia
	} else if !strings.EqualFold(req.Destination, "Base Sepolia") && !strings.EqualFold(req.Destination, "Base") {
		return empty, NewError("unsupported_destination", "Choose Base Sepolia, OP Sepolia, or Arbitrum Sepolia.")
	}
	amount, ok := new(big.Int).SetString(strings.TrimSpace(req.Amount), 10)
	if !ok {
		return empty, NewError("invalid_amount", "Enter the amount in wei.")
	}
	if amount.Sign() <= 0 || amount.BitLen() > 255 {
		return empty, NewError("invalid_amount", "Enter a positive amount of ETH.")
	}
	call, destBefore, rt, head, err := a.prepareBridgeDeposit(ctx, ws.Address, dest, amount)
	if err != nil {
		return empty, err
	}
	defer rt.close()
	d, _ := xchain.DestinationFor(dest)
	client, simNote, err := a.tradeSimClient(ctx, rt, head)
	if err != nil {
		return empty, err
	}
	var res sim.TradeResult
	if dest == xchain.ArbitrumSepolia {
		res, err = sim.SimulateArbitrumDeposit(ctx, client, head, ws.Address, amount, call)
	} else {
		res, err = sim.SimulateBridgeDeposit(ctx, client, head, ws.Address, dest, amount)
	}
	if err != nil {
		return empty, simulationFailure(err, "The canonical deposit could not be verified in simulation.")
	}
	reviewed := a.clock()
	profile := rt.profile
	rt.close()
	yes, err := a.prompter.Confirm(ctx, ConfirmRequest{Title: "Review cross-chain deposit", Message: fmt.Sprintf("Bridge %s ETH from Ethereum Sepolia to %s, to your same address.", formatBaseString(amount.String(), 18), d.Name), Detail: fmt.Sprintf("%s at block %d. Withdrawing back is not available in this app. Maximum network fee %s ETH.", simNote, head.Number, formatBaseString(res.Fees.MaxTotalFeeWei.String(), 18)), ConfirmLabel: "Open wallet", CancelLabel: "Cancel"})
	if err != nil || !yes {
		return empty, NewError("approval_declined", "Bridge deposit cancelled.")
	}
	if err := a.recheckWalletAction(ctx, reviewed, tradeReviewTTL, ws.Address, core.Sepolia, &profile, venueBridge); err != nil {
		return empty, err
	}
	browser, err := a.resolveWalletBrowser(ctx)
	if err != nil {
		return empty, err
	}
	// The signed value is the call value: on Arbitrum it also covers the
	// retryable submission cost and the L2 gas limit priced into the ticket.
	units, _ := core.UnitsFromBigInt(call.Value)
	var operation string
	op, err := a.actionBridge.StartSignTx(ctx, browser, walletbridge.SignTxRequest{From: ws.Address.Checksum(), To: call.To.Checksum(), ChainID: core.Sepolia, ValueWei: units, Data: call.Data, Summary: walletbridge.CallSummary{Kind: "bridge_deposit", Asset: "ETH", Amount: amount.String(), Decimals: 18, Recipient: ws.Address.Checksum(), Destination: d.Name}, BeforeOpen: func(ctx context.Context, op walletbridge.Operation) error {
		operation = op.OperationID
		return a.store.BeginBridge(ctx, ws.Address.Checksum(), store.BridgeTransfer{Operation: operation, DestChain: dest, Amount: amount.String(), BalanceBefore: destBefore.String(), Status: "awaiting_wallet", Calldata: hexutil.Encode(call.Data), Value: call.Value.String(), Asset: "ETH"})
	}})
	if err != nil {
		if operation != "" {
			_, _ = a.store.UpdateBridge(ctx, operation, "awaiting_wallet", "open_failed", "", 0)
		}
		return empty, NewError("wallet_open_failed", "The browser wallet could not be opened.")
	}
	return WalletOperationInfo{OperationID: op.OperationID, Kind: string(op.Kind), MatchingCode: op.MatchingCode, TargetChainID: uint64(op.TargetChainID), ExpiresAtMs: op.ExpiresAt.UnixMilli()}, nil
}

func recordBridgeResult(ctx context.Context, a *API, r walletbridge.Result) (bool, error) {
	if a.store == nil || (r.Kind != walletbridge.KindSignTx && r.Kind != walletbridge.KindSendBatch) {
		return false, nil
	}
	status, hash := string(r.Status), ""
	sent := int64(0)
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
			status, hash, sent = "submitted", hexutil.Encode(txHash[:]), a.now().UnixMilli()
		}
	}
	return a.store.UpdateBridge(ctx, r.OperationID, "awaiting_wallet", status, hash, sent)
}

// prepareBridgeDeposit checks the canonical bridge of dest on chain (paused, its other bridge
// and messenger, or the Arbitrum Inbox's bridge and fees) and the owner's balance, and builds
// the deposit call of amount to the owner's own address. It returns the destination balance
// before, and the open Sepolia runtime with its head, which the caller closes. The Wallet
// view and the bridge_deposit call draft share it.
func (a *API) prepareBridgeDeposit(ctx context.Context, owner core.Address, dest uint64, amount *big.Int) (xchain.Call, *big.Int, *chainRuntime, read.Head, error) {
	d, _ := xchain.DestinationFor(dest)
	destBefore, err := a.destinationBalance(ctx, dest, owner)
	if errors.As(err, new(turn.RecoverableError)) {
		return xchain.Call{}, nil, nil, read.Head{}, NewError("chain_profile_missing", "Add an RPC for "+d.Name+" in Settings > Network.")
	}
	if err != nil {
		return xchain.Call{}, nil, nil, read.Head{}, NewError("destination_rpc_unavailable", "The destination RPC did not answer.")
	}
	var call xchain.Call
	var l2GasPrice *big.Int
	if dest == xchain.ArbitrumSepolia {
		raw, e := a.destinationCall(ctx, dest, "eth_gasPrice")
		if e != nil {
			return xchain.Call{}, nil, nil, read.Head{}, NewError("destination_rpc_unavailable", "Arbitrum gas price is unavailable.")
		}
		var q string
		if json.Unmarshal(raw, &q) != nil {
			return xchain.Call{}, nil, nil, read.Head{}, NewError("destination_rpc_unavailable", "Arbitrum gas price is invalid.")
		}
		l2GasPrice, _ = new(big.Int).SetString(strings.TrimPrefix(q, "0x"), 16)
	} else {
		call, err = xchain.BuildDeposit(core.Sepolia, dest, owner, amount)
		if err != nil {
			return xchain.Call{}, nil, nil, read.Head{}, NewError("invalid_amount", "Enter a positive amount of ETH.")
		}
	}
	rt, err := a.openChain(ctx, core.Sepolia)
	if err != nil {
		return xchain.Call{}, nil, nil, read.Head{}, paymentError(err)
	}
	ok := false
	defer func() {
		if !ok {
			rt.close()
		}
	}()
	head, err := rt.reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		if dest == xchain.ArbitrumSepolia {
			paused, e := p.CallContract(ctx, d.Bridge, []byte{0x5c, 0x97, 0x5a, 0xbb})
			if e != nil {
				return e
			}
			if len(paused) != 32 || new(big.Int).SetBytes(paused).Sign() != 0 {
				return NewError("bridge_paused", "The Arbitrum Inbox is paused.")
			}
			bridge, e := p.CallContract(ctx, d.Bridge, []byte{0xe7, 0x8c, 0xea, 0x92})
			if e != nil {
				return e
			}
			if !bytes.Equal(bridge, append(make([]byte, 12), d.Portal[:]...)) {
				return NewError("bridge_changed", "The Arbitrum bridge configuration changed.")
			}
			feeData := append([]byte{0xa6, 0x6b, 0x32, 0x7d}, make([]byte, 32)...)
			feeData = append(feeData, p.Head.BaseFeeWei.BigInt().FillBytes(make([]byte, 32))...)
			fee, e := p.CallContract(ctx, d.Bridge, feeData)
			if e != nil || len(fee) != 32 {
				return NewError("bridge_fee_unavailable", "The retryable submission fee is unavailable.")
			}
			submission := new(big.Int).Mul(new(big.Int).SetBytes(fee), big.NewInt(2))
			maxGas := new(big.Int).Mul(l2GasPrice, big.NewInt(3))
			call, e = xchain.BuildArbitrumDeposit(core.Sepolia, owner, amount, xchain.RetryableFees{MaxSubmissionCost: submission, MaxFeePerGas: maxGas, GasLimit: 100000})
			if e != nil {
				return NewError("bridge_fee_invalid", "Arbitrum fee inputs exceeded the safety cap.")
			}
		} else {
			paused, e := p.CallContract(ctx, d.Bridge, []byte{0x5c, 0x97, 0x5a, 0xbb})
			if e != nil {
				return e
			}
			if len(paused) != 32 || new(big.Int).SetBytes(paused).Sign() != 0 {
				return NewError("bridge_paused", "The canonical bridge is paused.")
			}
			other, e := p.CallContract(ctx, d.Bridge, []byte{0xc8, 0x97, 0x01, 0xa2}) // otherBridge()
			if e != nil {
				return e
			}
			predeploy := mustDestinationAddress("0x4200000000000000000000000000000000000010")
			want := append(make([]byte, 12), predeploy[:]...)
			if !bytes.Equal(other, want) {
				return NewError("bridge_changed", "The canonical bridge configuration changed.")
			}
			messenger, e := p.CallContract(ctx, d.Bridge, []byte{0x3c, 0xb7, 0x47, 0xbf}) // messenger()
			if e != nil {
				return e
			}
			if !bytes.Equal(messenger, append(make([]byte, 12), d.Messenger[:]...)) {
				return NewError("bridge_changed", "The canonical messenger changed.")
			}
		}
		balance, e := p.Balance(ctx, owner)
		if e != nil {
			return e
		}
		if balance.BigInt().Cmp(call.Value) <= 0 {
			return NewError("insufficient_funds", "The wallet needs the amount plus Sepolia gas.")
		}
		return nil
	})
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) {
			return xchain.Call{}, nil, nil, read.Head{}, ae
		}
		return xchain.Call{}, nil, nil, read.Head{}, mapChainAPIError(err)
	}
	ok = true
	return call, destBefore, rt, head, nil
}

// recordBridgeCallResult updates the transfer row of a bridge call draft from its sign_call or
// send_calls answer. It does nothing for an operation that has no transfer row.
func recordBridgeCallResult(ctx context.Context, a *API, r walletbridge.Result) {
	if a.store == nil {
		return
	}
	status, hash, sent := string(r.Status), "", int64(0)
	if r.Status == walletbridge.StatusOK {
		var txHash [32]byte
		switch {
		case r.SignCall != nil:
			txHash = r.SignCall.TxHash
		case r.SendCalls != nil:
			txHash = r.SendCalls.TxHash
		}
		if txHash == ([32]byte{}) {
			status = "invalid_response"
		} else {
			status, hash, sent = "submitted", hexutil.Encode(txHash[:]), a.now().UnixMilli()
		}
	}
	_, _ = a.store.UpdateBridge(ctx, r.OperationID, "awaiting_wallet", status, hash, sent)
}
