package app

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"testing"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/observe"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/record"
	"accesslayer/internal/store"
)

// seedPaidPayment stores one payment that wallet sent on chainID, as payment history reads
// it: a review with one member, its confirmation at confirmed, an inactive dispatch and a
// succeeded receipt. The dispatch is closed, so no tracker watches it.
func seedPaidPayment(t *testing.T, h *testHarness, id string, chainID core.ChainID, wallet, to core.Address, asset string, units uint64, decimals uint8, confirmed time.Time) {
	t.Helper()
	ctx := t.Context()
	p := chain.Payment{ChainID: chainID, From: wallet, To: to, Asset: asset, Amount: core.UnitsFromUint64(units), Decimals: decimals}
	rec := record.Snapshot{Identity: record.Identity{ID: id}, Payment: p}
	review, err := json.Marshal(execution.Review{ID: id, Members: []execution.Member{{Record: rec}}})
	if err != nil {
		t.Fatal(err)
	}
	recJSON, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte(id))
	receipt, err := json.Marshal(execution.Receipt{ChainID: chainID, Observation: observe.Observation{Status: observe.Succeeded, TxHash: hash}})
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 8)
	binary.BigEndian.PutUint64(nonce, uint64(confirmed.UnixNano()))
	db := store.ExecutionDB(h.store)
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO reviews (id, snapshot) VALUES (?, ?)`, []any{id, review}},
		{`INSERT INTO records (id, review_id, snapshot) VALUES (?, ?, ?)`, []any{id, id, recJSON}},
		{`INSERT INTO confirmations (review_id, risk_hash, confirmed_at_ms) VALUES (?, ?, ?)`, []any{id, hash[:], confirmed.UnixMilli()}},
		{`INSERT INTO dispatches (review_id, chain_id, sender, nonce, version, active, snapshot) VALUES (?, ?, ?, ?, 1, 0, ?)`,
			[]any{id, uint64(chainID), wallet[:], nonce, []byte("{}")}},
		{`INSERT INTO receipts (chain_id, tx_hash, record_id, review_id, snapshot) VALUES (?, ?, ?, ?, ?)`,
			[]any{uint64(chainID), hash[:], id, id, receipt}},
	} {
		if _, err := db.ExecContext(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed payment %s: %v", id, err)
		}
	}
}
