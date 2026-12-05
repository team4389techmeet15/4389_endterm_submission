package app

import (
	"accesslayer/internal/core"
	"accesslayer/internal/lp"
	"testing"
)

func TestCollectReviewDistinguishesZeroFees(t *testing.T) {
	req := LPActionRequest{Action: "collect", TokenID: "123"}
	result := make([]byte, 64)
	_, err := lpReview(req, lp.Action{}, result, core.Address{}, nil)
	if e, ok := err.(*APIError); !ok || e.Code != "nothing_to_collect" {
		t.Fatalf("zero fees: %v", err)
	}
	if _, err := lpReview(req, lp.Action{}, result[:32], core.Address{}, nil); err == nil {
		t.Fatal("accepted truncated result")
	} else if _, ok := err.(*APIError); ok {
		t.Fatal("reported truncated result as zero fees")
	}
	result[63] = 1
	if _, err := lpReview(req, lp.Action{}, result, core.Address{}, nil); err != nil {
		t.Fatal(err)
	}
}
