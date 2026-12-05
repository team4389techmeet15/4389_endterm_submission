package sim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

// LPCall is one reviewed call in a LP simulation batch.
type LPCall struct {
	To       core.Address
	Data     []byte
	Value    *big.Int
	GasLimit uint64
}

// LPResult is the outcome of a LP batch simulation.
type LPResult struct {
	Mode        Mode
	BlockNumber uint64
	GasUsed     []uint64
	ReturnData  [][]byte
	Logs        [][]types.Log
	Fees        FeeQuote
	Warnings    []Warning
}

// SimulateLPBatch runs the calls in order inside one eth_simulateV1 block and
// fails if any call reverts. It never signs and never sends.
func SimulateLPBatch(ctx context.Context, c read.Caller, h read.Head, owner core.Address, calls []LPCall) (LPResult, error) {
	return SimulateLPBatchCap(ctx, c, h, owner, calls, GasCap)
}

// SimulateLPBatchCap is SimulateLPBatch with an explicit fee-quote gas cap. Only a Morpho
// vault deployment uses a cap above GasCap.
func SimulateLPBatchCap(ctx context.Context, c read.Caller, h read.Head, owner core.Address, calls []LPCall, gasCap uint64) (LPResult, error) {
	var out LPResult
	if len(calls) == 0 || owner.IsZero() {
		return out, ErrInvalidRequest
	}
	encoded := make([]any, 0, len(calls))
	for _, call := range calls {
		if call.To.IsZero() || len(call.Data) < 4 {
			return out, ErrInvalidRequest
		}
		gas := call.GasLimit
		if gas == 0 {
			gas = 3_000_000
		}
		item := map[string]any{
			"from": owner.LowerHex(),
			"to":   call.To.LowerHex(),
			"data": hexutil.Encode(call.Data),
			"gas":  hexutil.EncodeUint64(gas),
		}
		if call.Value != nil && call.Value.Sign() > 0 {
			item["value"] = hexutil.EncodeBig(call.Value)
		}
		encoded = append(encoded, item)
	}
	payload := map[string]any{
		"blockStateCalls": []any{map[string]any{"calls": encoded}},
		"validation":      false,
		"traceTransfers":  false,
	}
	block := hexutil.EncodeUint64(h.Number)
	raw, err := c.Call(ctx, "eth_simulateV1", payload, block)
	var remote *rpc.RemoteError
	if errors.As(err, &remote) && remote.Code == -32000 && ctx.Err() == nil {
		// A Sepolia RPC backend can briefly miss the pinned block after a
		// successful header read. Retry the identical read-only request once.
		raw, err = c.Call(ctx, "eth_simulateV1", payload, block)
	}
	if err != nil {
		return out, fmt.Errorf("%w: liquidity simulation: %v", ErrUnavailable, err)
	}
	var blocks []simV1BlockResult
	if json.Unmarshal(raw, &blocks) != nil || len(blocks) != 1 || len(blocks[0].Calls) != len(calls) {
		return out, fmt.Errorf("%w: malformed liquidity simulation", ErrUnavailable)
	}
	out.Mode = ModeRPCSimulateV1
	out.BlockNumber = h.Number
	out.Warnings = rpcTrustedWarnings()
	var totalGas uint64
	for i, r := range blocks[0].Calls {
		if r.Status != 1 {
			return out, fmt.Errorf("%w: liquidity step %d", ErrReverted, i)
		}
		out.GasUsed = append(out.GasUsed, uint64(r.GasUsed))
		out.ReturnData = append(out.ReturnData, append([]byte(nil), r.ReturnData...))
		out.Logs = append(out.Logs, r.Logs)
		totalGas += uint64(r.GasUsed)
	}
	prio, e := callBig(ctx, c, "eth_maxPriorityFeePerGas")
	if e != nil {
		prio = big.NewInt(1_000_000_000)
	}
	out.Fees, err = quoteFeesCap(h.BaseFeeWei.BigInt(), prio, totalGas, gasCap)
	return out, err
}
