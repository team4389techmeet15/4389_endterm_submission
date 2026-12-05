package sim

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/big"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/core"
	"accesslayer/internal/flash"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

func SimulateFlashDeploy(ctx context.Context, c read.Caller, h read.Head, owner core.Address, chain core.ChainID) (TradeResult, core.Address, error) {
	var out TradeResult
	call, receiver, err := flash.BuildDeploy(chain, owner, flash.CreationCode())
	if err != nil {
		return out, receiver, err
	}
	calls := []any{map[string]any{"from": owner.LowerHex(), "to": call.To.LowerHex(), "data": hexutil.Encode(call.Data), "gas": "0x1c9c380"}, map[string]any{"from": owner.LowerHex(), "to": receiver.LowerHex(), "data": "0x8da5cb5b", "gas": "0x186a0"}}
	payload := map[string]any{"blockStateCalls": []any{map[string]any{"calls": calls}}, "validation": false, "traceTransfers": false}
	raw, err := c.Call(ctx, "eth_simulateV1", payload, hexutil.EncodeUint64(h.Number))
	if err != nil {
		return out, receiver, fmt.Errorf("%w: flash deployment simulation: %v", ErrUnavailable, err)
	}
	var blocks []simV1BlockResult
	if json.Unmarshal(raw, &blocks) != nil || len(blocks) != 1 || len(blocks[0].Calls) != 2 {
		return out, receiver, fmt.Errorf("%w: malformed flash deployment simulation", ErrUnavailable)
	}
	if blocks[0].Calls[0].Status != 1 || blocks[0].Calls[1].Status != 1 {
		return out, receiver, ErrReverted
	}
	want := append(make([]byte, 12), owner[:]...)
	if !bytes.Equal(blocks[0].Calls[1].ReturnData, want) {
		return out, receiver, fmt.Errorf("%w: deployed owner mismatch", ErrEffects)
	}
	gas := uint64(blocks[0].Calls[0].GasUsed)
	out.Mode, out.BlockNumber, out.Warnings = ModeRPCSimulateV1, h.Number, rpcTrustedWarnings()
	out.GasUsed = []uint64{gas}
	prio, e := callBig(ctx, c, "eth_maxPriorityFeePerGas")
	if e != nil {
		prio = big.NewInt(1_000_000_000)
	}
	out.Fees, err = quoteFees(h.BaseFeeWei.BigInt(), prio, gas)
	return out, receiver, err
}

// SimulateFlashArb executes one reviewed plan and verifies a profit transfer
// to the owner with no borrow-token transfer out of the owner.
func SimulateFlashArb(ctx context.Context, c read.Caller, h read.Head, owner, receiver core.Address, p flash.Plan, chain core.ChainID) (TradeResult, error) {
	var out TradeResult
	call, err := flash.BuildRun(chain, receiver, p, 0)
	if err != nil {
		return out, err
	}
	payload := map[string]any{"blockStateCalls": []any{map[string]any{"calls": []any{map[string]any{"from": owner.LowerHex(), "to": call.To.LowerHex(), "data": hexutil.Encode(call.Data), "gas": "0x7a1200"}}}}, "validation": false, "traceTransfers": false}
	raw, err := c.Call(ctx, "eth_simulateV1", payload, hexutil.EncodeUint64(h.Number))
	if err != nil {
		return out, fmt.Errorf("%w: flash simulation: %v", ErrUnavailable, err)
	}
	var blocks []simV1BlockResult
	if json.Unmarshal(raw, &blocks) != nil || len(blocks) != 1 || len(blocks[0].Calls) != 1 {
		return out, fmt.Errorf("%w: malformed flash simulation", ErrUnavailable)
	}
	r := blocks[0].Calls[0]
	if r.Status != 1 {
		return out, ErrReverted
	}
	transfer := [32]byte{0xdd, 0xf2, 0x52, 0xad, 0x1b, 0xe2, 0xc8, 0x9b, 0x69, 0xc2, 0xb0, 0x68, 0xfc, 0x37, 0x8d, 0xaa, 0x95, 0x2b, 0xa7, 0xf1, 0x63, 0xc4, 0xa1, 0x16, 0x28, 0xf5, 0x5a, 0x4d, 0xf5, 0x23, 0xb3, 0xef}
	paid := new(big.Int)
	for _, g := range r.Logs {
		if len(g.Topics) != 3 || [32]byte(g.Topics[0]) != transfer || len(g.Data) != 32 {
			continue
		}
		var token, from, to core.Address
		copy(token[:], g.Address[:])
		copy(from[:], g.Topics[1][12:])
		copy(to[:], g.Topics[2][12:])
		if token == p.BorrowToken && from == receiver && to == owner {
			paid.Add(paid, new(big.Int).SetBytes(g.Data))
		}
		if token == p.BorrowToken && from == owner {
			return out, fmt.Errorf("%w: owner token outflow", ErrEffects)
		}
	}
	if paid.Cmp(p.MinProfit) < 0 {
		return out, fmt.Errorf("%w: profit transfer missing", ErrEffects)
	}
	gas := uint64(r.GasUsed)
	out.Mode, out.BlockNumber, out.Warnings = ModeRPCSimulateV1, h.Number, rpcTrustedWarnings()
	out.AmountIn, out.AmountOut, out.GasUsed = new(big.Int).Set(p.Amount), paid, []uint64{gas}
	prio, e := callBig(ctx, c, "eth_maxPriorityFeePerGas")
	if e != nil {
		prio = big.NewInt(1_000_000_000)
	}
	out.Fees, err = quoteFees(h.BaseFeeWei.BigInt(), prio, gas)
	return out, err
}
