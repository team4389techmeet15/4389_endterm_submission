package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// EventKind names a lifecycle fact that Go records in a conversation (spec 11.4).
type EventKind string

const (
	EventDraftCreated   EventKind = "draft_created"
	EventDraftDiscarded EventKind = "draft_discarded"
	EventDraftExpired   EventKind = "draft_expired"
	EventApproved       EventKind = "approved"
	EventNotSent        EventKind = "not_sent"
	EventSubmitted      EventKind = "submitted"
	EventConfirmed      EventKind = "confirmed"
	EventReverted       EventKind = "reverted"
	EventReplaced       EventKind = "replaced"
	EventDropped        EventKind = "dropped"
	// Background lifecycle facts of approved records (Proposal DA-111).
	EventOrderTriggered   EventKind = "order_triggered"
	EventOrderFilled      EventKind = "order_filled"
	EventOrderExpired     EventKind = "order_expired"
	EventBridgeArrived    EventKind = "bridge_arrived"
	EventAttestationReady EventKind = "attestation_ready"
	EventGMXExecuted      EventKind = "gmx_executed"
	EventGMXCancelled     EventKind = "gmx_cancelled"
	// Outcomes of a shield or private transfer started in chat, after it was sent.
	EventPrivateDone   EventKind = "private_done"
	EventPrivateFailed EventKind = "private_failed"
)

// Settles reports whether k ends a payment on chain in a way that a follow-up turn reports.
func (k EventKind) Settles() bool {
	return k == EventConfirmed || k == EventReverted || k == EventPrivateDone || k == EventPrivateFailed
}

// FollowUpState is where the follow-up turn of an event is. A settlement event that may
// start one on its own is pending until a turn claims it (running) and that turn ends (done);
// a pending or running follow-up that cannot run is skipped. Every other event is none.
type FollowUpState string

const (
	FollowUpNone    FollowUpState = "none"
	FollowUpPending FollowUpState = "pending"
	FollowUpRunning FollowUpState = "running"
	FollowUpDone    FollowUpState = "done"
	FollowUpSkipped FollowUpState = "skipped"
)

// ErrNoFollowUp is returned when a follow-up turn has no follow-up to claim.
var ErrNoFollowUp = errors.New("store: no follow-up to claim")

// Event is one conversation_events row. AfterTurnSeq is the highest turn_seq of the
// conversation when the row was written, so the event travels with the first turn after it.
type Event struct {
	ID             string
	ConversationID string
	Kind           EventKind
	SubjectID      string
	PayloadJSON    string
	ModelText      string
	DisplayText    string
	AfterTurnSeq   int
	FollowUpState  FollowUpState
	FollowUpTurnID string
	CreatedAtMs    int64
}

// FollowUpAllowed reports whether the user may start a follow-up turn for e: a confirmed or
// reverted event that never had one and is not waiting for one. FollowUpClaim checks the
// same rule in SQL.
func (e Event) FollowUpAllowed() bool {
	return e.Kind.Settles() && e.FollowUpTurnID == "" && (e.FollowUpState == FollowUpNone || e.FollowUpState == FollowUpSkipped)
}

// FollowUpClaim is what a follow-up turn claims when it starts: every pending follow-up of
// the conversation, and with EventID the one event the user asked to follow up.
type FollowUpClaim struct {
	EventID string
}

// InsertEvent records e once. A second event with the same conversation, kind and subject
// writes nothing and returns false. after_turn_seq is read in the insert statement, so a turn
// that starts at the same time either sees the event before it or after it, never both.
func (s *Store) InsertEvent(ctx context.Context, e Event) (bool, error) {
	payload := e.PayloadJSON
	if payload == "" {
		payload = "{}"
	}
	state := e.FollowUpState
	if state == "" {
		state = FollowUpNone
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO conversation_events (id, conversation_id, kind, subject_id, payload_json, model_text, display_text,
			after_turn_seq, follow_up_state, created_at_ms)
		SELECT ?, c.id, ?, ?, ?, ?, ?, COALESCE((SELECT MAX(t.turn_seq) FROM turns t WHERE t.conversation_id = c.id), 0), ?, ?
		FROM conversations c WHERE c.id = ?
		ON CONFLICT (conversation_id, kind, subject_id) DO NOTHING
	`, e.ID, string(e.Kind), e.SubjectID, payload, e.ModelText, e.DisplayText, string(state), e.CreatedAtMs, e.ConversationID)
	if err != nil {
		return false, fmt.Errorf("store: insert event: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return true, nil
	}
	var one int
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM conversations WHERE id = ?`, e.ConversationID).Scan(&one); errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	} else if err != nil {
		return false, err
	}
	return false, nil
}

const eventFields = `
	SELECT id, conversation_id, kind, subject_id, payload_json, model_text, display_text, after_turn_seq,
		follow_up_state, COALESCE(follow_up_turn_id, ''), created_at_ms
	FROM conversation_events
`

// ListEvents returns every event of a conversation in the order Go recorded them.
func (s *Store) ListEvents(ctx context.Context, conversationID string) ([]Event, error) {
	return s.queryEvents(ctx, eventFields+` WHERE conversation_id = ? ORDER BY rowid`, conversationID)
}

// GetEvent returns one event of a conversation.
func (s *Store) GetEvent(ctx context.Context, conversationID, id string) (Event, error) {
	events, err := s.queryEvents(ctx, eventFields+` WHERE conversation_id = ? AND id = ?`, conversationID, id)
	if err != nil {
		return Event{}, err
	}
	if len(events) == 0 {
		return Event{}, ErrNotFound
	}
	return events[0], nil
}

// LatestTurnSeq returns the highest turn_seq of a conversation, or 0 before its first turn.
func (s *Store) LatestTurnSeq(ctx context.Context, conversationID string) (int, error) {
	var seq int
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(turn_seq), 0) FROM turns WHERE conversation_id = ?`, conversationID).Scan(&seq)
	return seq, err
}

// HasPendingFollowUp reports whether a conversation has a follow-up waiting for a turn.
func (s *Store) HasPendingFollowUp(ctx context.Context, conversationID string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM conversation_events WHERE conversation_id = ? AND follow_up_state = 'pending' LIMIT 1`, conversationID,
	).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// SkipPendingFollowUps marks every pending follow-up of a conversation skipped.
func (s *Store) SkipPendingFollowUps(ctx context.Context, conversationID string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE conversation_events SET follow_up_state = 'skipped' WHERE conversation_id = ? AND follow_up_state = 'pending'`,
		conversationID)
	return err
}

// FinishFollowUps marks the running follow-ups of turnID done, once the turn ended.
func (s *Store) FinishFollowUps(ctx context.Context, turnID string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE conversation_events SET follow_up_state = 'done' WHERE follow_up_turn_id = ? AND follow_up_state = 'running'`, turnID)
	return err
}

// followUpsAtStartTx applies a starting turn to the conversation's follow-ups, in the
// transaction that inserts the turn: a turn without claim skips every pending follow-up; a
// follow-up turn moves what it claims from pending (or, for the event the user named, from
// none or skipped) to running under its turn ID.
func followUpsAtStartTx(ctx context.Context, tx *sql.Tx, conversationID, turnID string, claim *FollowUpClaim) error {
	if claim == nil {
		_, err := tx.ExecContext(ctx,
			`UPDATE conversation_events SET follow_up_state = 'skipped' WHERE conversation_id = ? AND follow_up_state = 'pending'`,
			conversationID)
		return err
	}
	if claim.EventID != "" {
		res, err := tx.ExecContext(ctx, `
			UPDATE conversation_events SET follow_up_state = 'running', follow_up_turn_id = ?
			WHERE id = ? AND conversation_id = ? AND kind IN ('confirmed', 'reverted', 'private_done', 'private_failed') AND follow_up_turn_id IS NULL
				AND follow_up_state IN ('none', 'skipped')
		`, turnID, claim.EventID, conversationID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrNoFollowUp
		}
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE conversation_events SET follow_up_state = 'running', follow_up_turn_id = ?
		WHERE conversation_id = ? AND follow_up_state = 'pending'
	`, turnID, conversationID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 && claim.EventID == "" {
		return ErrNoFollowUp
	}
	return nil
}

// startedEventsTx reads, in the transaction that inserts the turn with turn_seq turnSeq, the
// events its user message carries and the follow-ups it claimed.
func startedEventsTx(ctx context.Context, tx *sql.Tx, conversationID, turnID string, turnSeq int) (carried, claimed []Event, err error) {
	var prev int
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(turn_seq), 0) FROM turns WHERE conversation_id = ? AND turn_seq < ?`, conversationID, turnSeq,
	).Scan(&prev); err != nil {
		return nil, nil, err
	}
	if carried, err = queryEvents(ctx, tx, eventFields+` WHERE conversation_id = ? AND after_turn_seq >= ? AND after_turn_seq < ? ORDER BY rowid`,
		conversationID, prev, turnSeq); err != nil {
		return nil, nil, err
	}
	claimed, err = queryEvents(ctx, tx, eventFields+` WHERE follow_up_turn_id = ? ORDER BY rowid`, turnID)
	return carried, claimed, err
}

// queryer is a database or a transaction.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func (s *Store) queryEvents(ctx context.Context, query string, args ...any) ([]Event, error) {
	return queryEvents(ctx, s.db, query, args...)
}

func queryEvents(ctx context.Context, q queryer, query string, args ...any) ([]Event, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var kind, state string
		if err := rows.Scan(&e.ID, &e.ConversationID, &kind, &e.SubjectID, &e.PayloadJSON, &e.ModelText, &e.DisplayText,
			&e.AfterTurnSeq, &state, &e.FollowUpTurnID, &e.CreatedAtMs); err != nil {
			return nil, err
		}
		e.Kind, e.FollowUpState = EventKind(kind), FollowUpState(state)
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListPaymentEvents reads locally recorded payment presentation data, optionally scoped to one chat.
func (s *Store) ListPaymentEvents(ctx context.Context, conversationID string) ([]Event, error) {
	return s.queryEvents(ctx, eventFields+` WHERE (? = '' OR conversation_id = ?) AND kind IN ('submitted', 'confirmed', 'reverted', 'dropped', 'not_sent') ORDER BY rowid`, conversationID, conversationID)
}
