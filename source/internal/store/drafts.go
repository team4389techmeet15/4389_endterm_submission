package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
)

// Draft is one saved draft. Ref is its per-conversation reference, TurnID the turn that saved
// it, and Snapshot its ordered calls as the app encoded them. Closed is true once the draft
// was discarded or a wallet or grant dispatch started for it.
type Draft struct {
	ID             string
	ConversationID string
	TurnID         string
	Ref            int
	Snapshot       []byte
	Evidence       [32]byte
	Closed         bool
}

// SaveDraft stores a draft of the running, untainted turn turnID and returns its reference.
// Reads require the turn to have finished proposed, so a draft of an interrupted turn
// never reaches the page.
func (s *Store) SaveDraft(ctx context.Context, id, turnID string, snapshot []byte, nowMs int64) (int, error) {
	hash := sha256.Sum256(snapshot)
	var ref int
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO drafts (id, conversation_id, turn_id, ref, snapshot, evidence, created_at_ms)
		SELECT ?, t.conversation_id, t.id,
		       COALESCE((SELECT MAX(d.ref) FROM drafts d WHERE d.conversation_id = t.conversation_id), 0) + 1,
		       ?, ?, ?
		FROM turns t WHERE t.id = ? AND t.state = 'running' AND t.tainted = 0
		RETURNING ref
	`, id, snapshot, hash[:], nowMs, turnID).Scan(&ref)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return ref, err
}

// A draft is visible only once its turn finished proposed, and never from a tainted turn.
// A draft is closed once discarded, once a wallet attempt or grant dispatch holds the
// record of its first call, whose id is the draft's id, or once a typed call action of a
// call draft holds the draft's id.
const draftFields = `
	SELECT d.id, d.conversation_id, d.turn_id, d.ref, d.snapshot, d.evidence, (d.discarded
	    OR EXISTS (SELECT 1 FROM attempts a WHERE a.record_id = d.id)
	    OR EXISTS (SELECT 1 FROM grant_dispatch_keys g WHERE g.dispatch_key = 'record:' || d.id)
	    OR EXISTS (SELECT 1 FROM call_actions c WHERE c.id = d.id))
	FROM drafts d JOIN turns t ON t.id = d.turn_id
	WHERE t.state = 'proposed' AND t.tainted = 0
`

const draftOpen = `
	AND d.discarded = 0
	AND NOT EXISTS (SELECT 1 FROM attempts a WHERE a.record_id = d.id)
	AND NOT EXISTS (SELECT 1 FROM grant_dispatch_keys g WHERE g.dispatch_key = 'record:' || d.id)
	AND NOT EXISTS (SELECT 1 FROM call_actions c WHERE c.id = d.id)
`

func (s *Store) GetDraft(ctx context.Context, id string) (Draft, error) {
	return scanDraft(s.db.QueryRowContext(ctx, draftFields+" AND d.id = ?", id))
}

// ListDrafts lists the drafts of a conversation, or of every conversation for "", the
// newest first: every open draft, and the closed ones among the newest 50.
func (s *Store) ListDrafts(ctx context.Context, conversationID string) ([]Draft, error) {
	return s.listDrafts(ctx, draftFields+`
		AND (? = '' OR d.conversation_id = ?)
		AND ((1 = 1`+draftOpen+`) OR d.id IN (
			SELECT n.id FROM drafts n WHERE (? = '' OR n.conversation_id = ?)
			ORDER BY n.created_at_ms DESC, n.ref DESC, n.id DESC LIMIT 50))
		ORDER BY d.created_at_ms DESC, d.ref DESC, d.id DESC
	`, conversationID, conversationID, conversationID, conversationID)
}

// ListOpenDrafts lists every open draft of a conversation by reference, past the page limit
// of ListDrafts.
func (s *Store) ListOpenDrafts(ctx context.Context, conversationID string) ([]Draft, error) {
	return s.listDrafts(ctx, draftFields+" AND d.conversation_id = ?"+draftOpen+" ORDER BY d.ref", conversationID)
}

// GetDraftByRef returns the visible draft of a conversation with reference ref.
func (s *Store) GetDraftByRef(ctx context.Context, conversationID string, ref int) (Draft, error) {
	return scanDraft(s.db.QueryRowContext(ctx, draftFields+" AND d.conversation_id = ? AND d.ref = ?", conversationID, ref))
}

// GetDraftByRefForTurn returns the draft of a conversation with reference ref when it is
// visible (from a proposed turn) or owned by the currently running, untainted turnID.
func (s *Store) GetDraftByRefForTurn(ctx context.Context, conversationID, turnID string, ref int) (Draft, error) {
	return scanDraft(s.db.QueryRowContext(ctx, `
		SELECT d.id, d.conversation_id, d.turn_id, d.ref, d.snapshot, d.evidence, (d.discarded
		    OR EXISTS (SELECT 1 FROM attempts a WHERE a.record_id = d.id)
		    OR EXISTS (SELECT 1 FROM grant_dispatch_keys g WHERE g.dispatch_key = 'record:' || d.id)
		    OR EXISTS (SELECT 1 FROM call_actions c WHERE c.id = d.id))
		FROM drafts d JOIN turns t ON t.id = d.turn_id
		WHERE t.tainted = 0 AND (t.state = 'proposed' OR (t.id = ? AND t.state = 'running'))
		AND d.conversation_id = ? AND d.ref = ?
	`, turnID, conversationID, ref))
}

// DiscardDraftForTurn marks an open draft discarded when it belongs to a proposed turn or
// to the currently running, untainted turnID.
func (s *Store) DiscardDraftForTurn(ctx context.Context, previous Draft, turnID string) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE drafts SET discarded = 1
		WHERE id = ? AND evidence = ?
		AND EXISTS (SELECT 1 FROM turns t WHERE t.id = drafts.turn_id AND t.tainted = 0
		            AND (t.state = 'proposed' OR (t.id = ? AND t.state = 'running')))
	`+openDraftRow, previous.ID, previous.Evidence[:], turnID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return ErrNotFound
	}
	return err
}

// DraftIDForTurn returns the id of the newest visible open draft of turnID, falling back
// to the newest closed draft when none is open.
func (s *Store) DraftIDForTurn(ctx context.Context, turnID string) (string, error) {
	d, err := scanDraft(s.db.QueryRowContext(ctx, draftFields+" AND d.turn_id = ? ORDER BY d.discarded ASC, d.ref DESC LIMIT 1", turnID))
	return d.ID, err
}

// ReplaceDraft closes the open, visible draft previous and saves snapshot in its place as a
// new draft id of the same turn, with the next reference of the conversation, in one
// transaction (spec 11.2). The evidence of previous makes the change single-use.
func (s *Store) ReplaceDraft(ctx context.Context, previous Draft, id string, snapshot []byte, nowMs int64) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `
		UPDATE drafts SET discarded = 1
		WHERE id = ? AND evidence = ?
		AND EXISTS (SELECT 1 FROM turns t WHERE t.id = drafts.turn_id AND t.state = 'proposed' AND t.tainted = 0)
	`+openDraftRow, previous.ID, previous.Evidence[:])
	if err != nil {
		return 0, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return 0, err
	} else if n != 1 {
		return 0, ErrNotFound
	}
	hash := sha256.Sum256(snapshot)
	var ref int
	if err := tx.QueryRowContext(ctx, `
		INSERT INTO drafts (id, conversation_id, turn_id, ref, snapshot, evidence, created_at_ms)
		SELECT ?, d.conversation_id, d.turn_id,
		       (SELECT MAX(o.ref) FROM drafts o WHERE o.conversation_id = d.conversation_id) + 1,
		       ?, ?, ?
		FROM drafts d WHERE d.id = ?
		RETURNING ref
	`, id, snapshot, hash[:], nowMs, previous.ID).Scan(&ref); err != nil {
		return 0, err
	}
	return ref, tx.Commit()
}

func (s *Store) listDrafts(ctx context.Context, query string, args ...any) ([]Draft, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Draft
	for rows.Next() {
		d, err := scanDraft(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func scanDraft(sc rowScanner) (Draft, error) {
	var d Draft
	var proof []byte
	err := sc.Scan(&d.ID, &d.ConversationID, &d.TurnID, &d.Ref, &d.Snapshot, &proof, &d.Closed)
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrNotFound
	}
	if err != nil {
		return d, err
	}
	if len(proof) != 32 || sha256.Sum256(d.Snapshot) != [32]byte(proof) {
		return d, errors.New("store: draft digest mismatch")
	}
	d.Evidence = [32]byte(proof)
	return d, nil
}

// ChangeDraft replaces or discards an open, visible draft. The evidence of previous makes
// concurrent changes single-use.
func (s *Store) ChangeDraft(ctx context.Context, previous Draft, snapshot []byte, discard bool) error {
	hash := sha256.Sum256(snapshot)
	res, err := s.db.ExecContext(ctx, `
		UPDATE drafts SET snapshot = ?, evidence = ?, discarded = ?
		WHERE id = ? AND evidence = ?
		AND EXISTS (SELECT 1 FROM turns t WHERE t.id = drafts.turn_id AND t.state = 'proposed' AND t.tainted = 0)
	`+openDraftRow, snapshot, hash[:], discard, previous.ID, previous.Evidence[:])
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return ErrNotFound
	}
	return err
}

const openDraftRow = `
	AND discarded = 0
	AND NOT EXISTS (SELECT 1 FROM attempts a WHERE a.record_id = drafts.id)
	AND NOT EXISTS (SELECT 1 FROM grant_dispatch_keys g WHERE g.dispatch_key = 'record:' || drafts.id)
	AND NOT EXISTS (SELECT 1 FROM call_actions c WHERE c.id = drafts.id)
`
