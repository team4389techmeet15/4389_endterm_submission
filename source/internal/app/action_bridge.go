package app

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"

	"accesslayer/internal/cctp"
	"accesslayer/internal/chain"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
	"accesslayer/internal/walletbridge"
	"accesslayer/internal/xchain"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

// Bridge call drafts (steps 10 and 11 of the lead's review of PR #22, Proposals DA-109 and
// DA-110). Both sign on Ethereum Sepolia and pay only the sender's own address on Base, OP or
// Arbitrum Sepolia. After ApproveDraft dispatches one, its transfer row is recorded, so the
// arrival watcher follows it as it follows a transfer from the Wallet view; the destination
// is read only through an RPC profile the user saved (C11).

// bridgeExtra is a bridge draft's data for its transfer row.
type bridgeExtra struct {
	Dest          uint64
	Asset         string
	Amount        string
	BalanceBefore string
	MinReceive    string `json:",omitempty"`
}

func hasBridges(p registry.Protocols) bool { return p.Bridges != nil }
func hasCCTP(p registry.Protocols) bool    { return p.CCTP != nil }

func init() {
	actionTable["bridge_deposit"] = actionSpec{
		help:   "bridge_deposit bridges amount ETH to the user's own address on destination_chain through its canonical bridge",
		fields: []string{"destination_chain", "amount"}, supported: hasBridges, build: buildBridgeDeposit, afterDispatch: recordBridgeDraft,
	}
	actionTable["cctp_send"] = actionSpec{
		help:   "cctp_send sends amount USDC to the user's own address on destination_chain by Circle CCTP",
		fields: []string{"destination_chain", "amount"}, supported: hasCCTP, build: buildCCTPSend, afterDispatch: recordBridgeDraft,
	}
}

// bridgeDestination maps destination_chain to its chain ID.
func bridgeDestination(name string) (uint64, bool) {
	dest, ok := map[string]uint64{"Base Sepolia": xchain.BaseSepolia, "OP Sepolia": xchain.OPSepolia, "Arbitrum Sepolia": xchain.ArbitrumSepolia}[name]
	return dest, ok
}

func buildBridgeDeposit(ctx context.Context, s *toolScope, env paymentEnv, _ registry.Protocols, args actionArgs) (builtAction, string, error) {
	dest, ok := bridgeDestination(args.Destination)
	if !ok || env.profile.ChainID != core.Sepolia {
		return builtAction{}, "", turn.RecoverableError{Code: "unsupported_destination", Data: map[string]any{"destinations": []string{"Base Sepolia", "OP Sepolia", "Arbitrum Sepolia"}}}
	}
	amount, handle, err := s.actionAmount(ctx, args.Amount, "ETH", 18)
	if err != nil {
		return builtAction{}, "", err
	}
	call, before, rt, _, err := s.api.prepareBridgeDeposit(ctx, env.sender, dest, amount.BigInt())
	if err != nil {
		return builtAction{}, "", recoverableOr(ctx, s, err)
	}
	rt.close()
	value, err := core.UnitsFromBigInt(call.Value)
	if err != nil {
		return builtAction{}, "", err
	}
	extra, err := json.Marshal(bridgeExtra{Dest: dest, Asset: "ETH", Amount: amount.BigInt().String(), BalanceBefore: before.String()})
	if err != nil {
		return builtAction{}, "", err
	}
	// The value goes only to the bridge (the engine refuses value to any other address). On
	// Arbitrum it also pays the retryable's submission cost and L2 gas, refunded if unused.
	return builtAction{
		Calls:    []chain.Payload{{ChainID: core.Sepolia, From: env.sender, To: call.To, Value: value, Data: call.Data}},
		Expected: execution.ExpectedEffects{NativeDebit: call.Value},
		Sends:    []callAmount{{call.Value, 18, "ETH"}}, Receives: []callAmount{{amount.BigInt(), 18, "ETH on " + args.Destination}},
		Asset: "ETH", Amount: amount.FormatDecimals(18), Extra: extra,
	}, handle, nil
}

func buildCCTPSend(ctx context.Context, s *toolScope, env paymentEnv, _ registry.Protocols, args actionArgs) (builtAction, string, error) {
	dest, domain, _, ok := cctpDestination(args.Destination)
	if !ok || env.profile.ChainID != core.Sepolia {
		return builtAction{}, "", turn.RecoverableError{Code: "unsupported_destination", Data: map[string]any{"destinations": []string{"Base Sepolia", "OP Sepolia", "Arbitrum Sepolia"}}}
	}
	amount, handle, err := s.actionAmount(ctx, args.Amount, "USDC", 6)
	if err != nil {
		return builtAction{}, "", err
	}
	n := amount.BigInt()
	before, err := s.api.destinationTokenBalance(ctx, dest, env.sender)
	if errors.As(err, new(turn.RecoverableError)) {
		return builtAction{}, "", err
	}
	if err != nil {
		return builtAction{}, "", turn.RecoverableError{Code: "destination_rpc_unavailable", Data: map[string]string{"destination": args.Destination}}
	}
	fee, err := s.api.cctpFee(ctx, domain, n)
	if err != nil {
		return builtAction{}, "", turn.RecoverableError{Code: "cctp_fee_unavailable"}
	}
	// Circle's fee is in USDC base units; the Wallet view allows 10% above it.
	maxFee := new(big.Int).Add(fee, new(big.Int).Div(fee, big.NewInt(10)))
	if maxFee.Sign() == 0 {
		maxFee.SetInt64(1)
	}
	if maxFee.Cmp(n) >= 0 {
		return builtAction{}, "", turn.RecoverableError{Code: "cctp_fee_too_high"}
	}
	burn, err := cctp.BuildBurn(core.Sepolia, cctp.Burn{Amount: n, DestinationDomain: domain, Owner: env.sender, MaxFee: maxFee, Finality: cctp.FastFinality})
	if err != nil {
		return builtAction{}, "", turn.RecoverableError{Code: "invalid_amount"}
	}
	approve, err := cctp.BuildApprove(core.Sepolia, n)
	if err != nil {
		return builtAction{}, "", turn.RecoverableError{Code: "invalid_amount"}
	}
	minimum := new(big.Int).Sub(n, maxFee)
	extra, err := json.Marshal(bridgeExtra{Dest: dest, Asset: "USDC", Amount: n.String(), BalanceBefore: before.String(), MinReceive: minimum.String()})
	if err != nil {
		return builtAction{}, "", err
	}
	return builtAction{
		Calls: []chain.Payload{
			{ChainID: core.Sepolia, From: env.sender, To: approve.To, Data: approve.Data},
			{ChainID: core.Sepolia, From: env.sender, To: burn.To, Data: burn.Data},
		},
		Expected: execution.ExpectedEffects{Debits: []execution.TokenDebit{{Token: approve.To, Amount: n}}, NativeDebit: new(big.Int)},
		Sends:    []callAmount{{n, 6, "USDC"}}, Receives: []callAmount{{minimum, 6, "USDC on " + args.Destination}},
		Asset: "USDC", Amount: amount.FormatDecimals(6), Extra: extra,
	}, handle, nil
}

// recordBridgeDraft records the transfer row of a dispatched bridge draft under its wallet
// operation, so the wallet's answer and the arrival watcher update it.
// shortcut: the row is written just after the wallet opened, so an answer faster than this
// write is not recorded on the row; the call action still tracks the transaction.
func recordBridgeDraft(ctx context.Context, a *API, cd *callDraft, op walletbridge.Operation) error {
	var x bridgeExtra
	if err := json.Unmarshal(cd.Extra, &x); err != nil {
		return err
	}
	last := cd.Calls[len(cd.Calls)-1]
	return a.store.BeginBridge(ctx, cd.Owner.Checksum(), store.BridgeTransfer{Operation: op.OperationID, DestChain: x.Dest, Amount: x.Amount,
		BalanceBefore: x.BalanceBefore, Status: "awaiting_wallet", Calldata: hexutil.Encode(last.Data), Value: last.Value.BigInt().String(),
		Asset: x.Asset, MinReceive: x.MinReceive})
}
