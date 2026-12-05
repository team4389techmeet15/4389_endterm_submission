package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
	"accesslayer/internal/walletbridge"
)

// Call drafts (Proposal DA-97, docs/design/agent-harness.md, the draft pipeline): the model
// calls simulate_action or draft_action with typed arguments. Go resolves the values,
// builds the call from the registry, and simulates it through the typed-call engine
// (execution.PrepareDefiCall). draft_action then saves a draft that the review card shows;
// the user approves it with ApproveDraft, which prepares the call again, shows the native
// dialog and sends it to the external wallet through execution.DispatchCall.

const (
	simulateActionTool = "simulate_action"
	draftActionTool    = "draft_action"
)

// callAmount is an amount that a call sends or receives, in base units.
type callAmount struct {
	Units    *big.Int
	Decimals uint8
	Asset    string
}

// builtAction is one action's typed calls with what the user expects of them: one call, or
// an approval and the call that spends it, which run as one batch. The engine adds the revoke
// after a spend that can take less than its approval (execution.PrepareCallBatch).
type builtAction struct {
	Calls    []chain.Payload
	Expected execution.ExpectedEffects
	Sends    []callAmount
	Receives []callAmount
	// Asset and Amount are the user's amount as typed, for the draft card and the events.
	Asset, Amount string
	// Extra is the action's own data for its afterDispatch hook, such as a bridge transfer's
	// destination and the destination balance before.
	Extra json.RawMessage
	// Health is a health factor condition the build checked, kept to show it and check again.
	Health *healthCond
}

// actionArgs are the shared fields of simulate_action and draft_action. Each action reads
// the fields that actionSpec.fields lists.
type actionArgs struct {
	Action      string `json:"action"`
	Amount      string `json:"amount"`
	Asset       string `json:"asset"`
	Position    string `json:"position"`
	WorstPrice  string `json:"worst_price"`
	Destination string `json:"destination_chain"`
	FeeTier     string `json:"fee_tier"`
	PriceLower  string `json:"price_lower"`
	PriceUpper  string `json:"price_upper"`
	AssetOut    string `json:"asset_out"`
	// HealthOp and HealthFactor are an optional one-time health factor condition of a
	// lending action (health_condition.go).
	HealthOp     string `json:"health_op,omitempty"`
	HealthFactor string `json:"health_factor,omitempty"`
}

// field returns the value of one named field of the arguments.
func (a actionArgs) field(name string) string {
	return map[string]string{"amount": a.Amount, "asset": a.Asset, "position": a.Position, "worst_price": a.WorstPrice, "destination_chain": a.Destination,
		"fee_tier": a.FeeTier, "price_lower": a.PriceLower, "price_upper": a.PriceUpper, "asset_out": a.AssetOut}[name]
}

// actionSpec is one action: a short clause for the tool description, the fields it needs,
// the assets it takes when it needs one, whether the chain's registry supports it, and how
// Go builds its calls.
type actionSpec struct {
	help      string
	fields    []string
	assets    func(registry.Protocols) []string
	supported func(registry.Protocols) bool
	// afterDispatch, when set, records the action's own state once ApproveDraft dispatched
	// the draft, such as a bridge transfer that the arrival watcher follows.
	afterDispatch func(ctx context.Context, a *API, cd *callDraft, op walletbridge.Operation) error
	// hidden keeps the action out of draft_action's enum: another tool (draft_swap) or a
	// saved order reaches it by name.
	hidden bool
	build  func(ctx context.Context, s *toolScope, env paymentEnv, p registry.Protocols, args actionArgs) (builtAction, string, error)
}

var actionTable = map[string]actionSpec{
	"weth_wrap": {
		help:   "weth_wrap turns ETH into WETH",
		fields: []string{"amount"},
		// Not a field: listing ETH only lets a model that names the asset it wraps through.
		assets:    func(registry.Protocols) []string { return []string{"ETH"} },
		supported: func(p registry.Protocols) bool { return !p.WETH.IsZero() },
		build: func(ctx context.Context, s *toolScope, env paymentEnv, p registry.Protocols, args actionArgs) (builtAction, string, error) {
			amount, handle, err := s.actionAmount(ctx, args.Amount, "ETH", 18)
			if err != nil {
				return builtAction{}, "", err
			}
			payload, err := build.WETHDeposit(env.profile.ChainID, env.sender, p.WETH, amount)
			if err != nil {
				return builtAction{}, "", err
			}
			n := amount.BigInt()
			return builtAction{
				Calls:    []chain.Payload{payload},
				Expected: execution.ExpectedEffects{Credits: []sim.ExpectedCredit{{Token: p.WETH, Amount: n}}, NativeDebit: n},
				Sends:    []callAmount{{n, 18, "ETH"}},
				Receives: []callAmount{{n, 18, "WETH"}},
				Asset:    "ETH", Amount: amount.FormatDecimals(18),
			}, handle, nil
		},
	},
	"weth_unwrap": {
		help:      "weth_unwrap turns WETH back into ETH",
		fields:    []string{"amount"},
		supported: func(p registry.Protocols) bool { return !p.WETH.IsZero() },
		build: func(ctx context.Context, s *toolScope, env paymentEnv, p registry.Protocols, args actionArgs) (builtAction, string, error) {
			amount, handle, err := s.actionAmount(ctx, args.Amount, "WETH", 18)
			if err != nil {
				return builtAction{}, "", err
			}
			payload, err := build.WETHWithdraw(env.profile.ChainID, env.sender, p.WETH, amount)
			if err != nil {
				return builtAction{}, "", err
			}
			n := amount.BigInt()
			return builtAction{
				Calls:    []chain.Payload{payload},
				Expected: execution.ExpectedEffects{Debits: []execution.TokenDebit{{Token: p.WETH, Amount: n}}, NativeCredit: n},
				Sends:    []callAmount{{n, 18, "WETH"}},
				Receives: []callAmount{{n, 18, "ETH"}},
				Asset:    "WETH", Amount: amount.FormatDecimals(18),
			}, handle, nil
		},
	},
}

// supportedActions lists, in a fixed order, the actions that the chain's protocol list supports.
func supportedActions(p registry.Protocols) []string {
	var out []string
	for name, spec := range actionTable {
		if !spec.hidden && spec.supported(p) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// actionTools returns simulate_action and draft_action for the actions that the active
// chain supports, or nothing. The action enum and the fields are fixed when the turn starts,
// so the schema stays the same for every step of the turn.
func (s *toolScope) actionTools(p registry.Protocols) turn.Catalog {
	actions := supportedActions(p)
	if len(actions) == 0 {
		return nil
	}
	enum, err := json.Marshal(actions)
	if err != nil {
		return nil
	}
	fields := map[string]bool{}
	var help, assets []string
	for _, a := range actions {
		spec := actionTable[a]
		help = append(help, spec.help)
		for _, f := range spec.fields {
			fields[f] = true
		}
		if spec.assets != nil {
			for _, asset := range spec.assets(p) {
				if !slices.Contains(assets, asset) {
					assets = append(assets, asset)
				}
			}
		}
	}
	slices.Sort(assets)
	props := []string{`"action":{"type":"string","enum":` + string(enum) + `}`}
	if fields["amount"] {
		props = append(props, `"amount":`+amountArgument)
	}
	if fields["asset"] && len(assets) > 0 {
		list, err := json.Marshal(assets)
		if err != nil {
			return nil
		}
		props = append(props, `"asset":{"type":"string","enum":`+string(list)+`}`)
	}
	if fields["position"] {
		props = append(props, `"position":{"type":"string","pattern":"^[A-Za-z0-9]{1,12}$"}`)
	}
	if fields["worst_price"] {
		props = append(props, `"worst_price":`+amountArgument)
	}
	if fields["destination_chain"] {
		props = append(props, `"destination_chain":`+destArgument)
	}
	if fields["health"] {
		props = append(props, `"health_op":{"type":"string","enum":["gt","gte","lt","lte"]}`, `"health_factor":`+healthFactorArgument)
	}
	if fields["fee_tier"] {
		props = append(props, `"fee_tier":`+feeTierArgument)
	}
	// A price bound is a plain decimal in USDC per WETH, not a private amount.
	for _, f := range []string{"price_lower", "price_upper"} {
		if fields[f] {
			props = append(props, `"`+f+`":{"type":"string","pattern":"^(0|[1-9][0-9]*)(\\.[0-9]+)?$","maxLength":40}`)
		}
	}
	params := schema(strings.Join(props, ","), `"action"`)
	words := "action names it: " + strings.Join(help, "; ") + ". amount is a decimal or an [AMT_N] reference. "
	return turn.Catalog{
		turnTool{
			name: simulateActionTool, spec: readSpec, api: s.api,
			description: "Dry-run draft_action without saving; uses the same arguments and returns simulated calls, balance changes, max fee, and warnings.",
			schema:      params, execute: func(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
				return s.action(ctx, raw, false)
			},
		},
		turnTool{
			name: draftActionTool, spec: draftSpec, api: s.api, savesDraft: true,
			description: "Simulate and save one wallet action draft for user approval (draft is its reference). " + words + resultWords,
			schema:      params, extract: s.extractActionFields, execute: func(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
				return s.action(ctx, raw, true)
			},
		},
	}
}

// actionAmount resolves an amount argument: an [AMT_N] reference of this conversation or,
// when amounts are not masked, a decimal. It returns the reference it used, if any.
func (s *toolScope) actionAmount(ctx context.Context, raw, asset string, decimals uint8) (core.Units, string, error) {
	raw = strings.TrimSpace(raw)
	if err := s.out.chargeProbe(ctx, s.api.store, raw, asset, ""); err != nil {
		return core.Units{}, "", err
	}
	amount, _, err := s.out.proposalAmount(ctx, s.resolver(), raw, asset, decimals, "", nil)
	if err != nil {
		return core.Units{}, "", err
	}
	handle := ""
	if vault.AmountHandleFullRe.MatchString(raw) {
		handle = raw
	}
	return amount, handle, nil
}

// callDraft is the snapshot of a call draft: the action, the network and wallet it binds,
// the typed call with what the user expects, and the review that the card shows.
type callDraft struct {
	Action       string
	ChainID      core.ChainID
	ProfileID    string
	ProfileAt    int64
	Owner        core.Address
	Calls        []chain.Payload
	Expected     execution.ExpectedEffects
	Review       callPrepared
	Sends        []callAmount
	Receives     []callAmount
	Asset        string
	Amount       string
	AmountHandle string          `json:",omitempty"`
	Extra        json.RawMessage `json:",omitempty"`
	// Health is the user's health factor condition of a lending action; ApproveDraft checks
	// it again before the wallet opens.
	Health *healthCond  `json:",omitempty"`
	Morpho *morphoDraft `json:",omitempty"`
}

type callDraftSnapshot struct {
	CallDraft *callDraft `json:"call_draft"`
}

// decodeCallDraft reads a call draft's snapshot, or reports that the snapshot is not one.
func decodeCallDraft(raw []byte) (*callDraft, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return nil, false
	}
	var snap callDraftSnapshot
	if json.Unmarshal(raw, &snap) != nil || snap.CallDraft == nil {
		return nil, false
	}
	return snap.CallDraft, true
}

// callDraftView is what the page shows of a call draft: the action, the amounts it sends and
// receives as decimals, and the review of its simulation. The page writes the sentence.
type callDraftView struct {
	Action       string   `json:"action"`
	Target       string   `json:"target"`
	Calls        int      `json:"calls"`
	Sends        []string `json:"sends"`
	Receives     []string `json:"receives"`
	MaxFeeWei    string   `json:"maxFeeWei"`
	Simulator    string   `json:"simulator"`
	Block        uint64   `json:"block"`
	ReviewedAtMs int64    `json:"reviewedAtMs"`
	// Condition states a lending action's health factor condition, or that it has none.
	Condition string `json:"condition,omitempty"`
}

func (c *callDraft) view() *callDraftView {
	show := func(list []callAmount) []string {
		out := make([]string, len(list))
		for i, a := range list {
			units, _ := core.UnitsFromBigInt(a.Units)
			out[i] = units.FormatDecimals(a.Decimals) + " " + a.Asset
		}
		return out
	}
	target := c.Calls[len(c.Calls)-1].To
	if c.Morpho != nil {
		target = c.Morpho.Target
	}
	return &callDraftView{
		Action: c.Action, Target: target.Checksum(), Calls: c.Review.calls(), Sends: show(c.Sends), Receives: show(c.Receives),
		MaxFeeWei: c.Review.maxFee().String(), Simulator: string(c.Review.result().Mode), Block: c.Review.head().Number,
		ReviewedAtMs: c.Review.createdAt().UnixMilli(), Condition: c.conditionText(),
	}
}

// conditionText shows a lending draft's health factor condition. Vault actions have no
// such condition.
func (c *callDraft) conditionText() string {
	if !strings.HasPrefix(c.Action, "aave_") && (c.Morpho == nil || strings.HasPrefix(c.Morpho.Request.Action, "vault_")) {
		return ""
	}
	if c.Health == nil {
		return "No health factor condition."
	}
	return fmt.Sprintf("Only if your health factor is %s %s: it was %s when drafted, and approval checks it again.", healthOps[c.Health.Op], c.Health.Limit, c.Health.Seen)
}

// callPrepared is the simulation of a call draft: the review of one call, or of a batch.
type callPrepared struct {
	Call  execution.CallReview
	Batch *execution.CallBatchReview `json:",omitempty"`
}

func (p callPrepared) quote() attempt.FeeQuote {
	if p.Batch != nil {
		return p.Batch.Quote
	}
	return p.Call.Quote
}

func (p callPrepared) result() sim.CallsResult {
	if p.Batch != nil {
		return p.Batch.Effects
	}
	return p.Call.Effects
}

func (p callPrepared) head() read.Head {
	if p.Batch != nil {
		return p.Batch.Head
	}
	return p.Call.Head
}

func (p callPrepared) createdAt() time.Time {
	if p.Batch != nil {
		return p.Batch.CreatedAt
	}
	return p.Call.CreatedAt
}

func (p callPrepared) id() string {
	if p.Batch != nil {
		return p.Batch.ID
	}
	return p.Call.ID
}

func (p callPrepared) riskHash() [32]byte {
	if p.Batch != nil {
		return p.Batch.RiskHash()
	}
	return p.Call.RiskHash()
}

// calls counts the wallet calls, with the revokes that the engine added to a batch.
func (p callPrepared) calls() int {
	if p.Batch != nil {
		return len(p.Batch.Calls)
	}
	return 1
}

// maxFee is the most the network fee of the reviewed calls can be: their gas limit at the
// quoted maximum fee per gas.
func (p callPrepared) maxFee() *big.Int {
	q := p.quote()
	return new(big.Int).Mul(q.MaxFee.BigInt(), new(big.Int).SetUint64(q.GasLimit))
}

// prepareAction simulates a draft's calls under id through the typed-call engine: one
// call with PrepareDefiCallAs, or a batch with PrepareCallBatchAs.
func (a *API) prepareAction(ctx context.Context, chainID core.ChainID, owner core.Address, id string, calls []chain.Payload, expected execution.ExpectedEffects) (callPrepared, error) {
	if len(calls) == 0 {
		return callPrepared{}, execution.ErrInvalidCall
	}
	coord, done, err := a.callChain(ctx, chainID, owner)
	if err != nil {
		return callPrepared{}, err
	}
	defer done()
	if len(calls) == 1 {
		r, err := coord.PrepareDefiCallAs(ctx, id, calls[0], coord.Targets(), expected, a.clock())
		return callPrepared{Call: r}, err
	}
	b, err := coord.PrepareCallBatchAs(ctx, id, calls, coord.Targets(), &expected, a.clock())
	if err != nil {
		return callPrepared{}, err
	}
	return callPrepared{Batch: &b}, nil
}

// dispatchAction sends a prepared draft to the wallet: one call with DispatchCall, or a
// batch with DispatchCallBatch, which opens send_calls.
func (a *API) dispatchAction(ctx context.Context, chainID core.ChainID, owner core.Address, prep callPrepared, browser string) (walletbridge.Operation, error) {
	if prep.Batch == nil {
		return a.dispatchCall(ctx, chainID, owner, prep.Call, browser)
	}
	bridge, ok := a.actionBridge.(execution.CallBatchBridge)
	if !ok {
		return walletbridge.Operation{}, NewError("bridge_unavailable", "The browser wallet bridge cannot send a batch.")
	}
	coord, done, err := a.callChain(ctx, chainID, owner)
	if err != nil {
		return walletbridge.Operation{}, err
	}
	defer done()
	return coord.DispatchCallBatch(ctx, *prep.Batch, bridge, browser, a.clock)
}

// action runs simulate_action (save false) or draft_action (save true).
func (s *toolScope) action(ctx context.Context, raw json.RawMessage, save bool) (json.RawMessage, error) {
	var args actionArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	return s.actionCall(ctx, args, save)
}

// actionCall simulates one action and, with save, saves it as a call draft.
func (s *toolScope) actionCall(ctx context.Context, args actionArgs, save bool) (json.RawMessage, error) {
	if err := s.pasteConflict(); save && err != nil {
		return nil, err
	}
	cd, id, out, err := s.prepareCallDraft(ctx, args)
	if err != nil {
		return nil, err
	}
	if !save {
		return json.Marshal(out)
	}
	return s.savePreparedCallDraft(ctx, id, cd, out)
}

func (s *toolScope) savePreparedCallDraft(ctx context.Context, id string, cd callDraft, out callSimulationView) (json.RawMessage, error) {
	ref, ev, err := s.saveCallDraft(ctx, id, cd)
	if err != nil {
		return nil, err
	}
	if ev != nil {
		s.api.recordEvent(ctx, *ev)
	}
	amount := ""
	if cd.Amount != "" { // lighter_cancel_all has no amount
		if amount, err = s.out.draftAmount(ctx, cd.Amount, cd.AmountHandle); err != nil {
			return nil, err
		}
	}
	s.recordProposalNote(ref, fmt.Sprintf("Draft %s for user review on %s: %s %s %s. It is not signed or sent; the user approves or rejects it in the app.",
		ref, cd.ChainID.Name(), cd.Action, amount, cd.Asset))
	out.Draft, out.Saved = ref, true
	return json.Marshal(out)
}

// actionVenues returns the contract-watcher venues that guard one call-draft action.
func actionVenues(action string) []string {
	switch {
	case strings.HasPrefix(action, "aave_"):
		return []string{venueAave}
	case strings.HasPrefix(action, "lido_"):
		return []string{venueLido}
	case strings.HasPrefix(action, "lp_"), action == swapAction, action == "weth_wrap", action == "weth_unwrap":
		return []string{venueUniswap}
	case action == "bridge_deposit":
		return []string{venueBridge}
	case action == "cctp_send":
		return []string{venueCCTP}
	case action == "flash_deploy_receiver":
		return []string{venueFlash}
	case action == "flash_arbitrage":
		return []string{venueFlash, venueUniswap}
	case strings.HasPrefix(action, "morpho_"):
		return []string{venueMorpho}
	default:
		return nil
	}
}

// prepareCallDraft checks one action's arguments, builds its calls from the registry and
// simulates them under a new draft id. It saves nothing; the trigger worker uses it too.
func (s *toolScope) prepareCallDraft(ctx context.Context, args actionArgs) (callDraft, string, callSimulationView, error) {
	fail := func(err error) (callDraft, string, callSimulationView, error) {
		return callDraft{}, "", callSimulationView{}, err
	}
	spec, ok := actionTable[args.Action]
	if !ok {
		return fail(turn.RecoverableError{Code: "unsupported_action", Data: "The action is not available on this network."})
	}
	if err := s.checkVenueHoldErr(ctx, actionVenues(args.Action)...); err != nil {
		return fail(err)
	}
	for _, f := range spec.fields {
		if f != "health" && strings.TrimSpace(args.field(f)) == "" {
			return fail(turn.RecoverableError{Code: "missing_field", Data: map[string]string{"field": f}})
		}
	}
	env, err := s.paymentEnv(ctx)
	if err != nil {
		return fail(err)
	}
	protocols, err := registry.LoadProtocols(env.profile.ChainID)
	if err != nil || !spec.supported(protocols) {
		return fail(turn.RecoverableError{Code: "unsupported_action", Data: "The action is not available on " + env.profile.ChainID.Name() + "."})
	}
	if slices.Contains(spec.fields, "asset") && !slices.Contains(spec.assets(protocols), args.Asset) {
		return fail(turn.RecoverableError{Code: "unsupported_asset", Data: map[string]any{"assets": spec.assets(protocols)}})
	}
	built, handle, err := spec.build(ctx, s, env, protocols, args)
	if err != nil {
		return fail(err)
	}
	id, err := newOpaqueID("draft_")
	if err != nil {
		return fail(err)
	}
	review, err := s.api.prepareAction(ctx, env.profile.ChainID, env.sender, id, built.Calls, built.Expected)
	if err != nil {
		return fail(s.callFailure(ctx, err))
	}
	out, err := s.out.callSimulation(ctx, args.Action, review, built.Sends, built.Receives)
	if err != nil {
		return fail(err)
	}
	cd := callDraft{
		Action: args.Action, ChainID: env.profile.ChainID, ProfileID: env.profile.ID, ProfileAt: env.profile.UpdatedAtMs,
		Owner: env.sender, Calls: built.Calls, Expected: built.Expected, Review: review,
		Sends: built.Sends, Receives: built.Receives, Asset: built.Asset, Amount: built.Amount, AmountHandle: handle, Extra: built.Extra,
		Health: built.Health,
	}
	return cd, id, out, nil
}

// saveCallDraft saves a prepared call draft in the scope's turn. It returns the draft_created
// event for the caller to record once it holds no lock of the conversation's vault.
func (s *toolScope) saveCallDraft(ctx context.Context, id string, cd callDraft) (string, *appEvent, error) {
	snapshot, err := json.Marshal(callDraftSnapshot{CallDraft: &cd})
	if err != nil {
		return "", nil, err
	}
	ref, err := s.saveDraft(ctx, id, snapshot)
	if err != nil {
		return "", nil, err
	}
	loaded, err := decodeDraft(store.Draft{ID: id, Snapshot: snapshot})
	if err != nil {
		return ref, nil, nil
	}
	return ref, &appEvent{conversationID: s.privacy.ConversationID(), subject: eventSubject(id, ""),
		facts: eventFacts{kind: store.EventDraftCreated, drafts: []eventDraft{{ref: ref, calls: loaded.Calls}}}}, nil
}

// callFailure maps a typed call's refusal to its closed code. A call that the engine
// refuses as not fitting the action is a refusal the model cannot fix.
func (s *toolScope) callFailure(ctx context.Context, err error) error {
	if errors.Is(err, execution.ErrInvalidCall) || errors.Is(err, execution.ErrNoExpectedEffects) {
		return turn.RecoverableError{Code: "call_refused", Data: "Access Layer cannot sign this call."}
	}
	if errors.Is(err, sim.ErrEffects) {
		return turn.RecoverableError{Code: "unexpected_effects", Data: "The simulation did not show what the action should do. Nothing was saved."}
	}
	return s.simulationFailure(ctx, err)
}

// ApproveDraftRequest names the call draft that the user approves on the review card.
type ApproveDraftRequest struct {
	ID string `json:"id"`
}

type ApproveDraftResponse struct {
	Operation WalletOperationInfo `json:"operation"`
}

// ApproveDraft sends a call draft to the external wallet. It prepares the draft's typed call
// again on the bound network and wallet, so the native dialog shows the fresh simulation and
// fee; records the click, the dialog and the decision; and then dispatches the call, which
// DispatchCall simulates once more before the wallet opens. A payment draft keeps its own
// review card and ApprovePayment.
func (a *API) ApproveDraft(ctx context.Context, req ApproveDraftRequest) (ApproveDraftResponse, error) {
	if err := a.requireStore(); err != nil {
		return ApproveDraftResponse{}, err
	}
	clickAt := a.clock().UnixMilli()
	d, err := a.loadDraft(ctx, strings.TrimSpace(req.ID))
	if errors.Is(err, store.ErrNotFound) {
		return ApproveDraftResponse{}, NewError("not_found", "This draft is no longer open.")
	}
	if err != nil {
		return ApproveDraftResponse{}, paymentError(err)
	}
	cd := d.CallDraft
	if cd == nil {
		return ApproveDraftResponse{}, NewError("not_a_call_draft", "Review this payment draft on its card.")
	}
	if d.Closed {
		return ApproveDraftResponse{}, NewError("review_changed", "This draft is no longer open.")
	}
	if cd.Morpho != nil {
		if _, busy := a.morphoDraftClicks.LoadOrStore(d.ID, struct{}{}); busy {
			return ApproveDraftResponse{}, callError(execution.ErrDispatchBusy)
		}
		defer a.morphoDraftClicks.Delete(d.ID)
	}
	if err := a.requirePrompter(); err != nil {
		return ApproveDraftResponse{}, err
	}
	if a.actionBridge == nil {
		return ApproveDraftResponse{}, NewError("bridge_unavailable", "The browser wallet bridge is unavailable.")
	}
	owner, profile, err := a.signerScope(ctx)
	if err != nil {
		return ApproveDraftResponse{}, err
	}
	if owner != cd.Owner || profile.ID != cd.ProfileID || profile.ChainID != cd.ChainID {
		return ApproveDraftResponse{}, NewError("wallet_changed", "The wallet or network changed since this draft was made. Ask for a new draft.")
	}
	browser, err := a.resolveWalletBrowser(ctx)
	if err != nil {
		return ApproveDraftResponse{}, err
	}
	if venues := actionVenues(cd.Action); len(venues) > 0 {
		if err := a.checkVenueHold(ctx, venues...); err != nil {
			return ApproveDraftResponse{}, err
		}
	}
	if cd.Morpho == nil && (cd.Health != nil || cd.Action == "aave_borrow" || cd.Action == "aave_withdraw") {
		// Check any health factor condition and the mandatory 1.5 borrow/withdraw floor again now, before the wallet.
		if err := a.recheckAaveHealth(ctx, cd); err != nil {
			return ApproveDraftResponse{}, err
		}
	}
	var review callPrepared
	var morphoReview reviewedMorphoDraft
	if cd.Morpho != nil {
		if profile.UpdatedAtMs != cd.ProfileAt {
			return ApproveDraftResponse{}, NewError("wallet_changed", "The wallet or network changed since this draft was made. Ask for a new draft.")
		}
		morphoReview, err = a.reviewMorphoDraft(ctx, d.ID, owner, *cd.Morpho, cd.Health)
		review = morphoReview.Review
		if err == nil && !sameMorphoCalls(cd.Calls, morphoReview.Calls) {
			err = execution.ErrReviewChanged
		}
	} else {
		review, err = a.prepareAction(ctx, cd.ChainID, owner, d.ID, cd.Calls, cd.Expected)
	}
	if err != nil {
		return ApproveDraftResponse{}, callError(err)
	}
	fee, err := core.FormatETHBigInt(review.maxFee())
	if err != nil {
		return ApproveDraftResponse{}, err
	}
	view := cd.view()
	dialog := ConfirmRequest{
		Title: "Approve draft " + draftRef(d.Ref) + "?",
		Message: fmt.Sprintf("%s on %s, %d wallet call(s). Sends %s, receives %s.\nQuoted maximum network fee %s ETH. Check the final fee in your wallet.",
			cd.Action, cd.ChainID.Name(), review.calls(), strings.Join(view.Sends, ", "), strings.Join(view.Receives, ", "), fee),
		Detail:       cd.conditionText() + " The app simulated these calls again just now on the pinned contracts of the network's protocol list; your wallet signs and sends them.",
		ConfirmLabel: "Open wallet", CancelLabel: "Cancel",
	}
	if cd.Morpho != nil {
		dialog.Message = morphoReview.Detail + "\nNetwork " + cd.ChainID.Name() + ". Quoted maximum network fee " + fee + " ETH. Check the final fee in your wallet."
		dialog.Detail = healthCondText(morphoReview.Health) + " The browser wallet signs the reviewed calls."
	}
	mandate, err := newCallMandate(d.ID, d.ID, mandateAsked{
		Subject: mandateCallDraft, Text: "You clicked Approve on draft " + draftRef(d.Ref) + ".",
		Constraints: mandateConstraints{Recipients: []string{callOwnerHandle}, Amount: cd.Amount, Asset: cd.Asset, Chain: cd.ChainID, Mode: cd.Action},
		AtMs:        clickAt,
	})
	if err != nil {
		return ApproveDraftResponse{}, errMandateRecord()
	}
	handles := map[core.Address]string{owner: callOwnerHandle}
	if cd.Morpho != nil {
		handles[cd.Morpho.Target] = callMorphoTargetHandle
	}
	recorded, err := recordDialog(dialog, fixedResolver(handles))
	if err != nil {
		return ApproveDraftResponse{}, errMandateRecord()
	}
	yes, err := a.prompter.Confirm(ctx, dialog)
	if err != nil {
		yes = false
	}
	if err := a.recordCallDecision(ctx, mandate, recorded, review.riskHash(), yes); err != nil && yes {
		return ApproveDraftResponse{}, errMandateRecord()
	}
	if !yes {
		return ApproveDraftResponse{}, NewError("approval_declined", "Wallet approval was not opened.")
	}
	if current, currentProfile, err := a.signerScope(ctx); err != nil || current != owner || currentProfile != profile {
		return ApproveDraftResponse{}, NewError("wallet_changed", "The wallet or network changed. Ask for a new draft.")
	}
	if venues := actionVenues(cd.Action); len(venues) > 0 {
		if err := a.checkVenueHold(ctx, venues...); err != nil {
			return ApproveDraftResponse{}, err
		}
	}
	if cd.Morpho == nil && (cd.Health != nil || cd.Action == "aave_borrow" || cd.Action == "aave_withdraw") {
		if err := a.recheckAaveHealth(ctx, cd); err != nil {
			return ApproveDraftResponse{}, err
		}
	}
	var op walletbridge.Operation
	if cd.Morpho != nil {
		op, err = a.dispatchMorphoDraft(ctx, d, profile, morphoReview, browser)
	} else {
		op, err = a.dispatchAction(ctx, cd.ChainID, owner, review, browser)
	}
	if err != nil {
		return ApproveDraftResponse{}, callError(err)
	}
	a.startCallTracker(review.id())
	if spec := actionTable[cd.Action]; spec.afterDispatch != nil {
		// The wallet is already open; a failed record leaves the call tracked by its action.
		if err := spec.afterDispatch(ctx, a, cd, op); err != nil {
			logCause("call draft after dispatch", err)
		}
	}
	return ApproveDraftResponse{Operation: WalletOperationInfo{OperationID: op.OperationID, Kind: string(op.Kind), MatchingCode: op.MatchingCode,
		TargetChainID: uint64(op.TargetChainID), ExpiresAtMs: op.ExpiresAt.UnixMilli()}}, nil
}

// isCallDraftAction reports whether a call action is the dispatch of a call draft: a DeFi
// call whose id is the id of a call draft.
func (a *API) isCallDraftAction(ctx context.Context, action execution.CallAction) bool {
	if action.Kind != execution.CallDefi || action.SequenceID != "" {
		return false
	}
	row, err := a.store.GetDraft(ctx, action.ID)
	if err != nil {
		return false
	}
	_, ok := decodeCallDraft(row.Snapshot)
	return ok
}
