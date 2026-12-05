package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/quote"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/execution"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/record"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// The tools that explain and prepare payments (spec 6.4, 11.1). A simulate tool runs the
// preflight and simulation of a draft and writes nothing. A draft tool runs the same checks
// and, only when they pass, saves the draft and its review. Neither signs or sends.
const (
	simulateTransferTool = "simulate_transfer"
	draftTransferTool    = "draft_transfer"
	simulateSwapTool     = "simulate_swap"
	draftSwapTool        = "draft_swap"
	discardDraftTool     = "discard_draft"
)

// The argument schemas of the payment tools, the same bytes in every privacy mode.
const (
	transfersArgument = `{"type":"array","minItems":1,"maxItems":10,"items":{"type":"object","properties":{` +
		`"recipient":` + accountArgument + `,"amount":` + amountArgument + `,"asset":` + symbolArgument + `,"unit":` + symbolArgument +
		`},"required":["recipient","amount","asset"],"additionalProperties":false}}`
	draftRefArgument = `{"type":"string","pattern":"^D[1-9][0-9]{0,5}$","maxLength":7}`
)

var (
	transferSchema = schema(`"transfers":`+transfersArgument, `"transfers"`)
	swapSchema     = schema(`"sell_asset":`+symbolArgument+`,"buy_asset":`+symbolArgument+`,"amount":`+amountArgument+`,"receive":`+amountArgument+`,"unit":`+symbolArgument, `"sell_asset","buy_asset"`)
	discardSchema  = schema(`"draft":`+draftRefArgument, `"draft"`)
)

const (
	transferWords = "Each transfer copies the recipient handle ([CONTACT_N], [ADDR_N] or [NAME_N]), the amount and the asset. An amount is a decimal or an AMT reference. If the user gave an amount in another unit than the asset, such as a currency, pass that unit as unit. "
	swapWords     = "A swap trades ETH and a listed token, one for the other, on the active network's Uniswap V2 router; it cannot swap on another chain, such as a bridge's destination, so say that instead. The amount is of the sold asset, as a decimal or an AMT reference; if the user gave it in another unit, pass that unit as unit. To receive at least an amount of the bought asset, pass that amount as receive instead of amount; the app sells enough to get at least that much at the current price. "
	resultWords   = "The result lists the calls the wallet would sign, the balance changes, the maximum network fee and warning codes."
)

// paymentTools are the payment tools of a turn whose wallet is set; the swap tools only on a
// network with a swap router.
func (s *toolScope) paymentTools(swaps bool) turn.Catalog {
	tools := turn.Catalog{
		turnTool{
			name: simulateTransferTool, spec: readSpec, api: s.api,
			description: "Dry-run draft_transfer (1 to 10 transfers) without saving; uses the same arguments.",
			schema:      transferSchema, execute: s.simulateTransfer,
		},
		turnTool{
			name: draftTransferTool, spec: draftSpec, api: s.api, savesDraft: true,
			description: "Simulate and save 1 to 10 transfers as one draft for user approval (draft is its reference). " + transferWords + resultWords,
			schema:      transferSchema, extract: s.extractTransferFields, execute: s.draftTransfer,
		},
	}
	if swaps {
		tools = append(tools,
			turnTool{
				name: simulateSwapTool, spec: readSpec, api: s.api,
				description: "Dry-run draft_swap without saving; uses the same arguments.",
				schema:      swapSchema, execute: s.simulateSwap,
			},
			turnTool{
				name: draftSwapTool, spec: draftSpec, api: s.api, savesDraft: true,
				description: "Simulate and save one swap draft for user approval (draft is its reference). " + swapWords + resultWords,
				schema:      swapSchema, extract: s.extractSwapFields, execute: s.draftSwap,
			})
	}
	return append(tools, turnTool{
		name: discardDraftTool, spec: draftSpec, api: s.api,
		description: "Discard one open draft of this conversation by its reference, such as D2. To change a draft, discard it and make a new one.",
		schema:      discardSchema, extract: s.extractDiscardDraftFields, execResult: s.discardDraftResult,
	})
}

type transferArgs struct {
	Transfers []struct {
		Recipient string `json:"recipient"`
		Amount    string `json:"amount"`
		Asset     string `json:"asset"`
		Unit      string `json:"unit"`
	} `json:"transfers"`
}

type swapArgs struct {
	SellAsset string `json:"sell_asset"`
	BuyAsset  string `json:"buy_asset"`
	Amount    string `json:"amount"`
	// Receive is the least amount of BuyAsset the user wants, given instead of Amount.
	Receive string `json:"receive"`
	Unit    string `json:"unit"`
}

func (s *toolScope) simulateTransfer(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	return s.transfers(ctx, args, false)
}

func (s *toolScope) draftTransfer(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	return s.transfers(ctx, args, true)
}

func (s *toolScope) simulateSwap(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	return s.swap(ctx, args, false)
}

func (s *toolScope) draftSwap(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	return s.swap(ctx, args, true)
}

// transfers resolves the ordered transfers of a call with the recipient and amount rules,
// then simulates them as one draft, which save keeps.
func (s *toolScope) transfers(ctx context.Context, args json.RawMessage, save bool) (json.RawMessage, error) {
	if err := s.pasteConflict(); save && err != nil {
		return nil, err
	}
	var req transferArgs
	if err := json.Unmarshal(args, &req); err != nil {
		return nil, err
	}
	// The probe key names the network and wallet, so the environment loads first.
	env, err := s.paymentEnv(ctx)
	if err != nil {
		return nil, err
	}
	legs := make([]string, len(req.Transfers))
	for i, t := range req.Transfers {
		asset := strings.ToUpper(strings.TrimSpace(t.Asset))
		legs[i] = s.out.probeKey(env, "transfer", t.Recipient, t.Amount, asset, t.Unit)
		if err := s.out.chargeProbeOnce(ctx, s.api.store, legs[i], t.Amount, asset, t.Unit); err != nil {
			return nil, atTransfer(i, len(req.Transfers), err)
		}
	}
	if err := s.out.chargeBatch(ctx, s.api.store, legs); err != nil {
		return nil, err
	}
	calls := make([]admittedPayment, 0, len(req.Transfers))
	quote := s.usdQuote(env.profile)
	for i, t := range req.Transfers {
		call, err := s.transferCall(ctx, env, t.Recipient, t.Amount, t.Asset, t.Unit, quote, save)
		if err != nil {
			return nil, atTransfer(i, len(req.Transfers), err)
		}
		calls = append(calls, call)
	}
	return s.simulateCalls(ctx, env, calls, save)
}

// atTransfer names the transfer of a batch that an argument failure belongs to, counted
// from 1, and keeps whether the failure ends drafts for the turn. A call of one transfer
// keeps its failure as it is.
func atTransfer(i, n int, err error) error {
	if n == 1 {
		return err
	}
	var failure toolFailure
	if errors.As(err, &failure) {
		data := map[string]any{"transfer": i + 1}
		if failure.data != nil {
			data["detail"] = failure.data
		}
		return failure.with(data)
	}
	if rec, ok := asRecoverable(err); ok {
		res := rec.Result()
		data := map[string]any{"transfer": i + 1}
		if len(res.Data) != 0 {
			data["detail"] = res.Data
		}
		return toolFailure{code: res.Code, retry: res.Retry, message: res.Message, data: data, disableDrafts: res.DisableDrafts}
	}
	return err
}

// paymentEnv loads the chain, wallet and counterparties of a payment tool and requires the
// wallet and network the turn started with.
func (s *toolScope) paymentEnv(ctx context.Context) (paymentEnv, error) {
	env, err := s.api.loadPaymentEnv(ctx, s.privacy)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Code == "wallet_changed" {
		return paymentEnv{}, failWalletChanged
	}
	if err != nil {
		return paymentEnv{}, err
	}
	if (s.rpcProfile.ID != "" && !sameRPCProfile(env.profile, s.rpcProfile)) || (!s.wallet.IsZero() && env.sender != s.wallet) {
		return paymentEnv{}, failWalletChanged
	}
	return env, nil
}

// transferCall resolves one transfer: the asset, the recipient (a [NAME_N] when the tool
// runs, a contact bound at turn start), the look-alike checks and the amount rules, with
// quote for a dollar amount of ETH. It writes nothing but the vault handles and name lookups
// it needs.
func (s *toolScope) transferCall(ctx context.Context, env paymentEnv, to, rawAmount, asset, unit string, quote usdQuote, save bool) (admittedPayment, error) {
	tok, ok := env.registry.BySymbol(strings.ToUpper(strings.TrimSpace(asset)))
	if !ok {
		return admittedPayment{}, turn.RecoverableError{
			Code: "unsupported_asset",
			Data: fmt.Sprintf("Asset %q is not registered on %s.", asset, env.profile.ChainID.Name()),
		}
	}
	res := s.resolver()
	toHandle := strings.TrimSpace(to)
	if b, ok := s.aliasBindings[toHandle]; ok && !b.Contact.IsZero() {
		entry, err := s.privacy.ResolveTrusted(b.Contact)
		if err != nil {
			return admittedPayment{}, turn.RecoverableError{
				Code: "recipient_untrusted",
				Data: "That contact could not be resolved. Ask the user to select or confirm the recipient.",
			}
		}
		toHandle = entry.Handle
	}
	var named *nameRecord
	if vault.IsNameHandle(toHandle) {
		addrHandle, rec, err := s.resolveNameRecipient(ctx, toHandle, env.profile)
		if err != nil {
			if !save {
				var tf toolFailure
				if errors.As(err, &tf) && tf.disableDrafts {
					tf.disableDrafts = false
					return admittedPayment{}, tf
				}
			}
			return admittedPayment{}, err
		}
		toHandle, named = addrHandle, rec
	}
	recipient, err := res.ResolvePaymentRecipient(ctx, toHandle)
	if err != nil {
		return admittedPayment{}, mapRecipientResolveError(err)
	}
	for _, cp := range append(append([]core.Address(nil), env.knownCounterparties...), s.counterparties...) {
		if cp != recipient.Address && vault.IsLookalikeAddress(recipient.Address, cp) {
			return admittedPayment{}, turn.RecoverableError{
				Code:             "recipient_lookalike",
				DisableProposals: true,
				Data:             "This address closely resembles a previous counterparty but differs. Verify the full address before paying.",
			}
		}
	}
	trimmedAmount := strings.TrimSpace(rawAmount)
	amount, conv, err := s.out.proposalAmount(ctx, res, trimmedAmount, tok.Symbol, tok.Decimals, unit, quote)
	if err != nil {
		return admittedPayment{}, err
	}
	amtHandle := ""
	if vault.AmountHandleFullRe.MatchString(trimmedAmount) {
		amtHandle = trimmedAmount
	}
	call := admittedPayment{
		Proposal: paymentProposal{
			Kind: "admit", Mode: "send", Tier: "reviewed",
			Asset: tok.Symbol, Amount: amount.FormatDecimals(tok.Decimals), Recipient: recipient.Address.Checksum(),
		},
		Payment: &chain.Payment{
			ChainID: env.profile.ChainID, From: env.sender, To: recipient.Address,
			Asset: tok.Symbol, Token: tok.Address, Amount: amount, Decimals: tok.Decimals,
		},
		Recipient:    recipient.Ref.Handle(),
		ContactID:    recipient.ContactID,
		ProfileID:    env.profile.ID,
		ProfileAt:    env.profile.UpdatedAtMs,
		AmountHandle: amtHandle,
	}
	if conv != nil {
		if err := s.applyConversion(ctx, &call, trimmedAmount, conv, save); err != nil {
			return admittedPayment{}, err
		}
	}
	annotateName(&call, named)
	s.applyLinkWarnings(&call)
	s.attachDerivedLineage(&call, trimmedAmount)
	// DA-58: an amount that came from voice is typed again on the review before the wallet opens.
	if s.isSpokenAmount(call.Proposal.Amount) {
		call.Proposal.Warnings = append(call.Proposal.Warnings, warnSpokenAmount)
	} else if s.isPastedAmount(call.Proposal.Amount, trimmedAmount) {
		// Paste provenance: so is an amount that came only from pasted text.
		call.Proposal.Warnings = append(call.Proposal.Warnings, warnPastedAmount)
	}
	// G1/G2: if a non-contact, non-ENS recipient address previously entered the conversation
	// from an attached document or external web page (whether promoted via PayExternalAddress
	// or copy-pasted), preserve its external provenance warning on the review card.
	if recipient.ContactID == "" && named == nil && s.privacy != nil && s.privacy.HasExternalAddress(recipient.Address) &&
		!slices.Contains(call.Proposal.Warnings, warnExternalRecipient) {
		call.Proposal.Warnings = append(call.Proposal.Warnings, warnExternalRecipient)
	}
	return call, nil
}

// checkVenueHoldErr converts a held-venue APIError into a non-retryable tool error.
func (s *toolScope) checkVenueHoldErr(ctx context.Context, venues ...string) error {
	if s.api == nil || len(venues) == 0 {
		return nil
	}
	if err := s.api.checkVenueHold(ctx, venues...); err != nil {
		var ae *APIError
		if errors.As(err, &ae) {
			return turn.RecoverableError{Code: ae.Code, Retry: turn.RetryNever, Data: ae.Message}
		}
		return err
	}
	return nil
}

// swap resolves a swap between ETH and a listed token on the network's Uniswap V2 router,
// then simulates it as a draft of one call, which save keeps.
func (s *toolScope) swap(ctx context.Context, args json.RawMessage, save bool) (json.RawMessage, error) {
	if err := s.pasteConflict(); save && err != nil {
		return nil, err
	}
	if err := s.checkVenueHoldErr(ctx, venueUniswap); err != nil {
		return nil, err
	}
	var req swapArgs
	if err := json.Unmarshal(args, &req); err != nil {
		return nil, err
	}
	from := strings.ToUpper(strings.TrimSpace(req.SellAsset))
	to := strings.ToUpper(strings.TrimSpace(req.BuyAsset))
	receive := strings.TrimSpace(req.Receive)
	switch {
	case (receive == "") == (strings.TrimSpace(req.Amount) == ""):
		return nil, turn.RecoverableError{Code: "invalid_amount", Data: "Pass amount, of the sold asset, or receive, of the bought asset: one of them."}
	case receive != "" && req.Unit != "":
		return nil, turn.RecoverableError{Code: "invalid_amount", Data: "receive is an amount of the bought asset; pass no unit with it."}
	case receive != "" && from != "ETH" && to != "ETH":
		// shortcut: receive sizes only the V2 route of ETH and a token; size the V3 token
		// pairs with quote.UniswapExactOut when users ask for them.
		return nil, turn.RecoverableError{Code: "unsupported_swap_pair", Data: "receive works for a swap of ETH and a listed token. For two tokens, pass amount."}
	}
	env, err := s.paymentEnv(ctx)
	if err != nil {
		return nil, err
	}
	// The V2 router trades ETH and a listed token. A token-for-token swap, such as WETH
	// for USDC, is a V3 call draft where the chain pins the V3 pools (Proposal DA-114).
	// shortcut: ETH swaps stay on V2, whose tests fake that router; move them to V3 when
	// those tests get a V3 fork fixture.
	if v, ok := env.registry.V3TradeVenue(); ok && req.Unit == "" && from != "ETH" && to != "ETH" {
		if in, _, ok := v3SwapPair(env.registry, v, from, to); ok {
			return s.actionCall(ctx, actionArgs{Action: swapAction, Asset: in.Symbol, AssetOut: to, Amount: req.Amount}, save)
		}
	}
	if receive != "" {
		if err := s.out.chargeProbeOnce(ctx, s.api.store, s.out.probeKey(env, "swap_receive", from, receive, to, ""), receive, to, ""); err != nil {
			return nil, err
		}
	} else if err := s.out.chargeProbeOnce(ctx, s.api.store, s.out.probeKey(env, "swap", to, req.Amount, from, req.Unit), req.Amount, from, req.Unit); err != nil {
		return nil, err
	}
	router, ok := swapRouter(env.registry)
	if !ok {
		return nil, turn.RecoverableError{
			Code:             "swap_unavailable",
			DisableProposals: true,
			Data:             "Swaps are not available on " + env.profile.ChainID.Name() + ".",
		}
	}
	var tok registry.Token
	var sell bool
	switch {
	case from == "ETH" && to != "ETH":
		tok, ok = env.registry.BySymbol(to)
	case to == "ETH" && from != "ETH":
		tok, ok = env.registry.BySymbol(from)
		sell = true
	default:
		return nil, turn.RecoverableError{Code: "unsupported_swap_pair", Data: "Swaps trade ETH and a listed token, one for the other."}
	}
	if !ok || tok.IsNative() {
		return nil, turn.RecoverableError{
			Code: "unsupported_asset",
			Data: fmt.Sprintf("Swap pair %s -> %s is not listed on %s.", from, to, env.profile.ChainID.Name()),
		}
	}
	if v2, hasV2 := env.registry.V2Venue(); hasV2 && tok.Address == v2.WETH {
		return nil, turn.RecoverableError{Code: "unsupported_swap_pair", Data: "ETH and WETH are wrapped rather than swapped on this router."}
	}
	sold, decimals := "ETH", uint8(18)
	if sell {
		sold, decimals = tok.Symbol, tok.Decimals
	}
	trimmedAmount := strings.TrimSpace(req.Amount)
	var (
		amount core.Units
		conv   *usdConversion
	)
	if receive != "" {
		v2, _ := env.registry.V2Venue()
		amount, err = s.sellForAtLeast(ctx, env, v2, tok, sell, receive)
	} else {
		amount, conv, err = s.out.proposalAmount(ctx, s.resolver(), trimmedAmount, sold, decimals, req.Unit, s.usdQuote(env.profile))
	}
	if err != nil {
		return nil, err
	}
	amtHandle := ""
	if vault.AmountHandleFullRe.MatchString(trimmedAmount) {
		amtHandle = trimmedAmount
	}
	call := admittedPayment{
		Proposal: paymentProposal{Kind: "admit", Mode: "swap", Tier: "reviewed", Asset: "ETH",
			Amount: amount.FormatDecimals(18), Recipient: router.Checksum(), SwapFor: tok.Symbol},
		Payment:   &chain.Payment{ChainID: env.profile.ChainID, From: env.sender, To: router, Asset: "ETH", Amount: amount, Decimals: 18},
		ProfileID: env.profile.ID, ProfileAt: env.profile.UpdatedAtMs, AmountHandle: amtHandle,
	}
	if sell {
		call.Proposal.Asset, call.Proposal.Amount, call.Proposal.SwapFor = tok.Symbol, amount.FormatDecimals(tok.Decimals), "ETH"
		call.Payment = &chain.Payment{ChainID: env.profile.ChainID, From: env.sender, To: router, Asset: tok.Symbol, Token: tok.Address,
			Amount: amount, Decimals: tok.Decimals}
	}
	if conv != nil {
		if err := s.applyConversion(ctx, &call, trimmedAmount, conv, save); err != nil {
			return nil, err
		}
	}
	if receive != "" && save {
		// The amount sold is derived from the amount to receive, which stays its input.
		meta := vault.AmountMeta{Asset: sold, Decimals: decimals, BaseUnits: amount.String(), Origin: "derived"}
		if vault.AmountHandleFullRe.MatchString(receive) {
			meta.Inputs = []string{receive}
		}
		ref, err := s.privacy.RegisterDerivedAmount(ctx, s.seq, screen.FormatBalanceForModel(amount.BigInt(), decimals, sold, false), meta)
		if err != nil {
			return nil, err
		}
		call.AmountHandle = ref.Handle()
	}
	s.attachDerivedLineage(&call, trimmedAmount)
	// DA-58: a spoken swap amount is typed again on the review before the wallet opens.
	if s.isSpokenAmount(call.Proposal.Amount) {
		call.Proposal.Warnings = append(call.Proposal.Warnings, warnSpokenAmount)
	} else if s.isPastedAmount(call.Proposal.Amount, trimmedAmount) {
		call.Proposal.Warnings = append(call.Proposal.Warnings, warnPastedAmount)
	}
	return s.simulateCalls(ctx, env, []admittedPayment{call}, save)
}

// sellForAtLeast sizes a V2 swap from the least amount the user wants to receive (Proposal
// DA-153): the amount in that the router quotes for receive / (1 - SwapSlippageBps). The
// swap's minimum is the live quote of that amount less the same tolerance, so it is at least
// receive while the price holds; a later review at a moved price shows its own minimum.
func (s *toolScope) sellForAtLeast(ctx context.Context, env paymentEnv, v registry.V2Venue, tok registry.Token, sell bool, receive string) (core.Units, error) {
	bought, decimals, path := tok.Symbol, tok.Decimals, [2]core.Address{v.WETH, tok.Address}
	if sell {
		bought, decimals, path = "ETH", 18, [2]core.Address{tok.Address, v.WETH}
	}
	want, _, err := s.out.proposalAmount(ctx, s.resolver(), receive, bought, decimals, "", nil)
	if err != nil {
		return core.Units{}, err
	}
	// DA-58: the review confirms a spoken amount by typing it, and it shows the sold amount,
	// not this one.
	if s.isSpokenAmount(want.FormatDecimals(decimals)) {
		return core.Units{}, turn.RecoverableError{Code: "amount_spoken", Data: "This amount to receive came from voice. Ask the user to type it, or to give the amount to sell."}
	}
	d := big.NewInt(10_000 - execution.SwapSlippageBps)
	target := new(big.Int).Mul(want.BigInt(), big.NewInt(10_000))
	target.Add(target, new(big.Int).Sub(d, big.NewInt(1))).Quo(target, d)
	t, err := core.UnitsFromBigInt(target)
	if err != nil {
		return core.Units{}, errInvalidAmount
	}
	// The same chain access as the swap's own quote and simulation.
	coord, done, err := s.api.paymentChain(ctx, env.profile)
	if err != nil {
		return core.Units{}, recoverableOr(ctx, s, err)
	}
	defer done()
	var in core.Units
	_, err = coord.Reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		var err error
		in, err = quote.V2AmountsIn(ctx, p, v.Router, t, path)
		return err
	})
	if errors.Is(err, quote.ErrNoRoute) {
		return core.Units{}, failNoSwapRoute
	}
	if err != nil {
		return core.Units{}, recoverableOr(ctx, s, err)
	}
	return in, nil
}

// simulateCalls runs the preflight and simulation of the calls as a draft of this turn on
// the network the draft names. On any failure it returns the typed failure and saves
// nothing. With save, a passing simulation saves the draft, then its review for the card.
// Everything that can fail runs before the save, so a saved draft always reaches the model
// as saved and the turn cannot save a second one.
func (s *toolScope) simulateCalls(ctx context.Context, env paymentEnv, calls []admittedPayment, save bool) (json.RawMessage, error) {
	id, err := newOpaqueID("draft_")
	if err != nil {
		return nil, err
	}
	for i := range calls {
		calls[i].Proposal.ID = id
	}
	snapshot, err := encodeDraftCalls(calls)
	if err != nil {
		return nil, err
	}
	d := loadedDraft{Draft: store.Draft{ID: id, ConversationID: s.privacy.ConversationID(), TurnID: s.turnID,
		Snapshot: snapshot, Evidence: sha256.Sum256(snapshot)}, Calls: calls}
	members := make([]execution.Member, len(calls))
	for i := range calls {
		if members[i], err = s.api.callMember(ctx, env.profile, s.privacy, env, d, i); err != nil {
			return nil, s.simulationFailure(ctx, err)
		}
	}
	coord, done, err := s.api.paymentChain(ctx, env.profile)
	if err != nil {
		return nil, s.simulationFailure(ctx, err)
	}
	defer done()
	if len(members) == 1 && members[0].Swap != nil {
		sw, err := coord.QuoteV2(ctx, members[0].Record.Payment, members[0].Swap.Token)
		if err != nil {
			return nil, s.simulationFailure(ctx, err)
		}
		*members[0].Swap = sw
	}
	review, err := coord.Simulate(ctx, members, core.Units{}, s.api.clock())
	if err != nil {
		return nil, s.simulationFailure(ctx, err)
	}
	out, err := s.out.simulation(ctx, describeSimulation(review), simulationNames(review, calls))
	if err != nil {
		return nil, err
	}
	if !save {
		return json.Marshal(out)
	}
	note, err := draftNote(ctx, calls, s.out)
	if err != nil {
		return nil, err
	}
	ref, err := s.saveDraft(ctx, id, snapshot)
	if err != nil {
		return nil, err
	}
	// The draft is saved; without its review the card simulates again when opened.
	if err := s.api.executionStore.SaveExecutionReview(ctx, review); err != nil {
		logCause("draft review", err)
	}
	s.api.recordEvent(ctx, appEvent{conversationID: d.ConversationID, subject: eventSubject(id, ""),
		facts: eventFacts{kind: store.EventDraftCreated, drafts: []eventDraft{{ref: ref, calls: calls}}}})
	s.recordProposalNote(ref, "Draft "+ref+note)
	out.Draft, out.Saved = ref, true
	return json.Marshal(out)
}

// simulationFailure maps a failed preflight, quote or simulation to its closed code (spec
// 10.2). An error it does not name keeps going to toolResult, which names a chain failure
// the user can wait out and logs any other one.
func (s *toolScope) simulationFailure(ctx context.Context, err error) error {
	var short *execution.ShortfallError
	switch {
	case errors.As(err, &short):
		failure, ferr := s.out.shortfall(ctx, short.Asset, short.Decimals, short.Missing)
		if ferr != nil {
			return ferr
		}
		return failure
	case errors.Is(err, execution.ErrInsufficientBalance):
		return failInsufficientBalance
	case errors.Is(err, sim.ErrGasFunds):
		return failInsufficientGas
	case errors.Is(err, sim.ErrFeeCapExceeded):
		return failFeeCapExceeded
	case errors.Is(err, execution.ErrSwapNoRoute):
		return failNoSwapRoute
	case errors.Is(err, sim.ErrReverted):
		var rev *execution.RevertError
		if errors.As(err, &rev) {
			return s.out.reverted(rev.FailedCallIndex, rev.Reason)
		}
		return s.out.reverted(0, sim.RevertOther)
	case errors.Is(err, execution.ErrInvalidBatch), errors.Is(err, record.ErrNotBatchEligible):
		return failInvalidBatch
	case errors.Is(err, sim.ErrForkChainMismatch), errors.Is(err, sim.ErrUnavailable), errors.Is(err, sim.ErrAnvilUnreachable),
		errors.Is(err, sim.ErrAnvilTimeout), errors.Is(err, sim.ErrRPCFallbackDisabled), errors.Is(err, sim.ErrAnvilNotConfigured),
		errors.Is(err, sim.ErrRelayUnavailable), errors.Is(err, sim.ErrSwapNeedsAnvil), errors.As(err, new(*sim.StepError)),
		errors.Is(err, sim.ErrSimulateV1Unsupported):
		return failSimulatorNotReady
	case errors.Is(err, sim.ErrBlockChanged), errors.Is(err, sim.ErrBlockReplaced), errors.Is(err, read.ErrReorg),
		errors.Is(err, execution.ErrQuoteStale):
		return failChainChanged
	case errors.Is(err, egress.ErrTimeout), errors.Is(err, egress.ErrDialFailed), errors.Is(err, egress.ErrTLSFailed),
		errors.Is(err, egress.ErrTorDown):
		return networkBusy("The network did not answer while the payment was checked. Try again in a minute.")
	case errors.Is(err, execution.ErrReviewChanged):
		return failWalletChanged
	case errors.Is(err, sim.ErrEffects), errors.Is(err, sim.ErrGasCap), errors.Is(err, execution.ErrSwapCall),
		errors.Is(err, execution.ErrUnsafeRecipient), errors.Is(err, execution.ErrSenderContractCode),
		errors.Is(err, execution.ErrUnsupportedAsset), errors.Is(err, read.ErrToken):
		logCause("simulation refused", err)
		return failSimulationRefused
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Code {
		case "recipient_lookalike":
			return turn.RecoverableError{Code: "recipient_lookalike", DisableProposals: true,
				Data: "This address closely resembles a previous counterparty but differs. Verify the full address before paying."}
		case "simulator_off", "simulator_not_ready", "simulator_slow", "simulator_relay_down", "simulation_failed", "simulation_unavailable":
			return failSimulatorNotReady
		}
	}
	return err
}

// simulatedReview is the typed result of a simulation that the result builder shows.
type simulatedReview struct {
	Mode           string
	Block          uint64
	Calls          []simulatedCall
	Changes        []simulatedChange
	MinOut         *big.Int
	MinOutDecimals uint8
	MinOutAsset    string
	MaxFeeWei      *big.Int
	Warnings       []string
}

// simulatedCall is one call the wallet would sign. Asset is empty when the call moves no
// amount the review can name, such as an atomic batch.
type simulatedCall struct {
	Kind              string
	Target, Recipient core.Address
	Amount            core.Units
	Asset             string
	Decimals          uint8
}

// simulatedChange is one account's balance change of one asset. After is the balance after
// the payment, set for the sender only.
type simulatedChange struct {
	Account  core.Address
	Asset    string
	Decimals uint8
	Delta    *big.Int
	After    *big.Int
}

// describeSimulation reads what the model may see out of a review: the decoded calls, the
// balance changes, a swap's minimum, the maximum network fee and the warning codes.
func describeSimulation(r execution.Review) simulatedReview {
	view := simulatedReview{Mode: string(r.Mode), Block: r.Head.Number,
		MaxFeeWei: new(big.Int).Mul(r.Quote.MaxFee.BigInt(), new(big.Int).SetUint64(r.Quote.GasLimit))}
	if r.Details != nil {
		for _, c := range r.Details.Calls {
			call := simulatedCall{Kind: c.Kind, Target: c.Target, Recipient: c.Recipient, Amount: c.Amount}
			if c.Kind != "atomic_batch" {
				call.Asset, call.Decimals = callAsset(r, c)
			}
			view.Calls = append(view.Calls, call)
		}
		for _, d := range r.Details.BalanceDeltas {
			delta, ok := new(big.Int).SetString(d.Delta, 10)
			if !ok {
				continue
			}
			change := simulatedChange{Account: d.Account, Asset: d.Asset, Decimals: d.Decimals, Delta: delta}
			if after, ok := new(big.Int).SetString(d.After, 10); ok && d.Account == r.Payload.From {
				change.After = after
			}
			view.Changes = append(view.Changes, change)
		}
	}
	for _, m := range r.Members {
		for _, w := range m.Warnings {
			// Derived lineage strings carry human-readable balance expressions for the local
			// review card only; expose only a closed code to the model.
			if strings.HasPrefix(w, "Calculated amount:") {
				w = "derived_amount"
			}
			if !slices.Contains(view.Warnings, w) {
				view.Warnings = append(view.Warnings, w)
			}
		}
		if sw := m.Swap; sw != nil {
			view.MinOut, view.MinOutDecimals, view.MinOutAsset = sw.MinOut.BigInt(), 18, "ETH"
			if !sw.Sell {
				reg, _ := registry.Load(m.Record.Payment.ChainID)
				tok, _ := reg.ByAddress(sw.Token)
				view.MinOutDecimals, view.MinOutAsset = tok.Decimals, tok.Symbol
			}
		}
		if p := m.Record.Payment; m.Swap == nil && r.Recipients[p.To] && !slices.Contains(view.Warnings, "contract_recipient") {
			view.Warnings = append(view.Warnings, "contract_recipient")
		}
	}
	for _, w := range r.Warnings {
		if !slices.Contains(view.Warnings, w.Code) {
			view.Warnings = append(view.Warnings, w.Code)
		}
	}
	return view
}

// simulationNames gives the addresses of a simulation the names the model knows them by: the
// sender, each recipient's handle, and a plain name for the router and token contracts.
func simulationNames(r execution.Review, calls []admittedPayment) map[core.Address]string {
	named := map[core.Address]string{r.Payload.From: vault.MyWalletHandle}
	reg, err := registry.Load(r.Payload.ChainID)
	if err == nil {
		for _, tok := range reg.Tokens() {
			if !tok.IsNative() {
				named[tok.Address] = tok.Symbol + " token contract"
			}
		}
		if router, ok := swapRouter(reg); ok {
			named[router] = "Uniswap V2 router"
		}
	}
	for _, c := range calls {
		if c.Payment != nil && c.Proposal.SwapFor == "" && c.Recipient != "" {
			named[c.Payment.To] = c.Recipient
		}
	}
	return named
}

// draftNote is the assistant text a turn keeps when the model writes none after its draft,
// after "Draft D<n>": the calls of the draft, with handles for recipients and each amount as
// the environment block shows a draft amount.
func draftNote(ctx context.Context, calls []admittedPayment, out *resultBuilder) (string, error) {
	parts := make([]string, 0, len(calls))
	network := ""
	for _, c := range calls {
		p := c.Proposal
		amount, err := out.draftAmount(ctx, p.Amount, c.AmountHandle)
		if err != nil {
			return "", err
		}
		if p.SwapFor != "" {
			parts = append(parts, "swap "+amount+" "+p.Asset+" for "+p.SwapFor)
		} else {
			parts = append(parts, amount+" "+p.Asset+" to "+c.Recipient)
		}
		if c.Payment != nil {
			network = c.Payment.ChainID.Name()
		}
	}
	return " for user review on " + network + ": " + strings.Join(parts, ", ") +
		". It is not signed or sent; the user approves or rejects it in the app.", nil
}

// discardDraftResult closes one open draft of the conversation by its reference, including
// a draft created earlier in the currently running turn, and marks DraftDiscarded when the
// discarded draft belonged to this turn.
func (s *toolScope) discardDraftResult(ctx context.Context, args json.RawMessage) (turn.Result, error) {
	var req struct {
		Draft string `json:"draft"`
	}
	if err := json.Unmarshal(args, &req); err != nil {
		return turn.Result{}, err
	}
	n, err := strconv.Atoi(strings.TrimPrefix(req.Draft, "D"))
	if err != nil {
		return turn.Result{}, failDraftUnknown
	}
	row, err := s.api.store.GetDraftByRefForTurn(ctx, s.privacy.ConversationID(), s.turnID, n)
	if errors.Is(err, store.ErrNotFound) {
		return turn.Result{}, failDraftUnknown
	}
	if err != nil {
		return turn.Result{}, err
	}
	if row.Closed {
		return turn.Result{}, failDraftClosed
	}
	if err := s.api.store.DiscardDraftForTurn(ctx, row, s.turnID); errors.Is(err, store.ErrNotFound) {
		return turn.Result{}, failDraftClosed
	} else if err != nil {
		return turn.Result{}, err
	}
	s.api.recordDraftEvent(ctx, store.EventDraftDiscarded, row, "")
	ref := draftRef(row.Ref)
	data, err := s.out.discarded(ref)
	if err != nil {
		return turn.Result{}, err
	}
	res := turn.OK(data)
	if s.turnID != "" && row.TurnID == s.turnID {
		s.discardProposalNote(ref)
		res.DraftDiscarded = true
		res.DraftID = ref
	}
	return res, nil
}
