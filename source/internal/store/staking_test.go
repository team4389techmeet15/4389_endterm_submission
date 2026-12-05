package store

import "testing"

func TestStakingActionsLifecycle(t *testing.T) {
	s := openTradeStore(t)
	ctx := t.Context()
	if err := s.BeginStaking(ctx, "op1", "0xA", "submit", "10000000000000000"); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.UpdateStaking(ctx, "op1", "awaiting_wallet", "submitted", "0xabc"); !ok || err != nil {
		t.Fatalf("update: %v %v", ok, err)
	}
	// A stale transition does nothing.
	if ok, _ := s.UpdateStaking(ctx, "op1", "awaiting_wallet", "rejected", ""); ok {
		t.Error("stale update applied")
	}
	h, err := s.StakingHistory(ctx, "0xA")
	if err != nil || len(h) != 1 || h[0].Status != "submitted" || h[0].Hash != "0xabc" {
		t.Fatalf("history = %+v, %v", h, err)
	}
	for _, bad := range [][2]string{{"withdraw", "1"}, {"submit", "0"}, {"submit", "1.5"}} {
		if err := s.BeginStaking(ctx, "op_"+bad[0]+bad[1], "0xA", bad[0], bad[1]); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
}
