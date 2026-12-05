package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Contract watcher storage (DA-99, migration 0047).

// WatchCursor is the scan state of one event rule for one owner on one chain.
type WatchCursor struct {
	ChainID   uint64
	RuleID    string
	Owner     string
	NextBlock uint64
	LastHash  string
	LastError string
	UpdatedMs int64
}

// WatchAlert is one local alert. HoldVenue, when set, blocks new reviews on that venue
// until the alert is acknowledged.
type WatchAlert struct {
	ID        int64
	DedupeKey string
	ChainID   uint64
	Owner     string
	RuleID    string
	Kind      string
	Severity  string
	Subject   string
	Block     uint64
	TxHash    string
	Message   string
	HoldVenue string
	Detail    string
	CreatedMs int64
	AckedMs   int64 // 0 while open
}

// WatchBaseline is the recorded code hash and proxy slots of one pinned contract.
type WatchBaseline struct {
	ChainID       uint64
	Address       string
	CodeHash      string
	Impl          string
	Admin         string
	Beacon        string
	RecordedBlock uint64
}

// WatchState is one value a rule keeps between passes, such as a health level.
type WatchState struct {
	Owner     string
	Key       string
	Value     string
	UpdatedMs int64
}

// WatchPass is everything one watcher pass writes. SaveWatchPass commits it in one
// transaction, so a crash never keeps alerts without their cursors or the other way round.
type WatchPass struct {
	Alerts    []WatchAlert
	Cursors   []WatchCursor
	Baselines []WatchBaseline
	State     []WatchState
	// DeleteState removes these keys of State's owner, such as a position that closed.
	DeleteState []WatchState
	// Activity is the wallet activity the pass read (migration 0049).
	Activity []WatchActivity
	// ChainID, Owner, and NowMs, when set, close that owner's expected payments on the
	// chain whose deadline passed (migration 0052).
	ChainID uint64
	Owner   string
	NowMs   int64
}

// WatchActivity is one transaction or token movement of the user's wallet.
type WatchActivity struct {
	ID           int64  `json:"id"`
	ChainID      uint64 `json:"chainId"`
	Owner        string `json:"-"`
	Block        uint64 `json:"block"`
	TxHash       string `json:"txHash"`
	LogIndex     int64  `json:"logIndex"`
	Kind         string `json:"kind"` // tx_sent, tx_received, token_received, token_sent, approval, event
	Counterparty string `json:"counterparty"`
	Label        string `json:"label"` // the app's name for the counterparty, if any
	Token        string `json:"token"`
	Symbol       string `json:"symbol"`
	Decimals     int    `json:"decimals"`
	Amount       string `json:"amount"` // base units
	OK           bool   `json:"ok"`     // the transaction succeeded
	Flag         string `json:"flag"`   // why an alert came with it, if one did
	CreatedMs    int64  `json:"createdMs"`
	FeeWei       string `json:"feeWei,omitempty"` // the network fee of a sent transaction, when its receipt gave it
}

// ListWatchActivityRange lists owner's activity on chain in blocks from..to (inclusive),
// newest first, at most limit rows.
func (s *Store) ListWatchActivityRange(ctx context.Context, owner string, chain, from, to uint64, limit int) ([]WatchActivity, error) {
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,chain_id,owner,block,tx_hash,log_index,kind,counterparty,label,token,symbol,decimals,amount,ok,flag,created_ms,fee_wei
		FROM watch_activity WHERE owner=? AND chain_id=? AND block>=? AND block<=? ORDER BY block DESC, log_index DESC LIMIT ?`, owner, chain, from, to, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WatchActivity{}
	for rows.Next() {
		var a WatchActivity
		if err := rows.Scan(&a.ID, &a.ChainID, &a.Owner, &a.Block, &a.TxHash, &a.LogIndex, &a.Kind, &a.Counterparty, &a.Label, &a.Token, &a.Symbol, &a.Decimals, &a.Amount, &a.OK, &a.Flag, &a.CreatedMs, &a.FeeWei); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ListWatchActivity lists owner's activity, newest first.
func (s *Store) ListWatchActivity(ctx context.Context, owner string, limit int) ([]WatchActivity, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,chain_id,owner,block,tx_hash,log_index,kind,counterparty,label,token,symbol,decimals,amount,ok,flag,created_ms,fee_wei
		FROM watch_activity WHERE owner=? ORDER BY block DESC, log_index DESC LIMIT ?`, owner, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WatchActivity{}
	for rows.Next() {
		var a WatchActivity
		if err := rows.Scan(&a.ID, &a.ChainID, &a.Owner, &a.Block, &a.TxHash, &a.LogIndex, &a.Kind, &a.Counterparty, &a.Label, &a.Token, &a.Symbol, &a.Decimals, &a.Amount, &a.OK, &a.Flag, &a.CreatedMs, &a.FeeWei); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// WatchCounterparties lists the addresses owner has sent to, for the address-poisoning check.
func (s *Store) WatchCounterparties(ctx context.Context, owner string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT counterparty FROM watch_activity WHERE owner=? AND kind IN ('tx_sent','token_sent') AND counterparty!='' AND flag=''`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

var validSeverity = map[string]bool{"info": true, "warning": true, "critical": true}

// SaveWatchPass writes one pass. An alert whose dedupe key exists is skipped. It returns
// the alerts it inserted, with their IDs, so the caller notifies only new ones.
func (s *Store) SaveWatchPass(ctx context.Context, p WatchPass) ([]WatchAlert, error) {
	for _, a := range p.Alerts {
		if a.DedupeKey == "" || a.Owner == "" || !validSeverity[a.Severity] || strings.TrimSpace(a.Message) == "" {
			return nil, fmt.Errorf("store: invalid watch alert %q", a.Kind)
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("store: begin watch pass: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var inserted []WatchAlert
	for _, a := range p.Alerts {
		res, err := tx.ExecContext(ctx, `INSERT INTO watch_alerts (dedupe_key, chain_id, owner, rule_id, kind, severity, subject, block, tx_hash, message, hold_venue, detail, created_ms)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(dedupe_key) DO NOTHING`,
			a.DedupeKey, a.ChainID, a.Owner, a.RuleID, a.Kind, a.Severity, a.Subject, a.Block, a.TxHash, a.Message, a.HoldVenue, a.Detail, a.CreatedMs)
		if err != nil {
			return nil, fmt.Errorf("store: insert watch alert: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 1 {
			a.ID, _ = res.LastInsertId()
			inserted = append(inserted, a)
		}
	}
	for _, c := range p.Cursors {
		if _, err := tx.ExecContext(ctx, `INSERT INTO watch_cursors (chain_id, rule_id, owner, next_block, last_hash, last_error, updated_ms) VALUES (?,?,?,?,?,?,?)
			ON CONFLICT(chain_id, rule_id, owner) DO UPDATE SET next_block=excluded.next_block, last_hash=excluded.last_hash, last_error=excluded.last_error, updated_ms=excluded.updated_ms`,
			c.ChainID, c.RuleID, c.Owner, c.NextBlock, c.LastHash, c.LastError, c.UpdatedMs); err != nil {
			return nil, fmt.Errorf("store: save watch cursor: %w", err)
		}
	}
	for _, b := range p.Baselines {
		if err := saveBaseline(ctx, tx, b); err != nil {
			return nil, err
		}
	}
	for _, st := range p.State {
		if _, err := tx.ExecContext(ctx, `INSERT INTO watch_state (owner, key, value, updated_ms) VALUES (?,?,?,?)
			ON CONFLICT(owner, key) DO UPDATE SET value=excluded.value, updated_ms=excluded.updated_ms`, st.Owner, st.Key, st.Value, st.UpdatedMs); err != nil {
			return nil, fmt.Errorf("store: save watch state: %w", err)
		}
	}
	for _, st := range p.DeleteState {
		if _, err := tx.ExecContext(ctx, `DELETE FROM watch_state WHERE owner=? AND key=?`, st.Owner, st.Key); err != nil {
			return nil, fmt.Errorf("store: delete watch state: %w", err)
		}
	}
	// Expected payments: only a newly inserted row counts, so a transfer that both the log
	// scan and the block scan read counts once.
	var expectAlerts []WatchAlert
	for _, a := range p.Activity {
		res, err := tx.ExecContext(ctx, `INSERT INTO watch_activity (chain_id,owner,block,tx_hash,log_index,kind,counterparty,label,token,symbol,decimals,amount,ok,flag,created_ms,fee_wei)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(chain_id,owner,tx_hash,log_index) DO NOTHING`,
			a.ChainID, a.Owner, a.Block, a.TxHash, a.LogIndex, a.Kind, a.Counterparty, a.Label, a.Token, a.Symbol, a.Decimals, a.Amount, a.OK, a.Flag, a.CreatedMs, a.FeeWei)
		if err != nil {
			return nil, fmt.Errorf("store: save watch activity: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 1 {
			al, err := matchExpectations(ctx, tx, a)
			if err != nil {
				return nil, err
			}
			expectAlerts = append(expectAlerts, al...)
		}
	}
	if p.NowMs > 0 && p.Owner != "" && p.ChainID != 0 {
		al, err := overdueExpectations(ctx, tx, p.ChainID, p.Owner, p.NowMs)
		if err != nil {
			return nil, err
		}
		expectAlerts = append(expectAlerts, al...)
	}
	for _, a := range expectAlerts {
		res, err := tx.ExecContext(ctx, `INSERT INTO watch_alerts (dedupe_key, chain_id, owner, rule_id, kind, severity, subject, block, tx_hash, message, hold_venue, detail, created_ms)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(dedupe_key) DO NOTHING`,
			a.DedupeKey, a.ChainID, a.Owner, a.RuleID, a.Kind, a.Severity, a.Subject, a.Block, a.TxHash, a.Message, a.HoldVenue, a.Detail, a.CreatedMs)
		if err != nil {
			return nil, fmt.Errorf("store: insert watch alert: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 1 {
			a.ID, _ = res.LastInsertId()
			inserted = append(inserted, a)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: commit watch pass: %w", err)
	}
	return inserted, nil
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func saveBaseline(ctx context.Context, x execer, b WatchBaseline) error {
	if _, err := x.ExecContext(ctx, `INSERT INTO watch_baselines (chain_id, address, code_hash, impl, admin, beacon, recorded_block) VALUES (?,?,?,?,?,?,?)
		ON CONFLICT(chain_id, address) DO UPDATE SET code_hash=excluded.code_hash, impl=excluded.impl, admin=excluded.admin, beacon=excluded.beacon, recorded_block=excluded.recorded_block`,
		b.ChainID, strings.ToLower(b.Address), b.CodeHash, b.Impl, b.Admin, b.Beacon, b.RecordedBlock); err != nil {
		return fmt.Errorf("store: save watch baseline: %w", err)
	}
	return nil
}

// GetWatchCursor returns the cursor, or ok false before the rule's first scan.
func (s *Store) GetWatchCursor(ctx context.Context, chainID uint64, ruleID, owner string) (WatchCursor, bool, error) {
	c := WatchCursor{ChainID: chainID, RuleID: ruleID, Owner: owner}
	err := s.db.QueryRowContext(ctx, `SELECT next_block, last_hash, last_error, updated_ms FROM watch_cursors WHERE chain_id=? AND rule_id=? AND owner=?`,
		chainID, ruleID, owner).Scan(&c.NextBlock, &c.LastHash, &c.LastError, &c.UpdatedMs)
	if errors.Is(err, sql.ErrNoRows) {
		return c, false, nil
	}
	if err != nil {
		return c, false, fmt.Errorf("store: read watch cursor: %w", err)
	}
	return c, true, nil
}

// ListWatchCursors returns every cursor of owner, for the watcher status.
func (s *Store) ListWatchCursors(ctx context.Context, owner string) ([]WatchCursor, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT chain_id, rule_id, owner, next_block, last_hash, last_error, updated_ms FROM watch_cursors WHERE owner=? ORDER BY chain_id, rule_id`, owner)
	if err != nil {
		return nil, fmt.Errorf("store: list watch cursors: %w", err)
	}
	defer rows.Close()
	var out []WatchCursor
	for rows.Next() {
		var c WatchCursor
		if err := rows.Scan(&c.ChainID, &c.RuleID, &c.Owner, &c.NextBlock, &c.LastHash, &c.LastError, &c.UpdatedMs); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

const watchAlertColumns = `id, dedupe_key, chain_id, owner, rule_id, kind, severity, subject, block, tx_hash, message, hold_venue, detail, created_ms, COALESCE(acked_ms, 0)`

func scanWatchAlert(sc interface{ Scan(...any) error }) (WatchAlert, error) {
	var a WatchAlert
	err := sc.Scan(&a.ID, &a.DedupeKey, &a.ChainID, &a.Owner, &a.RuleID, &a.Kind, &a.Severity, &a.Subject, &a.Block, &a.TxHash, &a.Message, &a.HoldVenue, &a.Detail, &a.CreatedMs, &a.AckedMs)
	return a, err
}

// ListWatchAlerts returns owner's alerts, newest first: only open ones when openOnly.
func (s *Store) ListWatchAlerts(ctx context.Context, owner string, openOnly bool, limit int) ([]WatchAlert, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	q := `SELECT ` + watchAlertColumns + ` FROM watch_alerts WHERE owner=?`
	if openOnly {
		q += ` AND acked_ms IS NULL`
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY id DESC LIMIT ?`, owner, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list watch alerts: %w", err)
	}
	defer rows.Close()
	out := []WatchAlert{}
	for rows.Next() {
		a, err := scanWatchAlert(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// GetWatchAlert returns one alert of owner.
func (s *Store) GetWatchAlert(ctx context.Context, owner string, id int64) (WatchAlert, error) {
	a, err := scanWatchAlert(s.db.QueryRowContext(ctx, `SELECT `+watchAlertColumns+` FROM watch_alerts WHERE owner=? AND id=?`, owner, id))
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	return a, err
}

// AckWatchAlert acknowledges an open alert of owner. With baseline set, it also records
// that baseline in the same transaction, so acknowledging a changed contract accepts
// exactly the state the alert reported.
func (s *Store) AckWatchAlert(ctx context.Context, owner string, id int64, nowMs int64, baseline *WatchBaseline) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin watch ack: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE watch_alerts SET acked_ms=? WHERE owner=? AND id=? AND acked_ms IS NULL`, nowMs, owner, id)
	if err != nil {
		return fmt.Errorf("store: ack watch alert: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if baseline != nil {
		if err := saveBaseline(ctx, tx, *baseline); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// HeldVenues maps each venue with an open holding alert of owner to its newest such alert.
func (s *Store) HeldVenues(ctx context.Context, owner string) (map[string]WatchAlert, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+watchAlertColumns+` FROM watch_alerts WHERE owner=? AND acked_ms IS NULL AND hold_venue != '' ORDER BY id`, owner)
	if err != nil {
		return nil, fmt.Errorf("store: held venues: %w", err)
	}
	defer rows.Close()
	out := map[string]WatchAlert{}
	for rows.Next() {
		a, err := scanWatchAlert(rows)
		if err != nil {
			return nil, err
		}
		out[a.HoldVenue] = a
	}
	return out, rows.Err()
}

// GetWatchBaseline returns the recorded baseline of addr, or ok false before the first.
func (s *Store) GetWatchBaseline(ctx context.Context, chainID uint64, address string) (WatchBaseline, bool, error) {
	b := WatchBaseline{ChainID: chainID, Address: strings.ToLower(address)}
	err := s.db.QueryRowContext(ctx, `SELECT code_hash, impl, admin, beacon, recorded_block FROM watch_baselines WHERE chain_id=? AND address=?`, chainID, b.Address).
		Scan(&b.CodeHash, &b.Impl, &b.Admin, &b.Beacon, &b.RecordedBlock)
	if errors.Is(err, sql.ErrNoRows) {
		return b, false, nil
	}
	if err != nil {
		return b, false, fmt.Errorf("store: read watch baseline: %w", err)
	}
	return b, true, nil
}

// ListWatchState returns owner's rule state whose key starts with prefix.
func (s *Store) ListWatchState(ctx context.Context, owner, prefix string) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key, value FROM watch_state WHERE owner=? AND substr(key, 1, ?) = ?`, owner, len(prefix), prefix)
	if err != nil {
		return nil, fmt.Errorf("store: list watch state: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// ListWatchApprovalPairs returns the distinct token and spender of every approval that the
// contract watcher recorded for owner on chain, as the checksummed text it stores (DA-147).
func (s *Store) ListWatchApprovalPairs(ctx context.Context, owner string, chain uint64) ([][2]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT token, counterparty FROM watch_activity
		WHERE owner=? AND chain_id=? AND kind='approval' AND token!='' AND counterparty!='' ORDER BY token, counterparty`, owner, chain)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var p [2]string
		if err := rows.Scan(&p[0], &p[1]); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
