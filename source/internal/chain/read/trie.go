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
	"github.com/ethereum/go-ethereum/crypto"
)

// ErrNoReceipt indicates the RPC returned null for a block's or transaction's receipts.
var ErrNoReceipt = errors.New("read: receipt unavailable")

// maxReceiptFallbackTxs bounds per-tx receipt fallback when an RPC does not implement eth_getBlockReceipts.
const maxReceiptFallbackTxs = 2048

// receiptFallbackBatchSize chunks per-tx eth_getTransactionReceipt fallback batches
// so large blocks stay within rpc.Client request/response caps and public RPC batch limits.
const receiptFallbackBatchSize = 32

// TransactionsRoot computes the Ethereum header transactionsRoot (MPT) for txs.
func TransactionsRoot(txs types.Transactions) common.Hash {
	trie := make(listTrie, 0, len(txs))
	return types.DeriveSha(txs, &trie)
}

// ReceiptsRoot computes the Ethereum header receiptsRoot (MPT) for receipts.
func ReceiptsRoot(receipts types.Receipts) common.Hash {
	trie := make(listTrie, 0, len(receipts))
	return types.DeriveSha(receipts, &trie)
}

// VerifyBlockTransactions decodes the full transactions array of a verified block JSON
// payload, cross-checks each transaction's hash/block/index metadata, and verifies that
// their Merkle-Patricia trie root equals h.TxHash.
func VerifyBlockTransactions(raw json.RawMessage, h *types.Header, hash common.Hash) (types.Transactions, error) {
	if h == nil || h.Number == nil || !h.Number.IsUint64() {
		return nil, ErrBadResponse
	}
	var body struct {
		Transactions []json.RawMessage `json:"transactions"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || body.Transactions == nil {
		return nil, ErrBadResponse
	}
	txs := make(types.Transactions, 0, len(body.Transactions))
	for i, rawTx := range body.Transactions {
		var tx types.Transaction
		if err := tx.UnmarshalJSON(rawTx); err != nil {
			return nil, ErrBadResponse
		}
		var meta struct {
			Hash  common.Hash     `json:"hash"`
			Block common.Hash     `json:"blockHash"`
			Num   *hexutil.Uint64 `json:"blockNumber"`
			Index *hexutil.Uint64 `json:"transactionIndex"`
		}
		if err := json.Unmarshal(rawTx, &meta); err != nil {
			return nil, ErrBadResponse
		}
		if meta.Hash != tx.Hash() || meta.Block != hash || meta.Num == nil || uint64(*meta.Num) != h.Number.Uint64() ||
			meta.Index == nil || uint64(*meta.Index) != uint64(i) {
			return nil, fmt.Errorf("%w: block transaction metadata mismatch", ErrInconsistent)
		}
		txs = append(txs, &tx)
	}
	if TransactionsRoot(txs) != h.TxHash {
		return nil, fmt.Errorf("%w: block transactionsRoot mismatch", ErrInconsistent)
	}
	return txs, nil
}

// VerifyBlockReceipts fetches (if not pre-fetched) and verifies all receipts of block h
// against h.ReceiptHash (receiptsRoot) and txs. When known is non-nil, it also verifies
// that known matches the verified block receipt at known.TransactionIndex.
func VerifyBlockReceipts(
	ctx context.Context,
	caller Caller,
	h *types.Header,
	hash common.Hash,
	txs types.Transactions,
	known *types.Receipt,
	prefetchedRaw json.RawMessage,
	prefetchedErr error,
) (types.Receipts, error) {
	if h == nil || h.Number == nil || !h.Number.IsUint64() {
		return nil, ErrBadResponse
	}
	if len(txs) == 0 {
		if known != nil {
			return nil, fmt.Errorf("%w: receipt claimed for empty block", ErrInconsistent)
		}
		if h.ReceiptHash != types.EmptyReceiptsHash {
			return nil, fmt.Errorf("%w: empty block receiptsRoot mismatch", ErrInconsistent)
		}
		if h.GasUsed != 0 {
			return nil, fmt.Errorf("%w: empty block header gasUsed %d != 0", ErrInconsistent, h.GasUsed)
		}
		return nil, nil
	}

	raw := prefetchedRaw
	err := prefetchedErr
	if raw == nil && err == nil {
		if caller == nil {
			return nil, rpc.ErrEndpoint
		}
		raw, err = caller.Call(ctx, "eth_getBlockReceipts", hexutil.EncodeUint64(h.Number.Uint64()))
	}

	var receipts types.Receipts
	switch {
	case err == nil && !isJSONNull(raw):
		var rawList []json.RawMessage
		if uErr := json.Unmarshal(raw, &rawList); uErr != nil {
			return nil, fmt.Errorf("%w: block receipts decode: %w", ErrBadResponse, uErr)
		}
		if len(rawList) != len(txs) {
			return nil, fmt.Errorf("%w: block receipts count %d differs from tx count %d", ErrInconsistent, len(rawList), len(txs))
		}
		receipts = make(types.Receipts, len(rawList))
		for i, item := range rawList {
			if isJSONNull(item) {
				return nil, fmt.Errorf("%w: null receipt in block receipts", ErrInconsistent)
			}
			r := new(types.Receipt)
			if uErr := r.UnmarshalJSON(item); uErr != nil {
				return nil, fmt.Errorf("%w: block receipt %d decode: %w", ErrBadResponse, i, uErr)
			}
			receipts[i] = r
		}
	case err == nil && isJSONNull(raw):
		return nil, ErrNoReceipt
	case isMethodUnsupported(err):
		// Fallback for RPCs that do not implement eth_getBlockReceipts: fetch every
		// transaction receipt in the already-TxHash-verified block and still enforce receiptsRoot.
		var fErr error
		receipts, fErr = fetchBlockReceiptsIndividually(ctx, caller, txs, known)
		if fErr != nil {
			return nil, fErr
		}
	default:
		return nil, err
	}

	if len(receipts) != len(txs) {
		return nil, fmt.Errorf("%w: receipts count mismatch", ErrInconsistent)
	}
	var prevCum uint64
	for i, r := range receipts {
		if r == nil || r.TxHash != txs[i].Hash() || r.BlockHash != hash ||
			r.BlockNumber == nil || r.BlockNumber.Cmp(h.Number) != 0 || r.TransactionIndex != uint(i) {
			return nil, fmt.Errorf("%w: block receipt %d metadata mismatch", ErrInconsistent, i)
		}
		if r.CumulativeGasUsed < prevCum || r.GasUsed != r.CumulativeGasUsed-prevCum {
			return nil, fmt.Errorf("%w: block receipt %d gasUsed %d disagrees with cumulativeGasUsed %d (prev %d)", ErrInconsistent, i, r.GasUsed, r.CumulativeGasUsed, prevCum)
		}
		prevCum = r.CumulativeGasUsed
	}
	// From Amsterdam (EIP-8037) the header's gasUsed is max(execution gas, state gas), not the
	// receipts' sum (go-ethereum v1.17.10 core.GasPool.Used); the receiptsRoot below still binds
	// every receipt's cumulativeGasUsed. Amsterdam headers carry blockAccessListHash (EIP-7928).
	if h.BlockAccessListHash == nil && prevCum != h.GasUsed {
		return nil, fmt.Errorf("%w: block receipts cumulativeGasUsed %d disagrees with header gasUsed %d", ErrInconsistent, prevCum, h.GasUsed)
	}
	if ReceiptsRoot(receipts) != h.ReceiptHash {
		return nil, fmt.Errorf("%w: block receiptsRoot mismatch", ErrInconsistent)
	}
	if known != nil {
		if known.TransactionIndex >= uint(len(receipts)) {
			return nil, fmt.Errorf("%w: receipt transactionIndex out of range", ErrInconsistent)
		}
		if !receiptConsensusEqual(receipts[known.TransactionIndex], known) {
			return nil, fmt.Errorf("%w: receipt disagrees with verified block receipt", ErrInconsistent)
		}
	}
	return receipts, nil
}

func isMethodUnsupported(err error) bool {
	if errors.Is(err, rpc.ErrMethod) {
		return true
	}
	var rem *rpc.RemoteError
	return errors.As(err, &rem) && rem.Code == -32601
}

func fetchBlockReceiptsIndividually(ctx context.Context, caller Caller, txs types.Transactions, known *types.Receipt) (types.Receipts, error) {
	if len(txs) == 1 && known != nil && known.TransactionIndex == 0 && known.TxHash == txs[0].Hash() {
		return types.Receipts{known}, nil
	}
	if len(txs) > maxReceiptFallbackTxs {
		return nil, fmt.Errorf("%w: block too large (%d txs) for receipt root fallback", ErrInconsistent, len(txs))
	}
	if caller == nil {
		return nil, rpc.ErrEndpoint
	}
	receipts := make(types.Receipts, len(txs))
	var calls []rpc.BatchCall
	var indices []int
	for i, tx := range txs {
		if known != nil && known.TransactionIndex == uint(i) && known.TxHash == tx.Hash() {
			receipts[i] = known
			continue
		}
		calls = append(calls, rpc.BatchCall{Method: "eth_getTransactionReceipt", Args: []any{tx.Hash().Hex()}})
		indices = append(indices, i)
	}
	for start := 0; start < len(calls); start += receiptFallbackBatchSize {
		end := min(start+receiptFallbackBatchSize, len(calls))
		results, err := callBatch(ctx, caller, calls[start:end])
		if err != nil {
			return nil, err
		}
		for j, res := range results {
			if res.Err != nil {
				return nil, res.Err
			}
			if isJSONNull(res.Result) {
				return nil, ErrNoReceipt
			}
			r := new(types.Receipt)
			if err := r.UnmarshalJSON(res.Result); err != nil {
				return nil, fmt.Errorf("%w: receipt decode: %w", ErrBadResponse, err)
			}
			receipts[indices[start+j]] = r
		}
	}
	return receipts, nil
}

func receiptConsensusEqual(a, b *types.Receipt) bool {
	if a == nil || b == nil {
		return false
	}
	if a.TxHash != b.TxHash || a.BlockHash != b.BlockHash || a.TransactionIndex != b.TransactionIndex ||
		a.GasUsed != b.GasUsed || a.Type != b.Type {
		return false
	}
	if a.BlockNumber == nil || b.BlockNumber == nil || a.BlockNumber.Cmp(b.BlockNumber) != 0 {
		return false
	}
	if (a.EffectiveGasPrice == nil) != (b.EffectiveGasPrice == nil) ||
		(a.EffectiveGasPrice != nil && a.EffectiveGasPrice.Cmp(b.EffectiveGasPrice) != 0) {
		return false
	}
	var encA, encB bytes.Buffer
	types.Receipts{a}.EncodeIndex(0, &encA)
	types.Receipts{b}.EncodeIndex(0, &encB)
	return bytes.Equal(encA.Bytes(), encB.Bytes())
}

// DeriveSha supplies prefix-free RLP indexes in lexicographic order.
type listTrie []trieLeaf

type trieLeaf struct {
	path  []byte
	value []byte
}

func (t *listTrie) Reset() {
	*t = (*t)[:0]
}

func (t *listTrie) Update(key, value []byte) error {
	path := make([]byte, 2*len(key))
	for i, b := range key {
		path[2*i], path[2*i+1] = b>>4, b&0xf
	}
	*t = append(*t, trieLeaf{path: path, value: bytes.Clone(value)})
	return nil
}

func (t *listTrie) Hash() common.Hash {
	if len(*t) == 0 {
		return types.EmptyTxsHash
	}
	return crypto.Keccak256Hash(trieNode(*t, 0))
}

func trieNode(leaves []trieLeaf, depth int) []byte {
	var body []byte
	first := leaves[0].path
	if len(leaves) == 1 {
		body = appendRLPBytes(body, compactPath(first[depth:], true))
		body = appendRLPBytes(body, leaves[0].value)
	} else if prefix := sharedPrefix(first, leaves[len(leaves)-1].path, depth); prefix > depth {
		body = appendRLPBytes(body, compactPath(first[depth:prefix], false))
		body = appendTrieChild(body, trieNode(leaves, prefix))
	} else {
		end := 0
		for nibble := byte(0); nibble < 16; nibble++ {
			start := end
			for end < len(leaves) && leaves[end].path[depth] == nibble {
				end++
			}
			if end == start {
				body = appendRLPBytes(body, nil)
			} else {
				body = appendTrieChild(body, trieNode(leaves[start:end], depth+1))
			}
		}
		// No RLP index is a prefix of another, so branches carry no value.
		body = appendRLPBytes(body, nil)
	}
	return encodeRLPList(body)
}

func sharedPrefix(first, last []byte, depth int) int {
	for depth < min(len(first), len(last)) && first[depth] == last[depth] {
		depth++
	}
	return depth
}

func compactPath(path []byte, leaf bool) []byte {
	encoded := make([]byte, len(path)/2+1)
	if leaf {
		encoded[0] = 0x20
	}
	if len(path)%2 != 0 {
		encoded[0] |= 0x10 | path[0]
		path = path[1:]
	}
	for i := 0; i < len(path); i += 2 {
		encoded[1+i/2] = path[i]<<4 | path[i+1]
	}
	return encoded
}

func appendTrieChild(dst, child []byte) []byte {
	if len(child) < common.HashLength {
		return append(dst, child...)
	}
	hash := crypto.Keccak256Hash(child)
	return appendRLPBytes(dst, hash[:])
}

func appendRLPBytes(dst, b []byte) []byte {
	if len(b) == 1 && b[0] < 0x80 {
		return append(dst, b[0])
	}
	dst = appendRLPHeader(dst, len(b), 0x80)
	return append(dst, b...)
}

func encodeRLPList(body []byte) []byte {
	out := make([]byte, 0, len(body)+9)
	out = appendRLPHeader(out, len(body), 0xc0)
	return append(out, body...)
}

func appendRLPHeader(dst []byte, n int, base byte) []byte {
	if n < 56 {
		return append(dst, base+byte(n))
	}
	var lenBuf [8]byte
	i := len(lenBuf)
	for v := uint64(n); v > 0; v >>= 8 {
		i--
		lenBuf[i] = byte(v)
	}
	lenSize := len(lenBuf) - i
	dst = append(dst, base+55+byte(lenSize))
	return append(dst, lenBuf[i:]...)
}
