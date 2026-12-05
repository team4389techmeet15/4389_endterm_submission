package observe

import (
	"context"
	"errors"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain/track"
	"accesslayer/internal/core"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

const (
	// DefaultDropAfter is how long an unseen transaction waits before dropping (P-03e).
	DefaultDropAfter = 30 * time.Minute
	// DefaultReplayWindow is how long after start an approval stays watched (P-03d).
	DefaultReplayWindow = 2 * DefaultDropAfter
)

// ReconcileAction identifies the state-machine transition computed by Reconcile.
type ReconcileAction string

const (
	ActionNoop                 ReconcileAction = "noop"
	ActionTrack                ReconcileAction = "track"
	ActionSettle               ReconcileAction = "settle"
	ActionReorg                ReconcileAction = "reorg"
	ActionRevive               ReconcileAction = "revive"
	ActionGiveUp               ReconcileAction = "give_up"
	ActionDrop                 ReconcileAction = "drop"
	ActionUnbindUnapproved     ReconcileAction = "unbind_unapproved"
	ActionPostSignMismatch     ReconcileAction = "post_sign_mismatch"
	ActionNeedNonceCheck       ReconcileAction = "need_nonce_check"
	ActionNeedReplacementCheck ReconcileAction = "need_replacement_check"
)

// ReconcileInput carries all inputs for pure, lock-free attempt reconciliation.
type ReconcileInput struct {
	State             attempt.State
	CurrentTxHash     [32]byte
	NonceAtApproval   uint64
	ObservedNonce     *uint64
	IncludedBlock     uint64
	IncludedBlockHash common.Hash
	StartedAt         time.Time
	Now               time.Time
	DropAfter         time.Duration
	Profile           track.Profile
	Obs               *Observation
	ObsErr            error
	ReorgMoved        bool
	ReorgLagging      bool
	LatestSenderNonce *uint64
}

// ReconcileDecision is the pure state-transition output of Reconcile.
type ReconcileDecision struct {
	Action            ReconcileAction
	NextState         attempt.State
	TxHash            [32]byte
	TxNonce           *uint64
	Finality          track.Finality
	BlockNumber       uint64
	BlockHash         common.Hash
	GasLimit          uint64
	FeeCap            core.Units
	TipCap            core.Units
	EffectiveGasPrice core.Units
	ActualFeeWei      core.Units
	FeeEdited         bool
	FeeAboveEstimate  bool
	ClearInclusion    bool
	RemoveLedger      bool
	ClearTxHash       bool
	UnapprovedTxHash  [32]byte
	UnapprovedNonce   uint64
	Err               error
}

// Reconcile evaluates Lineage A's verified tracking rules purely from current
// state and already-fetched chain observations, with zero locks or network I/O.
//
// Encoded rules:
//   - lagging RPC never regresses finality or clears inclusion
//   - verified reorg returns to Submitted and removes stale ledger rows
//   - revive moves Dropped/Replaced back to Submitted ONLY once included on-chain
//   - notTheApprovals unbinds a first-seen tx whose nonce < NonceAtApproval
//   - user fee edits (FeeEdited / FeeAboveEstimate) NEVER block settlement
//   - once a tx's nonce was seen, it is never dropped by time (waits for replacement check)
func Reconcile(in ReconcileInput) ReconcileDecision {
	dropAfter := in.DropAfter
	if dropAfter <= 0 {
		dropAfter = DefaultDropAfter
	}

	// 1. Lagging RPC backend: keep current state unchanged.
	if in.ReorgLagging {
		return ReconcileDecision{Action: ActionNoop, NextState: in.State, TxHash: in.CurrentTxHash}
	}

	// 2. Verified reorg on previously included transaction.
	if in.ReorgMoved || (in.IncludedBlock > 0 && errors.Is(in.ObsErr, ErrReorg)) {
		return ReconcileDecision{
			Action:         ActionReorg,
			NextState:      attempt.Submitted,
			TxHash:         in.CurrentTxHash,
			ClearInclusion: true,
			RemoveLedger:   true,
			Err:            ErrReorg,
		}
	}

	// 3. Revive rule (P-03b): a dropped or replaced record whose bound tx lands
	// included on-chain revives to Submitted. Pending-only txs never revive.
	if (in.State == attempt.Dropped || in.State == attempt.Replaced) && in.CurrentTxHash != ([32]byte{}) {
		if in.Obs != nil && (in.Obs.Status == Succeeded || in.Obs.Status == Reverted) {
			n := in.Obs.Nonce
			return ReconcileDecision{
				Action:            ActionRevive,
				NextState:         attempt.Submitted,
				TxHash:            in.CurrentTxHash,
				TxNonce:           &n,
				GasLimit:          in.Obs.SignedGasLimit,
				FeeCap:            in.Obs.SignedFeeCap,
				TipCap:            in.Obs.SignedTipCap,
				EffectiveGasPrice: in.Obs.EffectiveGasPrice,
				ActualFeeWei:      in.Obs.ActualFeeWei,
				FeeEdited:         in.Obs.FeeEdited,
				FeeAboveEstimate:  in.Obs.FeeAboveEstimate,
			}
		}
		if in.State == attempt.Dropped && in.LatestSenderNonce != nil && *in.LatestSenderNonce > in.NonceAtApproval {
			return ReconcileDecision{Action: ActionGiveUp, NextState: attempt.Dropped, TxHash: in.CurrentTxHash}
		}
		return ReconcileDecision{Action: ActionNoop, NextState: in.State, TxHash: in.CurrentTxHash}
	}

	// 4. Observation error handling.
	if in.ObsErr != nil {
		if errors.Is(in.ObsErr, ErrMismatch) || errors.Is(in.ObsErr, track.ErrPostSignMismatch) {
			return ReconcileDecision{
				Action:    ActionPostSignMismatch,
				NextState: in.State,
				TxHash:    in.CurrentTxHash,
				Err:       in.ObsErr,
			}
		}
		if errors.Is(in.ObsErr, ErrNotFound) {
			if in.ObservedNonce == nil {
				if isOverdue(in.StartedAt, in.Now, dropAfter) {
					return ReconcileDecision{
						Action:    ActionDrop,
						NextState: attempt.Dropped,
						TxHash:    in.CurrentTxHash,
					}
				}
				return ReconcileDecision{
					Action:    ActionNeedNonceCheck,
					NextState: in.State,
					TxHash:    in.CurrentTxHash,
				}
			}
			// Once seen, never drop by time; check replacement once nonce passes.
			if in.LatestSenderNonce != nil && *in.LatestSenderNonce > *in.ObservedNonce {
				return ReconcileDecision{
					Action:    ActionNeedReplacementCheck,
					NextState: in.State,
					TxHash:    in.CurrentTxHash,
				}
			}
			return ReconcileDecision{Action: ActionNoop, NextState: in.State, TxHash: in.CurrentTxHash}
		}
		return ReconcileDecision{Action: ActionNoop, NextState: in.State, TxHash: in.CurrentTxHash, Err: in.ObsErr}
	}

	if in.Obs == nil {
		return ReconcileDecision{Action: ActionNoop, NextState: in.State, TxHash: in.CurrentTxHash}
	}

	// 5. notTheApprovals rule (P-03c): first sight of a tx whose nonce predates approval.
	if in.ObservedNonce == nil && in.Obs.Nonce < in.NonceAtApproval {
		return ReconcileDecision{
			Action:           ActionUnbindUnapproved,
			NextState:        attempt.Dispatching,
			ClearTxHash:      true,
			UnapprovedTxHash: in.Obs.TxHash,
			UnapprovedNonce:  in.Obs.Nonce,
			Err:              ErrUnapprovedTransaction,
		}
	}

	n := in.Obs.Nonce

	// 6. Pending observation: preserve signed gas/fee fields and FeeEdited.
	if in.Obs.Status == Pending {
		return ReconcileDecision{
			Action:           ActionTrack,
			NextState:        attempt.Submitted,
			TxHash:           in.Obs.TxHash,
			TxNonce:          &n,
			GasLimit:         in.Obs.SignedGasLimit,
			FeeCap:           in.Obs.SignedFeeCap,
			TipCap:           in.Obs.SignedTipCap,
			FeeEdited:        in.Obs.FeeEdited,
			FeeAboveEstimate: in.Obs.FeeAboveEstimate,
		}
	}

	// 7. Mined observation (Succeeded or Reverted): user fee edits NEVER block settlement.
	if in.Obs.Status == Reverted {
		return ReconcileDecision{
			Action:            ActionSettle,
			NextState:         attempt.Reverted,
			TxHash:            in.Obs.TxHash,
			TxNonce:           &n,
			BlockNumber:       in.Obs.BlockNumber,
			BlockHash:         in.Obs.BlockHash,
			GasLimit:          in.Obs.SignedGasLimit,
			FeeCap:            in.Obs.SignedFeeCap,
			TipCap:            in.Obs.SignedTipCap,
			EffectiveGasPrice: in.Obs.EffectiveGasPrice,
			ActualFeeWei:      in.Obs.ActualFeeWei,
			FeeEdited:         in.Obs.FeeEdited,
			FeeAboveEstimate:  in.Obs.FeeAboveEstimate,
		}
	}

	finality := track.Settle(in.Profile, in.Obs.BlockNumber, in.Obs.LatestBlock, in.Obs.FinalizedBlock)
	if curFin, ok := attemptFinality(in.State); ok {
		finality = track.PreserveHigherState(curFin, finality)
	}
	return ReconcileDecision{
		Action:            ActionSettle,
		NextState:         finalityToAttemptState(finality),
		TxHash:            in.Obs.TxHash,
		TxNonce:           &n,
		Finality:          finality,
		BlockNumber:       in.Obs.BlockNumber,
		BlockHash:         in.Obs.BlockHash,
		GasLimit:          in.Obs.SignedGasLimit,
		FeeCap:            in.Obs.SignedFeeCap,
		TipCap:            in.Obs.SignedTipCap,
		EffectiveGasPrice: in.Obs.EffectiveGasPrice,
		ActualFeeWei:      in.Obs.ActualFeeWei,
		FeeEdited:         in.Obs.FeeEdited,
		FeeAboveEstimate:  in.Obs.FeeAboveEstimate,
	}
}

// Watch represents one active/watched approval examined during sender nonce recovery.
type Watch struct {
	AttemptID       string
	RecordID        string
	BatchID         string
	State           attempt.State
	Expected        track.Expected
	NonceAtApproval uint64
	TxHash          [32]byte
	ObservedNonce   *uint64
}

// AccountAction classifies how a mined transaction from the sender maps to watched approvals.
type AccountAction string

const (
	AccountAlreadyAccounted AccountAction = "already_accounted"
	AccountUnrelated        AccountAction = "unrelated"
	AccountBind             AccountAction = "bind"
	AccountSpeedUpDeferred  AccountAction = "speed_up_deferred"
	AccountFollowDropped    AccountAction = "follow_dropped"
	AccountWait             AccountAction = "wait"
	AccountUnapproved       AccountAction = "unapproved"
)

// AccountDecision is the pure result of Lineage A's account rule for one mined transaction.
type AccountDecision struct {
	Action            AccountAction
	TxHash            [32]byte
	Nonce             uint64
	TargetAttemptIDs  []string
	WaitingAttemptIDs []string
	Err               error
}

// Account implements Lineage A's exact closed-tab and duplicate-signing accounting
// rules (pipeline/track.go:account) as a pure function with zero I/O or locks.
func Account(tx *types.Transaction, watches []Watch, alreadyAccounted bool) AccountDecision {
	if tx == nil {
		return AccountDecision{Action: AccountUnrelated}
	}
	hash := [32]byte(tx.Hash())
	nonce := tx.Nonce()
	if alreadyAccounted {
		return AccountDecision{Action: AccountAlreadyAccounted, TxHash: hash, Nonce: nonce}
	}

	var open *Watch
	var bound []*Watch
	for i := range watches {
		w := &watches[i]
		if w.NonceAtApproval > nonce {
			continue
		}
		if _, diffs, err := track.Verify(tx, tx.Hash(), w.Expected); err != nil || len(diffs) > 0 {
			continue
		}
		switch {
		case w.TxHash == ([32]byte{}) && (w.State == attempt.Dispatching || w.State == attempt.Unknown || w.State == attempt.Dropped) && open == nil:
			open = w
		case w.TxHash != ([32]byte{}):
			bound = append(bound, w)
		}
	}

	// Closed tab or dropped-while-waiting: bind tx to earliest open match plus batch siblings.
	if open != nil {
		targets := []string{open.AttemptID}
		if open.BatchID != "" {
			for i := range watches {
				w := &watches[i]
				if w == open {
					continue
				}
				if w.BatchID == open.BatchID && w.TxHash == ([32]byte{}) &&
					(w.State == attempt.Dispatching || w.State == attempt.Unknown || w.State == attempt.Dropped) {
					targets = append(targets, w.AttemptID)
				}
			}
		}
		return AccountDecision{
			Action:           AccountBind,
			TxHash:           hash,
			Nonce:            nonce,
			TargetAttemptIDs: targets,
		}
	}

	// Same-nonce speed-up of an in-flight bound tx: left to CheckReplacement/follow.
	for _, w := range bound {
		if w.ObservedNonce != nil && *w.ObservedNonce == nonce {
			return AccountDecision{
				Action:           AccountSpeedUpDeferred,
				TxHash:           hash,
				Nonce:            nonce,
				TargetAttemptIDs: []string{w.AttemptID},
			}
		}
	}

	// Dropped bound attempt whose own tx was never seen: follow this match as its speed-up.
	for _, w := range bound {
		if w.ObservedNonce == nil && w.State == attempt.Dropped {
			return AccountDecision{
				Action:           AccountFollowDropped,
				TxHash:           hash,
				Nonce:            nonce,
				TargetAttemptIDs: []string{w.AttemptID},
			}
		}
	}

	// In-flight bound watches whose own tx nonce is still unknown: hold watermark and wait.
	var waiting []string
	for _, w := range bound {
		if w.ObservedNonce == nil {
			waiting = append(waiting, w.AttemptID)
		}
	}
	if len(waiting) > 0 {
		return AccountDecision{
			Action:            AccountWait,
			TxHash:            hash,
			Nonce:             nonce,
			WaitingAttemptIDs: waiting,
		}
	}
	if len(bound) == 0 {
		return AccountDecision{Action: AccountUnrelated, TxHash: hash, Nonce: nonce}
	}

	// Second signing of an already-bound approval at a different nonce -> UNAPPROVED_TRANSACTION!
	return AccountDecision{
		Action:           AccountUnapproved,
		TxHash:           hash,
		Nonce:            nonce,
		TargetAttemptIDs: []string{bound[len(bound)-1].AttemptID},
		Err:              ErrUnapprovedTransaction,
	}
}

// RecoveryResult summarizes one lock-free nonce-scan recovery pass.
type RecoveryResult struct {
	LatestNonce    uint64
	ScannedToNonce uint64
	Decisions      []AccountDecision
}

// RecoverByNonce scans sender's mined transactions starting at fromNonce using
// track.AtNonce (strictly capped by track.MaxScanBlocks = 64) and classifies each
// transaction via Account. No locks are held across network I/O.
func (o *Observer) RecoverByNonce(
	ctx context.Context,
	sender core.Address,
	fromNonce uint64,
	startBlock uint64,
	watches []Watch,
	isAccounted func(hash [32]byte) bool,
) (RecoveryResult, error) {
	if o == nil || o.caller == nil || sender.IsZero() {
		return RecoveryResult{}, ErrInvalid
	}
	latest, err := latestSenderNonce(ctx, o.caller, sender)
	if err != nil {
		return RecoveryResult{}, err
	}
	res := RecoveryResult{
		LatestNonce:    latest,
		ScannedToNonce: fromNonce,
	}
	held := false
	mark := fromNonce
	n := fromNonce
	for ; n < latest; n++ {
		lookup, err := track.AtNonce(ctx, o.caller, sender, n, startBlock)
		if err != nil {
			res.ScannedToNonce = mark
			return res, err
		}
		if lookup.Tx == nil {
			break
		}
		hash := [32]byte(lookup.Tx.Hash())
		accounted := isAccounted != nil && isAccounted(hash)
		dec := Account(lookup.Tx, watches, accounted)
		res.Decisions = append(res.Decisions, dec)
		if dec.Action == AccountWait && !held {
			mark = n
			held = true
		}
	}
	if !held {
		mark = n
	}
	res.ScannedToNonce = mark
	return res, nil
}

// ReplacementAction classifies what happened to an unseen or superseded transaction.
type ReplacementAction string

const (
	ReplacementNone     ReplacementAction = "none"
	ReplacementWait     ReplacementAction = "wait"
	ReplacementFollow   ReplacementAction = "follow"
	ReplacementReplaced ReplacementAction = "replaced"
	ReplacementDrop     ReplacementAction = "drop"
)

// ReplacementRequest holds inputs for CheckReplacement.
type ReplacementRequest struct {
	Expected           track.Expected
	CurrentTxHash      [32]byte
	NonceAtApproval    uint64
	ObservedNonce      *uint64
	StartBlock         uint64
	StartedAt          time.Time
	Now                time.Time
	DropAfter          time.Duration
	Quote              *FeeQuote
	AccountedElsewhere func(hash [32]byte) bool
}

// ReplacementDecision describes the outcome of checking a missing tx's nonce.
type ReplacementDecision struct {
	Action           ReplacementAction
	NextState        attempt.State
	NewTxHash        [32]byte
	Nonce            uint64
	BlockNumber      uint64
	GasLimit         uint64
	FeeCap           core.Units
	TipCap           core.Units
	FeeEdited        bool
	FeeAboveEstimate bool
}

// ClassifyReplacement implements Lineage A's unseen/follow replacement rule purely
// with zero locks or network I/O:
//   - matching locked fields (not accounted elsewhere) -> ReplacementFollow (speed-up / fee-edit rebind)
//   - non-matching fields at a known ObservedNonce -> ReplacementReplaced (wallet cancel / other tx)
//   - unseen & overdue with no matching tx -> ReplacementDrop
func ClassifyReplacement(
	candidate *types.Transaction,
	expected track.Expected,
	currentHash [32]byte,
	observedNonce *uint64,
	accountedElsewhere bool,
	overdue bool,
	quote *FeeQuote,
) ReplacementDecision {
	if candidate == nil {
		if observedNonce == nil && overdue {
			return ReplacementDecision{Action: ReplacementDrop, NextState: attempt.Dropped}
		}
		return ReplacementDecision{Action: ReplacementNone}
	}
	candHash := [32]byte(candidate.Hash())
	if candHash == currentHash {
		return ReplacementDecision{Action: ReplacementNone}
	}
	sender, diffs, err := track.Verify(candidate, candidate.Hash(), expected)
	if err == nil && len(diffs) == 0 && !accountedElsewhere {
		if observedNonce == nil && !overdue {
			return ReplacementDecision{Action: ReplacementWait, NewTxHash: candHash, Nonce: candidate.Nonce()}
		}
		obs, _ := baseObservation(candidate, sender, quote)
		return ReplacementDecision{
			Action:           ReplacementFollow,
			NextState:        attempt.Submitted,
			NewTxHash:        candHash,
			Nonce:            candidate.Nonce(),
			GasLimit:         obs.SignedGasLimit,
			FeeCap:           obs.SignedFeeCap,
			TipCap:           obs.SignedTipCap,
			FeeEdited:        true, // speed-up / fee-bump replacement always edits fee parameters
			FeeAboveEstimate: obs.FeeAboveEstimate,
		}
	}
	if observedNonce != nil {
		return ReplacementDecision{
			Action:    ReplacementReplaced,
			NextState: attempt.Replaced,
			NewTxHash: candHash,
			Nonce:     candidate.Nonce(),
		}
	}
	return ReplacementDecision{Action: ReplacementNone}
}

// CheckReplacement inspects the sender's mined transactions at the known nonce
// (or from NonceAtApproval if never seen) to detect wallet speed-ups (follow),
// cancellations (replaced), or overdue drops (dropped), holding zero locks across RPC I/O.
func (o *Observer) CheckReplacement(ctx context.Context, req ReplacementRequest) (ReplacementDecision, error) {
	if o == nil || o.caller == nil || req.Expected.Payload.From.IsZero() {
		return ReplacementDecision{}, ErrInvalid
	}
	dropAfter := req.DropAfter
	if dropAfter <= 0 {
		dropAfter = DefaultDropAfter
	}
	overdue := isOverdue(req.StartedAt, req.Now, dropAfter)

	latest, err := latestSenderNonce(ctx, o.caller, req.Expected.Payload.From)
	if err != nil {
		return ReplacementDecision{}, err
	}

	from, to := req.NonceAtApproval, latest
	if req.ObservedNonce != nil {
		from = *req.ObservedNonce
		to = min(latest, *req.ObservedNonce+1)
	}

	for n := from; n < to; n++ {
		lookup, err := track.AtNonce(ctx, o.caller, req.Expected.Payload.From, n, req.StartBlock)
		if err != nil {
			return ReplacementDecision{}, err
		}
		if lookup.Tx == nil {
			return ReplacementDecision{Action: ReplacementNone}, nil
		}
		candHash := [32]byte(lookup.Tx.Hash())
		if candHash == req.CurrentTxHash {
			return ReplacementDecision{Action: ReplacementNone}, nil
		}
		elsewhere := req.AccountedElsewhere != nil && req.AccountedElsewhere(candHash)
		dec := ClassifyReplacement(lookup.Tx, req.Expected, req.CurrentTxHash, req.ObservedNonce, elsewhere, overdue, req.Quote)
		dec.BlockNumber = lookup.Block
		if dec.Action != ReplacementNone {
			return dec, nil
		}
	}

	if req.ObservedNonce == nil && overdue {
		return ReplacementDecision{Action: ReplacementDrop, NextState: attempt.Dropped}, nil
	}
	return ReplacementDecision{Action: ReplacementNone}, nil
}

func isOverdue(startedAt, now time.Time, dropAfter time.Duration) bool {
	return !startedAt.IsZero() && !now.IsZero() && now.Sub(startedAt) > dropAfter
}

func attemptFinality(s attempt.State) (track.Finality, bool) {
	switch s {
	case attempt.Included:
		return track.Included, true
	case attempt.Confirmed:
		return track.Confirmed, true
	case attempt.Final:
		return track.Final, true
	default:
		return "", false
	}
}

func finalityToAttemptState(f track.Finality) attempt.State {
	switch f {
	case track.Included:
		return attempt.Included
	case track.Confirmed:
		return attempt.Confirmed
	case track.Final:
		return attempt.Final
	default:
		return attempt.Included
	}
}
