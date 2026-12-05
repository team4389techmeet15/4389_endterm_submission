package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/price"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

const (
	offerExternalPaymentToolName = "offer_external_payment"
	maxPaymentOffersPerTurn      = 2
	warnDocumentConflict         = "document_conflict"
)

var (
	// offerSpec declares no network egress. It stores an immutable payment handoff card only
	// after all Go security gates pass, and the card leads to a payment draft, so the policy
	// treats it as a draft: no offer in explain-only mode, once drafts are off for the turn,
	// in a turn the app starts on its own, or for a recipient other than the one the user
	// named (turn.Decide). It Confirms: nothing is drafted until the user confirms the exact
	// payment in the card's native dialog, so after a document or page entered the turn the
	// policy asks instead of refusing, and the offer stores the warning that dialog shows.
	offerSpec = turn.Spec{
		Reads:    turn.ReadsPrivate,
		Effect:   turn.EffectDraft,
		Egress:   turn.EgressNone,
		Confirms: true,
	}

	offerRecipientArg = `{"type":"string","pattern":"^\\[(?:(?:EXT_)?ADDR|CONTACT|PERSON|NAME)_[1-9][0-9]*\\]$","maxLength":64}`
	offerUnitArg      = `{"type":"string","pattern":"^[A-Za-z][A-Za-z0-9]{0,15}$","maxLength":16}`
	offerNoteArg      = `{"type":"string","maxLength":80}`

	externalHandleExtractRe = regexp.MustCompile(`\[(?:EXT_ADDR|AMT)_[1-9][0-9]*\]`)
	offerIDRe               = regexp.MustCompile(`^offer_[0-9a-f]{32}$`)

	errOfferNoIntent = deniedError{
		code:    "no_payment_intent",
		message: "The user did not ask to prepare a payment. Answer their question in words instead of offering a payment.",
	}
	errOfferUntrustedSource = deniedError{
		code:    "untrusted_source",
		message: "Addresses found through web search or model-opened links cannot be offered for payment. Ask the user to provide the recipient or URL directly.",
	}
	errOfferLimit = deniedError{
		code:    "offer_limit",
		message: "This turn already created the maximum number of payment offers.",
	}
	errOfferExplainOnly = deniedError{
		code:    "explain_only",
		message: "Explain-only mode is on for this conversation, so payment offers cannot be created.",
	}
	errOfferRecipientConflict = deniedError{
		code:    turn.CodeRecipientNotInRequest,
		message: "The user named a different recipient in this message. Do not switch recipients to an address from outside content.",
	}
)

// offerExternalPaymentTool returns the unified handoff tool for payments whose recipient
// and/or amount came from an attached document, user-typed webpage, saved note, or on-chain
// activity. Go validates every gate before creating a passive offer card; clicking the card
// opens a native OS confirmation dialog and runs simulation directly without a second LLM turn.
func (s *toolScope) offerExternalPaymentTool() turnTool {
	return turnTool{
		name:        offerExternalPaymentToolName,
		spec:        offerSpec,
		api:         s.api,
		description: "Offer a payment card for an external recipient or amount (document, note, activity, user URL); Go confirms natively.",
		schema: schema(
			`"to":`+offerRecipientArg+
				`,"amount":{"type":"string","maxLength":64}`+
				`,"asset":{"type":"string","maxLength":16}`+
				`,"unit":{"type":"string","maxLength":16}`+
				`,"note":`+offerNoteArg,
			`"to","amount","asset"`,
		),
		extract: s.extractOfferFields,
		execute: s.offerExternalPayment,
	}
}

// extractOfferFields describes an offer_external_payment call to the policy as a draft
// describes its transfer: the recipient, the amount and the asset, with their provenance.
func (s *toolScope) extractOfferFields(ctx context.Context, raw json.RawMessage) ([]turn.Field, error) {
	var req struct {
		To     string `json:"to"`
		Amount string `json:"amount"`
		Asset  string `json:"asset"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, nil
	}
	return []turn.Field{
		s.fieldForAccount(ctx, "to", turn.RoleRecipient, req.To),
		s.fieldForAmount("amount", req.Amount),
		s.fieldForAsset("asset", req.Asset),
	}, nil
}

// recordExternalHandles extracts every [EXT_ADDR_N] and [AMT_N] handle from text and records
// its provenance in SQLite so offer_external_payment can enforce its source whitelist across
// turns and restarts.
func (s *toolScope) recordExternalHandles(ctx context.Context, text, sourceKind, sourceRef, sourceLabel string) {
	if text == "" {
		return
	}
	matches := externalHandleExtractRe.FindAllString(text, -1)
	if len(matches) == 0 {
		return
	}
	s.recordExternalHandleList(ctx, matches, sourceKind, sourceRef, sourceLabel)
}

func (s *toolScope) recordExternalHandleList(ctx context.Context, handles []string, sourceKind, sourceRef, sourceLabel string) {
	if s == nil || s.api == nil || s.api.store == nil || s.convID == "" || len(handles) == 0 {
		return
	}
	seen := make(map[string]bool, len(handles))
	nowMs := s.api.clock().UnixMilli()
	var items []store.ExternalHandleSource
	for _, h := range handles {
		if seen[h] {
			continue
		}
		seen[h] = true
		// Only record external or calc_document/calc_note handles; never tag user-trusted handles.
		if s.privacy != nil {
			if e, ok := s.privacy.Entry(h); ok && e.TrustClass == vault.TrustTrusted {
				continue
			}
		}
		items = append(items, store.ExternalHandleSource{
			ConversationID: s.convID,
			Handle:         h,
			SourceKind:     sourceKind,
			SourceRef:      sourceRef,
			SourceLabel:    sourceLabel,
			CreatedAtMs:    nowMs,
		})
	}
	if len(items) == 0 {
		return
	}
	if err := s.api.store.SaveExternalHandleSources(ctx, items); err != nil {
		logCause("external handle sources", err)
	}
}

var paymentIntentKeywords = []string{
	"pay", "paying", "payment", "send", "sending", "transfer", "transferring",
	"donate", "donating", "donation", "refund", "refunding", "reimburse",
	"settle", "settling", "tip", "wire", "remit", "cover", "disburse", "clear the bill",
	"clear this bill", "payback", "pay back",
}

var affirmativeFollowUpRe = regexp.MustCompile(`^(?:yes|yeah|yep|yup|sure|ok|okay|please|go ahead|do it|proceed|confirm|sounds good|make it|prepare it|draft it|send it|pay it)\b`)

// hasPaymentIntent checks the user's own typed text (never model reasoning or outside text)
// for payment intent, or an affirmative follow-up when the immediately preceding assistant
// reply explicitly asked whether to prepare/make a payment.
func hasPaymentIntent(userText, priorAssistant string) bool {
	lower := strings.ToLower(strings.TrimSpace(userText))
	if lower == "" {
		return false
	}
	// Strip punctuation into spaces for word-boundary checks.
	words := strings.FieldsFunc(lower, func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'))
	})
	joined := " " + strings.Join(words, " ") + " "
	for _, kw := range paymentIntentKeywords {
		if strings.Contains(joined, " "+kw+" ") {
			return true
		}
	}
	if affirmativeFollowUpRe.MatchString(lower) && priorAssistant != "" {
		prev := strings.ToLower(priorAssistant)
		if strings.Contains(prev, "?") || strings.Contains(prev, "would you like") || strings.Contains(prev, "want me to") {
			for _, kw := range []string{"pay", "payment", "send", "transfer", "refund", "donate", "settle", "prepare"} {
				if strings.Contains(prev, kw) {
					return true
				}
			}
		}
	}
	return false
}

func isAllowedExternalSourceKind(kind string) bool {
	switch kind {
	case store.ExternalSourceDocument, store.ExternalSourceNote, store.ExternalSourceChainRead, store.ExternalSourceUserWeb:
		return true
	default:
		return false
	}
}

func formatSourceLabel(src store.ExternalHandleSource) string {
	label := strings.TrimSpace(src.SourceLabel)
	switch src.SourceKind {
	case store.ExternalSourceDocument:
		if label != "" {
			return "From " + label
		}
		return "From attached document"
	case store.ExternalSourceNote:
		return "From your saved note"
	case store.ExternalSourceUserWeb:
		if label != "" {
			return "From " + label
		}
		return "From user-provided webpage"
	case store.ExternalSourceChainRead:
		if label != "" {
			return "From " + label
		}
		return "From on-chain activity"
	default:
		return "From external source"
	}
}

// offerExternalPayment implements all 8 Go security gates before creating a passive,
// immutable PaymentOffer record in SQLite. It performs zero RPC calls and opens no dialog.
func (s *toolScope) offerExternalPayment(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var req struct {
		To     string `json:"to"`
		Amount string `json:"amount"`
		Asset  string `json:"asset"`
		Unit   string `json:"unit"`
		Note   string `json:"note"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	// Gate 1 & 2: explain-only, per-turn cap, privacy/store availability.
	if s.explainOnly {
		return nil, errOfferExplainOnly
	}
	if s.offersCreated >= maxPaymentOffersPerTurn {
		return nil, errOfferLimit
	}
	if s.privacy == nil || s.api == nil || s.api.store == nil {
		return nil, turn.RecoverableError{Code: "unavailable", Data: "Payment offers are not available in this turn."}
	}
	// Gate 3: user's own prompt must express payment intent.
	if !hasPaymentIntent(s.typedRaw, s.priorAssistantText) {
		return nil, errOfferNoIntent
	}

	env, err := s.paymentEnv(ctx)
	if err != nil {
		return nil, err
	}
	asset := strings.ToUpper(strings.TrimSpace(req.Asset))
	tok, ok := env.registry.BySymbol(asset)
	if !ok {
		return nil, turn.RecoverableError{
			Code: "unsupported_asset",
			Data: fmt.Sprintf("Asset %q is not registered on %s.", req.Asset, env.profile.ChainID.Name()),
		}
	}

	toHandle := strings.TrimSpace(req.To)
	var (
		recipientAddr     core.Address
		recipientLabel    string
		recipientSource   string
		recipientExternal bool
		docIDsToCheck     []string
	)

	// Gate 4 & 5: resolve recipient handle, check recipient conflicts, and enforce source whitelist.
	if extAddrHandleRe.MatchString(toHandle) {
		// Gate 5: if user explicitly named a trusted recipient (e.g. "Pay Alice"), refuse switching to an external address.
		if _, requestHasRecipient := s.recipientInRequest(""); requestHasRecipient {
			return nil, errOfferRecipientConflict
		}
		ref, ok := s.privacy.LookupExternalHandle(toHandle)
		if !ok {
			return nil, turn.RecoverableError{Code: "recipient_untrusted", Data: "That address handle is not in this conversation."}
		}
		entry, err := s.privacy.ResolveExternal(ref)
		if err != nil || entry.Kind != vault.KindAddress {
			return nil, turn.RecoverableError{Code: "recipient_untrusted", Data: "That handle is not an address."}
		}
		addr, err := entry.Address()
		if err != nil || addr.IsZero() {
			return nil, turn.RecoverableError{Code: "recipient_untrusted", Data: "That address is not valid."}
		}
		// Gate 4: strict source-origin whitelist from external_handle_sources.
		src, found, err := s.api.store.GetExternalHandleSource(ctx, s.convID, toHandle)
		if err != nil {
			return nil, err
		}
		if !found || !isAllowedExternalSourceKind(src.SourceKind) {
			return nil, errOfferUntrustedSource
		}
		recipientAddr = addr
		recipientSource = formatSourceLabel(src)
		recipientExternal = true
		if src.SourceKind == store.ExternalSourceDocument && src.SourceRef != "" {
			docIDsToCheck = append(docIDsToCheck, src.SourceRef)
		}
	} else {
		// Trusted recipient ([CONTACT_N], [ADDR_N], [PERSON_N] bound to contact, [NAME_N]).
		if inReq, reqHas := s.recipientInRequest(toHandle); reqHas && !inReq {
			return nil, errOfferRecipientConflict
		}
		resolvedHandle := toHandle
		if b, ok := s.aliasBindings[resolvedHandle]; ok && !b.Contact.IsZero() {
			entry, err := s.privacy.ResolveTrusted(b.Contact)
			if err != nil {
				return nil, turn.RecoverableError{Code: "recipient_untrusted", Data: "That contact could not be resolved."}
			}
			resolvedHandle = entry.Handle
		}
		if vault.IsNameHandle(resolvedHandle) {
			addrHandle, rec, err := s.resolveNameRecipient(ctx, resolvedHandle, env.profile)
			if err != nil {
				return nil, err
			}
			resolvedHandle = addrHandle
			recipientLabel = rec.name
			recipientSource = "ENS name " + rec.name
		}
		rec, err := s.resolver().ResolvePaymentRecipient(ctx, resolvedHandle)
		if err != nil {
			return nil, mapRecipientResolveError(err)
		}
		recipientAddr = rec.Address
		toHandle = resolvedHandle
		if recipientLabel == "" {
			recipientLabel = rec.DisplayLabel
		}
		if recipientSource == "" {
			if rec.ContactID != "" {
				recipientSource = "Saved contact"
			} else if s.privacy.HasExternalAddress(rec.Address) {
				recipientSource = "From external source"
				recipientExternal = true
			} else {
				recipientSource = "Address you typed"
			}
		}
	}

	// Gate 6: excluded token/system contracts + lookalike contact/counterparty checks.
	if slices.Contains(env.registry.VaultExclusionAddresses(), recipientAddr) {
		return nil, turn.RecoverableError{
			Code: "recipient_excluded",
			Data: "This address is a token or system contract and cannot receive a payment.",
		}
	}
	if _, isLookalike, err := s.api.lookalikeContact(ctx, recipientAddr); err != nil {
		return nil, err
	} else if isLookalike {
		return nil, turn.RecoverableError{
			Code:             "recipient_lookalike",
			DisableProposals: true,
			Data:             "This address closely resembles a saved contact but differs. Verify the full address before paying.",
		}
	}
	for _, cp := range append(append([]core.Address(nil), env.knownCounterparties...), s.counterparties...) {
		if cp != recipientAddr && vault.IsLookalikeAddress(recipientAddr, cp) {
			return nil, turn.RecoverableError{
				Code:             "recipient_lookalike",
				DisableProposals: true,
				Data:             "This address closely resembles a previous counterparty but differs. Verify the full address before paying.",
			}
		}
	}

	// Gate 7: resolve and ground amount + currency/asset integrity.
	rawAmount := strings.TrimSpace(req.Amount)
	unit := callUnit(req.Unit, tok.Symbol)
	var (
		amountDecimal string
		amountHandle  string
		amountSource  string
		exprLineage   string
	)
	if vault.AmountHandleFullRe.MatchString(rawAmount) {
		resolved, err := s.resolver().ResolveAmount(ctx, rawAmount, "", 0, false)
		if err != nil {
			return nil, failAmountUnknown
		}
		// Verify provenance for non-trusted handles.
		if resolved.TrustClass == vault.TrustExternal || (resolved.TrustClass == vault.TrustDerived && (resolved.Meta.Origin == "calc_document" || resolved.Meta.Origin == "calc_note")) {
			src, found, sErr := s.api.store.GetExternalHandleSource(ctx, s.convID, rawAmount)
			if sErr != nil {
				return nil, sErr
			}
			if found {
				if !isAllowedExternalSourceKind(src.SourceKind) {
					return nil, errOfferUntrustedSource
				}
				amountSource = formatSourceLabel(src)
				if src.SourceKind == store.ExternalSourceDocument && src.SourceRef != "" && !slices.Contains(docIDsToCheck, src.SourceRef) {
					docIDsToCheck = append(docIDsToCheck, src.SourceRef)
				}
			} else {
				switch resolved.Meta.Origin {
				case "document", "calc_document":
					amountSource = "From attached document"
				case "note", "calc_note":
					amountSource = "From your saved note"
				case "chain_read":
					amountSource = "From on-chain activity"
				default:
					return nil, errOfferUntrustedSource
				}
			}
		} else if resolved.TrustClass == vault.TrustDerived {
			amountSource = "Calculated amount"
		} else {
			amountSource = "Amount you typed"
		}
		// Enforce currency/asset match (prevent USD -> ETH without unit="USD", or USDC -> ETH).
		embeddedAsset := strings.ToUpper(strings.TrimSpace(resolved.Asset))
		if embeddedAsset != "" && embeddedAsset != "AMT" {
			if embeddedAsset == "USD" {
				if unit == "USD" && tok.Symbol == usdFeedAsset {
					// Valid USD-denominated ETH payment (converted on confirmation).
				} else if pegged(tok.Symbol, "USD") {
					// Valid USD-denominated stablecoin payment (e.g. USDC).
					unit = tok.Symbol
				} else {
					return nil, failCurrencyUnit.with(map[string][]string{"units": {"USD"}})
				}
			} else if !strings.EqualFold(embeddedAsset, tok.Symbol) {
				return nil, failReferenceAsset.with(map[string]string{"asset": embeddedAsset})
			}
		}
		// Validate positive precision.
		checkDecimals := tok.Decimals
		if unit == "USD" && tok.Symbol == usdFeedAsset {
			checkDecimals = 2
		}
		units, uErr := parsePositiveUnits(resolved.Decimal, checkDecimals)
		if uErr != nil || units.IsZero() {
			return nil, errInvalidAmount
		}
		amountDecimal = resolved.Decimal
		amountHandle = rawAmount
		if resolved.TrustClass == vault.TrustDerived && strings.TrimSpace(resolved.Meta.Expr) != "" {
			exprLineage = resolved.Meta.Expr
		}
	} else {
		// Plain decimal string.
		checkDecimals := tok.Decimals
		if unit == "USD" && tok.Symbol == usdFeedAsset {
			checkDecimals = 2
		}
		units, uErr := parsePositiveUnits(rawAmount, checkDecimals)
		if uErr != nil || units.IsZero() {
			return nil, errInvalidAmount
		}
		if s.out.amountsMasked() {
			// In strict/hosted mode, plain digits are ONLY accepted if grounded in a user-typed
			// amount OR verbatim in a user-typed webpage stored in this conversation.
			if h, ok := s.matchTypedVaultDecimal(rawAmount); ok {
				amountHandle = h
				amountSource = "Amount you typed"
			} else if pageURL, ok := s.findNumberInUserWebPages(ctx, rawAmount); ok {
				if pageURL != "" {
					amountSource = "From " + pageURL
				} else {
					amountSource = "From user-provided webpage"
				}
			} else {
				return nil, failAmountNotTyped
			}
		} else {
			amountDecimal = rawAmount
			if recipientExternal {
				amountSource = recipientSource
			} else {
				amountSource = "From conversation"
			}
		}
		if amountDecimal == "" {
			amountDecimal = rawAmount
		}
	}

	// Gate 8: surface any unresolved OCR/text-layer conflicts from referenced documents.
	var warnings []string
	if recipientExternal {
		warnings = append(warnings, warnExternalRecipient)
	}
	docConflict := false
	for _, docID := range docIDsToCheck {
		d, dErr := s.api.loadDocument(docID)
		if dErr != nil {
			continue
		}
		for _, line := range unreadValues(d) {
			warnings = append(warnings, "Document conflict ("+d.Name+"): "+line)
			docConflict = true
		}
	}
	// The policy let this offer run after outside text entered the turn only because the
	// card's native dialog confirms it (offerSpec.Confirms): that dialog shows the warning.
	if warning, ok := turn.UntrustedApproval(ctx); ok {
		warnings = append(warnings, strings.TrimSpace(warning))
	}

	offerID, err := newOpaqueID("offer_")
	if err != nil {
		return nil, err
	}
	nowMs := s.api.clock().UnixMilli()
	note := strings.Join(strings.Fields(strings.TrimSpace(req.Note)), " ")
	if len(note) > 80 {
		note = note[:80]
	}
	offer := store.PaymentOffer{
		ID:                offerID,
		ConversationID:    s.convID,
		TurnID:            s.turnID,
		ChainID:           uint64(env.profile.ChainID),
		RecipientAddress:  recipientAddr.Checksum(),
		RecipientHandle:   toHandle,
		RecipientLabel:    recipientLabel,
		RecipientSource:   recipientSource,
		RecipientExternal: recipientExternal,
		AmountDecimal:     amountDecimal,
		AmountHandle:      amountHandle,
		AmountSource:      amountSource,
		Asset:             tok.Symbol,
		Unit:              unit,
		Expr:              exprLineage,
		SourceNote:        note,
		Warnings:          warnings,
		Status:            store.PaymentOfferPending,
		CreatedAtMs:       nowMs,
		UpdatedAtMs:       nowMs,
	}
	if err := s.api.store.CreatePaymentOffer(ctx, offer); err != nil {
		return nil, err
	}
	s.offersCreated++

	// Return ONLY opaque status and closed warning codes to the model (zero raw values).
	var modelWarnings []string
	if recipientExternal {
		modelWarnings = append(modelWarnings, warnExternalRecipient)
	}
	if docConflict {
		modelWarnings = append(modelWarnings, warnDocumentConflict)
	}
	return json.Marshal(struct {
		Status   string   `json:"status"`
		OfferID  string   `json:"offer_id"`
		Warnings []string `json:"warnings,omitempty"`
		Note     string   `json:"note"`
	}{
		Status:   "offered",
		OfferID:  offerID,
		Warnings: modelWarnings,
		Note:     "Shown to the user as a payment offer card. The user must click and confirm in a native dialog before any simulation or draft runs.",
	})
}

// findNumberInUserWebPages reports whether rawAmount appears verbatim in a stored webpage
// whose SourceRef is a user-typed [URL_N] handle (TrustTrusted).
func (s *toolScope) findNumberInUserWebPages(ctx context.Context, rawAmount string) (string, bool) {
	if s.api == nil || s.api.store == nil || s.privacy == nil {
		return "", false
	}
	pages, err := s.api.store.ListWebPages(ctx, s.convID)
	if err != nil {
		return "", false
	}
	needle := strings.TrimSpace(rawAmount)
	for _, info := range pages {
		if info.Kind != store.WebPageFetched {
			continue
		}
		p, pErr := s.api.store.GetWebPage(ctx, s.convID, info.N)
		if pErr != nil || p.SourceRef == "" {
			continue
		}
		e, ok := s.privacy.Entry(p.SourceRef)
		if !ok || e.Kind != vault.KindURL || e.TrustClass != vault.TrustTrusted {
			continue
		}
		if containsExactNumberToken(p.BlocksJSON, needle) || containsExactNumberToken(p.Title, needle) {
			return e.CanonicalValue, true
		}
	}
	return "", false
}

func containsExactNumberToken(haystack, needle string) bool {
	if needle == "" || haystack == "" {
		return false
	}
	idx := 0
	for {
		pos := strings.Index(haystack[idx:], needle)
		if pos < 0 {
			return false
		}
		start := idx + pos
		end := start + len(needle)
		leftOK := start == 0 || !isNumTokenChar(haystack[start-1])
		rightOK := end == len(haystack) || !isNumTokenChar(haystack[end])
		if leftOK && rightOK {
			return true
		}
		idx = start + 1
	}
}

func isNumTokenChar(b byte) bool {
	return (b >= '0' && b <= '9') || b == '.'
}

// paymentOfferView converts a stored PaymentOffer into the frontend view model.
func paymentOfferView(o store.PaymentOffer) PaymentOfferView {
	return PaymentOfferView{
		ID:                o.ID,
		ConversationID:    o.ConversationID,
		TurnID:            o.TurnID,
		MessageID:         o.MessageID,
		ChainID:           o.ChainID,
		ChainName:         core.ChainID(o.ChainID).Name(),
		RecipientAddress:  o.RecipientAddress,
		RecipientHandle:   o.RecipientHandle,
		RecipientLabel:    o.RecipientLabel,
		RecipientSource:   o.RecipientSource,
		RecipientExternal: o.RecipientExternal,
		Amount:            o.AmountDecimal,
		AmountSource:      o.AmountSource,
		Asset:             o.Asset,
		Unit:              o.Unit,
		Expr:              o.Expr,
		SourceNote:        o.SourceNote,
		Warnings:          o.Warnings,
		Status:            o.Status,
		DraftID:           o.DraftID,
		CreatedAtMs:       o.CreatedAtMs,
	}
}

// ConfirmPaymentOffer confirms an immutable PaymentOffer in a native OS dialog, promotes any
// external address handle with a UIPromotion audit entry, and directly simulates and saves a
// standard PaymentDraft without running a second LLM turn.
func (a *API) ConfirmPaymentOffer(ctx context.Context, req ConfirmPaymentOfferRequest) (ConfirmPaymentOfferResponse, error) {
	if err := a.requireStore(); err != nil {
		return ConfirmPaymentOfferResponse{}, err
	}
	if err := a.requirePrompter(); err != nil {
		return ConfirmPaymentOfferResponse{}, err
	}
	offerID := strings.TrimSpace(req.OfferID)
	convID := strings.TrimSpace(req.ConversationID)
	if !offerIDRe.MatchString(offerID) || convID == "" {
		return ConfirmPaymentOfferResponse{}, NewError("invalid_params", "conversationId and a valid offerId are required")
	}

	a.offerMu.Lock()
	defer a.offerMu.Unlock()

	offer, err := a.store.GetPaymentOffer(ctx, offerID)
	if errors.Is(err, store.ErrNotFound) || offer.ConversationID != convID {
		return ConfirmPaymentOfferResponse{}, NewError("not_found", "Payment offer not found.")
	}
	if err != nil {
		return ConfirmPaymentOfferResponse{}, err
	}
	if offer.Status != store.PaymentOfferPending {
		return ConfirmPaymentOfferResponse{}, NewError("offer_closed", "This payment offer was already used or dismissed.")
	}

	recipientAddr, err := core.ParseAddress(offer.RecipientAddress)
	if err != nil || recipientAddr.IsZero() {
		return ConfirmPaymentOfferResponse{}, NewError("invalid_params", "Stored offer recipient is invalid.")
	}
	mode, err := a.conversationMode(ctx, convID)
	if err != nil {
		return ConfirmPaymentOfferResponse{}, err
	}
	seq, err := a.store.LatestTurnSeq(ctx, convID)
	if err != nil {
		return ConfirmPaymentOfferResponse{}, err
	}

	// Verify active wallet, network match, excluded contract, and lookalikes before prompting.
	var env paymentEnv
	err = a.vaults.with(convID, func() (*thread.Coordinator, error) {
		return a.openCoordinator(ctx, convID, nil, nil, false, userScreen{mode: mode})
	}, func(coord *thread.Coordinator) error {
		var lErr error
		env, lErr = a.loadPaymentEnv(ctx, coord)
		return lErr
	})
	if err != nil {
		return ConfirmPaymentOfferResponse{}, err
	}
	if uint64(env.profile.ChainID) != offer.ChainID {
		return ConfirmPaymentOfferResponse{}, NewError("network_changed", "The active network changed since this offer was created. Switch back to "+core.ChainID(offer.ChainID).Name()+" or ask again.")
	}
	tok, ok := env.registry.BySymbol(offer.Asset)
	if !ok {
		return ConfirmPaymentOfferResponse{}, NewError("unsupported_asset", "This asset is no longer available on the active network.")
	}
	if slices.Contains(env.registry.VaultExclusionAddresses(), recipientAddr) {
		return ConfirmPaymentOfferResponse{}, NewError("recipient_excluded", "This address is a token or system contract and cannot receive a payment.")
	}
	if _, found, lErr := a.lookalikeContact(ctx, recipientAddr); lErr != nil {
		return ConfirmPaymentOfferResponse{}, lErr
	} else if found {
		return ConfirmPaymentOfferResponse{}, NewError("recipient_lookalike", "This address closely resembles a saved contact but differs, so it was not used. Check the full address.")
	}
	for _, cp := range env.knownCounterparties {
		if cp != recipientAddr && vault.IsLookalikeAddress(recipientAddr, cp) {
			return ConfirmPaymentOfferResponse{}, NewError("recipient_lookalike", "This address closely resembles a previous counterparty but differs. Verify the full address before paying.")
		}
	}

	// Build native OS confirmation dialog strictly from Go's immutable stored values.
	amountDisplay := offer.AmountDecimal + " " + offer.Asset
	if offer.Unit == "USD" && offer.Asset == usdFeedAsset {
		amountDisplay = "$" + offer.AmountDecimal + " USD in " + offer.Asset
	}
	recipientDisplay := recipientAddr.Checksum()
	if offer.RecipientLabel != "" {
		recipientDisplay = offer.RecipientLabel + " (" + recipientAddr.Checksum() + ")"
	}
	var detailParts []string
	detailParts = append(detailParts, "Recipient: "+offer.RecipientSource+".")
	if offer.AmountSource != "" && offer.AmountSource != offer.RecipientSource {
		detailParts = append(detailParts, "Amount: "+offer.AmountSource+".")
	}
	if offer.Expr != "" {
		detailParts = append(detailParts, "Calculation: "+offer.Expr+".")
	}
	for _, w := range offer.Warnings {
		if w == warnExternalRecipient {
			continue
		}
		detailParts = append(detailParts, w)
	}
	if offer.RecipientExternal {
		detailParts = append(detailParts, "This recipient is not a saved contact. Check every character against a source you trust before continuing.")
	}
	confirmed, err := a.prompter.Confirm(ctx, ConfirmRequest{
		Title:        "Prepare payment from outside source?",
		Message:      fmt.Sprintf("Prepare %s to %s on %s?", amountDisplay, recipientDisplay, env.profile.ChainID.Name()),
		Detail:       strings.Join(detailParts, " "),
		ConfirmLabel: "Continue",
		CancelLabel:  "Cancel",
	})
	if err != nil {
		return ConfirmPaymentOfferResponse{}, NewError("prompt_failed", "native confirmation failed")
	}
	if !confirmed {
		return ConfirmPaymentOfferResponse{}, NewError("canceled", "Payment offer was not confirmed. No payment was prepared.")
	}

	// Promote external address (if needed), build admittedPayment, simulate directly, and save draft.
	draftID, err := newOpaqueID("draft_")
	if err != nil {
		return ConfirmPaymentOfferResponse{}, err
	}
	var (
		simErr       error
		createdRef   string
		createdCalls []admittedPayment
	)
	err = a.vaults.with(convID, func() (*thread.Coordinator, error) {
		return a.openCoordinator(ctx, convID, nil, nil, false, userScreen{mode: mode})
	}, func(coord *thread.Coordinator) error {
		recipientHandle := offer.RecipientHandle
		var contactID string
		if offer.RecipientExternal && extAddrHandleRe.MatchString(offer.RecipientHandle) {
			if ref, ok := coord.LookupExternalHandle(offer.RecipientHandle); ok {
				trusted, pErr := coord.PromoteExternal(ctx, ref, vault.UIPromotion{
					Reason:     "user confirmed external payment offer " + offer.ID + " in native dialog",
					TargetKind: vault.KindAddress,
					TurnSeq:    seq,
				})
				if pErr != nil {
					return pErr
				}
				recipientHandle = trusted.Handle()
			}
		} else if ref, ok := coord.LookupTrustedHandle(recipientHandle); ok {
			if entry, rErr := coord.ResolveTrusted(ref); rErr == nil {
				contactID = entry.ContactID
			}
		}

		// Compute transfer units (including USD -> ETH conversion via pinned oracle when unit == "USD").
		var (
			amountUnits core.Units
			conv        *usdConversion
		)
		tmpScope := &toolScope{api: a, privacy: coord, rpcProfile: env.profile, convID: convID, seq: seq}
		if offer.Unit == "USD" && tok.Symbol == usdFeedAsset {
			usdUnits, pErr := parsePositiveUnits(offer.AmountDecimal, tok.Decimals)
			if pErr != nil || usdUnits.IsZero() {
				return NewError("invalid_params", "Offer amount is invalid.")
			}
			q, qErr := tmpScope.usdQuote(env.profile)(ctx)
			if qErr != nil {
				return NewError("price_unavailable", "The ETH/USD price feed is unavailable right now.")
			}
			wei, wErr := price.USDToWei(usdUnits.BigInt(), tok.Decimals, q)
			if wErr != nil {
				return NewError("invalid_params", "Offer USD amount could not be converted to ETH.")
			}
			ethUnits, uErr := core.UnitsFromBigInt(wei)
			if uErr != nil || ethUnits.IsZero() {
				return NewError("invalid_params", "Offer amount is invalid.")
			}
			amountUnits = ethUnits
			conv = newUSDConversion(usdUnits.FormatDecimals(tok.Decimals), q)
		} else {
			u, pErr := parsePositiveUnits(offer.AmountDecimal, tok.Decimals)
			if pErr != nil || u.IsZero() {
				return NewError("invalid_params", "Offer amount is invalid.")
			}
			amountUnits = u
		}

		payment := chain.Payment{
			ChainID:  env.profile.ChainID,
			From:     env.sender,
			To:       recipientAddr,
			Asset:    tok.Symbol,
			Token:    tok.Address,
			Amount:   amountUnits,
			Decimals: tok.Decimals,
		}
		var warnings []string
		if offer.Expr != "" {
			warnings = append(warnings, "Calculated amount: "+offer.Expr+".")
		}
		if offer.RecipientExternal {
			warnings = append(warnings, warnExternalRecipient)
		}
		for _, w := range offer.Warnings {
			if w != warnExternalRecipient && !slices.Contains(warnings, w) {
				warnings = append(warnings, w)
			}
		}
		call := admittedPayment{
			Proposal: paymentProposal{
				ID:        draftID,
				Kind:      "admit",
				Mode:      "send",
				Tier:      "reviewed",
				Asset:     tok.Symbol,
				Amount:    amountUnits.FormatDecimals(tok.Decimals),
				Recipient: recipientAddr.Checksum(),
				Name:      offer.RecipientLabel,
				Warnings:  warnings,
			},
			Payment:      &payment,
			Recipient:    recipientHandle,
			ContactID:    contactID,
			ProfileID:    env.profile.ID,
			ProfileAt:    env.profile.UpdatedAtMs,
			AmountHandle: offer.AmountHandle,
		}
		if conv != nil {
			if cErr := tmpScope.applyConversion(ctx, &call, offer.AmountHandle, conv, true); cErr != nil {
				return cErr
			}
		}
		calls := []admittedPayment{call}
		snapshot, eErr := encodeDraftCalls(calls)
		if eErr != nil {
			return eErr
		}
		d := loadedDraft{
			Draft: store.Draft{
				ID:             draftID,
				ConversationID: convID,
				TurnID:         offer.TurnID,
				Snapshot:       snapshot,
				Evidence:       sha256.Sum256(snapshot),
			},
			Calls: calls,
		}
		member, mErr := a.callMember(ctx, env.profile, coord, env, d, 0)
		if mErr != nil {
			simErr = mErr
			return nil
		}
		chainCoord, done, cErr := a.paymentChain(ctx, env.profile)
		if cErr != nil {
			simErr = cErr
			return nil
		}
		defer done()
		review, rErr := chainCoord.Simulate(ctx, []execution.Member{member}, core.Units{}, a.clock())
		if rErr != nil {
			simErr = rErr
			return nil
		}

		// Simulation passed: open a clean, untainted Go-owned turn (zero LLM calls) so the
		// saved draft satisfies Verity's SQLite invariant (state='proposed', tainted=0) and
		// replay history stays 100% handle-screened.
		confirmTurnID, tErr := newOpaqueID("turn_")
		if tErr != nil {
			return tErr
		}
		nowMs := a.clock().UnixMilli()
		screenedAmt := offer.AmountHandle
		if screenedAmt == "" {
			screenedAmt = offer.AmountDecimal
		}
		screenedConfirm := fmt.Sprintf("Confirmed payment offer: %s %s to %s on %s.", screenedAmt, tok.Symbol, recipientHandle, env.profile.ChainID.Name())
		if _, _, stErr := a.store.StartTurn(ctx, store.TurnStart{
			ConversationID: convID,
			User: store.Message{
				Role:        store.RoleUser,
				TurnID:      confirmTurnID,
				Text:        fmt.Sprintf("Confirmed payment offer: %s to %s on %s.", amountDisplay, recipientDisplay, env.profile.ChainID.Name()),
				Status:      store.StatusComplete,
				CreatedAtMs: nowMs,
				UpdatedAtMs: nowMs,
			},
			Assistant: store.Message{
				Role:        store.RoleAssistant,
				TurnID:      confirmTurnID,
				Status:      store.StatusStreaming,
				CreatedAtMs: nowMs,
				UpdatedAtMs: nowMs,
			},
			Turn: &store.NewTurn{
				ConfigHash:       "offer_confirm",
				ScreenedUserText: screenedConfirm,
				Environment:      "[Environment]\nsource: confirmed_payment_offer",
			},
		}); stErr != nil {
			return stErr
		}
		if err := a.store.MarkPaymentOfferConfirmed(ctx, offer.ID, draftID, nowMs); err != nil {
			_ = a.store.FinishTurn(ctx, store.TurnFinish{TurnID: confirmTurnID, Status: store.StatusError, State: store.TurnFailed, NowMs: nowMs})
			if errors.Is(err, store.ErrNotFound) {
				return NewError("offer_closed", "This payment offer was already used or dismissed.")
			}
			return err
		}
		refNum, sErr := a.store.SaveDraft(ctx, draftID, confirmTurnID, snapshot, nowMs)
		if sErr != nil {
			_ = a.store.FinishTurn(ctx, store.TurnFinish{TurnID: confirmTurnID, Status: store.StatusError, State: store.TurnFailed, NowMs: nowMs})
			return sErr
		}
		if rSaveErr := a.executionStore.SaveExecutionReview(ctx, review); rSaveErr != nil {
			logCause("offer draft review", rSaveErr)
		}
		ref := draftRef(refNum)
		replyText := fmt.Sprintf("Prepared payment review %s for %s %s to %s on %s. Review and approve it in your wallet.", ref, amountUnits.FormatDecimals(tok.Decimals), tok.Symbol, recipientHandle, env.profile.ChainID.Name())
		if newResultBuilder(mode, nil, seq).amountsMasked() && offer.AmountHandle != "" {
			replyText = fmt.Sprintf("Prepared payment review %s for %s %s to %s on %s. Review and approve it in your wallet.", ref, offer.AmountHandle, tok.Symbol, recipientHandle, env.profile.ChainID.Name())
		}
		if fErr := a.store.FinishTurn(ctx, store.TurnFinish{
			TurnID:  confirmTurnID,
			Text:    replyText,
			Status:  store.StatusComplete,
			State:   store.TurnProposed,
			Tainted: false,
			NowMs:   nowMs,
		}); fErr != nil {
			return fErr
		}
		createdRef = ref
		createdCalls = calls
		offer.Status = store.PaymentOfferConfirmed
		offer.DraftID = draftID
		offer.UpdatedAtMs = nowMs
		return nil
	})
	if err != nil {
		return ConfirmPaymentOfferResponse{}, err
	}
	if simErr != nil {
		return ConfirmPaymentOfferResponse{}, paymentError(simErr)
	}
	// Record EventDraftCreated outside a.vaults.with so writeEvent can acquire the vault lock cleanly.
	a.recordEvent(ctx, appEvent{
		conversationID: convID,
		subject:        eventSubject(draftID, ""),
		facts:          eventFacts{kind: store.EventDraftCreated, drafts: []eventDraft{{ref: createdRef, calls: createdCalls}}},
	})
	view := paymentOfferView(offer)
	if a.notifier != nil {
		a.notifier.Notify(Notice{Kind: "payment_offer.updated", Payload: PaymentOfferUpdatedNotice{Offer: view}})
	}
	return ConfirmPaymentOfferResponse{
		Offer:   view,
		DraftID: draftID,
	}, nil
}

// DismissPaymentOffer marks a pending payment offer as dismissed so it can no longer be used.
func (a *API) DismissPaymentOffer(ctx context.Context, req DismissPaymentOfferRequest) (DismissPaymentOfferResponse, error) {
	if err := a.requireStore(); err != nil {
		return DismissPaymentOfferResponse{}, err
	}
	offerID := strings.TrimSpace(req.OfferID)
	convID := strings.TrimSpace(req.ConversationID)
	if !offerIDRe.MatchString(offerID) || convID == "" {
		return DismissPaymentOfferResponse{}, NewError("invalid_params", "conversationId and a valid offerId are required")
	}
	a.offerMu.Lock()
	defer a.offerMu.Unlock()
	offer, err := a.store.GetPaymentOffer(ctx, offerID)
	if errors.Is(err, store.ErrNotFound) || offer.ConversationID != convID {
		return DismissPaymentOfferResponse{}, NewError("not_found", "Payment offer not found.")
	}
	if err != nil {
		return DismissPaymentOfferResponse{}, err
	}
	nowMs := a.clock().UnixMilli()
	if err := a.store.MarkPaymentOfferDismissed(ctx, offer.ID, nowMs); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return DismissPaymentOfferResponse{}, NewError("offer_closed", "This payment offer was already used or dismissed.")
		}
		return DismissPaymentOfferResponse{}, err
	}
	offer.Status = store.PaymentOfferDismissed
	offer.UpdatedAtMs = nowMs
	view := paymentOfferView(offer)
	if a.notifier != nil {
		a.notifier.Notify(Notice{Kind: "payment_offer.updated", Payload: PaymentOfferUpdatedNotice{Offer: view}})
	}
	return DismissPaymentOfferResponse{Offer: view}, nil
}
