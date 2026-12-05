package executionstore

import (
	"encoding/json"
	"testing"
	"time"

	"accesslayer/internal/chain/observe"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
)

// PaymentHistory lists only the sender's broadcast payments on the chain asked for, newest
// confirmation first, within the time window. A dispatch without a receipt is not history.
func TestPaymentHistoryFiltersBySenderChainAndTime(t *testing.T) {
	ctx := t.Context()
	s, err := openTestStore(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	base := time.Now().UTC().Add(-time.Hour)
	for i, id := range []string{"older", "newer", "unsent"} {
		now := base.Add(time.Duration(i) * time.Minute)
		d := executionDispatchFixture(t, s, id, now)
		// One active dispatch per sender and nonce.
		d.Review.Nonce = uint64(i)
		if err := s.SaveExecutionReview(ctx, d.Review); err != nil {
			t.Fatal(err)
		}
		if err := s.ConfirmExecutionReview(ctx, d.Review.ID, d.Review.RiskHash(), now); err != nil {
			t.Fatal(err)
		}
		if err := s.BeginExecution(ctx, d, now); err != nil {
			t.Fatal(err)
		}
		if id == "unsent" {
			// The wallet rejected it, or it was never broadcast: tracking stored no receipt.
			continue
		}
		receipt := execution.Receipt{ChainID: core.Anvil, Observation: observe.Observation{Status: observe.Succeeded, TxHash: [32]byte{byte(i + 1)}}}
		data, err := json.Marshal(receipt)
		if err != nil {
			t.Fatal(err)
		}
		hash := receipt.Observation.TxHash
		if _, err := s.db.ExecContext(ctx, `INSERT INTO receipts(chain_id, tx_hash, record_id, review_id, snapshot) VALUES (?, ?, ?, ?, ?)`,
			uint64(core.Anvil), hash[:], id, id, data); err != nil {
			t.Fatal(err)
		}
	}
	sender := core.Address{0x12}
	got, err := s.PaymentHistory(ctx, core.Anvil, sender, 0, 10)
	if err != nil || len(got) != 2 {
		t.Fatalf("history = %+v, %v", got, err)
	}
	if got[0].ConfirmedMs < got[1].ConfirmedMs || got[0].Payment.To != (core.Address{0x34}) || got[0].Payment.Asset != "ETH" || got[0].Status != string(observe.Succeeded) {
		t.Fatalf("history order or fields = %+v", got)
	}
	if later, err := s.PaymentHistory(ctx, core.Anvil, sender, base.Add(30*time.Second).UnixMilli(), 10); err != nil || len(later) != 1 {
		t.Fatalf("history since = %+v, %v", later, err)
	}
	if other, err := s.PaymentHistory(ctx, core.Anvil, core.Address{0x99}, 0, 10); err != nil || len(other) != 0 {
		t.Fatalf("another wallet's history = %+v, %v", other, err)
	}
	if sepolia, err := s.PaymentHistory(ctx, core.Sepolia, sender, 0, 10); err != nil || len(sepolia) != 0 {
		t.Fatalf("another network's history = %+v, %v", sepolia, err)
	}
	if one, err := s.PaymentHistory(ctx, core.Anvil, sender, 0, 1); err != nil || len(one) != 1 {
		t.Fatalf("limited history = %+v, %v", one, err)
	}
}
