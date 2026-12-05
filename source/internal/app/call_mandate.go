package app

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
)

// Subjects of the mandate records of typed calls. Their entries are filed under the call
// action that the record of the call opens: the revoke itself, or the batch of calls sent
// one at a time.
const (
	mandateRevokeAllowance = "revoke_allowance"
	mandateDisableGrant    = "disable_grant"
	mandateCallSequence    = "call_sequence"
	// mandateLighterCall is one Lighter testnet call from chat (DA-96). Lighter calls are now
	// call drafts; the subject stays so that older records still read.
	mandateLighterCall = "lighter_call"
	// mandateCallDraft is the approval of a call draft (Proposal DA-97).
	mandateCallDraft = "call_draft"
)

// Placeholders of a typed call's mandate entries. The record resolves them from the call
// action's stored review, so no entry holds a raw address.
const (
	callOwnerHandle        = "[OWNER]"
	callSpenderHandle      = "[SPENDER]"
	callTokenHandle        = "[TOKEN]"
	callMorphoTargetHandle = "[MORPHO_TARGET]"
)

// callMandate is the request entry of a typed call, written for the click that started it,
// and the call action that owns the entries.
type callMandate struct {
	owner   string
	action  string
	subject string
	asked   string
	askedAt int64
}

func newCallMandate(owner, action string, asked mandateAsked) (callMandate, error) {
	asked.V, asked.Kind = mandateVersion, string(store.MandateAsked)
	body, err := mandateBody(asked)
	if err != nil {
		return callMandate{}, err
	}
	return callMandate{owner: owner, action: action, subject: asked.Subject, asked: body, askedAt: asked.AtMs}, nil
}

// recordCallDecision stores the request entry and the approval entry of a typed call's
// native dialog. The approval names the request's hash and the review's risk hash.
func (a *API) recordCallDecision(ctx context.Context, m callMandate, dialog mandateDialog, risk [32]byte, approved bool) error {
	decision := decisionDeclined
	if approved {
		decision = decisionApproved
	}
	at := a.clock().UnixMilli()
	body, err := mandateBody(mandateApproved{
		V: mandateVersion, Kind: string(store.MandateApproved), Subject: m.subject, Action: m.action,
		Binds: []string{mandateHashHex(m.asked)}, RiskHash: hex.EncodeToString(risk[:]), Dialog: dialog, Decision: decision, AtMs: at,
	})
	if err != nil {
		return err
	}
	return a.store.AppendMandateEntries(ctx, []store.MandateEntry{
		{CallActionID: m.owner, Kind: store.MandateAsked, ActionID: m.action, Body: m.asked, CreatedAtMs: m.askedAt},
		{CallActionID: m.owner, Kind: store.MandateApproved, ActionID: m.action, Body: body, CreatedAtMs: at},
	})
}

// fixedResolver writes each known address of a dialog as its placeholder.
func fixedResolver(handles map[core.Address]string) addressResolver {
	return func(addr core.Address) (string, string, bool) {
		h, ok := handles[addr]
		return h, "", ok
	}
}

// subjectOfCall names the mandate subject of a call action's kind.
func subjectOfCall(kind execution.CallActionKind) string {
	switch kind {
	case execution.CallRevokeAllowance:
		return mandateRevokeAllowance
	case execution.CallDisableGrant:
		return mandateDisableGrant
	}
	return mandateCallSequence
}

// recordCallSigned stores what the wallet was asked to sign for a typed call and what it
// answered, under the call action that owns the call's entries. It runs in the wallet
// result callback and makes no network call.
func (a *API) recordCallSigned(ctx context.Context, result walletbridge.Result) error {
	id, err := a.executionStore.CallActionForOperation(ctx, result.OperationID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	action, err := a.executionStore.GetCallAction(ctx, id)
	if err != nil {
		return err
	}
	var snap execution.CallSnapshot
	if err := json.Unmarshal(action.Snapshot, &snap); err != nil {
		return err
	}
	subject := subjectOfCall(action.Kind)
	if !snap.MorphoTarget.IsZero() || a.isCallDraftAction(ctx, action) {
		subject = mandateCallDraft
	} else if action.Kind != execution.CallRevokeAllowance && action.Kind != execution.CallDisableGrant && action.SequenceID == "" {
		// A batch's own answer, such as atomic_unsupported, has no approval of the app yet:
		// the request entry of its sequence records that refusal.
		return nil
	}
	owner := callScope(action)
	approvalHash, _, err := a.latestApproval(ctx, owner)
	if err != nil {
		return err
	}
	signed := mandateSigned{
		V: mandateVersion, Kind: string(store.MandateSigned), Subject: subject, Action: owner, Binds: []string{},
		Wallet: mandateWallet{Status: string(result.Status), ErrorCode: result.ErrorCode}, AtMs: a.clock().UnixMilli(),
	}
	if approvalHash != "" {
		signed.Binds = []string{approvalHash}
	}
	for _, r := range []*walletbridge.SignTxResult{result.SignCall, result.DisableGrant} {
		if r != nil {
			signed.Wallet.TxHash, signed.Wallet.Chain = hashHex(r.TxHash), r.ChainID
		}
	}
	if result.SendCalls != nil {
		signed.Wallet.TxHash, signed.Wallet.Chain = hashHex(result.SendCalls.TxHash), result.SendCalls.ChainID
	}
	review := snap.Review
	payloadHash := review.Payload.Hash()
	signed.PayloadHash = hex.EncodeToString(payloadHash[:])
	signed.Calls = []mandateCall{describeTypedCall(review)}
	if !snap.MorphoTarget.IsZero() && snap.Batch != nil {
		signed.Calls = nil
		for _, call := range snap.Batch.Calls {
			signed.Calls = append(signed.Calls, describeTypedCall(call))
		}
	}
	body, err := mandateBody(signed)
	if err != nil {
		return err
	}
	return a.store.AppendMandateEntries(ctx, []store.MandateEntry{
		{CallActionID: owner, Kind: store.MandateSigned, ActionID: owner, Body: body, CreatedAtMs: signed.AtMs},
	})
}

// describeTypedCall writes one reviewed typed call for its signed entry: a token contract as
// token:<symbol>, a pinned contract by name, and the spender of an approval as [SPENDER]
// unless it has a pinned name.
func describeTypedCall(review execution.CallReview) mandateCall {
	p := review.Payload
	call := mandateCall{ValueWei: p.Value.String()}
	if len(p.Data) > 0 {
		call.DataHash = sha256Hex(p.Data)
	}
	if review.Kind == execution.CallDisableGrant {
		call.Target, call.Decoded = "contract:DelegationManager", mandateDecoded{Kind: "disable_delegation"}
		return call
	}
	reg, _ := registry.Load(p.ChainID)
	protocols, _ := registry.LoadProtocols(p.ChainID)
	name := func(addr core.Address) string {
		if tok, ok := reg.ByAddress(addr); ok && !tok.IsNative() {
			return "token:" + tok.Symbol
		}
		if n, ok := protocols.Spender(addr); ok {
			return "contract:" + n
		}
		if protocols.Lighter != nil && addr == protocols.Lighter.Messaging {
			return "contract:" + registry.VenueLighter
		}
		// CheckTargets admits only listed tokens and pinned contracts, so this stays unused.
		return "contract:unlisted"
	}
	call.Target = name(p.To)
	dc := review.Decoded
	if dc == nil {
		call.Decoded = mandateDecoded{Kind: "unknown"}
		return call
	}
	call.Decoded = mandateDecoded{Kind: string(dc.Kind)}
	if dc.Kind == decode.KindERC20Approve {
		call.Decoded.Recipient = callSpenderHandle
		if n, ok := protocols.Spender(dc.Spender); ok {
			call.Decoded.Recipient = n
		}
		if tok, ok := reg.ByAddress(dc.Target); ok {
			call.Decoded.Asset, call.Decoded.Amount = tok.Symbol, dc.Amount.FormatDecimals(tok.Decimals)
		}
	}
	return call
}

// callHandles resolves the placeholders of a call action's entries from its stored review:
// the sender, the spender and token of an allowance revoke, and the recipient of a grant.
func (a *API) callHandles(ctx context.Context, scope string, mandates []MandateRecord) ([]HandleValue, error) {
	if len(mandates) == 0 {
		return nil, nil
	}
	action, err := a.executionStore.GetCallAction(ctx, scope)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var snap execution.CallSnapshot
	if err := json.Unmarshal(action.Snapshot, &snap); err != nil {
		return nil, err
	}
	values := map[string]string{callOwnerHandle: action.Sender.Checksum()}
	if !snap.MorphoTarget.IsZero() {
		values[callMorphoTargetHandle] = snap.MorphoTarget.Checksum()
	}
	if dc := snap.Review.Decoded; dc != nil && action.Kind == execution.CallRevokeAllowance {
		values[callSpenderHandle], values[callTokenHandle] = dc.Spender.Checksum(), dc.Target.Checksum()
	}
	if t := snap.Review.Terms; t != nil && action.Kind == execution.CallDisableGrant {
		values[fmt.Sprintf(grantRecipientHandle, 1)] = t.Recipient
	}
	var out []HandleValue
	for _, h := range []string{callOwnerHandle, callSpenderHandle, callTokenHandle, callMorphoTargetHandle, fmt.Sprintf(grantRecipientHandle, 1)} {
		if v, ok := values[h]; ok && mandatesMention(mandates, h) {
			out = append(out, HandleValue{Handle: h, Value: v})
		}
	}
	return out, nil
}

// mandatesMention reports whether a placeholder appears in any entry of the records.
func mandatesMention(mandates []MandateRecord, handle string) bool {
	for _, m := range mandates {
		raw, err := json.Marshal(m)
		if err == nil && bytes.Contains(raw, []byte(handle)) {
			return true
		}
	}
	return false
}
