package turn

import "testing"

func TestNormalizeRepeatResultFoldsMonotonicAmountHandles(t *testing.T) {
	r1 := `{"status":"ok","data":{"balance":"[AMT_1]","symbol":"USDC"}}`
	r2 := `{"status":"ok","data":{"balance":"[AMT_2]","symbol":"USDC"}}`
	r3 := `{"status":"ok","data":{"balance":"[AMT_42]","symbol":"ETH"}}`

	if normalizeRepeatResult(r1) != normalizeRepeatResult(r2) {
		t.Fatalf("expected identical normalized results for fresh AMT handles:\n%s\n%s", normalizeRepeatResult(r1), normalizeRepeatResult(r2))
	}
	if normalizeRepeatResult(r1) == normalizeRepeatResult(r3) {
		t.Fatal("expected different symbol results to remain distinct")
	}
}
