package executionstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
)

type SettledPayment struct {
	ReviewID        string
	PrimaryRecordID string
	Quote           attempt.FeeQuote
	Receipt         execution.Receipt
	Payments        []chain.Payment
}

func (s *Store) ListExecutionReceipts(ctx context.Context) ([]SettledPayment, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT r.review_id, r.snapshot, v.snapshot
		FROM receipts r JOIN reviews v ON v.id = r.review_id
		ORDER BY r.rowid DESC LIMIT 100
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SettledPayment
	for rows.Next() {
		var item SettledPayment
		var review execution.Review
		var receiptJSON, reviewJSON []byte
		if err := rows.Scan(&item.ReviewID, &receiptJSON, &reviewJSON); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(receiptJSON, &item.Receipt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(reviewJSON, &review); err != nil {
			return nil, err
		}
		item.Quote = review.Quote
		if len(review.Members) > 0 {
			item.PrimaryRecordID = review.Members[0].Record.ID
			item.Payments = make([]chain.Payment, 0, len(review.Members))
			for _, member := range review.Members {
				item.Payments = append(item.Payments, member.Record.Payment)
			}
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// ExecutionReceipt returns the newest stored receipt of a dispatch, or nil when tracking
// has stored none.
func (s *Store) ExecutionReceipt(ctx context.Context, reviewID string) (*execution.Receipt, error) {
	var receiptJSON []byte
	err := s.db.QueryRowContext(ctx, `SELECT snapshot FROM receipts WHERE review_id = ? ORDER BY rowid DESC LIMIT 1`, reviewID).Scan(&receiptJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r execution.Receipt
	if err := json.Unmarshal(receiptJSON, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (s *Store) RecentCounterparties(ctx context.Context, chainID core.ChainID, owner core.Address) ([]core.Address, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT payment FROM ledger WHERE chain_id = ? ORDER BY rowid DESC LIMIT 100
	`, uint64(chainID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Address
	for rows.Next() {
		var payment chain.Payment
		if err := scanExecutionJSON(rows, &payment); err != nil {
			return nil, err
		}
		if payment.From == owner {
			out = append(out, payment.To)
		}
	}
	return out, rows.Err()
}

// HistoryPayment is one payment a wallet sent, as memory recall reads it: the payment, the
// state of its latest receipt and when the user confirmed it.
type HistoryPayment struct {
	TxHash      [32]byte
	Payment     chain.Payment
	Status      string
	ConfirmedMs int64
}

// PaymentHistory returns the payments that sender broadcast on chainID and confirmed at or
// after sinceMs, newest first, one per review member. A payment counts only once tracking
// has stored a receipt for it, so a review the wallet rejected or never sent is not
// history. The chain, wallet and time filters run in the query; it reads at most
// maxReviews reviews.
func (s *Store) PaymentHistory(ctx context.Context, chainID core.ChainID, sender core.Address, sinceMs int64, maxReviews int) ([]HistoryPayment, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT v.snapshot, c.confirmed_at_ms,
			(SELECT r.snapshot FROM receipts r WHERE r.review_id = d.review_id ORDER BY r.rowid DESC LIMIT 1)
		FROM dispatches d
		JOIN confirmations c ON c.review_id = d.review_id
		JOIN reviews v ON v.id = d.review_id
		WHERE d.chain_id = ? AND d.sender = ? AND c.confirmed_at_ms >= ?
			AND EXISTS (SELECT 1 FROM receipts r WHERE r.review_id = d.review_id)
		ORDER BY c.confirmed_at_ms DESC, d.rowid DESC
		LIMIT ?
	`, uint64(chainID), sender[:], sinceMs, maxReviews)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HistoryPayment
	for rows.Next() {
		var reviewJSON, receiptJSON []byte
		var confirmed int64
		if err := rows.Scan(&reviewJSON, &confirmed, &receiptJSON); err != nil {
			return nil, err
		}
		var review execution.Review
		if err := json.Unmarshal(reviewJSON, &review); err != nil {
			return nil, err
		}
		status := ""
		var hash [32]byte
		if len(receiptJSON) > 0 {
			var receipt execution.Receipt
			if err := json.Unmarshal(receiptJSON, &receipt); err != nil {
				return nil, err
			}
			status = string(receipt.Observation.Status)
			hash = receipt.Observation.TxHash
		}
		for _, m := range review.Members {
			out = append(out, HistoryPayment{Payment: m.Record.Payment, Status: status, ConfirmedMs: confirmed, TxHash: hash})
		}
	}
	return out, rows.Err()
}
