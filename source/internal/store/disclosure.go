package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"accesslayer/internal/core"
)

// maxEgressSummaryBytes matches the CHECK of migration 0011.
const maxEgressSummaryBytes = 4096

var errInvalidEgressDisclosure = errors.New("store: invalid egress scope, party or summary")

// egressDisclosureColumns validates the disclosure fields of a new egress row and returns
// them as SQL values. A row keeps exactly the scope it was begun with: a row without one
// stays unscoped, whatever other rows with its correlation id hold. A row without a
// summary stores no request size either.
func egressDisclosureColumns(a EgressAttempt) (scope, party, requestBytes, summary any, err error) {
	if a.Scope != "" {
		if !core.ValidScope(a.Scope) {
			return nil, nil, nil, nil, errInvalidEgressDisclosure
		}
		scope = a.Scope
	}
	if a.Party != "" {
		if !a.Party.Valid() {
			return nil, nil, nil, nil, errInvalidEgressDisclosure
		}
		party = string(a.Party)
	}
	if a.Summary == "" {
		return scope, party, nil, nil, nil
	}
	if a.RequestBytes < 0 || len(a.Summary) > maxEgressSummaryBytes || a.Summary[0] != '{' || !json.Valid([]byte(a.Summary)) {
		return nil, nil, nil, nil, errInvalidEgressDisclosure
	}
	return scope, party, a.RequestBytes, a.Summary, nil
}

// ListEgressByScope returns every egress row filed under scope, oldest first.
func (s *Store) ListEgressByScope(ctx context.Context, scope string) ([]EgressAttempt, error) {
	if !core.ValidScope(scope) {
		return nil, errInvalidEgressDisclosure
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT attempt_id, purpose, destination_label, correlation_id, started_at_ms, completed_at_ms, outcome,
			scope, COALESCE(party, ''), COALESCE(request_bytes, 0), COALESCE(summary, '')
		FROM egress_attempts
		WHERE scope = ?
		ORDER BY started_at_ms ASC, rowid ASC
	`, scope)
	if err != nil {
		return nil, fmt.Errorf("store: list egress by scope: %w", err)
	}
	defer rows.Close()
	var out []EgressAttempt
	for rows.Next() {
		var a EgressAttempt
		var purpose, corr, outcome, party string
		var completed sql.NullInt64
		if err := rows.Scan(&a.AttemptID, &purpose, &a.DestinationLabel, &corr, &a.StartedAtMs, &completed, &outcome,
			&a.Scope, &party, &a.RequestBytes, &a.Summary); err != nil {
			return nil, err
		}
		a.Purpose, a.CorrelationID, a.Outcome, a.Party = EgressPurpose(purpose), core.CorrelationID(corr), EgressOutcome(outcome), EgressParty(party)
		if completed.Valid {
			v := completed.Int64
			a.CompletedAtMs = &v
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// EgressGroup adds up the egress rows of one purpose, destination label and party class.
type EgressGroup struct {
	Purpose          EgressPurpose
	DestinationLabel string
	// Party is the class stored with the rows. It is empty for rows written before
	// migration 0011.
	Party        EgressParty
	Attempts     int
	RequestBytes int64
	FirstAtMs    int64
	// LastAtMs is the latest start or completion time of the group's rows.
	LastAtMs int64
	Outcomes map[EgressOutcome]int
	// Summaries holds the summary of each row that has one, in row order.
	Summaries []string
}

// GroupEgressAttempts groups rows by purpose, destination label and party, in the order
// each group first appears. Rows of different classes never share a group.
func GroupEgressAttempts(rows []EgressAttempt) []EgressGroup {
	type key struct {
		purpose EgressPurpose
		label   string
		party   EgressParty
	}
	index := map[key]int{}
	var out []EgressGroup
	for _, r := range rows {
		k := key{r.Purpose, r.DestinationLabel, r.Party}
		i, ok := index[k]
		if !ok {
			i = len(out)
			index[k] = i
			out = append(out, EgressGroup{
				Purpose: r.Purpose, DestinationLabel: r.DestinationLabel, Party: r.Party,
				FirstAtMs: r.StartedAtMs, LastAtMs: r.StartedAtMs, Outcomes: map[EgressOutcome]int{},
			})
		}
		g := &out[i]
		g.Attempts++
		g.RequestBytes += r.RequestBytes
		g.FirstAtMs = min(g.FirstAtMs, r.StartedAtMs)
		g.LastAtMs = max(g.LastAtMs, r.StartedAtMs)
		if r.CompletedAtMs != nil {
			g.LastAtMs = max(g.LastAtMs, *r.CompletedAtMs)
		}
		g.Outcomes[r.Outcome]++
		if r.Summary != "" {
			g.Summaries = append(g.Summaries, r.Summary)
		}
	}
	return out
}

// TurnRecordByID returns one turn with its assistant text and alias bindings. A stored
// binding record that breaks a rule fails the read, as in ListTurns.
func (s *Store) TurnRecordByID(ctx context.Context, turnID string) (TurnRecord, error) {
	var r TurnRecord
	var state, status, bindings string
	var tainted int
	err := s.db.QueryRowContext(ctx, `
		SELECT t.id, t.conversation_id, t.user_message_id, t.assistant_message_id, t.turn_seq, t.state,
			t.config_hash, t.screened_user_text, COALESCE(t.environment, ''), t.tainted, COALESCE(t.outcome_json, ''), t.outcome_code,
			t.model_calls, m.text, m.status, t.alias_bindings, t.created_at_ms, t.updated_at_ms
		FROM turns t JOIN messages m ON m.id = t.assistant_message_id
		WHERE t.id = ?
	`, turnID).Scan(&r.ID, &r.ConversationID, &r.UserMessageID, &r.AssistantMessageID, &r.TurnSeq, &state,
		&r.ConfigHash, &r.ScreenedUserText, &r.Environment, &tainted, &r.OutcomeJSON, &r.OutcomeCode,
		&r.ModelCalls, &r.AssistantText, &status, &bindings, &r.CreatedAtMs, &r.UpdatedAtMs)
	if errors.Is(err, sql.ErrNoRows) {
		return TurnRecord{}, ErrNotFound
	}
	if err != nil {
		return TurnRecord{}, err
	}
	if r.AliasBindings, err = decodeAliasBindings(bindings); err != nil {
		return TurnRecord{}, fmt.Errorf("turn %s: %w", r.ID, err)
	}
	r.State, r.AssistantStatus, r.Tainted = TurnState(state), MessageStatus(status), tainted == 1
	return r, nil
}

// PaymentLink is what the execution tables hold about one payment record: the review it
// was last prepared in and, once the user approved, the confirmed risk hash and time.
type PaymentLink struct {
	ReviewID      string
	Confirmed     bool
	RiskHash      [32]byte
	ConfirmedAtMs int64
}

// PaymentLinkForRecord returns the payment review of a record. The record of a draft's first
// call has the draft's id, which is the turn's id for a draft an older build saved.
func (s *Store) PaymentLinkForRecord(ctx context.Context, recordID string) (PaymentLink, error) {
	var link PaymentLink
	var risk []byte
	var at sql.NullInt64
	err := s.db.QueryRowContext(ctx, `
		SELECT r.review_id, c.risk_hash, c.confirmed_at_ms
		FROM records r LEFT JOIN confirmations c ON c.review_id = r.review_id
		WHERE r.id = ?
	`, recordID).Scan(&link.ReviewID, &risk, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return PaymentLink{}, ErrNotFound
	}
	if err != nil {
		return PaymentLink{}, err
	}
	if at.Valid && len(risk) == 32 {
		link.Confirmed, link.RiskHash, link.ConfirmedAtMs = true, [32]byte(risk), at.Int64
	}
	return link, nil
}
