package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/flash"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

func (a *API) flashProfile(ctx context.Context) (store.RPCProfile, error) {
	_, p, err := a.activeChainProfile(ctx, 0)
	if err == nil && p.ChainID == core.Anvil {
		dest, e := egress.ValidateRPCURL(p.SafeOrigin)
		if e != nil || dest.Class != egress.ClassLoopbackHTTP {
			return p, NewError("wrong_chain", "Choose a local Anvil RPC profile for the Sepolia fork.")
		}
	}
	return p, err
}
func (a *API) openFlash(ctx context.Context, chain core.ChainID) (*chainRuntime, error) {
	rt, err := a.openChain(ctx, chain)
	if err != nil || chain != core.Anvil {
		return rt, err
	}
	raw, e := rt.rpc.Call(ctx, "eth_getBlockByNumber", "0x0", false)
	if e == nil {
		gen, e := read.VerifyHeaderJSON(raw)
		if e == nil && gen.Hash == read.SepoliaGenesisHash {
			return rt, nil
		}
	}
	rt.close()
	return nil, NewError("wrong_fork", "The local Anvil node must fork Ethereum Sepolia.")
}

type FlashStatus struct {
	Chain    string           `json:"chain"`
	Receiver string           `json:"receiver"`
	Deployed bool             `json:"deployed"`
	Valid    bool             `json:"valid"`
	Block    uint64           `json:"block"`
	History  []store.FlashRun `json:"history"`
}

func (a *API) GetFlashStatus(ctx context.Context, _ struct{}) (FlashStatus, error) {
	var out FlashStatus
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
	receiver, err := flash.Create2Address(ws.Address, flash.CreationCode())
	if err != nil {
		return out, err
	}
	profile, err := a.flashProfile(ctx)
	if err != nil {
		return out, err
	}
	out.Chain = profile.ChainID.Name()
	out.Receiver = receiver.Checksum()
	rt, err := a.openFlash(ctx, profile.ChainID)
	if err != nil {
		return out, paymentError(err)
	}
	defer rt.close()
	var code []byte
	head, err := rt.reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		var e error
		code, e = p.Code(ctx, receiver)
		return e
	})
	if err != nil {
		return out, mapChainAPIError(err)
	}
	out.Block = head.Number
	out.Deployed = len(code) > 0
	out.Valid = bytes.Equal(code, flash.ExpectedRuntime(ws.Address))
	out.History, err = a.store.FlashHistory(ctx, ws.Address.Checksum(), profile.ChainID)
	return out, err
}

func (a *API) RequestFlashSetup(ctx context.Context, _ struct{}) (WalletOperationInfo, error) {
	// DA-99: a pinned contract that changed on chain holds the venue until the user
	// acknowledges the watcher alert.
	if err := a.checkVenueHold(ctx, venueFlash); err != nil {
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
	profile, err := a.flashProfile(ctx)
	if err != nil {
		return empty, err
	}
	if ws == nil || ws.Source != store.WalletSourceBridge || ws.ReportedChainID == nil || core.ChainID(*ws.ReportedChainID) != profile.ChainID {
		return empty, NewError("wallet_required", "Connect your browser wallet on "+profile.ChainID.Name()+".")
	}
	receiver, _ := flash.Create2Address(ws.Address, flash.CreationCode())
	rt, err := a.openFlash(ctx, profile.ChainID)
	if err != nil {
		return empty, paymentError(err)
	}
	defer rt.close()
	head, err := rt.reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		code, e := p.Code(ctx, receiver)
		if e != nil {
			return e
		}
		if len(code) > 0 {
			if bytes.Equal(code, flash.ExpectedRuntime(ws.Address)) {
				return NewError("already_deployed", "Flash loans are already set up.")
			}
			return NewError("receiver_mismatch", "The deterministic receiver address contains different code.")
		}
		return nil
	})
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) {
			return empty, ae
		}
		return empty, mapChainAPIError(err)
	}
	client, simNote, err := a.tradeSimClient(ctx, rt, head)
	if err != nil {
		return empty, err
	}
	res, simReceiver, err := sim.SimulateFlashDeploy(ctx, client, head, ws.Address, profile.ChainID)
	if err != nil || simReceiver != receiver {
		return empty, simulationFailure(err, "The receiver deployment could not be verified in simulation.")
	}
	reviewed := a.clock()
	profile = rt.profile
	rt.close()
	yes, err := a.prompter.Confirm(ctx, ConfirmRequest{Title: "Set up flash loans", Message: fmt.Sprintf("Deploy your immutable flash receiver at %s on %s.", receiver.Checksum(), profile.ChainID.Name()), Detail: fmt.Sprintf("%s at block %d. Maximum network fee %s ETH.", simNote, head.Number, formatBaseString(res.Fees.MaxTotalFeeWei.String(), 18)), ConfirmLabel: "Open wallet", CancelLabel: "Cancel"})
	if err != nil || !yes {
		return empty, NewError("approval_declined", "Flash setup cancelled.")
	}
	if err := a.recheckWalletAction(ctx, reviewed, tradeReviewTTL, ws.Address, profile.ChainID, &profile, venueFlash); err != nil {
		return empty, err
	}
	call, _, _ := flash.BuildDeploy(profile.ChainID, ws.Address, flash.CreationCode())
	browser, err := a.resolveWalletBrowser(ctx)
	if err != nil {
		return empty, err
	}
	var operation string
	op, err := a.actionBridge.StartSignTx(ctx, browser, walletbridge.SignTxRequest{From: ws.Address.Checksum(), To: call.To.Checksum(), ChainID: profile.ChainID, Data: call.Data, Summary: walletbridge.CallSummary{Kind: "flash_deploy", Asset: "FLASH", Amount: "0", Recipient: ws.Address.Checksum(), Receiver: receiver.Checksum()}, BeforeOpen: func(ctx context.Context, op walletbridge.Operation) error {
		operation = op.OperationID
		return a.store.BeginFlash(ctx, ws.Address.Checksum(), store.FlashRun{ChainID: profile.ChainID, Operation: operation, Kind: "deploy", Status: "awaiting_wallet", Receiver: receiver.Checksum(), Calldata: hexutil.Encode(call.Data)})
	}})
	if err != nil {
		if operation != "" {
			_, _ = a.store.UpdateFlash(ctx, operation, "awaiting_wallet", "open_failed", "", "")
		}
		return empty, NewError("wallet_open_failed", "The browser wallet could not be opened.")
	}
	return WalletOperationInfo{OperationID: op.OperationID, Kind: string(op.Kind), MatchingCode: op.MatchingCode, TargetChainID: uint64(op.TargetChainID), ExpiresAtMs: op.ExpiresAt.UnixMilli()}, nil
}

func recordFlashResult(ctx context.Context, a *API, r walletbridge.Result) (bool, error) {
	if a.store == nil || r.Kind != walletbridge.KindSignTx {
		return false, nil
	}
	status, hash := string(r.Status), ""
	if r.Status == walletbridge.StatusOK && r.SignTx != nil {
		status = "submitted"
		hash = hexutil.Encode(r.SignTx.TxHash[:])
	}
	return a.store.UpdateFlash(ctx, r.OperationID, "awaiting_wallet", status, hash, "")
}
