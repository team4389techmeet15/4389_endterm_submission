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
}

// complete says that the scan covers every block from the first one in which the token
// can have logs up to the head of this read.
func (t tokenAllowances) complete() bool {
	return t.cursor.FromBlock == 0 && t.cursor.ToBlock == t.head
}

// readAllowancesAt reads the allowances of owner for each token in one pinned pass of rt:
// every pinned spender, every spender saved by earlier scans, and every spender of this
// read's scan. It saves the scan cursors after the pass. Every request goes through rt's
// egress endpoints, under the correlation ID of ctx.
func (a *API) readAllowancesAt(ctx context.Context, rt *chainRuntime, protocols registry.Protocols, owner core.Address, tokens []registry.Token) (read.Head, []tokenAllowances, error) {
	var results []tokenAllowances
	head, err := rt.reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
		results = nil
		for _, tok := range tokens {
			r, err := a.tokenAllowancesAt(ctx, pass, rt, protocols, owner, tok)
			if err != nil {
				return err
			}
			results = append(results, r)
		}
		return nil
	})
	if err != nil {
		return read.Head{}, nil, err
	}
	now := a.clock().UnixMilli()
	for _, r := range results {
		if r.notDeployed {
			continue
		}
		if err := a.executionStore.SaveApprovalScan(ctx, r.cursor, r.found, now); err != nil {
			return read.Head{}, nil, err
		}
	}
	return head, results, nil
}

func (a *API) tokenAllowancesAt(ctx context.Context, pass *read.ReadPass, rt *chainRuntime, protocols registry.Protocols, owner core.Address, tok registry.Token) (tokenAllowances, error) {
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
	if err := a.scanTokenApprovals(ctx, pass, rt, owner, &out); err != nil {
		return out, err
	}
	saved, err := a.executionStore.ListApprovalSpenders(ctx, rt.registry.ChainID, owner, tok.Address)
	if err != nil {
		return out, err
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
// restart, starts again at the head; its saved spenders stay.
func (a *API) scanTokenApprovals(ctx context.Context, pass *read.ReadPass, rt *chainRuntime, owner core.Address, out *tokenAllowances) error {
	chainID, token, head := rt.registry.ChainID, out.token.Address, pass.Head.Number
	out.head = head
	window := min(approvalScanWindow, rt.reader.LogChunk())
	if window == 0 {
		window = read.DefaultLogChunk
	}
	budget := window * approvalScanWindows
	cur, err := a.executionStore.GetApprovalScan(ctx, chainID, owner, token)
	fresh := errors.Is(err, store.ErrNotFound)
	if err != nil && !fresh {
		return err
	}
	gap := !fresh && cur.FromBlock == 0 && cur.ToBlock < head && head-cur.ToBlock > budget
	if !fresh && !gap && (cur.ToBlock > head || head-cur.ToBlock > budget) {
		fresh = true
	}
	scan := func(from, to uint64) error {
		found, _, err := query.ScanApprovals(ctx, pass, rt.rpc, token, owner, from, to, window)
		out.found = append(out.found, found...)
		return err
	}
	out.cursor = executionstore.ApprovalScan{ChainID: chainID, Owner: owner, Token: token}
	if gap {
		out.cursor.FromBlock, out.cursor.ToBlock = 0, cur.ToBlock+budget
		return scan(cur.ToBlock+1, out.cursor.ToBlock)
	}
	if fresh {
		out.cursor.FromBlock, out.cursor.ToBlock = head-min(head, budget-1), head
		if err := scan(out.cursor.FromBlock, head); err != nil {
			return err
		}
	} else {
		out.cursor.FromBlock, out.cursor.ToBlock = cur.FromBlock, head
		used := head - cur.ToBlock
		if used > 0 {
			if err := scan(cur.ToBlock+1, head); err != nil {
				return err
			}
		}
		if cur.FromBlock > 0 && used < budget {
			out.cursor.FromBlock = cur.FromBlock - min(cur.FromBlock, budget-used)
			if err := scan(out.cursor.FromBlock, cur.FromBlock-1); err != nil {
				return err
			}
		}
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
}

type ListAllowancesResponse struct {
	ChainID        core.ChainID         `json:"chainId"`
	Account        string               `json:"account"`
	CheckedAtBlock uint64               `json:"checkedAtBlock"`
	Allowances     []allowanceView      `json:"allowances"`
	Tokens         []allowanceTokenView `json:"tokens"`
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
	head, results, err := a.readAllowancesAt(ctx, rt, protocols, wallet.Address, tokens)
	if err != nil {
		return ListAllowancesResponse{}, mapChainAPIError(err)
	}
	revokes, err := a.allowanceRevokes(ctx)
	if err != nil {
		return ListAllowancesResponse{}, err
	}
	out := ListAllowancesResponse{ChainID: profile.ChainID, Account: wallet.Address.Checksum(), CheckedAtBlock: head.Number,
		Allowances: []allowanceView{}, Tokens: []allowanceTokenView{}, RecordID: recordID}
	for _, r := range results {
		out.Tokens = append(out.Tokens, allowanceTokenView{Token: r.token.Symbol, Incomplete: !r.notDeployed && !r.complete(),
			ScannedFromBlock: r.cursor.FromBlock, CheckedToBlock: r.cursor.ToBlock, NotDeployed: r.notDeployed})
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
