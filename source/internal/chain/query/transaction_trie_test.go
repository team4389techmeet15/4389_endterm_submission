package query

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestTransactionRootMatchesGethVectors(t *testing.T) {
	// These roots were generated with go-ethereum v1.17.10 trie.NewStackTrie.
	for _, tc := range []struct {
		size int
		root string
	}{
		{0, "0x56e81f171bcc55a6ff8345e692c0f86e5b48e01b996cadc001622fb5e363b421"},
		{1, "0x7c688ffcdebd12d5f5fec8ce2f06e566aace1f4a8df44f6e6dd83307074cf690"},
		{2, "0xe004ae63aab6214aef5c67a713512859b8d4f3ba900733e8ae03eaf7302fd4d2"},
		{3, "0xa02047bfa8d4cd97beca71b5ce338e3708b71a27264e9992f97e87dfb1bb0273"},
		{128, "0xea61c77411490a5f5abf0aaf31a9aca736e110340f455a0d32fe5608896dc1a7"},
		{129, "0xa45ba635d5c7bd67d27e2c4d1de2d735690e54b3bd7c289eb8074b794c8fe605"},
		{257, "0xa4d7486c72619f17d8ededc2fa9e055295d2ee02eb6c45b1a265a2a2b1d803f2"},
	} {
		got := transactionRoot(transactionRootVector(tc.size))
		if got != common.HexToHash(tc.root) {
			t.Errorf("%d transactions: root %s, want %s", tc.size, got, tc.root)
		}
	}
}

func transactionRootVector(size int) types.Transactions {
	txs := make(types.Transactions, 0, size)
	recipient := common.Address{0xaa, 0xbb, 0xcc}
	for i := range size {
		nonce := uint64(i)
		var tx types.TxData
		switch i % 3 {
		case 0:
			tx = &types.LegacyTx{Nonce: nonce, Gas: 21_000, GasPrice: big.NewInt(4), Value: big.NewInt(int64(i)), V: big.NewInt(27), R: big.NewInt(6), S: big.NewInt(7)}
		case 1:
			tx = &types.DynamicFeeTx{ChainID: big.NewInt(31337), Nonce: nonce, Gas: 30_000, GasTipCap: big.NewInt(2), GasFeeCap: big.NewInt(5), To: &recipient, Value: big.NewInt(int64(i)), Data: []byte{0xde, 0xad}}
		case 2:
			tx = &types.AccessListTx{ChainID: big.NewInt(31337), Nonce: nonce, Gas: 21_000, GasPrice: big.NewInt(4), To: &recipient, Value: big.NewInt(int64(i)), AccessList: types.AccessList{{Address: recipient, StorageKeys: []common.Hash{{1}}}}}
		}
		txs = append(txs, types.NewTx(tx))
	}
	return txs
}
