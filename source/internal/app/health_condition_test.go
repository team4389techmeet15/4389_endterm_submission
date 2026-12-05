package app

import (
	"errors"
	"math/big"
	"testing"

	"accesslayer/internal/turn"
)

// The health factor condition holds or not per operator; without debt only above holds.
func TestHealthCondition(t *testing.T) {
	hf := func(v string) *big.Int { n, _ := decimalToBase(v, 18); return n }
	for _, c := range []struct {
		op, limit string
		factor    *big.Int
		ok        bool
	}{
		{"gt", "1.13", hf("1.2"), true}, {"gt", "1.13", hf("1.1"), false},
		{"lt", "1.5", hf("1.4"), true}, {"gte", "1.5", hf("1.5"), true},
		{"gt", "1.5", nil, true}, {"lt", "1.5", nil, false},
	} {
		cond, err := parseHealthCond(c.op, c.limit)
		if err != nil {
			t.Fatal(err)
		}
		err = checkHealthCond(cond, "Aave", c.factor)
		var re turn.RecoverableError
		if (err == nil) != c.ok || (err != nil && (!errors.As(err, &re) || re.Code != "condition_not_met")) {
			t.Fatalf("%+v: err %v", c, err)
		}
	}
	if c, err := parseHealthCond("", ""); c != nil || err != nil {
		t.Fatal("no condition must mean no check")
	}
	if _, err := parseHealthCond("eq", "1.5"); err == nil {
		t.Fatal("an unknown operator was accepted")
	}
}

// An Aave draft's card states its condition, or that it has none; other drafts state nothing.
func TestCallDraftConditionText(t *testing.T) {
	plain := &callDraft{Action: "aave_borrow"}
	if got := plain.conditionText(); got != "No health factor condition." {
		t.Fatalf("no condition: %q", got)
	}
	guarded := &callDraft{Action: "aave_borrow", Health: &healthCond{Op: "gt", Limit: "1.13", Seen: "1.40"}}
	if got := guarded.conditionText(); got != "Only if your health factor is above 1.13: it was 1.40 when drafted, and approval checks it again." {
		t.Fatalf("condition: %q", got)
	}
	if got := (&callDraft{Action: "weth_wrap"}).conditionText(); got != "" {
		t.Fatalf("a non-lending draft: %q", got)
	}
}

// morpho_action follows the draft rules: refused after page text and counted as the turn's draft.
func TestMorphoActionTakesTheDraftRules(t *testing.T) {
	s := &toolScope{api: newTestHarness(t).api}
	for _, tool := range s.defiTools(true, true) {
		if tt, ok := tool.(turnTool); ok && tt.name == "morpho_action" {
			if tt.spec != draftSpec || !tt.savesDraft {
				t.Fatalf("morpho_action spec %+v savesDraft %v", tt.spec, tt.savesDraft)
			}
			return
		}
	}
	t.Fatal("no morpho_action tool")
}
