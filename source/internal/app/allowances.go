package app

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"slices"
	"sync"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/query"
	"accesslayer/internal/chain/quote"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

// The Approval-log scan asks for at most approvalScanWindow blocks in one eth_getLogs call
// (less when the reader's log chunk is smaller), and covers at most approvalScanWindows
// windows of each token in one allowance read. Both are bounds chosen here, not metrics.
// A read that has not reached the token's first block reports the token as incomplete.
const (
	approvalScanWindow  uint64 = 10_000
	approvalScanWindows uint64 = 5
)

// allowanceFinding is one non-zero allowance read at the pass head.
type allowanceFinding struct {
	spender core.Address
	// name is the name of a pinned spender (spenderName), or empty.
	name  string
	units core.Units
}

// tokenAllowances is the allowance read of one token.
type tokenAllowances struct {
	token registry.Token
	// notDeployed says that the token has no code on this local network.
	notDeployed bool
	findings    []allowanceFinding
	// cursor is the scan range after this read, and found the spenders it met. head is
	// the block of this read.
	cursor executionstore.ApprovalScan
	found  []core.Address
	head   uint64
	// failure says why this token could not be checked in this read (failRateLimited,
	// failRefused, failUnavailable), or is empty. The other tokens' results stand (DA-147).
	failure string
	// covered says that the walk of the wallet's transactions found every approval it sent.
	covered bool
}

// complete says that the scan covers every block from the first one in which the token
// can have logs up to the head of this read, or the walk of the wallet's own transactions
// found every approval it sent (covered, DA-148).
func (t tokenAllowances) complete() bool {
	return t.failure == "" && (t.covered || t.cursor.FromBlock == 0 && t.cursor.ToBlock == t.head)
}

// allowanceRead is one allowance read: each token's result, the any-token part, and the walk
// of the wallet's own transactions (DA-148).
type allowanceRead struct {
	head   read.Head
	tokens []tokenAllowances
	others ownerAllowances
	walk   walkState
}

// readAllowancesAt reads the allowances of owner for each token in one pinned pass of rt:
// every pinned spender, every spender saved by earlier scans, and every spender of this
// read's scan. It saves the scan cursors after the pass. Every request goes through rt's
// egress endpoints, under the correlation ID of ctx. A token that fails is marked failed and
// the others are still read; after a rate limit the rest are not tried (DA-147). With
// unverified it also reads the allowances on tokens that are not listed (ownerAllowancesAt,
// DA-146).
func (a *API) readAllowancesAt(ctx context.Context, rt *chainRuntime, protocols registry.Protocols, owner core.Address, tokens []registry.Token, unverified bool) (allowanceRead, error) {
	var out allowanceRead
	head, err := rt.reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
		out = allowanceRead{}
		window := a.logWindow(ctx, pass, rt, owner)
		out.walk = a.walkStateAt(ctx, rt.rpc, rt.registry.ChainID, owner, pass.Head.Number)
		walked := a.walkApprovals(ctx, rt.registry.ChainID, owner)
		stop := ""
		for _, tok := range tokens {
			if stop != "" {
				out.tokens = append(out.tokens, tokenAllowances{token: tok, head: pass.Head.Number, failure: stop})
				continue
			}
			r, err := a.tokenAllowancesAt(ctx, pass, rt, protocols, owner, tok, window, walked)
			r.covered = out.walk.covers()
			if errors.Is(err, read.ErrReorg) || ctx.Err() != nil {
				return err
			}
			if err != nil {
				logCause("allowances of "+tok.Symbol, err)
				r = tokenAllowances{token: tok, head: pass.Head.Number, failure: allowanceFailure(err)}
				switch r.failure {
				case failRateLimited:
					stop = r.failure // the rest would be limited too
				case failRefused:
					// The next read asks for smaller ranges.
					a.allowanceScan.windows.Store(rt.profile.ID, max(window/2, watchMinChunk))
				}
			}
			out.tokens = append(out.tokens, r)
		}
		if !unverified {
			return nil
		}
		o, err := a.ownerAllowancesAt(ctx, pass, rt, owner, window, walked)
		if err != nil {
			return err
		}
		o.covered = out.walk.covers()
		out.others = o
		return nil
	})
	// Each finished token's scan is whole for its range, so it is saved even when a later
	// token fails: the next read goes on from there instead of repeating the same requests.
	if _, serr := a.saveAllowanceScans(ctx, out.tokens, out.others); serr != nil {
		return allowanceRead{}, serr
	}
	if err != nil {
		return allowanceRead{}, err
	}
	out.head = head
	return out, nil
}

// saveAllowanceScans saves each scan that this read finished and reports whether the
// background has nothing more to extend: every listed token complete, and the any-token
// history complete or refused by this provider.
func (a *API) saveAllowanceScans(ctx context.Context, tokens []tokenAllowances, others ownerAllowances) (bool, error) {
	now := a.clock().UnixMilli()
	settled := true
	for _, r := range tokens {
		if r.notDeployed {
			continue
		}
		if r.failure != "" {
			settled = false
			continue
		}
		if err := a.executionStore.SaveApprovalScan(ctx, r.cursor, r.found, now); err != nil {
			return false, err
		}
		settled = settled && r.complete()
	}
	if !others.ran {
		return settled, nil
	}
	if others.history == "" {
		if err := a.executionStore.SaveOwnerApprovalScan(ctx, others.cursor, others.found, now); err != nil {
			return false, err
		}
	}
	return settled && (others.covered || others.historyComplete() || others.history == failRefused), nil
}

// walked are the approvals the walk of the wallet's own transactions found (DA-148); those on
// tok are read like the spenders the scans found.
func (a *API) tokenAllowancesAt(ctx context.Context, pass *read.ReadPass, rt *chainRuntime, protocols registry.Protocols, owner core.Address, tok registry.Token, window uint64, walked []executionstore.OwnerApproval) (tokenAllowances, error) {
	out := tokenAllowances{token: tok}
	// A plain local network can lack a registry token, as in a balance read.
	if rt.registry.ChainID == core.Anvil {
		code, err := pass.Code(ctx, tok.Address)
		if err != nil {
			return out, err
		}
		if len(code) == 0 {
			out.notDeployed = true
			return out, nil
		}
	}
	if err := pass.VerifyToken(ctx, rt.registry, tok); err != nil {
		return out, err
	}
	if err := a.scanTokenApprovals(ctx, pass, rt, owner, &out, window); err != nil {
		return out, err
	}
	saved, err := a.executionStore.ListApprovalSpenders(ctx, rt.registry.ChainID, owner, tok.Address)
	if err != nil {
		return out, err
	}
	for _, w := range walked {
		if w.Token == tok.Address {
			saved = append(saved, w.Spender)
		}
	}
	var spenders []core.Address
	for _, s := range slices.Concat(protocols.Spenders(), saved, out.found) {
		if !slices.Contains(spenders, s) {
			spenders = append(spenders, s)
		}
	}
	for _, spender := range spenders {
		units, err := quote.ERC20Allowance(ctx, pass, tok.Address, owner, spender)
		if err != nil {
			return out, err
		}
		if units.IsZero() {
			continue
		}
		out.findings = append(out.findings, allowanceFinding{spender: spender, name: spenderName(protocols, rt.registry, spender), units: units})
	}
	return out, nil
}

// spenderName names a pinned contract: a protocol spender, a delegation framework
// contract or a listed token. Any other spender has no name.
func spenderName(protocols registry.Protocols, reg registry.Registry, spender core.Address) string {
	if name, ok := protocols.Spender(spender); ok {
		return name
	}
	if name, ok := registry.FrameworkName(spender); ok {
		return name
	}
	if tok, ok := reg.ByAddress(spender); ok && !tok.IsNative() {
		return tok.Symbol + " token contract"
	}
	return ""
}

// scanTokenApprovals extends the saved scan range of one token by at most
// approvalScanWindows windows: first the blocks above the range, then older blocks. A range
// that reached the token's first block keeps it, and after a gap longer than one read's
// worth it fills the gap from below, one read at a time. Any other range that the head has
// outrun by more than one read's worth, or a range above the head after a local network
// restart, starts again at the head; its saved spenders stay. window is the log range the
// provider accepts (logWindow, DA-147).
func (a *API) scanTokenApprovals(ctx context.Context, pass *read.ReadPass, rt *chainRuntime, owner core.Address, out *tokenAllowances, window uint64) error {
	chainID, token, head := rt.registry.ChainID, out.token.Address, pass.Head.Number
	out.head = head
	budget := window * approvalScanWindows
	cur, err := a.executionStore.GetApprovalScan(ctx, chainID, owner, token)
	fresh := errors.Is(err, store.ErrNotFound)
	if err != nil && !fresh {
		return err
	}
	out.cursor = executionstore.ApprovalScan{ChainID: chainID, Owner: owner, Token: token}
	out.cursor.FromBlock, out.cursor.ToBlock, err = advanceApprovalScan(cur, fresh, head, budget, func(from, to uint64) error {
		found, _, err := query.ScanApprovals(ctx, pass, rt.rpc, token, owner, from, to, window)
		out.found = append(out.found, found...)
		return err
	})
	if err != nil {
		return err
	}
	// A token with no code below the scanned range emitted no earlier logs, so the range
	// covers all of them. A failed read leaves the token incomplete.
	if out.cursor.FromBlock > 0 {
		if code, err := codeAt(ctx, rt.rpc, token, out.cursor.FromBlock-1); err == nil && len(code) == 0 {
			out.cursor.FromBlock = 0
		}
	}
	return nil
}

// codeAt reads an account's code at a block below the pinned head.
func codeAt(ctx context.Context, caller read.Caller, account core.Address, block uint64) ([]byte, error) {
	raw, err := caller.Call(ctx, "eth_getCode", account.LowerHex(), hexutil.EncodeUint64(block))
	if err != nil {
		return nil, err
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return nil, read.ErrBadResponse
	}
	code, err := hexutil.Decode(text)
	if err != nil {
		return nil, read.ErrBadResponse
	}
	return code, nil
}

type ListAllowancesRequest struct{}

// allowanceView is one non-zero allowance of the user's account. spenderName is the name
// of a pinned spender, or empty. incomplete says that the token's scan has not reached its
// first block, so an older approval may be missing. revokePending says that a revoke of
// this allowance is on its way, as call action revokeActionId.
type allowanceView struct {
	Token          string `json:"token"`
	TokenAddress   string `json:"tokenAddress"`
	Spender        string `json:"spender"`
	SpenderName    string `json:"spenderName"`
	Amount         string `json:"amount"`
	Unlimited      bool   `json:"unlimited"`
	Incomplete     bool   `json:"incomplete"`
	RevokePending  bool   `json:"revokePending,omitempty"`
	RevokeActionID string `json:"revokeActionId,omitempty"`
	// Unverified marks an allowance on a token that is not listed (DA-146): Token and Amount
	// are empty, and it cannot be revoked here.
	Unverified bool `json:"unverified,omitempty"`
}

// allowanceTokenView says how far the scan of one token reached.
type allowanceTokenView struct {
	Token            string `json:"token"`
	Incomplete       bool   `json:"incomplete"`
	ScannedFromBlock uint64 `json:"scannedFromBlock"`
	// CheckedToBlock is the newest block the scan covers. Below the head, the blocks above
	// it are not checked yet.
	CheckedToBlock uint64 `json:"checkedToBlock"`
	NotDeployed    bool   `json:"notDeployed,omitempty"`
	// Failure says why the token could not be checked in this read: rate_limited, refused or
	// unavailable (DA-147).
	Failure string `json:"failure,omitempty"`
}

type ListAllowancesResponse struct {
	ChainID        core.ChainID         `json:"chainId"`
	Account        string               `json:"account"`
	CheckedAtBlock uint64               `json:"checkedAtBlock"`
	Allowances     []allowanceView      `json:"allowances"`
	Tokens         []allowanceTokenView `json:"tokens"`
	// Unverified says how far the scan for approvals on any token reached.
	Unverified *unverifiedScanView `json:"unverified,omitempty"`
	// Walk is how far the walk of the wallet's own transactions reached (DA-148).
	Walk *walkView `json:"walk,omitempty"`
	// RecordID is the scope of this read's requests in the disclosure record.
	RecordID string `json:"recordId"`
}

// ListAllowances lists who can spend each listed token of the user's account, with the
// amount each allowance allows at one pinned block. A zero allowance is hidden.
func (a *API) ListAllowances(ctx context.Context, _ ListAllowancesRequest) (ListAllowancesResponse, error) {
	if err := a.requireStore(); err != nil {
		return ListAllowancesResponse{}, err
	}
	wallet, err := a.store.GetWalletState(ctx)
	if err != nil {
		return ListAllowancesResponse{}, err
	}
	if wallet == nil {
		return ListAllowancesResponse{}, NewError("wallet_not_set", "Connect a wallet or set a watch-only address first.")
	}
	_, profile, err := a.activeChainProfile(ctx, 0)
	if err != nil {
		return ListAllowancesResponse{}, err
	}
	protocols, err := registry.LoadProtocols(profile.ChainID)
	if err != nil && !errors.Is(err, registry.ErrNoProtocols) {
		return ListAllowancesResponse{}, mapChainAPIError(err)
	}
	ctx, recordID, err := panelScope(ctx)
	if err != nil {
		return ListAllowancesResponse{}, err
	}
	rt, err := a.openChainAtProfile(ctx, profile.ChainID, &profile)
	if err != nil {
		return ListAllowancesResponse{}, mapChainAPIError(err)
	}
	defer rt.close()
	var tokens []registry.Token
	for _, tok := range rt.registry.Tokens() {
		if !tok.IsNative() {
			tokens = append(tokens, tok)
		}
	}
	res, err := a.readAllowancesAt(ctx, rt, protocols, wallet.Address, tokens, true)
	if err != nil {
		return ListAllowancesResponse{}, mapChainAPIError(err)
	}
	revokes, err := a.allowanceRevokes(ctx)
	if err != nil {
		return ListAllowancesResponse{}, err
	}
	out := ListAllowancesResponse{ChainID: profile.ChainID, Account: wallet.Address.Checksum(), CheckedAtBlock: res.head.Number,
		Allowances: []allowanceView{}, Tokens: []allowanceTokenView{}, RecordID: recordID, Walk: res.walk.view()}
	others := res.others
	for _, r := range res.tokens {
		out.Tokens = append(out.Tokens, allowanceTokenView{Token: r.token.Symbol, Incomplete: !r.notDeployed && !r.complete(),
			ScannedFromBlock: r.cursor.FromBlock, CheckedToBlock: r.cursor.ToBlock, NotDeployed: r.notDeployed, Failure: r.failure})
		for _, f := range r.findings {
			key := allowanceKey{chain: profile.ChainID, owner: wallet.Address, token: r.token.Address, spender: f.spender}
			a.allowances.remember(key)
			out.Allowances = append(out.Allowances, allowanceView{
				Token: r.token.Symbol, TokenAddress: r.token.Address.Checksum(), Spender: f.spender.Checksum(), SpenderName: f.name,
				Amount: f.units.FormatDecimals(r.token.Decimals), Unlimited: f.units.BigInt().Cmp(maxUint256) == 0, Incomplete: !r.complete(),
				RevokePending: revokes[key] != "", RevokeActionID: revokes[key],
			})
		}
	}
	// Allowances on tokens that are not listed: by address only, never remembered, so no revoke.
	out.Unverified = others.view()
	for _, f := range others.findings {
		out.Allowances = append(out.Allowances, allowanceView{TokenAddress: f.token.Checksum(), Spender: f.spender.Checksum(),
			SpenderName: spenderName(protocols, rt.registry, f.spender), Unlimited: f.units.BigInt().Cmp(maxUint256) == 0,
			Incomplete: !others.complete(), Unverified: true})
	}
	return out, nil
}

// allowanceKey names one allowance: the owner, token and spender on one chain.
type allowanceKey struct {
	chain                 core.ChainID
	owner, token, spender core.Address
}

// listedAllowances holds the allowances that ListAllowances returned in this app
// session. The zero value is ready to use.
type listedAllowances struct {
	mu   sync.Mutex
	rows map[allowanceKey]bool
}

func (l *listedAllowances) remember(k allowanceKey) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.rows == nil {
		l.rows = map[allowanceKey]bool{}
	}
	l.rows[k] = true
}

func (l *listedAllowances) listed(k allowanceKey) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rows[k]
}

// allowanceRevokes maps each allowance with a revoke on its way to that revoke's call
// action ID. A revoke counts until it is included. After that, the allowance read itself
// shows the result.
func (a *API) allowanceRevokes(ctx context.Context) (map[allowanceKey]string, error) {
	actions, err := a.executionStore.ListCallActions(ctx)
	if err != nil {
		return nil, err
	}
	out := map[allowanceKey]string{}
	for _, action := range actions {
		if action.Kind != execution.CallRevokeAllowance {
			continue
		}
		switch attempt.State(action.State) {
		case attempt.Dispatching, attempt.Unknown, attempt.Submitted, attempt.Included:
		default:
			continue
		}
		var snap execution.CallSnapshot
		if json.Unmarshal(action.Snapshot, &snap) != nil || snap.Review.Decoded == nil {
			continue
		}
		key := allowanceKey{chain: action.ChainID, owner: action.Sender, token: snap.Review.Decoded.Target, spender: snap.Review.Decoded.Spender}
		if _, seen := out[key]; !seen {
			out[key] = action.ID
		}
	}
	return out, nil
}

type RevokeAllowanceRequest struct {
	Token   string `json:"token"`
	Spender string `json:"spender"`
}

type RevokeAllowanceResponse struct {
	Operation WalletOperationInfo `json:"operation"`
	ActionID  string              `json:"actionId"`
}

// RevokeAllowance sets one allowance that ListAllowances showed in this app session to
// zero. It builds approve(spender, 0) on the listed token, reviews it as a revoke call
// action, shows the native dialog with the token and the spender, and opens sign_call.
func (a *API) RevokeAllowance(ctx context.Context, req RevokeAllowanceRequest) (RevokeAllowanceResponse, error) {
	if err := a.requireStore(); err != nil {
		return RevokeAllowanceResponse{}, err
	}
	clickAt := a.clock().UnixMilli()
	token, err1 := core.ParseAddress(req.Token)
	spender, err2 := core.ParseAddress(req.Spender)
	if err1 != nil || err2 != nil {
		return RevokeAllowanceResponse{}, NewError("invalid_params", "Give the token and the spender as addresses.")
	}
	owner, profile, err := a.signerScope(ctx)
	if err != nil {
		return RevokeAllowanceResponse{}, err
	}
	reg, err := registry.Load(profile.ChainID)
	if err != nil {
		return RevokeAllowanceResponse{}, err
	}
	tok, ok := reg.ByAddress(token)
	if !ok || tok.IsNative() {
		return RevokeAllowanceResponse{}, NewError("token_not_listed", "This token is not on the token list for "+profile.ChainID.Name()+".")
	}
	key := allowanceKey{chain: profile.ChainID, owner: owner, token: token, spender: spender}
	if !a.allowances.listed(key) {
		return RevokeAllowanceResponse{}, NewError("allowance_not_listed", "Check who can spend your tokens again, then revoke an allowance from that list.")
	}
	if err := a.requirePrompter(); err != nil {
		return RevokeAllowanceResponse{}, err
	}
	if a.actionBridge == nil {
		return RevokeAllowanceResponse{}, NewError("bridge_unavailable", "The browser wallet bridge is unavailable.")
	}
	revokes, err := a.allowanceRevokes(ctx)
	if err != nil {
		return RevokeAllowanceResponse{}, err
	}
	if revokes[key] != "" {
		return RevokeAllowanceResponse{}, NewError("allowance_revoking", "A revoke of this allowance is on its way.")
	}
	browser, err := a.resolveWalletBrowser(ctx)
	if err != nil {
		return RevokeAllowanceResponse{}, err
	}
	payload, err := build.Approve(profile.ChainID, owner, token, spender, core.ZeroUnits())
	if err != nil {
		return RevokeAllowanceResponse{}, callError(err)
	}
	// The review at the click, its dispatch and its tracking all file under the call action.
	ctx, actionID, err := panelScope(ctx)
	if err != nil {
		return RevokeAllowanceResponse{}, err
	}
	// The chain gate is held for the review only, and taken again for the dispatch, so
	// the dialog never blocks other chain work.
	review, err := a.prepareCallAs(ctx, profile.ChainID, owner, actionID, execution.CallRevokeAllowance, payload)
	if err != nil {
		return RevokeAllowanceResponse{}, callError(err)
	}
	fee, err := core.FormatETHBigInt(new(big.Int).Mul(review.Quote.MaxFee.BigInt(), new(big.Int).SetUint64(review.Quote.GasLimit)))
	if err != nil {
		return RevokeAllowanceResponse{}, callError(err)
	}
	protocols, _ := registry.LoadProtocols(profile.ChainID)
	who := "an unnamed spender"
	if name := spenderName(protocols, reg, spender); name != "" {
		who = name
	}
	dialog := ConfirmRequest{
		Title: "Revoke this allowance?",
		Message: "Set the " + tok.Symbol + " allowance of " + who + " to 0.\nToken contract " + token.Checksum() + "\nSpender " + spender.Checksum() +
			"\nQuoted maximum network fee " + fee + " ETH. Check the final fee in your wallet.",
		Detail:       "Network " + profile.ChainID.Name() + " from " + owner.Checksum() + ". Once the revoke is on chain, the spender cannot move your " + tok.Symbol + ".",
		ConfirmLabel: "Open wallet", CancelLabel: "Cancel",
	}
	// The click, the dialog and the wallet's answer are recorded under the call action. A
	// dialog that cannot be recorded with placeholders is not shown.
	mandate, err := newCallMandate(actionID, actionID, mandateAsked{
		Subject: mandateRevokeAllowance, Text: "You clicked Revoke to set the " + tok.Symbol + " allowance of " + callSpenderHandle + " to 0.",
		Constraints: mandateConstraints{Recipients: []string{callSpenderHandle}, Amount: "0", Asset: tok.Symbol, Chain: profile.ChainID}, AtMs: clickAt,
	})
	if err != nil {
		return RevokeAllowanceResponse{}, errMandateRecord()
	}
	recorded, err := recordDialog(dialog, fixedResolver(map[core.Address]string{owner: callOwnerHandle, spender: callSpenderHandle, token: callTokenHandle}))
	if err != nil {
		return RevokeAllowanceResponse{}, errMandateRecord()
	}
	yes, err := a.prompter.Confirm(ctx, dialog)
	if err != nil {
		return RevokeAllowanceResponse{}, NewError("approval_declined", "Wallet approval was not opened.")
	}
	if err := a.recordCallDecision(ctx, mandate, recorded, review.RiskHash(), yes); err != nil && yes {
		return RevokeAllowanceResponse{}, errMandateRecord()
	}
	if !yes {
		return RevokeAllowanceResponse{}, NewError("approval_declined", "Wallet approval was not opened.")
	}
	if currentOwner, currentProfile, err := a.signerScope(ctx); err != nil || currentOwner != owner || currentProfile != profile {
		return RevokeAllowanceResponse{}, NewError("wallet_changed", "The wallet or network changed. Check the allowances again.")
	}
	op, err := a.dispatchCall(ctx, profile.ChainID, owner, review, browser)
	if err != nil {
		return RevokeAllowanceResponse{}, callError(err)
	}
	a.startCallTracker(review.ID)
	return RevokeAllowanceResponse{
		Operation: WalletOperationInfo{OperationID: op.OperationID, Kind: string(op.Kind), MatchingCode: op.MatchingCode,
			TargetChainID: uint64(op.TargetChainID), ExpiresAtMs: op.ExpiresAt.UnixMilli()},
		ActionID: review.ID,
	}, nil
}

// signerScope returns the connected browser wallet and the active profile of its network,
// the account and chain that sign a typed call.
func (a *API) signerScope(ctx context.Context) (core.Address, store.RPCProfile, error) {
	wallet, err := a.store.GetWalletState(ctx)
	if err != nil {
		return core.Address{}, store.RPCProfile{}, err
	}
	if wallet == nil || wallet.Source != store.WalletSourceBridge || wallet.ReportedChainID == nil || wallet.Address.IsZero() {
		return core.Address{}, store.RPCProfile{}, NewError("wallet_required", "Connect a browser wallet to revoke an allowance.")
	}
	_, profile, err := a.activeChainProfile(ctx, core.ChainID(*wallet.ReportedChainID))
	if err != nil {
		return core.Address{}, store.RPCProfile{}, err
	}
	return wallet.Address, profile, nil
}

// approvalScanBudget is the window of one eth_getLogs call of an Approval scan and the
// most blocks one allowance read scans for one cursor.
func approvalScanBudget(rt *chainRuntime) (window, budget uint64) {
	window = min(approvalScanWindow, rt.reader.LogChunk())
	if window == 0 {
		window = read.DefaultLogChunk
	}
	return window, window * approvalScanWindows
}

// advanceApprovalScan extends a saved scan range by at most budget blocks, calling scan for
// each new range, and returns the range covered after it: first the blocks above the range,
// then older blocks. A range that reached block 0 keeps it, and after a gap longer than one
// read's worth it fills the gap from below, one read at a time. Any other range that the
// head has outran by more than one read's worth, or a range above the head after a local
// network restart, starts again at the head; fresh says that no range is saved.
func advanceApprovalScan(cur executionstore.ApprovalScan, fresh bool, head, budget uint64, scan func(from, to uint64) error) (uint64, uint64, error) {
	gap := !fresh && cur.FromBlock == 0 && cur.ToBlock < head && head-cur.ToBlock > budget
	if !fresh && !gap && (cur.ToBlock > head || head-cur.ToBlock > budget) {
		fresh = true
	}
	if gap {
		to := cur.ToBlock + budget
		return 0, to, scan(cur.ToBlock+1, to)
	}
	if fresh {
		from := head - min(head, budget-1)
		return from, head, scan(from, head)
	}
	from, used := cur.FromBlock, head-cur.ToBlock
	if used > 0 {
		if err := scan(cur.ToBlock+1, head); err != nil {
			return from, head, err
		}
	}
	if cur.FromBlock > 0 && used < budget {
		from = cur.FromBlock - min(cur.FromBlock, budget-used)
		if err := scan(from, cur.FromBlock-1); err != nil {
			return from, head, err
		}
	}
	return from, head, nil
}
