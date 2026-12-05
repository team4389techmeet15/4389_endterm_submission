package execution

import (
	"context"
	"errors"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain"
	"accesslayer/internal/chain/observe"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/chain/track"
	"accesslayer/internal/core"
	"accesslayer/internal/record"

	"github.com/ethereum/go-ethereum/core/types"
)

type Dispatch struct {
	Review      Review
	Records     []record.Snapshot
	Attempts    []attempt.Snapshot
	Version     uint64
	StartedAt   time.Time
	Observation *observe.Observation
}

type Receipt struct {
	ChainID     core.ChainID
	Observation observe.Observation
	LogFindings []sim.Difference
}

type Observer interface {
	Observe(context.Context, track.Expected, [32]byte, *observe.FeeQuote) (observe.Observation, error)
	// Find returns the sender's mined transaction at a nonce, and the
	// transaction itself when its locked fields differ from the review.
	Find(context.Context, track.Expected, uint64, uint64) ([32]byte, *types.Transaction, uint64, error)
}

// RememberWalletHash persists a bridge result without treating it as proof
// of submission. The bridge result handler does no network work.
func (c *Coordinator) RememberWalletHash(ctx context.Context, id string, hash [32]byte) error {
	before, err := c.Store.GetExecution(ctx, id)
	if err != nil {
		return err
	}
	if before.Attempts[0].TxHash == hash && hash != ([32]byte{}) {
		return nil
	}
	after := before
	after.Version++
	after.Attempts = make([]attempt.Snapshot, len(before.Attempts))
	for i, snapshot := range before.Attempts {
		a, err := attempt.Restore(snapshot)
		if err != nil {
			return err
		}
		a, err = a.RememberWalletHash(hash)
		if err != nil {
			return err
		}
		after.Attempts[i] = a.Snapshot()
	}
	return c.Store.ApplyExecution(ctx, before, after, nil)
}

// Track verifies the wallet result against the signed transaction. Without
// a bridge hash it can recover the earliest possible transaction at the
// approved nonce. All chain I/O finishes before the compare-and-swap write.
func (c *Coordinator) Track(ctx context.Context, id string, now time.Time) (*Receipt, error) {
	before, err := c.Store.GetExecution(ctx, id)
	if err != nil {
		return nil, err
	}
	a := before.Attempts[0]
	expected := track.Expected{Payload: before.Review.Payload, AllowType4Batch: len(before.Records) > 1}
	if a.State == attempt.Final || a.State == attempt.Reverted || a.State == attempt.Replaced {
		return nil, nil
	}
	if a.State == attempt.NotSent {
		return nil, c.watchNotSent(ctx, before, expected, now)
	}
	hash := a.TxHash
	quote := before.Review.Quote
	observeHash := func(hash [32]byte) (observe.Observation, error) {
		return c.Observer.Observe(ctx, expected, hash, &observe.FeeQuote{
			GasLimit: quote.GasLimit, MaxFee: quote.MaxFee, PriorityFee: quote.PriorityFee,
		})
	}
	var obs observe.Observation
	var obsErr error
	follow := false
	var replacement *types.Transaction
	if hash != ([32]byte{}) {
		obs, obsErr = observeHash(hash)
	} else {
		obsErr = observe.ErrNotFound
	}
	if errors.Is(obsErr, observe.ErrNotFound) {
		nonce := before.Review.Nonce
		if a.Nonce != nil {
			nonce = *a.Nonce
		}
		found, other, _, findErr := c.Observer.Find(ctx, expected, nonce, before.Review.Head.Number)
		if findErr != nil && !errors.Is(findErr, observe.ErrNotFound) {
			return nil, findErr
		}
		if found != ([32]byte{}) && found != hash {
			replacement = other
			follow = other == nil && hash != ([32]byte{}) && a.Nonce != nil
			hash = found
			if other == nil {
				obs, obsErr = observeHash(hash)
			}
		}
	}
	var observation *observe.Observation
	if obsErr == nil {
		observation = &obs
	}

	in := observe.ReconcileInput{
		State: a.State, CurrentTxHash: hash, NonceAtApproval: before.Review.Nonce,
		ObservedNonce: a.Nonce, StartedAt: before.StartedAt, Now: now,
		Profile: track.ProfileForChain(before.Review.Payload.ChainID), Obs: observation, ObsErr: obsErr,
	}
	if before.Observation != nil {
		in.IncludedBlock, in.IncludedBlockHash = before.Observation.BlockNumber, before.Observation.BlockHash
		if observation != nil && in.IncludedBlock > 0 {
			in.ReorgLagging = obs.LatestBlock > 0 && obs.LatestBlock < in.IncludedBlock
			in.ReorgMoved = obs.BlockNumber != 0 && obs.BlockHash != in.IncludedBlockHash
		}
	}
	decision := observe.Reconcile(in)
	replaced := replacement != nil
	if replaced {
		decision = observe.ReconcileDecision{Action: observe.ActionTrack, NextState: attempt.Replaced, TxHash: hash}
	}
	switch decision.Action {
	case observe.ActionNoop, observe.ActionNeedNonceCheck, observe.ActionNeedReplacementCheck, observe.ActionGiveUp:
		return nil, decision.Err
	}

	after := before
	after.Version++
	after.Observation = observation
	after.Records = make([]record.Snapshot, len(before.Records))
	after.Attempts = make([]attempt.Snapshot, len(before.Attempts))
	for i, snapshot := range before.Attempts {
		at, err := attempt.Restore(snapshot)
		if err != nil {
			return nil, err
		}
		r, err := record.Restore(before.Records[i])
		if err != nil {
			return nil, err
		}
		switch {
		case decision.Action == observe.ActionUnbindUnapproved || decision.Action == observe.ActionPostSignMismatch:
			if snapshot.State != attempt.Unknown {
				return nil, decision.Err
			}
			at, err = at.ForgetWalletHash()
			after.Observation = nil
		case decision.Action == observe.ActionRevive:
			at, err = at.Revive(hash)
			if err == nil {
				r, err = r.Revive(hash)
			}
		case decision.Action == observe.ActionDrop:
			at, err = at.Track(attempt.Dropped, snapshot.TxHash)
			if err == nil {
				r, err = r.Drop()
			}
		default:
			if replaced {
				at, err = at.Track(attempt.Replaced, hash)
				if err == nil && r.Snapshot().State == record.ReadyForReview {
					r, err = r.Drop()
				}
				if err == nil {
					r, err = r.Track(record.Replaced, hash)
				}
				break
			}
			switch {
			case follow:
				at, err = at.Rebind(hash, obs.Nonce)
				if err == nil {
					r, err = r.Track(record.Submitted, hash)
				}
			case snapshot.State == attempt.Dispatching || snapshot.State == attempt.Unknown:
				if snapshot.TxHash != ([32]byte{}) && snapshot.TxHash != hash {
					at, err = at.ForgetWalletHash()
				}
				if err == nil {
					at, err = at.MarkSubmitted(hash)
				}
				if err == nil {
					r, err = r.Submit(hash)
				}
			}
			if err == nil && decision.NextState != at.Snapshot().State {
				at, err = at.Track(decision.NextState, hash)
				if err == nil {
					r, err = r.Track(record.State(decision.NextState), hash)
				}
			}
		}
		if err != nil {
			return nil, err
		}
		if after.Observation != nil {
			at, err = at.RecordSignedFees(attempt.SignedFees{
				GasLimit: obs.SignedGasLimit, FeeCap: obs.SignedFeeCap, TipCap: obs.SignedTipCap,
				ActualFeeWei: obs.ActualFeeWei,
			})
			if err != nil {
				return nil, err
			}
		}
		next := at.Snapshot()
		next.UpdatedAt = now
		if decision.TxNonce != nil {
			next.Nonce = decision.TxNonce
		}
		switch {
		case replaced:
			kind := observe.ClassifyReplacementKind(expected.Payload, replacement, expected.Payload.From)
			next.Replacement = &attempt.Replacement{Kind: string(kind), Hash: hash}
		case follow:
			next.Replacement = &attempt.Replacement{Kind: string(observe.SpedUp), Hash: hash}
		}
		after.Attempts[i] = next
		after.Records[i] = r.Snapshot()
	}

	var receipt *Receipt
	if decision.Action == observe.ActionSettle && observation != nil {
		receipt = &Receipt{ChainID: expected.Payload.ChainID, Observation: obs}
		if obs.Status == observe.Succeeded {
			payments := make([]chain.Payment, 0, len(after.Records))
			for _, record := range after.Records {
				payments = append(payments, record.Payment)
			}
			logs := make([]types.Log, 0, len(obs.Logs))
			for _, log := range obs.Logs {
				if log != nil {
					logs = append(logs, *log)
				}
			}
			receipt.LogFindings = sim.CheckBatchLogs(obs.Sender, core.Address{}, payments, logs, before.Review.Recipients, before.Review.Amsterdam)
		}
	}
	if err := c.Store.ApplyExecution(ctx, before, after, receipt); err != nil {
		return nil, err
	}
	return receipt, decision.Err
}

// watchNotSent looks at the nonce of a payment that the wallet reported as
// not sent. The reviewed payload landing there revives the payment. Another
// transaction there, or the end of the replay window, ends the watch. A retry
// of the same payload signs the same transaction: while another payment or call
// is active at the nonce the watch waits, and once another one holds the
// transaction the watch ends.
func (c *Coordinator) watchNotSent(ctx context.Context, before Dispatch, expected track.Expected, now time.Time) error {
	if !now.Before(before.Attempts[0].UpdatedAt.Add(observe.DefaultReplayWindow)) {
		return c.endWatch(ctx, before)
	}
	found, other, _, err := c.Observer.Find(ctx, expected, before.Review.Nonce, before.Review.Head.Number)
	if errors.Is(err, observe.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if other != nil {
		return c.endWatch(ctx, before)
	}
	after := before
	after.Version++
	after.Attempts = make([]attempt.Snapshot, len(before.Attempts))
	after.Records = make([]record.Snapshot, len(before.Records))
	for i := range before.Attempts {
		a, err := attempt.Restore(before.Attempts[i])
		if err != nil {
			return err
		}
		if a, err = a.Revive(found); err != nil {
			return err
		}
		r, err := record.Restore(before.Records[i])
		if err != nil {
			return err
		}
		if r, err = r.Revive(found); err != nil {
			return err
		}
		next := a.Snapshot()
		next.UpdatedAt = now
		after.Attempts[i], after.Records[i] = next, r.Snapshot()
	}
	switch err := c.Store.ApplyExecution(ctx, before, after, nil); {
	case errors.Is(err, ErrTxClaimed):
		return c.endWatch(ctx, before)
	case errors.Is(err, ErrDispatchBusy):
		return nil
	default:
		return err
	}
}

// endWatch stops watching the nonce of a payment the wallet reported as not sent.
func (c *Coordinator) endWatch(ctx context.Context, before Dispatch) error {
	after := before
	after.Version++
	return c.Store.CloseExecution(ctx, before, after, 0)
}
