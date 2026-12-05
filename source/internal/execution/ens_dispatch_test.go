package execution_test

import (
	"testing"

	"accesslayer/internal/execution"
)

func TestMemberNameIsInTheRiskHash(t *testing.T) {
	m := lifeMember(t, "pay-1", lifePayee, 5)
	plain := execution.Review{ID: "r", Members: []execution.Member{m}}
	m.ENSName = "alice.eth"
	if named := (execution.Review{ID: "r", Members: []execution.Member{m}}); named.RiskHash() == plain.RiskHash() {
		t.Fatal("the name the user saw is not in the risk hash")
	}
}
