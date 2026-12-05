package store

import (
	"context"
	"database/sql"
	"fmt"
	"math/big"
	"regexp"
	"strings"
)

// WatchExpectation is a payment the user expects (migration 0052). The watcher matches
// each newly saved incoming transfer against the open ones and alerts when one arrives,
// and when a deadline passes first.
type WatchExpectation struct {
	ID         int64  `json:"id"`
	ChainID    uint64 `json:"chainId"`
	Owner      string `json:"-"`
	Token      string `json:"token"` // empty for native ETH
	Symbol     string `json:"symbol"`
	Amount     string `json:"amount"` // decimal in token units; empty for any amount
	Sender     string `json:"sender"` // empty for any sender
	Note       string `json:"note"`
	FromBlock  uint64 `json:"fromBlock"`
	Received   string `json:"received"` // base units
	Decimals   int    `json:"decimals"`
	Status     string `json:"status"`
	DeadlineMs int64  `json:"deadlineMs"`
	MetTx      string `json:"metTx"`
	CreatedMs  int64  `json:"createdMs"`
	ClosedMs   int64  `json:"closedMs"`
}

const expectationCols = `id,chain_id,owner,token,symbol,amount,sender,note,from_block,received,decimals,status,deadline_ms,met_tx,created_ms,closed_ms`

func scanExpectation(sc interface{ Scan(...any) error }) (WatchExpectation, error) {
	var e WatchExpectation
	err := sc.Scan(&e.ID, &e.ChainID, &e.Owner, &e.Token, &e.Symbol, &e.Amount, &e.Sender, &e.Note, &e.FromBlock, &e.Received, &e.Decimals, &e.Status, &e.DeadlineMs, &e.MetTx, &e.CreatedMs, &e.ClosedMs)
	return e, err
}

// AddWatchExpectation records an open expectation and returns its ID.
func (s *Store) AddWatchExpectation(ctx context.Context, e WatchExpectation) (int64, error) {
	if e.Owner == "" || e.Symbol == "" || e.ChainID == 0 {
		return 0, fmt.Errorf("store: invalid watch expectation")
	}
	if e.Amount != "" {
		if v, ok := decimalToBase(e.Amount, 36); !ok || v.Sign() == 0 {
			return 0, fmt.Errorf("store: invalid watch expectation amount")
		}
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO watch_expectations (chain_id,owner,token,symbol,amount,sender,note,from_block,status,deadline_ms,created_ms) VALUES (?,?,?,?,?,?,?,?,'open',?,?)`,
		e.ChainID, e.Owner, e.Token, e.Symbol, e.Amount, e.Sender, e.Note, e.FromBlock, e.DeadlineMs, e.CreatedMs)
	if err != nil {
		return 0, fmt.Errorf("store: add watch expectation: %w", err)
	}
	return res.LastInsertId()
}

// ListWatchExpectations lists owner's expectations, open ones first, then the newest.
func (s *Store) ListWatchExpectations(ctx context.Context, owner string, limit int) ([]WatchExpectation, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+expectationCols+` FROM watch_expectations WHERE owner=? ORDER BY status!='open', id DESC LIMIT ?`, owner, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WatchExpectation{}
	for rows.Next() {
		e, err := scanExpectation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// CancelWatchExpectation closes an open expectation. It reports whether one was open.
func (s *Store) CancelWatchExpectation(ctx context.Context, owner string, id, nowMs int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE watch_expectations SET status='cancelled', closed_ms=? WHERE id=? AND owner=? AND status='open'`, nowMs, id, owner)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// matchExpectations counts one newly saved activity row toward the oldest open
// expectation it matches and returns the alerts that raises. Only a successful incoming
// transfer without a flag (fake token, lookalike sender) counts, in or after the block
// the expectation started at.
func matchExpectations(ctx context.Context, tx *sql.Tx, a WatchActivity) ([]WatchAlert, error) {
	if !a.OK || a.Flag != "" || (a.Kind != "token_received" && a.Kind != "tx_received") {
		return nil, nil
	}
	amount, ok := new(big.Int).SetString(a.Amount, 10)
	if !ok || amount.Sign() <= 0 {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+expectationCols+` FROM watch_expectations WHERE owner=? AND chain_id=? AND status='open' AND from_block<=? ORDER BY id`, a.Owner, a.ChainID, a.Block)
	if err != nil {
		return nil, err
	}
	var open []WatchExpectation
	for rows.Next() {
		e, err := scanExpectation(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		open = append(open, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, e := range open {
		if e.Token == "" {
			if a.Kind != "tx_received" {
				continue
			}
		} else if a.Kind != "token_received" || !strings.EqualFold(a.Token, e.Token) {
			continue
		}
		if e.Sender != "" && !strings.EqualFold(a.Counterparty, e.Sender) {
			continue
		}
		received, _ := new(big.Int).SetString(e.Received, 10)
		if received == nil || (e.Decimals != 0 && e.Decimals != a.Decimals) {
			received = new(big.Int)
		}
		received.Add(received, amount)
		want, wantOK := decimalToBase(e.Amount, a.Decimals)
		met := e.Amount == "" || (wantOK && received.Cmp(want) >= 0)
		from := a.Counterparty
		if a.Label != "" {
			from = a.Label + " (" + a.Counterparty + ")"
		}
		got := FormatBaseUnits(amount, a.Decimals) + " " + e.Symbol
		alert := WatchAlert{ChainID: a.ChainID, Owner: a.Owner, RuleID: "expect", Severity: "info", Subject: fmt.Sprint(e.ID), Block: a.Block, TxHash: a.TxHash, CreatedMs: a.CreatedMs}
		if met {
			alert.Kind, alert.DedupeKey = "payment_arrived", fmt.Sprintf("expect:%d:met", e.ID)
			alert.Message = fmt.Sprintf("The payment you expected arrived: %s from %s in block %d (%s).", got, from, a.Block, a.TxHash)
			if e.Amount != "" && received.Cmp(amount) != 0 {
				alert.Message += fmt.Sprintf(" In all %s %s of the %s %s you expected arrived.", FormatBaseUnits(received, a.Decimals), e.Symbol, e.Amount, e.Symbol)
			}
			if e.Note != "" {
				alert.Message += " Note: " + e.Note + "."
			}
			_, err = tx.ExecContext(ctx, `UPDATE watch_expectations SET received=?, decimals=?, status='met', met_tx=?, closed_ms=? WHERE id=?`, received.String(), a.Decimals, a.TxHash, a.CreatedMs, e.ID)
		} else {
			alert.Kind, alert.DedupeKey = "payment_partial", fmt.Sprintf("expect:%d:part:%s:%d", e.ID, a.TxHash, a.LogIndex)
			alert.Message = fmt.Sprintf("Part of an expected payment arrived: %s from %s in block %d (%s). %s %s of the %s %s you expect has arrived so far.",
				got, from, a.Block, a.TxHash, FormatBaseUnits(received, a.Decimals), e.Symbol, e.Amount, e.Symbol)
			_, err = tx.ExecContext(ctx, `UPDATE watch_expectations SET received=?, decimals=? WHERE id=?`, received.String(), a.Decimals, e.ID)
		}
		if err != nil {
			return nil, fmt.Errorf("store: update watch expectation: %w", err)
		}
		return []WatchAlert{alert}, nil
	}
	return nil, nil
}

// overdueExpectations closes owner's open expectations on chain whose deadline passed
// and returns one alert for each.
func overdueExpectations(ctx context.Context, tx *sql.Tx, chain uint64, owner string, nowMs int64) ([]WatchAlert, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+expectationCols+` FROM watch_expectations WHERE owner=? AND chain_id=? AND status='open' AND deadline_ms>0 AND deadline_ms<=? ORDER BY id`, owner, chain, nowMs)
	if err != nil {
		return nil, err
	}
	var due []WatchExpectation
	for rows.Next() {
		e, err := scanExpectation(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		due = append(due, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []WatchAlert
	for _, e := range due {
		if _, err := tx.ExecContext(ctx, `UPDATE watch_expectations SET status='overdue', closed_ms=? WHERE id=?`, nowMs, e.ID); err != nil {
			return nil, fmt.Errorf("store: close watch expectation: %w", err)
		}
		what := e.Symbol
		if e.Amount != "" {
			what = e.Amount + " " + e.Symbol
		}
		if e.Sender != "" {
			what += " from " + e.Sender
		}
		msg := fmt.Sprintf("The payment you expected has not arrived by its deadline: %s.", what)
		if rec, ok := new(big.Int).SetString(e.Received, 10); ok && rec.Sign() > 0 {
			msg += fmt.Sprintf(" Only %s %s arrived.", FormatBaseUnits(rec, e.Decimals), e.Symbol)
		} else {
			msg += " Nothing matching arrived."
		}
		if e.Note != "" {
			msg += " Note: " + e.Note + "."
		}
		out = append(out, WatchAlert{DedupeKey: fmt.Sprintf("expect:%d:overdue", e.ID), ChainID: chain, Owner: owner, RuleID: "expect", Kind: "payment_overdue",
			Severity: "warning", Subject: fmt.Sprint(e.ID), Message: msg, CreatedMs: nowMs})
	}
	return out, nil
}

var plainAmount = regexp.MustCompile(`^[0-9]{1,30}(\.[0-9]{1,36})?$`)

// decimalToBase turns a plain decimal into base units with decimals places. Digits past
// the token's decimals are dropped.
func decimalToBase(s string, decimals int) (*big.Int, bool) {
	s = strings.TrimSpace(s)
	if !plainAmount.MatchString(s) || decimals < 0 {
		return nil, false
	}
	whole, frac, _ := strings.Cut(s, ".")
	if len(frac) > decimals {
		frac = frac[:decimals]
	}
	v, ok := new(big.Int).SetString(whole+frac+strings.Repeat("0", decimals-len(frac)), 10)
	return v, ok
}

// FormatBaseUnits writes base units as a decimal with trailing zeros removed.
func FormatBaseUnits(v *big.Int, decimals int) string {
	s := v.String()
	if decimals <= 0 {
		return s
	}
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	if len(s) <= decimals {
		s = strings.Repeat("0", decimals-len(s)+1) + s
	}
	whole, frac := s[:len(s)-decimals], strings.TrimRight(s[len(s)-decimals:], "0")
	if frac != "" {
		whole += "." + frac
	}
	if neg {
		whole = "-" + whole
	}
	return whole
}
