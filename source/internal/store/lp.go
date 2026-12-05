package store

import "context"

type LPAction struct {
	Operation    string `json:"operation"`
	Owner        string `json:"-"`
	TokenID      string `json:"tokenId"`
	Kind         string `json:"kind"`
	Status       string `json:"status"`
	Hash         string `json:"hash"`
	Calldata     string `json:"-"`
	ErrorCode    string `json:"errorCode"`
	ErrorMessage string `json:"errorMessage"`
}

func (s *Store) BeginLP(ctx context.Context, a LPAction) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO lp_actions(operation,owner,token_id,kind,status,calldata) VALUES(?,?,?,?,?,?)`,
		a.Operation, a.Owner, a.TokenID, a.Kind, a.Status, a.Calldata)
	return err
}

func (s *Store) LPWalletResult(ctx context.Context, op, status, hash, code, message string) (bool, error) {
	r, err := s.db.ExecContext(ctx, `UPDATE lp_actions SET status=?,tx_hash=?,error_code=?,error_message=? WHERE operation=? AND status='awaiting_wallet'`,
		status, hash, code, message, op)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n != 0, err
}

func (s *Store) LPActions(ctx context.Context, owner string, pending bool) ([]LPAction, error) {
	query := `SELECT operation,owner,token_id,kind,status,tx_hash,calldata,error_code,error_message FROM lp_actions WHERE owner=?`
	if pending {
		query += ` AND status='submitted'`
	}
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY rowid DESC LIMIT 50`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LPAction{}
	for rows.Next() {
		var a LPAction
		if err := rows.Scan(&a.Operation, &a.Owner, &a.TokenID, &a.Kind, &a.Status, &a.Hash, &a.Calldata, &a.ErrorCode, &a.ErrorMessage); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) FinalizeLP(ctx context.Context, a LPAction, status, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE lp_actions SET status=?,token_id=? WHERE operation=? AND status='submitted'`, status, id, a.Operation)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	if status == "confirmed" && id != "" {
		positionStatus := "open"
		if a.Kind == "burn" {
			positionStatus = "closed"
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO lp_positions(token_id,owner,status) VALUES(?,?,?) ON CONFLICT(token_id) DO UPDATE SET owner=excluded.owner,status=excluded.status`, id, a.Owner, positionStatus); err != nil {
			return err
		}
	}
	return tx.Commit()
}
