package app

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
)

// errMandateRecord is returned when an approval cannot be recorded. The wallet then does
// not open.
func errMandateRecord() *APIError {
	return NewError("record_failed", "The record could not be saved. Try again. If it keeps failing, reopen the app.")
}

// unknownAddress stands in a signed call for an address other than the member's stored
// recipient.
const unknownAddress = "[UNKNOWN_ADDRESS]"

// paymentMandate is the request entries of a review's members and the resolver that
// writes the review's addresses as their handles. It is built before the dialog.
type paymentMandate struct {
	reviewID string
	risk     [32]byte
	turns    []string
	asked    []store.MandateEntry
	binds    []string
	resolve  addressResolver
}

// swapRouterHandle stands for the pinned Uniswap V2 router of a swap in a payment record.
const swapRouterHandle = "[ROUTER]"

// preparePaymentMandate builds the request entry of each member from the turn that saved
// its draft and the draft's call. A member whose draft changed after the review was
// prepared is refused, so the user is never asked to approve a payment that cannot be sent.
func (a *API) preparePaymentMandate(ctx context.Context, review execution.Review) (paymentMandate, error) {
	m := paymentMandate{reviewID: review.ID, risk: review.RiskHash()}
	books := make([]handleBook, len(review.Members))
	prefer := make([]string, len(review.Members))
	drafts := map[string]loadedDraft{}
	for i, member := range review.Members {
		d, ok := drafts[member.IntentID]
		if !ok {
			var err error
			if d, err = a.loadDraft(ctx, member.IntentID); err != nil {
				return paymentMandate{}, err
			}
			drafts[member.IntentID] = d
		}
		call := int(member.Record.StepIndex)
		if d.Closed || call >= len(d.Calls) || d.Calls[call].Payment == nil || d.Evidence != member.Evidence ||
			*d.Calls[call].Payment != member.Record.Payment || member.Record.TurnID != d.TurnID {
			return paymentMandate{}, execution.ErrReviewChanged
		}
		action := d.Calls[call]
		t, err := a.store.TurnRecordByID(ctx, d.TurnID)
		if err != nil {
			return paymentMandate{}, err
		}
		c := mandateConstraints{
			Recipients: []string{action.Recipient}, Amount: action.Proposal.Amount, Asset: action.Proposal.Asset,
			Chain: action.Payment.ChainID, Mode: action.Proposal.Mode,
		}
		if action.FeeCap != nil {
			c.FeeCapWei = action.FeeCap.String()
		}
		body, err := mandateBody(mandateAsked{
			V: mandateVersion, Kind: string(store.MandateAsked), Subject: mandatePayment, Turn: d.TurnID,
			Message: t.UserMessageID, Text: t.ScreenedUserText, Intent: hex.EncodeToString(d.Evidence[:]),
			Constraints: c, AtMs: t.CreatedAtMs,
		})
		if err != nil {
			return paymentMandate{}, err
		}
		if books[i], err = a.bookForTurn(ctx, d.TurnID); err != nil {
			return paymentMandate{}, err
		}
		prefer[i] = action.Recipient
		m.turns = append(m.turns, d.TurnID)
		m.asked = append(m.asked, store.MandateEntry{TurnID: d.TurnID, Kind: store.MandateAsked, ActionID: member.IntentID, Body: body, CreatedAtMs: t.CreatedAtMs})
		m.binds = append(m.binds, mandateHashHex(body))
	}
	m.resolve = func(addr core.Address) (string, string, bool) {
		for i, member := range review.Members {
			if member.Swap != nil && member.Record.Payment.To == addr {
				// A swap pays the chain's pinned Uniswap V2 router, which is in no vault.
				return swapRouterHandle, m.turns[i], true
			}
			if member.Record.Payment.To == addr {
				h, ok := books[i].handleFor(addr, prefer[i])
				return h, m.turns[i], ok
			}
		}
		if addr == review.Payload.From && len(books) > 0 {
			h, ok := books[0].handleFor(addr, vault.MyWalletHandle)
			return h, m.turns[0], ok
		}
		for i := range books {
			if h, ok := books[i].handleFor(addr, ""); ok {
				return h, m.turns[i], true
			}
		}
		return "", "", false
	}
	return m, nil
}

// recordPaymentDecision stores the request entries and the approval entry, which names
// their hashes. The approval is filed under each member's turn.
func (a *API) recordPaymentDecision(ctx context.Context, m paymentMandate, dialog mandateDialog, approved bool) error {
	decision := decisionDeclined
	if approved {
		decision = decisionApproved
	}
	at := a.clock().UnixMilli()
	body, err := mandateBody(mandateApproved{
		V: mandateVersion, Kind: string(store.MandateApproved), Subject: mandatePayment, Action: m.reviewID,
		Binds: m.binds, RiskHash: hex.EncodeToString(m.risk[:]), Dialog: dialog, Decision: decision, AtMs: at,
	})
	if err != nil {
		return err
	}
	entries := append([]store.MandateEntry{}, m.asked...)
	for _, turn := range m.turns {
		entries = append(entries, store.MandateEntry{TurnID: turn, Kind: store.MandateApproved, ActionID: m.reviewID, Body: body, CreatedAtMs: at})
	}
	return a.store.AppendMandateEntries(ctx, entries)
}

// latestApproval returns the hex stored hash of the last approval of an action that the
// user approved, and the approval body, or "" when there is none.
func (a *API) latestApproval(ctx context.Context, actionID string) (string, mandateApproved, error) {
	rows, err := a.store.MandateEntriesForAction(ctx, actionID, store.MandateApproved)
	if err != nil {
		return "", mandateApproved{}, err
	}
	for i := len(rows) - 1; i >= 0; i-- {
		var e mandateApproved
		if json.Unmarshal([]byte(rows[i].Body), &e) == nil && e.Decision == decisionApproved {
			return hex.EncodeToString(rows[i].Hash[:]), e, nil
		}
	}
	return "", mandateApproved{}, nil
}

// recordPaymentSigned stores what the wallet was asked to sign for a payment and what it
// answered. It runs in the wallet result callback and makes no network call.
func (a *API) recordPaymentSigned(ctx context.Context, result walletbridge.Result) error {
	id, err := a.executionStore.ExecutionForOperation(ctx, result.OperationID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	d, err := a.executionStore.GetExecution(ctx, id)
	if err != nil {
		return err
	}
	approvalHash, approval, err := a.latestApproval(ctx, id)
	if err != nil {
		return err
	}
	// Each call names the recipient handle its member asked for, if the decoded address is
	// that member's stored recipient. The approval binds the request entries in member order,
	// and the calls of one draft share a turn, so a member's entry is found by its position.
	askedByHash := map[string]mandateAsked{}
	var bound [][32]byte
	for _, h := range approval.Binds {
		if raw, err := hex.DecodeString(h); err == nil && len(raw) == 32 {
			bound = append(bound, [32]byte(raw))
		}
	}
	rows, err := a.store.MandateEntriesByHash(ctx, bound)
	if err != nil {
		return err
	}
	for _, row := range rows {
		var e mandateAsked
		if row.Kind == store.MandateAsked && json.Unmarshal([]byte(row.Body), &e) == nil {
			askedByHash[hex.EncodeToString(row.Hash[:])] = e
		}
	}
	asked := func(i int, turn string) string {
		if i >= len(approval.Binds) {
			return ""
		}
		e, ok := askedByHash[approval.Binds[i]]
		if !ok || e.Turn != turn || len(e.Constraints.Recipients) != 1 {
			return ""
		}
		return e.Constraints.Recipients[0]
	}
	reg, err := registry.Load(d.Review.Payload.ChainID)
	if err != nil {
		return err
	}
	sign, batch, err := d.WalletCalls()
	if err != nil {
		return err
	}
	type call struct {
		to    string
		value core.Units
		data  []byte
	}
	var calls []call
	if sign != nil {
		calls = append(calls, call{sign.To, sign.ValueWei, sign.Data})
	} else {
		for _, c := range batch.Calls {
			calls = append(calls, call{c.To, c.ValueWei, c.Data})
		}
	}
	// A token sale is one member whose wallet batch is two calls: approve, then the sale.
	sale := len(d.Review.Members) == 1 && d.Review.Members[0].Swap != nil && d.Review.Members[0].Swap.Sell
	if len(calls) != len(d.Review.Members) && !(sale && len(calls) == 2) {
		return execution.ErrReviewChanged
	}
	signed := mandateSigned{
		V: mandateVersion, Kind: string(store.MandateSigned), Subject: mandatePayment, Action: id, Binds: []string{},
		Wallet: mandateWallet{Status: string(result.Status), ErrorCode: result.ErrorCode}, AtMs: a.clock().UnixMilli(),
	}
	if approvalHash != "" {
		signed.Binds = []string{approvalHash}
	}
	payloadHash := d.Review.Payload.Hash()
	signed.PayloadHash = hex.EncodeToString(payloadHash[:])
	switch {
	case result.SignTx != nil:
		signed.Wallet.TxHash, signed.Wallet.Chain = hashHex(result.SignTx.TxHash), result.SignTx.ChainID
	case result.SendBatch != nil:
		signed.Wallet.TxHash, signed.Wallet.Chain = hashHex(result.SendBatch.TxHash), result.SendBatch.ChainID
	}
	for i, c := range calls {
		if sale {
			i = 0
		}
		turn := d.Review.Members[i].Record.TurnID
		to, err := core.ParseAddress(c.to)
		if err != nil {
			return err
		}
		// The member's stored payment ties the asked handle to its address, so the entry
		// needs no vault, which a deleted chat no longer has.
		recipient := d.Records[i].Payment.To
		askedHandle := asked(i, turn)
		handle := func(addr core.Address) string {
			if askedHandle != "" && addr == recipient {
				return askedHandle
			}
			return unknownAddress
		}
		mc := mandateCall{Turn: turn, ValueWei: c.value.String()}
		if len(c.data) > 0 {
			mc.DataHash = sha256Hex(c.data)
		}
		mc.Target, mc.Decoded = describeCall(reg, to, c.value, c.data, handle)
		signed.Calls = append(signed.Calls, mc)
	}
	body, err := mandateBody(signed)
	if err != nil {
		return err
	}
	// The entry is filed under each member turn that still exists: a chat deleted while
	// the wallet page was open took its turns with it.
	var entries []store.MandateEntry
	for _, member := range d.Review.Members {
		turn := member.Record.TurnID
		if member.IntentID == "" || slices.ContainsFunc(entries, func(e store.MandateEntry) bool { return e.TurnID == turn }) {
			continue
		}
		if _, err := a.store.TurnRecordByID(ctx, turn); errors.Is(err, store.ErrNotFound) {
			continue
		} else if err != nil {
			return err
		}
		entries = append(entries, store.MandateEntry{TurnID: turn, Kind: store.MandateSigned, ActionID: id, Body: body, CreatedAtMs: signed.AtMs})
	}
	return a.store.AppendMandateEntries(ctx, entries)
}

// describeCall decodes one call from its bytes alone: a token transfer to a registry token
// contract, or a plain ETH transfer.
func describeCall(reg registry.Registry, to core.Address, value core.Units, data []byte, handle func(core.Address) string) (string, mandateDecoded) {
	if tok, ok := reg.ByAddress(to); ok && !tok.IsNative() {
		target := "token:" + tok.Symbol
		c, err := decode.ERC20Call(data)
		if err != nil || c.Kind != decode.TransferCall || !value.IsZero() {
			return target, mandateDecoded{Kind: "unknown"}
		}
		return target, mandateDecoded{Kind: "erc20_transfer", Recipient: handle(c.To), Amount: c.Amount.FormatDecimals(tok.Decimals), Asset: tok.Symbol}
	}
	target := handle(to)
	if len(data) != 0 {
		return target, mandateDecoded{Kind: "unknown"}
	}
	return target, mandateDecoded{Kind: "eth_transfer", Recipient: target, Amount: value.FormatDecimals(18), Asset: "ETH"}
}

func hashHex(h [32]byte) string {
	if h == ([32]byte{}) {
		return ""
	}
	return hex.EncodeToString(h[:])
}

// grantResolver writes the owner and the recipients of a grant request as placeholders.
func grantResolver(owner core.Address, recipients []core.Address) addressResolver {
	return func(addr core.Address) (string, string, bool) {
		if addr == owner {
			return grantOwnerHandle, "", true
		}
		for i, r := range recipients {
			if r == addr {
				return fmt.Sprintf(grantRecipientHandle, i+1), "", true
			}
		}
		return "", "", false
	}
}

// grantMandate is what RequestGrant records once the wallet operation exists.
type grantMandate struct {
	chainID  core.ChainID
	view     GrantView
	terms    build.Grant
	riskHash [32]byte
	dialog   mandateDialog
	askedAt  int64
	decided  int64
}

// recordGrantMandate stores the request and approval entries of a grant request under its
// wallet operation. It runs before the wallet page receives the operation.
func (a *API) recordGrantMandate(ctx context.Context, operationID string, g grantMandate) error {
	recipients := make([]string, len(g.terms.Recipients))
	for i := range g.terms.Recipients {
		recipients[i] = fmt.Sprintf(grantRecipientHandle, i+1)
	}
	asked, err := mandateBody(mandateAsked{
		V: mandateVersion, Kind: string(store.MandateAsked), Subject: mandateGrant, Operation: operationID,
		Constraints: mandateConstraints{
			Recipients: recipients, Amount: g.view.Amount, Asset: g.view.Asset, Chain: g.chainID,
			PeriodSeconds: g.terms.PeriodSeconds, ExpiresAt: g.terms.Expiry, Terms: hex.EncodeToString(g.riskHash[:]),
		},
		AtMs: g.askedAt,
	})
	if err != nil {
		return err
	}
	approved, err := mandateBody(mandateApproved{
		V: mandateVersion, Kind: string(store.MandateApproved), Subject: mandateGrant, Action: operationID,
		Binds: []string{mandateHashHex(asked)}, RiskHash: hex.EncodeToString(g.riskHash[:]), Dialog: g.dialog,
		Decision: decisionApproved, AtMs: g.decided,
	})
	if err != nil {
		return err
	}
	return a.store.AppendMandateEntries(ctx, []store.MandateEntry{
		{GrantOperationID: operationID, Kind: store.MandateAsked, ActionID: operationID, Body: asked, CreatedAtMs: g.askedAt},
		{GrantOperationID: operationID, Kind: store.MandateApproved, ActionID: operationID, Body: approved, CreatedAtMs: g.decided},
	})
}

// recordGrantSigned stores the wallet's answer to a grant request: its status and the hash
// of the grant it returned, which TrackGrant verifies later.
func (a *API) recordGrantSigned(ctx context.Context, result walletbridge.Result) error {
	approvalHash, _, err := a.latestApproval(ctx, result.OperationID)
	if err != nil {
		return err
	}
	signed := mandateSigned{
		V: mandateVersion, Kind: string(store.MandateSigned), Subject: mandateGrant, Action: result.OperationID, Binds: []string{},
		Wallet: mandateWallet{Status: string(result.Status), ErrorCode: result.ErrorCode}, AtMs: a.clock().UnixMilli(),
	}
	if approvalHash != "" {
		signed.Binds = []string{approvalHash}
	}
	if result.RequestGrant != nil {
		signed.Wallet.Chain, signed.Wallet.Returned = result.RequestGrant.ChainID, sha256Hex(result.RequestGrant.RawGrantJSON)
	}
	body, err := mandateBody(signed)
	if err != nil {
		return err
	}
	return a.store.AppendMandateEntries(ctx, []store.MandateEntry{
		{GrantOperationID: result.OperationID, Kind: store.MandateSigned, ActionID: result.OperationID, Body: body, CreatedAtMs: signed.AtMs},
	})
}
