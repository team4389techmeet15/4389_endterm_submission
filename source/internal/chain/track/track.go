// Package track performs local post-sign transaction verification (including
// strict EIP-7702 batch authorization checks), finality calculation with
// lagging-RPC non-regression, header-verified reorg detection, and bounded
// sender-nonce transaction recovery.
package track

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

const (
	// DefaultConfirmDepth is the confirmation depth required on non-devnet chains (Sepolia).
	DefaultConfirmDepth uint64 = 2

	// MaxScanBlocks is the hard upper bound on full-block reads performed by AtNonce
	// linear fallback scans.
	MaxScanBlocks uint64 = 64
)

var (
	// ErrInconsistent indicates the RPC answered inconsistently or for a different transaction.
	ErrInconsistent = errors.New("track: inconsistent RPC response")
	// ErrPostSignMismatch indicates the signed transaction differs from the approved payload.
	ErrPostSignMismatch = errors.New("track: signed transaction differs from approved payload")
	// ErrReorg indicates an included block is no longer canonical at its height.
	ErrReorg = errors.New("track: included block left canonical chain")
	// ErrScanLimitExceeded indicates a pruned-state linear nonce scan reached MaxScanBlocks.
	ErrScanLimitExceeded = errors.New("track: nonce scan exceeded max block limit")
)

// PostSignMismatchError wraps ErrPostSignMismatch with the exact list of differences.
type PostSignMismatchError struct {
	Diffs []string
}

func (e *PostSignMismatchError) Error() string {
	return fmt.Sprintf("%s: %s", ErrPostSignMismatch, strings.Join(e.Diffs, "; "))
}

func (e *PostSignMismatchError) Unwrap() error {
	return ErrPostSignMismatch
}

// Expected defines the approved transaction invariants locked before signing.
type Expected struct {
	Payload chain.Payload
	// AllowType4Batch enables EIP-7702 type-4 transactions strictly when every
	// authorization delegates Expected.Payload.From to the registered
	// EIP7702StatelessDeleGator on ChainID or chain 0 (batching.md:87).
	// Single non-batch payments must leave AllowType4Batch false.
	AllowType4Batch bool
}

// Verify checks tx against expectedHash and expected locked payload fields:
//   - tx.Hash() == expectedHash (else ErrInconsistent)
//   - ECDSA sender recovered locally via types.LatestSignerForChainID (never trusts RPC from)
//   - ChainID, From, To, Value, Data match expected.Payload
//   - Type-3 blob transactions are always rejected
//   - Type-4 SetCode transactions are rejected unless AllowType4Batch is true AND every
//     authorization names registry.EIP7702StatelessDeleGator, has ChainID 0 or expected.Payload.ChainID,
//     and recovers auth.Authority() == expected.Payload.From.
//
// Gas limit, fee cap, tip cap, and nonce are intentionally not rejected so user
// wallet fee edits and speed-ups settle cleanly.
func Verify(tx *types.Transaction, expectedHash common.Hash, expected Expected) (core.Address, []string, error) {
	if tx == nil || expectedHash == (common.Hash{}) || tx.Hash() != expectedHash {
		return core.Address{}, nil, ErrInconsistent
	}

	var diffs []string
	differ := func(format string, args ...any) {
		diffs = append(diffs, fmt.Sprintf(format, args...))
	}

	if err := expected.Payload.ChainID.Validate(); err != nil {
		differ("unsupported chain %d", uint64(expected.Payload.ChainID))
	}

	wantChain := new(big.Int).SetUint64(uint64(expected.Payload.ChainID))
	txChain := tx.ChainId()
	if txChain == nil || txChain.Sign() <= 0 || txChain.Cmp(wantChain) != 0 {
		differ("chain is %v, want %d", txChain, uint64(expected.Payload.ChainID))
	}

	var sender core.Address
	if txChain == nil || txChain.Sign() <= 0 {
		differ("sender cannot be recovered without valid chain id")
	} else {
		recovered, err := types.Sender(types.LatestSignerForChainID(txChain), tx)
		switch {
		case err != nil:
			differ("sender signature cannot be recovered")
		case core.Address(recovered) != expected.Payload.From:
			sender = core.Address(recovered)
			differ("sender is %s, want %s", sender.Checksum(), expected.Payload.From.Checksum())
		default:
			sender = core.Address(recovered)
		}
	}

	if tx.To() == nil || core.Address(*tx.To()) != expected.Payload.To {
		differ("recipient does not match approved target")
	}
	if tx.Value() == nil || tx.Value().Cmp(expected.Payload.Value.BigInt()) != 0 {
		differ("value does not match approved amount")
	}
	if !bytes.Equal(tx.Data(), expected.Payload.Data) {
		differ("calldata does not match approved payload")
	}

	switch tx.Type() {
	case types.BlobTxType:
		differ("unexpected type-3 blob transaction")
	case types.SetCodeTxType:
		if !expected.AllowType4Batch {
			differ("unexpected type-4 EIP-7702 authorization list")
		} else {
			delegator := common.Address(registry.FrameworkAddress(registry.EIP7702StatelessDeleGator))
			auths := tx.SetCodeAuthorizations()
			if len(auths) == 0 {
				differ("empty EIP-7702 authorization list")
			}
			for i, auth := range auths {
				if delegator == (common.Address{}) || auth.Address != delegator {
					differ("authorization %d names foreign delegator %s", i, auth.Address.Hex())
				}
				if !auth.ChainID.IsZero() && auth.ChainID.CmpUint64(uint64(expected.Payload.ChainID)) != 0 {
					differ("authorization %d chain id mismatch", i)
				}
				authSigner, err := auth.Authority()
				if err != nil || core.Address(authSigner) != expected.Payload.From {
					differ("authorization %d signer does not match sender", i)
				}
			}
		}
	}

	if len(diffs) > 0 {
		return sender, diffs, &PostSignMismatchError{Diffs: diffs}
	}
	return sender, nil, nil
}

// Fetch reads a transaction and its optional receipt using Wave A's read.Mined,
// mapping read.ErrInconsistent to ErrInconsistent.
func Fetch(ctx context.Context, caller read.Caller, hash common.Hash) (read.MinedTx, error) {
	m, err := read.Mined(ctx, caller, hash)
	if errors.Is(err, read.ErrInconsistent) {
		return read.MinedTx{}, fmt.Errorf("%w: %w", ErrInconsistent, err)
	}
	return m, err
}

// Finality represents how settled an included transaction is on chain.
type Finality string

const (
	Included  Finality = "included"
	Confirmed Finality = "confirmed"
	Final     Finality = "final"
)

// Profile configures settlement finality rules for one chain.
type Profile struct {
	ChainID      core.ChainID
	IsDevnet     bool
	ConfirmDepth uint64
}

// ProfileForChain returns the default settlement profile for Sepolia or Anvil.
func ProfileForChain(chainID core.ChainID) Profile {
	if chainID == core.Anvil {
		return Profile{
			ChainID:      chainID,
			IsDevnet:     true,
			ConfirmDepth: 0,
		}
	}
	return Profile{
		ChainID:      chainID,
		IsDevnet:     false,
		ConfirmDepth: DefaultConfirmDepth,
	}
}

// Settle computes finality for a transaction included at block `included`, given
// locally verified `head` and `finalized` heights (0 when finalized is unavailable).
// Devnet settles immediately to Final; elsewhere depth < ConfirmDepth (2) stays
// Included, finalized >= included reaches Final, and anything between is Confirmed.
func Settle(p Profile, included, head, finalized uint64) Finality {
	if p.IsDevnet || p.ChainID == core.Anvil {
		return Final
	}
	depth := p.ConfirmDepth
	if depth == 0 {
		depth = DefaultConfirmDepth
	}
	if head < included || head-included < depth {
		return Included
	}
	if included > 0 && finalized >= included {
		return Final
	}
	return Confirmed
}

// PreserveHigherState prevents a lagging RPC head from regressing an already
// achieved finality level (Final > Confirmed > Included).
func PreserveHigherState(current, candidate Finality) Finality {
	if finalityRank(candidate) < finalityRank(current) {
		return current
	}
	return candidate
}

func finalityRank(f Finality) int {
	switch f {
	case Included:
		return 1
	case Confirmed:
		return 2
	case Final:
		return 3
	default:
		return 0
	}
}

// VerifyBlockCanonical fetches the header at blockNumber, verifies Header.Hash()
// locally, and returns ErrReorg if the block vanished or its canonical hash
// differs from expectedHash.
func VerifyBlockCanonical(ctx context.Context, caller read.Caller, blockNumber uint64, expectedHash common.Hash) error {
	if caller == nil || blockNumber == 0 || expectedHash == (common.Hash{}) {
		return ErrInconsistent
	}
	raw, err := caller.Call(ctx, "eth_getBlockByNumber", hexutil.EncodeUint64(blockNumber), false)
	if err != nil {
		return err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return fmt.Errorf("%w: block %d disappeared", ErrReorg, blockNumber)
	}
	head, err := read.VerifyHeaderJSON(trimmed)
	if err != nil {
		return err
	}
	if head.Number != blockNumber || head.Hash != expectedHash {
		return fmt.Errorf("%w: block %d hash changed", ErrReorg, blockNumber)
	}
	return nil
}

// CheckReorg determines whether a previously recorded inclusion at
// (includedBlock, recordedBlockHash) has been reorged out of the canonical chain,
// or whether a missing/divergent receipt merely came from a lagging RPC node.
//
// Returns:
//   - moved=false, lagging=false, err=nil: receipt still matches recordedBlockHash
//   - moved=true,  lagging=false, err=nil: canonical header at includedBlock changed or vanished
//   - moved=false, lagging=true,  err=nil: canonical header at includedBlock still matches recordedBlockHash
func CheckReorg(
	ctx context.Context,
	caller read.Caller,
	includedBlock uint64,
	recordedBlockHash common.Hash,
	observedReceiptBlockHash *common.Hash,
) (moved bool, lagging bool, err error) {
	if includedBlock == 0 || recordedBlockHash == (common.Hash{}) {
		return false, false, nil
	}
	if observedReceiptBlockHash != nil && *observedReceiptBlockHash == recordedBlockHash {
		return false, false, nil
	}
	err = VerifyBlockCanonical(ctx, caller, includedBlock, recordedBlockHash)
	switch {
	case err == nil:
		return false, true, nil
	case errors.Is(err, ErrReorg):
		return true, false, nil
	default:
		return false, false, err
	}
}

// NonceLookup reports the result of searching for a sender's transaction at one nonce.
type NonceLookup struct {
	Tx        *types.Transaction
	Block     uint64
	ScannedTo uint64
	Truncated bool
}

// AtNonce locates sender's mined transaction with the given nonce after fromBlock.
// It first performs a binary search on eth_getTransactionCount(sender, block) to
// read only a single block's transactions, recovering every sender locally via
// ECDSA. If historical state is pruned, it falls back to a linear block scan
// strictly bounded by MaxScanBlocks (64).
func AtNonce(ctx context.Context, caller read.Caller, sender core.Address, nonce, fromBlock uint64) (NonceLookup, error) {
	if caller == nil || sender.IsZero() {
		return NonceLookup{}, ErrInconsistent
	}
	head, err := read.FetchVerifiedHeader(ctx, caller, "latest")
	if err != nil {
		return NonceLookup{}, err
	}
	latest := head.Number

	top, err := nonceAtTag(ctx, caller, sender, "latest")
	if err != nil {
		return NonceLookup{}, err
	}
	if top <= nonce {
		return NonceLookup{ScannedTo: latest}, nil
	}

	if fromBlock >= latest {
		tx, err := inBlock(ctx, caller, sender, nonce, latest)
		if err != nil {
			return NonceLookup{}, err
		}
		if tx != nil {
			return NonceLookup{Tx: tx, Block: latest, ScannedTo: latest}, nil
		}
		return NonceLookup{ScannedTo: latest}, nil
	}

	lo, hi := fromBlock, latest
	pruned := false
	for lo+1 < hi {
		mid := lo + (hi-lo)/2
		got, err := nonceAtTag(ctx, caller, sender, hexutil.EncodeUint64(mid))
		if err != nil {
			pruned = true
			break
		}
		if got > nonce {
			hi = mid
		} else {
			lo = mid
		}
	}

	var blockReads uint64
	if !pruned {
		blockReads++
		tx, err := inBlock(ctx, caller, sender, nonce, hi)
		if err != nil {
			return NonceLookup{}, err
		}
		if tx != nil {
			return NonceLookup{Tx: tx, Block: hi, ScannedTo: hi}, nil
		}
		// Handle edge case where the transaction was mined in fromBlock itself.
		if lo == fromBlock && fromBlock > 0 {
			blockReads++
			tx, err := inBlock(ctx, caller, sender, nonce, fromBlock)
			if err != nil {
				return NonceLookup{}, err
			}
			if tx != nil {
				return NonceLookup{Tx: tx, Block: fromBlock, ScannedTo: fromBlock}, nil
			}
		}
		// Fallback to bounded scan across remaining window if binary search missed.
		return scanRange(ctx, caller, sender, nonce, fromBlock+1, latest, MaxScanBlocks-blockReads)
	}

	return scanRange(ctx, caller, sender, nonce, lo+1, hi, MaxScanBlocks)
}

func scanRange(ctx context.Context, caller read.Caller, sender core.Address, nonce, start, end, budget uint64) (NonceLookup, error) {
	if start > end || budget == 0 {
		return NonceLookup{ScannedTo: end}, nil
	}
	truncated := false
	scanEnd := end
	if scanEnd-start+1 > budget {
		scanEnd = start + budget - 1
		truncated = true
	}
	for b := start; b <= scanEnd; b++ {
		tx, err := inBlock(ctx, caller, sender, nonce, b)
		if err != nil {
			return NonceLookup{ScannedTo: b - 1}, err
		}
		if tx != nil {
			return NonceLookup{Tx: tx, Block: b, ScannedTo: b}, nil
		}
	}
	if truncated {
		return NonceLookup{ScannedTo: scanEnd, Truncated: true}, ErrScanLimitExceeded
	}
	return NonceLookup{ScannedTo: scanEnd}, nil
}

func nonceAtTag(ctx context.Context, caller read.Caller, sender core.Address, blockTag string) (uint64, error) {
	raw, err := caller.Call(ctx, "eth_getTransactionCount", sender.LowerHex(), blockTag)
	if err != nil {
		return 0, err
	}
	var encoded string
	if err := json.Unmarshal(raw, &encoded); err != nil {
		return 0, ErrInconsistent
	}
	n, err := hexutil.DecodeUint64(encoded)
	if err != nil {
		return 0, ErrInconsistent
	}
	return n, nil
}

// inBlock fetches full transactions for block b and recovers each matching
// transaction's signer locally via ECDSA (never trusting RPC from fields).
func inBlock(ctx context.Context, caller read.Caller, sender core.Address, nonce, b uint64) (*types.Transaction, error) {
	raw, err := caller.Call(ctx, "eth_getBlockByNumber", hexutil.EncodeUint64(b), true)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var block struct {
		Transactions []json.RawMessage `json:"transactions"`
	}
	if err := json.Unmarshal(trimmed, &block); err != nil {
		return nil, ErrInconsistent
	}
	for _, txRaw := range block.Transactions {
		tx := new(types.Transaction)
		if err := tx.UnmarshalJSON(txRaw); err != nil {
			return nil, ErrInconsistent
		}
		if tx.Nonce() != nonce || tx.ChainId() == nil || tx.ChainId().Sign() <= 0 {
			continue
		}
		recovered, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
		if err == nil && core.Address(recovered) == sender {
			return tx, nil
		}
	}
	return nil, nil
}
