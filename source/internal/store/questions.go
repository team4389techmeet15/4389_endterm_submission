package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// QuestionKind is the kind of answer a question takes.
type QuestionKind string

const (
	QuestionChoice  QuestionKind = "choice"
	QuestionConfirm QuestionKind = "confirm"
	QuestionValue   QuestionKind = "value"
)

// QuestionStatus is where a question is in its life. Only an open question changes, once.
type QuestionStatus string

const (
	QuestionOpen       QuestionStatus = "open"
	QuestionAnswered   QuestionStatus = "answered"
	QuestionDeclined   QuestionStatus = "declined"
	QuestionSuperseded QuestionStatus = "superseded"
)

// ErrQuestionClosed is returned for a question that is no longer open, or whose turn does not
// wait for the user.
var ErrQuestionClosed = errors.New("store: question is not open")

// Question is one turn_questions row. TurnState is the state of the turn that asked, read
// with the row: a question can be answered only while that turn is awaiting_user.
type Question struct {
	ID             string
	ConversationID string
	TurnID         string
	CallID         string
	Kind           QuestionKind
	ValueType      string
	Text           string
	ChoicesJSON    string
	ScopeJSON      string
	Status         QuestionStatus
	AnswerJSON     string
	CreatedAtMs    int64
	ResolvedAtMs   int64
	TurnState      TurnState
}

// Answerable reports whether the user can answer q now.
func (q Question) Answerable() bool {
	return q.Status == QuestionOpen && q.TurnState == TurnAwaitingUser
}

// QuestionClose closes one open question. ResultJSON is the one stored result of the
// question's call, which replay sends to the model; empty leaves the call without one.
type QuestionClose struct {
	ID         string
	Status     QuestionStatus
	AnswerJSON string
	ResultJSON string
}

// InsertQuestion records q as the open question of its conversation. Any other open question
// of the conversation closes as superseded in the same transaction, and supersededResult
// becomes the stored result of its call.
func (s *Store) InsertQuestion(ctx context.Context, q Question, supersededResult string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := supersedeQuestionsTx(ctx, tx, q.ConversationID, supersededResult, q.CreatedAtMs); err != nil {
		return err
	}
	scope := q.ScopeJSON
	if scope == "" {
		scope = "{}"
	}
	choices := q.ChoicesJSON
	if choices == "" {
		choices = "[]"
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO turn_questions (id, conversation_id, turn_id, call_id, kind, value_type, question, choices_json,
			scope_json, status, created_at_ms)
		SELECT ?, ?, t.id, ?, ?, ?, ?, ?, ?, 'open', ?
		FROM turns t WHERE t.id = ? AND t.conversation_id = ? AND t.state = 'running'
	`, q.ID, q.ConversationID, q.CallID, string(q.Kind), q.ValueType, q.Text, choices, scope, q.CreatedAtMs,
		q.TurnID, q.ConversationID)
	if err != nil {
		return fmt.Errorf("store: insert question: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return tx.Commit()
}

// supersedeQuestionsTx closes every open question of a conversation as superseded.
func supersedeQuestionsTx(ctx context.Context, tx *sql.Tx, conversationID, result string, nowMs int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM turn_questions WHERE conversation_id = ? AND status = 'open'`, conversationID)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, id := range ids {
		if err := closeQuestionTx(ctx, tx, conversationID, QuestionClose{ID: id, Status: QuestionSuperseded, ResultJSON: result}, nowMs); err != nil {
			return err
		}
	}
	return nil
}

// closeQuestionTx closes one open question of a conversation and writes the stored result of
// its call. An answer or a decline needs the asking turn to be awaiting_user; a question of
// any turn can be superseded. The guarded UPDATE decides between two closes that race: the
// one that finds the row still open wins, and the other gets ErrQuestionClosed.
func closeQuestionTx(ctx context.Context, tx *sql.Tx, conversationID string, c QuestionClose, nowMs int64) error {
	switch c.Status {
	case QuestionAnswered, QuestionDeclined, QuestionSuperseded:
	default:
		return fmt.Errorf("store: %q does not close a question", c.Status)
	}
	var turnID, callID string
	err := tx.QueryRowContext(ctx, `
		UPDATE turn_questions SET status = ?, answer_json = ?, resolved_at_ms = ?
		WHERE id = ? AND conversation_id = ? AND status = 'open'
			AND (? OR turn_id IN (SELECT id FROM turns WHERE state = 'awaiting_user'))
		RETURNING turn_id, call_id
	`, string(c.Status), nullableText(c.AnswerJSON), nowMs, c.ID, conversationID, c.Status == QuestionSuperseded).Scan(&turnID, &callID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrQuestionClosed
	}
	if err != nil {
		return err
	}
	if c.ResultJSON == "" {
		return nil
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE turn_steps SET result_json = ?
		WHERE turn_id = ? AND call_id = ? AND kind = 'tool' AND result_json IS NULL
	`, c.ResultJSON, turnID, callID)
	if err != nil {
		return err
	}
	// A superseded question of a turn that never recorded its call step still closes, so it
	// cannot keep the user from moving on.
	if n, _ := res.RowsAffected(); n != 1 && c.Status != QuestionSuperseded {
		return fmt.Errorf("store: the call of question %s has no step awaiting its result", c.ID)
	}
	return nil
}

const questionFields = `
	SELECT q.id, q.conversation_id, q.turn_id, q.call_id, q.kind, q.value_type, q.question, q.choices_json,
		q.scope_json, q.status, COALESCE(q.answer_json, ''), q.created_at_ms, COALESCE(q.resolved_at_ms, 0), t.state
	FROM turn_questions q JOIN turns t ON t.id = q.turn_id
`

// GetQuestion returns one question.
func (s *Store) GetQuestion(ctx context.Context, id string) (Question, error) {
	return scanQuestion(s.db.QueryRowContext(ctx, questionFields+` WHERE q.id = ?`, id))
}

// OpenQuestion returns the open question of a conversation, answerable or not, or
// ErrNotFound when it has none.
func (s *Store) OpenQuestion(ctx context.Context, conversationID string) (Question, error) {
	return scanQuestion(s.db.QueryRowContext(ctx, questionFields+` WHERE q.conversation_id = ? AND q.status = 'open'`, conversationID))
}

// ListQuestions returns every question of a conversation, the oldest first.
func (s *Store) ListQuestions(ctx context.Context, conversationID string) ([]Question, error) {
	rows, err := s.db.QueryContext(ctx, questionFields+` WHERE q.conversation_id = ? ORDER BY q.created_at_ms, q.rowid`, conversationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Question
	for rows.Next() {
		q, err := scanQuestion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

func scanQuestion(sc rowScanner) (Question, error) {
	var q Question
	var kind, status, state string
	err := sc.Scan(&q.ID, &q.ConversationID, &q.TurnID, &q.CallID, &kind, &q.ValueType, &q.Text, &q.ChoicesJSON,
		&q.ScopeJSON, &status, &q.AnswerJSON, &q.CreatedAtMs, &q.ResolvedAtMs, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return Question{}, ErrNotFound
	}
	if err != nil {
		return Question{}, err
	}
	q.Kind, q.Status, q.TurnState = QuestionKind(kind), QuestionStatus(status), TurnState(state)
	return q, nil
}
