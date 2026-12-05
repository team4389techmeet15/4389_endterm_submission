package turntrace

import (
	"context"
	"errors"

	"accesslayer/internal/core"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// Source is the set of stored reads that Load makes. *store.Store implements it.
//
// Build reads no alias binding, no mandate body, no text of an earlier turn, and of an event
// only its kind, anchor turn and follow-up turn, so a read-only reader may leave the rest
// empty. A reader of a database without the diagnostics tables returns store.ErrNotFound from
// GetTurnDiagnostics and GetConfigSnapshot and no rows from ListStepDiagnostics, and one
// without the events table returns no events.
type Source interface {
	TurnRecordByID(ctx context.Context, turnID string) (store.TurnRecord, error)
	ListTurnSteps(ctx context.Context, turnID string) ([]store.TurnStep, error)
	GetTurnDiagnostics(ctx context.Context, turnID string) (store.TurnDiagnostics, error)
	ListStepDiagnostics(ctx context.Context, turnID string) (map[int]store.StepDiagnostics, error)
	GetConfigSnapshot(ctx context.Context, configHash string) (store.ConfigSnapshot, error)
	ListEgressByScope(ctx context.Context, scope string) ([]store.EgressAttempt, error)
	ListMandateEntriesForTurn(ctx context.Context, turnID string) ([]store.MandateEntry, error)
	ListTurns(ctx context.Context, conversationID string) ([]store.TurnRecord, error)
	ListEvents(ctx context.Context, conversationID string) ([]store.Event, error)
}

// DraftSource is a Source that can also read a turn's draft. The app's own store is one;
// internal/observe's reader is not, because spec section 7.2 keeps it off the drafts table.
type DraftSource interface {
	DraftIDForTurn(ctx context.Context, turnID string) (string, error)
	GetDraft(ctx context.Context, id string) (store.Draft, error)
}

var _ DraftSource = (*store.Store)(nil)

var _ Source = (*store.Store)(nil)

// Rows are the stored rows of one turn that Build reads.
type Rows struct {
	Turn  store.TurnRecord
	Steps []store.TurnStep
	// Diag is the turn_diagnostics row, nil for a turn without one.
	Diag *store.TurnDiagnostics
	// StepDiag holds the step_diagnostics rows by step number.
	StepDiag map[int]store.StepDiagnostics
	// Snapshot is the config snapshot of Turn.ConfigHash, nil when none is stored.
	Snapshot *store.ConfigSnapshot
	// Egress holds the egress rows filed under the turn, oldest first.
	Egress []store.EgressAttempt
	// Mandates holds the kind of each mandate entry filed under the turn.
	Mandates []store.MandateKind
	// Events holds the kind of each event that the turn's user message carries
	// (turn.Carries), and FollowUps the kind of each follow-up that the turn claimed, each in
	// the order Go recorded them.
	Events, FollowUps []store.EventKind
	// Draft is the newest draft that the turn saved, nil for a turn that saved none.
	Draft *store.Draft
	// Prior is the earlier turn whose last request the first model step of this turn was
	// compared with, nil when unknown. Load fills it only when that step recorded a prefix
	// break, the one case in which Build reads it.
	Prior *PriorTurn
}

// PriorTurn is what decides whether a prefix break at the first model step of a turn was
// expected (spec Section 4.5). It describes the most recent earlier turn of the
// conversation that sent a model request.
type PriorTurn struct {
	State   store.TurnState
	Tainted bool
	// BudgetNotice says the turn's last model step carried the budget notice.
	BudgetNotice bool
	ConfigHash   string
}

// Load reads the rows of one turn. A turn that does not exist is store.ErrNotFound.
func Load(ctx context.Context, src Source, turnID string) (Rows, error) {
	t, err := src.TurnRecordByID(ctx, turnID)
	if err != nil {
		return Rows{}, err
	}
	rows := Rows{Turn: t}
	if rows.Steps, err = src.ListTurnSteps(ctx, turnID); err != nil {
		return Rows{}, err
	}
	switch d, err := src.GetTurnDiagnostics(ctx, turnID); {
	case err == nil:
		rows.Diag = &d
	case !errors.Is(err, store.ErrNotFound):
		return Rows{}, err
	}
	if rows.StepDiag, err = src.ListStepDiagnostics(ctx, turnID); err != nil {
		return Rows{}, err
	}
	if t.ConfigHash != "" {
		switch s, err := src.GetConfigSnapshot(ctx, t.ConfigHash); {
		case err == nil:
			rows.Snapshot = &s
		case !errors.Is(err, store.ErrNotFound):
			return Rows{}, err
		}
	}
	// The journal files a request only under a valid scope, so no row names any other id.
	if core.ValidScope(turnID) {
		if rows.Egress, err = src.ListEgressByScope(ctx, turnID); err != nil {
			return Rows{}, err
		}
	}
	entries, err := src.ListMandateEntriesForTurn(ctx, turnID)
	if err != nil {
		return Rows{}, err
	}
	for _, e := range entries {
		rows.Mandates = append(rows.Mandates, e.Kind)
	}
	if err := loadEvents(ctx, src, &rows); err != nil {
		return Rows{}, err
	}
	if ds, ok := src.(DraftSource); ok {
		switch id, err := ds.DraftIDForTurn(ctx, turnID); {
		case err == nil:
			d, err := ds.GetDraft(ctx, id)
			if err != nil {
				return Rows{}, err
			}
			rows.Draft = &d
		case !errors.Is(err, store.ErrNotFound):
			return Rows{}, err
		}
	}
	if firstModelStepBroke(rows) {
		if rows.Prior, err = loadPrior(ctx, src, t); err != nil {
			return Rows{}, err
		}
	}
	return rows, nil
}

// loadEvents fills the kinds of the events that the turn carries and of the follow-ups it
// claimed. It reads the turns of the conversation only when the conversation has an event.
func loadEvents(ctx context.Context, src Source, rows *Rows) error {
	t := rows.Turn
	events, err := src.ListEvents(ctx, t.ConversationID)
	if err != nil || len(events) == 0 {
		return err
	}
	turns, err := src.ListTurns(ctx, t.ConversationID)
	if err != nil {
		return err
	}
	prevSeq := 0
	for _, p := range turns {
		if p.TurnSeq < t.TurnSeq {
			prevSeq = max(prevSeq, p.TurnSeq)
		}
	}
	for _, e := range events {
		if turn.Carries(e, prevSeq, t.TurnSeq) {
			rows.Events = append(rows.Events, e.Kind)
		}
		if e.FollowUpTurnID == t.ID {
			rows.FollowUps = append(rows.FollowUps, e.Kind)
		}
	}
	return nil
}

// firstModelStepBroke reports whether the first model step of the turn recorded a prefix
// break, the one case in which Build reads Rows.Prior.
func firstModelStepBroke(rows Rows) bool {
	for _, st := range rows.Steps {
		if isModelStep(st.Kind) {
			return rows.StepDiag[st.N].PrefixBreakIndex != nil
		}
	}
	return false
}

// loadPrior finds the most recent earlier turn of t's conversation that has a model step:
// its last request is the one that t's first request was compared with.
func loadPrior(ctx context.Context, src Source, t store.TurnRecord) (*PriorTurn, error) {
	turns, err := src.ListTurns(ctx, t.ConversationID)
	if err != nil {
		return nil, err
	}
	for i := len(turns) - 1; i >= 0; i-- {
		p := turns[i]
		if p.TurnSeq >= t.TurnSeq {
			continue
		}
		steps, err := src.ListTurnSteps(ctx, p.ID)
		if err != nil {
			return nil, err
		}
		last := -1
		for _, st := range steps {
			if isModelStep(st.Kind) {
				last = st.N
			}
		}
		if last < 0 {
			continue
		}
		diag, err := src.ListStepDiagnostics(ctx, p.ID)
		if err != nil {
			return nil, err
		}
		notice := diag[last].BudgetNotice
		return &PriorTurn{State: p.State, Tainted: p.Tainted, BudgetNotice: notice != nil && *notice, ConfigHash: p.ConfigHash}, nil
	}
	return nil, nil
}
