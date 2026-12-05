package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/turn"
	"accesslayer/internal/walletbridge"
)

// morphoDraft binds a chat draft to its original target and fixed transaction amounts.
// The optional repayment cap is the allowance already reviewed for a repay by shares.
type morphoDraft struct {
	Request  MorphoActionRequest
	Target   core.Address
	RepayCap *big.Int `json:",omitempty"`
}

type reviewedMorphoDraft struct {
	Review callPrepared
	Calls  []chain.Payload
	Specs  []walletbridge.BatchCallSpec
	Plan   morphoPlan
	Detail string
	Health *healthCond
	Moved  *big.Int
}

func (s *toolScope) morphoActionTool(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	if err := s.pasteConflict(); err != nil {
		return nil, err
	}
	var args struct {
		MorphoActionRequest
		HealthOp     string `json:"health_op"`
		HealthFactor string `json:"health_factor"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, turn.RecoverableError{Code: "invalid_arguments"}
	}
	req := args.MorphoActionRequest
	req.Target, req.Amount = strings.TrimSpace(req.Target), strings.TrimSpace(req.Amount)
	if !morphoActions[req.Action] {
		return nil, turn.RecoverableError{Code: "invalid_action"}
	}
	if req.All && req.Amount != "" {
		return nil, turn.RecoverableError{Code: "invalid_amount"}
	}
	cond, err := parseHealthCond(args.HealthOp, args.HealthFactor)
	if err != nil {
		return nil, err
	}
	env, err := s.paymentEnv(ctx)
	if err != nil {
		return nil, err
	}
	if env.profile.ChainID != core.Sepolia {
		return nil, turn.RecoverableError{Code: "unsupported_action"}
	}
	plan, err := s.api.morphoTargetPlan(ctx, env.sender, req.Action, req.Target)
	if err != nil {
		return nil, s.morphoDraftFailure(ctx, err)
	}
	if cond != nil {
		if plan.vault != nil {
			return nil, turn.RecoverableError{Code: "invalid_condition"}
		}
		// The threshold also probes a hidden value when the payment amount is literal.
		if err := s.out.chargeProbe(ctx, s.api.store, "", plan.token.Symbol, ""); err != nil {
			return nil, err
		}
	}
	handle := ""
	if req.All {
		if err := s.out.chargeProbe(ctx, s.api.store, "", plan.token.Symbol, ""); err != nil {
			return nil, err
		}
	} else {
		amount, ref, err := s.actionAmount(ctx, req.Amount, plan.token.Symbol, plan.token.Decimals)
		if err != nil {
			return nil, err
		}
		if typed, ok := s.out.typedBindings(req.Amount); ok {
			if len(typed.TypedFiat) != 0 {
				return nil, failCurrencyUnit
			}
			if len(typed.TypedAssets) != 0 && !slices.ContainsFunc(typed.TypedAssets, func(asset string) bool {
				return strings.EqualFold(asset, plan.token.Symbol)
			}) {
				return nil, failReferenceAsset
			}
		}
		req.Amount, handle = amount.FormatDecimals(plan.token.Decimals), ref
	}
	id, err := newOpaqueID("draft_")
	if err != nil {
		return nil, err
	}
	spec := morphoDraft{Request: req, Target: plan.target}
	prepared, err := s.api.reviewMorphoDraft(ctx, id, env.sender, spec, cond)
	if err != nil {
		return nil, s.morphoDraftFailure(ctx, err)
	}
	if req.Action == "repay" && req.All {
		spec.RepayCap = prepared.Plan.approve
	}
	p := prepared.Plan
	move := callAmount{new(big.Int).Abs(prepared.Moved), p.token.Decimals, p.token.Symbol}
	cd := callDraft{Action: "morpho_" + req.Action, ChainID: core.Sepolia, ProfileID: env.profile.ID, ProfileAt: env.profile.UpdatedAtMs,
		Owner: env.sender, Calls: prepared.Calls, Review: prepared.Review, Asset: p.token.Symbol, Amount: req.Amount,
		AmountHandle: handle, Health: prepared.Health, Morpho: &spec}
	if prepared.Moved.Sign() < 0 {
		cd.Sends = []callAmount{move}
	} else if prepared.Moved.Sign() > 0 {
		cd.Receives = []callAmount{move}
	}
	if p.wrap != nil {
		cd.Sends = append(cd.Sends, callAmount{p.wrap, 18, "ETH"})
	}
	out, err := s.out.callSimulation(ctx, cd.Action, cd.Review, cd.Sends, cd.Receives)
	if err != nil {
		return nil, err
	}
	return s.savePreparedCallDraft(ctx, id, cd, out)
}

// The model receives typed errors and fixed guidance. Planner details stay in the UI.
// Simulation refusals use the call draft codes; anything else unmapped is a read failure.
func (s *toolScope) morphoDraftFailure(ctx context.Context, err error) error {
	var rec turn.RecoverableError
	if errors.As(err, &rec) {
		return turn.RecoverableError{Code: rec.Code, Retry: rec.Retry}
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Code != "" {
		return recoverableAPI(apiErr)
	}
	if mapped := s.callFailure(ctx, err); !errors.Is(mapped, err) {
		return mapped
	}
	return readFailure(err)
}

// morphoConditionError gives an unmet health factor condition the API error that the
// approval dialog shows, like the Aave recheck. The model sees only its code and guidance.
func morphoConditionError(err error, cond *healthCond) error {
	var rec turn.RecoverableError
	if cond == nil || !errors.As(err, &rec) || rec.Code != "condition_not_met" {
		return err
	}
	return NewError("condition_not_met", fmt.Sprintf("Your health factor is now %s, not %s %s. The wallet was not opened.", cond.Seen, healthOps[cond.Op], cond.Limit))
}

func (a *API) reviewMorphoDraft(ctx context.Context, id string, owner core.Address, spec morphoDraft, cond *healthCond) (reviewedMorphoDraft, error) {
	if err := a.checkVenueHold(ctx, venueMorpho); err != nil {
		return reviewedMorphoDraft{}, err
	}
	coord, done, err := a.callChain(ctx, core.Sepolia, owner)
	if err != nil {
		return reviewedMorphoDraft{}, err
	}
	defer done()
	return a.prepareMorphoDraft(ctx, coord, id, owner, spec, cond)
}

func (a *API) prepareMorphoDraft(ctx context.Context, coord *execution.Coordinator, id string, owner core.Address, spec morphoDraft, cond *healthCond) (reviewedMorphoDraft, error) {
	var out reviewedMorphoDraft
	if !morphoActions[spec.Request.Action] || coord.CallSimulator == nil {
		return out, execution.ErrInvalidCall
	}
	plan, err := a.morphoPlanFor(ctx, owner, spec.Request)
	if err != nil {
		return out, err
	}
	if plan.target != spec.Target {
		return out, execution.ErrReviewChanged
	}
	if spec.RepayCap != nil {
		if !spec.Request.All || plan.action != "repay" || spec.RepayCap.Sign() <= 0 {
			return out, execution.ErrReviewChanged
		}
		plan.approve = spec.RepayCap
	}
	if cond != nil {
		checked := *cond
		cond = &checked
		ctx = context.WithValue(ctx, healthCondKey{}, cond)
	}
	var nonce uint64
	head, err := coord.Reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
		var err error
		if nonce, err = pass.Nonce(ctx, owner); err != nil {
			return err
		}
		return a.planMorpho(ctx, pass, &plan, owner, spec.Request.All)
	})
	if err != nil {
		return out, morphoConditionError(err, cond)
	}
	calls, err := morphoCallsFor(&plan, owner)
	if err != nil {
		return out, err
	}
	out.Calls = make([]chain.Payload, len(calls))
	out.Specs = make([]walletbridge.BatchCallSpec, len(calls))
	for i, c := range calls {
		value := core.ZeroUnits()
		if c.value != nil {
			value, err = core.UnitsFromBigInt(c.value)
			if err != nil {
				return out, err
			}
		}
		c.summary.LPData = fmt.Sprintf("0x%x", c.data)
		out.Calls[i] = chain.Payload{ChainID: core.Sepolia, From: owner, To: c.to, Value: value, Data: c.data}
		out.Specs[i] = walletbridge.BatchCallSpec{To: c.to.Checksum(), ValueWei: value, Data: c.data, Summary: c.summary}
		if c.summary.Kind == "weth_wrap" {
			decoded, err := decode.DecodeCall(out.Calls[i], coord.Targets())
			if err != nil || decoded.Kind != decode.KindWETHDeposit {
				return reviewedMorphoDraft{}, execution.ErrInvalidCall
			}
		} else if !value.IsZero() || decode.Morpho(c.summary.Kind, c.to, owner, c.data) != nil {
			return reviewedMorphoDraft{}, execution.ErrInvalidCall
		}
	}
	var views []sim.ViewCall
	for _, p := range morphoProbes(plan, owner) {
		views = append(views, sim.ViewCall{To: p.To, Data: p.Data})
	}
	now := a.clock()
	result, err := coord.CallSimulator.SimulateCalls(ctx, sim.CallsRequest{
		Calls: out.Calls, From: owner, Head: head, Nonce: nonce, Views: views,
		NowUnix: uint64(max(now.Unix(), 0)), CorrelationID: core.RefOf(ctx),
	})
	if err != nil {
		return reviewedMorphoDraft{}, err
	}
	if result.BlockNumber != head.Number || result.BlockHash != head.Hash || len(result.Fees) != len(calls) || len(result.GasLimits) != len(calls) {
		return reviewedMorphoDraft{}, execution.ErrReviewChanged
	}
	out.Detail, err = morphoCheckEffects(plan, result.ViewsBefore, result.ViewsAfter)
	if err != nil {
		return reviewedMorphoDraft{}, err
	}
	out.Plan, out.Health = plan, cond
	out.Moved = new(big.Int).Sub(wordAt(result.ViewsAfter[0], 0), wordAt(result.ViewsBefore[0], 0))
	if spec.Request.All && plan.action == "repay" {
		out.Detail += " The maximum repayment is " + formatBaseString(plan.approve.String(), plan.token.Decimals) + " " + plan.token.Symbol + "."
	}
	out.Detail += " Target " + plan.target.Checksum() + "."
	// Keep the exact calls and fee quotes in the normal call review and tracking records.
	reviews := make([]execution.CallReview, len(calls))
	var total attempt.FeeQuote
	for i, fee := range result.Fees {
		q := attempt.FeeQuote{GasLimit: fee.GasLimit}
		q.MaxFee, err = core.UnitsFromBigInt(fee.MaxFee)
		if err != nil {
			return reviewedMorphoDraft{}, err
		}
		q.PriorityFee, err = core.UnitsFromBigInt(fee.PriorityFee)
		if err != nil {
			return reviewedMorphoDraft{}, err
		}
		if q.GasLimit < walletbridge.MinCallGasLimit || q.GasLimit > walletbridge.MaxCallGasLimit || q.MaxFee.IsZero() {
			return reviewedMorphoDraft{}, sim.ErrGasCap
		}
		total.GasLimit += q.GasLimit
		if q.MaxFee.Cmp(total.MaxFee) > 0 {
			total.MaxFee = q.MaxFee
		}
		if q.PriorityFee.Cmp(total.PriorityFee) > 0 {
			total.PriorityFee = q.PriorityFee
		}
		reviews[i] = execution.CallReview{ID: id, Kind: execution.CallDefi, Payload: out.Calls[i],
			Decoded: &decode.DefiCall{Kind: decode.DefiKind(calls[i].summary.Kind), Target: out.Calls[i].To},
			Nonce:   nonce, Head: head, Quote: q, GasLimit: result.GasLimits[i], CreatedAt: now}
	}
	effects := sim.CallsResult{Mode: result.Mode, BlockNumber: result.BlockNumber, BlockHash: result.BlockHash}
	if len(reviews) == 1 {
		out.Review.Call = reviews[0]
		out.Review.Call.Effects = effects
	} else {
		batch, err := build.Batch(core.Sepolia, owner, out.Calls)
		if err != nil {
			return reviewedMorphoDraft{}, err
		}
		out.Review.Batch = &execution.CallBatchReview{ID: id, Calls: reviews, Effects: effects, Payload: batch,
			Nonce: nonce, Head: head, Quote: total, CreatedAt: now}
	}
	return out, nil
}

func sameMorphoCalls(expected, actual []chain.Payload) bool {
	if len(expected) != len(actual) {
		return false
	}
	for i, call := range expected {
		if call.Hash() != actual[i].Hash() {
			return false
		}
	}
	return true
}
