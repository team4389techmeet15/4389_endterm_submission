package query

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"slices"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

// ScanApprovals returns the distinct spenders of token's Approval(owner, spender, value)
// logs in blocks from to to, in the order the scan met them, and the lowest block it
// covered. It asks for the logs with eth_getLogs in windows of at most window blocks,
// newest first, and never reads above the head of pass. A log outside its window, from
// another contract, for another owner or marked removed fails the scan.
//
// Trust limit: the logs come from the user's RPC with no proof, so an RPC can hide a
// spender. The caller reads each allowance at the pinned head, so an RPC cannot invent one.
func ScanApprovals(ctx context.Context, pass *read.ReadPass, caller read.Caller, token, owner core.Address, from, to uint64, window uint64) ([]core.Address, uint64, error) {
	if pass == nil || caller == nil || token.IsZero() || owner.IsZero() || window == 0 || from > to || to > pass.Head.Number {
		return nil, 0, ErrRefused
	}
	var ownerTopic common.Hash
	copy(ownerTopic[12:], owner[:])
	topics := []any{"0x" + hex.EncodeToString(registry.TopicApproval[:]), "0x" + hex.EncodeToString(ownerTopic[:])}
	var spenders []core.Address
	for hi := to; ; {
		lo := from
		if hi-from >= window {
			lo = hi - window + 1
		}
		raw, err := caller.Call(ctx, "eth_getLogs", map[string]any{
			"fromBlock": hexutil.EncodeUint64(lo),
			"toBlock":   hexutil.EncodeUint64(hi),
			"address":   token.LowerHex(),
			"topics":    topics,
		})
		if err != nil {
			return nil, 0, err
		}
		var logs []types.Log
		if err := json.Unmarshal(raw, &logs); err != nil {
			return nil, 0, read.ErrBadResponse
		}
		for _, lg := range logs {
			if lg.Removed || lg.BlockNumber < lo || lg.BlockNumber > hi || core.Address(lg.Address) != token ||
				len(lg.Topics) != 3 || lg.Topics[0] != common.Hash(registry.TopicApproval) || lg.Topics[1] != ownerTopic ||
				!bytes.Equal(lg.Topics[2][:12], make([]byte, 12)) {
				return nil, 0, read.ErrInconsistent
			}
			if len(lg.Data) != 32 {
				return nil, 0, read.ErrBadResponse
			}
			spender := core.Address(common.BytesToAddress(lg.Topics[2].Bytes()))
			if !spender.IsZero() && !slices.Contains(spenders, spender) {
				spenders = append(spenders, spender)
			}
		}
		if lo == from {
			return spenders, from, nil
		}
		hi = lo - 1
	}
}

// TokenApproval is one token and spender pair of an Approval(owner, spender, value) log.
type TokenApproval struct {
	Token   core.Address
	Spender core.Address
}

// ScanOwnerApprovals is ScanApprovals over every contract (DA-146): it returns the distinct
// token and spender pairs of Approval logs for owner in blocks from to to. Any contract can
// emit such a log, so a log that is not an ERC-20 Approval (an ERC-721 one has a third
// topic, a malformed one bad data) is skipped, not an error. A log outside its window, for
// another owner or event, or marked removed still fails the scan: the RPC answered wrong.
//
// Trust limit: as for ScanApprovals, and the tokens are not verified.
func ScanOwnerApprovals(ctx context.Context, pass *read.ReadPass, caller read.Caller, owner core.Address, from, to uint64, window uint64) ([]TokenApproval, error) {
	if pass == nil || caller == nil || owner.IsZero() || window == 0 || from > to || to > pass.Head.Number {
		return nil, ErrRefused
	}
	var ownerTopic common.Hash
	copy(ownerTopic[12:], owner[:])
	topics := []any{"0x" + hex.EncodeToString(registry.TopicApproval[:]), "0x" + hex.EncodeToString(ownerTopic[:])}
	var out []TokenApproval
	for hi := to; ; {
		lo := from
		if hi-from >= window {
			lo = hi - window + 1
		}
		raw, err := caller.Call(ctx, "eth_getLogs", map[string]any{
			"fromBlock": hexutil.EncodeUint64(lo),
			"toBlock":   hexutil.EncodeUint64(hi),
			"topics":    topics,
		})
		if err != nil {
			return nil, err
		}
		var logs []types.Log
		if err := json.Unmarshal(raw, &logs); err != nil {
			return nil, read.ErrBadResponse
		}
		for _, lg := range logs {
			if lg.Removed || lg.BlockNumber < lo || lg.BlockNumber > hi ||
				len(lg.Topics) < 2 || lg.Topics[0] != common.Hash(registry.TopicApproval) || lg.Topics[1] != ownerTopic {
				return nil, read.ErrInconsistent
			}
			if len(lg.Topics) != 3 || len(lg.Data) != 32 || !bytes.Equal(lg.Topics[2][:12], make([]byte, 12)) {
				continue
			}
			p := TokenApproval{Token: core.Address(lg.Address), Spender: core.Address(common.BytesToAddress(lg.Topics[2].Bytes()))}
			if !p.Spender.IsZero() && !p.Token.IsZero() && !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
		if lo == from {
			return out, nil
		}
		hi = lo - 1
	}
}
