package store

import "context"

// StakingActivity is one wallet-signed Lido action (DA-86).
type StakingActivity struct {
	Operation string `json:"operation"`
	Action    string `json:"action"`
	Amount    string `json:"amount"`
	Status    string `json:"status"`
	Hash      string `json:"hash,omitempty"`
}

// BeginStaking records an action whose wallet operation is about to open.
func (s *Store) BeginStaking(ctx context.Context, op, owner, action, amount string) error {
	_, err := s.db.ExecContext(ctx, "INSERT INTO staking_actions(operation,owner,action,amount,status) VALUES(?,?,?,?,'awaiting_wallet')", op, owner, action, amount)
	return err
}

// UpdateStaking moves an action from status old to status, reporting whether it changed.
func (s *Store) UpdateStaking(ctx context.Context, op, old, status, hash string) (bool, error) {
	r, err := s.db.ExecContext(ctx, "UPDATE staking_actions SET status=?,tx_hash=? WHERE operation=? AND status=?", status, hash, op, old)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n != 0, err
}

// StakingHistory returns owner's latest 50 actions, newest first.
func (s *Store) StakingHistory(ctx context.Context, owner string) ([]StakingActivity, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT operation,action,amount,status,tx_hash FROM staking_actions WHERE owner=? ORDER BY rowid DESC LIMIT 50", owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StakingActivity{}
	for rows.Next() {
		var v StakingActivity
		if err := rows.Scan(&v.Operation, &v.Action, &v.Amount, &v.Status, &v.Hash); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
