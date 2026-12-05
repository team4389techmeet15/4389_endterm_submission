package read

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// From Amsterdam the header's gasUsed is max(execution, state) gas, below the receipts'
// sum. Such a block verifies by its receiptsRoot; an older header must still equal the sum.
func TestAmsterdamHeaderGasUsedNeedNotEqualTheReceiptsSum(t *testing.T) {
	txs := types.Transactions{makeSignedTestTx(t, 11155111, 0), makeSignedTestTx(t, 11155111, 1)}
	verify := func(bal *common.Hash, tamper bool) error {
		h := &types.Header{Number: big.NewInt(7), Difficulty: big.NewInt(0), GasLimit: 60_000_000, GasUsed: 30_000,
			BaseFee: big.NewInt(8), TxHash: TransactionsRoot(txs), BlockAccessListHash: bal}
		receipts := make(types.Receipts, len(txs))
		for i, tx := range txs {
			receipts[i] = &types.Receipt{Type: tx.Type(), Status: types.ReceiptStatusSuccessful, CumulativeGasUsed: uint64(i+1) * 21_000,
				GasUsed: 21_000, TxHash: tx.Hash(), BlockNumber: big.NewInt(7), TransactionIndex: uint(i), Logs: []*types.Log{}}
		}
		h.ReceiptHash = ReceiptsRoot(receipts)
		hash := h.Hash()
		raws := make([]json.RawMessage, len(receipts))
		for i, r := range receipts {
			r.BlockHash = hash
			if tamper && i == 1 {
				r.Status = types.ReceiptStatusFailed
			}
			raws[i], _ = r.MarshalJSON()
		}
		raw, _ := json.Marshal(raws)
		_, err := VerifyBlockReceipts(context.Background(), nil, h, hash, txs, nil, raw, nil)
		return err
	}
	bal := common.HexToHash("0x01")
	if err := verify(&bal, false); err != nil {
		t.Fatalf("Amsterdam block: %v", err)
	}
	if err := verify(nil, false); !errors.Is(err, ErrInconsistent) {
		t.Fatalf("pre-Amsterdam block with gasUsed below the receipts' sum = %v, want ErrInconsistent", err)
	}
	if err := verify(&bal, true); !errors.Is(err, ErrInconsistent) {
		t.Fatalf("Amsterdam block with a changed receipt = %v, want ErrInconsistent", err)
	}
}
