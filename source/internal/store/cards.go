package store

import (
	"context"
	"database/sql"
	"errors"
)

type CardProfile struct {
	ID         string `json:"id"`
	Provider   string `json:"provider"`
	Nickname   string `json:"nickname"`
	ImportedMs int64  `json:"importedMs"`
	From       string `json:"from"`
	To         string `json:"to"`
}

var ErrCardOverlap = errors.New("sample activity overlaps an existing import")

func (s *Store) AddCardProfile(ctx context.Context, p CardProfile) (bool, error) {
	r, err := s.db.ExecContext(ctx, `INSERT INTO card_profiles(id,provider,nickname) VALUES(?,?,?) ON CONFLICT(nickname) DO NOTHING`, p.ID, p.Provider, p.Nickname)
	if err != nil {
		return false, err
	}
	count, err := r.RowsAffected()
	return count == 1, err
}

func (s *Store) CardProfiles(ctx context.Context) ([]CardProfile, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT p.id,p.provider,p.nickname,
		COALESCE((SELECT MAX(imported_ms) FROM card_imports WHERE profile_id=p.id),0),
		COALESCE((SELECT MIN(date) FROM card_activity WHERE profile_id=p.id),''),
		COALESCE((SELECT MAX(date) FROM card_activity WHERE profile_id=p.id),'')
		FROM card_profiles p ORDER BY p.nickname`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CardProfile{}
	for rows.Next() {
		var p CardProfile
		if err := rows.Scan(&p.ID, &p.Provider, &p.Nickname, &p.ImportedMs, &p.From, &p.To); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) DeleteCardProfile(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM card_profiles WHERE id=?`, id)
	return err
}

func (s *Store) DeleteCardImport(ctx context.Context, id, digest string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM card_imports WHERE profile_id=? AND digest=?`, id, digest)
	return err
}

type CardImport struct {
	Digest     string `json:"digest"`
	ImportedMs int64  `json:"importedMs"`
	From       string `json:"from"`
	To         string `json:"to"`
}

func (s *Store) CardImports(ctx context.Context, id string) ([]CardImport, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT i.digest,i.imported_ms,MIN(a.date),MAX(a.date)
		FROM card_imports i JOIN card_activity a ON a.profile_id=i.profile_id AND a.digest=i.digest
		WHERE i.profile_id=? GROUP BY i.digest,i.imported_ms ORDER BY i.imported_ms DESC,i.digest`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CardImport{}
	for rows.Next() {
		var item CardImport
		if err := rows.Scan(&item.Digest, &item.ImportedMs, &item.From, &item.To); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// CardActivityRow is one stored row of synthetic card activity.
type CardActivityRow struct {
	ID       string
	Date     string
	Kind     string
	Currency string
	Minor    int64
}

// SaveCardImport stores one synthetic statement, identified by digest, for a profile.
func (s *Store) SaveCardImport(ctx context.Context, id, digest string, rows []CardActivityRow, now int64) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	r, err := tx.ExecContext(ctx, `INSERT INTO card_imports(profile_id,digest,imported_ms) VALUES(?,?,?) ON CONFLICT DO NOTHING`, id, digest, now)
	if err != nil {
		return false, err
	}
	count, err := r.RowsAffected()
	if err != nil || count == 0 {
		return false, err
	}
	for _, row := range rows {
		r, err := tx.ExecContext(ctx, `INSERT INTO card_activity(profile_id,digest,source_id,date,kind,currency,minor)
			VALUES(?,?,?,?,?,?,?) ON CONFLICT(profile_id,source_id) DO NOTHING`, id, digest, row.ID, row.Date, row.Kind, row.Currency, row.Minor)
		if err != nil {
			return false, err
		}
		count, err := r.RowsAffected()
		if err != nil {
			return false, err
		}
		if count == 0 {
			return false, ErrCardOverlap
		}
	}
	return true, tx.Commit()
}

func (s *Store) CardActivity(ctx context.Context, id, from, to string) ([]CardActivityRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT source_id,date,kind,currency,minor FROM card_activity
		WHERE profile_id=? AND date BETWEEN ? AND ? ORDER BY date DESC,source_id`, id, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CardActivityRow{}
	for rows.Next() {
		var row CardActivityRow
		if err := rows.Scan(&row.ID, &row.Date, &row.Kind, &row.Currency, &row.Minor); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

type CardDemo struct {
	Linked     bool  `json:"linked"`
	Frozen     bool  `json:"frozen"`
	LimitMinor int64 `json:"limitMinor"`
	Version    int64 `json:"-"`
}

func (s *Store) CardDemo(ctx context.Context, id string) (CardDemo, error) {
	var demo CardDemo
	err := s.db.QueryRowContext(ctx, `SELECT linked,frozen,limit_minor,version FROM card_demo_accounts WHERE profile_id=?`, id).
		Scan(&demo.Linked, &demo.Frozen, &demo.LimitMinor, &demo.Version)
	if errors.Is(err, sql.ErrNoRows) {
		return CardDemo{}, nil
	}
	return demo, err
}

func (s *Store) SetCardDemoLink(ctx context.Context, id string, linked bool) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO card_demo_accounts(profile_id,linked,frozen,limit_minor,version)
		VALUES(?,?,0,10000,1) ON CONFLICT(profile_id) DO UPDATE SET linked=excluded.linked,version=version+1
		WHERE linked != excluded.linked`, id, linked)
	return err
}

type CardDemoReview struct {
	ID         string `json:"id"`
	ProfileID  string `json:"-"`
	Action     string `json:"action"`
	LimitMinor int64  `json:"limitMinor"`
	Version    int64  `json:"-"`
	ExpiresMs  int64  `json:"expiresMs"`
	Status     string `json:"-"`
}

func (s *Store) SaveCardDemoReview(ctx context.Context, r CardDemoReview) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO card_demo_reviews(id,profile_id,action,limit_minor,version,expires_ms,status)
		VALUES(?,?,?,?,?,?,'awaiting_review') ON CONFLICT(id) DO NOTHING`, r.ID, r.ProfileID, r.Action, r.LimitMinor, r.Version, r.ExpiresMs)
	return err
}

func (s *Store) CardDemoReview(ctx context.Context, profile, id string) (CardDemoReview, error) {
	r := CardDemoReview{ID: id, ProfileID: profile}
	err := s.db.QueryRowContext(ctx, `SELECT action,limit_minor,version,expires_ms,status FROM card_demo_reviews
		WHERE profile_id=? AND id=?`, profile, id).Scan(&r.Action, &r.LimitMinor, &r.Version, &r.ExpiresMs, &r.Status)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return r, err
}

func (s *Store) FinishCardDemoReview(ctx context.Context, r CardDemoReview, now int64, confirmed bool) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var status string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM card_demo_reviews WHERE profile_id=? AND id=?`, r.ProfileID, r.ID).Scan(&status); err != nil {
		return "", err
	}
	if status != "awaiting_review" {
		return status, nil
	}
	switch {
	case now >= r.ExpiresMs:
		status = "expired"
	case !confirmed:
		status = "cancelled"
	default:
		result, err := tx.ExecContext(ctx, `UPDATE card_demo_accounts SET version=version+1,
			frozen=CASE ? WHEN 'freeze' THEN 1 WHEN 'unfreeze' THEN 0 ELSE frozen END,
			limit_minor=CASE WHEN ?='limit' THEN ? ELSE limit_minor END
			WHERE profile_id=? AND linked=1 AND version=?`, r.Action, r.Action, r.LimitMinor, r.ProfileID, r.Version)
		if err != nil {
			return "", err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return "", err
		}
		status = "stale"
		if n == 1 {
			status = "applied"
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE card_demo_reviews SET status=? WHERE id=?`, status, r.ID); err != nil {
		return "", err
	}
	return status, tx.Commit()
}
