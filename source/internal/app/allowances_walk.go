package app

import (
	"context"
	"encoding/json"
	"errors"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/core"
	"accesslayer/internal/store/executionstore"
	"accesslayer/internal/watch"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

// Approvals the wallet sent, found by walking its own transactions (DA-148). A log search
// over history fails on providers that limit log ranges, but every approval the wallet sent
// is in a block holding one of its transactions. The transaction count at a block says how
// many the wallet had sent by then, so a binary search finds the block of each nonce, and
// the block's receipts hold its Approval logs. It needs a provider that keeps old state.
// An approval by signature (permit) that someone else sent is not in these blocks, and a
// wallet with code can approve through others' transactions, so neither is covered.

// walkNoncesPerPass bounds the nonces one background pass walks: about 24 count reads and
// one receipts read each.
const walkNoncesPerPass = 8

// walkState is the walk of one wallet at the head of a read. total is the wallet's
// transaction count there; failure says why the walk could not read the chain, or is empty.
type walkState struct {
	ran     bool
	walk    executionstore.NonceWalk
	total   uint64
	hasCode bool
	failure string
}

// complete says that every transaction the wallet sent up to the head is walked.
func (w walkState) complete() bool {
	return w.ran && w.failure == "" && w.walk.Low == 0 && w.walk.Top >= w.total
}

// covers says that the walk found every approval the wallet sent: complete, for a wallet
// with no code.
func (w walkState) covers() bool { return w.complete() && !w.hasCode }

// walkStateAt reads the saved walk with the wallet's code and transaction count at head.
func (a *API) walkStateAt(ctx context.Context, caller read.Caller, chainID core.ChainID, owner core.Address, head uint64) walkState {
	var st walkState
	code, err := codeAt(ctx, caller, owner, head)
	if err == nil {
		st.total, err = nonceAt(ctx, caller, owner, head)
	}
	if err != nil {
		st.failure = allowanceFailure(err)
		return st
	}
	st.hasCode = len(code) > 0
	w, err := a.executionStore.GetNonceWalk(ctx, chainID, owner)
	if err == nil && w.Top <= st.total {
		st.ran, st.walk = true, w
	}
	return st
}

// walkNonces walks at most budget more nonces of owner and saves the progress and the
// approvals found: first the transactions sent since the walk was last extended, then
// older ones. A walk above the current count (a local network that restarted) starts
// again. A failed read keeps the nonces walked before it. It reads through caller at explicit
// blocks, so it needs no pinned pass and runs outside the chain gate.
func (a *API) walkNonces(ctx context.Context, caller read.Caller, chainID core.ChainID, owner core.Address, head uint64, budget int) (walkState, error) {
	st := a.walkStateAt(ctx, caller, chainID, owner, head)
	if st.failure != "" {
		return st, nil
	}
	n, w := st.total, st.walk
	if !st.ran {
		w = executionstore.NonceWalk{ChainID: chainID, Owner: owner, TopBlock: head}
	}
	var found []executionstore.WalkApproval
	readBlock := func(block uint64) error {
		got, err := blockApprovals(ctx, caller, owner, block)
		found = append(found, got...)
		return err
	}
	var err error
	if !st.ran && n > 0 {
		var b uint64
		if b, err = firstBlockAbove(ctx, caller, owner, n-1, 0, head); err == nil {
			if err = readBlock(b); err == nil {
				w.Low, w.LowBlock, w.Top, w.TopBlock = n-1, b, n, b
				budget--
			}
		}
	}
	for err == nil && w.Top < n && budget > 0 {
		var b uint64
		if b, err = firstBlockAbove(ctx, caller, owner, w.Top, w.TopBlock, head); err != nil {
			break
		}
		if b != w.TopBlock { // a block holding several of its transactions is read once
			if err = readBlock(b); err != nil {
				break
			}
		}
		w.Top, w.TopBlock = w.Top+1, b
		budget--
	}
	for err == nil && w.Low > 0 && budget > 0 {
		var b uint64
		if b, err = firstBlockAbove(ctx, caller, owner, w.Low-1, 0, w.LowBlock); err != nil {
			break
		}
		if b != w.LowBlock {
			if err = readBlock(b); err != nil {
				break
			}
		}
		w.Low, w.LowBlock = w.Low-1, b
		budget--
	}
	if errors.Is(err, read.ErrReorg) || ctx.Err() != nil {
		return st, err
	}
	if err != nil {
		logCause("allowance walk", err)
		st.failure = allowanceFailure(err)
	}
	if serr := a.executionStore.SaveNonceWalk(ctx, w, found, a.clock().UnixMilli()); serr != nil {
		return st, serr
	}
	st.ran, st.walk = true, w
	return st, nil
}

// firstBlockAbove returns the first block in lo..hi at whose end owner's transaction count
// is above k: the block of its transaction with nonce k. The count at hi must be above k.
func firstBlockAbove(ctx context.Context, caller read.Caller, owner core.Address, k, lo, hi uint64) (uint64, error) {
	for lo < hi {
		mid := lo + (hi-lo)/2
		n, err := nonceAt(ctx, caller, owner, mid)
		if err != nil {
			return 0, err
		}
		if n > k {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return hi, nil
}

// blockApprovals returns the ERC-20 Approval logs for owner in one block's receipts.
func blockApprovals(ctx context.Context, caller read.Caller, owner core.Address, block uint64) ([]executionstore.WalkApproval, error) {
	raw, err := caller.Call(ctx, "eth_getBlockReceipts", hexutil.EncodeUint64(block))
	if err != nil {
		return nil, err
	}
	var receipts []struct {
		Logs []watch.Log `json:"logs"`
	}
	if err := json.Unmarshal(raw, &receipts); err != nil {
		return nil, read.ErrBadResponse
	}
	var out []executionstore.WalkApproval
	for _, r := range receipts {
		for _, l := range r.Logs {
			if ap, ok := watch.DecodeApproval(l); ok && ap.Owner == owner && !ap.Spender.IsZero() && !ap.Token.IsZero() {
				out = append(out, executionstore.WalkApproval{Token: ap.Token, Spender: ap.Spender, Block: block})
			}
		}
	}
	return out, nil
}

// walkView is the walk for the Wallet panel (DA-148).
type walkView struct {
	Transactions uint64 `json:"transactions"`
	Walked       uint64 `json:"walked"`
	Complete     bool   `json:"complete"`
	HasCode      bool   `json:"hasCode,omitempty"`
	Failure      string `json:"failure,omitempty"`
}

func (w walkState) view() *walkView {
	v := &walkView{Transactions: w.total, Complete: w.complete(), HasCode: w.hasCode, Failure: w.failure}
	if w.ran {
		v.Walked = w.walk.Top - w.walk.Low
	}
	return v
}

// walkApprovals returns the approvals the walk saved for owner, or none.
func (a *API) walkApprovals(ctx context.Context, chainID core.ChainID, owner core.Address) []executionstore.OwnerApproval {
	got, err := a.executionStore.ListWalkApprovals(ctx, chainID, owner)
	if err != nil {
		logCause("allowance walk", err)
	}
	return got
}
