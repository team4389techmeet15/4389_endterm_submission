// Package record implements the immutable payment record state machine with
// monotonic revision tracking, DT-40 waiting-record discard, and DT-38 atomic
// batch eligibility rules.
package record

import (
	"errors"
	"fmt"
	"math"
	"strings"

	"accesslayer/internal/chain"
	"accesslayer/internal/core"
)

// State identifies the lifecycle stage of a payment record.
type State string

const (
	Created           State = "created"
	Proposed          State = "proposed"
	NeedsChoice       State = "needs_choice"
	NeedsConfirmation State = "needs_confirmation"
	ReadyForReview    State = "ready_for_review"
	Submitted         State = "submitted"
	Included          State = "included"
	Confirmed         State = "confirmed"
	Final             State = "final"
	Reverted          State = "reverted"
	Replaced          State = "replaced"
	Dropped           State = "dropped"
	Cancelled         State = "cancelled"
	Failed            State = "failed"
	Explained         State = "explained"
	Refused           State = "refused"
)

// Mode identifies how a prepared record is authorized for execution.
type Mode string

const (
	ModeSign      Mode = "sign"
	ModeDelegated Mode = "delegated"
	ModeReadOnly  Mode = "read_only"
)

const (
	// MinBatchSize and MaxBatchSize bound EIP-7702 atomic batches (DT-38).
	MinBatchSize = 2
	MaxBatchSize = 10
)

var (
	// ErrInvalidRecord indicates malformed identity, payment, or state invariants.
	ErrInvalidRecord = errors.New("record: invalid record")
	// ErrInvalidTransition indicates a disallowed state machine transition.
	ErrInvalidTransition = errors.New("record: invalid state transition")
	// ErrRevisionOverflow indicates revision reached math.MaxUint64.
	ErrRevisionOverflow = errors.New("record: revision overflow")
	// ErrNotWaiting indicates the record cannot be discarded because it is not a
	// waiting manual ready_for_review record with unstarted dispatch (DT-40).
	ErrNotWaiting = errors.New("record: not waiting for manual action")
	// ErrNotBatchEligible indicates one or more records fail DT-38 batch rules.
	ErrNotBatchEligible = errors.New("record: not eligible for atomic batch")
)

// Identity carries the immutable correlation keys for one payment record.
type Identity struct {
	ID        string
	PlanID    string
	StepIndex uint32
	DependsOn string
	ThreadID  string
	TurnID    string
}

// Snapshot is a value copy of a Record's validated state.
type Snapshot struct {
	Identity
	Revision        uint64
	State           State
	Mode            Mode
	GrantID         string
	BatchID         string
	DispatchStarted bool
	Payment         chain.Payment
	PayloadHash     [32]byte
	TxHash          [32]byte
}

// Record enforces monotonic revisions and legal payment lifecycle transitions.
type Record struct {
	snapshot Snapshot
}

// New starts a payment record at revision 1 in state created.
func New(identity Identity) (Record, error) {
	if !validIdentity(identity) {
		return Record{}, ErrInvalidRecord
	}
	return Record{snapshot: Snapshot{
		Identity: identity,
		Revision: 1,
		State:    Created,
	}}, nil
}

// Restore validates a persisted snapshot before constructing a Record.
func Restore(snapshot Snapshot) (Record, error) {
	if !validIdentity(snapshot.Identity) || snapshot.Revision == 0 {
		return Record{}, ErrInvalidRecord
	}
	emptyPay := snapshot.Payment == (chain.Payment{}) && snapshot.PayloadHash == ([32]byte{})
	proposed := validProposal(snapshot.Payment, snapshot.PayloadHash)
	prepared := validPreparation(snapshot.Payment, snapshot.PayloadHash)
	hasHash := snapshot.TxHash != ([32]byte{})

	switch snapshot.State {
	case Created, NeedsChoice, NeedsConfirmation, Explained:
		if !emptyPay || hasHash || snapshot.DispatchStarted || snapshot.Mode != "" || snapshot.GrantID != "" || snapshot.BatchID != "" {
			return Record{}, ErrInvalidRecord
		}
	case Proposed:
		if !proposed || hasHash || snapshot.DispatchStarted || snapshot.Mode != "" || snapshot.GrantID != "" || snapshot.BatchID != "" {
			return Record{}, ErrInvalidRecord
		}
	case ReadyForReview:
		if !prepared || hasHash || !validPreparedMode(snapshot.Mode, snapshot.GrantID) {
			return Record{}, ErrInvalidRecord
		}
		if snapshot.BatchID != "" && (snapshot.Mode != ModeSign || snapshot.GrantID != "") {
			return Record{}, ErrInvalidRecord
		}
	case Submitted, Included, Confirmed, Final, Reverted, Replaced:
		if !prepared || !hasHash || !snapshot.DispatchStarted || !validPreparedMode(snapshot.Mode, snapshot.GrantID) {
			return Record{}, ErrInvalidRecord
		}
		if snapshot.BatchID != "" && (snapshot.Mode != ModeSign || snapshot.GrantID != "") {
			return Record{}, ErrInvalidRecord
		}
	case Dropped:
		if !prepared || !snapshot.DispatchStarted || !validPreparedMode(snapshot.Mode, snapshot.GrantID) {
			return Record{}, ErrInvalidRecord
		}
		if snapshot.BatchID != "" && (snapshot.Mode != ModeSign || snapshot.GrantID != "") {
			return Record{}, ErrInvalidRecord
		}
	case Refused, Failed, Cancelled:
		if !emptyPay && !proposed && !prepared {
			return Record{}, ErrInvalidRecord
		}
		if (emptyPay || proposed) && (hasHash || snapshot.DispatchStarted || snapshot.Mode != "" || snapshot.GrantID != "" || snapshot.BatchID != "") {
			return Record{}, ErrInvalidRecord
		}
		if prepared && snapshot.Mode != "" && !validPreparedMode(snapshot.Mode, snapshot.GrantID) {
			return Record{}, ErrInvalidRecord
		}
		if hasHash && !snapshot.DispatchStarted {
			return Record{}, ErrInvalidRecord
		}
	default:
		return Record{}, ErrInvalidRecord
	}

	return Record{snapshot: snapshot}, nil
}

// Snapshot returns an independent value copy of the record's current fields.
func (r Record) Snapshot() Snapshot { return r.snapshot }

// Propose binds a validated payment to the current revision before chain checks.
func (r Record) Propose(payment chain.Payment) (Record, error) {
	if r.snapshot.State != Created {
		return Record{}, ErrInvalidTransition
	}
	if !validPayment(payment) {
		return Record{}, ErrInvalidRecord
	}
	r.snapshot.State = Proposed
	r.snapshot.Payment = payment
	return r, nil
}

// WaitFor records a user choice or confirmation gate before preparation.
func (r Record) WaitFor(next State) (Record, error) {
	if r.snapshot.State != Created || (next != NeedsChoice && next != NeedsConfirmation) {
		return Record{}, ErrInvalidTransition
	}
	r.snapshot.State = next
	return r, nil
}

// Ready binds the checked manual payment (mode=sign) and payload hash to this revision.
func (r Record) Ready(payment chain.Payment, hash [32]byte) (Record, error) {
	return r.ReadyWithMode(payment, hash, ModeSign, "")
}

// ReadyDelegated binds a grant-paid payment (mode=delegated) and payload hash.
func (r Record) ReadyDelegated(payment chain.Payment, hash [32]byte, grantID string) (Record, error) {
	return r.ReadyWithMode(payment, hash, ModeDelegated, grantID)
}

// ReadyWithMode binds a checked payment, payload hash, execution mode, and optional grant ID.
func (r Record) ReadyWithMode(payment chain.Payment, hash [32]byte, mode Mode, grantID string) (Record, error) {
	if r.snapshot.State != Created && r.snapshot.State != Proposed {
		return Record{}, ErrInvalidTransition
	}
	if !validPreparation(payment, hash) || !validPreparedMode(mode, grantID) {
		return Record{}, ErrInvalidRecord
	}
	if r.snapshot.State == Proposed && payment != r.snapshot.Payment {
		return Record{}, ErrInvalidRecord
	}
	r.snapshot.State = ReadyForReview
	r.snapshot.Mode = mode
	r.snapshot.GrantID = grantID
	r.snapshot.Payment = payment
	r.snapshot.PayloadHash = hash
	return r, nil
}

// AttachBatch associates a waiting manual record with an atomic batch ID.
func (r Record) AttachBatch(batchID string) (Record, error) {
	if batchID == "" {
		return Record{}, ErrInvalidRecord
	}
	if !IsBatchEligible(r) {
		return Record{}, ErrNotWaiting
	}
	r.snapshot.BatchID = batchID
	return r, nil
}

// MarkDispatchStarted locks the waiting record once wallet or broadcast dispatch begins.
func (r Record) MarkDispatchStarted() (Record, error) {
	if r.snapshot.State != ReadyForReview || r.snapshot.DispatchStarted {
		return Record{}, ErrInvalidTransition
	}
	r.snapshot.DispatchStarted = true
	return r, nil
}

// Discard cancels a waiting ready_for_review manual record whose wallet dispatch
// has not started (DT-40). Grant-paid records, non-waiting records, and records
// whose dispatch already started are refused with ErrNotWaiting.
func (r Record) Discard() (Record, error) {
	if r.snapshot.State != ReadyForReview ||
		r.snapshot.DispatchStarted ||
		r.snapshot.GrantID != "" ||
		r.snapshot.Mode != ModeSign {
		return Record{}, ErrNotWaiting
	}
	r.snapshot.State = Cancelled
	r.snapshot.BatchID = ""
	return r, nil
}

// CancelDispatch ends a record whose wallet dispatch started and that the
// wallet reported as not sent.
func (r Record) CancelDispatch() (Record, error) {
	if r.snapshot.State != ReadyForReview || !r.snapshot.DispatchStarted {
		return Record{}, ErrInvalidTransition
	}
	r.snapshot.State = Cancelled
	return r, nil
}

// Revise invalidates unstarted preparation and increments the record revision by 1.
func (r Record) Revise() (Record, error) {
	if !r.revisable() {
		return Record{}, ErrInvalidTransition
	}
	if r.snapshot.Revision == math.MaxUint64 {
		return Record{}, ErrRevisionOverflow
	}
	r.snapshot.Revision++
	r.snapshot.State = Created
	r.snapshot.Mode = ""
	r.snapshot.GrantID = ""
	r.snapshot.BatchID = ""
	r.snapshot.DispatchStarted = false
	r.snapshot.Payment = chain.Payment{}
	r.snapshot.PayloadHash = [32]byte{}
	r.snapshot.TxHash = [32]byte{}
	return r, nil
}

// Submit transitions a ready_for_review record to submitted with a signed tx hash.
func (r Record) Submit(txHash [32]byte) (Record, error) {
	if r.snapshot.State != ReadyForReview {
		return Record{}, ErrInvalidTransition
	}
	if txHash == ([32]byte{}) {
		return Record{}, ErrInvalidRecord
	}
	r.snapshot.DispatchStarted = true
	r.snapshot.State = Submitted
	r.snapshot.TxHash = txHash
	return r, nil
}

// Unbind detaches an unapproved/pre-approval transaction hash (notTheApprovals)
// and returns the dispatched record to ready_for_review waiting for its own tx.
func (r Record) Unbind() (Record, error) {
	if r.snapshot.State != Submitted || !r.snapshot.DispatchStarted {
		return Record{}, ErrInvalidTransition
	}
	r.snapshot.State = ReadyForReview
	r.snapshot.TxHash = [32]byte{}
	return r, nil
}

// Drop marks an overdue dispatched or submitted record whose tx was never seen as dropped.
func (r Record) Drop() (Record, error) {
	if r.snapshot.State == ReadyForReview && r.snapshot.DispatchStarted {
		r.snapshot.State = Dropped
		return r, nil
	}
	if r.snapshot.State == Submitted {
		r.snapshot.State = Dropped
		return r, nil
	}
	return Record{}, ErrInvalidTransition
}

// Revive moves a dropped or replaced record back to submitted when its approved
// transaction lands on-chain after timeout/replacement. A cancelled record
// revives only when its dispatch started, so its payload reached the wallet.
func (r Record) Revive(txHash [32]byte) (Record, error) {
	switch {
	case txHash == ([32]byte{}):
		return Record{}, ErrInvalidTransition
	case r.snapshot.State == Dropped, r.snapshot.State == Replaced:
	case r.snapshot.State == Cancelled && r.snapshot.DispatchStarted:
	default:
		return Record{}, ErrInvalidTransition
	}
	if r.snapshot.State == Replaced && r.snapshot.TxHash != txHash {
		return Record{}, ErrInvalidTransition
	}
	r.snapshot.State = Submitted
	r.snapshot.TxHash = txHash
	return r, nil
}

// Track advances an in-flight record according to verified chain observations.
func (r Record) Track(next State, txHash [32]byte) (Record, error) {
	if !r.inFlight() {
		return Record{}, ErrInvalidTransition
	}
	switch next {
	case Submitted:
		if txHash == ([32]byte{}) {
			return Record{}, ErrInvalidRecord
		}
		// Submitted -> Submitted (speed-up rebind), Included/Confirmed -> Submitted (reorg),
		// or Dropped -> Submitted (revive / nonce recovery).
		if (r.snapshot.State == Included || r.snapshot.State == Confirmed) && txHash != r.snapshot.TxHash {
			return Record{}, ErrInvalidTransition
		}
		r.snapshot.State = Submitted
		r.snapshot.TxHash = txHash
		return r, nil
	case Included:
		if txHash == ([32]byte{}) || (r.snapshot.TxHash != ([32]byte{}) && txHash != r.snapshot.TxHash) {
			return Record{}, ErrInvalidRecord
		}
		if r.snapshot.State != Submitted && r.snapshot.State != Included && r.snapshot.State != Dropped {
			return Record{}, ErrInvalidTransition
		}
		r.snapshot.State = Included
		r.snapshot.TxHash = txHash
		return r, nil
	case Confirmed:
		if txHash == ([32]byte{}) || (r.snapshot.TxHash != ([32]byte{}) && txHash != r.snapshot.TxHash) {
			return Record{}, ErrInvalidRecord
		}
		if r.snapshot.State != Submitted && r.snapshot.State != Included && r.snapshot.State != Confirmed && r.snapshot.State != Dropped {
			return Record{}, ErrInvalidTransition
		}
		r.snapshot.State = Confirmed
		r.snapshot.TxHash = txHash
		return r, nil
	case Final, Reverted:
		if txHash == ([32]byte{}) || (r.snapshot.TxHash != ([32]byte{}) && txHash != r.snapshot.TxHash) {
			return Record{}, ErrInvalidRecord
		}
		r.snapshot.State = next
		r.snapshot.TxHash = txHash
		return r, nil
	case Replaced:
		if txHash == ([32]byte{}) {
			return Record{}, ErrInvalidRecord
		}
		r.snapshot.State = Replaced
		r.snapshot.TxHash = txHash
		return r, nil
	case Dropped:
		if r.snapshot.State != Submitted && r.snapshot.State != Dropped {
			return Record{}, ErrInvalidTransition
		}
		r.snapshot.State = Dropped
		if txHash != ([32]byte{}) {
			r.snapshot.TxHash = txHash
		}
		return r, nil
	case Failed:
		if r.snapshot.State != Submitted {
			return Record{}, ErrInvalidTransition
		}
		r.snapshot.State = Failed
		return r, nil
	default:
		return Record{}, ErrInvalidTransition
	}
}

// Finish ends a pre-submission record with a non-execution terminal state.
func (r Record) Finish(next State) (Record, error) {
	if !r.finishable() {
		return Record{}, ErrInvalidTransition
	}
	switch next {
	case Explained:
		if r.snapshot.State != Created {
			return Record{}, ErrInvalidTransition
		}
	case Refused:
		if r.snapshot.DispatchStarted {
			return Record{}, ErrInvalidTransition
		}
	case Cancelled, Failed:
	default:
		return Record{}, ErrInvalidTransition
	}
	r.snapshot.State = next
	return r, nil
}

// IsBatchEligible reports whether one record satisfies the per-record DT-38
// batch eligibility rules (batching.md:27-33).
func IsBatchEligible(r Record) bool {
	s := r.snapshot
	return s.State == ReadyForReview &&
		s.Mode == ModeSign &&
		s.GrantID == "" &&
		!s.DispatchStarted &&
		validPreparation(s.Payment, s.PayloadHash)
}

// BatchEligible enforces batching.md:27-33 across a candidate slice of records:
// 2 to 10 records, all ready_for_review, mode == sign, manual non-grant,
// unstarted dispatch, identical sender and chain, and distinct record IDs.
func BatchEligible(records []Record) error {
	if len(records) < MinBatchSize || len(records) > MaxBatchSize {
		return fmt.Errorf("%w: batch requires %d to %d records, got %d", ErrNotBatchEligible, MinBatchSize, MaxBatchSize, len(records))
	}
	var wantSender core.Address
	var wantChain core.ChainID
	seen := make(map[string]struct{}, len(records))
	for i, rec := range records {
		s := rec.snapshot
		if _, err := Restore(s); err != nil {
			return fmt.Errorf("%w: record %d is invalid", ErrNotBatchEligible, i)
		}
		if s.State != ReadyForReview {
			return fmt.Errorf("%w: record %s state is %s, want %s", ErrNotBatchEligible, s.ID, s.State, ReadyForReview)
		}
		if s.Mode != ModeSign {
			return fmt.Errorf("%w: record %s mode is %s, want %s", ErrNotBatchEligible, s.ID, s.Mode, ModeSign)
		}
		if s.GrantID != "" {
			return fmt.Errorf("%w: record %s is grant-paid", ErrNotBatchEligible, s.ID)
		}
		if s.DispatchStarted {
			return fmt.Errorf("%w: record %s dispatch already started", ErrNotBatchEligible, s.ID)
		}
		if _, dup := seen[s.ID]; dup {
			return fmt.Errorf("%w: duplicate record id %s", ErrNotBatchEligible, s.ID)
		}
		seen[s.ID] = struct{}{}
		if i == 0 {
			wantSender = s.Payment.From
			wantChain = s.Payment.ChainID
		} else {
			if s.Payment.From != wantSender {
				return fmt.Errorf("%w: record %s sender mismatch", ErrNotBatchEligible, s.ID)
			}
			if s.Payment.ChainID != wantChain {
				return fmt.Errorf("%w: record %s chain mismatch", ErrNotBatchEligible, s.ID)
			}
		}
	}
	return nil
}

// Follows verifies that after is a single permitted transition from before,
// strictly preserving immutable identity and monotonic revision semantics.
func Follows(before, after Snapshot) bool {
	if before.Identity != after.Identity {
		return false
	}
	if after.Revision < before.Revision {
		return false
	}
	current, err := Restore(before)
	if err != nil {
		return false
	}
	if _, err := Restore(after); err != nil {
		return false
	}

	var next Record
	switch {
	case before.Revision < math.MaxUint64 && after.Revision == before.Revision+1:
		next, err = current.Revise()
	case after.Revision != before.Revision:
		return false
	case before.State == ReadyForReview && after.State == ReadyForReview:
		switch {
		case !before.DispatchStarted && after.DispatchStarted && before.BatchID == after.BatchID:
			next, err = current.MarkDispatchStarted()
		case before.BatchID == "" && after.BatchID != "" && !before.DispatchStarted && !after.DispatchStarted:
			next, err = current.AttachBatch(after.BatchID)
		default:
			return false
		}
	case before.State == Submitted && after.State == ReadyForReview:
		next, err = current.Unbind()
	case after.State == Proposed:
		next, err = current.Propose(after.Payment)
	case after.State == NeedsChoice || after.State == NeedsConfirmation:
		next, err = current.WaitFor(after.State)
	case after.State == ReadyForReview:
		next, err = current.ReadyWithMode(after.Payment, after.PayloadHash, after.Mode, after.GrantID)
	case before.State == ReadyForReview && after.State == Submitted:
		next, err = current.Submit(after.TxHash)
	case before.State == ReadyForReview && after.State == Dropped:
		next, err = current.Drop()
	case (before.State == Dropped || before.State == Replaced || before.State == Cancelled) && after.State == Submitted:
		next, err = current.Revive(after.TxHash)
	case before.State == ReadyForReview && before.DispatchStarted && after.State == Cancelled:
		next, err = current.CancelDispatch()
	case current.inFlight() && isTrackingTarget(after.State):
		next, err = current.Track(after.State, after.TxHash)
	case before.State == ReadyForReview && after.State == Cancelled && !before.DispatchStarted && before.Mode == ModeSign && before.GrantID == "" && after.BatchID == "":
		next, err = current.Discard()
	default:
		next, err = current.Finish(after.State)
	}
	return err == nil && next.Snapshot() == after
}

func isTrackingTarget(s State) bool {
	switch s {
	case Submitted, Included, Confirmed, Final, Reverted, Replaced, Dropped, Failed:
		return true
	default:
		return false
	}
}

func (r Record) revisable() bool {
	switch r.snapshot.State {
	case Created, Proposed, NeedsChoice, NeedsConfirmation:
		return true
	case ReadyForReview:
		return !r.snapshot.DispatchStarted
	default:
		return false
	}
}

func (r Record) finishable() bool {
	switch r.snapshot.State {
	case Created, Proposed, NeedsChoice, NeedsConfirmation, ReadyForReview:
		return true
	default:
		return false
	}
}

func (r Record) inFlight() bool {
	switch r.snapshot.State {
	case Submitted, Included, Confirmed, Dropped:
		return true
	default:
		return false
	}
}

func validIdentity(identity Identity) bool {
	return identity.ID != "" &&
		identity.PlanID != "" &&
		identity.ThreadID != "" &&
		identity.TurnID != "" &&
		identity.DependsOn != identity.ID &&
		(identity.StepIndex != 0 || identity.DependsOn == "")
}

func validPreparedMode(mode Mode, grantID string) bool {
	switch mode {
	case ModeSign:
		return grantID == ""
	case ModeDelegated:
		return grantID != ""
	default:
		return false
	}
}

func validPreparation(payment chain.Payment, hash [32]byte) bool {
	return hash != ([32]byte{}) && validPayment(payment)
}

func validProposal(payment chain.Payment, hash [32]byte) bool {
	return hash == ([32]byte{}) && validPayment(payment)
}

func validPayment(payment chain.Payment) bool {
	if err := payment.ChainID.Validate(); err != nil {
		return false
	}
	if payment.From.IsZero() || payment.To.IsZero() || payment.From == payment.To {
		return false
	}
	if payment.Asset == "" || payment.Amount.IsZero() {
		return false
	}
	if strings.EqualFold(payment.Asset, "ETH") {
		return payment.Token.IsZero()
	}
	return !payment.Token.IsZero()
}
