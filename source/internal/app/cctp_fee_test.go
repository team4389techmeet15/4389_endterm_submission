package app

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"accesslayer/internal/cctp"
	"accesslayer/internal/egress"
)

// The CCTP fee is read through irisFeeRead: the default sends the Iris request, and a test or
// the benchmark answers it instead. The fee is the fast tier's high forwarding fee plus the
// protocol fee in basis points, rounded up; any other answer is no fee.
func TestCCTPFeeReadsIrisThroughItsSeam(t *testing.T) {
	h := newTestHarness(t)
	if h.api.irisFeeRead == nil {
		t.Fatal("the default Iris read is not set")
	}
	var paths []string
	answer := func(status int, body string, err error) {
		h.api.irisFeeRead = func(_ context.Context, path string) (*egress.FetchResponse, error) {
			paths = append(paths, path)
			if err != nil {
				return nil, err
			}
			return &egress.FetchResponse{StatusCode: status, ContentType: "application/json", Body: []byte(body)}, nil
		}
	}
	answer(200, `[{"finalityThreshold":2000,"minimumFee":0,"forwardFee":{"low":1,"med":2,"high":3}},`+
		`{"finalityThreshold":1000,"minimumFee":1,"forwardFee":{"low":10000,"med":20000,"high":30000}}]`, nil)
	fee, err := h.api.cctpFee(t.Context(), cctp.BaseDomain, big.NewInt(10_000_000))
	if err != nil || fee.Cmp(big.NewInt(31_000)) != 0 {
		t.Fatalf("fee %v, %v; want 31000 (30000 forwarding and 1 bps of 10 USDC)", fee, err)
	}
	if len(paths) != 1 || paths[0] != "/v2/burn/USDC/fees/0/6?forward=true" {
		t.Fatalf("paths %q", paths)
	}
	for _, tc := range []struct {
		status int
		body   string
		err    error
	}{
		{503, `[]`, nil},
		{200, `{"error":"x"}`, nil},
		{200, `[]`, nil},
		{0, "", errors.New("offline")},
	} {
		answer(tc.status, tc.body, tc.err)
		if fee, err := h.api.cctpFee(t.Context(), cctp.BaseDomain, big.NewInt(10_000_000)); err == nil {
			t.Fatalf("answer %d %q gave fee %v", tc.status, tc.body, fee)
		}
	}
}
