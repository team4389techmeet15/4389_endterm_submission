package app

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

type paymentProposal struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Mode      string `json:"mode,omitempty"`
	Tier      string `json:"tier,omitempty"`
	Code      string `json:"code,omitempty"`
	Asset     string `json:"asset,omitempty"`
	Amount    string `json:"amount,omitempty"`
	Recipient string `json:"recipient,omitempty"`
	// Name is the ENS name the user gave for the recipient.
	Name     string           `json:"name,omitempty"`
	SwapFor  string           `json:"swapFor,omitempty"` // token bought; Recipient is then the router
	Warnings []string         `json:"warnings,omitempty"`
	Question *paymentQuestion `json:"question,omitempty"`
	// Ref and Calls are set only where the page lists a draft: its reference, and each of
	// its calls in order. The fields above are then those of its first call.
	Ref   string            `json:"ref,omitempty"`
	Calls []paymentProposal `json:"calls,omitempty"`
	// Call is set for a call draft: the typed call that ApproveDraft sends (call_drafts.go).
	Call *callDraftView `json:"call,omitempty"`
}

type paymentQuestion struct {
	ID      string          `json:"id"`
	Kind    string          `json:"kind"`
	Code    string          `json:"code"`
	Options []paymentOption `json:"options"`
}

type paymentOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type admittedPayment struct {
	Proposal   paymentProposal
	Payment    *chain.Payment
	Recipient  string
	ContactID  string
	LocalExact bool `json:",omitempty"`
	ProfileID  string
	ProfileAt  int64
	FeeCap     *core.Units
	// ENSName is the name the user gave for the recipient. NameHandle is its [NAME_N]
	// handle, NameAddress the [ADDR_N] handle of the address it resolved to, and
	// NamePointsBack says that the address names it back.
	ENSName        string `json:",omitempty"`
	NameHandle     string `json:",omitempty"`
	NameAddress    string `json:",omitempty"`
	NamePointsBack bool   `json:",omitempty"`
	// AmountHandle is the vault [AMT_N] handle used when creating this call, if any, so
	// environment/draft notes keep derived handles derived instead of re-registering them as typed.
	AmountHandle string `json:",omitempty"`
	// Conversion says how the amount came from US dollars, when it did.
	Conversion *usdConversion `json:",omitempty"`
}

// paymentEnv is the live chain, wallet, and counterparty context checked when proposing
// or preparing a payment.
type paymentEnv struct {
	profile             store.RPCProfile
	registry            registry.Registry
	sender              core.Address
	knownCounterparties []core.Address
}

func (a *API) loadPaymentEnv(ctx context.Context, privacy *thread.Coordinator) (paymentEnv, error) {
	settings, err := a.store.GetSettings(ctx)
	if err != nil {
		return paymentEnv{}, err
	}
	rp, err := a.store.GetRPCProfile(ctx, settings.ActiveRPCID)
	if err != nil {
		return paymentEnv{}, NewError("rpc_not_configured", "Activate an RPC profile before preparing a payment.")
	}
	reg, err := registry.Load(rp.ChainID)
	if err != nil {
		return paymentEnv{}, err
	}
	ws, err := a.store.GetWalletState(ctx)
	if err != nil {
		return paymentEnv{}, err
	}
	if ws == nil {
		return paymentEnv{}, NewError("wallet_not_set", "Connect or watch an account before proposing a payment.")
	}
	res := privacy.Resolver(thread.ResolverConfig{ExpectedWallet: ws.Address})
	sender, err := res.ResolveReadAccount(ctx, vault.MyWalletHandle)
	if err != nil {
		if errors.Is(err, thread.ErrWalletChanged) || errors.Is(err, thread.ErrUntrustedHandle) {
			return paymentEnv{}, NewError("wallet_changed", "The wallet changed. Start a fresh turn.")
		}
		return paymentEnv{}, err
	}
	known, err := a.executionStore.RecentCounterparties(ctx, rp.ChainID, sender)
	if err != nil {
		return paymentEnv{}, err
	}
	return paymentEnv{
		profile:             rp,
		registry:            reg,
		sender:              sender,
		knownCounterparties: known,
	}, nil
}

func mapRecipientResolveError(err error) error {
	switch {
	case errors.Is(err, thread.ErrSelfTransfer):
		return turn.RecoverableError{
			Code: "self_transfer",
			Data: "You cannot propose a payment to your own connected wallet.",
		}
	case errors.Is(err, vault.ErrLookalikeAddress):
		return turn.RecoverableError{
			Code:             "recipient_lookalike",
			DisableProposals: true,
			Data:             "This address closely resembles a saved contact but differs. Verify the full address before paying.",
		}
	case errors.Is(err, vault.ErrExcludedAddress):
		return turn.RecoverableError{
			Code:             "recipient_excluded",
			DisableProposals: true,
			Data:             "This address is a token or protocol contract that cannot receive a payment.",
		}
	case errors.Is(err, thread.ErrContactChanged):
		return turn.RecoverableError{
			Code:             "contact_changed",
			DisableProposals: true,
			Data:             "The saved contact changed or was deleted. Check your contacts and try again.",
		}
	case errors.Is(err, thread.ErrContactsUnavailable):
		return failContactsUnavailable
	case errors.Is(err, thread.ErrUntrustedHandle):
		return turn.RecoverableError{
			Code: "recipient_untrusted",
			Data: "Payment recipients must be a saved contact ([CONTACT_N]), an address you typed ([ADDR_N]), or an ENS name you typed ([NAME_N]). External addresses and unbound person names cannot be paid.",
		}
	default:
		return err
	}
}

var (
	plainProposalDecimalRe = regexp.MustCompile(`^(?:0|[1-9][0-9]*)(?:\.[0-9]+)?$`)
	commaProposalDecimalRe = regexp.MustCompile(`^[0-9]{1,3}(?:,[0-9]{3})+(?:\.[0-9]+)?$`)
)

func parsePositiveUnits(raw string, decimals uint8) (core.Units, error) {
	dec := raw
	if commaProposalDecimalRe.MatchString(dec) {
		dec = strings.ReplaceAll(dec, ",", "")
	}
	if !plainProposalDecimalRe.MatchString(dec) {
		return core.Units{}, turn.RecoverableError{Code: "invalid_amount", Data: "An exact positive decimal amount is required."}
	}
	whole, frac, _ := strings.Cut(dec, ".")
	frac = strings.TrimRight(frac, "0")
	if len(frac) > int(decimals) {
		return core.Units{}, turn.RecoverableError{Code: "invalid_amount", Data: fmt.Sprintf("Amount exceeds the %d decimal places supported by this asset.", decimals)}
	}
	if len(whole)+int(decimals) > 80 {
		return core.Units{}, turn.RecoverableError{Code: "invalid_amount", Data: "Amount is out of range."}
	}
	v, ok := new(big.Int).SetString(whole+frac+strings.Repeat("0", int(decimals)-len(frac)), 10)
	if !ok || v.Sign() <= 0 {
		return core.Units{}, turn.RecoverableError{Code: "invalid_amount", Data: "An exact positive amount is required."}
	}
	units, err := core.UnitsFromBigInt(v)
	if err != nil {
		return core.Units{}, turn.RecoverableError{Code: "invalid_amount", Data: "Amount is out of range."}
	}
	return units, nil
}

// reloadPayment loads a draft of one call and that call. A draft of several calls is
// refused, for the paths that act on one payment only.
func (a *API) reloadPayment(ctx context.Context, id string) (store.Draft, admittedPayment, error) {
	d, err := a.loadDraft(ctx, id)
	if err != nil {
		return d.Draft, admittedPayment{}, err
	}
	if len(d.Calls) != 1 {
		return d.Draft, admittedPayment{}, execution.ErrReviewChanged
	}
	return d.Draft, d.Calls[0], nil
}
