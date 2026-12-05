package observe

import (
	"bytes"

	"accesslayer/internal/chain"
	"accesslayer/internal/core"

	"github.com/ethereum/go-ethereum/core/types"
)

// ReplacementKind names what took the nonce of a reviewed transaction in the
// wallet. The app never replaces a transaction itself (A-14).
type ReplacementKind string

const (
	// SpedUp is the reviewed payload signed again, usually with higher fees.
	SpedUp ReplacementKind = "sped_up"
	// CancelledInWallet is a zero-value send to the sender itself with no data,
	// which is how wallets cancel a pending transaction.
	CancelledInWallet ReplacementKind = "cancelled_in_wallet"
	// ReplacedByOther is any other transaction at the nonce.
	ReplacedByOther ReplacementKind = "replaced_by_other"
)

// ClassifyReplacementKind names the transaction tx that the sender's wallet
// signed at the nonce of the expected payload.
func ClassifyReplacementKind(expected chain.Payload, tx *types.Transaction, sender core.Address) ReplacementKind {
	if tx == nil || tx.To() == nil {
		return ReplacedByOther
	}
	to := core.Address(*tx.To())
	if tx.ChainId().Uint64() == uint64(expected.ChainID) && to == expected.To &&
		tx.Value().Cmp(expected.Value.BigInt()) == 0 && bytes.Equal(tx.Data(), expected.Data) {
		return SpedUp
	}
	if to == sender && tx.Value().Sign() == 0 && len(tx.Data()) == 0 {
		return CancelledInWallet
	}
	return ReplacedByOther
}
