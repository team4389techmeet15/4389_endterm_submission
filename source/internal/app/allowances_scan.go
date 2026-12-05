package app

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/watch"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

// How an allowance read copes with what each provider allows (DA-147): it learns the log
// range a provider accepts, checks each token on its own, bounds the history by the
// wallet's first transaction, and continues the history in the background.

// Why a token could not be checked in one read.
const (
	failRateLimited = "rate_limited" // the provider is limiting requests
	failRefused     = "refused"      // the provider refused this kind of request
	failUnavailable = "unavailable"  // any other failure; the cause is in the local log
)

// watchMinChunk is the smallest log range asked for after a provider refused a larger one.
const watchMinChunk = watch.MinChunk

// allowanceScanState is what allowance reads learn about the providers and the wallet in
// one app session.
type allowanceScanState struct {
	// windows holds the log range each RPC profile accepts, by profile ID.
	windows sync.Map
	// noAnyToken holds the profiles that refused a log search naming no token.
	noAnyToken sync.Map

	mu sync.Mutex
	// next is when the background may extend the scans again; done is the wallet and
	// profile whose scans the background finished.
	next time.Time
	done string
}

// allowanceFailure says why a token's read failed.
func allowanceFailure(err error) string {
	switch {
	case errors.Is(err, rpc.ErrRateLimited):
		return failRateLimited
	case providerRefused(err):
		return failRefused
	default:
		return failUnavailable
	}
}

// providerRefused reports an RPC answer that refuses the request itself: an HTTP 400 or
// 413, or a JSON-RPC error of a malformed or disallowed request. The chain client strips
// the provider's words, so this goes by status and code. A reverted call is not one.
func providerRefused(err error) bool {
	var status *rpc.HTTPStatusError
	var remote *rpc.RemoteError
	switch {
	case errors.As(err, &status):
		return status.StatusCode == 400 || status.StatusCode == 413
	case errors.As(err, &remote):
		return remote.Code == -32600 || remote.Code == -32602 || remote.Code == -32701
	}
	return false
}

// logWindow returns the log range rt's provider accepts, learning it on the first read of
// the session: it asks for the Approval logs of owner on the first listed token in the
// newest blocks, halving the range on each refusal down to watch.MinChunk. A failure that
// is not a refusal keeps the default for this read and learns nothing.
func (a *API) logWindow(ctx context.Context, pass *read.ReadPass, rt *chainRuntime, owner core.Address) uint64 {
	window, _ := approvalScanBudget(rt)
	if v, ok := a.allowanceScan.windows.Load(rt.profile.ID); ok {
		return min(window, v.(uint64))
	}
	var token core.Address
	for _, tok := range rt.registry.Tokens() {
		if !tok.IsNative() {
			token = tok.Address
			break
		}
	}
	head := pass.Head.Number
	if token.IsZero() || head == 0 {
		return window
	}
	var ownerTopic [32]byte
	copy(ownerTopic[12:], owner[:])
	for {
		_, err := rt.rpc.Call(ctx, "eth_getLogs", map[string]any{
			"fromBlock": hexutil.EncodeUint64(head - min(head, window-1)),
			"toBlock":   hexutil.EncodeUint64(head),
			"address":   token.LowerHex(),
			"topics":    []any{"0x" + hex.EncodeToString(registry.TopicApproval[:]), "0x" + hex.EncodeToString(ownerTopic[:])},
		})
		switch {
		case err == nil:
			a.allowanceScan.windows.Store(rt.profile.ID, window)
			return window
		case !providerRefused(err) && !watch.IsRangeError(err):
			return window
		case window <= watch.MinChunk:
			// Refused even at the smallest range: the searches below fail and say why.
			return window
		}
		window = max(window/2, watch.MinChunk)
	}
}

// nonceAt reads an account's transaction count at a block.
func nonceAt(ctx context.Context, caller read.Caller, account core.Address, block uint64) (uint64, error) {
	raw, err := caller.Call(ctx, "eth_getTransactionCount", account.LowerHex(), hexutil.EncodeUint64(block))
	if err != nil {
		return 0, err
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return 0, read.ErrBadResponse
	}
	n, err := hexutil.DecodeUint64(text)
	if err != nil {
		return 0, read.ErrBadResponse
	}
	return n, nil
}

// allowanceTickEvery is how often the background extends the allowance scans of the
// active wallet while one is incomplete, and allowanceTickTimeout bounds one pass.
const (
	allowanceTickEvery   = 2 * time.Minute
	allowanceTickTimeout = time.Minute
)

// allowanceTick extends the allowance history scans of the active wallet in the
// background (DA-147), so a later check is complete sooner. It reads logs only, no
// allowances, never queues behind a user action, and stops once every scan is complete
// for this wallet and profile.
func (a *API) allowanceTick(ctx context.Context) {
	if a.store == nil || a.executionStore == nil {
		return
	}
	now := a.clock()
	a.allowanceScan.mu.Lock()
	if now.Before(a.allowanceScan.next) {
		a.allowanceScan.mu.Unlock()
		return
	}
	a.allowanceScan.next = now.Add(allowanceTickEvery)
	a.allowanceScan.mu.Unlock()
	if a.userChainActive() {
		return
	}
	wallet, err := a.store.GetWalletState(ctx)
	if err != nil || wallet == nil {
		return
	}
	_, profile, err := a.activeChainProfile(ctx, 0)
	if err != nil {
		return
	}
	key := profile.ID + "/" + wallet.Address.LowerHex()
	a.allowanceScan.mu.Lock()
	done := a.allowanceScan.done == key
	a.allowanceScan.mu.Unlock()
	if done {
		return
	}
	pass, stop := context.WithTimeout(context.WithValue(ctx, backgroundChainKey{}, true), allowanceTickTimeout)
	defer stop()
	// The walk reads at explicit blocks, so it runs first and outside the chain gate: a user
	// action never waits for it.
	caller, closeRPC, err := a.openReadOnlyChainRPC(pass, profile.ChainID)
	if err != nil {
		return
	}
	head, err := blockNumber(pass, caller)
	var walk walkState
	if err == nil {
		walk, err = a.walkNonces(pass, caller, profile.ChainID, wallet.Address, head, walkNoncesPerPass)
	}
	closeRPC()
	if err != nil {
		logCause("background allowance walk", err)
		return
	}
	if walk.covers() {
		// Every approval the wallet sent is known: the log scans have nothing to add.
		a.allowanceScan.mu.Lock()
		a.allowanceScan.done = key
		a.allowanceScan.mu.Unlock()
		return
	}
	if a.userChainActive() {
		return
	}
	rt, err := a.openChainAtProfile(pass, profile.ChainID, &profile)
	if err != nil {
		return
	}
	defer rt.close()
	var tokens []registry.Token
	for _, tok := range rt.registry.Tokens() {
		if !tok.IsNative() {
			tokens = append(tokens, tok)
		}
	}
	complete, err := a.advanceAllowanceScans(pass, rt, wallet.Address, tokens)
	if err != nil {
		logCause("background allowance scan", err)
		return
	}
	if complete && walk.complete() {
		a.allowanceScan.mu.Lock()
		a.allowanceScan.done = key
		a.allowanceScan.mu.Unlock()
	}
}

// advanceAllowanceScans extends the scan of each listed token and the any-token scan by one
// read's budget in one pinned pass, saves them, and reports whether nothing is left to scan.
// It reads no allowances; the walk of DA-148 runs before it, outside the chain gate. A token
// that fails stays as it was.
func (a *API) advanceAllowanceScans(ctx context.Context, rt *chainRuntime, owner core.Address, tokens []registry.Token) (bool, error) {
	var results []tokenAllowances
	var others ownerAllowances
	_, err := rt.reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
		results = nil
		window := a.logWindow(ctx, pass, rt, owner)
		for _, tok := range tokens {
			r := tokenAllowances{token: tok}
			err := a.scanTokenApprovals(ctx, pass, rt, owner, &r, window)
			if errors.Is(err, read.ErrReorg) {
				return err
			}
			if err != nil {
				r.failure = allowanceFailure(err)
			}
			results = append(results, r)
		}
		var err error
		others, err = a.scanOwnerApprovals(ctx, pass, rt, owner, window)
		return err
	})
	if err != nil {
		return false, err
	}
	return a.saveAllowanceScans(ctx, results, others)
}

// blockNumber reads the latest block number.
func blockNumber(ctx context.Context, caller read.Caller) (uint64, error) {
	raw, err := caller.Call(ctx, "eth_blockNumber")
	if err != nil {
		return 0, err
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return 0, read.ErrBadResponse
	}
	n, err := hexutil.DecodeUint64(text)
	if err != nil {
		return 0, read.ErrBadResponse
	}
	return n, nil
}
