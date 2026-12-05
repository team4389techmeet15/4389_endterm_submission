package app

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain"
	"accesslayer/internal/chain/observe"
	"accesslayer/internal/chain/query"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/execution"
	"accesslayer/internal/permission"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/record"
	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
)

const maxPrivateNoteBytes = 500

type ListPaymentsRequest struct {
	ConversationID string `json:"conversationId,omitempty"`
}

type paymentDetailsView struct {
	Allowance   bool            `json:"allowance,omitempty"`
	Transfer    bool            `json:"transfer"`
	ChainID     core.ChainID    `json:"chainId"`
	From        string          `json:"from"`
	Legs        []reviewLegView `json:"legs"`
	GrantID     string          `json:"grantId,omitempty"`
	UpdatedAtMs int64           `json:"updatedAtMs,omitempty"`
}

type pendingPaymentView struct {
	Details     *paymentDetailsView `json:"details,omitempty"`
	ReviewID    string              `json:"reviewId"`
	State       string              `json:"state"`
	TxHash      string              `json:"txHash,omitempty"`
	PrivateNote string              `json:"privateNote,omitempty"`
	// Outcome names what took the payment's nonce in the wallet: sped_up,
	// cancelled_in_wallet or replaced_by_other. ReplacedBy is that transaction.
	Outcome    string `json:"outcome,omitempty"`
	ReplacedBy string `json:"replacedBy,omitempty"`
}

type receiptView struct {
	Details              *paymentDetailsView `json:"details,omitempty"`
	BlockNumber          uint64              `json:"blockNumber,omitempty"`
	Confirmations        uint64              `json:"confirmations,omitempty"`
	EffectiveGasPriceWei string              `json:"effectiveGasPriceWei,omitempty"`
	ReviewID             string              `json:"reviewId"`
	TxHash               string              `json:"txHash"`
	Status               string              `json:"status"`
	ChainID              core.ChainID        `json:"chainId"`
	FeeEdited            bool                `json:"feeEdited"`
	QuotedFeeCapWei      string              `json:"quotedFeeCapWei"`
	SignedFeeCapWei      string              `json:"signedFeeCapWei"`
	ActualFeeWei         string              `json:"actualFeeWei"`
	LogFindings          []string            `json:"logFindings"`
	PrivateNote          string              `json:"privateNote,omitempty"`
	Outcome              string              `json:"outcome,omitempty"`
	ReplacedBy           string              `json:"replacedBy,omitempty"`
}

type ListPaymentsResponse struct {
	Proposals []paymentProposal    `json:"proposals"`
	Receipts  []receiptView        `json:"receipts"`
	Pending   []pendingPaymentView `json:"pending"`
	// AllowanceUnsent lists the allowance payments of drafts that no node acknowledged.
	AllowanceUnsent []allowanceUnsentView `json:"allowanceUnsent"`
}

func (a *API) ListPayments(ctx context.Context, req ListPaymentsRequest) (ListPaymentsResponse, error) {
	out := ListPaymentsResponse{Proposals: []paymentProposal{}, Receipts: []receiptView{}, Pending: []pendingPaymentView{},
		AllowanceUnsent: []allowanceUnsentView{}}
	if err := a.requireStore(); err != nil {
		return out, err
	}
	rows, err := a.store.ListDrafts(ctx, req.ConversationID)
	if err != nil {
		return out, paymentError(err)
	}
	for _, row := range rows {
		d, err := decodeDraft(row)
		if err != nil {
			return out, paymentError(err)
		}
		out.Proposals = append(out.Proposals, d.view())
	}
	if err := a.appendCallPayments(ctx, rows, &out); err != nil {
		return out, paymentError(err)
	}
	if out.AllowanceUnsent, err = a.unsentAllowancePayments(ctx, req.ConversationID); err != nil {
		return out, paymentError(err)
	}
	ids, err := a.executionStore.ActiveExecutionIDs(ctx)
	if err != nil {
		return out, paymentError(err)
	}
	for _, id := range ids {
		d, err := a.executionStore.GetExecution(ctx, id)
		if err != nil {
			return out, paymentError(err)
		}
		if !paymentMatchesConversation(d, req.ConversationID) {
			continue
		}
		pView := toPendingView(d)
		if len(d.Review.Members) > 0 {
			note, err := a.executionStore.PrivateExecutionNote(ctx, d.Review.Members[0].Record.ID)
			if err != nil {
				return out, paymentError(err)
			}
			pView.PrivateNote = note
		}
		out.Pending = append(out.Pending, pView)
	}
	rowsReceipts, err := a.executionStore.ListExecutionReceipts(ctx)
	if err != nil {
		return out, paymentError(err)
	}
	for _, item := range rowsReceipts {
		rView := toReceiptView(item.ReviewID, item.Quote.MaxFee.String(), item.Receipt)
		if d, err := a.executionStore.GetExecution(ctx, item.ReviewID); err == nil {
			if !paymentMatchesConversation(d, req.ConversationID) {
				continue
			}
			rView = withOutcome(rView, d)
		} else if req.ConversationID != "" {
			continue
		}
		if item.PrimaryRecordID != "" {
			note, err := a.executionStore.PrivateExecutionNote(ctx, item.PrimaryRecordID)
			if err != nil {
				return out, paymentError(err)
			}
			rView.PrivateNote = note
		}
		out.Receipts = append(out.Receipts, rView)
	}
	if err := a.appendEventPayments(ctx, req.ConversationID, &out); err != nil {
		return out, paymentError(err)
	}
	return out, nil
}

// appendCallPayments adds each sent call draft of rows, such as a bridge or a swap through a
// protocol, as a pending payment, and once its transaction is in a block as a receipt, both
// read from its call action, which keeps the draft's ID (Proposal DA-155). The panel then
// tracks it as it tracks a transfer.
func (a *API) appendCallPayments(ctx context.Context, rows []store.Draft, out *ListPaymentsResponse) error {
	now := a.clock().UnixMilli()
	for _, row := range rows {
		cd, ok := decodeCallDraft(row.Snapshot)
		if !ok {
			continue
		}
		action, err := a.executionStore.GetCallAction(ctx, row.ID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		v := toCallView(action, now)
		// The line shows what the call sends, or else what it receives: an LP action's own
		// amount is a position, not an amount of a token.
		amount, asset := cd.Amount, cd.Asset
		if moves := append(slices.Clone(cd.Sends), cd.Receives...); len(moves) > 0 {
			units, _ := core.UnitsFromBigInt(moves[0].Units)
			amount, asset = units.FormatDecimals(moves[0].Decimals), moves[0].Asset
		}
		details := &paymentDetailsView{ChainID: action.ChainID, From: action.Sender.Checksum(), UpdatedAtMs: action.UpdatedAtMs,
			Legs: []reviewLegView{{ID: row.ID, Draft: row.ID, To: cd.view().Target, Asset: asset, Amount: amount}}}
		var snap execution.CallSnapshot
		if err := json.Unmarshal(action.Snapshot, &snap); err == nil && snap.Observation != nil && snap.Observation.BlockNumber > 0 && v.TxHash != "" {
			o := snap.Observation
			out.Receipts = append(out.Receipts, receiptView{Details: details, BlockNumber: o.BlockNumber, Confirmations: o.Confirmations,
				EffectiveGasPriceWei: o.EffectiveGasPrice.String(), ReviewID: row.ID, TxHash: v.TxHash, Status: string(o.Status), ChainID: action.ChainID,
				FeeEdited: o.FeeEdited, QuotedFeeCapWei: snap.Review.Quote.MaxFee.String(), SignedFeeCapWei: o.FeeCap.String(),
				ActualFeeWei: o.ActualFeeWei.String(), LogFindings: []string{}, Outcome: v.Outcome, ReplacedBy: v.ReplacedBy})
			continue
		}
		out.Pending = append(out.Pending, pendingPaymentView{Details: details, ReviewID: row.ID, State: action.State, TxHash: v.TxHash,
			Outcome: v.Outcome, ReplacedBy: v.ReplacedBy})
	}
	return nil
}

// appendEventPayments restores allowance tracking without another network request.
func (a *API) appendEventPayments(ctx context.Context, conversationID string, out *ListPaymentsResponse) error {
	events, err := a.store.ListPaymentEvents(ctx, conversationID)
	if err != nil {
		return err
	}
	latest := map[string]eventPayload{}
	order := []string{}
	for _, event := range events {
		var payload eventPayload
		if json.Unmarshal([]byte(event.PayloadJSON), &payload) != nil || payload.ReviewID == "" || (payload.Payment == nil && payload.Receipt == nil) {
			continue
		}
		if _, ok := latest[payload.ReviewID]; !ok {
			order = append(order, payload.ReviewID)
		}
		latest[payload.ReviewID] = payload
	}
	for _, id := range order {
		if slices.ContainsFunc(out.Pending, func(p pendingPaymentView) bool { return p.ReviewID == id }) || slices.ContainsFunc(out.Receipts, func(r receiptView) bool { return r.ReviewID == id }) {
			continue
		}
		p := latest[id]
		if p.Receipt != nil {
			out.Receipts = append(out.Receipts, *p.Receipt)
		} else if p.Payment != nil {
			out.Pending = append(out.Pending, *p.Payment)
		}
	}
	return nil
}

type PaymentIDRequest struct {
	ID string `json:"id"`
}
type DiscardPaymentResponse struct {
	Discarded bool `json:"discarded"`
}

func (a *API) DiscardPayment(ctx context.Context, req PaymentIDRequest) (DiscardPaymentResponse, error) {
	if err := a.requireStore(); err != nil {
		return DiscardPaymentResponse{}, err
	}
	row, err := a.store.GetDraft(ctx, req.ID)
	if err != nil {
		return DiscardPaymentResponse{}, paymentError(err)
	}
	if !row.Closed {
		if err := a.store.ChangeDraft(ctx, row, row.Snapshot, true); err != nil {
			return DiscardPaymentResponse{}, paymentError(err)
		}
		a.recordDraftEvent(ctx, store.EventDraftDiscarded, row, "")
	}
	return DiscardPaymentResponse{true}, nil
}

type PreparePaymentRequest struct {
	IDs []string `json:"ids"`
}

type reviewLegView struct {
	// ID is the leg's record: the draft's id for its first call. Draft is the draft's id.
	ID     string `json:"id"`
	Draft  string `json:"draft"`
	To     string `json:"to"`
	Asset  string `json:"asset"`
	Amount string `json:"amount"`
	// Name is the ENS name the user gave for To.
	Name string `json:"name,omitempty"`
	// Swap, for a swap through the router at To, names what it buys.
	Swap string `json:"swap,omitempty"`
	// Spoken is true when the amount came from voice; the user types it before approval (DA-58).
	Spoken bool `json:"spoken,omitempty"`
	// Pasted marks a leg whose amount came from pasted text (paste provenance, Proposal):
	// like a spoken leg, the user types its amount on the review before the wallet opens.
	Pasted bool `json:"pasted,omitempty"`
	// Conversion says how the amount came from US dollars when the draft was made. Only the
	// app shows it.
	Conversion string `json:"conversion,omitempty"`
}

// decodedCallView is one call the wallet signs, decoded from the reviewed
// payload. Amount is in whole units of Asset.
type decodedCallView struct {
	Kind      string `json:"kind"`
	Target    string `json:"target"`
	Recipient string `json:"recipient,omitempty"`
	Amount    string `json:"amount,omitempty"`
	Asset     string `json:"asset,omitempty"`
	Selector  string `json:"selector,omitempty"`
}

// balanceDeltaView is one simulated balance change in whole units. Delta
// carries its sign.
type balanceDeltaView struct {
	Account     string `json:"account"`
	Asset       string `json:"asset"`
	Before      string `json:"before"`
	After       string `json:"after"`
	Delta       string `json:"delta"`
	AfterMaxFee string `json:"afterMaxFee,omitempty"`
}

type pinnedBlockView struct {
	Number uint64 `json:"number"`
	Hash   string `json:"hash"`
}

type paymentReviewView struct {
	ID               string          `json:"id"`
	RiskHash         string          `json:"riskHash"`
	ChainID          core.ChainID    `json:"chainId"`
	From             string          `json:"from"`
	Legs             []reviewLegView `json:"legs"`
	FeeCapWei        string          `json:"feeCapWei"`
	MaxNetworkFeeWei string          `json:"maxNetworkFeeWei"`
	// GasSpeedFeesWei is each gas speed's fee at the review block's base fee.
	GasSpeedFeesWei    map[execution.GasSpeed]string `json:"gasSpeedFeesWei,omitempty"`
	Simulation         string                        `json:"simulation"`
	ContractRecipients []string                      `json:"contractRecipients,omitempty"`
	Warnings           []string                      `json:"warnings"`
	WarningCodes       []string                      `json:"warningCodes"`
	Public             []string                      `json:"public"`
	ExpiresAtMs        int64                         `json:"expiresAtMs"`
	DecodedCalls       []decodedCallView             `json:"decodedCalls"`
	BalanceDeltas      []balanceDeltaView            `json:"balanceDeltas"`
	PinnedBlock        pinnedBlockView               `json:"pinnedBlock"`
	// Allowance is set when a click may pay the review's one draft from a verified allowance
	// (DA-57). Only the page reads it.
	Allowance *allowanceOffer `json:"allowance,omitempty"`
}

type PreparePaymentResponse struct {
	Review paymentReviewView `json:"review"`
}

func (a *API) PreparePayment(ctx context.Context, req PreparePaymentRequest) (PreparePaymentResponse, error) {
	start := time.Now()
	logf("review", "prepare %d payment(s) started", len(req.IDs))
	out, err := a.preparePaymentView(ctx, req)
	logf("review", "prepare finished in %s, err=%v", time.Since(start).Round(time.Millisecond), err)
	return out, err
}

func (a *API) preparePaymentView(ctx context.Context, req PreparePaymentRequest) (PreparePaymentResponse, error) {
	if err := a.requireStore(); err != nil {
		return PreparePaymentResponse{}, err
	}
	if len(req.IDs) == 1 {
		// A draft tool simulated the draft once and saved its review (spec 11.3).
		if review, ok := a.savedReview(ctx, req.IDs[0]); ok {
			return a.openReviewView(ctx, review), nil
		}
	}
	review, err := a.preparePayment(ctx, req.IDs)
	if err != nil {
		return PreparePaymentResponse{}, paymentError(err)
	}
	return a.openReviewView(ctx, review), nil
}

// savedReview is the latest review of draft id when the page opens the draft alone and the
// review can still serve it: unconfirmed, with at least half its time left, holding exactly
// the draft's calls as they stand, for the active network and the connected wallet.
func (a *API) savedReview(ctx context.Context, id string) (execution.Review, bool) {
	link, err := a.store.PaymentLinkForRecord(ctx, id)
	if err != nil || link.Confirmed {
		return execution.Review{}, false
	}
	review, err := a.executionStore.GetExecutionReview(ctx, link.ReviewID)
	if err != nil || review.Expired(a.clock().Add(attempt.StaleAfter/2)) {
		return execution.Review{}, false
	}
	d, err := a.loadDraft(ctx, id)
	if err != nil || d.Closed || len(review.Members) != len(d.Calls) {
		return execution.Review{}, false
	}
	for i, m := range review.Members {
		call := d.Calls[i]
		if m.IntentID != id || m.Evidence != d.Evidence || m.Record.ID != draftRecordID(id, i) ||
			call.Payment == nil || m.Record.Payment != *call.Payment {
			return execution.Review{}, false
		}
		if m.Swap != nil && a.checkVenueHold(ctx, venueUniswap) != nil {
			return execution.Review{}, false
		}
	}
	first := d.Calls[0]
	_, profile, err := a.activeChainProfile(ctx, first.Payment.ChainID)
	if err != nil || profile.ID != first.ProfileID || profile.UpdatedAtMs != first.ProfileAt ||
		a.checkPaymentWallet(ctx, *first.Payment) != nil {
		return execution.Review{}, false
	}
	return review, true
}

// openReviewView is the review the user now sees. Autopay holds back until it
// expires or Open wallet is clicked (grant_autopay.go).
func (a *API) openReviewView(ctx context.Context, review execution.Review) PreparePaymentResponse {
	view := toReviewView(review)
	a.withConversionNotes(ctx, &view, review)
	view.Allowance = a.reviewAllowance(ctx, review)
	a.noteReviewOpen(time.UnixMilli(view.ExpiresAtMs))
	return PreparePaymentResponse{view}
}

// RequotePayment is "Refresh simulation": it prepares a fresh review of the drafts of an
// earlier review that is too old or whose check before the dialog failed. The drafts must
// be unchanged, and their explicit fee caps still apply. The user confirms the new review.
func (a *API) RequotePayment(ctx context.Context, req PaymentIDRequest) (PreparePaymentResponse, error) {
	if err := a.requireStore(); err != nil {
		return PreparePaymentResponse{}, err
	}
	old, err := a.executionStore.GetExecutionReview(ctx, req.ID)
	if err != nil {
		return PreparePaymentResponse{}, paymentError(err)
	}
	var ids []string
	for _, m := range old.Members {
		if slices.Contains(ids, m.IntentID) {
			continue
		}
		row, err := a.store.GetDraft(ctx, m.IntentID)
		if err != nil {
			return PreparePaymentResponse{}, paymentError(err)
		}
		if row.Closed || row.Evidence != m.Evidence {
			return PreparePaymentResponse{}, paymentError(execution.ErrReviewChanged)
		}
		ids = append(ids, m.IntentID)
	}
	review, err := a.preparePayment(ctx, ids)
	if err != nil {
		return PreparePaymentResponse{}, paymentError(err)
	}
	return a.openReviewView(ctx, review), nil
}

// preparePayment simulates and saves one review of every call of the given drafts, in
// order. All the calls count toward the batch limit.
func (a *API) preparePayment(ctx context.Context, ids []string) (execution.Review, error) {
	if err := a.requireStore(); err != nil {
		return execution.Review{}, err
	}
	if len(ids) == 0 || len(ids) > record.MaxBatchSize {
		return execution.Review{}, NewError("invalid_params", "Select one to ten distinct payments.")
	}
	first, err := a.loadDraft(ctx, ids[0])
	if err != nil {
		return execution.Review{}, err
	}
	if first.Closed || first.Calls[0].Payment == nil || first.Calls[0].Proposal.Mode == "explain" {
		return execution.Review{}, NewError("review_changed", "Only an authorized payment draft can be prepared.")
	}
	// The record files the review's requests under the turn that saved the first draft, as
	// paymentScope does for approval and tracking.
	ctx = core.WithScope(ctx, first.TurnID)
	payment := *first.Calls[0].Payment
	rt, err := a.openChainForPayment(ctx, payment.ChainID, payment)
	if err != nil {
		return execution.Review{}, err
	}
	defer rt.close()
	var members []execution.Member
	seen := make(map[string]bool, len(ids))
	var feeCap core.Units
	for _, id := range ids {
		if seen[id] {
			return execution.Review{}, NewError("invalid_params", "Select distinct payments.")
		}
		seen[id] = true
		items, cap, err := a.draftMembers(ctx, rt.profile, id)
		if err != nil {
			return execution.Review{}, err
		}
		if cap != nil && (feeCap.IsZero() || cap.Cmp(feeCap) < 0) {
			feeCap = *cap
		}
		members = append(members, items...)
	}
	if len(members) > record.MaxBatchSize {
		return execution.Review{}, NewError("invalid_params", "Select at most ten transfers in all.")
	}
	if len(members) == 1 && members[0].Swap != nil {
		if err := a.checkVenueHold(ctx, venueUniswap); err != nil {
			return execution.Review{}, err
		}
		if err := a.quoteSwap(ctx, rt, &members[0]); err != nil {
			return execution.Review{}, err
		}
	}
	return a.executionFor(rt).Prepare(ctx, members, feeCap, a.clock())
}

// checkPaymentWallet requires the browser wallet that signs p.
func (a *API) checkPaymentWallet(ctx context.Context, p chain.Payment) error {
	return a.checkSigner(ctx, p.From, p.ChainID)
}

// checkSigner requires the browser wallet that signs: connected through the
// bridge, on account from and network chainID.
func (a *API) checkSigner(ctx context.Context, from core.Address, chainID core.ChainID) error {
	ws, err := a.store.GetWalletState(ctx)
	if err != nil {
		return err
	}
	switch {
	case ws == nil || ws.Source != store.WalletSourceBridge || ws.ReportedChainID == nil:
		return NewError("wallet_required", "Connect a browser wallet before signing. Watch-only addresses cannot sign transactions.")
	case ws.Address != from:
		return NewError("signer_mismatch", "The connected wallet account does not match this payment sender. Switch account or prepare again.")
	case core.ChainID(*ws.ReportedChainID) != chainID:
		return NewError("wallet_wrong_chain", "Your browser wallet is on a different network than the active RPC ("+chainID.Name()+"). Switch the wallet to "+chainID.Name()+", or select an RPC on the wallet's network in Settings.")
	}
	return nil
}

// paymentMember is the review member of a draft of one call, for the paths that act on one
// payment only.
func (a *API) paymentMember(ctx context.Context, profile store.RPCProfile, id string) (execution.Member, *core.Units, error) {
	members, feeCap, err := a.draftMembers(ctx, profile, id)
	if err != nil {
		return execution.Member{}, nil, err
	}
	if len(members) != 1 {
		return execution.Member{}, nil, execution.ErrReviewChanged
	}
	return members[0], feeCap, nil
}

// draftMembers checks every call of draft id against the active profile, the wallet and the
// conversation's vault, and returns their review members in order with the smallest
// explicit fee cap of the calls. Every member names the turn that saved the draft.
func (a *API) draftMembers(ctx context.Context, profile store.RPCProfile, id string) ([]execution.Member, *core.Units, error) {
	d, err := a.loadDraft(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if d.Closed {
		return nil, nil, execution.ErrReviewChanged
	}
	privacy, err := thread.Open(ctx, a.store, d.ConversationID, thread.Config{Clock: a.clock})
	if err != nil {
		return nil, nil, err
	}
	env, err := a.loadPaymentEnv(ctx, privacy)
	if err != nil {
		return nil, nil, err
	}
	var feeCap *core.Units
	members := make([]execution.Member, 0, len(d.Calls))
	for i, action := range d.Calls {
		m, err := a.callMember(ctx, profile, privacy, env, d, i)
		if err != nil {
			return nil, nil, err
		}
		if action.FeeCap != nil && (feeCap == nil || action.FeeCap.Cmp(*feeCap) < 0) {
			feeCap = action.FeeCap
		}
		members = append(members, m)
	}
	return members, feeCap, nil
}

// callMember is the review member of call i of draft d.
func (a *API) callMember(ctx context.Context, profile store.RPCProfile, privacy *thread.Coordinator, env paymentEnv, d loadedDraft, i int) (execution.Member, error) {
	action := d.Calls[i]
	if action.Payment == nil || action.Proposal.Kind != "admit" || action.Proposal.Mode == "explain" ||
		action.ProfileID != profile.ID || action.ProfileAt != profile.UpdatedAtMs {
		return execution.Member{}, execution.ErrReviewChanged
	}
	if env.profile.ID != profile.ID || env.profile.UpdatedAtMs != profile.UpdatedAtMs || env.profile.ChainID != action.Payment.ChainID || env.sender != action.Payment.From {
		return execution.Member{}, execution.ErrReviewChanged
	}
	r, err := record.New(record.Identity{ID: draftRecordID(d.ID, i), PlanID: d.ID, StepIndex: uint32(i), ThreadID: d.ConversationID, TurnID: d.TurnID})
	if err != nil {
		return execution.Member{}, err
	}
	if r, err = r.Propose(*action.Payment); err != nil {
		return execution.Member{}, err
	}
	if action.Proposal.SwapFor != "" {
		// A swap pays the venue's router, not a recipient from the vault.
		swap, err := swapMember(profile.ChainID, action)
		if err != nil {
			return execution.Member{}, err
		}
		return execution.Member{Record: r.Snapshot(), Evidence: d.Evidence, IntentID: d.ID,
			Warnings: slices.Clone(action.Proposal.Warnings), Swap: swap}, nil
	}
	ref, ok := privacy.LookupTrustedHandle(action.Recipient)
	if !ok {
		return execution.Member{}, execution.ErrReviewChanged
	}
	entry, err := privacy.ResolveTrusted(ref)
	if err != nil {
		return execution.Member{}, err
	}
	addr, err := entry.Address()
	if err != nil || addr != action.Payment.To || entry.ContactID != action.ContactID {
		return execution.Member{}, execution.ErrReviewChanged
	}
	if action.ContactID != "" {
		// A contact-linked recipient stays valid only while its confirmed contact is unchanged.
		if ok, err := a.contactStillBound(ctx, action.ContactID, addr); err != nil || !ok {
			return execution.Member{}, execution.ErrReviewChanged
		}
	}
	for _, p := range env.knownCounterparties {
		if addr != p && vault.IsLookalikeAddress(addr, p) {
			return execution.Member{}, NewError("recipient_lookalike", "The recipient resembles a previous counterparty.")
		}
	}
	warnings := slices.Clone(action.Proposal.Warnings)
	if first, err := a.isFirstRecipient(ctx, env.knownCounterparties, addr); err != nil {
		return execution.Member{}, err
	} else if first {
		warnings = append(warnings, warnFirstRecipient)
	}
	ensName := ""
	if action.ENSName != "" && action.Proposal.Name == action.ENSName {
		ensName = action.ENSName
	}
	return execution.Member{Record: r.Snapshot(), Evidence: d.Evidence, IntentID: d.ID, Warnings: warnings, ENSName: ensName}, nil
}

// memberEvidence returns, for a reviewed member, the evidence of its draft as it stands,
// after it rebuilds the member from the draft: a member whose record, payment or ENS name
// changed returns ErrReviewChanged. Each draft is rebuilt once per returned function.
func (a *API) memberEvidence(profile store.RPCProfile) func(context.Context, execution.Member) ([32]byte, error) {
	built := map[string][]execution.Member{}
	return func(ctx context.Context, m execution.Member) ([32]byte, error) {
		current, ok := built[m.IntentID]
		if !ok {
			var err error
			if current, _, err = a.draftMembers(ctx, profile, m.IntentID); err != nil {
				return [32]byte{}, err
			}
			built[m.IntentID] = current
		}
		i := int(m.Record.StepIndex)
		if i >= len(current) || current[i].Record.ID != m.Record.ID || current[i].Record.Payment != m.Record.Payment ||
			current[i].ENSName != m.ENSName {
			return [32]byte{}, execution.ErrReviewChanged
		}
		return current[i].Evidence, nil
	}
}

func toReviewView(r execution.Review) paymentReviewView {
	hash := r.RiskHash()
	quote := new(big.Int).Mul(r.Quote.MaxFee.BigInt(), new(big.Int).SetUint64(r.Quote.GasLimit))
	out := paymentReviewView{ID: r.ID, RiskHash: hex.EncodeToString(hash[:]), ChainID: r.Payload.ChainID, From: r.Payload.From.Checksum(), FeeCapWei: r.FeeCap.String(), MaxNetworkFeeWei: quote.String(),
		Simulation: string(r.Mode), Warnings: []string{}, WarningCodes: []string{}, Public: []string{}, ExpiresAtMs: r.CreatedAt.Add(2 * time.Minute).UnixMilli(),
		DecodedCalls: []decodedCallView{}, BalanceDeltas: []balanceDeltaView{},
		PinnedBlock: pinnedBlockView{Number: r.Head.Number, Hash: r.Head.Hash.Hex()}}
	if r.Head.HasBaseFee && r.Quote.GasLimit > 0 {
		out.GasSpeedFeesWei = map[execution.GasSpeed]string{}
		for _, s := range []execution.GasSpeed{"low", "mid", "high"} {
			out.GasSpeedFeesWei[s] = execution.GasSpeedFee(r.Quote, r.Head.BaseFeeWei.BigInt(), s).String()
		}
	}
	if r.Details != nil {
		for _, c := range r.Details.Calls {
			call := decodedCallView{Kind: c.Kind, Target: c.Target.Checksum(), Selector: c.Selector}
			if c.Kind != "atomic_batch" {
				asset, decimals := callAsset(r, c)
				call.Recipient, call.Asset, call.Amount = c.Recipient.Checksum(), asset, c.Amount.FormatDecimals(decimals)
			}
			out.DecodedCalls = append(out.DecodedCalls, call)
		}
		for _, d := range r.Details.BalanceDeltas {
			out.BalanceDeltas = append(out.BalanceDeltas, balanceDeltaView{
				Account: d.Account.Checksum(), Asset: d.Asset, Before: formatBaseUnits(d.Before, d.Decimals, false),
				After: formatBaseUnits(d.After, d.Decimals, false), Delta: formatBaseUnits(d.Delta, d.Decimals, true),
				AfterMaxFee: formatBaseUnits(d.AfterMaxFee, d.Decimals, false),
			})
		}
	}
	seenContracts := make(map[core.Address]bool)
	for _, m := range r.Members {
		p := m.Record.Payment
		leg := reviewLegView{ID: m.Record.ID, Draft: m.IntentID, To: p.To.Checksum(), Asset: p.Asset, Amount: p.Amount.FormatDecimals(p.Decimals), Name: m.ENSName}
		if m.Swap != nil {
			reg, _ := registry.Load(p.ChainID)
			tok, _ := reg.ByAddress(m.Swap.Token)
			outDecimals, outSymbol := tok.Decimals, tok.Symbol
			if m.Swap.Sell {
				// A token sale's minimum and quote are ETH, in wei.
				outDecimals, outSymbol = 18, "ETH"
			}
			leg.Swap = "for at least " + m.Swap.MinOut.FormatDecimals(outDecimals) + " " + outSymbol +
				" (quote " + m.Swap.Quote.FormatDecimals(outDecimals) + ") via Uniswap V2"
		}
		leg.Spoken = slices.Contains(m.Warnings, warnSpokenAmount)
		leg.Pasted = slices.Contains(m.Warnings, warnPastedAmount)
		out.Legs = append(out.Legs, leg)
		for _, w := range m.Warnings {
			text, code := reviewWarning(w)
			out.Warnings = append(out.Warnings, text)
			if code != "" {
				out.WarningCodes = append(out.WarningCodes, code)
			}
		}
		if m.Swap == nil && r.Recipients[p.To] && !seenContracts[p.To] {
			seenContracts[p.To] = true
			addr := p.To.Checksum()
			out.ContractRecipients = append(out.ContractRecipients, addr)
			out.Warnings = append(out.Warnings, "Recipient contract "+addr+" has on-chain bytecode. Confirm you intend to send funds to a smart contract.")
		}
	}
	if len(out.ContractRecipients) > 0 {
		out.WarningCodes = append(out.WarningCodes, "contract_recipient")
	}
	for _, w := range r.Warnings {
		out.Warnings = append(out.Warnings, w.Message)
		out.WarningCodes = append(out.WarningCodes, w.Code)
	}
	for _, f := range r.Public {
		out.Public = append(out.Public, string(f))
	}
	return out
}

// callAsset names the asset of a decoded transfer from the reviewed payments:
// ETH for a value transfer, or the payment whose token is the call target.
func callAsset(r execution.Review, c sim.DecodedCall) (string, uint8) {
	switch c.Kind {
	case "native_transfer", "uniswap_v2_eth_for_tokens":
		return "ETH", 18
	case "uniswap_v2_tokens_for_eth":
		// A sale sells the swap member's token at the router.
		for _, m := range r.Members {
			if p := m.Record.Payment; m.Swap != nil && !p.IsNative() {
				return p.Asset, p.Decimals
			}
		}
		return "", 0
	}
	for _, m := range r.Members {
		if p := m.Record.Payment; !p.IsNative() && p.Token == c.Target {
			return p.Asset, p.Decimals
		}
	}
	return "", 0
}

// formatBaseUnits writes a signed base-unit integer in whole units. With
// signed, a positive value gets a plus sign. Text that is not an integer
// comes back empty.
func formatBaseUnits(text string, decimals uint8, signed bool) string {
	v, ok := new(big.Int).SetString(text, 10)
	if !ok {
		return ""
	}
	sign := ""
	switch {
	case v.Sign() < 0:
		sign = "-"
	case v.Sign() > 0 && signed:
		sign = "+"
	}
	units, err := core.UnitsFromBigInt(new(big.Int).Abs(v))
	if err != nil {
		return ""
	}
	return sign + units.FormatDecimals(decimals)
}

func sanitizePrivateNote(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if len(raw) > maxPrivateNoteBytes*4 {
		return "", NewError("invalid_params", "Private note cannot exceed 500 bytes.")
	}
	if !utf8.ValidString(raw) {
		return "", NewError("invalid_params", "Private note must be valid UTF-8.")
	}
	var b strings.Builder
	b.Grow(min(len(raw), maxPrivateNoteBytes))
	for _, r := range raw {
		if unicode.Is(unicode.Cf, r) {
			continue
		}
		if r == '\n' || r == '\t' || !unicode.IsControl(r) {
			b.WriteRune(r)
		}
	}
	note := strings.TrimSpace(b.String())
	if len(note) > maxPrivateNoteBytes {
		return "", NewError("invalid_params", "Private note cannot exceed 500 bytes.")
	}
	return note, nil
}

type ApprovePaymentRequest struct {
	GasSpeed    execution.GasSpeed `json:"gasSpeed,omitempty"`
	ID          string             `json:"id"`
	RiskHash    string             `json:"riskHash"`
	PrivateNote string             `json:"privateNote,omitempty"`
	// AcknowledgeContracts is the user's tick for recipients with contract code.
	AcknowledgeContracts bool `json:"acknowledgeContracts,omitempty"`
	// AcknowledgeNames is the user's tick for ENS names that do not point back.
	AcknowledgeNames bool `json:"acknowledgeNames,omitempty"`
	// ConfirmSpokenAmounts holds the amounts the user typed for spoken legs (DA-58).
	ConfirmSpokenAmounts []string `json:"confirmSpokenAmounts,omitempty"`
}
type ApprovePaymentResponse struct {
	Operation WalletOperationInfo `json:"operation"`
}

func (a *API) ApprovePayment(ctx context.Context, req ApprovePaymentRequest) (ApprovePaymentResponse, error) {
	if err := req.GasSpeed.Validate(); err != nil {
		return ApprovePaymentResponse{}, NewError("invalid_params", err.Error())
	}
	if err := a.requireStore(); err != nil {
		return ApprovePaymentResponse{}, err
	}
	if a.actionBridge == nil || a.prompter == nil {
		return ApprovePaymentResponse{}, NewError("bridge_unavailable", "The browser wallet bridge is unavailable.")
	}
	privateNote, err := sanitizePrivateNote(req.PrivateNote)
	if err != nil {
		return ApprovePaymentResponse{}, err
	}
	review, err := a.executionStore.GetExecutionReview(ctx, req.ID)
	if err != nil {
		return ApprovePaymentResponse{}, paymentError(err)
	}
	if req.GasSpeed != "" && (len(review.Members) != 1 || review.Members[0].Swap != nil && review.Members[0].Swap.Sell) {
		return ApprovePaymentResponse{}, NewError("invalid_params", execution.ErrGasSpeedBatch.Error())
	}
	ctx = paymentScope(ctx, review.Members)
	risk := review.RiskHash()
	expired := review.Expired(a.clock())
	if expired {
		a.recordExpiredReview(ctx, review)
	}
	if req.RiskHash != hex.EncodeToString(risk[:]) || expired {
		return ApprovePaymentResponse{}, paymentError(execution.ErrReviewExpired)
	}
	for _, member := range review.Members {
		d, err := a.loadDraft(ctx, member.IntentID)
		if err != nil {
			return ApprovePaymentResponse{}, paymentError(err)
		}
		for _, call := range d.Calls {
			if call.FeeCap != nil {
				return ApprovePaymentResponse{}, NewError("wallet_fee_cap_unenforceable", "This wallet can change fees before sending. The explicit fee limit requires a signing path that can enforce it.")
			}
		}
	}
	if len(review.Members) == 0 {
		return ApprovePaymentResponse{}, paymentError(execution.ErrReviewChanged)
	}
	payment := review.Members[0].Record.Payment
	hasSwap := false
	for _, member := range review.Members {
		if member.Swap != nil {
			hasSwap = true
			break
		}
	}
	if hasSwap {
		if err := a.checkVenueHold(ctx, venueUniswap); err != nil {
			return ApprovePaymentResponse{}, err
		}
	}
	if err := a.checkPaymentWallet(ctx, payment); err != nil {
		return ApprovePaymentResponse{}, paymentError(err)
	}
	browser, err := a.resolveWalletBrowser(ctx)
	if err != nil {
		return ApprovePaymentResponse{}, err
	}
	mandate, err := a.preparePaymentMandate(ctx, review)
	if err != nil {
		return ApprovePaymentResponse{}, paymentError(err)
	}
	view := toReviewView(review)
	if len(view.ContractRecipients) > 0 && !req.AcknowledgeContracts {
		return ApprovePaymentResponse{}, NewError("contract_ack_required", "Tick the box that confirms you mean to pay a contract, then continue.")
	}
	if slices.Contains(view.WarningCodes, warnENSNotReverse) && !req.AcknowledgeNames {
		return ApprovePaymentResponse{}, NewError("ens_ack_required", "Tick the box that confirms the address of the name, then continue.")
	}
	if !spokenAmountsConfirmed(view.Legs, req.ConfirmSpokenAmounts) {
		return ApprovePaymentResponse{}, NewError("spoken_amount_unconfirmed", "Type the amount you spoke to confirm it, then continue.")
	}
	if !pastedAmountsConfirmed(view.Legs, req.ConfirmSpokenAmounts) {
		return ApprovePaymentResponse{}, NewError("pasted_amount_unconfirmed", "Type the amount from the pasted text to confirm it, then continue.")
	}
	if err := a.recheckReview(ctx, review); err != nil {
		return ApprovePaymentResponse{}, paymentError(err)
	}
	// The dialog shows a typed name, and its record holds the name's [NAME_N] handle instead.
	var lines, recordedLines []string
	for i, leg := range view.Legs {
		if leg.Swap != "" {
			line := "Swap " + leg.Amount + " " + leg.Asset + " " + leg.Swap + " through router " + leg.To
			lines, recordedLines = append(lines, line), append(recordedLines, line)
			continue
		}
		to, recordedTo := leg.To, leg.To
		if leg.Name != "" {
			handle, err := a.nameHandle(ctx, review.Members[i].Record.ThreadID, leg.Name)
			if err != nil {
				return ApprovePaymentResponse{}, errMandateRecord()
			}
			to, recordedTo = leg.Name+" ("+leg.To+")", handle+" ("+leg.To+")"
		}
		lines = append(lines, leg.Amount+" "+leg.Asset+" to "+to)
		recordedLines = append(recordedLines, leg.Amount+" "+leg.Asset+" to "+recordedTo)
	}
	fee, err := core.ParseWei(view.MaxNetworkFeeWei)
	if err != nil {
		return ApprovePaymentResponse{}, paymentError(err)
	}
	tail := append([]string{"Quoted maximum network fee " + core.FormatETH(fee) + " ETH. Check the final fee in your wallet."}, view.Warnings...)
	dialog := ConfirmRequest{
		Title: "Open wallet approval?", Message: strings.Join(append(lines, tail...), "\n"), Detail: "Network " + review.Payload.ChainID.Name() + " from " + review.Payload.From.Checksum() + ".",
		ConfirmLabel: "Open wallet", CancelLabel: "Cancel",
	}
	toRecord := dialog
	toRecord.Message = strings.Join(append(recordedLines, tail...), "\n")
	// A dialog that cannot be recorded with handles is not shown.
	recorded, err := recordDialog(toRecord, mandate.resolve)
	if err != nil {
		return ApprovePaymentResponse{}, errMandateRecord()
	}
	yes, err := a.prompter.Confirm(ctx, dialog)
	if err != nil {
		return ApprovePaymentResponse{}, NewError("approval_declined", "Wallet approval was not opened.")
	}
	if err := a.recordPaymentDecision(ctx, mandate, recorded, yes); err != nil && yes {
		return ApprovePaymentResponse{}, errMandateRecord()
	}
	if !yes {
		return ApprovePaymentResponse{}, NewError("approval_declined", "Wallet approval was not opened.")
	}
	if hasSwap {
		if err := a.checkVenueHold(ctx, venueUniswap); err != nil {
			return ApprovePaymentResponse{}, err
		}
	}
	rt, err := a.openChainForPayment(ctx, review.Payload.ChainID, payment)
	if err != nil {
		return ApprovePaymentResponse{}, paymentError(err)
	}
	defer rt.close()
	ws, err := a.store.GetWalletState(ctx)
	if err != nil {
		return ApprovePaymentResponse{}, paymentError(err)
	}
	wallet := &permission.Wallet{}
	if ws != nil && ws.Source == store.WalletSourceBridge && ws.ReportedChainID != nil {
		wallet.Connected, wallet.Account, wallet.ChainID = true, ws.Address, core.ChainID(*ws.ReportedChainID)
	}
	exec := a.executionFor(rt)
	exec.ResolveName = ensResolverFor(rt)
	if err := exec.ConfirmReview(ctx, req.ID, risk, a.clock()); err != nil {
		return ApprovePaymentResponse{}, paymentError(err)
	}
	if _, err := exec.BeginDispatch(ctx, req.ID, wallet, a.memberEvidence(rt.profile), a.clock); err != nil {
		return ApprovePaymentResponse{}, paymentError(err)
	}
	defer a.startPaymentTracker(req.ID)
	if privateNote != "" && len(review.Members) > 0 {
		if err := a.executionStore.SetPrivateExecutionNote(ctx, review.Members[0].Record.ID, privateNote); err != nil {
			_ = exec.CloseFailedOpen(context.WithoutCancel(ctx), req.ID, a.clock())
			return ApprovePaymentResponse{}, paymentError(err)
		}
	}
	op, err := exec.OpenWalletWithGasSpeed(ctx, a.actionBridge, browser, req.ID, a.clock, req.GasSpeed)
	if err != nil {
		_ = exec.CloseFailedOpen(context.WithoutCancel(ctx), req.ID, a.clock())
		return ApprovePaymentResponse{}, paymentError(err)
	}
	a.recordReviewEvent(ctx, store.EventApproved, review, "", "", true)
	// The review is done; autopay need not hold back for it.
	a.noteReviewOpen(time.Time{})
	return ApprovePaymentResponse{WalletOperationInfo{OperationID: op.OperationID, Kind: string(op.Kind), MatchingCode: op.MatchingCode, TargetChainID: uint64(op.TargetChainID), ExpiresAtMs: op.ExpiresAt.UnixMilli()}}, nil
}

// recheckReview is the fast check before the native wallet dialog (spec 11.3, Option A):
// the review is young enough, its drafts, evidence and contact bindings are unchanged, each
// ENS recipient still resolves to the reviewed address, and the sender's latest nonce is the
// reviewed nonce. It reads the chain without the simulator and holds the chain only while it
// runs, never while a dialog is open. The caller has checked the wallet and the chain.
func (a *API) recheckReview(ctx context.Context, review execution.Review) error {
	rt, err := a.openChain(ctx, review.Payload.ChainID)
	if err != nil {
		return err
	}
	defer rt.close()
	exec := a.executionFor(rt)
	exec.ResolveName = ensResolverFor(rt)
	return exec.Recheck(ctx, review, a.memberEvidence(rt.profile), a.clock())
}

type TrackPaymentResponse struct {
	State   attempt.State       `json:"state"`
	Pending *pendingPaymentView `json:"pending,omitempty"`
	Receipt *receiptView        `json:"receipt,omitempty"`
	// RevivedAfterRejection is set by the pass that found the reviewed payload of
	// a payment the wallet reported as not sent.
	RevivedAfterRejection bool `json:"revivedAfterRejection,omitempty"`
}

func (a *API) TrackPayment(ctx context.Context, req PaymentIDRequest) (TrackPaymentResponse, error) {
	if err := a.requireStore(); err != nil {
		return TrackPaymentResponse{}, err
	}
	out, err := a.trackPayment(ctx, req.ID)
	return out, paymentError(err)
}

func (a *API) trackPayment(ctx context.Context, id string) (TrackPaymentResponse, error) {
	d, err := a.executionStore.GetExecution(ctx, id)
	if err != nil {
		return TrackPaymentResponse{}, err
	}
	ctx = paymentScope(ctx, d.Review.Members)
	// A tracking pass is a passive read: autopay does not yield to it (grant_autopay.go).
	rt, err := a.openChain(context.WithValue(ctx, passiveChainKey{}, true), d.Review.Payload.ChainID)
	if err != nil {
		return TrackPaymentResponse{}, err
	}
	defer rt.close()
	r, err := a.executionFor(rt).Track(ctx, id, a.clock())
	if err != nil && !errors.Is(err, observe.ErrNotFound) {
		return TrackPaymentResponse{}, err
	}
	var note string
	if len(d.Review.Members) > 0 {
		note, _ = a.executionStore.PrivateExecutionNote(ctx, d.Review.Members[0].Record.ID)
	}
	updated, err := a.executionStore.GetExecution(ctx, id)
	if err != nil {
		return TrackPaymentResponse{}, err
	}
	state := updated.Attempts[0].State
	revived := d.Attempts[0].State == attempt.NotSent && state == attempt.Submitted
	if r == nil && (state == attempt.Final || state == attempt.Reverted) {
		// The background tracker may have settled the payment before this pass, and a
		// settled payment's receipt is the stored one.
		if r, err = a.executionStore.ExecutionReceipt(ctx, id); err != nil {
			return TrackPaymentResponse{}, err
		}
	}
	if r != nil {
		if d.Review.Payload.ChainID == core.Anvil && state != d.Attempts[0].State &&
			(state == attempt.Final || state == attempt.Reverted) {
			a.saveLocalnetCopy(ctx)
		}
		view := withOutcome(toReceiptView(id, d.Review.Quote.MaxFee.String(), *r), updated)
		view.PrivateNote = note
		return TrackPaymentResponse{State: state, Receipt: &view, RevivedAfterRejection: revived}, nil
	}
	pending := toPendingView(updated)
	pending.PrivateNote = note
	return TrackPaymentResponse{State: state, Pending: &pending, RevivedAfterRejection: revived}, nil
}

// paymentMatchesConversation restricts history to reviews belonging to the requested chat.
func paymentMatchesConversation(d execution.Dispatch, conversationID string) bool {
	if conversationID == "" {
		return true
	}
	for _, m := range d.Review.Members {
		if m.Record.ThreadID == conversationID {
			return true
		}
	}
	return false
}

// paymentDetails exposes reviewed transfer facts for payment presentation.
func paymentDetails(d execution.Dispatch) *paymentDetailsView {
	out := &paymentDetailsView{Transfer: true, ChainID: d.Review.Payload.ChainID, From: d.Review.Payload.From.Checksum(), Legs: []reviewLegView{}}
	for _, m := range d.Review.Members {
		if m.Swap != nil {
			out.Transfer = false
		}
		p := m.Record.Payment
		out.Legs = append(out.Legs, reviewLegView{ID: m.Record.ID, Draft: m.IntentID, To: p.To.Checksum(), Asset: p.Asset, Amount: p.Amount.FormatDecimals(p.Decimals), Name: m.ENSName})
		if m.Record.GrantID != "" {
			out.GrantID = m.Record.GrantID
		}
	}
	if d.Review.Details != nil {
		for _, c := range d.Review.Details.Calls {
			if c.Kind != "native_transfer" && c.Kind != "erc20_transfer" && c.Kind != "atomic_batch" {
				out.Transfer = false
			}
		}
	}
	if len(d.Attempts) > 0 && !d.Attempts[0].UpdatedAt.IsZero() {
		out.UpdatedAtMs = d.Attempts[0].UpdatedAt.UnixMilli()
	}
	return out
}

func toPendingView(d execution.Dispatch) pendingPaymentView {
	s := d.Attempts[0]
	view := pendingPaymentView{ReviewID: d.Review.ID, State: string(s.State), Details: paymentDetails(d)}
	if s.TxHash != ([32]byte{}) {
		view.TxHash = "0x" + hex.EncodeToString(s.TxHash[:])
	}
	view.Outcome, view.ReplacedBy = replacementOf(d)
	return view
}

func withOutcome(view receiptView, d execution.Dispatch) receiptView {
	view.Details = paymentDetails(d)
	view.Outcome, view.ReplacedBy = replacementOf(d)
	return view
}

func replacementOf(d execution.Dispatch) (string, string) {
	r := d.Attempts[0].Replacement
	if r == nil {
		return "", ""
	}
	return r.Kind, "0x" + hex.EncodeToString(r.Hash[:])
}

func toReceiptView(id, quoted string, r execution.Receipt) receiptView {
	v := r.Observation
	out := receiptView{BlockNumber: v.BlockNumber, Confirmations: v.Confirmations, EffectiveGasPriceWei: v.EffectiveGasPrice.String(), ReviewID: id, TxHash: "0x" + hex.EncodeToString(v.TxHash[:]), Status: string(v.Status), ChainID: r.ChainID,
		FeeEdited: v.FeeEdited, QuotedFeeCapWei: quoted, SignedFeeCapWei: v.FeeCap.String(), ActualFeeWei: v.ActualFeeWei.String(), LogFindings: []string{}}
	for _, f := range r.LogFindings {
		out.LogFindings = append(out.LogFindings, f.Text)
	}
	return out
}

func paymentError(err error) error {
	if err == nil {
		return nil
	}
	logCause("payment", err)
	var safe *APIError
	switch {
	case errors.As(err, &safe):
		return safe
	case errors.Is(err, egress.ErrTorDown),
		errors.Is(err, egress.ErrInvalidTorSOCKS),
		errors.Is(err, egress.ErrTimeout),
		errors.Is(err, egress.ErrCanceled),
		errors.Is(err, egress.ErrTLSFailed),
		errors.Is(err, egress.ErrDialFailed):
		return mapEgressAPIError(err)
	case errors.Is(err, execution.ErrReviewExpired):
		return NewError("review_expired", "The review expired. Simulate the payment again.")
	case errors.Is(err, execution.ErrNonceChanged):
		return NewError("nonce_changed", "Another transaction from this account went out after the review. Refresh the simulation.")
	case errors.Is(err, execution.ErrNameChanged):
		return NewError("name_changed", "The ENS name now points to a different address. Discard this draft and ask again.")
	case errors.Is(err, sim.ErrForkChainMismatch):
		// Checked before ErrBlockChanged, which it also matches: retrying cannot fix it.
		return NewError("simulation_chain_mismatch", "The simulation Anvil node reports a different chain than this payment. Restart it without --chain-id, for example scripts/start-helpers.sh --anvil --anvil-port <port>.")
	case errors.Is(err, execution.ErrReviewChanged),
		errors.Is(err, store.ErrNotFound),
		errors.Is(err, sim.ErrBlockChanged),
		errors.Is(err, sim.ErrBlockReplaced):
		return NewError("review_changed", "The payment, wallet, or chain conditions changed. Review again.")
	case errors.Is(err, execution.ErrDispatchBusy):
		return NewError("dispatch_pending", "An existing wallet approval is still being tracked.")
	case errors.Is(err, execution.ErrInsufficientBalance):
		return NewError("insufficient_balance", "Your account does not have enough balance for this payment.")
	case errors.Is(err, execution.ErrUnsafeRecipient):
		return NewError("unsafe_recipient", "This recipient address cannot receive this payment.")
	case errors.Is(err, execution.ErrSenderContractCode):
		return NewError("sender_contract_unsupported", "This account uses unsupported contract code for this payment path.")
	case errors.Is(err, execution.ErrUnsupportedAsset), errors.Is(err, read.ErrToken):
		return NewError("unsupported_asset", "This asset is not verified on the active chain.")
	case errors.Is(err, execution.ErrQuoteStale):
		return NewError("swap_quote_stale", "The swap quote is out of date. Review the swap again.")
	case errors.Is(err, execution.ErrSwapCall):
		return NewError("swap_rejected", "The swap call did not match the swap asked for. Signing was blocked.")
	case errors.Is(err, execution.ErrInvalidBatch):
		return NewError("invalid_batch", "These payments cannot be combined into a single batch.")
	case errors.Is(err, sim.ErrFeeCapExceeded):
		return NewError("fee_cap", "The simulated maximum fee exceeds the allowed network fee.")
	case errors.Is(err, sim.ErrGasFunds):
		return NewError("insufficient_gas_funds", "Your account does not have enough ETH to cover the payment and maximum network fee.")
	case errors.Is(err, sim.ErrGasCap):
		return NewError("gas_cap_exceeded", "The simulated gas requirement exceeds the safety limit.")
	case errors.Is(err, sim.ErrReverted):
		return revertedAPIError(err)
	case errors.Is(err, sim.ErrEffects):
		return NewError("simulation_effects", "The simulated balance or event changes did not match the payment. Signing was blocked.")
	case errors.Is(err, sim.ErrSimulateV1Unsupported):
		return NewError("simulate_v1_unsupported", "Your RPC provider does not support eth_simulateV1. Configure a local Anvil simulator.")
	case errors.Is(err, read.ErrWrongChain),
		errors.Is(err, read.ErrHeaderHash),
		errors.Is(err, read.ErrEIP1898Unsupported),
		errors.Is(err, read.ErrReorg),
		errors.Is(err, read.ErrStale),
		errors.Is(err, read.ErrWrongFork):
		return mapChainAPIError(err)
	case errors.Is(err, sim.ErrUnavailable),
		errors.Is(err, sim.ErrAnvilUnreachable),
		errors.Is(err, sim.ErrAnvilTimeout),
		errors.Is(err, sim.ErrRPCFallbackDisabled),
		errors.Is(err, sim.ErrAnvilNotConfigured),
		errors.Is(err, sim.ErrRelayUnavailable):
		return simulationAvailabilityError(err)
	default:
		return NewError("payment_failed", "The payment check could not complete.")
	}
}

// revertCauses is the fixed text the review shows for each known revert code. Any contract on
// the call path can revert with a known text, so the text does not name which one did.
var revertCauses = map[sim.RevertReason]string{
	sim.RevertInsufficientBalance:   "A contract on the call path reported that a token balance is too low.",
	sim.RevertInsufficientAllowance: "A contract on the call path reported that a token allowance is too low.",
	sim.RevertSlippageExceeded:      "The swap price moved past its limit.",
	sim.RevertExpired:               "The swap deadline passed.",
	sim.RevertArithmeticOverflow:    "A contract calculation overflowed.",
}

// revertedAPIError names the call that reverted and its known cause in fixed Go text. The
// revert text and bytes, which a contract's author controls, never reach the page.
func revertedAPIError(err error) *APIError {
	msg := "The transaction reverted during simulation and was not sent to your wallet."
	var rev *execution.RevertError
	if errors.As(err, &rev) {
		if rev.FailedCallIndex > 0 {
			msg += fmt.Sprintf(" Call %d of the payment reverted.", rev.FailedCallIndex)
		}
		if cause := revertCauses[rev.Reason]; cause != "" {
			msg += " " + cause
		}
	}
	return NewError("simulation_reverted", msg)
}

// simulationAvailabilityError names the part of the payment check that is
// missing, so the user knows what helps: turn payment checks on, wait for the
// simulator, reopen the app, or review again. Settings shows payment checks
// in its Network section.
func simulationAvailabilityError(err error) *APIError {
	var step *sim.StepError
	switch {
	case errors.Is(err, sim.ErrRelayUnavailable):
		return NewError("simulator_relay_down", "The payment simulator is set up, but Access Layer could not give it the network's data, so your wallet did not open. Quit and reopen Access Layer, then review again.")
	case errors.Is(err, sim.ErrAnvilUnreachable):
		return NewError("simulator_not_ready", "The payment simulator is not answering yet, so your wallet did not open. Wait a moment, then review again.")
	case errors.Is(err, sim.ErrAnvilTimeout):
		msg := "The payment simulator is running but timed out reading the network's state, so your wallet did not open."
		if errors.As(err, &step) {
			msg += fmt.Sprintf(" It stopped at step %d of %d of its check.", step.Step, sim.StepCount())
		}
		return NewError("simulator_slow", msg+" Review again in a moment.")
	case errors.As(err, &step):
		msg := fmt.Sprintf("The payment simulator stopped at step %d of %d of its check, so your wallet did not open.", step.Step, sim.StepCount())
		if step.Code != 0 {
			msg += fmt.Sprintf(" The simulator answered with error code %d.", step.Code)
		}
		return NewError("simulation_failed", msg+" Review again. If this keeps happening, turn payment checks off and on in Settings.")
	case errors.Is(err, sim.ErrAnvilNotConfigured), errors.Is(err, sim.ErrRPCFallbackDisabled), errors.Is(err, sim.ErrSwapNeedsAnvil):
		return NewError("simulator_off", "Payment checks are off, so your wallet did not open. Turn on payment checks in Settings, then review again.")
	default:
		return NewError("simulation_unavailable", "A simulator is required before the wallet can open.")
	}
}

type ExecutionConfigRequest struct{}

// executionConfigView is what the Advanced section loads and saves. Only the fallback and
// the search address are written here. The modes, the simulator address, the consensus
// server and the local network port are read-only: SetServiceMode, SetHeliosConsensus and
// the local network preset own them.
type executionConfigView struct {
	executionstore.ExecutionConfig
	TorMode store.ServiceMode `json:"torMode"`
}

func (a *API) GetExecutionConfig(ctx context.Context, _ ExecutionConfigRequest) (executionConfigView, error) {
	if err := a.requireStore(); err != nil {
		return executionConfigView{}, err
	}
	cfg, err := a.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		return executionConfigView{}, err
	}
	settings, err := a.store.GetSettings(ctx)
	return executionConfigView{cfg, settings.TorMode}, err
}

const (
	providerCheckTitle   = "Let your network provider check payments?"
	providerCheckMessage = "Your network provider checks payments that this Mac does not. The provider then sees each payment before you approve it."
)

// SetExecutionConfig copies only the fallback and the search address onto the stored
// config, because the page saves a copy it loaded earlier. Turning the fallback on lets
// the provider see a payment before the user approves it, so it needs the user's
// approval (design 4.4).
func (a *API) SetExecutionConfig(ctx context.Context, req executionConfigView) (executionConfigView, error) {
	if err := a.requireStore(); err != nil {
		return executionConfigView{}, err
	}
	a.changeMu.Lock()
	defer a.changeMu.Unlock()
	cur, err := a.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		return executionConfigView{}, err
	}
	// With the simulator off, the provider is what checks payments, so it cannot be turned off here.
	if !req.AllowRPCSimulationFallback && cur.SimMode == store.ModeOff {
		return executionConfigView{}, NewError("simulator_required", "Payments are always checked before you sign. Choose the simulator that comes with the app or your own first.")
	}
	if req.AllowRPCSimulationFallback && !cur.AllowRPCSimulationFallback {
		if err := a.approveDowngrade(ctx, providerCheckTitle, providerCheckMessage); err != nil {
			return executionConfigView{}, err
		}
	}
	// The save reads the modes and writes them back, so no mode change may run between.
	a.serviceMu.Lock()
	defer a.serviceMu.Unlock()
	cfg, err := a.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		return executionConfigView{}, err
	}
	cfg.AllowRPCSimulationFallback = req.AllowRPCSimulationFallback
	cfg.SearchURL = req.SearchURL
	if err := a.executionStore.SetExecutionConfig(ctx, cfg); err != nil {
		return executionConfigView{}, NewError("invalid_execution_config", "Enter only the start of the search address, such as https://search.example.org, with no path.")
	}
	return a.GetExecutionConfig(ctx, ExecutionConfigRequest{})
}

type ExplainChainTransactionRequest struct {
	Hash string `json:"hash"`
}
type transactionView struct {
	Hash   string `json:"hash"`
	From   string `json:"from"`
	To     string `json:"to"`
	Amount string `json:"amount"`
	Asset  string `json:"asset"`
	Status string `json:"status"`
	Block  uint64 `json:"block"`
}
type ExplainChainTransactionResponse struct {
	Transactions []transactionView `json:"transactions"`
}

func (a *API) ExplainChainTransaction(ctx context.Context, req ExplainChainTransactionRequest) (ExplainChainTransactionResponse, error) {
	if err := a.requireStore(); err != nil {
		return ExplainChainTransactionResponse{}, err
	}
	ws, err := a.store.GetWalletState(ctx)
	if err != nil {
		return ExplainChainTransactionResponse{}, paymentError(err)
	}
	canonical, err := screen.ParseUserDeclaredTxHashWithKnown(req.Hash, func(addr core.Address) bool {
		return ws != nil && ws.Address == addr
	})
	if err != nil {
		return ExplainChainTransactionResponse{}, NewError("invalid_hash", "Enter a 32-byte transaction hash.")
	}
	hash, err := hex.DecodeString(strings.TrimPrefix(canonical, "0x"))
	if err != nil || len(hash) != 32 {
		return ExplainChainTransactionResponse{}, NewError("invalid_hash", "Enter a 32-byte transaction hash.")
	}
	rt, err := a.openChain(ctx, 0)
	if err != nil {
		return ExplainChainTransactionResponse{}, paymentError(err)
	}
	defer rt.close()
	r, err := (&query.Service{Reader: rt.reader, RPC: rt.rpc, Registry: rt.registry}).ExplainTx(ctx, [32]byte(hash))
	if err != nil {
		return ExplainChainTransactionResponse{}, paymentError(err)
	}
	out := ExplainChainTransactionResponse{Transactions: []transactionView{}}
	for _, tx := range r.Transactions {
		out.Transactions = append(out.Transactions, transactionView{tx.Hash, tx.From.Checksum(), tx.To.Checksum(), tx.Units.FormatDecimals(tx.Decimals), tx.Asset, tx.Status, tx.Block})
	}
	return out, nil
}
