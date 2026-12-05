package grants

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/preflight"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/permission"
	"accesslayer/internal/session"
)

// DefaultExpiryMargin is the safety margin before grant expiration.
const DefaultExpiryMargin uint64 = 300

var (
	// ErrIntentNotExact indicates delegated execution was requested for a non-Exact Layer 4 tier.
	ErrIntentNotExact = errors.New("grants: delegated execution strictly requires Layer 4 Exact intent tier")
	// ErrPerPaymentExceeded indicates payment amount exceeded the grant's Go-enforced PerPayment cap.
	ErrPerPaymentExceeded = errors.New("grants: payment exceeds grant per-payment cap")
	// ErrAllowanceExceeded indicates payment amount exceeded remaining grant allowance.
	ErrAllowanceExceeded = errors.New("grants: payment exceeds remaining grant allowance")
	// ErrGrantExpired indicates the grant has expired or entered its expiry safety margin.
	ErrGrantExpired = errors.New("grants: grant is expired")
	// ErrGrantNotStarted indicates the grant start timestamp has not been reached yet.
	ErrGrantNotStarted = errors.New("grants: grant has not started")
	// ErrGrantInactive indicates the grant is disabled on-chain, nonce-invalidated, or owner is not EIP-7702 delegated.
	ErrGrantInactive = errors.New("grants: grant is inactive on-chain")
	// ErrPermissionDenied indicates Layer 6 permission.Evaluate refused delegated execution.
	ErrPermissionDenied = errors.New("grants: delegated permission denied")
	// ErrRedemptionMismatch indicates independent decode.CompareRedemption disagreed with the built payload.
	ErrRedemptionMismatch = errors.New("grants: redemption failed independent decode verification")
)

// ExecutorConfig configures a Layer 7 delegated grant Executor.
type ExecutorConfig struct {
	Reader       *read.Reader
	Registry     registry.Registry
	Simulator    sim.Simulator
	Signer       *session.Signer
	Clock        func() time.Time
	ExpiryMargin *uint64
}

// Executor runs single grant redemptions (DT-36) and periodic grant batching
// with single-grant fallback (DT-39).
type Executor struct {
	reader       *read.Reader
	registry     registry.Registry
	sim          sim.Simulator
	signer       *session.Signer
	clock        func() time.Time
	expiryMargin uint64
}

// NewExecutor creates a validated grant Executor.
func NewExecutor(cfg ExecutorConfig) (*Executor, error) {
	if cfg.Reader == nil || cfg.Simulator == nil || cfg.Signer == nil {
		return nil, fmt.Errorf("%w: reader, simulator, and signer are required", ErrInvalidGrant)
	}
	if err := cfg.Registry.ChainID.Validate(); err != nil {
		return nil, err
	}
	if cfg.Reader.ChainID() != cfg.Registry.ChainID {
		return nil, fmt.Errorf("%w: reader chain %d != registry chain %d", ErrInvalidGrant, uint64(cfg.Reader.ChainID()), uint64(cfg.Registry.ChainID))
	}
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}
	margin := DefaultExpiryMargin
	if cfg.ExpiryMargin != nil {
		margin = *cfg.ExpiryMargin
	}
	return &Executor{
		reader:       cfg.Reader,
		registry:     cfg.Registry,
		sim:          cfg.Simulator,
		signer:       cfg.Signer,
		clock:        clock,
		expiryMargin: margin,
	}, nil
}

// SingleRequest carries all verified inputs required to execute one payment
// under an owner-signed MetaMask Delegation Framework v1.3.0 grant.
type SingleRequest struct {
	RecordID         string
	Revision         uint64
	Grant            VerifiedGrant
	Payment          chain.Payment
	SecretRef        string
	RiskHash         [32]byte
	IntentEvidence   [32]byte
	IntentMatched    bool
	IntentExactTier  bool
	RiskConfirmed    bool
	ContactUnchanged bool
	TrackedSpent     *core.Units // optional settled spend from the local ledger
	FeeCapWei        *big.Int
	CorrelationID    core.CorrelationID
}

// SingleResult captures the verified payload, simulation, policy decision, and
// broadcast outcome of ExecuteSingle.
type SingleResult struct {
	GrantID      string
	Payload      chain.Payload
	OnchainState OnchainState
	Simulation   sim.Result
	Decision     permission.Decision
	Broadcast    session.BroadcastResult
}

// ExecuteSingle strictly enforces:
//  1. Layer 4 Exact intent tier (IntentExactTier == true),
//  2. Go-enforced ETH PerPayment and remaining Total caps (MetaMask Delegation
//     Framework v1.3.0 enforces cumulative period/allowance caps on-chain via
//     NativeTokenPeriodTransferEnforcer, while ETH PerPayment is enforced in Go
//     per internal/chain/build/delegation.go),
//  3. Grant start/expiry window and live on-chain enforcer state (disabled, nonce, available, EIP-7702 code),
//  4. build.Redeem + independent decode.Redeem + decode.CompareRedemption verification,
//  5. preflight.CheckRedemption + sim.SimulateRedemption (Funder = owner),
//  6. Layer 6 permission.Evaluate(permission.Delegated, ...) + Decision.Matches,
//  7. Strict EIP-1559 signing and PurposeBroadcast via internal/session.
func (e *Executor) ExecuteSingle(ctx context.Context, req SingleRequest) (SingleResult, error) {
	if e == nil {
		return SingleResult{}, ErrInvalidGrant
	}
	// 1. Strict Layer 4 Exact tier requirement.
	if !req.IntentExactTier {
		return SingleResult{}, ErrIntentNotExact
	}

	vg := req.Grant
	g := vg.Grant
	if err := vg.validate(e.registry); err != nil {
		return SingleResult{}, fmt.Errorf("%w: %w", ErrInvalidGrant, err)
	}
	if vg.ChainID != e.registry.ChainID || req.Payment.ChainID != e.registry.ChainID {
		return SingleResult{}, fmt.Errorf("%w: chain mismatch", ErrInvalidGrant)
	}
	if req.Payment.From != g.Owner || req.Payment.Token != g.Token || !slices.Contains(g.Recipients, req.Payment.To) {
		return SingleResult{}, fmt.Errorf("%w: payment does not match grant owner, token, or recipients", ErrInvalidGrant)
	}
	if req.Payment.Amount.IsZero() {
		return SingleResult{}, fmt.Errorf("%w: zero payment amount", ErrInvalidGrant)
	}

	// 2. Enforce grant start/expiry and Go-side PerPayment + remaining Total caps BEFORE any network/signing work.
	now := e.clock()
	nowUnix := uint64(0)
	if u := now.Unix(); u > 0 {
		nowUnix = uint64(u)
	}
	if nowUnix < g.Start {
		return SingleResult{}, ErrGrantNotStarted
	}
	if nowUnix >= g.Expiry || (g.Expiry > e.expiryMargin && nowUnix+e.expiryMargin >= g.Expiry) {
		return SingleResult{}, ErrGrantExpired
	}

	// Go-enforced ETH PerPayment cap (explicitly enforced in Go per build/delegation.go,
	// because NativeTokenPeriodTransferEnforcer enforces cumulative allowance only).
	if !g.PerPayment.IsZero() && req.Payment.Amount.Cmp(g.PerPayment) > 0 {
		return SingleResult{}, fmt.Errorf("%w: amount %s > perPayment %s", ErrPerPaymentExceeded, req.Payment.Amount.String(), g.PerPayment.String())
	}

	// Enforce Go-side cumulative cap for allowance grants before touching chain.
	goRemaining, err := e.computeGoRemaining(vg, req.TrackedSpent)
	if err != nil {
		return SingleResult{}, err
	}
	if req.Payment.Amount.Cmp(goRemaining) > 0 {
		return SingleResult{}, fmt.Errorf("%w: amount %s > remaining %s", ErrAllowanceExceeded, req.Payment.Amount.String(), goRemaining.String())
	}

	// 3. Verify local Keychain session delegate matches the grant's Session.
	localSigner, err := e.signer.Keys().AddressWithRef(ctx, vg.ChainID, g.Owner, req.SecretRef)
	if err != nil {
		return SingleResult{}, err
	}
	if localSigner != g.Session {
		return SingleResult{}, fmt.Errorf("%w: local session key does not match grant delegate", ErrPermissionDenied)
	}

	// 4. Build payment & redemption payloads, then independently decode and compare.
	payPayload, err := build.Transfer(req.Payment)
	if err != nil {
		return SingleResult{}, err
	}
	if diffs := decode.Compare(payPayload, req.Payment); len(diffs) != 0 {
		return SingleResult{}, fmt.Errorf("%w: transfer diffs %v", ErrRedemptionMismatch, diffs)
	}
	redeemPayload, err := build.Redeem(g, vg.Delegation, payPayload)
	if err != nil {
		return SingleResult{}, err
	}
	if err := verifySingleRedemptionPayload(vg, req.Payment, redeemPayload); err != nil {
		return SingleResult{}, err
	}

	// 5. Read fresh pinned on-chain grant state (disabled, nonce, available, EIP-7702 code).
	state, err := ReadGrantState(ctx, e.reader, vg, e.clock)
	if err != nil {
		return SingleResult{}, err
	}
	if !state.Active() {
		return SingleResult{}, ErrGrantInactive
	}
	if state.Head.TimeUnix < g.Start {
		return SingleResult{}, ErrGrantNotStarted
	}
	if state.Head.TimeUnix >= g.Expiry || (g.Expiry > e.expiryMargin && state.Head.TimeUnix+e.expiryMargin >= g.Expiry) {
		return SingleResult{}, ErrGrantExpired
	}

	// Effective remaining is min(onchainAvailable, goRemaining).
	effRemaining := state.Available
	if goRemaining.Cmp(effRemaining) < 0 {
		effRemaining = goRemaining
	}
	if req.Payment.Amount.Cmp(effRemaining) > 0 {
		return SingleResult{}, fmt.Errorf("%w: amount %s > available %s", ErrAllowanceExceeded, req.Payment.Amount.String(), effRemaining.String())
	}

	// 6. Preflight + Simulation with Funder = owner.
	prep, err := preflight.CheckRedemption(ctx, e.reader, e.registry, []preflight.RedemptionInput{{
		Grant:      g,
		Delegation: vg.Delegation,
		Payment:    req.Payment,
	}})
	if err != nil {
		return SingleResult{}, err
	}
	if !prep.AllOwnersDelegated {
		return SingleResult{}, ErrOwnerNotDelegated
	}
	if prep.Payload.Hash() != redeemPayload.Hash() {
		return SingleResult{}, fmt.Errorf("%w: preflight payload hash mismatch", ErrRedemptionMismatch)
	}

	simRes, err := e.sim.SimulateRedemption(ctx, sim.RedemptionRequest{
		Payments:      []chain.Payment{req.Payment},
		Prepared:      prep,
		Registry:      e.registry,
		Funder:        g.Owner,
		FeeCapWei:     req.FeeCapWei,
		CorrelationID: req.CorrelationID,
	})
	if err != nil {
		return SingleResult{}, err
	}
	if len(simRes.Differences) > 0 {
		return SingleResult{}, fmt.Errorf("%w: %d unexpected simulation differences", sim.ErrEffects, len(simRes.Differences))
	}

	// Re-read the grant after preflight and simulation, which can outlast the
	// permission layer's 30 s freshness bound (maxGrantAge), notably over Tor.
	if state, err = ReadGrantState(ctx, e.reader, vg, e.clock); err != nil {
		return SingleResult{}, err
	}
	if !state.Active() {
		return SingleResult{}, fmt.Errorf("%w: %s", ErrGrantInactive, state.inactiveReason())
	}
	if state.Head.TimeUnix < g.Start {
		return SingleResult{}, ErrGrantNotStarted
	}
	if state.Head.TimeUnix >= g.Expiry || (g.Expiry > e.expiryMargin && state.Head.TimeUnix+e.expiryMargin >= g.Expiry) {
		return SingleResult{}, ErrGrantExpired
	}
	effRemaining = state.Available
	if goRemaining.Cmp(effRemaining) < 0 {
		effRemaining = goRemaining
	}
	if req.Payment.Amount.Cmp(effRemaining) > 0 {
		return SingleResult{}, fmt.Errorf("%w: amount %s > available %s", ErrAllowanceExceeded, req.Payment.Amount.String(), effRemaining.String())
	}

	// 7. Bind execution to the validated record and risk review.
	if req.RecordID == "" || req.Revision == 0 || req.RiskHash == ([32]byte{}) {
		return SingleResult{}, ErrPermissionDenied
	}
	permGrant := ToPermissionGrant(vg, state, effRemaining)
	permIn := permission.Input{
		Mode:               permission.Delegated,
		Payment:            req.Payment,
		RecordID:           req.RecordID,
		Revision:           req.Revision,
		PayloadHash:        redeemPayload.Hash(),
		RiskHash:           req.RiskHash,
		IntentMatched:      req.IntentMatched,
		IntentExactTier:    req.IntentExactTier,
		SimulationPassed:   true,
		RiskConfirmed:      req.RiskConfirmed,
		ContactUnchanged:   req.ContactUnchanged,
		Now:                e.clock(),
		LocalSessionSigner: localSigner,
		Grant:              &permGrant,
	}
	decision := permission.Evaluate(permIn)
	if decision.Outcome != permission.GrantEligible || !decision.Matches(permIn) {
		return SingleResult{}, fmt.Errorf("%w: %s", ErrPermissionDenied, decision.Reason)
	}

	// 8. Sign & broadcast strictly via internal/session (*rpc.BroadcastClient / PurposeBroadcast).
	maxFee, tipFee, err := reviewedFees(simRes)
	if err != nil {
		return SingleResult{}, err
	}
	var allowance *session.AllowanceSpend
	if KindOf(g) == KindAllowance {
		allowance = &session.AllowanceSpend{GrantHash: vg.DelegationHash, Amount: req.Payment.Amount, Limit: effRemaining}
	}
	bcast, err := e.signer.SignAndBroadcastRedemption(ctx, session.RedemptionTxRequest{
		Owner:               g.Owner,
		SecretRef:           req.SecretRef,
		RecordID:            req.RecordID,
		GrantIDs:            []string{vg.ID},
		DispatchKeys:        []string{"record:" + req.RecordID},
		IntentEvidence:      req.IntentEvidence,
		Allowance:           allowance,
		ApprovalPayloadHash: redeemPayload.Hash(),
		Payload:             redeemPayload,
		GasLimit:            simRes.Fees.GasLimit,
		MaxFee:              maxFee,
		PriorityFee:         tipFee,
		FeeCapWei:           req.FeeCapWei,
	})
	if errors.Is(err, session.ErrPendingAllowance) {
		return SingleResult{}, ErrAllowanceExceeded
	}

	return SingleResult{
		GrantID:      vg.ID,
		Payload:      redeemPayload,
		OnchainState: state,
		Simulation:   simRes,
		Decision:     decision,
		Broadcast:    bcast,
	}, err
}

// PayDueRequest specifies the owner and verified periodic grants evaluated in
// one DT-39 PayDue pass.
type PayDueRequest struct {
	Owner     core.Address
	SecretRef string
	Grants    []VerifiedGrant
	// RiskApprovals binds each user-enabled schedule to its delegation hash.
	// Supply only locally confirmed approvals whose contact binding is current.
	RiskApprovals map[[32]byte][32]byte
	FeeCapWei     *big.Int
	CorrelationID core.CorrelationID
	// Yield, when set, is asked once after the on-chain checks and before any
	// simulation or transaction. Returning true stops the pass with ErrYielded and
	// nothing sent, so a waiting user action can run first.
	Yield func() bool
}

// ErrYielded reports a PayDue pass that stopped before sending anything because
// PayDueRequest.Yield asked it to.
var ErrYielded = errors.New("grants: pay-due pass yielded to a user action")

// PaidGrantResult captures the outcome for one due periodic grant inside PayDue.
type PaidGrantResult struct {
	GrantID    string
	Period     uint64
	Payment    chain.Payment
	Batched    bool
	BatchIndex int
	TxHash     [32]byte
	Nonce      uint64
	Payload    chain.Payload
	Simulation sim.Result
	Broadcast  session.BroadcastResult
	Err        error
}

// PayDueResult summarizes one PayDue periodic grant pass, including whether a
// batch simulation refused and cleanly fell back to individual executions.
type PayDueResult struct {
	Head               read.Head
	BatchTxCount       int
	SingleTxCount      int
	BatchFallbackUsed  bool
	BatchFallbackError error
	Paid               []PaidGrantResult
	SkippedGrantIDs    []string
	// SkipReasons says why each skipped grant was not paid, by grant ID.
	SkipReasons map[string]string
}

func (r *PayDueResult) skip(id, reason string) {
	r.SkippedGrantIDs = append(r.SkippedGrantIDs, id)
	if r.SkipReasons == nil {
		r.SkipReasons = make(map[string]string)
	}
	r.SkipReasons[id] = reason
}

type dueGrant struct {
	vg      VerifiedGrant
	period  uint64
	state   OnchainState
	payment chain.Payment
	payPl   chain.Payload
	want    decode.Expected
	key     string
	risk    [32]byte
}

// DuePreview summarizes the read-only on-chain check and simulation of one due
// periodic grant before user confirmation.
type DuePreview struct {
	Grant      VerifiedGrant
	Period     uint64
	Payment    chain.Payment
	Batched    bool
	Simulation sim.Result
	FeeWei     *big.Int
	Err        error
}

// PayDuePreview summarizes a dry-run simulation pass of due periodic grants
// without signing or broadcasting any transaction.
type PayDuePreview struct {
	Head            read.Head
	Due             []DuePreview
	TotalFeeWei     *big.Int
	SimulationMode  sim.Mode
	SkippedGrantIDs []string
	SkipReasons     map[string]string
}

func simFeeWei(res sim.Result) *big.Int {
	if res.Fees.GasLimit == 0 || res.Fees.MaxFee == nil || res.Fees.MaxFee.Sign() <= 0 {
		return big.NewInt(0)
	}
	return new(big.Int).Mul(new(big.Int).SetUint64(res.Fees.GasLimit), res.Fees.MaxFee)
}

func (e *Executor) collectDue(ctx context.Context, req PayDueRequest) (core.Address, []dueGrant, PayDueResult, error) {
	if e == nil {
		return core.Address{}, nil, PayDueResult{}, ErrInvalidGrant
	}
	if req.Owner.IsZero() {
		return core.Address{}, nil, PayDueResult{}, fmt.Errorf("%w: zero owner", ErrInvalidGrant)
	}
	localSigner, err := e.signer.Keys().AddressWithRef(ctx, e.registry.ChainID, req.Owner, req.SecretRef)
	if err != nil {
		return core.Address{}, nil, PayDueResult{}, err
	}

	var candidates []VerifiedGrant
	var out PayDueResult
	seen := make(map[[32]byte]bool)
	for _, vg := range req.Grants {
		switch {
		case KindOf(vg.Grant) != KindPeriodic:
			out.skip(vg.ID, "not a periodic grant")
			continue
		case vg.ChainID != e.registry.ChainID:
			out.skip(vg.ID, "grant is for another chain")
			continue
		case vg.Grant.Owner != req.Owner:
			out.skip(vg.ID, "grant owner is not the connected wallet")
			continue
		case vg.Grant.Session != localSigner:
			out.skip(vg.ID, "grant delegate is not this app's Keychain session key")
			continue
		case req.RiskApprovals[vg.DelegationHash] == ([32]byte{}):
			out.skip(vg.ID, "no local approval for this schedule")
			continue
		case seen[vg.DelegationHash]:
			out.skip(vg.ID, "duplicate delegation")
			continue
		case vg.validate(e.registry) != nil:
			out.skip(vg.ID, "grant failed validation")
			continue
		}
		seen[vg.DelegationHash] = true
		candidates = append(candidates, vg)
	}
	if len(candidates) == 0 {
		return localSigner, nil, out, nil
	}

	states, err := ReadGrantsState(ctx, e.reader, req.Owner, candidates, e.clock)
	if err != nil {
		return core.Address{}, nil, PayDueResult{}, err
	}
	out.Head = states[0].Head

	var due []dueGrant
	for i, vg := range candidates {
		st := states[i]
		g := vg.Grant
		if !st.Active() {
			out.skip(vg.ID, fmt.Sprintf("grant inactive on-chain (%s)", st.inactiveReason()))
			continue
		}
		if st.Available.Cmp(g.PeriodAmount) < 0 {
			out.skip(vg.ID, fmt.Sprintf("this period already spent on-chain (available %s < %s)", st.Available.String(), g.PeriodAmount.String()))
			continue
		}
		if st.Head.TimeUnix < g.Start || st.Head.TimeUnix >= g.Expiry ||
			(g.Expiry > e.expiryMargin && st.Head.TimeUnix+e.expiryMargin >= g.Expiry) {
			out.skip(vg.ID, "outside the grant window at the chain head")
			continue
		}
		period := (st.Head.TimeUnix - g.Start) / g.PeriodSeconds
		key := fmt.Sprintf("period:%x:%d", vg.DelegationHash, period)
		dispatched, err := e.signer.Nonces().HasDispatchKey(ctx, vg.ChainID, localSigner, key)
		if err != nil {
			return core.Address{}, nil, out, err
		}
		if dispatched {
			out.skip(vg.ID, fmt.Sprintf("period %d already sent", period))
			continue
		}
		tok, err := resolveGrantToken(e.registry, g)
		if err != nil {
			out.skip(vg.ID, "grant token is not in the registry")
			continue
		}
		pay := chain.Payment{
			ChainID:  vg.ChainID,
			From:     g.Owner,
			To:       g.Recipients[0],
			Asset:    tok.Symbol,
			Token:    tok.Address,
			Amount:   g.PeriodAmount,
			Decimals: tok.Decimals,
		}
		payPl, err := build.Transfer(pay)
		if err != nil || len(decode.Compare(payPl, pay)) != 0 {
			out.skip(vg.ID, "payment payload failed its decode check")
			continue
		}
		due = append(due, dueGrant{
			vg:      vg,
			period:  period,
			state:   st,
			payment: pay,
			payPl:   payPl,
			key:     key,
			risk:    req.RiskApprovals[vg.DelegationHash],
			want: decode.Expected{
				Native:    tok.IsNative(),
				Token:     tok.Address,
				Recipient: pay.To,
				Amount:    pay.Amount,
			},
		})
	}
	return localSigner, due, out, nil
}

// PreviewDue checks live on-chain grant state and simulates every due periodic
// schedule without signing or broadcasting any transaction, so interactive PayDue
// can display verified simulation results and estimated fees before confirmation.
func (e *Executor) PreviewDue(ctx context.Context, req PayDueRequest) (PayDuePreview, error) {
	localSigner, due, collected, err := e.collectDue(ctx, req)
	if err != nil {
		return PayDuePreview{}, err
	}
	preview := PayDuePreview{
		Head:            collected.Head,
		TotalFeeWei:     big.NewInt(0),
		SkippedGrantIDs: collected.SkippedGrantIDs,
		SkipReasons:     collected.SkipReasons,
	}
	for len(due) >= build.MinBatch {
		n := min(len(due), build.MaxBatch)
		chunk := due[:n]
		simRes, batchErr := e.simulateDueBatch(ctx, req, localSigner, chunk)
		if batchErr != nil {
			break
		}
		fee := simFeeWei(simRes)
		preview.TotalFeeWei.Add(preview.TotalFeeWei, fee)
		if preview.SimulationMode == "" {
			preview.SimulationMode = simRes.Mode
		}
		for _, item := range chunk {
			preview.Due = append(preview.Due, DuePreview{
				Grant:      item.vg,
				Period:     item.period,
				Payment:    item.payment,
				Batched:    true,
				Simulation: simRes,
				FeeWei:     new(big.Int).Set(fee),
			})
		}
		due = due[n:]
	}
	for _, item := range due {
		simRes, simErr := e.simulateDueSingle(ctx, req, localSigner, item)
		entry := DuePreview{
			Grant:      item.vg,
			Period:     item.period,
			Payment:    item.payment,
			Simulation: simRes,
			Err:        simErr,
		}
		if simErr == nil {
			fee := simFeeWei(simRes)
			entry.FeeWei = fee
			preview.TotalFeeWei.Add(preview.TotalFeeWei, fee)
			if preview.SimulationMode == "" {
				preview.SimulationMode = simRes.Mode
			}
		}
		preview.Due = append(preview.Due, entry)
	}
	return preview, nil
}

func (e *Executor) simulateDueBatch(ctx context.Context, req PayDueRequest, localSigner core.Address, chunk []dueGrant) (sim.Result, error) {
	n := len(chunk)
	buildInputs := make([]build.Redemption, n)
	prepInputs := make([]preflight.RedemptionInput, n)
	payments := make([]chain.Payment, n)
	storedDels := make([]decode.Delegation, n)
	for i, item := range chunk {
		stored, err := decodedStoredDelegation(item.vg.Delegation)
		if err != nil {
			return sim.Result{}, err
		}
		storedDels[i] = stored
		buildInputs[i] = build.Redemption{Grant: item.vg.Grant, Delegation: item.vg.Delegation, Payment: item.payPl}
		prepInputs[i] = preflight.RedemptionInput{Grant: item.vg.Grant, Delegation: item.vg.Delegation, Payment: item.payment}
		payments[i] = item.payment
	}
	batchPayload, err := build.RedeemBatch(buildInputs)
	if err != nil {
		return sim.Result{}, err
	}
	decodedReds, err := decode.RedeemAll(batchPayload.Data)
	if err != nil || len(decodedReds) != n {
		return sim.Result{}, fmt.Errorf("%w: batch decode failed", ErrRedemptionMismatch)
	}
	dmAddr := registry.FrameworkAddress(registry.DelegationManager)
	if batchPayload.To != dmAddr || !batchPayload.Value.IsZero() || batchPayload.From != localSigner {
		return sim.Result{}, fmt.Errorf("%w: batch payload header mismatch", ErrRedemptionMismatch)
	}
	for i := range n {
		if diffs := decode.CompareRedemption(decodedReds[i], storedDels[i], chunk[i].want); len(diffs) != 0 {
			return sim.Result{}, fmt.Errorf("%w: batch leg %d diffs %v", ErrRedemptionMismatch, i, diffs)
		}
		if err := e.checkSchedule(chunk[i], batchPayload.Hash(), localSigner); err != nil {
			return sim.Result{}, err
		}
	}
	prep, err := preflight.CheckRedemption(ctx, e.reader, e.registry, prepInputs)
	if err != nil {
		return sim.Result{}, err
	}
	if !prep.AllOwnersDelegated {
		return sim.Result{}, ErrOwnerNotDelegated
	}
	if prep.Payload.Hash() != batchPayload.Hash() {
		return sim.Result{}, fmt.Errorf("%w: preflight batch hash mismatch", ErrRedemptionMismatch)
	}
	batchSim, ok := e.sim.(interface {
		SimulateRedemptionBatch(context.Context, sim.RedemptionRequest) (sim.Result, error)
	})
	if !ok {
		return sim.Result{}, sim.ErrInvalidRequest
	}
	simRes, err := batchSim.SimulateRedemptionBatch(ctx, sim.RedemptionRequest{
		Payments: payments, Prepared: prep, Registry: e.registry, Funder: req.Owner,
		FeeCapWei: req.FeeCapWei, CorrelationID: req.CorrelationID,
	})
	if err != nil {
		return sim.Result{}, err
	}
	if len(simRes.Differences) > 0 {
		return sim.Result{}, fmt.Errorf("%w: %d unexpected batch simulation differences", sim.ErrEffects, len(simRes.Differences))
	}
	if _, _, err := reviewedFees(simRes); err != nil {
		return sim.Result{}, err
	}
	return simRes, nil
}

func (e *Executor) simulateDueSingle(ctx context.Context, req PayDueRequest, localSigner core.Address, item dueGrant) (sim.Result, error) {
	redeemPayload, err := build.Redeem(item.vg.Grant, item.vg.Delegation, item.payPl)
	if err != nil {
		return sim.Result{}, err
	}
	if err := verifySingleRedemptionPayload(item.vg, item.payment, redeemPayload); err != nil {
		return sim.Result{}, err
	}
	if err := e.checkSchedule(item, redeemPayload.Hash(), localSigner); err != nil {
		return sim.Result{}, err
	}
	prep, err := preflight.CheckRedemption(ctx, e.reader, e.registry, []preflight.RedemptionInput{{
		Grant: item.vg.Grant, Delegation: item.vg.Delegation, Payment: item.payment,
	}})
	if err != nil {
		return sim.Result{}, err
	}
	if !prep.AllOwnersDelegated {
		return sim.Result{}, ErrOwnerNotDelegated
	}
	simRes, err := e.sim.SimulateRedemption(ctx, sim.RedemptionRequest{
		Payments: []chain.Payment{item.payment}, Prepared: prep, Registry: e.registry,
		Funder: req.Owner, FeeCapWei: req.FeeCapWei, CorrelationID: req.CorrelationID,
	})
	if err != nil {
		return sim.Result{}, err
	}
	if len(simRes.Differences) > 0 {
		return sim.Result{}, fmt.Errorf("%w: %d unexpected simulation differences", sim.ErrEffects, len(simRes.Differences))
	}
	if _, _, err := reviewedFees(simRes); err != nil {
		return sim.Result{}, err
	}
	return simRes, nil
}

// PayDue executes DT-39 periodic grant batching for one owner:
//   - Filters verified periodic grants that are currently due on-chain,
//   - Collects 2 to 10 due grants into one atomic build.RedeemBatch call,
//   - Verifies every leg via decode.RedeemAll + decode.CompareRedemption,
//   - Runs preflight.CheckRedemption + sim.SimulateRedemptionBatch(Funder = owner),
//   - Signs and broadcasts once via internal/session;
//   - If batch preflight or batch simulation refuses, cleanly falls back to
//     executing each eligible grant individually (batching.md:136).
func (e *Executor) PayDue(ctx context.Context, req PayDueRequest) (PayDueResult, error) {
	localSigner, due, out, err := e.collectDue(ctx, req)
	if err != nil {
		return out, err
	}
	if len(due) == 0 {
		return out, nil
	}

	if len(due) > 0 && req.Yield != nil && req.Yield() {
		return out, ErrYielded
	}

	// Process 2..10 due grants in atomic batches; fall back to individual
	// execution whenever batch preflight or batch simulation refuses.
	for len(due) >= build.MinBatch {
		n := min(len(due), build.MaxBatch)
		chunk := due[:n]
		batchPaid, fallbackErr, fatalErr := e.tryPayBatch(ctx, req, localSigner, chunk)
		if fatalErr != nil {
			out.Paid = append(out.Paid, batchPaid...)
			return out, fatalErr
		}
		if fallbackErr != nil {
			out.BatchFallbackUsed = true
			out.BatchFallbackError = fallbackErr
			break
		}
		out.BatchTxCount++
		out.Paid = append(out.Paid, batchPaid...)
		due = due[n:]
	}

	// Execute remaining single grant (or all grants after batch simulation refusal).
	for _, item := range due {
		res := e.paySingleDue(ctx, req, localSigner, item)
		if res.Err == nil {
			out.SingleTxCount++
		}
		out.Paid = append(out.Paid, res)
	}

	return out, nil
}

func (e *Executor) tryPayBatch(
	ctx context.Context,
	req PayDueRequest,
	localSigner core.Address,
	chunk []dueGrant,
) (paid []PaidGrantResult, fallbackErr error, fatalErr error) {
	n := len(chunk)
	buildInputs := make([]build.Redemption, n)
	prepInputs := make([]preflight.RedemptionInput, n)
	payments := make([]chain.Payment, n)
	storedDels := make([]decode.Delegation, n)

	for i, item := range chunk {
		stored, err := decodedStoredDelegation(item.vg.Delegation)
		if err != nil {
			return nil, err, nil
		}
		storedDels[i] = stored
		buildInputs[i] = build.Redemption{
			Grant:      item.vg.Grant,
			Delegation: item.vg.Delegation,
			Payment:    item.payPl,
		}
		prepInputs[i] = preflight.RedemptionInput{
			Grant:      item.vg.Grant,
			Delegation: item.vg.Delegation,
			Payment:    item.payment,
		}
		payments[i] = item.payment
	}

	batchPayload, err := build.RedeemBatch(buildInputs)
	if err != nil {
		return nil, err, nil
	}
	decodedReds, err := decode.RedeemAll(batchPayload.Data)
	if err != nil || len(decodedReds) != n {
		return nil, fmt.Errorf("%w: batch decode failed", ErrRedemptionMismatch), nil
	}
	dmAddr := registry.FrameworkAddress(registry.DelegationManager)
	if batchPayload.To != dmAddr || !batchPayload.Value.IsZero() || batchPayload.From != localSigner {
		return nil, fmt.Errorf("%w: batch payload header mismatch", ErrRedemptionMismatch), nil
	}
	for i := range n {
		if diffs := decode.CompareRedemption(decodedReds[i], storedDels[i], chunk[i].want); len(diffs) != 0 {
			return nil, fmt.Errorf("%w: batch leg %d diffs %v", ErrRedemptionMismatch, i, diffs), nil
		}
	}

	prep, err := preflight.CheckRedemption(ctx, e.reader, e.registry, prepInputs)
	if err != nil {
		return nil, err, nil
	}
	if !prep.AllOwnersDelegated {
		return nil, ErrOwnerNotDelegated, nil
	}
	if prep.Payload.Hash() != batchPayload.Hash() {
		return nil, fmt.Errorf("%w: preflight batch hash mismatch", ErrRedemptionMismatch), nil
	}

	simReq := sim.RedemptionRequest{
		Payments:      payments,
		Prepared:      prep,
		Registry:      e.registry,
		Funder:        req.Owner,
		FeeCapWei:     req.FeeCapWei,
		CorrelationID: req.CorrelationID,
	}
	batchSim, ok := e.sim.(interface {
		SimulateRedemptionBatch(context.Context, sim.RedemptionRequest) (sim.Result, error)
	})
	if !ok {
		return nil, sim.ErrInvalidRequest, nil
	}
	simRes, err := batchSim.SimulateRedemptionBatch(ctx, simReq)
	if err != nil {
		return nil, err, nil
	}
	if len(simRes.Differences) > 0 {
		return nil, fmt.Errorf("%w: %d unexpected batch simulation differences", sim.ErrEffects, len(simRes.Differences)), nil
	}

	if err := e.refreshDueBatch(ctx, req.Owner, chunk); err != nil {
		return nil, err, nil
	}
	keys := make([]string, 0, n)
	grantIDs := make([]string, 0, n)
	for _, item := range chunk {
		if err := e.checkSchedule(item, batchPayload.Hash(), localSigner); err != nil {
			return nil, err, nil
		}
		keys = append(keys, item.key)
		if item.vg.ID != "" {
			grantIDs = append(grantIDs, item.vg.ID)
		}
	}
	maxFee, tipFee, err := reviewedFees(simRes)
	if err != nil {
		return nil, err, nil
	}
	bcast, err := e.signer.SignAndBroadcastRedemption(ctx, session.RedemptionTxRequest{
		Owner:               req.Owner,
		SecretRef:           req.SecretRef,
		RecordID:            chunk[0].key,
		GrantIDs:            grantIDs,
		DispatchKeys:        keys,
		ApprovalPayloadHash: batchPayload.Hash(),
		Payload:             batchPayload,
		GasLimit:            simRes.Fees.GasLimit,
		MaxFee:              maxFee,
		PriorityFee:         tipFee,
		FeeCapWei:           req.FeeCapWei,
	})
	if err != nil && bcast.TxHash == ([32]byte{}) {
		return nil, nil, err
	}

	paid = make([]PaidGrantResult, n)
	for i, item := range chunk {
		paid[i] = PaidGrantResult{
			GrantID:    item.vg.ID,
			Period:     item.period,
			Payment:    item.payment,
			Batched:    true,
			BatchIndex: i,
			TxHash:     bcast.TxHash,
			Nonce:      bcast.Nonce,
			Payload:    batchPayload,
			Simulation: simRes,
			Broadcast:  bcast,
			Err:        err,
		}
	}
	return paid, nil, err
}

func (e *Executor) paySingleDue(
	ctx context.Context,
	req PayDueRequest,
	localSigner core.Address,
	item dueGrant,
) PaidGrantResult {
	res := PaidGrantResult{
		GrantID: item.vg.ID,
		Period:  item.period,
		Payment: item.payment,
		Batched: false,
	}

	redeemPayload, err := build.Redeem(item.vg.Grant, item.vg.Delegation, item.payPl)
	if err != nil {
		res.Err = err
		return res
	}
	if err := verifySingleRedemptionPayload(item.vg, item.payment, redeemPayload); err != nil {
		res.Err = err
		return res
	}

	prep, err := preflight.CheckRedemption(ctx, e.reader, e.registry, []preflight.RedemptionInput{{
		Grant:      item.vg.Grant,
		Delegation: item.vg.Delegation,
		Payment:    item.payment,
	}})
	if err != nil {
		res.Err = err
		return res
	}
	if !prep.AllOwnersDelegated {
		res.Err = ErrOwnerNotDelegated
		return res
	}

	simRes, err := e.sim.SimulateRedemption(ctx, sim.RedemptionRequest{
		Payments:      []chain.Payment{item.payment},
		Prepared:      prep,
		Registry:      e.registry,
		Funder:        req.Owner,
		FeeCapWei:     req.FeeCapWei,
		CorrelationID: req.CorrelationID,
	})
	if err != nil {
		res.Err = err
		return res
	}
	if len(simRes.Differences) > 0 {
		res.Err = fmt.Errorf("%w: %d unexpected simulation differences", sim.ErrEffects, len(simRes.Differences))
		return res
	}

	if item, err = e.refreshDue(ctx, item); err != nil {
		res.Err = err
		return res
	}
	if err := e.checkSchedule(item, redeemPayload.Hash(), localSigner); err != nil {
		res.Err = err
		return res
	}
	maxFee, tipFee, err := reviewedFees(simRes)
	if err != nil {
		res.Err = err
		return res
	}
	bcast, err := e.signer.SignAndBroadcastRedemption(ctx, session.RedemptionTxRequest{
		Owner:               req.Owner,
		SecretRef:           req.SecretRef,
		RecordID:            item.key,
		GrantIDs:            []string{item.vg.ID},
		DispatchKeys:        []string{item.key},
		ApprovalPayloadHash: redeemPayload.Hash(),
		Payload:             redeemPayload,
		GasLimit:            simRes.Fees.GasLimit,
		MaxFee:              maxFee,
		PriorityFee:         tipFee,
		FeeCapWei:           req.FeeCapWei,
	})
	res.Err = err
	res.TxHash = bcast.TxHash
	res.Nonce = bcast.Nonce
	res.Payload = redeemPayload
	res.Simulation = simRes
	res.Broadcast = bcast
	return res
}

// refreshDue re-reads a due grant's on-chain state right before its
// permission check. Preflight and simulation can outlast the permission
// layer's 30 s freshness bound (maxGrantAge), notably over Tor, and the check
// must judge current state, not the state read before the simulation.
func (e *Executor) refreshDue(ctx context.Context, item dueGrant) (dueGrant, error) {
	st, err := ReadGrantState(ctx, e.reader, item.vg, e.clock)
	if err != nil {
		return item, err
	}
	if err := e.checkDueState(item, st); err != nil {
		return item, err
	}
	item.state = st
	return item, nil
}

// refreshDueBatch is refreshDue for every leg of a batch.
func (e *Executor) refreshDueBatch(ctx context.Context, owner core.Address, chunk []dueGrant) error {
	vgs := make([]VerifiedGrant, len(chunk))
	for i, item := range chunk {
		vgs[i] = item.vg
	}
	states, err := ReadGrantsState(ctx, e.reader, owner, vgs, e.clock)
	if err != nil {
		return err
	}
	if len(states) != len(chunk) {
		return fmt.Errorf("%w: grant state count mismatch", ErrInvalidGrant)
	}
	for i := range chunk {
		if err := e.checkDueState(chunk[i], states[i]); err != nil {
			return err
		}
		chunk[i].state = states[i]
	}
	return nil
}

// checkDueState repeats PayDue's due checks against freshly read state.
func (e *Executor) checkDueState(item dueGrant, st OnchainState) error {
	g := item.vg.Grant
	if !st.Active() {
		return fmt.Errorf("%w: %s", ErrGrantInactive, st.inactiveReason())
	}
	if st.Available.Cmp(g.PeriodAmount) < 0 {
		return fmt.Errorf("%w: this period is already spent on-chain", ErrAllowanceExceeded)
	}
	if st.Head.TimeUnix < g.Start {
		return ErrGrantNotStarted
	}
	if st.Head.TimeUnix >= g.Expiry || (g.Expiry > e.expiryMargin && st.Head.TimeUnix+e.expiryMargin >= g.Expiry) {
		return ErrGrantExpired
	}
	if (st.Head.TimeUnix-g.Start)/g.PeriodSeconds != item.period {
		return fmt.Errorf("%w: the grant period rolled over during the checks; the next pass pays the new period", ErrPermissionDenied)
	}
	return nil
}

func (e *Executor) checkSchedule(item dueGrant, payloadHash [32]byte, localSigner core.Address) error {
	// PayDue derives the payment from authenticated schedule terms. There is no
	// model proposal to interpret or match in this path.
	grant := ToPermissionGrant(item.vg, item.state, item.state.Available)
	input := permission.Input{
		Mode: permission.Delegated, Payment: item.payment, RecordID: item.key,
		Revision: 1, PayloadHash: payloadHash, RiskHash: item.risk,
		IntentMatched: true, IntentExactTier: true, SimulationPassed: true,
		RiskConfirmed: true, ContactUnchanged: true, Now: e.clock(),
		LocalSessionSigner: localSigner, Grant: &grant,
	}
	decision := permission.Evaluate(input)
	if decision.Outcome != permission.GrantEligible || !decision.Matches(input) {
		return fmt.Errorf("%w: %s", ErrPermissionDenied, decision.Reason)
	}
	return nil
}

func reviewedFees(result sim.Result) (core.Units, core.Units, error) {
	maxFee, err := core.UnitsFromBigInt(result.Fees.MaxFee)
	if err != nil || maxFee.IsZero() || result.Fees.GasLimit == 0 {
		return core.Units{}, core.Units{}, session.ErrInvalidRequest
	}
	tip, err := core.UnitsFromBigInt(result.Fees.PriorityFee)
	if err != nil || tip.Cmp(maxFee) > 0 {
		return core.Units{}, core.Units{}, session.ErrInvalidRequest
	}
	return maxFee, tip, nil
}

func (e *Executor) computeGoRemaining(vg VerifiedGrant, settled *core.Units) (core.Units, error) {
	g := vg.Grant
	if g.PeriodSeconds != 0 {
		return g.PeriodAmount, nil
	}
	if settled == nil {
		return g.Total, nil
	}
	if settled.Cmp(g.Total) >= 0 {
		return core.ZeroUnits(), nil
	}
	return core.UnitsFromBigInt(new(big.Int).Sub(g.Total.BigInt(), settled.BigInt()))
}

func verifySingleRedemptionPayload(vg VerifiedGrant, pay chain.Payment, redeemPayload chain.Payload) error {
	dmAddr := registry.FrameworkAddress(registry.DelegationManager)
	if redeemPayload.To != dmAddr || !redeemPayload.Value.IsZero() || redeemPayload.From != vg.Grant.Session {
		return fmt.Errorf("%w: redemption payload header mismatch", ErrRedemptionMismatch)
	}
	decodedRed, err := decode.Redeem(redeemPayload.Data)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRedemptionMismatch, err)
	}
	stored, err := decodedStoredDelegation(vg.Delegation)
	if err != nil {
		return err
	}
	want := decode.Expected{
		Native:    pay.IsNative(),
		Token:     pay.Token,
		Recipient: pay.To,
		Amount:    pay.Amount,
	}
	if diffs := decode.CompareRedemption(decodedRed, stored, want); len(diffs) != 0 {
		return fmt.Errorf("%w: diffs %v", ErrRedemptionMismatch, diffs)
	}
	return nil
}

func decodedStoredDelegation(d build.Delegation) (decode.Delegation, error) {
	ctxBytes, err := build.PermissionContext(d)
	if err != nil {
		return decode.Delegation{}, err
	}
	ds, err := decode.PermissionContext(ctxBytes)
	if err != nil || len(ds) != 1 {
		return decode.Delegation{}, fmt.Errorf("%w: stored delegation failed canonical decode", ErrRedemptionMismatch)
	}
	return ds[0], nil
}
