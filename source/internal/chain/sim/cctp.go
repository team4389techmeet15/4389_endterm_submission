package sim

import (
	"accesslayer/internal/cctp"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/core"
	"context"
	"encoding/json"
	"fmt"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"math/big"
)

// SimulateCCTPBurn simulates the burn at h. With approveFirst, the exact approval of the
// burn amount runs first in the same block, as when both go to the wallet as one batch.
func SimulateCCTPBurn(ctx context.Context, c read.Caller, h read.Head, owner core.Address, b cctp.Burn, approveFirst bool) (TradeResult, error) {
	var out TradeResult
	call, err := cctp.BuildBurn(core.Sepolia, b)
	if err != nil {
		return out, err
	}
	ownerW := append(make([]byte, 12), owner[:]...)
	messengerW := append(make([]byte, 12), cctp.Messenger[:]...)
	allow := append([]byte{0xdd, 0x62, 0xed, 0x3e}, ownerW...)
	allow = append(allow, messengerW...)
	calls := []any{map[string]any{"from": owner.LowerHex(), "to": cctp.USDC.LowerHex(), "data": hexutil.Encode(allow)}, map[string]any{"from": owner.LowerHex(), "to": call.To.LowerHex(), "data": hexutil.Encode(call.Data), "gas": "0x2dc6c0"}, map[string]any{"from": owner.LowerHex(), "to": cctp.USDC.LowerHex(), "data": hexutil.Encode(allow)}}
	if approveFirst {
		approve, err := cctp.BuildApprove(core.Sepolia, b.Amount)
		if err != nil {
			return out, err
		}
		calls[0] = map[string]any{"from": owner.LowerHex(), "to": approve.To.LowerHex(), "data": hexutil.Encode(approve.Data)}
	}
	payload := map[string]any{"blockStateCalls": []any{map[string]any{"calls": calls}}, "validation": false, "traceTransfers": false}
	raw, err := c.Call(ctx, "eth_simulateV1", payload, hexutil.EncodeUint64(h.Number))
	if err != nil {
		return out, fmt.Errorf("%w: cctp simulation: %v", ErrUnavailable, err)
	}
	var blocks []simV1BlockResult
	if json.Unmarshal(raw, &blocks) != nil || len(blocks) != 1 || len(blocks[0].Calls) != 3 {
		return out, ErrUnavailable
	}
	r := blocks[0].Calls[1]
	if blocks[0].Calls[0].Status != 1 || r.Status != 1 || blocks[0].Calls[2].Status != 1 {
		return out, ErrReverted
	}
	if len(blocks[0].Calls[2].ReturnData) != 32 || new(big.Int).SetBytes(blocks[0].Calls[2].ReturnData).Sign() != 0 {
		return out, fmt.Errorf("%w: allowance not cleared", ErrEffects)
	}
	transfer := [32]byte{0xdd, 0xf2, 0x52, 0xad, 0x1b, 0xe2, 0xc8, 0x9b, 0x69, 0xc2, 0xb0, 0x68, 0xfc, 0x37, 0x8d, 0xaa, 0x95, 0x2b, 0xa7, 0xf1, 0x63, 0xc4, 0xa1, 0x16, 0x28, 0xf5, 0x5a, 0x4d, 0xf5, 0x23, 0xb3, 0xef}
	burned := new(big.Int)
	for _, g := range r.Logs {
		if len(g.Topics) == 3 && [32]byte(g.Topics[0]) == transfer && len(g.Data) == 32 {
			var from core.Address
			copy(from[:], g.Topics[1][12:])
			if from == owner {
				burned.Add(burned, new(big.Int).SetBytes(g.Data))
			}
		}
	}
	if burned.Cmp(b.Amount) != 0 {
		return out, fmt.Errorf("%w: burn transfer mismatch", ErrEffects)
	}
	gas := uint64(r.GasUsed)
	out.GasUsed = []uint64{gas}
	if approveFirst {
		out.GasUsed = []uint64{uint64(blocks[0].Calls[0].GasUsed), gas}
		gas += uint64(blocks[0].Calls[0].GasUsed)
	}
	out.Mode, out.BlockNumber, out.Warnings = ModeRPCSimulateV1, h.Number, rpcTrustedWarnings()
	out.AmountIn, out.AmountOut = new(big.Int).Set(b.Amount), new(big.Int).Sub(b.Amount, b.MaxFee)
	prio, e := callBig(ctx, c, "eth_maxPriorityFeePerGas")
	if e != nil {
		prio = big.NewInt(1e9)
	}
	out.Fees, err = quoteFees(h.BaseFeeWei.BigInt(), prio, gas)
	return out, err
}
