package app

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"

	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/grants"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
	"accesslayer/internal/x402"
)

const (
	x402AutoPerPayment = "0.50"
	x402AutoPerDay     = "5"
	x402DayMs          = 24 * 60 * 60 * 1000
	x402DeclineMs      = 10 * 60 * 1000
)

type x402State struct {
	// Revoke, removal of standing consent, and issuance share this lock. Native
	// dialogs run outside it. When both locks are needed, take this before chainGate.
	mu       sync.Mutex
	declined map[x402DeclineKey]int64
}

// x402DeclineKey is what a Cancel blocks: the service and the wallet. It leaves out the
// recipient and facilitator, which a seller can change to ask again at once.
type x402DeclineKey struct {
	kind, destination, owner string
	chainID                  core.ChainID
}

func declineKey(c store.X402ConsentScope, resource x402Resource) x402DeclineKey {
	dest := c.Destination
	if c.Kind == store.X402KindFetch && resource.origin != "" {
		dest = resource.origin
	}
	return x402DeclineKey{kind: c.Kind, destination: dest, owner: c.Owner, chainID: c.ChainID}
}

var errX402Declined = errors.New("x402: payment declined")

type x402Payer struct {
	a              *API
	kind           string
	unattendedURL  string
	unattendedOnly bool
	last           string
	lastChain      core.ChainID
}

func (a *API) newX402Payer(kind, unattendedURL string, unattendedOnly bool) *x402Payer {
	return &x402Payer{a: a, kind: kind, unattendedURL: unattendedURL, unattendedOnly: unattendedOnly}
}

type x402Resource struct {
	origin string
	path   string
	query  string
}

func paymentResource(raw string) (x402Resource, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Fragment != "" || u.Hostname() == "" ||
		(u.Scheme != "http" && u.Scheme != "https") {
		return x402Resource{}, false
	}
	host := strings.ToLower(u.Hostname())
	switch port := u.Port(); {
	case port != "" && !(u.Scheme == "https" && port == "443") && !(u.Scheme == "http" && port == "80"):
		host = net.JoinHostPort(host, port)
	case strings.Contains(host, ":"):
		host = "[" + host + "]"
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	return x402Resource{origin: u.Scheme + "://" + host, path: path, query: u.RawQuery}, true
}

// Pay quotes one exact request. Only issuePayment can load the signing key.
func (p *x402Payer) Pay(ctx context.Context, requestURL, required string) (string, error) {
	a := p.a
	if a.executionStore == nil || a.secrets == nil || p.last != "" {
		return "", errX402Declined
	}
	pr, err := x402.DecodeRequired(required)
	if err != nil {
		return "", err
	}
	actual, ok := paymentResource(requestURL)
	if !ok || pr.Resource == nil {
		return "", x402.ErrUnsupported
	}
	resource, ok := paymentResource(pr.Resource.URL)
	if !ok || actual.origin != resource.origin || actual.path != resource.path ||
		(p.kind == store.X402KindFetch && actual.query != resource.query) {
		return "", x402.ErrUnsupported
	}
	scope, err := a.grantScope(ctx)
	if err != nil {
		return "", err
	}
	reg, err := registry.Load(scope.profile.ChainID)
	if err != nil {
		return "", err
	}
	offer, err := x402.Select(pr, scope.profile.ChainID, reg)
	if err != nil {
		return "", err
	}
	grant, err := p.budget(ctx, scope, offer)
	if err != nil {
		return "", err
	}
	// The wallet or its session key can never redeem its own payment; refuse before asking.
	if slices.Contains(offer.Facilitators, scope.owner) || slices.Contains(offer.Facilitators, grant.Grant.Session) {
		return "", x402.ErrUnsupported
	}
	trusted, trustedOK := paymentResource(p.unattendedURL)
	eligible := trustedOK && trusted.origin == actual.origin
	if p.kind == store.X402KindFetch {
		// Require explicit user confirmation whenever a same-origin redirect hop leads to
		// a different path or query on a standing-consented origin.
		eligible = eligible && trusted.path == actual.path && trusted.query == actual.query
	}
	destination := actual.origin + actual.path
	consent := store.X402ConsentScope{
		Kind: p.kind, Destination: destination, ChainID: scope.profile.ChainID,
		Asset: offer.Token.Address.Checksum(), PayTo: offer.PayTo.Checksum(), Facilitator: offer.FacilitatorList(),
		GrantID: grant.ID, Owner: scope.owner.Checksum(),
	}
	decision, err := p.authorize(ctx, scope, offer, consent, eligible, actual)
	if err != nil {
		return "", err
	}

	a.x402.mu.Lock()
	defer a.x402.mu.Unlock()
	return p.issuePayment(ctx, scope, offer, grant, consent, decision, actual)
}

func (p *x402Payer) budget(ctx context.Context, scope grantScope, offer x402.Offer) (grants.VerifiedGrant, error) {
	saved, err := p.a.executionStore.ListVerifiedGrants(ctx, scope.profile.ChainID, scope.owner)
	if err != nil {
		return grants.VerifiedGrant{}, err
	}
	revokes, err := p.a.grantRevokes(ctx)
	if err != nil {
		return grants.VerifiedGrant{}, err
	}
	now := uint64(p.a.clock().Unix())
	pending := false
	var candidates []grants.VerifiedGrant
	for _, s := range saved {
		g := s.Grant.Grant
		if grants.KindOf(g) != grants.KindX402 || g.Token != offer.Token.Address ||
			g.Start > now || g.Expiry <= now || g.PeriodAmount.Cmp(offer.Amount) < 0 {
			continue
		}
		if revokes[s.Grant.ID].pending {
			pending = true
			continue
		}
		candidates = append(candidates, s.Grant)
	}
	if len(candidates) == 0 {
		if pending {
			return grants.VerifiedGrant{}, errGrantRevoking
		}
		return grants.VerifiedGrant{}, NewError("x402_no_budget", "No x402 budget covers this payment. Create an x402 budget in Grants.")
	}
	if len(candidates) == 1 {
		return candidates[0], nil
	}
	states, err := p.a.grantStates(ctx, scope, candidates)
	if err != nil {
		return grants.VerifiedGrant{}, mapGrantError(err)
	}
	if len(states) != len(candidates) {
		return grants.VerifiedGrant{}, NewError("x402_budget_inactive", "The x402 budget could not be checked on this network.")
	}
	hasActive := false
	for i, grant := range candidates {
		st := states[i]
		if !st.Active() {
			continue
		}
		headNow := st.Head.TimeUnix
		g := grant.Grant
		if headNow < g.Start || g.PeriodSeconds == 0 || headNow >= g.Expiry || uint64(p.a.clock().Unix()) >= g.Expiry {
			continue
		}
		hasActive = true
		reserved, err := p.a.store.X402Reserved(ctx, grant.ID, st.Head.Number, headNow)
		if err != nil {
			return grants.VerifiedGrant{}, err
		}
		if reserved.Add(reserved, offer.Amount.BigInt()).Cmp(st.Available.BigInt()) <= 0 {
			return grant, nil
		}
	}
	if hasActive {
		return grants.VerifiedGrant{}, NewError("x402_budget_exhausted", "The x402 budget has insufficient funds after pending payments.")
	}
	return grants.VerifiedGrant{}, NewError("x402_budget_inactive", "The x402 budget is no longer active on this network.")
}

func (p *x402Payer) withinUnattendedLimit(ctx context.Context, scope store.X402ConsentScope, offer x402.Offer) (bool, error) {
	perPayment, err := parseGrantAmount(x402AutoPerPayment, offer.Token.Decimals)
	if err != nil {
		return false, err
	}
	if offer.Amount.Cmp(perPayment) > 0 {
		return false, nil
	}
	perDay, err := parseGrantAmount(x402AutoPerDay, offer.Token.Decimals)
	if err != nil {
		return false, err
	}
	spent, err := p.a.store.X402AuthorizedSince(ctx, scope.ChainID, scope.Asset, scope.Owner, p.a.clock().UnixMilli()-x402DayMs)
	if err != nil {
		return false, err
	}
	return spent.Add(spent, offer.Amount.BigInt()).Cmp(perDay.BigInt()) <= 0, nil
}

type X402PaymentChoice int

const (
	X402Cancel X402PaymentChoice = iota
	X402PayOnce
	X402AllowFuture
)

type x402Decision int

const (
	x402UseStanding x402Decision = iota
	x402PayOnce
	x402AddStanding
)

func (p *x402Payer) authorize(ctx context.Context, scope grantScope, offer x402.Offer, consent store.X402ConsentScope, eligible bool, resource x402Resource) (x402Decision, error) {
	a := p.a
	now := a.clock().UnixMilli()
	a.x402.mu.Lock()
	for key, at := range a.x402.declined {
		if now-at >= x402DeclineMs {
			delete(a.x402.declined, key)
		}
	}
	_, declined := a.x402.declined[declineKey(consent, resource)]
	a.x402.mu.Unlock()
	if declined {
		return 0, errX402Declined
	}
	canOptIn := false
	if eligible {
		within, err := p.withinUnattendedLimit(ctx, consent, offer)
		if err != nil {
			return 0, err
		}
		canOptIn = within
		if within {
			hasConsent, err := a.store.X402HasConsent(ctx, consent)
			if err != nil {
				return 0, err
			}
			if hasConsent {
				return x402UseStanding, nil
			}
		}
	}
	if p.unattendedOnly {
		return 0, errX402Declined
	}
	if err := a.requirePrompter(); err != nil {
		return 0, err
	}
	what := map[string]string{store.X402KindFetch: "a web page", store.X402KindSearch: "a web search", store.X402KindModel: "a model reply"}[p.kind]
	amount := offer.Amount.FormatDecimals(offer.Token.Decimals) + " " + offer.Token.Symbol
	req := ConfirmRequest{
		Title:   "Pay with x402?",
		Message: fmt.Sprintf("Pay %s for %s from %s.", amount, what, resource.origin),
		Detail: fmt.Sprintf("Resource %s\nPay to %s\nFacilitators %s\nNetwork %s\nThe site and its facilitator learn your account %s. The payment is public on chain.",
			resource.origin+resource.path, consent.PayTo, strings.ReplaceAll(consent.Facilitator, ",", ", "), scope.profile.ChainID.Name(), consent.Owner),
		ConfirmLabel: "Pay once", CancelLabel: "Cancel",
	}
	if prompter, ok := a.prompter.(interface {
		ConfirmX402Payment(context.Context, ConfirmRequest) (X402PaymentChoice, error)
	}); canOptIn && ok {
		req.Detail += fmt.Sprintf("\nAllow future payments to this service within %s USDC per request and %s USDC per 24 hours. Remove this approval in Grants.", x402AutoPerPayment, x402AutoPerDay)
		choice, err := prompter.ConfirmX402Payment(ctx, req)
		if err != nil {
			return 0, err
		}
		switch choice {
		case X402PayOnce:
			return x402PayOnce, nil
		case X402AllowFuture:
			return x402AddStanding, nil
		}
	} else {
		yes, err := a.prompter.Confirm(ctx, req)
		if err != nil {
			return 0, err
		}
		if yes {
			return x402PayOnce, nil
		}
	}
	a.x402.mu.Lock()
	defer a.x402.mu.Unlock()
	if a.x402.declined == nil {
		a.x402.declined = make(map[x402DeclineKey]int64)
	}
	a.x402.declined[declineKey(consent, resource)] = a.clock().UnixMilli()
	return 0, errX402Declined
}

func (p *x402Payer) issuePayment(ctx context.Context, scope grantScope, offer x402.Offer, grant grants.VerifiedGrant, consent store.X402ConsentScope, decision x402Decision, resource x402Resource) (string, error) {
	a := p.a
	if at, declined := a.x402.declined[declineKey(consent, resource)]; declined && a.clock().UnixMilli()-at < x402DeclineMs {
		return "", errX402Declined
	}
	revokes, err := a.grantRevokes(ctx)
	if err != nil {
		return "", err
	}
	if revokes[grant.ID].pending {
		return "", errGrantRevoking
	}
	if decision == x402UseStanding {
		ok, err := a.store.X402HasConsent(ctx, consent)
		if err != nil {
			return "", err
		}
		within, err := p.withinUnattendedLimit(ctx, consent, offer)
		if err != nil {
			return "", err
		}
		if !ok || !within {
			return "", errX402Declined
		}
	}
	if current, err := a.grantScope(ctx); err != nil || current != scope {
		return "", grantScopeChanged()
	}
	states, err := a.grantStates(ctx, scope, []grants.VerifiedGrant{grant})
	if err != nil {
		return "", mapGrantError(err)
	}
	if len(states) != 1 {
		return "", NewError("x402_budget_inactive", "The x402 budget could not be checked on this network.")
	}
	state := states[0]
	if !state.Active() {
		return "", NewError("x402_budget_inactive", "The x402 budget is no longer active on this network.")
	}
	now := state.Head.TimeUnix
	g := grant.Grant
	if now < g.Start || g.PeriodSeconds == 0 || now >= g.Expiry || uint64(a.clock().Unix()) >= g.Expiry {
		return "", NewError("x402_budget_inactive", "The x402 budget is outside its validity period.")
	}
	reserved, err := a.store.X402Reserved(ctx, grant.ID, state.Head.Number, now)
	if err != nil {
		return "", err
	}
	if reserved.Add(reserved, offer.Amount.BigInt()).Cmp(state.Available.BigInt()) > 0 {
		return "", NewError("x402_budget_exhausted", "The x402 budget has insufficient funds after pending payments.")
	}
	if current, err := a.grantScope(ctx); err != nil || current != scope {
		return "", grantScopeChanged()
	}
	periodEnd := now - (now-g.Start)%g.PeriodSeconds + g.PeriodSeconds
	expiry := min(now+uint64(offer.Timeout), g.Expiry, periodEnd)
	salt, err := randomUnits()
	if err != nil {
		return "", err
	}
	pay := build.X402Payment{
		Grant: g, Root: grant.Delegation, Facilitators: offer.Facilitators,
		PayTo: offer.PayTo, Amount: offer.Amount, Expiry: expiry, Salt: salt,
	}
	keys, err := a.grantKeys()
	if err != nil {
		return "", err
	}
	leaf, err := keys.SignX402Redelegation(ctx, consent.ChainID, scope.owner, "", pay)
	if err != nil {
		return "", err
	}
	pc, err := build.PermissionContextChain(leaf, pay.Root)
	if err != nil {
		return "", err
	}
	header, err := x402.EncodePayment(offer, scope.owner, pc)
	if err != nil {
		return "", err
	}
	id, err := newOpaqueID("x402_")
	if err != nil {
		return "", err
	}
	var newConsent *store.X402Consent
	if decision == x402AddStanding {
		consentID, err := newOpaqueID("x402_consent_")
		if err != nil {
			return "", err
		}
		newConsent = &store.X402Consent{ID: consentID, X402ConsentScope: consent}
	}
	if current, err := a.grantScope(ctx); err != nil || current != scope {
		return "", grantScopeChanged()
	}
	nowMs := a.clock().UnixMilli()
	resourceOrigin := consent.Destination
	if p.kind == store.X402KindFetch && resource.origin != "" {
		resourceOrigin = resource.origin
	}
	if err := a.store.AddX402Payment(ctx, store.X402Payment{
		ID: id, Kind: p.kind, ResourceOrigin: resourceOrigin, ChainID: uint64(consent.ChainID),
		Asset: consent.Asset, AssetSymbol: offer.Token.Symbol, Amount: offer.Amount.String(),
		PayTo: consent.PayTo, Facilitator: consent.Facilitator, GrantID: grant.ID,
		Delegator: consent.Owner, Session: leaf.Delegator.Checksum(), RedelegationHash: fmt.Sprintf("0x%x", leaf.Hash()),
		Expiry: expiry, Confirmed: decision != x402UseStanding, Status: store.X402Signed,
		CreatedAtMs: nowMs, UpdatedAtMs: nowMs, AuthorizedBlock: state.Head.Number,
	}, newConsent); err != nil {
		return "", err
	}
	p.last, p.lastChain = id, consent.ChainID
	return header, nil
}

// x402Reason returns a fixed sentence that says why the payer did not pay, or "" when err
// is not a payment refusal. The sentence names no address and no amount, so a hosted
// model may read it.
func x402Reason(err error) string {
	var apiErr *APIError
	switch {
	case err == nil:
		return ""
	case errors.Is(err, errX402Declined):
		return "The payment was declined, or this service was declined in the last 10 minutes."
	case errors.Is(err, x402.ErrUnsupported), errors.Is(err, x402.ErrMalformed):
		return "Verity pays only USDC on the active network, through an erc7710 offer that names its facilitators, for the resource that was asked for."
	case !errors.As(err, &apiErr) || apiErr == nil:
		return ""
	}
	switch apiErr.Code {
	case "x402_no_budget":
		return "No x402 budget covers this payment. Create an x402 budget in Grants."
	case "x402_budget_inactive":
		return "The app could not verify an active x402 budget for this payment."
	case "x402_budget_exhausted":
		return "The x402 budget has insufficient funds after pending payments."
	case "grant_revoking":
		return "A revoke of this grant is on its way. The grant cannot pay any more."
	case "wallet_required":
		return "Connect a browser wallet in Settings to pay with x402."
	case "wrong_chain", "rpc_not_configured":
		return "The wallet's network is not the active network. Make the wallet's network active in Settings."
	case "grant_scope_changed":
		return "The wallet or the network changed during the payment. Ask again."
	}
	return ""
}

// x402NotPaid is the tool result of a paid request that Verity did not pay.
func x402NotPaid(what, reason string) toolFailure {
	return toolFailure{code: "payment_not_made", retry: turn.RetryNever,
		message: what + " asks for an x402 payment, and Verity did not pay. " + reason}
}

func randomUnits() (core.Units, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return core.Units{}, err
	}
	return core.UnitsFromBigInt(new(big.Int).SetBytes(b[:]))
}

// ListX402PaymentsRequest takes no parameters.
type ListX402PaymentsRequest struct{}

// X402PaymentView is one x402 payment as the UI shows it.
type X402PaymentView struct {
	ID             string `json:"id"`
	Kind           string `json:"kind"`
	Origin         string `json:"origin"`
	Amount         string `json:"amount"`
	Asset          string `json:"asset"`
	PayTo          string `json:"payTo"`
	Facilitator    string `json:"facilitator"`
	Confirmed      bool   `json:"confirmed"`
	Status         string `json:"status"`
	MerchantStatus string `json:"merchantStatus,omitempty"`
	// ExpiredUnused reports that the permission expired and the chain shows no redemption.
	ExpiredUnused bool   `json:"expiredUnused,omitempty"`
	SettlementTx  string `json:"settlementTx,omitempty"`
	ErrorReason   string `json:"errorReason,omitempty"`
	CreatedAtMs   int64  `json:"createdAtMs"`
}

// X402ConsentView is one standing approval as the UI shows it.
type X402ConsentView struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Destination string `json:"destination"`
	PayTo       string `json:"payTo"`
	Facilitator string `json:"facilitator"`
}

// ListX402PaymentsResponse lists standing approvals and recent x402 payments, newest first.
type ListX402PaymentsResponse struct {
	Consents []X402ConsentView `json:"consents"`
	Payments []X402PaymentView `json:"payments"`
}

// ListX402Payments returns the most recent x402 payments (DA-51).
func (a *API) ListX402Payments(ctx context.Context, _ ListX402PaymentsRequest) (ListX402PaymentsResponse, error) {
	if err := a.requireStore(); err != nil {
		return ListX402PaymentsResponse{}, err
	}
	rows, err := a.store.ListX402Payments(ctx, 100)
	if err != nil {
		return ListX402PaymentsResponse{}, err
	}
	out := ListX402PaymentsResponse{
		Payments: make([]X402PaymentView, 0, len(rows)),
		Consents: []X402ConsentView{},
	}
	if scope, err := a.grantScope(ctx); err == nil {
		consents, err := a.store.ListX402Consents(ctx, scope.profile.ChainID, scope.owner.Checksum())
		if err != nil {
			return ListX402PaymentsResponse{}, err
		}
		for _, c := range consents {
			out.Consents = append(out.Consents, X402ConsentView{
				ID: c.ID, Kind: c.Kind, Destination: c.Destination, PayTo: c.PayTo, Facilitator: c.Facilitator,
			})
		}
	}
	for _, r := range rows {
		amount := r.Amount
		if reg, err := registry.Load(core.ChainID(r.ChainID)); err == nil {
			if tok, ok := reg.BySymbol(r.AssetSymbol); ok {
				if v, ok := new(big.Int).SetString(r.Amount, 10); ok {
					if u, err := core.UnitsFromBigInt(v); err == nil {
						amount = u.FormatDecimals(tok.Decimals)
					}
				}
			}
		}
		out.Payments = append(out.Payments, X402PaymentView{
			ID: r.ID, Kind: r.Kind, Origin: r.ResourceOrigin, Amount: amount, Asset: r.AssetSymbol, PayTo: r.PayTo,
			Facilitator: r.Facilitator, Confirmed: r.Confirmed, Status: r.Status, MerchantStatus: r.MerchantStatus, SettlementTx: r.SettlementTx,
			ExpiredUnused: r.Status == store.X402Signed && r.ScanComplete,
			ErrorReason:   r.ErrorReason, CreatedAtMs: r.CreatedAtMs,
		})
	}
	return out, nil
}

type RemoveX402ConsentRequest struct {
	ID string `json:"id"`
}

func (a *API) RemoveX402Consent(ctx context.Context, req RemoveX402ConsentRequest) (struct{}, error) {
	a.x402.mu.Lock()
	defer a.x402.mu.Unlock()
	scope, err := a.grantScope(ctx)
	if err != nil {
		return struct{}{}, err
	}
	return struct{}{}, a.store.RemoveX402Consent(ctx, scope.profile.ChainID, scope.owner.Checksum(), req.ID)
}
