package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/observe"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/execution"
	"accesslayer/internal/grants"
	"accesslayer/internal/secrets"
	"accesslayer/internal/session"
	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
	"accesslayer/internal/walletbridge"
)

type ListGrantsRequest struct{}

type GrantUsageView struct {
	Spent         string `json:"spent"`
	Remaining     string `json:"remaining"`
	Limit         string `json:"limit"`
	PeriodSeconds uint64 `json:"periodSeconds,omitempty"`
}

type GrantView struct {
	Usage      *GrantUsageView `json:"usage,omitempty"`
	ID         string          `json:"id"`
	ChainID    core.ChainID    `json:"chainId"`
	Asset      string          `json:"asset"`
	Kind       string          `json:"kind"`
	Recipients []string        `json:"recipients"`
	// Delegate is the Keychain session key that sends grant payments.
	// It pays the network fees, so it needs ETH on this network.
	Delegate      string `json:"delegate,omitempty"`
	Amount        string `json:"amount"`
	PeriodSeconds uint64 `json:"periodSeconds,omitempty"`
	StartsAt      uint64 `json:"startsAt"`
	ExpiresAt     uint64 `json:"expiresAt"`
	// Status is one of grants.GrantStatus. It is empty when the chain could not be read
	// and nothing local decides it.
	Status string `json:"status,omitempty"`
	// RevokeActionID is the call action of the latest revoke of this grant.
	RevokeActionID string `json:"revokeActionId,omitempty"`
}

type PendingGrantView struct {
	OperationID string `json:"operationId"`
	Status      string `json:"status"`
}

type ListGrantsResponse struct {
	Grants          []GrantView        `json:"grants"`
	Pending         []PendingGrantView `json:"pending"`
	SupportedAssets []string           `json:"supportedAssets"`
	// RecordID is the scope of this list's chain read in the disclosure record, set when
	// the list read the grants' state.
	RecordID string `json:"recordId,omitempty"`
}

type RequestGrantRequest struct {
	// Kind "x402" requests an x402 budget (DA-51): a periodic token allowance with no
	// recipient, spent only on x402 payments. Recipient must be empty for it.
	Kind          string `json:"kind,omitempty"`
	Asset         string `json:"asset"`
	Recipient     string `json:"recipient"`
	Amount        string `json:"amount"`
	PeriodSeconds uint64 `json:"periodSeconds,omitempty"`
	ExpiresAt     uint64 `json:"expiresAt"`
}

type RequestGrantResponse struct {
	Operation *WalletOperationInfo `json:"operation,omitempty"`
}

type TrackGrantRequest struct {
	OperationID string `json:"operationId"`
}

type TrackGrantResponse struct {
	Status string     `json:"status"`
	Grant  *GrantView `json:"grant,omitempty"`
}

type PayDueRequest struct {
	FeeCapETH string `json:"feeCapEth"`
}

type GrantPaymentView struct {
	GrantID        string   `json:"grantId"`
	TxHash         string   `json:"txHash,omitempty"`
	Status         string   `json:"status"`
	Code           string   `json:"code,omitempty"`
	SimulationMode sim.Mode `json:"simulationMode,omitempty"`
	message        string
}

type PayDueResponse struct {
	Payments     []GrantPaymentView `json:"payments"`
	SkippedCount int                `json:"skippedCount"`
	SkipReasons  []string           `json:"skipReasons,omitempty"`
	Canceled     bool               `json:"canceled,omitempty"`
	Incomplete   bool               `json:"incomplete,omitempty"`
}

func (a *API) ListGrants(ctx context.Context, req ListGrantsRequest) (out ListGrantsResponse, err error) {
	start := time.Now()
	defer func() {
		logf("grant", "list grants in %s: %d saved, %d pending, err=%v", time.Since(start).Round(time.Millisecond), len(out.Grants), len(out.Pending), err)
	}()
	return a.listGrants(ctx, req)
}

func (a *API) listGrants(ctx context.Context, _ ListGrantsRequest) (ListGrantsResponse, error) {
	scope, err := a.grantScope(ctx)
	if err != nil {
		return ListGrantsResponse{}, err
	}
	a.finishReturnedGrants(ctx, scope)
	reg, err := registry.Load(scope.profile.ChainID)
	if err != nil {
		return ListGrantsResponse{}, err
	}
	saved, err := a.executionStore.ListVerifiedGrants(ctx, scope.profile.ChainID, scope.owner)
	if err != nil {
		return ListGrantsResponse{}, err
	}
	pending, err := a.executionStore.ListPendingGrantRequests(ctx, scope.profile, scope.owner, a.clock().UnixMilli())
	if err != nil {
		return ListGrantsResponse{}, err
	}
	response := ListGrantsResponse{
		Grants:          make([]GrantView, 0, len(saved)),
		Pending:         make([]PendingGrantView, 0, len(pending)),
		SupportedAssets: make([]string, 0, len(reg.Tokens())),
	}
	revokes, err := a.grantRevokes(ctx)
	if err != nil {
		return ListGrantsResponse{}, err
	}
	var states []grants.OnchainState
	var stateErr error
	if len(saved) > 0 {
		vgs := make([]grants.VerifiedGrant, len(saved))
		for i, entry := range saved {
			vgs[i] = entry.Grant
		}
		readCtx, recordID, err := panelScope(ctx)
		if err != nil {
			return ListGrantsResponse{}, err
		}
		response.RecordID = recordID
		states, stateErr = a.grantStates(readCtx, scope, vgs)
	}
	now := a.clock()
	for i, entry := range saved {
		g := entry.Grant
		view := newGrantView(g.ID, g.ChainID, g.Asset, g.Decimals, g.Grant)
		revoke := revokes[g.ID]
		view.RevokeActionID = revoke.actionID
		var state *grants.OnchainState
		if stateErr == nil && len(states) == len(saved) {
			state = &states[i]
			view.Usage = grantUsageView(g, states[i])
		}
		view.Status = grantStatus(g, state, revoke.pending, now)
		response.Grants = append(response.Grants, view)
	}
	for _, req := range pending {
		response.Pending = append(response.Pending, PendingGrantView{OperationID: req.OperationID, Status: req.Status})
	}
	for _, asset := range reg.Tokens() {
		response.SupportedAssets = append(response.SupportedAssets, asset.Symbol)
	}
	return response, nil
}

// grantUsageView derives usage from the pinned on-chain remaining amount for the applicable period.
func grantUsageView(g grants.VerifiedGrant, state grants.OnchainState) *GrantUsageView {
	limit := g.Grant.Total
	if g.Grant.PeriodSeconds > 0 {
		limit = g.Grant.PeriodAmount
	}
	if !state.HasAvailable || limit.IsZero() || state.Available.Cmp(limit) > 0 {
		return nil
	}
	spent, err := core.UnitsFromBigInt(new(big.Int).Sub(limit.BigInt(), state.Available.BigInt()))
	if err != nil {
		return nil
	}
	return &GrantUsageView{Spent: spent.FormatDecimals(g.Decimals), Remaining: state.Available.FormatDecimals(g.Decimals), Limit: limit.FormatDecimals(g.Decimals), PeriodSeconds: g.Grant.PeriodSeconds}
}

func (a *API) RequestGrant(ctx context.Context, req RequestGrantRequest) (RequestGrantResponse, error) {
	askedAt := a.clock().UnixMilli()
	scope, err := a.grantScope(ctx)
	if err != nil {
		return RequestGrantResponse{}, err
	}
	if err := a.requirePrompter(); err != nil {
		return RequestGrantResponse{}, err
	}
	if a.actionBridge == nil || a.walletBridge == nil || !a.walletBridge.Available() {
		return RequestGrantResponse{}, NewError("bridge_unavailable", "wallet permission requests are unavailable")
	}
	browser, err := a.resolveWalletBrowser(ctx)
	if err != nil {
		return RequestGrantResponse{}, err
	}

	reg, err := registry.Load(scope.profile.ChainID)
	if err != nil {
		return RequestGrantResponse{}, err
	}
	tok, found := reg.BySymbol(strings.TrimSpace(req.Asset))
	if !found {
		return RequestGrantResponse{}, NewError("invalid_asset", "select an asset listed for this network")
	}
	x402Budget := strings.TrimSpace(req.Kind) == string(grants.KindX402)
	// Only x402 budgets run on the L2 test networks (migration 0059); the other grant
	// kinds and their autopay stay on Sepolia and Anvil (DA-112).
	if scope.profile.ChainID.IsL2() && !x402Budget {
		return RequestGrantResponse{}, NewError("grant_l2_x402_only", "On this network, only x402 budgets are available. Other grants work on Sepolia and Anvil.")
	}
	var recipients []core.Address
	if x402Budget {
		if strings.TrimSpace(req.Recipient) != "" || tok.Symbol != "USDC" || req.PeriodSeconds == 0 {
			return RequestGrantResponse{}, NewError("invalid_x402_budget", "an x402 budget is a USDC amount per period with no recipient")
		}
	} else {
		recipient, err := core.ParseAddress(strings.TrimSpace(req.Recipient))
		if err != nil || recipient.IsZero() || recipient == scope.owner ||
			registry.IsReserved(recipient) || registry.IsFrameworkContract(recipient) || reg.IsTokenContract(recipient) {
			return RequestGrantResponse{}, NewError("invalid_address", "enter a valid payment recipient")
		}
		recipients = []core.Address{recipient}
	}
	amount, err := parseGrantAmount(req.Amount, tok.Decimals)
	if err != nil {
		return RequestGrantResponse{}, NewError("invalid_amount", "enter a positive decimal amount within the asset's precision")
	}
	start := a.clock().Unix()
	const maxGrantExpiry = 253402300799 // 9999-12-31T23:59:59Z
	if start <= 0 || req.ExpiresAt <= uint64(start)+grants.DefaultExpiryMargin ||
		req.ExpiresAt > maxGrantExpiry || req.PeriodSeconds > req.ExpiresAt-uint64(start) {
		return RequestGrantResponse{}, NewError("invalid_expiry", "choose an expiry more than five minutes away and a period that fits within it")
	}
	terms := build.Grant{
		Owner: scope.owner, Token: tok.Address, Recipients: recipients,
		Total: amount, Start: uint64(start), Expiry: req.ExpiresAt, PeriodSeconds: req.PeriodSeconds,
		X402: x402Budget,
	}
	if terms.PeriodSeconds > 0 {
		terms.Total, terms.PeriodAmount = core.Units{}, amount
	}

	review := newGrantView("", scope.profile.ChainID, tok.Symbol, tok.Decimals, terms)
	dialog := ConfirmRequest{
		Title:   "Request wallet permission?",
		Message: "This grant lets a Keychain-protected delegate redeem payments within the limits below. Approve the same terms in your browser wallet.",
		Detail: fmt.Sprintf("Network %s\nRPC %s\nOwner %s\n%s\nExpires %s", scope.profile.ChainID.Name(),
			scope.profile.SafeOrigin, scope.owner.Checksum(), grantDisplayTerms(review), time.Unix(int64(terms.Expiry), 0).UTC().Format(time.RFC3339)),
		ConfirmLabel: "Open Wallet", CancelLabel: "Cancel",
	}
	// A dialog that cannot be recorded with placeholders is not shown.
	recorded, err := recordDialog(dialog, grantResolver(scope.owner, terms.Recipients))
	if err != nil {
		return RequestGrantResponse{}, errMandateRecord()
	}
	confirmed, err := a.prompter.Confirm(ctx, dialog)
	if err != nil {
		return RequestGrantResponse{}, NewError("prompt_failed", "confirmation dialog failed")
	}
	if !confirmed {
		return RequestGrantResponse{}, nil
	}
	decidedAt := a.clock().UnixMilli()

	current, err := a.grantScope(ctx)
	if err != nil {
		return RequestGrantResponse{}, err
	}
	if current != scope {
		return RequestGrantResponse{}, grantScopeChanged()
	}
	keys, err := a.grantKeys()
	if err != nil {
		return RequestGrantResponse{}, err
	}
	terms.Session, err = a.executionStore.EnsureSessionDelegate(ctx, keys, scope.profile.ChainID, scope.owner)
	if err != nil {
		return RequestGrantResponse{}, mapGrantError(err)
	}
	permission, err := grants.BuildPermissionRequest(scope.profile.ChainID, reg, terms)
	if err != nil {
		return RequestGrantResponse{}, mapGrantError(err)
	}
	approved, err := json.Marshal(terms)
	if err != nil {
		return RequestGrantResponse{}, err
	}
	// The locally approved terms and the exact wallet request share one immutable snapshot.
	riskHash := sha256.Sum256(approved)
	permission.BridgeRequest.BeforeOpen = func(ctx context.Context, op walletbridge.Operation) error {
		if op.Kind != walletbridge.KindRequestGrant || op.TargetChainID != scope.profile.ChainID ||
			a.clock().Unix()+int64(grants.DefaultExpiryMargin) >= int64(terms.Expiry) {
			return grantScopeChanged()
		}
		err := a.executionStore.BindGrantRequest(ctx, scope.profile, executionstore.GrantRequest{
			OperationID: op.OperationID, ExpiresAtMs: op.ExpiresAt.UnixMilli(),
			Approval: executionstore.GrantApproval{Grant: terms, RiskHash: riskHash},
		})
		if errors.Is(err, store.ErrNotFound) {
			return grantScopeChanged()
		}
		if err != nil {
			return err
		}
		// The wallet page opens only once what the user asked and approved is recorded.
		if err := a.recordGrantMandate(ctx, op.OperationID, grantMandate{
			chainID: scope.profile.ChainID, view: review, terms: terms, riskHash: riskHash,
			dialog: recorded, askedAt: askedAt, decided: decidedAt,
		}); err != nil {
			return errMandateRecord()
		}
		return nil
	}
	op, err := a.actionBridge.StartRequestGrant(ctx, browser, *permission.BridgeRequest)
	if err != nil {
		return RequestGrantResponse{}, toBridgeAPIError(err)
	}
	return RequestGrantResponse{Operation: &WalletOperationInfo{
		OperationID: op.OperationID, Kind: string(op.Kind), MatchingCode: op.MatchingCode,
		TargetChainID: uint64(op.TargetChainID), ExpiresAtMs: op.ExpiresAt.UnixMilli(),
	}}, nil
}

// rememberGrantResult runs under the wallet bridge commit lock and only writes locally.
func (a *API) rememberGrantResult(ctx context.Context, result walletbridge.Result) error {
	if a.executionStore == nil || result.Kind != walletbridge.KindRequestGrant {
		return grants.ErrInvalidGrant
	}
	entry := executionstore.GrantResult{OperationID: result.OperationID, Status: executionstore.GrantError}
	switch result.Status {
	case walletbridge.StatusOK:
		if result.RequestGrant == nil {
			return grants.ErrInvalidGrant
		}
		entry.Status = executionstore.GrantReturned
		entry.ChainID = result.RequestGrant.ChainID
		entry.Owner = result.RequestGrant.From
		entry.Returned = result.RequestGrant.RawGrantJSON
	case walletbridge.StatusRejected:
		entry.Status = executionstore.GrantRejected
	}
	return a.executionStore.RememberGrantResult(ctx, entry, a.clock().UnixMilli())
}

func (a *API) TrackGrant(ctx context.Context, req TrackGrantRequest) (TrackGrantResponse, error) {
	if id, err := hex.DecodeString(req.OperationID); err != nil || len(id) != 16 {
		return TrackGrantResponse{}, NewError("invalid_operation", "invalid wallet operation ID")
	}
	// The verification reads belong to the grant request's record.
	ctx = core.WithScope(ctx, req.OperationID)
	scope, err := a.grantScope(ctx)
	if err != nil {
		return TrackGrantResponse{}, err
	}
	request, err := a.lookupGrantRequest(ctx, scope, req.OperationID)
	if err != nil {
		return TrackGrantResponse{}, err
	}
	if request.Status != executionstore.GrantReturned {
		return a.grantRequestStatus(ctx, scope, request)
	}

	rt, err := a.openChain(ctx, scope.profile.ChainID)
	if err != nil {
		return TrackGrantResponse{}, err
	}
	defer rt.close()
	current, err := a.grantScope(ctx)
	if err != nil {
		return TrackGrantResponse{}, err
	}
	if current != scope || rt.profile != scope.profile {
		return TrackGrantResponse{}, grantScopeChanged()
	}

	request, err = a.lookupGrantRequest(ctx, scope, req.OperationID)
	if err != nil {
		return TrackGrantResponse{}, err
	}
	if request.Status != executionstore.GrantReturned {
		return a.grantRequestStatus(ctx, scope, request)
	}
	if request.Approval.Grant.Expiry <= uint64(a.clock().Unix()) {
		if err := a.executionStore.FailReturnedGrantRequest(ctx, request); err != nil {
			return TrackGrantResponse{}, err
		}
		return TrackGrantResponse{Status: "expired"}, nil
	}
	verified, err := grants.VerifyReturnedGrant(ctx, rt.reader, rt.registry, request.OperationID, request.Approval.Grant, request.Returned)
	if err != nil {
		if errors.Is(err, grants.ErrVerificationFailed) {
			if saveErr := a.executionStore.FailReturnedGrantRequest(ctx, request); saveErr != nil {
				return TrackGrantResponse{}, saveErr
			}
		}
		return TrackGrantResponse{}, mapGrantError(err)
	}
	if err := a.executionStore.FinalizeGrantRequest(ctx, scope.profile, request, verified); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return TrackGrantResponse{}, grantScopeChanged()
		}
		return TrackGrantResponse{}, err
	}
	view := newGrantView(verified.ID, verified.ChainID, verified.Asset, verified.Decimals, verified.Grant)
	return TrackGrantResponse{Status: executionstore.GrantVerified, Grant: &view}, nil
}

func (a *API) PayDue(ctx context.Context, req PayDueRequest) (PayDueResponse, error) {
	start := time.Now()
	logf("grant", "pay due started")
	out, err := a.payDue(ctx, req)
	logf("grant", "pay due finished in %s: %d result(s), %d skipped %v, err=%v",
		time.Since(start).Round(time.Millisecond), len(out.Payments), out.SkippedCount, out.SkipReasons, err)
	return out, err
}

func (a *API) payDue(ctx context.Context, req PayDueRequest) (PayDueResponse, error) {
	response := PayDueResponse{Payments: []GrantPaymentView{}}
	scope, err := a.grantScope(ctx)
	if err != nil {
		return response, err
	}
	feeCap, err := parseGrantAmount(req.FeeCapETH, 18)
	if err != nil {
		return response, NewError("invalid_fee_cap", "enter a positive maximum fee in ETH")
	}
	schedules, approvals, revoking, err := a.dueSchedules(ctx, scope)
	if err != nil {
		return response, err
	}
	for _, id := range revoking {
		response.Payments = append(response.Payments, GrantPaymentView{GrantID: id, Status: "refused", Code: "grant_revoking"})
	}
	if len(schedules) == 0 {
		return response, nil
	}
	descriptions := make([]string, 0, len(schedules))
	for _, g := range schedules {
		descriptions = append(descriptions, grantDisplayTerms(newGrantView(g.ID, g.ChainID, g.Asset, g.Decimals, g.Grant)))
	}

	cfg, err := a.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		return response, err
	}
	if err := a.requirePrompter(); err != nil {
		return response, err
	}
	limit := a.payDueLimit
	if limit <= 0 {
		limit = payDueTimeout
	}
	previewCtx, stopPreview := context.WithTimeout(ctx, limit)
	preview, err := a.previewPayDue(previewCtx, scope, cfg, feeCap, schedules, approvals)
	stopPreview()
	if err != nil {
		if errors.Is(previewCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			logf("grant", "pay due preview stopped after %s: %v", limit, err)
			return response, payDueTimedOut(limit)
		}
		return response, err
	}
	response.SkippedCount = len(preview.SkippedGrantIDs)
	for _, id := range preview.SkippedGrantIDs {
		response.SkipReasons = append(response.SkipReasons, preview.SkipReasons[id])
	}
	ready := make([]grants.VerifiedGrant, 0, len(preview.Due))
	descriptions = descriptions[:0]
	for _, item := range preview.Due {
		if item.Err != nil {
			mapped := mapGrantError(item.Err)
			response.Payments = append(response.Payments, GrantPaymentView{
				GrantID: item.Grant.ID, Status: "refused", Code: mapped.Code, message: mapped.Message, SimulationMode: item.Simulation.Mode,
			})
			continue
		}
		ready = append(ready, item.Grant)
		descriptions = append(descriptions, grantDisplayTerms(newGrantView(item.Grant.ID, item.Grant.ChainID, item.Grant.Asset, item.Grant.Decimals, item.Grant.Grant)))
	}
	if len(ready) == 0 {
		return response, nil
	}
	estFee, feeErr := core.UnitsFromBigInt(preview.TotalFeeWei)
	estFeeLine := ""
	if feeErr == nil {
		estFeeLine = fmt.Sprintf("\nSimulated max fee %s ETH", core.FormatETH(estFee))
	}
	simLine := ""
	if preview.SimulationMode != "" {
		simLine = fmt.Sprintf("\nSimulation %s", preview.SimulationMode)
	}
	message := fmt.Sprintf("Submit %d simulated due payment(s) now?", len(ready))
	if cfg.AllowRPCSimulationFallback {
		message += " If local Anvil is unavailable, simulation may trust your selected RPC provider."
	}
	confirmed, err := a.prompter.Confirm(ctx, ConfirmRequest{
		Title: "Pay due grants?", Message: message,
		Detail: fmt.Sprintf("Network %s\nRPC %s\nOwner %s%s%s\nMax fee per transaction %s ETH\n\n%s",
			scope.profile.ChainID.Name(), scope.profile.SafeOrigin, scope.owner.Checksum(),
			simLine, estFeeLine, core.FormatETH(feeCap), strings.Join(descriptions, "\n")),
		ConfirmLabel: "Pay Due", CancelLabel: "Cancel",
	})
	if err != nil {
		return response, NewError("prompt_failed", "confirmation dialog failed")
	}
	if !confirmed {
		response.Canceled = true
		return response, nil
	}
	run, stop := context.WithTimeout(ctx, limit)
	defer stop()
	runResp, _, err := a.runPayDue(run, scope, cfg, feeCap, ready, approvals, nil)
	runResp.Payments = append(response.Payments, runResp.Payments...)
	runResp.SkippedCount += response.SkippedCount
	runResp.SkipReasons = append(response.SkipReasons, runResp.SkipReasons...)
	response = runResp
	if err != nil && errors.Is(run.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		logf("grant", "pay due stopped after %s: %v", limit, err)
		return response, payDueTimedOut(limit)
	}
	return response, err
}

// previewPayDue checks live on-chain state and simulates due periodic schedules
// without signing or broadcasting, releasing the chain gate before confirmation.
func (a *API) previewPayDue(ctx context.Context, scope grantScope, cfg executionstore.ExecutionConfig, feeCap core.Units,
	schedules []grants.VerifiedGrant, approvals map[[32]byte][32]byte,
) (grants.PayDuePreview, error) {
	rt, err := a.openChain(ctx, scope.profile.ChainID)
	if err != nil {
		return grants.PayDuePreview{}, err
	}
	defer rt.close()
	current, err := a.grantScope(ctx)
	if err != nil {
		return grants.PayDuePreview{}, err
	}
	if current != scope || rt.profile != scope.profile || rt.config != cfg {
		return grants.PayDuePreview{}, grantScopeChanged()
	}
	if err := a.checkDelegateFunds(ctx, rt, schedules[0].Grant.Session); err != nil {
		return grants.PayDuePreview{}, err
	}
	executor, err := a.grantExecutor(ctx, rt)
	if err != nil {
		return grants.PayDuePreview{}, mapGrantError(err)
	}
	preview, err := executor.PreviewDue(ctx, grants.PayDueRequest{
		Owner: scope.owner, Grants: schedules, RiskApprovals: approvals, FeeCapWei: feeCap.BigInt(),
		CorrelationID: core.RefOf(ctx),
	})
	if err != nil {
		return grants.PayDuePreview{}, mapGrantError(err)
	}
	return preview, nil
}

// payDueTimeout bounds a manual Pay Due run: the wait for another chain
// operation (an autopay pass is bounded by autopayPassTimeout), then the
// on-chain checks, the local simulation and the broadcast.
const payDueTimeout = autopayPassTimeout + 2*time.Minute

func payDueTimedOut(limit time.Duration) *APIError {
	return NewError("pay_due_timeout", fmt.Sprintf(
		"Pay due stopped after %s. The RPC or the local simulation is slow, or another chain operation held the chain. "+
			"Check the grant's payments before you try again: a payment may already be pending.", limit.Round(time.Second)))
}

// dueSchedules lists the verified periodic grants of the scope's owner that
// are inside their start and expiry window, with their approved risk hashes.
// A grant whose revoke is on its way or on chain is left out and listed in
// revoking: it cannot pay any more.
func (a *API) dueSchedules(ctx context.Context, scope grantScope) (schedules []grants.VerifiedGrant, approvals map[[32]byte][32]byte, revoking []string, err error) {
	saved, err := a.executionStore.ListVerifiedGrants(ctx, scope.profile.ChainID, scope.owner)
	if err != nil {
		return nil, nil, nil, err
	}
	revokes, err := a.grantRevokes(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	approvals = map[[32]byte][32]byte{}
	now := uint64(a.clock().Unix())
	for _, entry := range saved {
		g := entry.Grant
		if grants.KindOf(g.Grant) != grants.KindPeriodic || g.Grant.Start > now ||
			g.Grant.Expiry <= now || g.Grant.Expiry-now <= grants.DefaultExpiryMargin {
			continue
		}
		if revokes[g.ID].pending {
			revoking = append(revoking, g.ID)
			continue
		}
		schedules = append(schedules, g)
		approvals[g.DelegationHash] = entry.RiskHash
	}
	return schedules, approvals, revoking, nil
}

// runPayDue redeems the due periods of the given schedules. Callers decide
// whether a confirmation is needed first: Pay Due asks, autopay does not,
// because the user approved each schedule when the grant was created.
// started, if set, runs once the chain gate is held and the pass will run.
func (a *API) runPayDue(ctx context.Context, scope grantScope, cfg executionstore.ExecutionConfig, feeCap core.Units,
	schedules []grants.VerifiedGrant, approvals map[[32]byte][32]byte, started func(),
) (PayDueResponse, grants.PayDueResult, error) {
	response := PayDueResponse{Payments: []GrantPaymentView{}}
	rt, err := a.openChain(ctx, scope.profile.ChainID)
	if err != nil {
		return response, grants.PayDueResult{}, err
	}
	defer rt.close()
	if started != nil {
		started()
	}
	current, err := a.grantScope(ctx)
	if err != nil {
		return response, grants.PayDueResult{}, err
	}
	if current != scope || rt.profile != scope.profile || rt.config != cfg {
		return response, grants.PayDueResult{}, grantScopeChanged()
	}
	// Recheck in-flight revokes after taking the chain gate so a RevokeGrant that raced
	// past dueSchedules or prompter.Confirm halts before simulation or broadcast.
	revokes, err := a.grantRevokes(ctx)
	if err != nil {
		return response, grants.PayDueResult{}, err
	}
	active := make([]grants.VerifiedGrant, 0, len(schedules))
	for _, g := range schedules {
		if revokes[g.ID].pending {
			response.Payments = append(response.Payments, GrantPaymentView{
				GrantID: g.ID, Status: "refused", Code: "grant_revoking", message: errGrantRevoking.Message,
			})
			continue
		}
		active = append(active, g)
	}
	schedules = active
	if len(schedules) == 0 {
		return response, grants.PayDueResult{}, nil
	}
	if err := a.checkDelegateFunds(ctx, rt, schedules[0].Grant.Session); err != nil {
		return response, grants.PayDueResult{}, err
	}
	executor, err := a.grantExecutor(ctx, rt)
	if err != nil {
		return response, grants.PayDueResult{}, mapGrantError(err)
	}
	logf("grant", "checking %d schedule(s) on chain", len(schedules))
	result, runErr := executor.PayDue(ctx, grants.PayDueRequest{
		Owner: scope.owner, Grants: schedules, RiskApprovals: approvals, FeeCapWei: feeCap.BigInt(),
		CorrelationID: core.RefOf(ctx),
		Yield:         func() bool { return isBackgroundChain(ctx) && a.chainWaiters.Load() > 0 },
	})
	if errors.Is(runErr, grants.ErrYielded) {
		return response, result, runErr
	}
	if len(result.Paid) == 0 && runErr != nil {
		return response, result, mapGrantError(runErr)
	}
	response.SkippedCount = len(result.SkippedGrantIDs)
	for _, id := range result.SkippedGrantIDs {
		response.SkipReasons = append(response.SkipReasons, result.SkipReasons[id])
	}
	response.Incomplete = runErr != nil
	type scheduledTxTrack struct {
		paid     grants.PaidGrantResult
		grantIDs []string
	}
	var txOrder [][32]byte
	txGroups := map[[32]byte]*scheduledTxTrack{}
	for _, paid := range result.Paid {
		view := GrantPaymentView{GrantID: paid.GrantID, Status: "refused", SimulationMode: paid.Simulation.Mode}
		if paid.TxHash != ([32]byte{}) {
			view.TxHash = "0x" + hex.EncodeToString(paid.TxHash[:])
			view.Status = "submitted"
			grp, ok := txGroups[paid.TxHash]
			if !ok {
				grp = &scheduledTxTrack{paid: paid}
				txGroups[paid.TxHash] = grp
				txOrder = append(txOrder, paid.TxHash)
			}
			if paid.GrantID != "" {
				grp.grantIDs = append(grp.grantIDs, paid.GrantID)
			}
		}
		if paid.Err != nil {
			mapped := mapGrantError(paid.Err)
			view.Code = mapped.Code
			view.message = mapped.Message
			if view.TxHash != "" {
				view.Status = "pending"
			}
		}
		response.Payments = append(response.Payments, view)
	}
	for _, txHash := range txOrder {
		grp := txGroups[txHash]
		a.trackScheduledPaymentInBackground(scope.profile.ChainID, grp.paid, grp.grantIDs)
	}
	return response, result, nil
}

// trackScheduledPaymentInBackground watches a broadcast periodic grant redemption
// (single or atomic batch sharing one TxHash) until finality, revert, or nonce-passed
// drop, mirroring allowance_track.go.
func (a *API) trackScheduledPaymentInBackground(chainID core.ChainID, paid grants.PaidGrantResult, grantIDs []string) {
	if a.paymentWork == nil || paid.TxHash == ([32]byte{}) {
		return
	}
	txHex := "0x" + hex.EncodeToString(paid.TxHash[:])
	key := "schedule:" + txHex
	if len(grantIDs) == 0 && paid.GrantID != "" {
		grantIDs = []string{paid.GrantID}
	}
	ids := append([]string(nil), grantIDs...)
	p := a.paymentWork
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctx.Err() != nil || p.track[key] {
		return
	}
	p.track[key] = true
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer func() {
			p.mu.Lock()
			delete(p.track, key)
			p.mu.Unlock()
		}()
		a.followScheduledPayment(p.ctx, chainID, paid, ids, txHex)
	}()
}

func (a *API) followScheduledPayment(ctx context.Context, chainID core.ChainID, paid grants.PaidGrantResult, grantIDs []string, txHex string) {
	delay, ceiling := 3*time.Second, 15*time.Second
	if chainID == core.Anvil {
		delay, ceiling = time.Second, 5*time.Second
	}
	unacked := paid.Err != nil
	deadline := a.clock().Add(observe.DefaultReplayWindow)
	for {
		pass, stop := context.WithTimeout(ctx, paymentPassTimeout)
		status, err := a.readScheduledPayment(pass, chainID, paid)
		stop()
		if err == nil && status != "" {
			if unacked && status != "dropped" {
				unacked = false
				if ackErr := a.executionStore.AcknowledgeTransaction(ctx, chainID, paid.Payload.From, paid.Nonce, paid.TxHash); ackErr != nil {
					logCause("schedule tracking", ackErr)
				}
			}
			if status == "confirmed" || status == "reverted" || status == "dropped" {
				for _, grantID := range grantIDs {
					a.notifyGrantPayment(GrantPaymentNotice{
						Source:  "schedule",
						GrantID: grantID,
						Status:  status,
						TxHash:  txHex,
					})
				}
				if chainID == core.Anvil {
					a.saveLocalnetCopy(ctx)
				}
				return
			}
		}
		if unacked && !a.clock().Before(deadline) {
			return
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			delay = min(delay*2, ceiling)
		}
	}
}

func (a *API) readScheduledPayment(ctx context.Context, chainID core.ChainID, paid grants.PaidGrantResult) (string, error) {
	rt, err := a.openChain(context.WithValue(ctx, passiveChainKey{}, true), chainID)
	if err != nil {
		return "", err
	}
	defer rt.close()
	obs, err := rt.observer.Observe(ctx, observe.VerifyPayload(paid.Payload), paid.TxHash, nil)
	switch {
	case errors.Is(err, observe.ErrNotFound):
		// Check whether the session key nonce moved past this tx.
		var latest uint64
		if _, nErr := rt.reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
			var err error
			latest, err = pass.Nonce(ctx, paid.Payload.From)
			return err
		}); nErr != nil {
			return "", nErr
		}
		if latest <= paid.Nonce {
			return "", nil
		}
		if obs2, err2 := rt.observer.Observe(ctx, observe.VerifyPayload(paid.Payload), paid.TxHash, nil); err2 == nil {
			if obs2.Status == observe.Reverted {
				return "reverted", nil
			}
			if obs2.Status == observe.Succeeded && obs2.Finalized {
				return "confirmed", nil
			}
			return "submitted", nil
		} else if !errors.Is(err2, observe.ErrNotFound) {
			return "", err2
		}
		return "dropped", nil
	case err != nil:
		return "", err
	case obs.Status == observe.Reverted:
		return "reverted", nil
	case obs.Status == observe.Succeeded && obs.Finalized:
		return "confirmed", nil
	default:
		return "submitted", nil
	}
}

func (a *API) grantExecutor(ctx context.Context, rt *chainRuntime) (*grants.Executor, error) {
	signer, err := a.grantSigner(ctx, rt)
	if err != nil {
		return nil, err
	}
	return grants.NewExecutor(grants.ExecutorConfig{
		Reader: rt.reader, Registry: rt.registry, Simulator: rt.simulator, Signer: signer, Clock: a.clock,
	})
}

// grantSigner is the session signer of rt's chain, which broadcasts through rt's RPC profile.
func (a *API) grantSigner(ctx context.Context, rt *chainRuntime) (*session.Signer, error) {
	keys, err := a.grantKeys()
	if err != nil {
		return nil, err
	}
	raw, err := a.loadChainURL(ctx, rt.profile)
	if err != nil {
		return nil, err
	}
	defer secrets.Wipe(raw)
	ep, err := a.addChainEndpoint(ctx, rt, string(raw), rt.profile.SafeOrigin, egress.PurposeBroadcast)
	if err != nil {
		return nil, err
	}
	broadcast, err := rpc.NewBroadcast(ep)
	if err != nil {
		return nil, err
	}
	return session.NewSigner(session.SignerConfig{
		Keys: keys, Nonces: a.executionStore, Reader: rt.rpc, Broadcast: broadcast, Clock: a.clock,
	})
}

type RevokeGrantRequest struct {
	GrantID string `json:"grantId"`
}

type RevokeGrantResponse struct {
	Operation WalletOperationInfo `json:"operation"`
	ActionID  string              `json:"actionId"`
	// Queued says the revoke waits for the wallet request before it (grant_revoke_queue.go).
	Queued bool `json:"queued,omitempty"`
}

var errGrantRevoking = NewError("grant_revoking", "A revoke of this grant is on its way. The grant cannot pay any more.")

// RevokeGrant disables a verified grant on chain from the owner's wallet: one
// disableDelegation call, simulated on the separate fork, shown in a native dialog,
// and sent through disable_grant. The grant reads revoked only once the chain says so.
func (a *API) RevokeGrant(ctx context.Context, req RevokeGrantRequest) (RevokeGrantResponse, error) {
	return a.revokeOrQueue(ctx, req, false)
}

// grantStatus is the status of one saved grant: from its on-chain state when it was read,
// else from a pending revoke or the expiry.
func grantStatus(g grants.VerifiedGrant, state *grants.OnchainState, pending bool, now time.Time) string {
	switch {
	case state != nil:
		return string(grants.StatusOf(g, *state, pending, now))
	case pending:
		return string(grants.StatusRevokePending)
	case uint64(now.Unix()) >= g.Grant.Expiry:
		return string(grants.StatusExpired)
	}
	return ""
}

// revokeGrant is RevokeGrant; fromChat records that the user asked in chat, not by a click.
func (a *API) revokeGrant(ctx context.Context, req RevokeGrantRequest, fromChat bool) (RevokeGrantResponse, error) {
	clickAt := a.clock().UnixMilli()
	scope, err := a.grantScope(ctx)
	if err != nil {
		return RevokeGrantResponse{}, err
	}
	if err := a.requirePrompter(); err != nil {
		return RevokeGrantResponse{}, err
	}
	if a.actionBridge == nil {
		return RevokeGrantResponse{}, NewError("bridge_unavailable", "The browser wallet bridge is unavailable.")
	}
	saved, err := a.executionStore.ListVerifiedGrants(ctx, scope.profile.ChainID, scope.owner)
	if err != nil {
		return RevokeGrantResponse{}, mapGrantError(err)
	}
	var vg grants.VerifiedGrant
	var grantRisk [32]byte
	for _, entry := range saved {
		if entry.Grant.ID == req.GrantID {
			vg, grantRisk = entry.Grant, entry.RiskHash
		}
	}
	if vg.ID == "" {
		return RevokeGrantResponse{}, NewError("grant_not_found", "The grant was not found for this wallet and network.")
	}
	x402 := vg.Grant.X402
	if x402 {
		if err := vg.Grant.Check(); err != nil {
			return RevokeGrantResponse{}, mapGrantError(err)
		}
	}
	if !x402 && len(vg.Grant.Recipients) != 1 {
		return RevokeGrantResponse{}, NewError("revoke_unsupported", "This grant pays more than one recipient, and Access Layer can revoke only a grant with one recipient. Revoke it in your wallet.")
	}
	revokes, err := a.grantRevokes(ctx)
	if err != nil {
		return RevokeGrantResponse{}, err
	}
	if revokes[vg.ID].pending {
		return RevokeGrantResponse{}, errGrantRevoking
	}
	browser, err := a.resolveWalletBrowser(ctx)
	if err != nil {
		return RevokeGrantResponse{}, err
	}
	payload, err := grants.BuildDisablePayload(vg)
	if err != nil {
		return RevokeGrantResponse{}, mapGrantError(err)
	}
	// The review at the click, its dispatch and its tracking all file under the call action.
	ctx, actionID, err := panelScope(ctx)
	if err != nil {
		return RevokeGrantResponse{}, err
	}
	// The chain gate is held for the review only, and taken again for the dispatch, so
	// the dialog never blocks other chain work.
	review, err := a.prepareCallAs(ctx, scope.profile.ChainID, scope.owner, actionID, execution.CallDisableGrant, payload)
	if err != nil {
		return RevokeGrantResponse{}, callError(err)
	}
	// A request still open at this nonce would refuse the dispatch after the dialog, so the
	// revoke waits before the dialog instead.
	if busy, err := a.executionStore.NonceBusy(ctx, scope.profile.ChainID, scope.owner, review.Nonce); err != nil {
		return RevokeGrantResponse{}, err
	} else if busy {
		return RevokeGrantResponse{}, errRevokeWaits
	}
	terms := revokeTerms(vg)
	review.GrantID, review.Terms = vg.ID, &terms
	fee, err := core.FormatETHBigInt(new(big.Int).Mul(review.Quote.MaxFee.BigInt(), new(big.Int).SetUint64(review.Quote.GasLimit)))
	if err != nil {
		return RevokeGrantResponse{}, callError(err)
	}
	view := newGrantView(vg.ID, vg.ChainID, vg.Asset, vg.Decimals, vg.Grant)
	dialog := ConfirmRequest{
		Title:   "Revoke this grant?",
		Message: grantDisplayTerms(view) + "\nQuoted maximum network fee " + fee + " ETH. Check the final fee in your wallet.",
		Detail: "Network " + scope.profile.ChainID.Name() + " from " + scope.owner.Checksum() +
			". Once the revoke is on chain, the session key cannot pay from this grant.",
		ConfirmLabel: "Open wallet", CancelLabel: "Cancel",
	}
	// The click, the dialog and the wallet's answer are recorded under the call action. A
	// dialog that cannot be recorded with placeholders is not shown.
	how := "You clicked Revoke on"
	if fromChat {
		how = "You asked in chat to revoke"
	}
	asked := how + " the x402 budget."
	recipients := []string{}
	handles := map[core.Address]string{scope.owner: callOwnerHandle}
	if x402 {
		dialog.Title = "Revoke this x402 budget?"
		dialog.Detail += fmt.Sprintf("\nDelegation 0x%x", vg.Delegation.Hash())
	} else {
		recipient := fmt.Sprintf(grantRecipientHandle, 1)
		asked = how + " the grant to " + recipient + "."
		recipients = append(recipients, recipient)
		handles[vg.Grant.Recipients[0]] = recipient
	}
	mandate, err := newCallMandate(actionID, actionID, mandateAsked{
		Subject: mandateDisableGrant, Text: asked,
		Constraints: mandateConstraints{Recipients: recipients, Amount: view.Amount, Asset: view.Asset, Chain: scope.profile.ChainID,
			PeriodSeconds: vg.Grant.PeriodSeconds, ExpiresAt: vg.Grant.Expiry, Terms: hex.EncodeToString(grantRisk[:])},
		AtMs: clickAt,
	})
	if err != nil {
		return RevokeGrantResponse{}, errMandateRecord()
	}
	recorded, err := recordDialog(dialog, fixedResolver(handles))
	if err != nil {
		return RevokeGrantResponse{}, errMandateRecord()
	}
	yes, err := a.prompter.Confirm(ctx, dialog)
	if err != nil {
		return RevokeGrantResponse{}, NewError("approval_declined", "Wallet approval was not opened.")
	}
	if err := a.recordCallDecision(ctx, mandate, recorded, review.RiskHash(), yes); err != nil && yes {
		return RevokeGrantResponse{}, errMandateRecord()
	}
	if !yes {
		return RevokeGrantResponse{}, NewError("approval_declined", "Wallet approval was not opened.")
	}
	if x402 {
		// A payment checks pending revokes and signs under this same lock.
		a.x402.mu.Lock()
		defer a.x402.mu.Unlock()
	}
	if current, err := a.grantScope(ctx); err != nil || current != scope {
		return RevokeGrantResponse{}, grantScopeChanged()
	}
	op, err := a.dispatchCall(ctx, scope.profile.ChainID, scope.owner, review, browser)
	if err != nil {
		return RevokeGrantResponse{}, callError(err)
	}
	a.startCallTracker(review.ID)
	return RevokeGrantResponse{
		Operation: WalletOperationInfo{OperationID: op.OperationID, Kind: string(op.Kind), MatchingCode: op.MatchingCode,
			TargetChainID: uint64(op.TargetChainID), ExpiresAtMs: op.ExpiresAt.UnixMilli()},
		ActionID: review.ID,
	}, nil
}

// revokeTerms is the display text of vg that the disable_grant page shows.
func revokeTerms(vg grants.VerifiedGrant) walletbridge.GrantTerms {
	amount := vg.Grant.Total
	if vg.Grant.PeriodSeconds > 0 {
		amount = vg.Grant.PeriodAmount
	}
	terms := walletbridge.GrantTerms{
		Asset: vg.Asset, Amount: amount.String(), Decimals: vg.Decimals,
		PeriodSeconds: vg.Grant.PeriodSeconds, ExpiresAt: vg.Grant.Expiry, X402: vg.Grant.X402,
	}
	if !terms.X402 {
		terms.Recipient = vg.Grant.Recipients[0].Checksum()
	}
	return terms
}

type grantRevoke struct {
	actionID string
	pending  bool
}

// grantRevokes maps each grant ID to its latest revoke, and says whether a revoke
// still counts against the grant: one on its way or already on chain.
func (a *API) grantRevokes(ctx context.Context) (map[string]grantRevoke, error) {
	actions, err := a.executionStore.ListCallActions(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]grantRevoke{}
	for _, action := range actions {
		if action.Kind != execution.CallDisableGrant || action.GrantID == "" {
			continue
		}
		r, seen := out[action.GrantID]
		if !seen {
			r.actionID = action.ID
		}
		if executionstore.IsRevokePendingState(attempt.State(action.State)) {
			r.pending = true
		}
		out[action.GrantID] = r
	}
	return out, nil
}

// readGrantStates reads the on-chain state of the owner's grants at one head.
func (a *API) readGrantStates(ctx context.Context, scope grantScope, vgs []grants.VerifiedGrant) ([]grants.OnchainState, error) {
	rt, err := a.openChainAtProfile(ctx, scope.profile.ChainID, &scope.profile)
	if err != nil {
		return nil, err
	}
	defer rt.close()
	return grants.ReadGrantsState(ctx, rt.reader, scope.owner, vgs, a.clock)
}

// prepareCallAs reviews one typed call under the chain gate and releases the gate before
// it returns, so a native dialog that follows holds no gate.
func (a *API) prepareCallAs(ctx context.Context, chainID core.ChainID, owner core.Address, id string, kind execution.CallActionKind, p chain.Payload) (execution.CallReview, error) {
	coord, done, err := a.callChain(ctx, chainID, owner)
	if err != nil {
		return execution.CallReview{}, err
	}
	defer done()
	return coord.PrepareCallAs(ctx, id, kind, p, coord.Targets(), a.clock())
}

// dispatchCall takes the chain gate again for a reviewed call. DispatchCall prepares the
// call again at a fresh head and refuses a changed payload, nonce, decimals, decoded call
// or fee, so the gate need not be held across the dialog.
func (a *API) dispatchCall(ctx context.Context, chainID core.ChainID, owner core.Address, review execution.CallReview, browser string) (walletbridge.Operation, error) {
	coord, done, err := a.callChain(ctx, chainID, owner)
	if err != nil {
		return walletbridge.Operation{}, err
	}
	defer done()
	if review.Kind == execution.CallDisableGrant && review.GrantID != "" {
		revokes, err := a.grantRevokes(ctx)
		if err != nil {
			return walletbridge.Operation{}, err
		}
		if revokes[review.GrantID].pending {
			return walletbridge.Operation{}, errGrantRevoking
		}
	}
	return coord.DispatchCall(ctx, review, a.actionBridge, browser, a.clock)
}

// callError maps a typed-call refusal for the UI.
func callError(err error) error {
	if errors.Is(err, execution.ErrInvalidCall) {
		return NewError("call_refused", "Access Layer cannot sign this call.")
	}
	return paymentError(err)
}

// checkDelegateFunds refuses a grant payment before any simulation when the
// delegate key that sends it has no ETH: it pays the network fee, and the
// simulator would only find that out after a full fork run.
func (a *API) checkDelegateFunds(ctx context.Context, rt *chainRuntime, delegate core.Address) error {
	var balance core.Wei
	if _, err := rt.reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
		var err error
		balance, err = pass.Balance(ctx, delegate)
		return err
	}); err != nil {
		return mapGrantError(err)
	}
	if balance.IsZero() {
		logf("grant", "the grant delegate has 0 ETH")
		return NewError("delegate_fee_funds", "The grant delegate "+delegate.Checksum()+
			" has no ETH to pay network fees. Send it a little Sepolia ETH (0.01 ETH is plenty), then try again.")
	}
	return nil
}

type grantScope struct {
	owner   core.Address
	profile store.RPCProfile
}

func (a *API) grantScope(ctx context.Context) (grantScope, error) {
	if err := a.requireStore(); err != nil {
		return grantScope{}, err
	}
	if a.executionStore == nil {
		return grantScope{}, NewError("storage_unavailable", "local grant storage is unavailable")
	}
	wallet, err := a.store.GetWalletState(ctx)
	if err != nil {
		return grantScope{}, err
	}
	if wallet == nil || wallet.Source != store.WalletSourceBridge || wallet.ReportedChainID == nil || wallet.Address.IsZero() {
		return grantScope{}, NewError("wallet_required", "connect a browser wallet to manage its grants")
	}
	_, profile, err := a.activeChainProfile(ctx, core.ChainID(*wallet.ReportedChainID))
	if err != nil {
		return grantScope{}, err
	}
	return grantScope{owner: wallet.Address, profile: profile}, nil
}

func grantScopeChanged() *APIError {
	return NewError("grant_scope_changed", "the wallet or RPC configuration changed; review the grant again")
}

func (a *API) lookupGrantRequest(ctx context.Context, scope grantScope, id string) (executionstore.GrantRequest, error) {
	request, err := a.executionStore.GetGrantRequest(ctx, scope.profile, scope.owner, id)
	if errors.Is(err, store.ErrNotFound) {
		return executionstore.GrantRequest{}, NewError("grant_request_not_found", "grant request was not found for this wallet and RPC profile")
	}
	return request, err
}

func (a *API) grantRequestStatus(ctx context.Context, scope grantScope, req executionstore.GrantRequest) (TrackGrantResponse, error) {
	if req.Status == executionstore.GrantWaiting && req.ExpiresAtMs < a.clock().UnixMilli() {
		return TrackGrantResponse{Status: "expired"}, nil
	}
	out := TrackGrantResponse{Status: req.Status}
	if req.Status == executionstore.GrantVerified {
		saved, err := a.executionStore.ListVerifiedGrants(ctx, scope.profile.ChainID, scope.owner)
		if err != nil {
			return TrackGrantResponse{}, err
		}
		for _, entry := range saved {
			g := entry.Grant
			if g.ID == req.OperationID {
				view := newGrantView(g.ID, g.ChainID, g.Asset, g.Decimals, g.Grant)
				out.Grant = &view
				break
			}
		}
	}
	return out, nil
}

func (a *API) grantKeys() (*session.KeyManager, error) {
	keys, err := session.NewKeyManager(a.secrets)
	if err != nil {
		return nil, mapGrantError(err)
	}
	return keys, nil
}

func newGrantView(id string, chainID core.ChainID, asset string, decimals uint8, g build.Grant) GrantView {
	kind, amount := grants.KindOf(g), g.Total
	if g.PeriodSeconds != 0 {
		amount = g.PeriodAmount
	}
	recipients := make([]string, 0, len(g.Recipients))
	for _, address := range g.Recipients {
		recipients = append(recipients, address.Checksum())
	}
	delegate := ""
	if !g.Session.IsZero() {
		delegate = g.Session.Checksum()
	}
	return GrantView{
		ID: id, ChainID: chainID, Asset: asset, Kind: string(kind), Recipients: recipients, Delegate: delegate,
		Amount: amount.FormatDecimals(decimals), PeriodSeconds: g.PeriodSeconds, StartsAt: g.Start, ExpiresAt: g.Expiry,
	}
}

func grantDisplayTerms(g GrantView) string {
	amount := fmt.Sprintf("%s %s total", g.Amount, g.Asset)
	if g.PeriodSeconds > 0 {
		amount = fmt.Sprintf("%s %s every %d seconds", g.Amount, g.Asset, g.PeriodSeconds)
	}
	if g.Kind == string(grants.KindX402) {
		return amount + " for x402 payments to any site, each bound to one exact amount and recipient"
	}
	return fmt.Sprintf("%s to %s", amount, strings.Join(g.Recipients, ", "))
}

func parseGrantAmount(raw string, decimals uint8) (core.Units, error) {
	raw = strings.TrimSpace(raw)
	whole, fraction, hasDot := strings.Cut(raw, ".")
	if len(raw) > 335 || whole == "" || (hasDot && fraction == "") || len(fraction) > int(decimals) {
		return core.Units{}, core.ErrInvalidUnits
	}
	value, err := core.ParseUnits(whole + fraction + strings.Repeat("0", int(decimals)-len(fraction)))
	if err != nil || value.IsZero() {
		return core.Units{}, core.ErrInvalidUnits
	}
	return value, nil
}

func mapGrantError(err error) *APIError {
	logCause("grant", err)
	switch {
	case errors.Is(err, grants.ErrVerificationFailed):
		return NewError("grant_verification_failed", "the wallet's signed grant does not match the locally approved permission")
	case errors.Is(err, grants.ErrFrameworkCode):
		return NewError("grant_framework_unavailable", "The required delegation contracts are missing or differ from the supported deployment.")
	case errors.Is(err, grants.ErrOwnerNotDelegated):
		return NewError("owner_not_delegated", "the owner has not activated the required smart account on this network")
	case errors.Is(err, grants.ErrPerPaymentExceeded):
		return NewError("grant_per_payment_exceeded", "the payment is larger than the grant allows per payment")
	case errors.Is(err, grants.ErrAllowanceExceeded):
		return NewError("grant_allowance_exceeded", "the payment is larger than what is left of the allowance")
	case errors.Is(err, grants.ErrGrantExpired), errors.Is(err, grants.ErrGrantNotStarted):
		return NewError("grant_outside_window", "the grant is not active at this time")
	case errors.Is(err, grants.ErrGrantInactive):
		return NewError("grant_inactive", "the grant is disabled or revoked on-chain")
	case errors.Is(err, grants.ErrIntentNotExact):
		return NewError("grant_intent_required", "only an exact send request can use a grant")
	case errors.Is(err, grants.ErrInvalidGrant), errors.Is(err, build.ErrInvalidGrant):
		return NewError("invalid_grant", "the requested terms do not form a supported grant")
	case errors.Is(err, sim.ErrUnavailable), errors.Is(err, sim.ErrRPCFallbackDisabled):
		return simulationAvailabilityError(err)
	case errors.Is(err, sim.ErrFeeCapExceeded), errors.Is(err, session.ErrFeeCapExceeded):
		return NewError("fee_cap_exceeded", "the estimated transaction fee exceeds the approved cap")
	case errors.Is(err, sim.ErrGasFunds), errors.Is(err, session.ErrGasFunds):
		return NewError("delegate_fee_funds", "the delegate lacks ETH to cover the transaction fee")
	case errors.Is(err, session.ErrUnresolvedBroadcast):
		return errUnresolvedBroadcast
	case errors.Is(err, session.ErrGrantRevoking):
		return errGrantRevoking
	case errors.Is(err, session.ErrStoreUnavailable):
		return mapKeychainAPIError(secrets.ErrUnavailable)
	case errors.Is(err, secrets.ErrLocked), errors.Is(err, secrets.ErrUserDenied), errors.Is(err, secrets.ErrUnavailable),
		errors.Is(err, session.ErrKeyNotFound):
		return mapKeychainAPIError(err)
	default:
		return mapChainAPIError(err)
	}
}

// finishReturnedGrants verifies and saves each grant request that the wallet returned but no
// TrackGrant finished, such as one whose tracking an app restart cut or one approved after
// the chat last looked (DA-151). It runs the same checks as TrackGrant; a request that fails
// them is marked failed there, and any other failure leaves it for the next listing.
func (a *API) finishReturnedGrants(ctx context.Context, scope grantScope) {
	pending, err := a.executionStore.ListPendingGrantRequests(ctx, scope.profile, scope.owner, a.clock().UnixMilli())
	if err != nil {
		logCause("grant", err)
		return
	}
	for _, p := range pending {
		if p.Status != executionstore.GrantReturned {
			continue
		}
		if _, err := a.TrackGrant(ctx, TrackGrantRequest{OperationID: p.OperationID}); err != nil {
			logCause("grant", err)
		}
	}
}
