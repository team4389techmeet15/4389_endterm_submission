// Package observe implements stateless, lock-free on-chain transaction
// observation, post-sign payload verification, user fee-edit preservation, and
// Lineage A reconciliation rules built over chain/read and chain/track.
package observe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/track"
	"accesslayer/internal/core"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

var (
	// ErrNotFound indicates the transaction hash is not currently known to the RPC.
	ErrNotFound = errors.New("chain observation: transaction not found")
	// ErrMismatch indicates the on-chain transaction differs from the reviewed approval.
	ErrMismatch = errors.New("chain observation: transaction differs from review")
	// ErrInvalid indicates a malformed or inconsistent RPC response.
	ErrInvalid = errors.New("chain observation: invalid RPC response")
	// ErrReorg indicates the block containing the transaction is no longer canonical.
	ErrReorg = errors.New("chain observation: transaction block changed")
	// ErrUnapprovedTransaction indicates an unapproved or duplicate signing by the sender.
	ErrUnapprovedTransaction = errors.New("chain observation: unapproved transaction detected")
)

// Status classifies an observed transaction's execution outcome.
type Status string

const (
	Pending   Status = "pending"
	Succeeded Status = "succeeded"
	Reverted  Status = "reverted"
)

// FeeQuote carries optional reviewed gas/fee bounds used only to flag FeeEdited
// and FeeAboveEstimate. Exceeding quoted fees never causes a verified tx to be rejected.
type FeeQuote struct {
	GasLimit    uint64
	MaxFee      core.Units
	PriorityFee core.Units
}

// Observation holds all verified on-chain facts for a transaction in either
// Pending or Mined (Succeeded / Reverted) state.
type Observation struct {
	Status            Status
	TxHash            [32]byte
	TxType            uint8
	Sender            core.Address
	Nonce             uint64
	BlockNumber       uint64
	BlockHash         common.Hash
	LatestBlock       uint64
	FinalizedBlock    uint64
	Confirmations     uint64
	Finality          track.Finality
	Finalized         bool
	GasUsed           uint64
	EffectiveGasPrice core.Units
	ActualFeeWei      core.Units
	Fee               core.Units // alias populated identically to ActualFeeWei
	GasLimit          uint64
	FeeCap            core.Units
	TipCap            core.Units
	SignedGasLimit    uint64
	SignedFeeCap      core.Units
	SignedTipCap      core.Units
	FeeEdited         bool
	FeeAboveEstimate  bool
	Logs              []*types.Log
	ReplacementHash   [32]byte
}

// Observer performs lock-free on-chain transaction observations via read.Caller.
type Observer struct {
	caller read.Caller
}

// New binds an Observer to a read-only chain RPC caller.
func New(caller read.Caller) (*Observer, error) {
	if caller == nil {
		return nil, ErrInvalid
	}
	return &Observer{caller: caller}, nil
}

// Observe verifies the chain ID, fetches the transaction and optional receipt
// via read.MinedWithHeads, verifies locked payload fields via track.Verify, and
// populates signed gas/fee fields on both Pending and Mined observations.
//
// User fee edits in MetaMask never cause rejection: if locked fields match,
// Observe succeeds and records FeeEdited along with the actual signed fee fields.
func (o *Observer) Observe(ctx context.Context, expected track.Expected, hash [32]byte, quote *FeeQuote) (Observation, error) {
	if o == nil || o.caller == nil || hash == ([32]byte{}) || expected.Payload.From.IsZero() {
		return Observation{}, ErrInvalid
	}
	if err := expected.Payload.ChainID.Validate(); err != nil {
		return Observation{}, fmt.Errorf("%w: %w", ErrMismatch, err)
	}
	if err := verifyRPCChainID(ctx, o.caller, expected.Payload.ChainID); err != nil {
		return Observation{}, err
	}

	txHash := common.Hash(hash)
	mined, err := read.MinedWithHeads(ctx, o.caller, txHash)
	if err != nil {
		if errors.Is(err, read.ErrNoBlock) {
			return Observation{}, fmt.Errorf("%w: %w", ErrReorg, err)
		}
		if errors.Is(err, read.ErrInconsistent) && strings.Contains(err.Error(), "does not match verified header at height") {
			return Observation{}, fmt.Errorf("%w: %w", ErrReorg, err)
		}
		if errors.Is(err, read.ErrInconsistent) || errors.Is(err, read.ErrBadResponse) || errors.Is(err, read.ErrHeaderHash) {
			return Observation{}, fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		return Observation{}, err
	}
	if mined.Tx == nil {
		return Observation{}, ErrNotFound
	}

	sender, _, err := track.Verify(mined.Tx, txHash, expected)
	if err != nil {
		if errors.Is(err, track.ErrInconsistent) {
			return Observation{}, fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		return Observation{}, fmt.Errorf("%w: %w", ErrMismatch, err)
	}

	obs, err := baseObservation(mined.Tx, sender, quote)
	if err != nil {
		return Observation{}, err
	}

	// Pending transaction: gas/fee fields and FeeEdited are fully populated!
	if mined.Receipt == nil {
		obs.Status = Pending
		return obs, nil
	}

	rec := mined.Receipt
	blockNum := rec.BlockNumber.Uint64()
	if blockNum == 0 {
		return Observation{}, fmt.Errorf("%w: zero receipt block number", ErrInvalid)
	}
	effPrice, err := core.UnitsFromBigInt(rec.EffectiveGasPrice)
	if err != nil {
		return Observation{}, fmt.Errorf("%w: invalid effective gas price", ErrInvalid)
	}
	actualFeeBig := new(big.Int).Mul(new(big.Int).SetUint64(rec.GasUsed), rec.EffectiveGasPrice)
	actualFee, err := core.UnitsFromBigInt(actualFeeBig)
	if err != nil {
		return Observation{}, fmt.Errorf("%w: fee overflow", ErrInvalid)
	}

	obs.BlockNumber = blockNum
	obs.BlockHash = rec.BlockHash
	obs.LatestBlock = mined.Latest
	obs.FinalizedBlock = mined.Finalized
	if mined.Latest >= blockNum {
		obs.Confirmations = mined.Latest - blockNum + 1
	} else {
		obs.Confirmations = 1
	}
	profile := track.ProfileForChain(expected.Payload.ChainID)
	obs.Finality = track.Settle(profile, blockNum, mined.Latest, mined.Finalized)
	obs.Finalized = obs.Finality == track.Final
	obs.GasUsed = rec.GasUsed
	obs.EffectiveGasPrice = effPrice
	obs.ActualFeeWei = actualFee
	obs.Fee = actualFee
	obs.Logs = rec.Logs

	switch rec.Status {
	case types.ReceiptStatusSuccessful:
		obs.Status = Succeeded
		return obs, nil
	case types.ReceiptStatusFailed:
		obs.Status = Reverted
		return obs, nil
	default:
		return Observation{}, fmt.Errorf("%w: unknown receipt status %d", ErrInvalid, rec.Status)
	}
}

// Find locates the sender's mined transaction at nonce after startBlock using
// track.AtNonce (binary search with pruned-state linear fallback capped at
// track.MaxScanBlocks = 64). When its locked fields differ from expected, it
// also returns that transaction as the replacement.
func (o *Observer) Find(ctx context.Context, expected track.Expected, nonce, startBlock uint64) (txHash [32]byte, replacement *types.Transaction, block uint64, err error) {
	if o == nil || o.caller == nil || expected.Payload.From.IsZero() {
		return [32]byte{}, nil, startBlock, ErrInvalid
	}
	if err := expected.Payload.ChainID.Validate(); err != nil {
		return [32]byte{}, nil, startBlock, fmt.Errorf("%w: %w", ErrMismatch, err)
	}
	lookup, err := track.AtNonce(ctx, o.caller, expected.Payload.From, nonce, startBlock)
	if err != nil {
		return [32]byte{}, nil, lookup.ScannedTo, err
	}
	if lookup.Tx == nil {
		return [32]byte{}, nil, lookup.ScannedTo, ErrNotFound
	}
	hash := [32]byte(lookup.Tx.Hash())
	if _, _, verifyErr := track.Verify(lookup.Tx, lookup.Tx.Hash(), expected); verifyErr != nil {
		return hash, lookup.Tx, lookup.Block, nil
	}
	return hash, nil, lookup.Block, nil
}

// baseObservation builds the common signed-transaction fields (including
// GasLimit, FeeCap, TipCap, FeeEdited, FeeAboveEstimate) for both Pending and
// Mined observations.
func baseObservation(tx *types.Transaction, sender core.Address, quote *FeeQuote) (Observation, error) {
	feeCap, err := core.UnitsFromBigInt(tx.GasFeeCap())
	if err != nil {
		return Observation{}, fmt.Errorf("%w: invalid fee cap", ErrInvalid)
	}
	tipCap, err := core.UnitsFromBigInt(tx.GasTipCap())
	if err != nil {
		return Observation{}, fmt.Errorf("%w: invalid tip cap", ErrInvalid)
	}

	obs := Observation{
		TxHash:         [32]byte(tx.Hash()),
		TxType:         tx.Type(),
		Sender:         sender,
		Nonce:          tx.Nonce(),
		GasLimit:       tx.Gas(),
		FeeCap:         feeCap,
		TipCap:         tipCap,
		SignedGasLimit: tx.Gas(),
		SignedFeeCap:   feeCap,
		SignedTipCap:   tipCap,
	}
	if quote != nil {
		if quote.GasLimit > 0 && tx.Gas() != quote.GasLimit {
			obs.FeeEdited = true
		}
		if !quote.MaxFee.IsZero() {
			if feeCap.Cmp(quote.MaxFee) != 0 {
				obs.FeeEdited = true
			}
			if feeCap.Cmp(quote.MaxFee) > 0 {
				obs.FeeAboveEstimate = true
			}
		}
		if !quote.PriorityFee.IsZero() && tipCap.Cmp(quote.PriorityFee) != 0 {
			obs.FeeEdited = true
		}
	}
	return obs, nil
}

func verifyRPCChainID(ctx context.Context, caller read.Caller, want core.ChainID) error {
	raw, err := caller.Call(ctx, "eth_chainId")
	if err != nil {
		return err
	}
	var chainText string
	if err := json.Unmarshal(raw, &chainText); err != nil {
		return ErrInvalid
	}
	chainID, err := hexutil.DecodeUint64(chainText)
	if err != nil || core.ChainID(chainID) != want {
		return ErrMismatch
	}
	return nil
}

func latestSenderNonce(ctx context.Context, caller read.Caller, sender core.Address) (uint64, error) {
	raw, err := caller.Call(ctx, "eth_getTransactionCount", sender.LowerHex(), "latest")
	if err != nil {
		return 0, err
	}
	var encoded string
	if err := json.Unmarshal(raw, &encoded); err != nil {
		return 0, ErrInvalid
	}
	n, err := hexutil.DecodeUint64(encoded)
	if err != nil {
		return 0, ErrInvalid
	}
	return n, nil
}

// VerifyPayload convenience helper builds a non-batch single-payment track.Expected.
func VerifyPayload(payload chain.Payload) track.Expected {
	return track.Expected{Payload: payload}
}

// IsDevnet reports whether chainID settles at once, without a finalized block.
func IsDevnet(chainID core.ChainID) bool { return track.ProfileForChain(chainID).IsDevnet }

// IsFinal reports whether a transaction included at block included is final on chainID,
// given verified head and finalized heights.
func IsFinal(chainID core.ChainID, included, head, finalized uint64) bool {
	return track.Settle(track.ProfileForChain(chainID), included, head, finalized) == track.Final
}
