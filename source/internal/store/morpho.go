package store

import "context"

// MorphoAction is one reviewed Morpho action (DA-100, migration 0048).
type MorphoAction struct {
	Operation    string `json:"operation"`
	Owner        string `json:"-"`
	Action       string `json:"action"`
	TargetKey    string `json:"targetKey"` // pinned market or vault key
	Target       string `json:"target"`    // Morpho Blue or the vault
	Asset        string `json:"asset"`
	Amount       string `json:"amount"` // base units, or "all"
	Status       string `json:"status"`
	Hash         string `json:"hash"`
	Calldata     string `json:"-"`
	Batch        bool   `json:"-"`
	ErrorCode    string `json:"errorCode"`
	ErrorMessage string `json:"errorMessage"`
	CreatedMs    int64  `json:"createdMs"`
}

func (s *Store) BeginMorpho(ctx context.Context, a MorphoAction) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO morpho_actions(operation,owner,action,target_key,target,asset,amount,status,calldata,batch,created_ms) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		a.Operation, a.Owner, a.Action, a.TargetKey, a.Target, a.Asset, a.Amount, a.Status, a.Calldata, a.Batch, a.CreatedMs)
	return err
}

// MorphoWalletResult records the wallet's answer to an action awaiting it. It reports
// whether the operation was a Morpho action.
func (s *Store) MorphoWalletResult(ctx context.Context, op, status, hash, code, message string) (bool, error) {
	r, err := s.db.ExecContext(ctx, `UPDATE morpho_actions SET status=?,tx_hash=?,error_code=?,error_message=? WHERE operation=? AND status='awaiting_wallet'`,
		status, hash, code, message, op)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n != 0, err
}

// MorphoActions lists owner's actions, newest first; the actions that still need a
// receipt check when pending. A mismatch is a local judgement, so a later matcher pass
// may confirm it.
func (s *Store) MorphoActions(ctx context.Context, owner string, pending bool) ([]MorphoAction, error) {
	query := `SELECT operation,owner,action,target_key,target,asset,amount,status,tx_hash,calldata,batch,error_code,error_message,created_ms FROM morpho_actions WHERE owner=?`
	if pending {
		query += ` AND status IN ('submitted','transaction_mismatch')`
	}
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY rowid DESC LIMIT 50`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MorphoAction{}
	for rows.Next() {
		var a MorphoAction
		if err := rows.Scan(&a.Operation, &a.Owner, &a.Action, &a.TargetKey, &a.Target, &a.Asset, &a.Amount, &a.Status, &a.Hash, &a.Calldata, &a.Batch, &a.ErrorCode, &a.ErrorMessage, &a.CreatedMs); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// FinalizeMorpho settles an action from its receipt. A row a previous matcher marked
// as a mismatch may be confirmed by a later pass with a better proof.
func (s *Store) FinalizeMorpho(ctx context.Context, op, status string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE morpho_actions SET status=? WHERE operation=? AND status IN ('submitted','transaction_mismatch')`, status, op)
	return err
}

// MorphoVault is a vault the signer created (DA-100, migration 0048).
type MorphoVault struct {
	Address   string `json:"address"`
	Owner     string `json:"-"`
	Key       string `json:"key"`
	Name      string `json:"name"`
	Symbol    string `json:"symbol"`
	Asset     string `json:"asset"`
	Timelock  int64  `json:"timelock"`
	Operation string `json:"-"`
	Status    string `json:"status"`
	CreatedMs int64  `json:"createdMs"`
}

// AddMorphoVault records a vault at its review, pending until its creation settles.
func (s *Store) AddMorphoVault(ctx context.Context, v MorphoVault) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO morpho_vaults(address,owner,key,name,symbol,asset,timelock,operation,status,created_ms) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		v.Address, v.Owner, v.Key, v.Name, v.Symbol, v.Asset, v.Timelock, v.Operation, "pending", v.CreatedMs)
	return err
}

// SetMorphoVaultStatus settles a pending vault by the operation that created it.
func (s *Store) SetMorphoVaultStatus(ctx context.Context, operation, status string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE morpho_vaults SET status=? WHERE operation=? AND status='pending'`, status, operation)
	return err
}

// RenameMorphoVault saves an own vault's new name, symbol, and key after its rename
// confirmed on chain.
func (s *Store) RenameMorphoVault(ctx context.Context, owner, address, key, name, symbol string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE morpho_vaults SET key=?, name=?, symbol=? WHERE owner=? AND address=? AND status='confirmed'`, key, name, symbol, owner, address)
	return err
}

// MorphoVaults lists owner's vaults, oldest first. A failed vault frees its key.
func (s *Store) MorphoVaults(ctx context.Context, owner string) ([]MorphoVault, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT address,owner,key,name,symbol,asset,timelock,operation,status,created_ms FROM morpho_vaults WHERE owner=? AND status!='failed' ORDER BY rowid`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MorphoVault{}
	for rows.Next() {
		var v MorphoVault
		if err := rows.Scan(&v.Address, &v.Owner, &v.Key, &v.Name, &v.Symbol, &v.Asset, &v.Timelock, &v.Operation, &v.Status, &v.CreatedMs); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// DeleteFailedMorphoVault removes a failed vault row so its key can be used again.
func (s *Store) DeleteFailedMorphoVaults(ctx context.Context, owner string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM morpho_vaults WHERE owner=? AND status='failed'`, owner)
	return err
}
