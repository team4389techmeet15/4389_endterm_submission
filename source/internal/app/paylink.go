package app

import (
	"context"
	"errors"
	"strings"

	"accesslayer/internal/chain/ens"
	"accesslayer/internal/chain/paylink"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

// Warning codes of a proposal built from a payment link. They travel in the proposal's
// warnings and toReviewView shows each with its text.
const (
	paylinkChainAssumed = "link_chain_assumed"
	paylinkFeeIgnored   = "link_fee_ignored"
)

var paylinkWarningText = map[string]string{
	paylinkChainAssumed: "This payment link names no network, so it is read as the active network.",
	paylinkFeeIgnored:   "This payment link sets network fees. The app ignores them, and your wallet sets the fee.",
}

const (
	paylinkOneReply      = "Paste one payment link at a time."
	paylinkMainnetReply  = "This payment link is for Ethereum mainnet. The app does not make mainnet payments."
	paylinkFunctionReply = "This payment link asks for something other than a transfer. Only ETH and token transfer links are accepted."
	paylinkAmountReply   = "This payment link has no exact positive amount. Ask for a link with an exact amount, or type the payment."
	paylinkFieldReply    = "This payment link has fields that the app does not accept."
	paylinkInvalidReply  = "This payment link is not valid. Check it, or type the payment."
	paylinkNameReply     = "This payment link names an ENS name that the app cannot read. Only ASCII .eth names are accepted."
	paylinkNoRPCReply    = "Activate a Sepolia or Anvil RPC profile before using a payment link."
)

// paymentLink is the one payment link of a user turn, checked against the active network.
type paymentLink struct {
	// refusal is the error message when the link cannot become a transfer on the active network.
	refusal  string
	link     paylink.Link
	chain    core.ChainID
	token    registry.Token
	amount   core.Units
	warnings []string
}

// rewritePaymentLink runs before the privacy screen. It replaces one valid ERC-681 link
// with "pay <amount> <asset> to <address>", so the screen turns the recipient into a handle
// and the model never sees the raw link. An invalid or unsupported link carries a refusal,
// and each link is replaced with "a payment link" so its raw target never reaches storage
// or a model.
func (a *API) rewritePaymentLink(ctx context.Context, text string) (string, *paymentLink, error) {
	spans := paylink.Find(text)
	refused := func(pl *paymentLink) (string, *paymentLink, error) {
		var b strings.Builder
		pos := 0
		for _, span := range spans {
			b.WriteString(text[pos:span[0]])
			b.WriteString(paylinkRefusedWords)
			pos = span[1]
		}
		b.WriteString(text[pos:])
		return b.String(), pl, nil
	}
	switch len(spans) {
	case 0:
		return text, nil, nil
	case 1:
	default:
		return refused(&paymentLink{refusal: paylinkOneReply})
	}
	start, end := spans[0][0], spans[0][1]
	parsed, err := paylink.Parse(text[start:end])
	if err != nil {
		return refused(&paymentLink{refusal: paylinkRefusal(err)})
	}
	settings, err := a.store.GetSettings(ctx)
	if err != nil {
		return text, nil, err
	}
	if settings.ActiveRPCID == "" {
		return refused(&paymentLink{refusal: paylinkNoRPCReply})
	}
	profile, err := a.store.GetRPCProfile(ctx, settings.ActiveRPCID)
	if err != nil {
		return text, nil, err
	}
	pl := &paymentLink{link: parsed, chain: profile.ChainID}
	if parsed.HasChain && parsed.ChainID != profile.ChainID {
		pl.refusal = "This payment link is for " + parsed.ChainID.Name() + ", but the active network is " + profile.ChainID.Name() + ". Switch networks first."
		return refused(pl)
	}
	recipient := parsed.To.Checksum()
	if parsed.ENS != "" {
		// The name stays in the sentence, and maskENSNames gives it its [NAME_N] handle.
		if recipient, err = ens.Normalize(parsed.ENS); err != nil {
			pl.refusal = paylinkNameReply
			return refused(pl)
		}
		pl.link.ENS = recipient
	}
	reg, err := registry.Load(profile.ChainID)
	if err != nil {
		return text, nil, err
	}
	var ok bool
	if parsed.Function == paylink.FunctionTransfer {
		pl.token, ok = reg.ByAddress(parsed.Token)
		ok = ok && !pl.token.IsNative()
	} else {
		pl.token, ok = reg.BySymbol("ETH")
	}
	if !ok {
		pl.refusal = "This payment link names a token that is not on the token list for " + profile.ChainID.Name() + "."
		return refused(pl)
	}
	if pl.amount, err = core.UnitsFromBigInt(parsed.Amount); err != nil {
		pl.refusal = paylinkAmountReply
		return refused(pl)
	}
	if !parsed.HasChain {
		pl.warnings = append(pl.warnings, paylinkChainAssumed)
	}
	if len(parsed.IgnoredFields) > 0 {
		pl.warnings = append(pl.warnings, paylinkFeeIgnored)
	}
	amtStr := pl.amount.FormatDecimals(pl.token.Decimals) + " " + pl.token.Symbol + " to " + recipient
	sentence := "pay " + amtStr
	if strings.TrimSpace(text[:start]) != "" || strings.TrimSpace(text[end:]) != "" {
		// Surrounding words carry the user's intent (e.g. "What does this link do?" or "Pay ..."):
		// describe the link as a noun phrase instead of injecting an imperative "pay" command (COV-06).
		sentence = "a payment link for " + amtStr
	}
	return text[:start] + sentence + text[end:], pl, nil
}

// paylinkRefusedWords stands in the screened turn for a payment link that was refused.
const paylinkRefusedWords = "a payment link"

func paylinkRefusal(err error) string {
	switch {
	case errors.Is(err, paylink.ErrMainnetLink):
		return paylinkMainnetReply
	case errors.Is(err, paylink.ErrFunction):
		return paylinkFunctionReply
	case errors.Is(err, paylink.ErrFraction), errors.Is(err, paylink.ErrZeroAmount), errors.Is(err, paylink.ErrNoAmount),
		errors.Is(err, paylink.ErrNumber), errors.Is(err, paylink.ErrAmountRange):
		return paylinkAmountReply
	case errors.Is(err, paylink.ErrUnknownKey):
		return paylinkFieldReply
	}
	return paylinkInvalidReply
}

// applyLinkWarnings adds the link's warning codes to a proposal that pays exactly what the
// link asks for.
func (s *toolScope) applyLinkWarnings(action *admittedPayment) {
	pl := s.link
	if pl == nil || pl.refusal != "" || action.Payment == nil {
		return
	}
	p := action.Payment
	if p.ChainID != pl.chain || p.Asset != pl.token.Symbol || p.Amount.Cmp(pl.amount) != 0 ||
		(pl.link.ENS == "" && p.To != pl.link.To) || (pl.link.ENS != "" && action.ENSName != pl.link.ENS) {
		return
	}
	action.Proposal.Warnings = append(action.Proposal.Warnings, pl.warnings...)
}

// reviewWarning returns the text and code of one member warning. A link or safety code
// gets its text, and any other warning is text with no code.
func reviewWarning(w string) (text, code string) {
	for _, texts := range []map[string]string{paylinkWarningText, safetyWarningText, ensWarningText, voiceWarningText, externalWarningText, pasteWarningText} {
		if t, ok := texts[w]; ok {
			return t, w
		}
	}
	return w, ""
}
