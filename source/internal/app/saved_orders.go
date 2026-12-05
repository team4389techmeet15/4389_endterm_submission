package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	"accesslayer/internal/chain/quote"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// Background drafts (step 5 of the lead's review of PR #22, Proposal DA-111). save_order
// stores a typed trigger after a native dialog: the chain's pinned Chainlink ETH/USD feed, a
// direction, a threshold, an expiry and the draft_action arguments of the draft to save. A
// worker watches only those approved rows. When one triggers, it opens a trigger turn with
// no model call, saves the draft through the normal draft path, and records the facts as
// app events; the user approves the draft on its card. No worker signs or sends anything,
// and no worker writes a chat reply.

const (
	saveOrderTool    = "save_order"
	cancelOrderTool  = "cancel_order"
	chainPositions   = "chain_get_positions"
	maxOrderHours    = 720
	savedOrderDomain = "saved_order"
)

// localDialogSpec is a local write that asks the user in a native dialog; nothing leaves the
// computer and nothing is signed.
var localDialogSpec = turn.Spec{Reads: turn.ReadsPrivate, Effect: turn.EffectLocalWrite}

// orderRefArgument is a saved order's ref of this conversation.
const orderRefArgument = `{"type":"string","pattern":"^O[1-9][0-9]{0,5}$","maxLength":7}`

// savedOrderArgs are save_order's arguments: the trigger and the action of its draft.
type savedOrderArgs struct {
	actionArgs
	Direction    string `json:"direction"`
	Price        string `json:"price"`
	ExpiresHours int64  `json:"expires_hours"`
}

// orderTools returns chain_get_positions and, where the chain's protocol list pins an
// ETH/USD feed (the price source of a trigger), save_order and cancel_order.
func (s *toolScope) orderTools(p registry.Protocols) turn.Catalog {
	tools := turn.Catalog{
		turnTool{
			name: chainPositions, spec: readSpec, api: s.api,
			description: "Read user positions by domain: saved_orders (O refs), lido, aave, liquidity (P refs), trades, or trade_orders.",
			schema:      schema(`"domain":{"type":"string","enum":["saved_orders","lido","aave","liquidity","trades","trade_orders"]}`, `"domain"`),
			execute:     s.chainPositionsTool,
		},
	}
	// save_order carries only amount, asset and asset_out, so it offers the actions that
	// need no more, and the V3 swap that makes a limit, stop or take-profit order
	// (Proposal DA-114).
	actions := slices.DeleteFunc(supportedActions(p), func(name string) bool { return !orderFields(actionTable[name]) })
	swap := actionTable[swapAction].supported(p)
	if swap {
		actions = append(actions, swapAction)
	}
	if p.ETHUSD == nil || s.api.prompter == nil || len(actions) == 0 {
		return tools
	}
	enum, err := json.Marshal(actions)
	if err != nil {
		return tools
	}
	assetOut, swapWords := "", ""
	if swap {
		assetOut = `"asset_out":{"type":"string","maxLength":16},`
		swapWords = " Action swap sells amount of asset for asset_out, which makes a limit, stop or take-profit order."
	}
	return append(tools,
		turnTool{
			name: saveOrderTool, spec: localDialogSpec, api: s.api,
			description: "Confirm in a native dialog to save a Chainlink ETH/USD price-triggered draft order (above/below price before expires_hours)." + swapWords,
			schema: schema(`"action":{"type":"string","enum":`+string(enum)+`},"amount":`+amountArgument+`,"asset":{"type":"string","maxLength":16},`+assetOut+
				`"direction":{"type":"string","enum":["above","below"]},"price":`+numberArgument+`,"expires_hours":{"type":"integer"}`,
				`"action","direction","price","expires_hours"`),
			extract: s.extractSaveOrderFields,
			execute: s.saveOrder,
		},
		turnTool{
			name: cancelOrderTool, spec: localDialogSpec, api: s.api,
			description: "Cancel an open saved order by its O ref. The user confirms in a native dialog.",
			schema:      schema(`"order":`+orderRefArgument, `"order"`),
			extract:     s.extractCancelOrderFields,
			execute:     s.cancelOrder,
		},
	)
}

// orderFields reports whether save_order can carry an action's fields: amount, asset and
// asset_out only. A hidden action other than the swap is never offered.
func orderFields(spec actionSpec) bool {
	return !slices.ContainsFunc(spec.fields, func(f string) bool { return f != "amount" && f != "asset" && f != "asset_out" && f != "health" })
}

// savedOrderView is the model's view of a saved order. Its trigger price is the user's own
// threshold, the same in every mode.
type savedOrderView struct {
	Order       string `json:"order"`
	State       string `json:"state"`
	Action      string `json:"action"`
	Direction   string `json:"direction"`
	Price       string `json:"price_usd"`
	ExpiresAtMs int64  `json:"expires_at_ms"`
	Draft       string `json:"draft,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

func (s *toolScope) saveOrder(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	if err := s.pasteConflict(); err != nil {
		return nil, err
	}
	var args savedOrderArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	spec, ok := actionTable[args.Action]
	if !ok || !orderFields(spec) || (spec.hidden && args.Action != swapAction) {
		return nil, turn.RecoverableError{Code: "unsupported_action", Data: map[string]string{"action": args.Action}}
	}
	for _, f := range spec.fields {
		if f != "health" && strings.TrimSpace(args.field(f)) == "" {
			return nil, turn.RecoverableError{Code: "missing_field", Data: map[string]string{"field": f}}
		}
	}
	if (args.Direction != "above" && args.Direction != "below") || args.ExpiresHours < 1 || args.ExpiresHours > maxOrderHours || !plainDecimal.MatchString(args.Price) {
		return nil, turn.RecoverableError{Code: "invalid_arguments", Data: map[string]any{"direction": []string{"above", "below"}, "expires_hours_max": maxOrderHours}}
	}
	env, err := s.paymentEnv(ctx)
	if err != nil {
		return nil, err
	}
	protocols, err := registry.LoadProtocols(env.profile.ChainID)
	if err != nil || protocols.ETHUSD == nil || !spec.supported(protocols) {
		return nil, turn.RecoverableError{Code: "unsupported_action", Data: map[string]string{"chain": env.profile.ChainID.Name()}}
	}
	for _, f := range []string{"asset", "asset_out"} {
		if slices.Contains(spec.fields, f) && !slices.Contains(spec.assets(protocols), args.field(f)) {
			return nil, turn.RecoverableError{Code: "unsupported_asset", Data: map[string]any{"assets": spec.assets(protocols)}}
		}
	}
	// The dialog shows the amount itself. Enforce the same amount-masking rule here that
	// draftSavedOrder applies when the trigger fires, so strict modes never save a plain
	// decimal order guaranteed to fail with amount_not_typed later.
	amount := ""
	if args.Amount != "" {
		if !s.out.plainNumberAllowed(false) && plainDecimal.MatchString(strings.TrimSpace(args.Amount)) {
			return nil, failAmountNotTyped
		}
		if amount, err = s.defiNumber(ctx, args.Amount); err != nil {
			return nil, err
		}
	}
	id, err := newOpaqueID("so_")
	if err != nil {
		return nil, err
	}
	now := s.api.clock()
	expires := now.Add(time.Duration(args.ExpiresHours) * time.Hour)
	what := strings.Join(strings.Fields(args.Action+" "+amount+" "+args.Asset), " ")
	if args.AssetOut != "" {
		what += " for " + args.AssetOut
	}
	yes, err := s.api.prompter.Confirm(ctx, ConfirmRequest{
		Title: "Save this order?",
		Message: fmt.Sprintf("When ETH/USD on %s is %s %s USD before %s, the app prepares a draft: %s.",
			env.profile.ChainID.Name(), args.Direction, args.Price, expires.UTC().Format(time.RFC822), what),
		Detail:       "The price comes from the network's pinned Chainlink feed while the app is open. Nothing is signed: you approve the draft on its card when it appears.",
		ConfirmLabel: "Save order", CancelLabel: "Cancel",
	})
	if err != nil {
		return nil, err
	}
	if !yes {
		return nil, declinedError{message: "The user declined to save the order."}
	}
	action, err := json.Marshal(args.actionArgs)
	if err != nil {
		return nil, err
	}
	o := store.SavedOrder{ID: id, ConversationID: s.privacy.ConversationID(), Owner: env.sender, ChainID: env.profile.ChainID,
		Source: "chainlink", Direction: args.Direction, Threshold: args.Price, ActionJSON: string(action), State: store.SavedOrderOpen,
		ExpiresAtMs: expires.UnixMilli(), CreatedAtMs: now.UnixMilli()}
	if err := s.api.store.InsertSavedOrder(ctx, o); err != nil {
		return nil, err
	}
	ref, err := s.api.store.GiveOwnerRef(ctx, o.ConversationID, store.RefOrder, savedOrderDomain, id, now.UnixMilli())
	if err != nil {
		return nil, err
	}
	return json.Marshal(savedOrderView{Order: ref, State: o.State, Action: args.Action, Direction: o.Direction, Price: o.Threshold, ExpiresAtMs: o.ExpiresAtMs})
}

func (s *toolScope) cancelOrder(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var args struct {
		Order string `json:"order"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	o, err := s.savedOrderByRef(ctx, args.Order)
	if err != nil {
		return nil, err
	}
	if o.State != store.SavedOrderOpen {
		return nil, turn.RecoverableError{Code: "order_closed", Data: map[string]string{"order": args.Order, "state": o.State}}
	}
	yes, err := s.api.prompter.Confirm(ctx, ConfirmRequest{
		Title:        "Cancel saved order " + args.Order + "?",
		Message:      fmt.Sprintf("The order that waits for ETH/USD %s %s USD stops; no draft will be prepared.", o.Direction, o.Threshold),
		ConfirmLabel: "Cancel order", CancelLabel: "Keep order",
	})
	if err != nil {
		return nil, err
	}
	if !yes {
		return nil, declinedError{message: "The user declined to cancel the saved order."}
	}
	err = s.api.store.CloseSavedOrder(ctx, o.ID, store.SavedOrderCancelled, "", "user", s.api.clock().UnixMilli())
	if errors.Is(err, store.ErrNotFound) {
		return nil, turn.RecoverableError{Code: "order_closed", Data: map[string]string{"order": args.Order}}
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]string{"order": args.Order, "state": store.SavedOrderCancelled})
}

// savedOrderByRef resolves an O ref of the conversation to its saved order.
func (s *toolScope) savedOrderByRef(ctx context.Context, ref string) (store.SavedOrder, error) {
	unknown := turn.RecoverableError{Code: "unknown_ref", Data: map[string]string{"ref": ref}}
	r, err := s.api.store.ResolveOwnerRef(ctx, s.privacy.ConversationID(), ref)
	if errors.Is(err, store.ErrNotFound) || (err == nil && (r.Kind != store.RefOrder || r.Domain != savedOrderDomain)) {
		return store.SavedOrder{}, unknown
	}
	if err != nil {
		return store.SavedOrder{}, err
	}
	o, err := s.api.store.GetSavedOrder(ctx, s.privacy.ConversationID(), r.Value)
	if errors.Is(err, store.ErrNotFound) {
		return store.SavedOrder{}, unknown
	}
	return o, err
}

// chainPositionsTool reads one domain's positions as typed facts. Amounts go through the result
// builder, so a masked mode sees handles.
func (s *toolScope) chainPositionsTool(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var args struct {
		Domain string `json:"domain"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	switch args.Domain {
	case "saved_orders":
		orders, err := s.api.store.ListSavedOrders(ctx, s.privacy.ConversationID(), false)
		if err != nil {
			return nil, err
		}
		out := []savedOrderView{}
		for _, o := range orders {
			ref, err := s.api.store.GiveOwnerRef(ctx, o.ConversationID, store.RefOrder, savedOrderDomain, o.ID, s.api.clock().UnixMilli())
			if err != nil {
				return nil, err
			}
			var a actionArgs
			_ = json.Unmarshal([]byte(o.ActionJSON), &a)
			v := savedOrderView{Order: ref, State: o.State, Action: a.Action, Direction: o.Direction, Price: o.Threshold, ExpiresAtMs: o.ExpiresAtMs, Reason: o.Reason}
			if o.DraftID != "" {
				if d, err := s.api.store.GetDraft(ctx, o.DraftID); err == nil {
					v.Draft = draftRef(d.Ref)
				}
			}
			out = append(out, v)
		}
		return json.Marshal(map[string]any{"domain": args.Domain, "orders": out})
	case "lido", "aave":
		return s.tokenPositions(ctx, args.Domain)
	case "liquidity":
		return s.liquidityPositions(ctx)
	case "trades":
		return s.positionsTool(ctx, nil)
	case "trade_orders":
		return s.ordersTool(ctx, nil)
	}
	return nil, turn.RecoverableError{Code: "invalid_arguments", Data: map[string]any{"domain": []string{"saved_orders", "lido", "aave", "liquidity", "trades", "trade_orders"}}}
}

// heldToken is one token balance of a position read.
type heldToken struct {
	label, symbol string
	units         *big.Int
}

// tokenPositions reads the Lido or Aave positions of the wallet on the active chain at one
// verified head.
func (s *toolScope) tokenPositions(ctx context.Context, domain string) (json.RawMessage, error) {
	env, err := s.paymentEnv(ctx)
	if err != nil {
		return nil, err
	}
	p, err := registry.LoadProtocols(env.profile.ChainID)
	if err != nil || (domain == "lido" && p.Lido == nil) || (domain == "aave" && p.Aave == nil) {
		return nil, turn.RecoverableError{Code: "unsupported_domain", Data: map[string]string{"domain": domain, "chain": env.profile.ChainID.Name()}}
	}
	var rows []heldToken
	var account *quote.Account
	err = s.api.readCallChain(ctx, env.profile.ChainID, env.sender, func(ctx context.Context, pass *read.ReadPass) error {
		rows, account = rows[:0], nil
		add := func(label, symbol string, token core.Address) error {
			u, err := quote.ERC20Balance(ctx, pass, token, env.sender)
			if err != nil {
				return err
			}
			if !u.IsZero() {
				rows = append(rows, heldToken{label, symbol, u.BigInt()})
			}
			return nil
		}
		if domain == "lido" {
			if err := add("stETH", "stETH", p.Lido.StETH); err != nil {
				return err
			}
			return add("wstETH", "wstETH", p.Lido.WstETH)
		}
		for _, symbol := range aaveAssets(false)(p) {
			r := p.Aave.Reserves[symbol]
			if err := add("supplied "+symbol, symbol, r.AToken); err != nil {
				return err
			}
			if err := add("borrowed "+symbol, symbol, r.VariableDebtToken); err != nil {
				return err
			}
		}
		a, err := quote.AaveAccount(ctx, pass, p.Aave.Pool, env.sender)
		if err == nil {
			account = &a
		}
		return err
	})
	if err != nil {
		return nil, s.simulationFailure(ctx, err)
	}
	type line struct {
		Position string `json:"position"`
		Amount   string `json:"amount"`
	}
	out := struct {
		Domain       string `json:"domain"`
		Positions    []line `json:"positions"`
		HealthFactor string `json:"health_factor,omitempty"`
		Note         string `json:"note,omitempty"`
	}{Domain: domain, Positions: make([]line, len(rows))}
	amounts := s.out.amounts()
	for i, r := range rows {
		decimals := uint8(18)
		if tok, ok := env.registry.BySymbol(r.symbol); ok {
			decimals = tok.Decimals
		}
		out.Positions[i].Position = r.label
		amounts.exact(r.units, decimals, r.symbol, func(v string) { out.Positions[i].Amount = v })
	}
	if account != nil {
		out.HealthFactor = s.out.healthFactor(*account)
	}
	note, err := amounts.register(ctx)
	if err != nil {
		return nil, err
	}
	out.Note = note
	return json.Marshal(out)
}

// runSavedOrders checks every open saved order once: an order past its expiry ends, and an
// order of the active wallet and chain whose trigger holds saves its draft in a trigger
// turn. Orders of another wallet or chain wait until that wallet and chain are active.
func (a *API) runSavedOrders(ctx context.Context) error {
	open, err := a.store.ListSavedOrders(ctx, "", true)
	if err != nil || len(open) == 0 {
		return err
	}
	now := a.clock()
	owner, profile, scopeErr := a.savedOrderScope(ctx)
	var price *big.Int
	var decimals uint8
	for _, o := range open {
		if now.UnixMilli() >= o.ExpiresAtMs {
			if a.store.CloseSavedOrder(ctx, o.ID, store.SavedOrderExpired, "", "", now.UnixMilli()) == nil {
				a.recordOrderEvent(ctx, o, store.EventOrderExpired, "")
			}
			continue
		}
		if scopeErr != nil || o.Owner != owner || o.ChainID != profile.ChainID {
			continue
		}
		if price == nil {
			q, err := (&toolScope{api: a}).readUSDQuote(ctx, profile)
			if err != nil {
				return err
			}
			price, decimals = q.Answer, q.Decimals
		}
		threshold, err := decimalToBase(o.Threshold, decimals)
		if err != nil {
			continue
		}
		cmp := price.Cmp(threshold)
		if (o.Direction == "above" && cmp < 0) || (o.Direction == "below" && cmp > 0) {
			continue
		}
		a.triggerSavedOrder(ctx, o, formatBase(price, decimals))
	}
	return nil
}

// savedOrderScope is the active wallet and RPC profile. Unlike the trade engine's scope, it
// takes any chain: an order needs only the chain's pinned ETH/USD feed.
func (a *API) savedOrderScope(ctx context.Context) (core.Address, store.RPCProfile, error) {
	ws, err := a.store.GetWalletState(ctx)
	if err != nil || ws == nil {
		return core.Address{}, store.RPCProfile{}, errors.Join(err, errors.New("app: no wallet"))
	}
	_, profile, err := a.activeChainProfile(ctx, 0)
	return ws.Address, profile, err
}

// triggerSavedOrder opens the trigger turn of an order whose condition holds and saves its
// draft there. The order then closes, as drafted or as failed with the refusal's code, so a
// later pass never drafts it again. A conversation with a running turn waits for the next pass.
func (a *API) triggerSavedOrder(ctx context.Context, o store.SavedOrder, price string) {
	nowMs := a.clock().UnixMilli()
	ref, err := a.store.GiveOwnerRef(ctx, o.ConversationID, store.RefOrder, savedOrderDomain, o.ID, nowMs)
	if err != nil {
		return
	}
	turnID, err := newOpaqueID("turn_")
	if err != nil {
		return
	}
	active := &activeTurn{done: make(chan struct{}), cancel: func() {}}
	a.turnsMu.Lock()
	if _, busy := a.activeTurns[o.ConversationID]; busy {
		a.turnsMu.Unlock()
		return
	}
	a.activeTurns[o.ConversationID] = active
	a.turnsMu.Unlock()
	defer func() {
		a.turnsMu.Lock()
		if a.activeTurns[o.ConversationID] == active {
			delete(a.activeTurns, o.ConversationID)
		}
		a.turnsMu.Unlock()
		close(active.done)
	}()
	fact := fmt.Sprintf("Saved order %s: ETH/USD was %s USD, %s %s.", ref, price, o.Direction, o.Threshold)
	if err := a.store.StartTriggerTurn(ctx, o.ConversationID, turnID, fact, nowMs); err != nil {
		logCause("saved order", err)
		return
	}
	draftID, code := a.draftSavedOrder(ctx, o, turnID)
	state, finalState := store.SavedOrderDrafted, store.TurnProposed
	if code != "" {
		state, finalState = store.SavedOrderFailed, store.TurnFailed
	}
	if err := a.store.FinishTurn(ctx, store.TurnFinish{TurnID: turnID, State: finalState, Status: store.StatusComplete, OutcomeCode: code, NowMs: a.clock().UnixMilli()}); err != nil {
		logCause("saved order", err)
	}
	if err := a.store.CloseSavedOrder(ctx, o.ID, state, draftID, code, a.clock().UnixMilli()); err != nil {
		return
	}
	a.recordOrderEvent(ctx, o, store.EventOrderTriggered, code)
}

// draftSavedOrder prepares and saves the order's draft in the trigger turn through the same
// path as draft_action. It returns the draft id, or the closed code of the refusal.
func (a *API) draftSavedOrder(ctx context.Context, o store.SavedOrder, turnID string) (string, string) {
	var args actionArgs
	if err := json.Unmarshal([]byte(o.ActionJSON), &args); err != nil {
		return "", "invalid_order"
	}
	if venues := actionVenues(args.Action); len(venues) > 0 {
		if err := a.checkVenueHold(ctx, venues...); err != nil {
			return "", "venue_changed"
		}
	}
	mode, err := a.conversationMode(ctx, o.ConversationID)
	if err != nil {
		return "", "conversation_unavailable"
	}
	seq, err := a.store.LatestTurnSeq(ctx, o.ConversationID)
	if err != nil {
		return "", "conversation_unavailable"
	}
	var draftID string
	var created *appEvent
	err = a.vaults.with(o.ConversationID, func() (*thread.Coordinator, error) {
		return a.openCoordinator(ctx, o.ConversationID, nil, nil, false, userScreen{mode: mode})
	}, func(coord *thread.Coordinator) error {
		s := &toolScope{api: a, privacy: coord, out: newResultBuilder(mode, coord, seq), turnID: turnID, wallet: o.Owner}
		cd, id, _, err := s.prepareCallDraft(ctx, args)
		if err != nil {
			return err
		}
		_, ev, err := s.saveCallDraft(ctx, id, cd)
		if err != nil {
			return err
		}
		draftID, created = id, ev
		return nil
	})
	if err == nil {
		if created != nil {
			a.recordEvent(ctx, *created)
		}
		return draftID, ""
	}
	var re turn.RecoverableError
	if errors.As(err, &re) {
		return "", re.Code
	}
	var tf toolFailure
	if errors.As(err, &tf) {
		return "", tf.code
	}
	logCause("saved order draft", err)
	return "", "draft_failed"
}

// recordOrderFilled records order_filled once when the draft that a saved order saved
// confirmed on chain (review section 1.8). id is the call action, whose ID is the draft's.
func (a *API) recordOrderFilled(ctx context.Context, id string) {
	if a.store == nil {
		return
	}
	if o, ok, err := a.store.MarkSavedOrderFilled(ctx, id, a.clock().UnixMilli()); err == nil && ok {
		a.recordOrderEvent(ctx, o, store.EventOrderFilled, "")
	}
}

// recordOrderEvent records an order's lifecycle fact in its conversation.
func (a *API) recordOrderEvent(ctx context.Context, o store.SavedOrder, kind store.EventKind, code string) {
	ref, err := a.store.GiveOwnerRef(ctx, o.ConversationID, store.RefOrder, savedOrderDomain, o.ID, a.clock().UnixMilli())
	if err != nil {
		return
	}
	a.recordEvent(ctx, appEvent{conversationID: o.ConversationID, subject: o.ID,
		facts: eventFacts{kind: kind, ref: ref, outcome: code, detail: o.Direction + " " + o.Threshold + " USD"}})
}
