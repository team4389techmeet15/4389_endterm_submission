package sim

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/core"
	"accesslayer/internal/xchain"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

// SimulateBridgeDeposit executes the canonical deposit with eth_simulateV1 and
// verifies both canonical bridge events before a wallet can see the call.
func SimulateBridgeDeposit(ctx context.Context, c read.Caller, h read.Head, owner core.Address, destination uint64, amount *big.Int) (TradeResult, error) {
	var out TradeResult
	call, err := xchain.BuildDeposit(core.Sepolia, destination, owner, amount)
	if err != nil {
		return out, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	payload := map[string]any{
		"blockStateCalls": []any{map[string]any{
			"calls": []any{map[string]any{
				"from": owner.LowerHex(), "to": call.To.LowerHex(),
				"data": hexutil.Encode(call.Data), "value": hexutil.EncodeBig(call.Value),
			}},
		}},
		"validation": false, "traceTransfers": false,
	}
	raw, err := c.Call(ctx, "eth_simulateV1", payload, hexutil.EncodeUint64(h.Number))
	if err != nil {
		return out, fmt.Errorf("%w: bridge simulation: %v", ErrUnavailable, err)
	}
	var blocks []simV1BlockResult
	if json.Unmarshal(raw, &blocks) != nil || len(blocks) != 1 || len(blocks[0].Calls) != 1 {
		return out, fmt.Errorf("%w: malformed bridge simulation", ErrUnavailable)
	}
	r := blocks[0].Calls[0]
	if r.Status != 1 {
		return out, ErrReverted
	}
	d, _ := xchain.DestinationFor(destination)
	bridgeEvent, portalEvent := false, false
	for _, g := range r.Logs {
		if len(g.Topics) == 0 {
			continue
		}
		var a core.Address
		copy(a[:], g.Address[:])
		t := [32]byte(g.Topics[0])
		bridgeEvent = bridgeEvent || (a == d.Bridge && t == xchain.TopicETHDeposit)
		portalEvent = portalEvent || (a == d.Portal && t == xchain.TopicTransactionDeposited)
	}
	if !bridgeEvent || !portalEvent {
		return out, fmt.Errorf("%w: canonical deposit events missing", ErrEffects)
	}
	out.Mode, out.BlockNumber, out.Warnings = ModeRPCSimulateV1, h.Number, rpcTrustedWarnings()
	out.AmountIn = new(big.Int).Set(amount)
	out.AmountOut = new(big.Int).Set(amount)
	out.GasUsed = []uint64{uint64(r.GasUsed)}
	prio, e := callBig(ctx, c, "eth_maxPriorityFeePerGas")
	if e != nil {
		prio = big.NewInt(1_000_000_000)
	}
	out.Fees, err = quoteFees(h.BaseFeeWei.BigInt(), prio, uint64(r.GasUsed))
	return out, err
}

func SimulateArbitrumDeposit(ctx context.Context, c read.Caller, h read.Head, owner core.Address, amount *big.Int, call xchain.Call) (TradeResult, error) {
	var out TradeResult
	if xchain.DecodeArbitrumDeposit(owner, amount, call) != nil {
		return out, ErrInvalidRequest
	}
	payload := map[string]any{
		"blockStateCalls": []any{map[string]any{"calls": []any{map[string]any{"from": owner.LowerHex(), "to": call.To.LowerHex(), "data": hexutil.Encode(call.Data), "value": hexutil.EncodeBig(call.Value)}}}},
		"validation":      false, "traceTransfers": false,
	}
	raw, err := c.Call(ctx, "eth_simulateV1", payload, hexutil.EncodeUint64(h.Number))
	if err != nil {
		return out, fmt.Errorf("%w: retryable simulation: %v", ErrUnavailable, err)
	}
	var blocks []simV1BlockResult
	if json.Unmarshal(raw, &blocks) != nil || len(blocks) != 1 || len(blocks[0].Calls) != 1 {
		return out, ErrUnavailable
	}
	r := blocks[0].Calls[0]
	if r.Status != 1 {
		return out, ErrReverted
	}
	seen := false
	for _, g := range r.Logs {
		if len(g.Topics) > 0 && [32]byte(g.Topics[0]) == xchain.TopicInboxMessageDelivered {
			seen = true
		}
	}
	if !seen {
		return out, fmt.Errorf("%w: InboxMessageDelivered missing", ErrEffects)
	}
	gas := uint64(r.GasUsed)
	out.Mode, out.BlockNumber, out.Warnings = ModeRPCSimulateV1, h.Number, rpcTrustedWarnings()
	out.AmountIn, out.AmountOut, out.GasUsed = new(big.Int).Set(call.Value), new(big.Int).Set(amount), []uint64{gas}
	prio, e := callBig(ctx, c, "eth_maxPriorityFeePerGas")
	if e != nil {
		prio = big.NewInt(1e9)
	}
	out.Fees, err = quoteFees(h.BaseFeeWei.BigInt(), prio, gas)
	return out, err
}
