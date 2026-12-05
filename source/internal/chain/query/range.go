package query

import (
	"context"
	"encoding/json"
	"math/big"
	"sort"
	"strings"
	"time"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

// A time range read (activity between two timestamps). A plain RPC has no account
// history, so the range is turned into blocks by a binary search on verified headers, and
// token transfers of the registry's tokens come from address-filtered log queries.

// MaxRangeBlocks bounds one time range read: 30 days of 12-second Sepolia blocks. A longer
// range keeps its newest part and is marked incomplete.
const MaxRangeBlocks uint64 = 216_000

// transferTopic is the ERC-20 Transfer event.
const transferTopic = "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"

// HeaderAt reads and verifies block n's header.
func HeaderAt(ctx context.Context, rpc read.Caller, n uint64) (read.Head, error) {
	raw, err := rpc.Call(ctx, "eth_getBlockByNumber", hexutil.EncodeUint64(n), false)
	if err != nil {
		return read.Head{}, err
	}
	if isNull(raw) {
		return read.Head{}, read.ErrInconsistent
	}
	h, err := read.VerifyHeaderJSON(raw)
	if err != nil {
		return read.Head{}, err
	}
	if h.Number != n {
		return read.Head{}, read.ErrInconsistent
	}
	return h, nil
}

// BlockAtTime returns the first block at or below head whose timestamp is at or after t,
// or head.Number+1 when every block is older. Block times only grow, so a binary search
// needs about 25 header reads.
func BlockAtTime(ctx context.Context, rpc read.Caller, head read.Head, t time.Time) (uint64, error) {
	target := t.Unix()
	if target <= 0 {
		return 0, nil
	}
	if int64(head.TimeUnix) < target {
		return head.Number + 1, nil
	}
	lo, hi := uint64(0), head.Number
	for lo < hi {
		mid := lo + (hi-lo)/2
		h, err := HeaderAt(ctx, rpc, mid)
		if err != nil {
			return 0, err
		}
		if int64(h.TimeUnix) >= target {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo, nil
}

// RangeBlocks turns [since, until) into an inclusive block range at head. ok is false
// when the range holds no block. A range longer than MaxRangeBlocks keeps its newest part
// and reports clipped.
func RangeBlocks(ctx context.Context, rpc read.Caller, head read.Head, since, until time.Time) (from, to uint64, ok, clipped bool, err error) {
	if !since.IsZero() {
		if from, err = BlockAtTime(ctx, rpc, head, since); err != nil {
			return 0, 0, false, false, err
		}
	}
	to = head.Number
	if !until.IsZero() {
		end, err := BlockAtTime(ctx, rpc, head, until)
		if err != nil {
			return 0, 0, false, false, err
		}
		if end == 0 {
			return 0, 0, false, false, nil
		}
		to = end - 1
	}
	if from > to {
		return 0, 0, false, false, nil
	}
	if to-from+1 > MaxRangeBlocks {
		from, clipped = to-MaxRangeBlocks+1, true
	}
	return from, to, true, clipped, nil
}

// TokenTransfers reads the registry tokens' Transfer events from or to account in blocks
// from..to, in chunks of chunk blocks. A chunk the RPC refuses (an old range a node has
// pruned, or a rate limit) is skipped and reported as incomplete; the rows read stay.
func TokenTransfers(ctx context.Context, rpc read.Caller, tokens []registry.Token, account core.Address, from, to, chunk uint64) ([]Transaction, bool, error) {
	byAddr := map[string]registry.Token{}
	var addrs []string
	for _, t := range tokens {
		if t.Address.IsZero() {
			continue
		}
		byAddr[t.Address.LowerHex()] = t
		addrs = append(addrs, t.Address.LowerHex())
	}
	if len(addrs) == 0 || from > to {
		return nil, false, nil
	}
	if chunk == 0 {
		chunk = 1_000
	}
	acct := "0x000000000000000000000000" + strings.TrimPrefix(account.LowerHex(), "0x")
	seen := map[string]bool{}
	var out []Transaction
	incomplete := false
	times := map[uint64]time.Time{}
	for start := from; start <= to; start += chunk {
		end := min(start+chunk-1, to)
		// Public RPCs take at most ten addresses in one query.
		for g := 0; g < len(addrs); g += 10 {
			group := addrs[g:min(g+10, len(addrs))]
			for _, topics := range [][]any{{transferTopic, acct}, {transferTopic, nil, acct}} {
				raw, err := rpc.Call(ctx, "eth_getLogs", map[string]any{"fromBlock": hexutil.EncodeUint64(start), "toBlock": hexutil.EncodeUint64(end), "address": group, "topics": topics})
				if err != nil {
					if ctx.Err() != nil {
						return out, true, ctx.Err()
					}
					incomplete = true
					continue
				}
				var logs []struct {
					Address, BlockNumber, TransactionHash, LogIndex, Data string
					Topics                                                []string
					Removed                                               bool
				}
				if err := json.Unmarshal(raw, &logs); err != nil {
					return out, true, read.ErrBadResponse
				}
				for _, l := range logs {
					tok, known := byAddr[strings.ToLower(l.Address)]
					n, err := hexutil.DecodeUint64(l.BlockNumber)
					if !known || err != nil || l.Removed || n < start || n > end || len(l.Topics) != 3 || !isAddressTopic(l.Topics[1]) || !isAddressTopic(l.Topics[2]) || !strings.EqualFold(l.Topics[0], transferTopic) {
						continue
					}
					key := strings.ToLower(l.TransactionHash) + "/" + l.LogIndex
					if seen[key] {
						continue
					}
					seen[key] = true
					value, ok := new(big.Int).SetString(strings.TrimPrefix(l.Data, "0x"), 16)
					fromA, err1 := core.ParseAddress("0x" + l.Topics[1][len(l.Topics[1])-40:])
					toA, err2 := core.ParseAddress("0x" + l.Topics[2][len(l.Topics[2])-40:])
					units, err3 := core.UnitsFromBigInt(value)
					if !ok || err1 != nil || err2 != nil || err3 != nil {
						continue
					}
					if _, ok := times[n]; !ok {
						h, err := HeaderAt(ctx, rpc, n)
						if err != nil {
							incomplete = true
							continue
						}
						times[n] = time.Unix(int64(h.TimeUnix), 0).UTC()
					}
					out = append(out, Transaction{Hash: strings.ToLower(l.TransactionHash), From: fromA, To: toA, Asset: tok.Symbol, Units: units,
						Decimals: tok.Decimals, Block: n, Status: "confirmed", Time: times[n]})
				}
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Block > out[j].Block })
	return out, incomplete, nil
}

func isAddressTopic(t string) bool {
	return len(t) == 66 && strings.HasPrefix(strings.ToLower(t), "0x000000000000000000000000")
}
