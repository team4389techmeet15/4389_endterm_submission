package execution

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/observe"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/walletbridge"
)

var (
	// ErrSequenceStopped means a one-by-one sequence stopped: a step failed, was not
	// sent, or no longer simulates. Its later steps never open.
	ErrSequenceStopped = errors.New("execution: the sequence stopped")
	// ErrSequenceNotReady means a sequence step may not open yet: the step before it is
	// not included, or the step is not the next one.
	ErrSequenceNotReady = errors.New("execution: the sequence step is not ready")
	// ErrAtomicRequired means a batch holds two approvals before one spend (Proposal DA-113),
	// which sends only atomically: a sequence that stopped part way could leave both
	// approvals open, and LeftoverAllowance names one allowance only.
	ErrAtomicRequired = errors.New("execution: these calls can be sent only together")
	// ErrNoCallAction is what a CallStore's GetCallAction matches for an ID it does not
	// hold, beside its own not-found error.
	ErrNoCallAction = errors.New("execution: no such call action")
)

// CallBatchBridge opens the wallet operation of an atomic batch of typed calls.
type CallBatchBridge interface {
	StartSendCalls(context.Context, string, walletbridge.SendCallsRequest) (walletbridge.Operation, error)
}

// CallBatchReview is a batch of typed calls the user reviews together: each call with its
// own review, in the order they run, and one simulation of the whole batch at one head.
// Payload is the ERC-7821 execute self-call that tracking matches when the wallet sends
// the batch atomically. Revokes lists the calls that PrepareCallBatch added: the revoke
// after each spend that can use less than its approval (an exact-output swap or an Aave
// repay), which the review shows like any other call.
type CallBatchReview struct {
	ID        string
	Calls     []CallReview
	Effects   sim.CallsResult
	Revokes   []int `json:",omitempty"`
	Payload   chain.Payload
	Nonce     uint64
	Head      read.Head
	Quote     attempt.FeeQuote
	CreatedAt time.Time
	// Expected is what the user expects of the whole batch (ExpectedEffects).
	Expected ExpectedEffects
}

func (b CallBatchReview) RiskHash() [32]byte {
	data, err := json.Marshal(b)
	if err != nil {
		return [32]byte{}
	}
	return sha256.Sum256(data)
}

func (b CallBatchReview) Expired(now time.Time) bool {
	return b.CreatedAt.IsZero() || now.Before(b.CreatedAt) || now.Sub(b.CreatedAt) >= attempt.StaleAfter
}

// SequenceState is kept in the snapshot of a batch call action. Offered says the wallet
// could not send the batch atomically, so the app may offer the calls one at a time.
type SequenceState struct {
	Offered    bool   `json:",omitempty"`
	Started    bool   `json:",omitempty"`
	Stopped    bool   `json:",omitempty"`
	StopReason string `json:",omitempty"`
}

// Sequence is a refused atomic batch sent one call at a time. Its ID is the batch ID, and
// each step becomes a call action of kind sequence_step when it opens.
type Sequence struct {
	ID    string
	Steps []CallReview
	Next  int
}

// batchSentReason stops a sequence whose batch was seen on chain after the page reported
// atomic_unsupported.
const batchSentReason = "the wallet sent the batch"

// stepID is the call action ID of step k of a sequence.
func stepID(sequence string, k int) string { return fmt.Sprintf("%s.%d", sequence, k) }

// PrepareCallBatch decodes 2 to 10 typed calls from one sender by their targets, adds the
// revoke that each pair whose spend can use less than its approval needs, checks the approval rule before any
// simulation, reads the nonce and the token decimals at one head, and simulates the whole
// batch once. The simulation must show the effects the user expects (checkDefiEffects).
func (c *Coordinator) PrepareCallBatch(ctx context.Context, calls []chain.Payload, targets decode.Targets, expected *ExpectedEffects, now time.Time) (CallBatchReview, error) {
	id, err := core.NewCorrelationID()
	if err != nil {
		return CallBatchReview{}, err
	}
	return c.prepareCallBatch(ctx, string(id), calls, targets, expected, now)
}

// PrepareCallBatchAs is PrepareCallBatch with the ID that the review and its call action
// take, so the batch of a call draft keeps the draft's ID.
func (c *Coordinator) PrepareCallBatchAs(ctx context.Context, id string, calls []chain.Payload, targets decode.Targets, expected *ExpectedEffects, now time.Time) (CallBatchReview, error) {
	if core.CorrelationID(id).Validate() != nil {
		return CallBatchReview{}, ErrInvalidCall
	}
	return c.prepareCallBatch(ctx, id, calls, targets, expected, now)
}

func (c *Coordinator) prepareCallBatch(ctx context.Context, id string, calls []chain.Payload, targets decode.Targets, expected *ExpectedEffects, now time.Time) (CallBatchReview, error) {
	if expected == nil {
		return CallBatchReview{}, ErrNoExpectedEffects
	}
	if now.IsZero() || c.CallSimulator == nil || targets == nil || len(calls) < build.MinBatch || !expected.valid() {
		return CallBatchReview{}, ErrInvalidCall
	}
	from := calls[0].From
	payloads := make([]chain.Payload, 0, len(calls))
	decoded := make([]decode.DefiCall, 0, len(calls))
	for _, p := range calls {
		if p.ChainID != c.Registry.ChainID || p.From != from || from.IsZero() {
			return CallBatchReview{}, ErrInvalidCall
		}
		dc, err := decode.DecodeCall(p, targets)
		if err != nil {
			return CallBatchReview{}, err
		}
		if err := decode.CheckTargets(dc, c.Protocols, c.Registry); err != nil {
			return CallBatchReview{}, err
		}
		if !decode.DeadlineWithin(dc, now, MaxSwapDeadline) {
			return CallBatchReview{}, ErrInvalidCall
		}
		payloads, decoded = append(payloads, p), append(decoded, dc)
	}
	// A spend that can take less than its approval ends its pair with a revoke.
	var revokes []int
	for i := 0; i < len(decoded); i++ {
		if !decode.RevokeNeededAt(decoded, i) {
			continue
		}
		p, err := build.Approve(c.Registry.ChainID, from, decoded[i].Token, decoded[i].Spender, core.ZeroUnits())
		if err != nil {
			return CallBatchReview{}, err
		}
		dc, err := decode.DecodeCall(p, targets)
		if err != nil {
			return CallBatchReview{}, err
		}
		payloads, decoded = slices.Insert(payloads, i+2, p), slices.Insert(decoded, i+2, dc)
		revokes = append(revokes, i+2)
	}
	if err := decode.CheckApprovalPairs(decoded, from); err != nil {
		return CallBatchReview{}, err
	}
	if len(payloads) > build.MaxBatch {
		return CallBatchReview{}, ErrInvalidCall
	}
	var tokens []core.Address
	for _, dc := range decoded {
		for _, a := range callTokens(dc, targets) {
			if !slices.Contains(tokens, a) {
				tokens = append(tokens, a)
			}
		}
	}
	// Each pair's allowance is read after the batch, and it must end at zero.
	var approved []sim.AllowanceQuery
	for _, dc := range decoded {
		q := sim.AllowanceQuery{Token: dc.Target, Spender: dc.Spender}
		if dc.Kind == decode.KindERC20Approve && !slices.Contains(approved, q) {
			approved = append(approved, q)
		}
	}
	batch := CallBatchReview{ID: id, Revokes: revokes, CreatedAt: now, Expected: *expected}
	decimals := map[core.Address]uint8{}
	head, err := c.Reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
		var err error
		if batch.Nonce, err = pass.Nonce(ctx, from); err != nil {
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
			decimals[addr] = tok.Decimals
		}
		return nil
	})
	if err != nil {
		return CallBatchReview{}, err
	}
	batch.Head = head
	feeCap := c.callFeeCap()
	result, err := c.CallSimulator.SimulateCalls(ctx, sim.CallsRequest{
		Calls: payloads, From: from, Head: head, Nonce: batch.Nonce, Tokens: addTokens(slices.Clone(tokens), expected.tokens()),
		Allowances: approved, Credits: expected.Credits, StETH: c.steth(), Views: expected.viewCalls(),
		FeeCapWei: feeCap.BigInt(), NowUnix: uint64(max(now.Unix(), 0)), CorrelationID: core.RefOf(ctx),
	})
	if err != nil {
		return CallBatchReview{}, reverted(err)
	}
	if result.BlockHash != head.Hash || result.BlockNumber != head.Number || len(result.Fees) != len(payloads) || len(result.GasLimits) != len(payloads) {
		return CallBatchReview{}, ErrReviewChanged
	}
	if err := checkDefiEffects(result, from, *expected, payloads, approved, c.steth()); err != nil {
		return CallBatchReview{}, err
	}
	batch.Effects = result
	for i, p := range payloads {
		quote, err := callQuote(result.Fees[i], feeCap)
		if err != nil {
			return CallBatchReview{}, err
		}
		gas := result.GasLimits[i]
		if gas < walletbridge.MinCallGasLimit || gas > walletbridge.MaxCallGasLimit {
			return CallBatchReview{}, sim.ErrGasCap
		}
		review := CallReview{
			ID: stepID(id, i), Kind: CallSequenceStep, Payload: p, Decoded: &decoded[i], Nonce: batch.Nonce + uint64(i),
			Head: head, Quote: quote, GasLimit: gas, CreatedAt: now, Sequence: id, Step: i,
		}
		for _, a := range callTokens(decoded[i], targets) {
			if review.Decimals == nil {
				review.Decimals = map[core.Address]uint8{}
			}
			review.Decimals[a] = decimals[a]
		}
		batch.Calls = append(batch.Calls, review)
		batch.Quote.GasLimit += quote.GasLimit
		if quote.MaxFee.Cmp(batch.Quote.MaxFee) > 0 {
			batch.Quote.MaxFee = quote.MaxFee
		}
		if quote.PriorityFee.Cmp(batch.Quote.PriorityFee) > 0 {
			batch.Quote.PriorityFee = quote.PriorityFee
		}
	}
	if !validQuote(batch.Quote, feeCap) {
		return CallBatchReview{}, sim.ErrFeeCapExceeded
	}
	if batch.Payload, err = build.Batch(c.Registry.ChainID, from, payloads); err != nil {
		return CallBatchReview{}, err
	}
	return batch, nil
}

// callQuote checks one simulated fee quote of a call against feeCap.
func callQuote(fees sim.FeeQuote, feeCap core.Units) (attempt.FeeQuote, error) {
	q := attempt.FeeQuote{GasLimit: fees.GasLimit}
	var err error
	if q.MaxFee, err = core.UnitsFromBigInt(fees.MaxFee); err != nil {
		return attempt.FeeQuote{}, err
	}
	if q.PriorityFee, err = core.UnitsFromBigInt(fees.PriorityFee); err != nil {
		return attempt.FeeQuote{}, err
	}
	if !validQuote(q, feeCap) {
		return attempt.FeeQuote{}, sim.ErrFeeCapExceeded
	}
	return q, nil
}

// batchCall is the call review that a batch call action tracks: the ERC-7821 self-call
// at the batch nonce.
func batchCall(b CallBatchReview) CallReview {
	return CallReview{
		ID: b.ID, Kind: CallDefi, Payload: b.Payload, Nonce: b.Nonce, Head: b.Head, Quote: b.Quote,
		GasLimit: b.Quote.GasLimit, Effects: b.Effects, CreatedAt: b.CreatedAt,
	}
}

// DispatchCallBatch prepares the reviewed batch again at a fresh head with the rules of
// DispatchCall, claims its nonce as one call action, and opens send_calls. A wallet page
// that cannot open closes the batch as not sent.
func (c *Coordinator) DispatchCallBatch(ctx context.Context, batch CallBatchReview, bridge CallBatchBridge, browser string, clock func() time.Time) (walletbridge.Operation, error) {
	if batch.Expired(clock()) || len(batch.Calls) == 0 {
		return walletbridge.Operation{}, ErrReviewExpired
	}
	payloads := make([]chain.Payload, len(batch.Calls))
	for i, call := range batch.Calls {
		payloads[i] = call.Payload
	}
	targets := c.Targets()
	fresh, err := c.prepareCallBatch(ctx, batch.ID, payloads, targets, &batch.Expected, clock())
	if err != nil {
		return walletbridge.Operation{}, err
	}
	if fresh.Payload.Hash() != batch.Payload.Hash() || fresh.Nonce != batch.Nonce || len(fresh.Calls) != len(batch.Calls) ||
		fresh.Effects.Mode != batch.Effects.Mode {
		return walletbridge.Operation{}, ErrReviewChanged
	}
	for i := range fresh.Calls {
		if !sameDecoded(fresh.Calls[i].Decoded, batch.Calls[i].Decoded) || !maps.Equal(fresh.Calls[i].Decimals, batch.Calls[i].Decimals) {
			return walletbridge.Operation{}, ErrReviewChanged
		}
	}
	if callFeesRoseBeyondMargin(batch.Quote, fresh.Quote) {
		return walletbridge.Operation{}, &FeesRoseError{Old: batch.Quote, New: fresh.Quote}
	}
	snapshot, err := json.Marshal(CallSnapshot{Review: batchCall(batch), Batch: &batch})
	if err != nil {
		return walletbridge.Operation{}, err
	}
	now := clock().UnixMilli()
	from := batch.Payload.From
	if err := c.Calls.BeginCallAction(ctx, CallAction{
		ID: batch.ID, ChainID: batch.Payload.ChainID, Sender: from, Nonce: batch.Nonce, Kind: CallDefi,
		State: string(attempt.Dispatching), Active: true, Snapshot: snapshot, CreatedAtMs: now, UpdatedAtMs: now,
	}); err != nil {
		return walletbridge.Operation{}, err
	}
	specs := make([]walletbridge.SignCallSpec, len(batch.Calls))
	decimals := map[core.Address]uint8{}
	for i, call := range batch.Calls {
		p := call.Payload
		specs[i] = walletbridge.SignCallSpec{To: p.To.Checksum(), ValueWei: p.Value, Data: p.Data, Call: walletbridge.TypedCallView(*call.Decoded)}
		maps.Copy(decimals, call.Decimals)
	}
	op, err := bridge.StartSendCalls(ctx, browser, walletbridge.SendCallsRequest{
		From: from.Checksum(), ChainID: batch.Payload.ChainID, Calls: specs, Targets: targets,
		Labels:        registryLabels{tokens: c.Registry, protocols: c.Protocols},
		CheckTargets:  func(dc decode.DefiCall) error { return decode.CheckTargets(dc, c.Protocols, c.Registry) },
		TokenDecimals: decimals,
		BeforeOpen:    c.bindCall(batch.ID, func() bool { return batch.Expired(clock()) }, clock),
	})
	if err != nil {
		if closeErr := c.closeFailedOpen(context.WithoutCancel(ctx), batch.ID, clock()); closeErr != nil {
			return walletbridge.Operation{}, errors.Join(err, closeErr)
		}
		return walletbridge.Operation{}, err
	}
	return op, nil
}

// bindCall records the wallet operation of a call action before the browser receives its
// token.
func (c *Coordinator) bindCall(id string, expired func() bool, clock func() time.Time) func(context.Context, walletbridge.Operation) error {
	return func(ctx context.Context, op walletbridge.Operation) error {
		if expired() {
			return ErrReviewExpired
		}
		before, err := c.Calls.GetCallAction(ctx, id)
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
}

// offerSequence handles atomic_unsupported on a send_calls batch: the batch closes at
// once, and its snapshot keeps the offer to send the calls one at a time. The page's
// claim is untrusted, so the batch nonce stays watched for one replay window, as after
// any other not-sent answer. The app asks the user before StartSequence.
func (c *Coordinator) offerSequence(ctx context.Context, kind walletbridge.OperationKind, id string, now time.Time) error {
	if kind != walletbridge.KindSendCalls {
		return ErrReviewChanged
	}
	before, snap, err := c.batchAction(ctx, id)
	if err != nil {
		return err
	}
	if before.State != string(attempt.Dispatching) {
		if snap.Sequence != nil && snap.Sequence.Offered {
			return nil
		}
		return ErrReviewChanged
	}
	snap.Sequence = &SequenceState{Offered: true}
	after := before
	after.State, after.Active = string(attempt.NotSent), false
	after.WatchUntilMs = now.Add(observe.DefaultReplayWindow).UnixMilli()
	after.UpdatedAtMs = max(before.UpdatedAtMs, now.UnixMilli())
	if after.Snapshot, err = json.Marshal(snap); err != nil {
		return err
	}
	return c.Calls.ApplyCallAction(ctx, before, after)
}

// batchAction reads a batch call action and its snapshot.
func (c *Coordinator) batchAction(ctx context.Context, id string) (CallAction, CallSnapshot, error) {
	action, err := c.Calls.GetCallAction(ctx, id)
	if err != nil {
		return CallAction{}, CallSnapshot{}, err
	}
	var snap CallSnapshot
	if err := json.Unmarshal(action.Snapshot, &snap); err != nil {
		return CallAction{}, CallSnapshot{}, err
	}
	if action.Kind != CallDefi || snap.Batch == nil || len(snap.Batch.Calls) == 0 {
		return CallAction{}, CallSnapshot{}, ErrInvalidCall
	}
	return action, snap, nil
}

// approvalRun reports whether two non-zero approvals follow each other, as before a V3
// mint or increase (Proposal DA-113).
func approvalRun(calls []CallReview) bool {
	approval := func(c *decode.DefiCall) bool {
		return c != nil && c.Kind == decode.KindERC20Approve && !c.Amount.IsZero()
	}
	for k := 1; k < len(calls); k++ {
		if approval(calls[k-1].Decoded) && approval(calls[k].Decoded) {
			return true
		}
	}
	return false
}

// StartSequence turns a batch that the wallet could not send atomically into a sequence
// of steps with consecutive nonces and one sequence ID, the batch ID. It refuses a batch
// without the offer, a batch that changed since the review, and a second start.
func (c *Coordinator) StartSequence(ctx context.Context, batch CallBatchReview) (Sequence, error) {
	before, snap, err := c.batchAction(ctx, batch.ID)
	if err != nil {
		return Sequence{}, err
	}
	if snap.Sequence != nil && snap.Sequence.Stopped {
		return Sequence{}, fmt.Errorf("%w: %s", ErrSequenceStopped, snap.Sequence.StopReason)
	}
	if before.State != string(attempt.NotSent) || snap.Sequence == nil || !snap.Sequence.Offered || snap.Sequence.Started {
		return Sequence{}, ErrSequenceNotReady
	}
	if snap.Batch.RiskHash() != batch.RiskHash() {
		return Sequence{}, ErrReviewChanged
	}
	if approvalRun(snap.Batch.Calls) {
		return Sequence{}, ErrAtomicRequired
	}
	snap.Sequence.Started = true
	after := before
	if after.Snapshot, err = json.Marshal(snap); err != nil {
		return Sequence{}, err
	}
	if err := c.Calls.ApplyCallAction(ctx, before, after); err != nil {
		return Sequence{}, err
	}
	return Sequence{ID: batch.ID, Steps: slices.Clone(snap.Batch.Calls), Next: 0}, nil
}

// stepProgress is where a sequence stands: the first step without a call action, and the
// call action of the step before it.
type stepProgress struct {
	next int
	prev *CallAction
}

func (c *Coordinator) sequenceProgress(ctx context.Context, id string, steps int) (stepProgress, error) {
	var progress stepProgress
	for k := range steps {
		action, err := c.Calls.GetCallAction(ctx, stepID(id, k))
		if errors.Is(err, ErrNoCallAction) {
			progress.next = k
			return progress, nil
		}
		if err != nil {
			return stepProgress{}, err
		}
		progress.prev = &action
	}
	progress.next = steps
	return progress, nil
}

// stepDone reports whether a step is on chain. stepFailed reports whether it can no
// longer land as reviewed.
func stepDone(state string) bool {
	switch attempt.State(state) {
	case attempt.Included, attempt.Confirmed, attempt.Final:
		return true
	}
	return false
}

func stepFailed(state string) bool {
	switch attempt.State(state) {
	case attempt.NotSent, attempt.Reverted, attempt.Replaced, attempt.Dropped, attempt.Cancelled:
		return true
	}
	return false
}

// AdvanceSequence returns the next step to open, prepared again at a fresh head. It
// returns nil while the step before is not yet included, and nil after the last step.
// A step that failed or a step that no longer simulates stops the sequence, and every
// later call returns ErrSequenceStopped. Any other failure of the fresh review, such as
// a network or simulator error, returns that error and leaves the sequence to retry.
func (c *Coordinator) AdvanceSequence(ctx context.Context, id string, now time.Time) (*CallReview, error) {
	batch, snap, err := c.batchAction(ctx, id)
	if err != nil {
		return nil, err
	}
	if snap.Sequence == nil || !snap.Sequence.Started {
		return nil, ErrSequenceNotReady
	}
	if snap.Sequence.Stopped {
		return nil, fmt.Errorf("%w: %s", ErrSequenceStopped, snap.Sequence.StopReason)
	}
	if batch.State != string(attempt.NotSent) {
		if err := c.stopSequence(ctx, id, batchSentReason, now); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %s", ErrSequenceStopped, batchSentReason)
	}
	steps := snap.Batch.Calls
	progress, err := c.sequenceProgress(ctx, id, len(steps))
	if err != nil {
		return nil, err
	}
	if progress.prev != nil {
		switch {
		case stepFailed(progress.prev.State):
			reason := fmt.Sprintf("step %d ended %s", progress.prev.StepIndex+1, progress.prev.State)
			if err := c.stopSequence(ctx, id, reason, now); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("%w: %s", ErrSequenceStopped, reason)
		case !stepDone(progress.prev.State):
			return nil, nil
		}
	}
	if progress.next == len(steps) {
		return nil, nil
	}
	step := steps[progress.next]
	fresh, err := c.prepareCall(ctx, step.ID, CallSequenceStep, step.Payload, c.Targets(), nil, now)
	if err == nil && (fresh.Payload.Hash() != step.Payload.Hash() || !sameDecoded(fresh.Decoded, step.Decoded)) {
		err = ErrInvalidCall
	}
	if err == nil && progress.next == 0 && fresh.Nonce != snap.Batch.Nonce {
		// Another transaction used the batch nonce, and it may be the batch itself.
		reason := "the nonce of the batch was used"
		if stopErr := c.stopSequence(ctx, id, reason, now); stopErr != nil {
			return nil, stopErr
		}
		return nil, fmt.Errorf("%w: %s", ErrSequenceStopped, reason)
	}
	if err != nil {
		if !stepRefused(err) {
			return nil, err
		}
		reason := fmt.Sprintf("step %d did not simulate again", progress.next+1)
		if stopErr := c.stopSequence(ctx, id, reason, now); stopErr != nil {
			return nil, errors.Join(err, stopErr)
		}
		return nil, fmt.Errorf("%w: %w", ErrSequenceStopped, err)
	}
	fresh.Sequence, fresh.Step = id, progress.next
	return &fresh, nil
}

// stepRefused reports whether the fresh review of a step refused it for good: the step
// reverts, shows other effects, changed, or no longer decodes or fits the registry.
func stepRefused(err error) bool {
	for _, refusal := range []error{sim.ErrReverted, sim.ErrEffects, ErrInvalidCall,
		decode.ErrUnknownCall, decode.ErrForeignProceeds, decode.ErrForeignTarget, decode.ErrMalformed} {
		if errors.Is(err, refusal) {
			return true
		}
	}
	return false
}

// sequenceReady lets a step review open only when it is the next step of a running
// sequence, with the planned payload, and the step before it is included. It returns the
// number of steps.
func (c *Coordinator) sequenceReady(ctx context.Context, review CallReview) (int, error) {
	batch, snap, err := c.batchAction(ctx, review.Sequence)
	if err != nil {
		return 0, err
	}
	if snap.Sequence == nil || !snap.Sequence.Started || snap.Sequence.Stopped || batch.State != string(attempt.NotSent) {
		return 0, ErrSequenceNotReady
	}
	steps := snap.Batch.Calls
	if review.Step < 0 || review.Step >= len(steps) || review.ID != stepID(review.Sequence, review.Step) ||
		review.Payload.Hash() != steps[review.Step].Payload.Hash() || (review.Step == 0 && review.Nonce != snap.Batch.Nonce) {
		return 0, ErrInvalidCall
	}
	progress, err := c.sequenceProgress(ctx, review.Sequence, len(steps))
	if err != nil {
		return 0, err
	}
	if progress.next != review.Step || (progress.prev != nil && !stepDone(progress.prev.State)) {
		return 0, ErrSequenceNotReady
	}
	return len(steps), nil
}

func (c *Coordinator) stopSequence(ctx context.Context, id, reason string, now time.Time) error {
	before, snap, err := c.batchAction(ctx, id)
	if err != nil {
		return err
	}
	if snap.Sequence == nil || snap.Sequence.Stopped {
		return nil
	}
	snap.Sequence.Stopped, snap.Sequence.StopReason = true, reason
	after := before
	after.UpdatedAtMs = max(before.UpdatedAtMs, now.UnixMilli())
	if after.Snapshot, err = json.Marshal(snap); err != nil {
		return err
	}
	return c.Calls.ApplyCallAction(ctx, before, after)
}

// LeftoverAllowance returns approve(spender, 0) on the token whose approval a stopped
// sequence left open: an included approval whose exact spend did not land, or a spend
// that can use less than its approval (an exact-output swap or an Aave repay) whose
// revoke did not land. It returns nil while the sequence runs,
// after it finished, and when no allowance is left.
func (c *Coordinator) LeftoverAllowance(ctx context.Context, id string) (*decode.DefiCall, error) {
	return c.openAllowance(ctx, id, false)
}

// OpenAllowance returns approve(spender, 0) for the approval that a sequence holds open
// on chain right now, stopped or not. A paused sequence names it, so the user can revoke
// it instead of going on.
func (c *Coordinator) OpenAllowance(ctx context.Context, id string) (*decode.DefiCall, error) {
	return c.openAllowance(ctx, id, true)
}

func (c *Coordinator) openAllowance(ctx context.Context, id string, running bool) (*decode.DefiCall, error) {
	_, snap, err := c.batchAction(ctx, id)
	if err != nil {
		return nil, err
	}
	if snap.Sequence == nil || !snap.Sequence.Started {
		return nil, nil
	}
	stopped := snap.Sequence.Stopped || running
	var open *decode.DefiCall
	for k, step := range snap.Batch.Calls {
		action, err := c.Calls.GetCallAction(ctx, stepID(id, k))
		if errors.Is(err, ErrNoCallAction) {
			break
		}
		if err != nil {
			return nil, err
		}
		if !stepDone(action.State) {
			stopped = stopped || stepFailed(action.State)
			break
		}
		dc := step.Decoded
		switch {
		case dc.Kind == decode.KindERC20Approve && !dc.Amount.IsZero():
			open = dc
		case dc.Kind == decode.KindERC20Approve:
			open = nil
		case open != nil && !decode.SpendCanUseLess(dc.Kind):
			// The other spends take exactly the approved amount.
			open = nil
		}
	}
	if !stopped || open == nil {
		return nil, nil
	}
	return &decode.DefiCall{Kind: decode.KindERC20Approve, Target: open.Token, Token: open.Token, Spender: open.Spender, Amount: core.ZeroUnits()}, nil
}

// SequenceDue reports whether a started sequence that has not stopped can open its next
// step now: no step opened yet, or the step before it is on chain. It reads the store
// only, so the app can ask before it opens the chain.
func (c *Coordinator) SequenceDue(ctx context.Context, id string) (bool, error) {
	_, snap, err := c.batchAction(ctx, id)
	if err != nil {
		return false, err
	}
	if snap.Sequence == nil || !snap.Sequence.Started || snap.Sequence.Stopped {
		return false, nil
	}
	progress, err := c.sequenceProgress(ctx, id, len(snap.Batch.Calls))
	if err != nil {
		return false, err
	}
	if progress.next == len(snap.Batch.Calls) {
		return false, nil
	}
	return progress.prev == nil || stepDone(progress.prev.State), nil
}

// CancelSequence stops a sequence that the user does not want to go on with: an offer
// not yet answered, or a started sequence whose next step is due. It refuses while a
// step is in the wallet or on its way, so the stop never hides a step that may land.
func (c *Coordinator) CancelSequence(ctx context.Context, id, reason string, now time.Time) error {
	_, snap, err := c.batchAction(ctx, id)
	if err != nil {
		return err
	}
	if snap.Sequence == nil || snap.Sequence.Stopped || !snap.Sequence.Offered {
		return ErrSequenceNotReady
	}
	if snap.Sequence.Started {
		progress, err := c.sequenceProgress(ctx, id, len(snap.Batch.Calls))
		if err != nil {
			return err
		}
		if progress.prev != nil && !stepDone(progress.prev.State) && !stepFailed(progress.prev.State) {
			return ErrSequenceNotReady
		}
	}
	return c.stopSequence(ctx, id, reason, now)
}

// SequenceStep describes the next step of a sequence for the user: its index from zero,
// the number of steps, its decoded call, and whether a step before it is on chain.
type SequenceStep struct {
	Index, Count int
	Call         decode.DefiCall
	AfterOnChain bool
}

// NextSequenceStep reads the store only. It returns nil after the last step.
func (c *Coordinator) NextSequenceStep(ctx context.Context, id string) (*SequenceStep, error) {
	_, snap, err := c.batchAction(ctx, id)
	if err != nil {
		return nil, err
	}
	progress, err := c.sequenceProgress(ctx, id, len(snap.Batch.Calls))
	if err != nil || progress.next == len(snap.Batch.Calls) {
		return nil, err
	}
	step := &SequenceStep{Index: progress.next, Count: len(snap.Batch.Calls), Call: *snap.Batch.Calls[progress.next].Decoded}
	step.AfterOnChain = progress.prev != nil && stepDone(progress.prev.State)
	return step, nil
}

// SequenceStatus returns the sequence state kept with a batch call action, or nil when
// the wallet sent the batch or has not answered. It reads the store only.
func (c *Coordinator) SequenceStatus(ctx context.Context, id string) (*SequenceState, error) {
	_, snap, err := c.batchAction(ctx, id)
	if err != nil {
		return nil, err
	}
	return snap.Sequence, nil
}
