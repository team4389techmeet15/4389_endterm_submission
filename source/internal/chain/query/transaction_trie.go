package query

import (
	"accesslayer/internal/chain/read"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func transactionRoot(txs types.Transactions) common.Hash {
	return read.TransactionsRoot(txs)
}
