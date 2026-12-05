// Package attempt implements the execution attempt state machine with strict
// binding to prepared records and policy decisions, nullable batch membership,
// quoted vs signed fee tracking, and 2-minute staleness detection.
package attempt

import (
	"errors"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/permission"
	"accesslayer/internal/record"
)

// State identifies the execution lifecycle of one attempt.
type State string

const (
	Created     State = "created"
	Dispatching State = "dispatching"
	Unknown     State = "unknown"
	Submitted   State = "submitted"
	Included    State = "included"
	Confirmed   State = "confirmed"
	Final       State = "final"
	Reverted    State = "reverted"
	Replaced    State = "replaced"
	Dropped     State = "dropped"
	NotSent     State = "not_sent"
	Cancelled   State = "cancelled"
)

// StaleAfter is the maximum age of an unsubmitted execution attempt before its
// fee quote and approval must be refreshed.
const StaleAfter = 2 * time.Minute

var (
	// ErrInvalidAttempt indicates missing or inconsistent attempt bindings or fields.
	ErrInvalidAttempt = errors.New("attempt: invalid attempt")
	// ErrInvalidTransition indicates a disallowed attempt state transition.
	ErrInvalidTransition = errors.New("attempt: invalid state transition")
)

// FeeQuote captures the pre-sign gas and fee bounds shown during review.
type FeeQuote struct {
	GasLimit    uint64
	MaxFee      core.Units
	PriorityFee core.Units
}

// SignedFees captures the on-chain signed gas parameters and settled fee.
type SignedFees struct {
	GasLimit     uint64
	FeeCap       core.Units
	TipCap       core.Units
	ActualFeeWei core.Units
}

// Replacement records the transaction that took the attempt's nonce in the
// wallet, and what it was (see observe.ReplacementKind).
type Replacement struct {
	Kind string
	Hash [32]byte
}

// Snapshot is a copy of an Attempt's persisted fields.
type Snapshot struct {
	ID                string
	RecordID          string
	Revision          uint64
	PayloadHash       [32]byte
	RiskHash          [32]byte
	Mode              permission.Mode
	BatchID           *string
	State             State
	TxHash            [32]byte
	Nonce             *uint64
	QuotedGasLimit    uint64
	QuotedMaxFee      core.Units
	QuotedPriorityFee core.Units
	SignedGasLimit    uint64
	SignedFeeCap      core.Units
	SignedTipCap      core.Units
	ActualFeeWei      core.Units
	FeeEdited         bool
	CreatedAt         time.Time
	UpdatedAt         time.Time
	Replacement       *Replacement `json:",omitempty"`
}

// Attempt enforces legal execution transitions while preserving immutable bindings.
type Attempt struct {
	snapshot Snapshot
}

// New binds a new Created attempt to a prepared record, matching positive
// policy decision, fee quote, and creation timestamp.
func New(id string, prepared record.Record, decision permission.Decision, quote FeeQuote, now time.Time) (Attempt, error) {
	rec := prepared.Snapshot()
	binding := decision.Binding
	if id == "" || now.IsZero() || rec.State != record.ReadyForReview ||
		binding.RecordID != rec.ID || binding.Revision != rec.Revision ||
		binding.PayloadHash == ([32]byte{}) || binding.RiskHash == ([32]byte{}) ||
		!positive(decision.Outcome, binding.Mode) || decision.Reason != "" {
		return Attempt{}, ErrInvalidAttempt
	}

	var batchID *string
	switch binding.Mode {
	case permission.Manual:
		if binding.BatchID != "" || binding.PayloadHash != rec.PayloadHash || binding.Payment != rec.Payment ||
			rec.Mode != record.ModeSign || rec.GrantID != "" {
			return Attempt{}, ErrInvalidAttempt
		}
	case permission.ManualBatch:
		if binding.BatchID == "" || rec.Mode != record.ModeSign || rec.GrantID != "" ||
			binding.Payment.From != rec.Payment.From || binding.Payment.ChainID != rec.Payment.ChainID ||
			(rec.BatchID != "" && rec.BatchID != binding.BatchID) {
			return Attempt{}, ErrInvalidAttempt
		}
		bid := binding.BatchID
		batchID = &bid
	case permission.Delegated:
		if binding.BatchID != "" || binding.PayloadHash != rec.PayloadHash || binding.Payment != rec.Payment ||
			rec.Mode != record.ModeDelegated || rec.GrantID == "" {
			return Attempt{}, ErrInvalidAttempt
		}
	default:
		return Attempt{}, ErrInvalidAttempt
	}

	return Attempt{snapshot: Snapshot{
		ID:                id,
		RecordID:          rec.ID,
		Revision:          rec.Revision,
		PayloadHash:       binding.PayloadHash,
		RiskHash:          binding.RiskHash,
		Mode:              binding.Mode,
		BatchID:           batchID,
		State:             Created,
		QuotedGasLimit:    quote.GasLimit,
		QuotedMaxFee:      quote.MaxFee,
		QuotedPriorityFee: quote.PriorityFee,
		CreatedAt:         now,
		UpdatedAt:         now,
	}}, nil
}

// Restore validates a persisted attempt snapshot before constructing an Attempt.
func Restore(value Snapshot) (Attempt, error) {
	if value.ID == "" || value.RecordID == "" || value.Revision == 0 ||
		value.PayloadHash == ([32]byte{}) || value.RiskHash == ([32]byte{}) ||
		!validMode(value.Mode) || value.CreatedAt.IsZero() {
		return Attempt{}, ErrInvalidAttempt
	}
	if value.Mode == permission.ManualBatch {
		if value.BatchID == nil || *value.BatchID == "" {
			return Attempt{}, ErrInvalidAttempt
		}
	} else if value.BatchID != nil {
		return Attempt{}, ErrInvalidAttempt
	}
	if !value.UpdatedAt.IsZero() && value.UpdatedAt.Before(value.CreatedAt) {
		return Attempt{}, ErrInvalidAttempt
	}
	if r := value.Replacement; r != nil && (r.Kind == "" || r.Hash == ([32]byte{})) {
		return Attempt{}, ErrInvalidAttempt
	}

	walletMode := isWalletMode(value.Mode)
	switch value.State {
	case Created, Cancelled:
		if value.TxHash != ([32]byte{}) {
			return Attempt{}, ErrInvalidAttempt
		}
	case Dispatching:
		if walletMode != (value.TxHash == ([32]byte{})) {
			return Attempt{}, ErrInvalidAttempt
		}
	case Unknown:
		if !walletMode && value.TxHash == ([32]byte{}) {
			return Attempt{}, ErrInvalidAttempt
		}
	case Dropped:
	case NotSent:
		if !walletMode || value.TxHash != ([32]byte{}) {
			return Attempt{}, ErrInvalidAttempt
		}
	case Submitted, Included, Confirmed, Final, Reverted, Replaced:
		if value.TxHash == ([32]byte{}) {
			return Attempt{}, ErrInvalidAttempt
		}
	default:
		return Attempt{}, ErrInvalidAttempt
	}

	return Attempt{snapshot: cloneSnapshot(value)}, nil
}

// Snapshot returns an independent deep copy of the attempt's current values.
func (a Attempt) Snapshot() Snapshot {
	return cloneSnapshot(a.snapshot)
}

// IsStale reports whether an unsubmitted attempt (Created or Dispatching) has
// exceeded the 2-minute quote/dispatch staleness window (StaleAfter) or has
// invalid/backward timestamps. Submitted and terminal attempts are never stale.
func (a Attempt) IsStale(now time.Time) bool {
	if a.snapshot.State != Created && a.snapshot.State != Dispatching {
		return false
	}
	if a.snapshot.CreatedAt.IsZero() || now.IsZero() || now.Before(a.snapshot.CreatedAt) {
		return true
	}
	return now.Sub(a.snapshot.CreatedAt) > StaleAfter
}

// BeginWallet marks a manual or manual-batch wallet request before signing/broadcast.
func (a Attempt) BeginWallet() (Attempt, error) {
	if a.snapshot.State != Created || !isWalletMode(a.snapshot.Mode) {
		return Attempt{}, ErrInvalidTransition
	}
	next := cloneSnapshot(a.snapshot)
	next.State = Dispatching
	return Attempt{snapshot: next}, nil
}

// BeginBroadcast records a locally signed delegated transaction hash prior to broadcast.
func (a Attempt) BeginBroadcast(hash [32]byte) (Attempt, error) {
	if a.snapshot.State != Created || isWalletMode(a.snapshot.Mode) || hash == ([32]byte{}) {
		return Attempt{}, ErrInvalidTransition
	}
	next := cloneSnapshot(a.snapshot)
	next.State = Dispatching
	next.TxHash = hash
	return Attempt{snapshot: next}, nil
}

// MarkUnknown records an unresolved dispatch or submission awaiting reconciliation.
func (a Attempt) MarkUnknown() (Attempt, error) {
	if a.snapshot.State != Dispatching && a.snapshot.State != Submitted {
		return Attempt{}, ErrInvalidTransition
	}
	next := cloneSnapshot(a.snapshot)
	next.State = Unknown
	return Attempt{snapshot: next}, nil
}

// RememberWalletHash preserves an unresolved wallet hash for later reconciliation.
func (a Attempt) RememberWalletHash(hash [32]byte) (Attempt, error) {
	if !isWalletMode(a.snapshot.Mode) || hash == ([32]byte{}) ||
		(a.snapshot.State != Dispatching && a.snapshot.State != Unknown) ||
		(a.snapshot.TxHash != ([32]byte{}) && a.snapshot.TxHash != hash) {
		return Attempt{}, ErrInvalidTransition
	}
	next := cloneSnapshot(a.snapshot)
	next.State = Unknown
	next.TxHash = hash
	return Attempt{snapshot: next}, nil
}

// ForgetWalletHash clears an unverified wallet result after payload or nonce
// verification rejects it. The approval remains eligible for nonce recovery.
func (a Attempt) ForgetWalletHash() (Attempt, error) {
	if !isWalletMode(a.snapshot.Mode) || a.snapshot.State != Unknown || a.snapshot.Nonce != nil {
		return Attempt{}, ErrInvalidTransition
	}
	next := cloneSnapshot(a.snapshot)
	next.TxHash = [32]byte{}
	return Attempt{snapshot: next}, nil
}

// MarkSubmitted records the verified transaction hash returned after dispatch.
func (a Attempt) MarkSubmitted(hash [32]byte) (Attempt, error) {
	if (a.snapshot.State != Dispatching && a.snapshot.State != Unknown) || hash == ([32]byte{}) ||
		(a.snapshot.TxHash != ([32]byte{}) && a.snapshot.TxHash != hash) {
		return Attempt{}, ErrInvalidTransition
	}
	next := cloneSnapshot(a.snapshot)
	next.State = Submitted
	next.TxHash = hash
	return Attempt{snapshot: next}, nil
}

// MarkNotSent closes a wallet dispatch with a confirmed no-submission outcome.
func (a Attempt) MarkNotSent() (Attempt, error) {
	if a.snapshot.State != Dispatching || !isWalletMode(a.snapshot.Mode) {
		return Attempt{}, ErrInvalidTransition
	}
	next := cloneSnapshot(a.snapshot)
	next.State = NotSent
	return Attempt{snapshot: next}, nil
}

// Cancel closes an attempt before dispatch begins.
func (a Attempt) Cancel() (Attempt, error) {
	if a.snapshot.State != Created {
		return Attempt{}, ErrInvalidTransition
	}
	next := cloneSnapshot(a.snapshot)
	next.State = Cancelled
	return Attempt{snapshot: next}, nil
}

// Rebind follows a verified wallet speed-up or fee-bump replacement at the same
// nonce with identical locked payload fields (Lineage A follow rule).
func (a Attempt) Rebind(newHash [32]byte, nonce uint64) (Attempt, error) {
	if !a.Tracking() || newHash == ([32]byte{}) {
		return Attempt{}, ErrInvalidTransition
	}
	if a.snapshot.Nonce != nil && *a.snapshot.Nonce != nonce {
		return Attempt{}, ErrInvalidAttempt
	}
	next := cloneSnapshot(a.snapshot)
	next.State = Submitted
	next.TxHash = newHash
	n := nonce
	next.Nonce = &n
	return Attempt{snapshot: next}, nil
}

// Revive moves a dropped or replaced attempt back to submitted when its bound
// transaction is observed included on-chain (P-03b). It also revives a
// not_sent attempt whose reviewed payload landed at its nonce after the
// wallet reported that it sent nothing.
func (a Attempt) Revive(hash [32]byte) (Attempt, error) {
	switch a.snapshot.State {
	case Dropped, Replaced, NotSent:
	default:
		return Attempt{}, ErrInvalidTransition
	}
	if hash == ([32]byte{}) {
		return Attempt{}, ErrInvalidTransition
	}
	if a.snapshot.State == Replaced && a.snapshot.TxHash != hash {
		return Attempt{}, ErrInvalidTransition
	}
	next := cloneSnapshot(a.snapshot)
	next.State = Submitted
	next.TxHash = hash
	return Attempt{snapshot: next}, nil
}

// RecordSignedFees updates observed signed fee fields, ActualFeeWei, and sets
// FeeEdited when any signed gas parameter differs from the quoted review bounds.
// User fee edits are recorded for display and ledger accounting and never fail settlement.
func (a Attempt) RecordSignedFees(signed SignedFees) (Attempt, error) {
	switch a.snapshot.State {
	case Created, Cancelled, NotSent:
		return Attempt{}, ErrInvalidTransition
	}
	next := cloneSnapshot(a.snapshot)
	next.SignedGasLimit = signed.GasLimit
	next.SignedFeeCap = signed.FeeCap
	next.SignedTipCap = signed.TipCap
	if !signed.ActualFeeWei.IsZero() {
		next.ActualFeeWei = signed.ActualFeeWei
	}
	next.FeeEdited = feesDifferFromQuote(next.QuotedGasLimit, next.QuotedMaxFee, next.QuotedPriorityFee, signed)
	return Attempt{snapshot: next}, nil
}

// Tracking reports whether an attempt still requires chain reconciliation.
func (a Attempt) Tracking() bool {
	switch a.snapshot.State {
	case Dispatching, Unknown, Submitted, Included, Confirmed, Dropped:
		return true
	default:
		return false
	}
}

// Track applies a verified chain observation to an in-flight attempt.
func (a Attempt) Track(state State, hash [32]byte) (Attempt, error) {
	if !a.Tracking() {
		return Attempt{}, ErrInvalidTransition
	}
	switch state {
	case Unknown, Submitted, Included, Confirmed, Final, Reverted, Replaced, Dropped:
	default:
		return Attempt{}, ErrInvalidTransition
	}
	if state != Unknown && state != Dropped && hash == ([32]byte{}) {
		return Attempt{}, ErrInvalidAttempt
	}
	if state != Replaced && a.snapshot.TxHash != ([32]byte{}) && a.snapshot.TxHash != hash {
		return Attempt{}, ErrInvalidAttempt
	}
	if state == Included && a.snapshot.State == Confirmed {
		return Attempt{}, ErrInvalidTransition
	}
	next := cloneSnapshot(a.snapshot)
	next.State = state
	next.TxHash = hash
	return Attempt{snapshot: next}, nil
}

// Follows verifies one permitted attempt state transition while keeping
// immutable attempt bindings intact.
func Follows(before, after Snapshot) bool {
	if before.ID != after.ID ||
		before.RecordID != after.RecordID ||
		before.Revision != after.Revision ||
		before.PayloadHash != after.PayloadHash ||
		before.RiskHash != after.RiskHash ||
		before.Mode != after.Mode ||
		!equalStringPtr(before.BatchID, after.BatchID) ||
		before.QuotedGasLimit != after.QuotedGasLimit ||
		before.QuotedMaxFee != after.QuotedMaxFee ||
		before.QuotedPriorityFee != after.QuotedPriorityFee ||
		!before.CreatedAt.Equal(after.CreatedAt) {
		return false
	}
	current, err := Restore(before)
	if err != nil {
		return false
	}
	if _, err := Restore(after); err != nil {
		return false
	}

	var next Attempt
	switch after.State {
	case Dispatching:
		if isWalletMode(before.Mode) {
			next, err = current.BeginWallet()
		} else {
			next, err = current.BeginBroadcast(after.TxHash)
		}
	case Unknown:
		if current.Tracking() && before.State != Dispatching && before.State != Submitted {
			next, err = current.Track(Unknown, after.TxHash)
			break
		}
		if after.TxHash != before.TxHash {
			next, err = current.RememberWalletHash(after.TxHash)
		} else {
			next, err = current.MarkUnknown()
		}
	case Submitted:
		switch {
		case before.State == Dropped || before.State == Replaced || before.State == NotSent:
			next, err = current.Revive(after.TxHash)
		case before.State == Included || before.State == Confirmed:
			next, err = current.Track(Submitted, after.TxHash)
		case before.State == Submitted && before.TxHash != after.TxHash && after.Nonce != nil:
			next, err = current.Rebind(after.TxHash, *after.Nonce)
		default:
			next, err = current.MarkSubmitted(after.TxHash)
		}
	case NotSent:
		next, err = current.MarkNotSent()
	case Cancelled:
		next, err = current.Cancel()
	case Included, Confirmed, Final, Reverted, Replaced, Dropped:
		next, err = current.Track(after.State, after.TxHash)
	default:
		return false
	}
	if err != nil {
		return false
	}
	got := next.Snapshot()
	return got.State == after.State && got.TxHash == after.TxHash
}

func feesDifferFromQuote(quotedGas uint64, quotedMax, quotedTip core.Units, signed SignedFees) bool {
	if quotedGas > 0 && signed.GasLimit > 0 && signed.GasLimit != quotedGas {
		return true
	}
	if !quotedMax.IsZero() && signed.FeeCap.Cmp(quotedMax) != 0 {
		return true
	}
	if !quotedTip.IsZero() && signed.TipCap.Cmp(quotedTip) != 0 {
		return true
	}
	return false
}

func isWalletMode(mode permission.Mode) bool {
	return mode == permission.Manual || mode == permission.ManualBatch
}

func validMode(mode permission.Mode) bool {
	return mode == permission.Manual || mode == permission.ManualBatch || mode == permission.Delegated
}

func positive(outcome permission.Outcome, mode permission.Mode) bool {
	switch mode {
	case permission.Manual:
		return outcome == permission.NeedsWalletApproval
	case permission.ManualBatch:
		return outcome == permission.NeedsBatchApproval
	case permission.Delegated:
		return outcome == permission.GrantEligible
	default:
		return false
	}
}

func cloneSnapshot(s Snapshot) Snapshot {
	if s.BatchID != nil {
		b := *s.BatchID
		s.BatchID = &b
	}
	if s.Replacement != nil {
		r := *s.Replacement
		s.Replacement = &r
	}
	if s.Nonce != nil {
		n := *s.Nonce
		s.Nonce = &n
	}
	return s
}

func equalStringPtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
