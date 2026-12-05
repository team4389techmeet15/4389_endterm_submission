package app

import (
	"encoding/json"
	"math/big"
	"testing"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
)

// The review shows each gas speed's fee at its block's base fee, and none without a base fee.
// The fees survive the JSON round trip that saves a review.
func TestReviewViewShowsEachGasSpeedFee(t *testing.T) {
	units := func(n int64) core.Units { u, _ := core.UnitsFromBigInt(big.NewInt(n)); return u }
	r := execution.Review{Quote: attempt.FeeQuote{GasLimit: 21000, MaxFee: units(30e9), PriorityFee: units(1e9)},
		Head: read.Head{Number: 9, BaseFeeWei: units(10e9), HasBaseFee: true}}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var saved execution.Review
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	got := toReviewView(saved).GasSpeedFeesWei
	want := map[execution.GasSpeed]string{"low": "220500000000000", "mid": "231000000000000", "high": "252000000000000"}
	if len(got) != 3 || got["low"] != want["low"] || got["mid"] != want["mid"] || got["high"] != want["high"] {
		t.Fatalf("GasSpeedFeesWei = %v, want %v", got, want)
	}
	saved.Head.HasBaseFee = false
	if got := toReviewView(saved).GasSpeedFeesWei; got != nil {
		t.Fatalf("without a base fee: %v", got)
	}
}
