package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"accesslayer/internal/grants"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/turn"
)

// The chat tools for spending permissions (IP3, R3). Asking for and revoking a grant run the
// same Go-owned flows as the Grants tab (RequestGrant, revokeGrant): the native dialog, the
// recorded mandate, then the wallet. The model never opens the wallet with its own values.
const (
	listGrantsTool   = "chain_get_grants"
	requestGrantTool = "request_grant"
	revokeGrantTool  = "revoke_grant"
)

// permissionSpec makes turn.Decide refuse a grant tool after page text, and refuse a grant
// whose recipient or amount the user did not supply (untrusted_permission).
var permissionSpec = turn.Spec{Reads: turn.ReadsPrivate, Egress: turn.EgressResolved, Effect: turn.EffectPermission}

// grantPeriods are the periods the chat offers, in seconds; once is a total with no repeat.
var grantPeriods = map[string]uint64{"once": 0, "hour": 3600, "day": 86_400, "week": 7 * 86_400, "month": 30 * 86_400}

const maxGrantDays = 3650

var (
	requestGrantSchema = schema(`"to":`+accountArgument+`,"amount":`+amountArgument+`,"asset":`+symbolArgument+
		`,"period":{"type":"string","enum":["once","hour","day","week","month"]}`+
		`,"days":{"type":"integer"}`,
		`"to","amount","asset","period","days"`)
	revokeGrantSchema = schema(`"grant":{"type":"string"}`, `"grant"`)
)

// grantWords mark a message about grants. The grant tools are offered only then (or on
// follow-up turns of a conversation whose user messages mentioned grants), so the catalog
// of every other turn stays within its byte budget (catalog_budget_test.go).
var grantWords = []string{
	"grant", "permission", "subscription", "subscribe", "recurring", "autopay",
	"auto-pay", "auto pay", "allowance", "revoke", "spending cap", "spending limit", "delegat", "periodic",
}

func mentionsGrants(text string) bool {
	text = strings.ToLower(text)
	return slices.ContainsFunc(grantWords, func(w string) bool { return strings.Contains(text, w) })
}

// priorMentionsGrants reports whether an earlier user turn in the conversation mentioned
// grants (for example, before an ask_user pause). Only screened user text is inspected,
// never untrusted web or tool output.
func priorMentionsGrants(prior []turn.Prior) bool {
	for _, p := range prior {
		if mentionsGrants(p.UserText) {
			return true
		}
	}
	return false
}

func (s *toolScope) grantTools() turn.Catalog {
	return turn.Catalog{
		turnTool{
			name: listGrantsTool, spec: readSpec, api: s.api,
			description: "List the user's grants.",
			schema:      schema(``, ``), execute: s.listGrants,
		},
		turnTool{
			name: requestGrantTool, spec: permissionSpec, api: s.api,
			description: "Ask the wallet for a grant paying one recipient automatically. period once caps the total. Ask for any missing term.",
			schema:      requestGrantSchema, extract: s.extractRequestGrantFields, execute: s.requestGrant,
		},
		turnTool{
			name: revokeGrantTool, spec: permissionSpec, api: s.api,
			description: "Revoke a grant by its id.",
			schema:      revokeGrantSchema, extract: s.extractRevokeGrantFields, execute: s.revokeGrant,
		},
	}
}

type requestGrantArgs struct {
	Recipient    string `json:"to"`
	Amount       string `json:"amount"`
	Asset        string `json:"asset"`
	Period       string `json:"period"`
	DurationDays uint64 `json:"days"`
}

func (s *toolScope) extractRequestGrantFields(ctx context.Context, raw json.RawMessage) ([]turn.Field, error) {
	var req requestGrantArgs
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, nil
	}
	return []turn.Field{
		s.fieldForAccount(ctx, "to", turn.RoleRecipient, req.Recipient),
		s.fieldForAmount("amount", req.Amount),
		s.fieldForAsset("asset", req.Asset),
	}, nil
}

// extractRevokeGrantFields checks whether the requested grant id uniquely names one of the
// user's own saved grants before granting OriginSaved / AuthUser provenance. Unknown, empty,
// or ambiguous grant ids fail closed as OriginModel / AuthUntrusted.
func (s *toolScope) extractRevokeGrantFields(ctx context.Context, raw json.RawMessage) ([]turn.Field, error) {
	untrusted := []turn.Field{{Name: "grant", Role: turn.RoleTarget, Origin: turn.OriginModel, Authority: turn.AuthUntrusted}}
	var req struct {
		Grant string `json:"grant"`
	}
	if err := json.Unmarshal(raw, &req); err != nil || strings.TrimSpace(req.Grant) == "" || s.api == nil {
		return untrusted, nil
	}
	scope, err := s.api.grantScope(ctx)
	if err != nil {
		return untrusted, nil
	}
	saved, err := s.api.executionStore.ListVerifiedGrants(ctx, scope.profile.ChainID, scope.owner)
	if err != nil {
		return untrusted, nil
	}
	ref := strings.TrimSpace(req.Grant)
	matches := 0
	for _, entry := range saved {
		if grantRef(entry.Grant.ID) == ref {
			matches++
		}
	}
	if matches != 1 {
		return untrusted, nil
	}
	return []turn.Field{{Name: "grant", Role: turn.RoleTarget, Origin: turn.OriginSaved, Authority: turn.AuthUser}}, nil
}

func (s *toolScope) requestGrant(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	if err := s.pasteConflict(); err != nil {
		return nil, err
	}
	var req requestGrantArgs
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	period, ok := grantPeriods[req.Period]
	if !ok || req.DurationDays == 0 || req.DurationDays > maxGrantDays || period > req.DurationDays*86_400 {
		return nil, turn.RecoverableError{Code: "invalid_grant_terms", Data: "Choose a period of once, hour, day, week or month that fits within 1 to 3650 days."}
	}
	toHandle := strings.TrimSpace(req.Recipient)
	if b, ok := s.aliasBindings[toHandle]; ok && !b.Contact.IsZero() && s.privacy != nil {
		entry, err := s.privacy.ResolveTrusted(b.Contact)
		if err != nil {
			return nil, turn.RecoverableError{
				Code: "recipient_untrusted",
				Data: "That contact could not be resolved. Ask the user to select or confirm the recipient.",
			}
		}
		toHandle = entry.Handle
	}
	if vault.IsNameHandle(toHandle) {
		scope, err := s.api.grantScope(ctx)
		if err != nil {
			return nil, grantToolError(err, declinedRequest)
		}
		addrHandle, _, err := s.resolveNameRecipient(ctx, toHandle, scope.profile)
		if err != nil {
			return nil, err
		}
		toHandle = addrHandle
	}
	recipient, err := s.resolver().ResolvePaymentRecipient(ctx, toHandle)
	if err != nil {
		return nil, mapRecipientResolveError(err)
	}
	amount, err := s.defiNumber(ctx, req.Amount)
	if err != nil {
		return nil, err
	}
	expiresAt := uint64(s.api.clock().Unix()) + req.DurationDays*86_400
	if period > 0 && period == req.DurationDays*86_400 {
		// Leave slack for a clock tick before RequestGrant reads clock() on a single-period grant.
		expiresAt += 5
	}
	resp, err := s.api.RequestGrant(ctx, RequestGrantRequest{
		Asset: req.Asset, Recipient: recipient.Address.Checksum(), Amount: amount,
		PeriodSeconds: period, ExpiresAt: expiresAt,
	})
	if err != nil {
		return nil, grantToolError(err, declinedRequest)
	}
	if resp.Operation == nil {
		return nil, declinedRequest
	}
	return json.Marshal(map[string]string{"status": "awaiting_wallet_approval", "matching_code": resp.Operation.MatchingCode})
}

func (s *toolScope) revokeGrant(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var req struct {
		Grant string `json:"grant"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	scope, err := s.api.grantScope(ctx)
	if err != nil {
		return nil, grantToolError(err, declinedRevoke)
	}
	saved, err := s.api.executionStore.ListVerifiedGrants(ctx, scope.profile.ChainID, scope.owner)
	if err != nil {
		return nil, err
	}
	// The id, not a list position, names the grant: a grant saved after the listing cannot
	// shift it. Exactly one saved grant must carry it.
	ref := strings.TrimSpace(req.Grant)
	id := ""
	for _, entry := range saved {
		if ref != "" && grantRef(entry.Grant.ID) == ref {
			if id != "" {
				id = ""
				break
			}
			id = entry.Grant.ID
		}
	}
	if id == "" {
		return nil, turn.RecoverableError{Code: "grant_unknown", Data: "Use a grant id from chain_get_grants."}
	}
	resp, err := s.api.revokeGrant(ctx, RevokeGrantRequest{GrantID: id}, true)
	if err != nil {
		return nil, grantToolError(err, declinedRevoke)
	}
	return json.Marshal(map[string]string{"status": "awaiting_wallet_signature", "matching_code": resp.Operation.MatchingCode})
}

// listGrants shows each saved grant of the wallet with its recipient as a handle and its
// amount masked as every chain amount is in the active mode.
func (s *toolScope) listGrants(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
	scope, err := s.api.grantScope(ctx)
	if err != nil {
		return nil, grantToolError(err, nil)
	}
	saved, err := s.api.executionStore.ListVerifiedGrants(ctx, scope.profile.ChainID, scope.owner)
	if err != nil {
		return nil, err
	}
	revokes, err := s.api.grantRevokes(ctx)
	if err != nil {
		return nil, err
	}
	vgs := make([]grants.VerifiedGrant, len(saved))
	for i, entry := range saved {
		vgs[i] = entry.Grant
	}
	var states []grants.OnchainState
	if len(vgs) > 0 {
		// A failed state read leaves the local status, as the Grants tab does.
		if states, err = s.api.grantStates(ctx, scope, vgs); err != nil || len(states) != len(vgs) {
			states = nil
		}
	}
	type grantItem struct {
		ID        string `json:"id"`
		Recipient string `json:"recipient,omitempty"`
		Kind      string `json:"kind"`
		Amount    string `json:"amount"`
		Period    string `json:"period"`
		Expires   string `json:"expires"`
		Status    string `json:"status,omitempty"`
	}
	out := struct {
		Grants []grantItem `json:"grants"`
		Note   string      `json:"note,omitempty"`
	}{Grants: make([]grantItem, len(vgs))}
	amounts := s.out.amounts()
	now := s.api.clock()
	for i, g := range vgs {
		var state *grants.OnchainState
		if states != nil {
			state = &states[i]
		}
		item := grantItem{ID: grantRef(g.ID), Kind: string(grants.KindOf(g.Grant)), Period: grantPeriodWord(g.Grant.PeriodSeconds),
			Expires: time.Unix(int64(g.Grant.Expiry), 0).UTC().Format(time.DateOnly), Status: grantStatus(g, state, revokes[g.ID].pending, now)}
		if len(g.Grant.Recipients) > 0 {
			if item.Recipient, err = s.out.address(ctx, g.Grant.Recipients[0], nil); err != nil {
				return nil, err
			}
		}
		units := g.Grant.Total
		if g.Grant.PeriodSeconds != 0 {
			units = g.Grant.PeriodAmount
		}
		out.Grants[i] = item
		amounts.balance(units.BigInt(), g.Decimals, g.Asset, func(v string) { out.Grants[i].Amount = v })
	}
	if out.Note, err = amounts.register(ctx); err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

func grantPeriodWord(seconds uint64) string {
	for word, p := range grantPeriods {
		if p == seconds {
			return word
		}
	}
	return fmt.Sprintf("every %d seconds", seconds)
}

var (
	declinedRequest = declinedError{message: "The user declined the grant request."}
	declinedRevoke  = declinedError{message: "The user declined the revoke."}
)

// grantRef is the id the model sees for a saved grant: the start of its random local ID, which
// says nothing about the recipient or the amount. The ID is the grant request's wallet
// operation ID (walletbridge randomHex(16)).
func grantRef(id string) string {
	return id[:min(8, len(id))]
}

// grantToolErrorGuidance maps API error codes to closed, handle-free model guidance so
// dynamic API error messages (which may contain addresses or RPC details) never reach the model.
var grantToolErrorGuidance = map[string]string{
	"grant_not_found":       "That grant was not found for the active wallet and network.",
	"grant_revoking":        "A revoke for this grant is already in progress.",
	"revoke_unsupported":    "This grant cannot be revoked here; ask the user to manage it on the Grants tab.",
	"wallet_required":       "No wallet is connected. Ask the user to connect a wallet first.",
	"rpc_required":          "No RPC network is active. Ask the user to select a network in Settings.",
	"wrong_network":         "The connected wallet is on a different network than the active RPC profile.",
	"invalid_grant_terms":   "The grant terms are invalid. Ask the user to confirm the recipient, amount, asset, period, and duration.",
	"invalid_amount":        "The grant amount is invalid or not positive.",
	"unsupported_asset":     "That asset is not supported for grants on the active network.",
	"delegate_unfunded":     "The session delegate needs ETH on this network to pay gas for grant transactions.",
	"scope_changed":         "The active wallet or network changed during confirmation. Ask the user to try again.",
	"prompt_failed":         "The native confirmation dialog could not be completed.",
	"wallet_bridge_missing": "The wallet bridge is unavailable. Ask the user to reconnect their wallet.",
}

// grantToolError gives the model the fixed code and closed guidance for a grant API error.
// A declined dialog becomes declined, the decline of the tool that asked.
func grantToolError(err error, declined error) error {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr == nil {
		return err
	}
	if apiErr.Code == "approval_declined" && declined != nil {
		return declined
	}
	msg, ok := grantToolErrorGuidance[apiErr.Code]
	if !ok {
		msg = "The grant action could not be completed. Ask the user to check the Grants tab."
	}
	return turn.RecoverableError{Code: apiErr.Code, Data: msg, Retry: turn.RetryNever}
}
