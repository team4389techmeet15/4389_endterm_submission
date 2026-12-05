package execution

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"maps"
	"math/big"
	"slices"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/observe"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/chain/track"
	"accesslayer/internal/core"
	"accesslayer/internal/walletbridge"

	"github.com/ethereum/go-ethereum/core/types"
)

// ErrInvalidCall means a typed call does not fit the kind it was reviewed as.
var ErrInvalidCall = errors.New("execution: call does not fit its kind")

// MaxSwapDeadline is the longest a swap's deadline may lie after its review. A far
// deadline keeps a signed swap valid at its signed limit for as long as someone holds it
// back (decode.DeadlineWithin).
const MaxSwapDeadline = 30 * time.Minute

// DefaultMaxCallFeeCap bounds the simulated network fee of a single DeFi call or call
// batch (1 ETH) when Coordinator.MaxCallFeeCap is unset, so hostile or broken fee quotes
// cannot pass validQuote tautologically.
var DefaultMaxCallFeeCap = core.UnitsFromUint64(1_000_000_000_000_000_000)

func (c *Coordinator) callFeeCap() core.Units {
	if !c.MaxCallFeeCap.IsZero() {
		return c.MaxCallFeeCap
	}
	return DefaultMaxCallFeeCap
}

// CallActionKind names what a call action does.
type CallActionKind string

const (
	CallRevokeAllowance CallActionKind = "revoke_allowance"
	CallDisableGrant    CallActionKind = "disable_grant"
	CallDefi            CallActionKind = "defi_call"
	CallSequenceStep    CallActionKind = "sequence_step"
)

// CallAction is one stored typed call that the user signs in the wallet. Snapshot
// holds a CallSnapshot. GrantID is set only for disable_grant, and SequenceID and
// StepIndex only for sequence_step. State takes the values of attempt.State.
type CallAction struct {
	ID           string
	ChainID      core.ChainID
	Sender       core.Address
	Nonce        uint64
	Kind         CallActionKind
	GrantID      string
	SequenceID   string
	StepIndex    int
	State        string
	Active       bool
	WatchUntilMs int64
	OperationID  string
	TxHash       [32]byte
	Snapshot     []byte
	CreatedAtMs  int64
	UpdatedAtMs  int64
}

// CallStore keeps call actions. BeginCallAction refuses with ErrDispatchBusy while an
// active payment or call action holds the chain, sender and nonce. ApplyCallAction
// writes after only while the stored row still equals before. A closed call action
// that would track again gets ErrTxClaimed while another payment or call action holds
// its transaction, and ErrDispatchBusy while another one is active at its nonce.
type CallStore interface {
	BeginCallAction(context.Context, CallAction) error
	// DiscardCallAction removes a call action that is still dispatching and was never
	// bound to a wallet operation, so no wallet page ever had it.
	DiscardCallAction(context.Context, string) error
	GetCallAction(context.Context, string) (CallAction, error)
	ApplyCallAction(context.Context, CallAction, CallAction) error
	CallActionForOperation(context.Context, string) (string, error)
}

// CallBridge opens the wallet operations of single typed calls.
type CallBridge interface {
	StartSignCall(context.Context, string, walletbridge.SignCallRequest) (walletbridge.Operation, error)
	StartDisableGrant(context.Context, string, walletbridge.DisableGrantRequest) (walletbridge.Operation, error)
}

// CallReview is one typed call as the user reviews it. A disable_grant review also
// names its grant and the terms the wallet page shows, and a sequence_step review names
// its sequence and its index there.
type CallReview struct {
	ID        string
	Kind      CallActionKind
	Payload   chain.Payload
	Decoded   *decode.DefiCall         `json:",omitempty"`
	GrantID   string                   `json:",omitempty"`
	Terms     *walletbridge.GrantTerms `json:",omitempty"`
	Nonce     uint64
	Head      read.Head
	Quote     attempt.FeeQuote
	GasLimit  uint64
	Decimals  map[core.Address]uint8 `json:",omitempty"`
	Effects   sim.CallsResult
	CreatedAt time.Time
	Sequence  string `json:",omitempty"`
	Step      int    `json:",omitempty"`
	// Expected is what the user expects of a DeFi call (ExpectedEffects).
	Expected *ExpectedEffects `json:",omitempty"`
}

func (r CallReview) RiskHash() [32]byte {
	data, err := json.Marshal(r)
	if err != nil {
		return [32]byte{}
	}
	return sha256.Sum256(data)
}

func (r CallReview) Expired(now time.Time) bool {
	return r.CreatedAt.IsZero() || now.Before(r.CreatedAt) || now.Sub(r.CreatedAt) >= attempt.StaleAfter
}

// CallSnapshot is the Snapshot of a call action: the review the user saw, and what
// tracking has learned since. A batch call action also keeps the batch review and, once
// the wallet could not send it atomically, the state of its one-by-one sequence.
type CallSnapshot struct {
	// MorphoTarget identifies a draft tracked through the atomic Morpho wallet bridge.
	MorphoTarget  core.Address `json:",omitzero"`
	Review        CallReview
	Batch         *CallBatchReview     `json:",omitempty"`
	Sequence      *SequenceState       `json:",omitempty"`
	ObservedNonce *uint64              `json:",omitempty"`
	Observation   *observe.Observation `json:",omitempty"`
	Replacement   *attempt.Replacement `json:",omitempty"`
}

// Targets is the registry role table that typed calls decode against.
func (c *Coordinator) Targets() decode.Targets {
	return decode.NewTargets(c.Protocols, c.Registry)
}

// PrepareCall decodes one typed call, reads the sender's nonce and the decimals of
// its tokens at one pinned head, simulates it on the separate fork, and quotes its
// fees. A revoke and a grant disable must show exactly their effect. A DeFi call goes
// through PrepareDefiCall, which takes the effects the user expects.
func (c *Coordinator) PrepareCall(ctx context.Context, kind CallActionKind, p chain.Payload, targets decode.Targets, now time.Time) (CallReview, error) {
	id, err := core.NewCorrelationID()
	if err != nil {
		return CallReview{}, err
	}
	return c.PrepareCallAs(ctx, string(id), kind, p, targets, now)
}

// PrepareCallAs is PrepareCall with the ID that the review and its call action take, so a
// caller can file the review's own reads under the call action's scope.
func (c *Coordinator) PrepareCallAs(ctx context.Context, id string, kind CallActionKind, p chain.Payload, targets decode.Targets, now time.Time) (CallReview, error) {
	// A sequence step is prepared only inside its sequence (sequence.go).
	if kind == CallSequenceStep || core.CorrelationID(id).Validate() != nil {
		return CallReview{}, ErrInvalidCall
	}
	return c.prepareCall(ctx, id, kind, p, targets, nil, now)
}

// PrepareDefiCall is PrepareCall for one DeFi call, whose simulation must show the
// effects the user expects (checkDefiEffects).
func (c *Coordinator) PrepareDefiCall(ctx context.Context, p chain.Payload, targets decode.Targets, expected ExpectedEffects, now time.Time) (CallReview, error) {
	id, err := core.NewCorrelationID()
	if err != nil {
		return CallReview{}, err
	}
	return c.prepareCall(ctx, string(id), CallDefi, p, targets, &expected, now)
}

// PrepareDefiCallAs is PrepareDefiCall with the ID that the review and its call action
// take, so a caller can file the review's own reads under the call action's scope.
func (c *Coordinator) PrepareDefiCallAs(ctx context.Context, id string, p chain.Payload, targets decode.Targets, expected ExpectedEffects, now time.Time) (CallReview, error) {
	if core.CorrelationID(id).Validate() != nil {
		return CallReview{}, ErrInvalidCall
	}
	return c.prepareCall(ctx, id, CallDefi, p, targets, &expected, now)
}

func (c *Coordinator) prepareCall(ctx context.Context, id string, kind CallActionKind, p chain.Payload, targets decode.Targets, expected *ExpectedEffects, now time.Time) (CallReview, error) {
	if now.IsZero() || c.CallSimulator == nil || p.ChainID != c.Registry.ChainID || p.From.IsZero() {
		return CallReview{}, ErrInvalidCall
	}
	if (kind == CallDefi) != (expected != nil) {
		return CallReview{}, ErrNoExpectedEffects
	}
	if expected != nil && !expected.valid() {
		return CallReview{}, ErrInvalidCall
	}
	review := CallReview{ID: id, Kind: kind, Payload: p, CreatedAt: now, Expected: expected}
	var tokens []core.Address
	switch kind {
	case CallDisableGrant:
		d, err := decode.Disable(p.Data)
		if err != nil || p.To != registry.FrameworkAddress(registry.DelegationManager) || !p.Value.IsZero() || d.Delegator != p.From {
			return CallReview{}, ErrInvalidCall
		}
	case CallRevokeAllowance, CallDefi, CallSequenceStep:
		dc, err := decode.DecodeCall(p, targets)
		if err != nil {
			return CallReview{}, err
		}
		if err := decode.CheckOwnProceeds(dc, p.From); err != nil {
			return CallReview{}, err
		}
		if err := decode.CheckTargets(dc, c.Protocols, c.Registry); err != nil {
			return CallReview{}, err
		}
		if !decode.DeadlineWithin(dc, now, MaxSwapDeadline) {
			return CallReview{}, ErrInvalidCall
		}
		approve := dc.Kind == decode.KindERC20Approve
		// A non-zero approval travels only as an exact pair, in an atomic batch or as a
		// step of the sequence that a refused batch became.
		if kind != CallSequenceStep && ((kind == CallRevokeAllowance) != (approve && dc.Amount.IsZero()) || (kind == CallDefi && approve)) {
			return CallReview{}, ErrInvalidCall
		}
		review.Decoded = &dc
		tokens = callTokens(dc, targets)
	default:
		return CallReview{}, ErrInvalidCall
	}
	head, err := c.Reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
		var err error
		if review.Nonce, err = pass.Nonce(ctx, p.From); err != nil {
			return err
		}
		for _, addr := range tokens {
			tok, ok := c.Registry.ByAddress(addr)
			if !ok {
				return read.ErrToken
			}
			if err := pass.VerifyToken(ctx, c.Registry, tok); err != nil {
				return err
			}
			if review.Decimals == nil {
				review.Decimals = map[core.Address]uint8{}
			}
			review.Decimals[addr] = tok.Decimals
		}
		return nil
	})
	if err != nil {
		return CallReview{}, err
	}
	review.Head = head
	feeCap := c.callFeeCap()
	req := sim.CallsRequest{
		Calls: []chain.Payload{p}, From: p.From, Head: head, Nonce: review.Nonce, Tokens: tokens,
		FeeCapWei: feeCap.BigInt(), NowUnix: uint64(max(now.Unix(), 0)), CorrelationID: core.RefOf(ctx),
	}
	if expected != nil {
		req.Tokens = addTokens(slices.Clone(tokens), expected.tokens())
		req.Credits, req.StETH = expected.Credits, c.steth()
		req.Views = expected.viewCalls()
	}
	result, err := c.CallSimulator.SimulateCalls(ctx, req)
	if err != nil {
		return CallReview{}, reverted(err)
	}
	if result.BlockHash != head.Hash || result.BlockNumber != head.Number || len(result.Fees) != 1 || len(result.GasLimits) != 1 {
		return CallReview{}, ErrReviewChanged
	}
	if expected != nil {
		if err := checkDefiEffects(result, p.From, *expected, req.Calls, nil, c.steth()); err != nil {
			return CallReview{}, err
		}
	} else if !exactEffect(review, result) {
		return CallReview{}, sim.ErrEffects
	}
	review.Effects = result
	review.GasLimit = result.GasLimits[0]
	fees := result.Fees[0]
	review.Quote.GasLimit = fees.GasLimit
	if review.Quote.MaxFee, err = core.UnitsFromBigInt(fees.MaxFee); err != nil {
		return CallReview{}, err
	}
	if review.Quote.PriorityFee, err = core.UnitsFromBigInt(fees.PriorityFee); err != nil {
		return CallReview{}, err
	}
	if !validQuote(review.Quote, feeCap) {
		return CallReview{}, sim.ErrFeeCapExceeded
	}
	if review.GasLimit < walletbridge.MinCallGasLimit || review.GasLimit > walletbridge.MaxCallGasLimit {
		return CallReview{}, sim.ErrGasCap
	}
	return review, nil
}

// exactEffect reports whether a revoke or a grant disable did only what it says: a
// revoke emits one approval of zero for its token and spender, and neither moves a
// token or native value of the sender. A sequence step was checked with its whole batch
// (checkDefiEffects), and its fresh review checks its decoded call and that it simulates.
func exactEffect(review CallReview, res sim.CallsResult) bool {
	from := review.Payload.From
	if review.Kind == CallSequenceStep {
		return true
	}
	if delta := res.NativeDelta[from]; delta != nil && delta.Sign() != 0 {
		return false
	}
	for _, m := range res.TokenMoves {
		if m.From == from || m.To == from {
			return false
		}
	}
	if review.Kind == CallDisableGrant {
		return len(res.Approvals) == 0
	}
	d := review.Decoded
	return len(res.Approvals) == 1 && res.Approvals[0].Token == d.Target && res.Approvals[0].Owner == from &&
		res.Approvals[0].Spender == d.Spender && res.Approvals[0].Amount != nil && res.Approvals[0].Amount.Sign() == 0
}

// addTokens appends each token of more that tokens does not hold yet.
func addTokens(tokens, more []core.Address) []core.Address {
	for _, a := range more {
		if !slices.Contains(tokens, a) {
			tokens = append(tokens, a)
		}
	}
	return tokens
}

// callTokens lists the tokens of a decoded call as the bridge counts them: its token
// fields, and its target when the target is a listed token.
func callTokens(dc decode.DefiCall, targets decode.Targets) []core.Address {
	var out []core.Address
	add := func(a core.Address) {
		for _, b := range out {
			if a == b {
				return
			}
		}
		out = append(out, a)
	}
	for _, a := range []core.Address{dc.Token, dc.TokenIn, dc.TokenOut} {
		if !a.IsZero() {
			add(a)
		}
	}
	if targets.IsToken(dc.Target) {
		add(dc.Target)
	}
	return out
}

// DispatchCall prepares the reviewed call again at a fresh head with the rules of
// BeginDispatch, claims its nonce as a call action, and opens sign_call or
// disable_grant. A wallet page that cannot open closes the call as not sent, and a call
// that the bridge refused before it bound an operation leaves no call action.
func (c *Coordinator) DispatchCall(ctx context.Context, review CallReview, bridge CallBridge, browser string, clock func() time.Time) (walletbridge.Operation, error) {
	if review.Expired(clock()) {
		return walletbridge.Operation{}, ErrReviewExpired
	}
	if (review.Kind == CallDisableGrant) != (review.GrantID != "" && review.Terms != nil) ||
		(review.Kind == CallSequenceStep) != (review.Sequence != "") {
		return walletbridge.Operation{}, ErrInvalidCall
	}
	var step walletbridge.SignCallStep
	if review.Kind == CallSequenceStep {
		count, err := c.sequenceReady(ctx, review)
		if err != nil {
			return walletbridge.Operation{}, err
		}
		// The page says which step of the calls sent one at a time this is.
		step = walletbridge.SignCallStep{Index: review.Step + 1, Count: count}
	}
	targets := c.Targets()
	fresh, err := c.prepareCall(ctx, review.ID, review.Kind, review.Payload, targets, review.Expected, clock())
	if err != nil {
		return walletbridge.Operation{}, err
	}
	if fresh.Payload.Hash() != review.Payload.Hash() || fresh.Nonce != review.Nonce ||
		!maps.Equal(fresh.Decimals, review.Decimals) || !sameDecoded(fresh.Decoded, review.Decoded) ||
		fresh.Effects.Mode != review.Effects.Mode {
		return walletbridge.Operation{}, ErrReviewChanged
	}
	if callFeesRoseBeyondMargin(review.Quote, fresh.Quote) {
		return walletbridge.Operation{}, &FeesRoseError{Old: review.Quote, New: fresh.Quote}
	}
	snapshot, err := json.Marshal(CallSnapshot{Review: review})
	if err != nil {
		return walletbridge.Operation{}, err
	}
	now := clock().UnixMilli()
	p := review.Payload
	if err := c.Calls.BeginCallAction(ctx, CallAction{
		ID: review.ID, ChainID: p.ChainID, Sender: p.From, Nonce: review.Nonce, Kind: review.Kind, GrantID: review.GrantID,
		SequenceID: review.Sequence, StepIndex: review.Step,
		State: string(attempt.Dispatching), Active: true, Snapshot: snapshot, CreatedAtMs: now, UpdatedAtMs: now,
	}); err != nil {
		return walletbridge.Operation{}, err
	}
	bind := func(ctx context.Context, op walletbridge.Operation) error {
		if review.Expired(clock()) {
			return ErrReviewExpired
		}
		before, err := c.Calls.GetCallAction(ctx, review.ID)
		if err != nil {
			return err
		}
		if before.State != string(attempt.Dispatching) || before.OperationID != "" {
			return ErrReviewChanged
		}
		after := before
		after.OperationID = op.OperationID
		after.UpdatedAtMs = max(before.UpdatedAtMs, clock().UnixMilli())
		return c.Calls.ApplyCallAction(ctx, before, after)
	}
	var op walletbridge.Operation
	if review.Kind == CallDisableGrant {
		op, err = bridge.StartDisableGrant(ctx, browser, walletbridge.DisableGrantRequest{
			From: p.From.Checksum(), To: p.To.Checksum(), ChainID: p.ChainID, ValueWei: p.Value, Data: p.Data,
			GasLimit: review.GasLimit, Terms: *review.Terms, BeforeOpen: bind,
		})
	} else {
		op, err = bridge.StartSignCall(ctx, browser, walletbridge.SignCallRequest{
			From: p.From.Checksum(), To: p.To.Checksum(), ChainID: p.ChainID, ValueWei: p.Value, Data: p.Data,
			Call: walletbridge.TypedCallView(*review.Decoded), Targets: targets, GasLimit: review.GasLimit,
			TokenDecimals: maps.Clone(review.Decimals),
			CheckTargets:  func(dc decode.DefiCall) error { return decode.CheckTargets(dc, c.Protocols, c.Registry) },
			Labels:        registryLabels{tokens: c.Registry, protocols: c.Protocols},
			BeforeOpen:    bind,
			Step:          step,
		})
	}
	if err != nil {
		if closeErr := c.closeFailedOpen(context.WithoutCancel(ctx), review.ID, clock()); closeErr != nil {
			return walletbridge.Operation{}, errors.Join(err, closeErr)
		}
		return walletbridge.Operation{}, err
	}
	return op, nil
}

// closeFailedOpen ends a call action whose wallet page did not open. Without a bound
// operation the bridge published nothing, so no page can sign it and the call action
// goes away. Otherwise the call closes as not sent, and the watch guards the nonce in
// case the page opened after all.
func (c *Coordinator) closeFailedOpen(ctx context.Context, id string, now time.Time) error {
	before, err := c.Calls.GetCallAction(ctx, id)
	if err != nil {
		return err
	}
	if before.State == string(attempt.Dispatching) && before.OperationID == "" {
		return c.Calls.DiscardCallAction(ctx, id)
	}
	return c.closeCallNotSent(ctx, id, now)
}

// callFeesRoseBeyondMargin reports whether a fresh call quote requires re-review.
// Gas-limit increases always require re-review; EIP-1559 MaxFee and PriorityFee allow up
// to 20% headroom so a normal 1-block base-fee tick (<=12.5%) does not spuriously abort
// approval (H-SURV-02), while DefaultMaxCallFeeCap still bounds absolute network fee.
func callFeesRoseBeyondMargin(oldQ, newQ attempt.FeeQuote) bool {
	if newQ.GasLimit > oldQ.GasLimit {
		return true
	}
	return exceedsFeeMargin(oldQ.MaxFee, newQ.MaxFee) || exceedsFeeMargin(oldQ.PriorityFee, newQ.PriorityFee)
}

func exceedsFeeMargin(oldFee, newFee core.Units) bool {
	if newFee.Cmp(oldFee) <= 0 {
		return false
	}
	limit := new(big.Int).Mul(oldFee.BigInt(), big.NewInt(120))
	limit.Div(limit, big.NewInt(100))
	return newFee.BigInt().Cmp(limit) > 0
}

func sameDecoded(a, b *decode.DefiCall) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// registryLabels gives the wallet page the registry names of a call's contracts.
type registryLabels struct {
	tokens    registry.Registry
	protocols registry.Protocols
}

func (l registryLabels) Token(a core.Address) (walletbridge.TokenLabel, bool) {
	tok, ok := l.tokens.ByAddress(a)
	if !ok || tok.IsNative() {
		return walletbridge.TokenLabel{}, false
	}
	return walletbridge.TokenLabel{Symbol: tok.Symbol, Decimals: tok.Decimals}, true
}

func (l registryLabels) Protocol(a core.Address) (string, bool) {
	return l.protocols.Venue(a)
}

// RememberCallResult handles an untrusted wallet result of a typed call without any
// network work. A hash is kept for tracking. A result that says the wallet sent
// nothing closes the call at once, and its nonce stays watched.
func (c *Coordinator) RememberCallResult(ctx context.Context, result walletbridge.Result, now time.Time) error {
	var hash [32]byte
	switch result.Kind {
	case walletbridge.KindSignCall:
		if result.SignCall != nil {
			hash = result.SignCall.TxHash
		}
	case walletbridge.KindDisableGrant:
		if result.DisableGrant != nil {
			hash = result.DisableGrant.TxHash
		}
	case walletbridge.KindSendCalls:
		if result.SendCalls != nil {
			hash = result.SendCalls.TxHash
		}
	default:
		return ErrReviewChanged
	}
	id, err := c.Calls.CallActionForOperation(ctx, result.OperationID)
	if err != nil {
		return err
	}
	switch result.Status {
	case walletbridge.StatusOK:
		if hash == ([32]byte{}) {
			return ErrReviewChanged
		}
		return c.rememberCallHash(ctx, id, hash, now)
	case walletbridge.StatusRejected, walletbridge.StatusError, walletbridge.StatusNoProvider, walletbridge.StatusUnrecognizedChain:
		return c.closeCallNotSent(ctx, id, now)
	case walletbridge.StatusAtomicUnsupported:
		return c.offerSequence(ctx, result.Kind, id, now)
	default:
		return nil
	}
}

func (c *Coordinator) rememberCallHash(ctx context.Context, id string, hash [32]byte, now time.Time) error {
	before, err := c.Calls.GetCallAction(ctx, id)
	if err != nil {
		return err
	}
	if before.TxHash == hash {
		return nil
	}
	state := attempt.State(before.State)
	if (state != attempt.Dispatching && state != attempt.Unknown) || before.TxHash != ([32]byte{}) {
		return ErrReviewChanged
	}
	after := before
	after.State, after.TxHash = string(attempt.Unknown), hash
	after.UpdatedAtMs = max(before.UpdatedAtMs, now.UnixMilli())
	return c.Calls.ApplyCallAction(ctx, before, after)
}

// closeCallNotSent ends a call whose wallet reported that it sent nothing and
// watches its nonce for one replay window, in one write. A call that already holds
// a wallet hash stays open.
func (c *Coordinator) closeCallNotSent(ctx context.Context, id string, now time.Time) error {
	before, err := c.Calls.GetCallAction(ctx, id)
	if err != nil {
		return err
	}
	if before.State != string(attempt.Dispatching) {
		return nil
	}
	after := before
	after.State, after.Active = string(attempt.NotSent), false
	after.WatchUntilMs = now.Add(observe.DefaultReplayWindow).UnixMilli()
	after.UpdatedAtMs = max(before.UpdatedAtMs, now.UnixMilli())
	return c.Calls.ApplyCallAction(ctx, before, after)
}

// TrackCall verifies a typed call on chain with the rules of Track: the reviewed
// payload at the reviewed nonce, a speed-up followed, any other transaction there
// named by its replacement kind, and the watch of a call the wallet reported as not
// sent. All chain I/O finishes before the write.
func (c *Coordinator) TrackCall(ctx context.Context, id string, now time.Time) error {
	before, err := c.Calls.GetCallAction(ctx, id)
	if err != nil {
		return err
	}
	var snap CallSnapshot
	if err := json.Unmarshal(before.Snapshot, &snap); err != nil {
		return err
	}
	review := snap.Review
	// An atomic batch is one ERC-7821 self-call, which the wallet may send with an
	// EIP-7702 authorization.
	expected := track.Expected{Payload: review.Payload, AllowType4Batch: snap.Batch != nil}
	state := attempt.State(before.State)
	switch state {
	case attempt.Final, attempt.Reverted, attempt.Replaced, attempt.Dropped:
		return nil
	case attempt.NotSent:
		return c.watchCallNotSent(ctx, before, review, expected, now)
	}
	hash := before.TxHash
	quote := &observe.FeeQuote{GasLimit: review.Quote.GasLimit, MaxFee: review.Quote.MaxFee, PriorityFee: review.Quote.PriorityFee}
	var obs observe.Observation
	obsErr := observe.ErrNotFound
	if hash != ([32]byte{}) {
		obs, obsErr = c.Observer.Observe(ctx, expected, hash, quote)
	}
	follow := false
	var replacement *types.Transaction
	if errors.Is(obsErr, observe.ErrNotFound) {
		nonce := review.Nonce
		if snap.ObservedNonce != nil {
			nonce = *snap.ObservedNonce
		}
		found, other, _, findErr := c.Observer.Find(ctx, expected, nonce, review.Head.Number)
		if findErr != nil && !errors.Is(findErr, observe.ErrNotFound) {
			return findErr
		}
		if found != ([32]byte{}) && found != hash {
			replacement = other
			follow = other == nil && hash != ([32]byte{}) && snap.ObservedNonce != nil
			hash = found
			if other == nil {
				obs, obsErr = c.Observer.Observe(ctx, expected, hash, quote)
			}
		}
	}
	var observation *observe.Observation
	if obsErr == nil {
		observation = &obs
	}
	in := observe.ReconcileInput{
		State: state, CurrentTxHash: hash, NonceAtApproval: review.Nonce, ObservedNonce: snap.ObservedNonce,
		StartedAt: time.UnixMilli(before.CreatedAtMs), Now: now,
		Profile: track.ProfileForChain(review.Payload.ChainID), Obs: observation, ObsErr: obsErr,
	}
	if snap.Observation != nil {
		in.IncludedBlock, in.IncludedBlockHash = snap.Observation.BlockNumber, snap.Observation.BlockHash
		if observation != nil && in.IncludedBlock > 0 {
			in.ReorgLagging = obs.LatestBlock > 0 && obs.LatestBlock < in.IncludedBlock
			in.ReorgMoved = obs.BlockNumber != 0 && obs.BlockHash != in.IncludedBlockHash
		}
	}
	decision := observe.Reconcile(in)
	if replacement != nil {
		decision = observe.ReconcileDecision{Action: observe.ActionTrack, NextState: attempt.Replaced, TxHash: hash}
	}
	switch decision.Action {
	case observe.ActionNoop, observe.ActionNeedNonceCheck, observe.ActionNeedReplacementCheck, observe.ActionGiveUp:
		return decision.Err
	}
	after, next := before, snap
	switch {
	case decision.Action == observe.ActionUnbindUnapproved || decision.Action == observe.ActionPostSignMismatch:
		if state != attempt.Unknown {
			return decision.Err
		}
		after.TxHash, next.Observation = [32]byte{}, nil
	case decision.Action == observe.ActionRevive:
		after.State, after.TxHash = string(attempt.Submitted), hash
	case decision.Action == observe.ActionDrop:
		after.State = string(attempt.Dropped)
	case replacement != nil:
		kind := observe.ClassifyReplacementKind(review.Payload, replacement, review.Payload.From)
		after.State, after.TxHash = string(attempt.Replaced), hash
		next.Replacement = &attempt.Replacement{Kind: string(kind), Hash: hash}
	default:
		if follow {
			next.Replacement = &attempt.Replacement{Kind: string(observe.SpedUp), Hash: hash}
		}
		after.State, after.TxHash = string(decision.NextState), hash
		next.Observation = observation
	}
	if decision.TxNonce != nil {
		next.ObservedNonce = decision.TxNonce
	}
	after.Active = trackingCall(attempt.State(after.State))
	after.UpdatedAtMs = max(before.UpdatedAtMs, now.UnixMilli())
	if after.Snapshot, err = json.Marshal(next); err != nil {
		return err
	}
	if err := c.Calls.ApplyCallAction(ctx, before, after); err != nil {
		return err
	}
	return decision.Err
}

// watchCallNotSent looks at the nonce of a call the wallet reported as not sent. The
// reviewed payload there revives the call. Another transaction there, or the end of
// the window, ends the watch. As for payments, the watch waits while another payment
// or call is active at the nonce, and ends once another one holds the transaction.
func (c *Coordinator) watchCallNotSent(ctx context.Context, before CallAction, review CallReview, expected track.Expected, now time.Time) error {
	if before.WatchUntilMs == 0 {
		return nil
	}
	end := func() error {
		after := before
		after.WatchUntilMs = 0
		after.UpdatedAtMs = max(before.UpdatedAtMs, now.UnixMilli())
		return c.Calls.ApplyCallAction(ctx, before, after)
	}
	if now.UnixMilli() >= before.WatchUntilMs {
		return end()
	}
	found, other, _, err := c.Observer.Find(ctx, expected, review.Nonce, review.Head.Number)
	if errors.Is(err, observe.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if other != nil {
		return end()
	}
	after := before
	after.State, after.TxHash, after.Active, after.WatchUntilMs = string(attempt.Submitted), found, true, 0
	after.UpdatedAtMs = max(before.UpdatedAtMs, now.UnixMilli())
	var snap CallSnapshot
	if err := json.Unmarshal(before.Snapshot, &snap); err != nil {
		return err
	}
	if snap.Sequence != nil && !snap.Sequence.Stopped {
		// The wallet sent the batch after all, so its calls never go one at a time.
		snap.Sequence.Stopped, snap.Sequence.StopReason = true, batchSentReason
		if after.Snapshot, err = json.Marshal(snap); err != nil {
			return err
		}
	}
	switch err := c.Calls.ApplyCallAction(ctx, before, after); {
	case errors.Is(err, ErrTxClaimed):
		return end()
	case errors.Is(err, ErrDispatchBusy):
		return nil
	default:
		return err
	}
}

// trackingCall reports whether a call in state s still holds its nonce.
func trackingCall(s attempt.State) bool {
	switch s {
	case attempt.Dispatching, attempt.Unknown, attempt.Submitted, attempt.Included, attempt.Confirmed:
		return true
	}
	return false
}
