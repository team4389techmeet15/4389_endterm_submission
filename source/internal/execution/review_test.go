package execution

import (
	"encoding/json"
	"math/big"
	"testing"

	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
)

func TestReviewDetailsInRiskHash(t *testing.T) {
	details := func(delta string) *sim.ReviewDetails {
		return &sim.ReviewDetails{BalanceDeltas: []sim.BalanceDelta{{Account: core.Address{0x11}, Asset: "ETH", Decimals: 18, Before: "10", After: "7", Delta: delta}}}
	}
	a := Review{ID: "review", Details: details("-3")}
	b := Review{ID: "review", Details: details("-4")}
	if a.RiskHash() == b.RiskHash() {
		t.Fatal("two reviews that differ in one simulated balance change share a risk hash")
	}
	if a.RiskHash() == (Review{ID: "review"}).RiskHash() {
		t.Fatal("a review without details shares the risk hash of one with details")
	}
	a.Details.Calls = []sim.DecodedCall{{Kind: "native_transfer", Target: core.Address{0x22}, Recipient: core.Address{0x22}, Amount: core.UnitsFromUint64(3)}}
	data, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	var stored Review
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.RiskHash() != a.RiskHash() {
		t.Fatal("the risk hash of a stored review differs from the reviewed one")
	}
}

// A batch with two approvals before one spend never runs as a sequence (Proposal DA-113).
func TestApprovalRunFindsTwoApprovalsInARow(t *testing.T) {
	one, _ := core.UnitsFromBigInt(big.NewInt(1))
	approve := &decode.DefiCall{Kind: decode.KindERC20Approve, Amount: one}
	revoke := &decode.DefiCall{Kind: decode.KindERC20Approve}
	mint := &decode.DefiCall{Kind: decode.KindV3Mint}
	if !approvalRun([]CallReview{{Decoded: approve}, {Decoded: approve}, {Decoded: mint}, {Decoded: revoke}, {Decoded: revoke}}) {
		t.Fatal("two approvals before a mint were not found")
	}
	if approvalRun([]CallReview{{Decoded: approve}, {Decoded: mint}, {Decoded: revoke}}) {
		t.Fatal("one approval and its revoke were taken for two approvals")
	}
}
