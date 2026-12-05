package store

import "context"

type LendingActivity struct {
	Operation string `json:"operation"`
	Asset     string `json:"asset"`
	Action    string `json:"action"`
	Amount    string `json:"amount"`
	Status    string `json:"status"`
	Hash      string `json:"hash,omitempty"`
}

func (s *Store) BeginLending(ctx context.Context, op, owner, asset, action, amount string) error {
	_, err := s.db.ExecContext(ctx, "INSERT INTO lending_actions(operation,owner,asset,action,amount,status) VALUES(?,?,?,?,?,'awaiting_wallet')", op, owner, asset, action, amount)
	return err
}
func (s *Store) UpdateLending(ctx context.Context, op, old, status, hash string) (bool, error) {
	r, err := s.db.ExecContext(ctx, "UPDATE lending_actions SET status=?,tx_hash=? WHERE operation=? AND status=?", status, hash, op, old)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n != 0, err
}
func (s *Store) LendingHistory(ctx context.Context, owner string) ([]LendingActivity, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT operation,asset,action,amount,status,tx_hash FROM lending_actions WHERE owner=? ORDER BY rowid DESC LIMIT 50", owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LendingActivity{}
	for rows.Next() {
		var v LendingActivity
		if err := rows.Scan(&v.Operation, &v.Asset, &v.Action, &v.Amount, &v.Status, &v.Hash); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
