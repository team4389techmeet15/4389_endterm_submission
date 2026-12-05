package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// TurnState is the lifecycle state of one chat turn.
type TurnState string

const (
	TurnRunning      TurnState = "running"
	TurnAwaitingUser TurnState = "awaiting_user"
	TurnAnswered     TurnState = "answered"
	TurnProposed     TurnState = "proposed"
	TurnRefused      TurnState = "refused"
	TurnStopped      TurnState = "stopped"
	TurnFailed       TurnState = "failed"
	TurnInterrupted  TurnState = "interrupted"
)

// StepKind classifies one turn step.
type StepKind string

const (
	StepModel StepKind = "model"
	StepTool  StepKind = "tool"
	StepPause StepKind = "pause"
	// StepRepair is a model step of an older turn that asked the model to correct its answer.
	StepRepair StepKind = "repair"
)

// ErrInvalidAliasBinding is returned for an alias binding record outside the rules of
// AliasBinding, on write and on read.
var ErrInvalidAliasBinding = errors.New("store: invalid alias binding")

// AliasBinding records how one turn bound a naming alias. Alias is a [PERSON_N] handle,
// and Surface is the name as typed. Bound is the [CONTACT_N] or [ADDR_N] handle the alias
// stood for in that turn, or "" when it bound nothing, and Label is the name to show for
// Bound at bind time.
//
// A record can also hold a [NAME_N] handle of the conversation's ENS names (ens_names).
// Its Surface is the normalized name, and Bound and Label are empty: a name resolves to an
// address only when a proposal names it.
type AliasBinding struct {
	Alias   string `json:"alias"`
	Surface string `json:"surface"`
	Bound   string `json:"bound"`
	Label   string `json:"label"`
}

const (
	// maxAliasBindings counts the naming alias records and maxNameBindings the [NAME_N]
	// records of one turn.
	maxAliasBindings     = 32
	maxNameBindings      = 32
	maxAliasBindingBytes = 128
	// maxENSNameBytes is the longest name that ens.Normalize accepts.
	maxENSNameBytes = 255
)

var (
	bindingAliasRe       = regexp.MustCompile(`^\[PERSON_[1-9][0-9]*\]$`)
	bindingBoundRe       = regexp.MustCompile(`^\[(?:CONTACT|ADDR)_[1-9][0-9]*\]$`)
	legacyBindingAliasRe = regexp.MustCompile(`^\[(?:PERSON|CONTACT_ALIAS|WALLET_ALIAS)_[1-9][0-9]*\]$`)
	legacyBindingBoundRe = regexp.MustCompile(`^\[(?:MY_WALLET|(?:CONTACT|ADDR)_[1-9][0-9]*)\]$`)
)

func validAliasBindings(bs []AliasBinding, allowLegacy bool) error {
	aliasRe, boundRe := bindingAliasRe, bindingBoundRe
	if allowLegacy {
		aliasRe, boundRe = legacyBindingAliasRe, legacyBindingBoundRe
	}
	if len(bs) > maxAliasBindings+maxNameBindings {
		return fmt.Errorf("%w: %d records, at most %d", ErrInvalidAliasBinding, len(bs), maxAliasBindings+maxNameBindings)
	}
	seen := make(map[string]bool, len(bs))
	aliases, names := 0, 0
	for _, b := range bs {
		if seen[b.Alias] {
			return fmt.Errorf("%w: %s recorded twice", ErrInvalidAliasBinding, b.Alias)
		}
		seen[b.Alias] = true
		if ensHandleRe.MatchString(b.Alias) {
			if names++; names > maxNameBindings {
				return fmt.Errorf("%w: more than %d name records", ErrInvalidAliasBinding, maxNameBindings)
			}
			if b.Bound != "" || b.Label != "" || len(b.Surface) > maxENSNameBytes || !ValidENSName(b.Surface) {
				return fmt.Errorf("%w: name record %s", ErrInvalidAliasBinding, b.Alias)
			}
			continue
		}
		if aliases++; aliases > maxAliasBindings {
			return fmt.Errorf("%w: more than %d alias records", ErrInvalidAliasBinding, maxAliasBindings)
		}
		switch {
		case !aliasRe.MatchString(b.Alias):
			return fmt.Errorf("%w: alias %q", ErrInvalidAliasBinding, b.Alias)
		case b.Bound != "" && !boundRe.MatchString(b.Bound):
			return fmt.Errorf("%w: bound handle %q", ErrInvalidAliasBinding, b.Bound)
		case len(b.Surface) > maxAliasBindingBytes || !utf8.ValidString(b.Surface):
			return fmt.Errorf("%w: surface of %s", ErrInvalidAliasBinding, b.Alias)
		case len(b.Label) > maxAliasBindingBytes || !utf8.ValidString(b.Label):
			return fmt.Errorf("%w: label of %s", ErrInvalidAliasBinding, b.Alias)
		}
	}
	return nil
}

func encodeAliasBindings(bs []AliasBinding) (string, error) {
	if err := validAliasBindings(bs, false); err != nil {
		return "", err
	}
	if len(bs) == 0 {
		return "[]", nil
	}
	data, err := json.Marshal(bs)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidAliasBinding, err)
	}
	return string(data), nil
}

func decodeAliasBindings(raw string) ([]AliasBinding, error) {
	var bs []AliasBinding
	if err := json.Unmarshal([]byte(raw), &bs); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidAliasBinding, err)
	}
	if err := validAliasBindings(bs, true); err != nil {
		return nil, err
	}
	if len(bs) == 0 {
		return nil, nil
	}
	return bs, nil
}

// NewTurn is the turns row StartTurn inserts next to the turn's two messages. Environment
// is the turn's [Environment] block, sent after ScreenedUserText.
type NewTurn struct {
	ConfigHash       string
	ScreenedUserText string
	Environment      string
	AliasBindings    []AliasBinding
	NewENSNames      []ENSName
	// Diagnostics, when set, adds the turn's turn_diagnostics row and its config snapshot.
	// A failure to write them does not fail the turn.
	Diagnostics *NewTurnDiagnostics
}

// TurnStep is one turn_steps row. Text, Calls, ArgsJSON and ResultJSON hold exactly what
// the model saw: handles and rounded values, never raw private values.
//
// A model step holds the calls of the model's answer in Calls and, when it also called
// tools, the screened text of that answer in Text. A tool step holds one call in Tool,
// CallID and ArgsJSON, and its result in ResultJSON. A model step of an older turn holds its
// one call in Tool, CallID and ArgsJSON; ListTurnSteps returns it in Calls as well.
type TurnStep struct {
	N            int
	Kind         StepKind
	Tool         string
	CallID       string
	ArgsJSON     string
	ResultJSON   string
	Text         string
	Calls        []StepCall
	Outcome      string
	Code         string
	PromptTokens int
	OutputTokens int
	StartedMs    int64
	EndedMs      int64
	// Diag, when set, is the step's step_diagnostics row, which FinishStep writes in its own
	// transaction. A failure to write it does not fail the step. No read returns it.
	Diag *StepDiagnostics
}

// StepCall is one tool call of a model step.
type StepCall struct {
	ID   string          `json:"id"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

// TurnFinish is the final write of a turn.
type TurnFinish struct {
	TurnID      string
	Text        string
	Status      MessageStatus
	State       TurnState
	Tainted     bool
	OutcomeJSON string
	OutcomeCode string
	NowMs       int64
}

// TurnRecord is a turns row with its assistant message's text and status. AliasBindings is
// nil for a turn that bound no alias and for a turn from before migration 12. Environment
// is empty for a turn recorded without a block, as before migration 22.
type TurnRecord struct {
	ID                 string
	ConversationID     string
	UserMessageID      int64
	AssistantMessageID int64
	TurnSeq            int
	State              TurnState
	ConfigHash         string
	ScreenedUserText   string
	Environment        string
	Tainted            bool
	OutcomeJSON        string
	OutcomeCode        string
	ModelCalls         int
	AssistantText      string
	AssistantStatus    MessageStatus
	AliasBindings      []AliasBinding
	CreatedAtMs        int64
	UpdatedAtMs        int64
}

// insertTurnTx takes the alias bindings already checked and encoded by encodeAliasBindings.
func insertTurnTx(ctx context.Context, tx *sql.Tx, user, assistant Message, t NewTurn, bindings string) error {
	if user.TurnID == "" || user.TurnID != assistant.TurnID {
		return errors.New("store: turn row needs one turn id on both messages")
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO turns (id, conversation_id, user_message_id, assistant_message_id, turn_seq, state,
			config_hash, screened_user_text, environment, alias_bindings, created_at_ms, updated_at_ms)
		VALUES (?, ?, ?, ?, ?, 'running', ?, ?, ?, ?, ?, ?)
	`, user.TurnID, user.ConversationID, user.ID, assistant.ID, user.Seq,
		t.ConfigHash, t.ScreenedUserText, nullableText(t.Environment), bindings, user.CreatedAtMs, user.CreatedAtMs)
	if err != nil {
		return fmt.Errorf("store: insert turn: %w", err)
	}
	for _, n := range t.NewENSNames {
		if n.ConversationID != user.ConversationID {
			return ErrInvalidENSName
		}
		if err := insertENSNameTx(ctx, tx, n, user.CreatedAtMs); err != nil {
			return err
		}
	}
	return nil
}

// AppendStep records that step st of a running turn started. A model or repair step also
// counts one model call on the turn.
func (s *Store) AppendStep(ctx context.Context, turnID string, st TurnStep) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	calls := 0
	if st.Kind == StepModel || st.Kind == StepRepair {
		calls = 1
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE turns SET model_calls = model_calls + ?, updated_at_ms = ? WHERE id = ? AND state = 'running'`,
		calls, st.StartedMs, turnID,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO turn_steps (turn_id, n, kind, tool, call_id, args_json, started_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, turnID, st.N, string(st.Kind), st.Tool, st.CallID, nullableText(st.ArgsJSON), st.StartedMs); err != nil {
		return fmt.Errorf("store: insert turn step: %w", err)
	}
	return tx.Commit()
}

// FinishStep records the outcome of a started step.
func (s *Store) FinishStep(ctx context.Context, turnID string, st TurnStep) error {
	var calls string
	if len(st.Calls) > 0 {
		data, err := json.Marshal(st.Calls)
		if err != nil {
			return fmt.Errorf("store: encode step calls: %w", err)
		}
		calls = string(data)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `
		UPDATE turn_steps
		SET tool = ?, call_id = ?, args_json = ?, result_json = ?, text = ?, calls_json = ?, outcome = ?, code = ?,
			prompt_tokens = ?, output_tokens = ?, ended_ms = ?
		WHERE turn_id = ? AND n = ? AND ended_ms IS NULL
	`, st.Tool, st.CallID, nullableText(st.ArgsJSON), nullableText(st.ResultJSON), nullableText(st.Text), nullableText(calls),
		st.Outcome, st.Code, st.PromptTokens, st.OutputTokens, st.EndedMs, turnID, st.N)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `UPDATE turns SET updated_at_ms = ? WHERE id = ?`, st.EndedMs, turnID); err != nil {
		return err
	}
	if st.Diag != nil {
		// A failed statement rolls back only itself, so the step still commits.
		_ = insertStepDiagnosticsTx(ctx, tx, turnID, st.N, *st.Diag)
	}
	return tx.Commit()
}

// FinishTurn writes the assistant message's text, status and web taint and the turn's
// state, taint and outcome in one transaction. Only a running turn can finish.
func (s *Store) FinishTurn(ctx context.Context, f TurnFinish) error {
	switch f.State {
	case TurnRunning, TurnInterrupted, "":
		return fmt.Errorf("store: %q is not a finished turn state", f.State)
	}
	tainted := 0
	if f.Tainted {
		tainted = 1
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var assistantID int64
	if err := tx.QueryRowContext(ctx,
		`SELECT assistant_message_id FROM turns WHERE id = ? AND state = 'running'`, f.TurnID,
	).Scan(&assistantID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE messages SET text = ?, status = ?, web_tainted = ?, updated_at_ms = ? WHERE id = ?`,
		f.Text, string(f.Status), tainted, f.NowMs, assistantID,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE turns SET state = ?, tainted = ?, outcome_json = ?, outcome_code = ?, updated_at_ms = ?
		WHERE id = ?
	`, string(f.State), tainted, nullableText(f.OutcomeJSON), f.OutcomeCode, f.NowMs, f.TurnID); err != nil {
		return err
	}
	return tx.Commit()
}

// ListTurns returns a conversation's turns in turn_seq order with their assistant text.
func (s *Store) ListTurns(ctx context.Context, conversationID string) ([]TurnRecord, error) {
	return s.ListTurnsAfter(ctx, conversationID, 0)
}

// ListTurnsAfter returns the conversation's turns after turn_seq afterSeq, in turn_seq order,
// with their assistant text. A chat's conversation context covers the turns up to its through_turn_seq, so
// a request reads only the turns after it (idx_turns_conversation_seq).
func (s *Store) ListTurnsAfter(ctx context.Context, conversationID string, afterSeq int) ([]TurnRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT t.id, t.conversation_id, t.user_message_id, t.assistant_message_id, t.turn_seq, t.state,
			t.config_hash, t.screened_user_text, COALESCE(t.environment, ''), t.tainted, COALESCE(t.outcome_json, ''), t.outcome_code,
			t.model_calls, m.text, m.status, t.alias_bindings, t.created_at_ms, t.updated_at_ms
		FROM turns t JOIN messages m ON m.id = t.assistant_message_id
		WHERE t.conversation_id = ? AND t.turn_seq > ?
		ORDER BY t.turn_seq ASC
	`, conversationID, afterSeq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TurnRecord
	for rows.Next() {
		var r TurnRecord
		var state, status, bindings string
		var tainted int
		if err := rows.Scan(&r.ID, &r.ConversationID, &r.UserMessageID, &r.AssistantMessageID, &r.TurnSeq, &state,
			&r.ConfigHash, &r.ScreenedUserText, &r.Environment, &tainted, &r.OutcomeJSON, &r.OutcomeCode,
			&r.ModelCalls, &r.AssistantText, &status, &bindings, &r.CreatedAtMs, &r.UpdatedAtMs); err != nil {
			return nil, err
		}
		if r.AliasBindings, err = decodeAliasBindings(bindings); err != nil {
			return nil, fmt.Errorf("turn %s: %w", r.ID, err)
		}
		r.State = TurnState(state)
		r.AssistantStatus = MessageStatus(status)
		r.Tainted = tainted == 1
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListTurnSteps returns a turn's steps in order.
func (s *Store) ListTurnSteps(ctx context.Context, turnID string) ([]TurnStep, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT n, kind, tool, call_id, COALESCE(args_json, ''), COALESCE(result_json, ''),
			COALESCE(text, ''), COALESCE(calls_json, ''), outcome, code,
			prompt_tokens, output_tokens, started_ms, COALESCE(ended_ms, 0)
		FROM turn_steps WHERE turn_id = ? ORDER BY n ASC
	`, turnID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TurnStep
	for rows.Next() {
		var st TurnStep
		var kind, calls string
		if err := rows.Scan(&st.N, &kind, &st.Tool, &st.CallID, &st.ArgsJSON, &st.ResultJSON, &st.Text, &calls,
			&st.Outcome, &st.Code, &st.PromptTokens, &st.OutputTokens, &st.StartedMs, &st.EndedMs); err != nil {
			return nil, err
		}
		st.Kind = StepKind(kind)
		switch {
		case calls != "":
			if err := json.Unmarshal([]byte(calls), &st.Calls); err != nil {
				return nil, fmt.Errorf("store: step %d calls: %w", st.N, err)
			}
		case st.Kind != StepTool && st.CallID != "":
			st.Calls = []StepCall{{ID: st.CallID, Name: st.Tool, Args: json.RawMessage(st.ArgsJSON)}}
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// TurnsWithTools returns the turns of a conversation that called any of tools.
func (s *Store) TurnsWithTools(ctx context.Context, convID string, tools ...string) (map[string]bool, error) {
	if len(tools) == 0 {
		return map[string]bool{}, nil
	}
	args := []any{convID}
	for _, tool := range tools {
		args = append(args, tool)
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT st.turn_id FROM turn_steps st JOIN turns t ON t.id = st.turn_id
		WHERE t.conversation_id = ? AND st.kind = 'tool' AND st.tool IN (?`+strings.Repeat(", ?", len(tools)-1)+`)
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func nullableText(s string) any {
	if s == "" {
		return nil
	}
	return s
}
