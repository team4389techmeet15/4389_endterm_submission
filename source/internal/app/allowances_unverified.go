package app

import (
	"context"
	"errors"
	"slices"

	"accesslayer/internal/chain/query"
	"accesslayer/internal/chain/quote"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/core"
	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
)

// Allowances on tokens that are not listed (DA-146). The listed tokens are verified before
// their allowances are read; any other token is only an address that emitted an Approval
// log for the account, so its allowances are shown as unverified, by token address, with no
// symbol, no amount for the model and no revoke.
//
// The pairs come from two sources (DA-147): the approvals the contract watcher recorded
// while it watched the wallet, which every provider serves because the watcher reads whole
// blocks, and a history search over every contract, which many providers refuse.

// maxUnverifiedReads bounds the allowance reads of unlisted tokens in one allowance read.
// shortcut: the pairs past it are not read and the result says so; page them if an account
// ever approves this many unlisted tokens.
const maxUnverifiedReads = 40

// unverifiedFinding is one non-zero allowance on a token that is not listed.
type unverifiedFinding struct {
	token, spender core.Address
	units          core.Units
}

// ownerAllowances is the any-token part of one allowance read. ran says that it ran.
// history is why the history search did not run or failed in this read (failRefused for a
// provider that refuses a log search naming no token), or empty.
type ownerAllowances struct {
	cursor   executionstore.ApprovalScan
	found    []executionstore.OwnerApproval
	findings []unverifiedFinding
	head     uint64
	ran      bool
	history  string
	// covered says that the walk of the wallet's transactions found every approval it sent.
	covered bool
	// skipped counts the pairs left unread past maxUnverifiedReads.
	skipped int
}

// historyComplete says that the history search covers every block up to the head of this
// read, or every block from the wallet's first transaction.
func (o ownerAllowances) historyComplete() bool {
	return o.history == "" && o.cursor.FromBlock == 0 && o.cursor.ToBlock == o.head
}

// complete says that the history is covered and every pair found was read.
func (o ownerAllowances) complete() bool {
	return o.ran && o.skipped == 0 && (o.covered || o.historyComplete())
}

// scanOwnerApprovals extends the any-token history search of owner by one read's budget. A
// provider that refuses it is remembered for the session and not asked again. Only a reorg
// or an ended context is returned as an error; any other failure is in out.history.
func (a *API) scanOwnerApprovals(ctx context.Context, pass *read.ReadPass, rt *chainRuntime, owner core.Address, window uint64) (ownerAllowances, error) {
	chainID, head := rt.registry.ChainID, pass.Head.Number
	out := ownerAllowances{ran: true, head: head, cursor: executionstore.ApprovalScan{ChainID: chainID, Owner: owner}}
	if _, refused := a.allowanceScan.noAnyToken.Load(rt.profile.ID); refused {
		out.history = failRefused
		return out, nil
	}
	cur, err := a.executionStore.GetOwnerApprovalScan(ctx, chainID, owner)
	fresh := errors.Is(err, store.ErrNotFound)
	if err != nil && !fresh {
		logCause("allowances of unlisted tokens", err)
		out.history = failUnavailable
		return out, nil
	}
	out.cursor.FromBlock, out.cursor.ToBlock, err = advanceApprovalScan(cur, fresh, head, window*approvalScanWindows, func(from, to uint64) error {
		found, err := query.ScanOwnerApprovals(ctx, pass, rt.rpc, owner, from, to, window)
		for _, f := range found {
			out.found = append(out.found, executionstore.OwnerApproval{Token: f.Token, Spender: f.Spender})
		}
		return err
	})
	if errors.Is(err, read.ErrReorg) || ctx.Err() != nil {
		return out, err
	}
	if err != nil {
		logCause("allowances of unlisted tokens", err)
		out.history, out.found = allowanceFailure(err), nil
		if out.history == failRefused {
			a.allowanceScan.noAnyToken.Store(rt.profile.ID, true)
		}
		return out, nil
	}
	return out, nil
}

// ownerAllowancesAt runs the history search (scanOwnerApprovals) and reads, at the pinned
// head, the allowance of every pair on a token that is not in the registry: the pairs the
// history search saved or found, and the approvals the contract watcher recorded. Only a
// reorg or an ended context is returned as an error.
// walked are the approvals the walk of the wallet's own transactions found (DA-148).
func (a *API) ownerAllowancesAt(ctx context.Context, pass *read.ReadPass, rt *chainRuntime, owner core.Address, window uint64, walked []executionstore.OwnerApproval) (ownerAllowances, error) {
	out, err := a.scanOwnerApprovals(ctx, pass, rt, owner, window)
	if err != nil {
		return out, err
	}
	chainID := rt.registry.ChainID
	saved, err := a.executionStore.ListOwnerApprovals(ctx, chainID, owner)
	if err != nil {
		logCause("allowances of unlisted tokens", err)
	}
	watched, err := a.store.ListWatchApprovalPairs(ctx, owner.Checksum(), uint64(chainID))
	if err != nil {
		logCause("allowances of unlisted tokens", err)
	}
	candidates := slices.Concat(saved, out.found, walked)
	for _, w := range watched {
		token, terr := core.ParseAddress(w[0])
		spender, serr := core.ParseAddress(w[1])
		if terr == nil && serr == nil && !token.IsZero() && !spender.IsZero() {
			candidates = append(candidates, executionstore.OwnerApproval{Token: token, Spender: spender})
		}
	}
	var pairs []executionstore.OwnerApproval
	for _, p := range candidates {
		if _, listed := rt.registry.ByAddress(p.Token); listed || slices.Contains(pairs, p) {
			continue
		}
		pairs = append(pairs, p)
	}
	for i, p := range pairs {
		if i == maxUnverifiedReads {
			out.skipped = len(pairs) - i
			break
		}
		// eth_call only: reading an unknown contract sends nothing and signs nothing.
		units, err := quote.ERC20Allowance(ctx, pass, p.Token, owner, p.Spender)
		if errors.Is(err, read.ErrReorg) || ctx.Err() != nil {
			return out, err
		}
		if err != nil || units.IsZero() {
			continue // not an ERC-20 after all, or nothing left to spend
		}
		out.findings = append(out.findings, unverifiedFinding{token: p.Token, spender: p.Spender, units: units})
	}
	return out, nil
}

// unverifiedScanView says how far the any-token part reached. HistoryRefused says that the
// provider does not allow the history search, so only the watcher's approvals count; Failed
// says that the history search failed in this read; Skipped counts the pairs left unread.
type unverifiedScanView struct {
	Incomplete       bool   `json:"incomplete"`
	HistoryRefused   bool   `json:"historyRefused,omitempty"`
	Failed           bool   `json:"failed,omitempty"`
	Skipped          int    `json:"skipped,omitempty"`
	ScannedFromBlock uint64 `json:"scannedFromBlock"`
	CheckedToBlock   uint64 `json:"checkedToBlock"`
}

// view is the any-token part for the Wallet panel.
func (o ownerAllowances) view() *unverifiedScanView {
	return &unverifiedScanView{Incomplete: !o.complete(), HistoryRefused: o.history == failRefused,
		Failed: o.history != "" && o.history != failRefused, Skipped: o.skipped,
		ScannedFromBlock: o.cursor.FromBlock, CheckedToBlock: o.cursor.ToBlock}
}
