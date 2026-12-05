package read

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"accesslayer/internal/chain/rpc"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

// MinedTx holds a verified transaction lookup by hash.
// Tx is nil when the RPC knows no transaction with the hash.
// Receipt and Header are nil while the transaction is pending.
// Latest and Finalized are populated only by MinedWithHeads.
type MinedTx struct {
	Tx        *types.Transaction
	Receipt   *types.Receipt
	Header    *types.Header
	Latest    uint64
	Finalized uint64
}

// Mined fetches a transaction and its receipt by hash, retrying once on a
// boundary disagreement between tx mining status and receipt availability.
// It verifies local tx.Hash() == hash, cross-checks receipt TxHash, BlockHash,
// BlockNumber, and EffectiveGasPrice, verifies local Header.Hash() == receipt.BlockHash,
// and verifies the block's transactionsRoot and receiptsRoot against Header.TxHash
// and Header.ReceiptHash.
func Mined(ctx context.Context, caller Caller, hash common.Hash) (MinedTx, error) {
	return mined(ctx, caller, hash, false)
}

// MinedWithHeads performs Mined and additionally fetches locally hash-verified
// latest and finalized block headers to report confirmation depth.
func MinedWithHeads(ctx context.Context, caller Caller, hash common.Hash) (MinedTx, error) {
	return mined(ctx, caller, hash, true)
}

func isJSONNull(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func mined(ctx context.Context, caller Caller, hash common.Hash, withHeads bool) (MinedTx, error) {
	if caller == nil {
		return MinedTx{}, rpc.ErrEndpoint
	}
	hashHex := hash.Hex()

	var m MinedTx
	var blockHash *common.Hash
	var receiptRaw json.RawMessage

	for attempt := 1; ; attempt++ {
		results, err := callBatch(ctx, caller, []rpc.BatchCall{
			{Method: "eth_getTransactionByHash", Args: []any{hashHex}},
			{Method: "eth_getTransactionReceipt", Args: []any{hashHex}},
		})
		if err != nil {
			return MinedTx{}, err
		}
		if results[0].Err != nil {
			return MinedTx{}, results[0].Err
		}
		if results[1].Err != nil {
			return MinedTx{}, results[1].Err
		}
		txRaw := results[0].Result
		receiptRaw = results[1].Result
		if isJSONNull(txRaw) {
			return MinedTx{}, nil
		}

		tx := new(types.Transaction)
		if err := tx.UnmarshalJSON(txRaw); err != nil {
			return MinedTx{}, fmt.Errorf("%w: transaction decode: %w", ErrBadResponse, err)
		}
		if tx.Hash() != hash {
			return MinedTx{}, fmt.Errorf("%w: tx hash mismatch", ErrInconsistent)
		}

		var where struct {
			BlockHash *common.Hash `json:"blockHash"`
		}
		if err := json.Unmarshal(txRaw, &where); err != nil {
			return MinedTx{}, ErrBadResponse
		}
		m.Tx = tx
		blockHash = where.BlockHash

		// Both pending (blockHash == nil && receipt == null) OR both mined (blockHash != nil && receipt != null).
		if (blockHash == nil) == isJSONNull(receiptRaw) {
			break
		}
		if attempt == 2 {
			return MinedTx{}, fmt.Errorf("%w: tx and receipt disagree on mined state", ErrInconsistent)
		}
	}

	if blockHash == nil {
		return m, nil
	}

	rec := new(types.Receipt)
	if err := rec.UnmarshalJSON(receiptRaw); err != nil {
		return MinedTx{}, fmt.Errorf("%w: receipt decode: %w", ErrBadResponse, err)
	}
	switch {
	case rec.TxHash != hash:
		return MinedTx{}, fmt.Errorf("%w: receipt tx hash mismatch", ErrInconsistent)
	case rec.BlockHash != *blockHash:
		return MinedTx{}, fmt.Errorf("%w: receipt block hash differs from tx", ErrInconsistent)
	case rec.BlockNumber == nil || !rec.BlockNumber.IsUint64():
		return MinedTx{}, fmt.Errorf("%w: receipt missing uint64 block number", ErrInconsistent)
	case rec.EffectiveGasPrice == nil:
		return MinedTx{}, fmt.Errorf("%w: receipt missing effective gas price", ErrInconsistent)
	}
	m.Receipt = rec

	atTag := hexutil.EncodeUint64(rec.BlockNumber.Uint64())
	_, isBatch := caller.(BatchCaller)
	calls := []rpc.BatchCall{{Method: "eth_getBlockByNumber", Args: []any{atTag, true}}}
	blockReceiptsIdx := -1
	if isBatch {
		blockReceiptsIdx = len(calls)
		calls = append(calls, rpc.BatchCall{Method: "eth_getBlockReceipts", Args: []any{atTag}})
	}
	latestIdx, finalIdx := -1, -1
	if withHeads {
		latestIdx = len(calls)
		calls = append(calls, rpc.BatchCall{Method: "eth_getBlockByNumber", Args: []any{"latest", false}})
		finalIdx = len(calls)
		calls = append(calls, rpc.BatchCall{Method: "eth_getBlockByNumber", Args: []any{"finalized", false}})
	}
	results, err := callBatch(ctx, caller, calls)
	if err != nil {
		return MinedTx{}, err
	}

	if results[0].Err != nil {
		return MinedTx{}, results[0].Err
	}
	blockHeader, _, err := decodeFullHeader(results[0].Result)
	if err != nil {
		return MinedTx{}, err
	}
	m.Header = blockHeader
	if m.Header.Number.Uint64() != rec.BlockNumber.Uint64() || m.Header.Hash() != rec.BlockHash {
		return MinedTx{}, fmt.Errorf("%w: receipt block hash does not match verified header at height", ErrInconsistent)
	}

	txs, err := VerifyBlockTransactions(results[0].Result, m.Header, rec.BlockHash)
	if err != nil {
		return MinedTx{}, err
	}
	if rec.TransactionIndex >= uint(len(txs)) || txs[rec.TransactionIndex].Hash() != hash {
		return MinedTx{}, fmt.Errorf("%w: transaction not at receipt index in verified block", ErrInconsistent)
	}
	var prefetchedRaw json.RawMessage
	var prefetchedErr error
	if blockReceiptsIdx >= 0 {
		prefetchedRaw = results[blockReceiptsIdx].Result
		prefetchedErr = results[blockReceiptsIdx].Err
	}
	if _, err := VerifyBlockReceipts(ctx, caller, m.Header, rec.BlockHash, txs, rec, prefetchedRaw, prefetchedErr); err != nil {
		if errors.Is(err, ErrNoReceipt) {
			return MinedTx{}, fmt.Errorf("%w: %w", ErrInconsistent, err)
		}
		return MinedTx{}, err
	}

	if withHeads {
		if results[latestIdx].Err != nil {
			return MinedTx{}, results[latestIdx].Err
		}
		latestHeader, _, err := decodeFullHeader(results[latestIdx].Result)
		if err != nil {
			return MinedTx{}, err
		}
		m.Latest = latestHeader.Number.Uint64()

		if results[finalIdx].Err != nil {
			return MinedTx{}, results[finalIdx].Err
		}
		finHeader, _, err := decodeFullHeader(results[finalIdx].Result)
		if err != nil && !errors.Is(err, ErrNoBlock) {
			return MinedTx{}, err
		}
		if finHeader != nil {
			m.Finalized = finHeader.Number.Uint64()
		}
	}
	return m, nil
}
