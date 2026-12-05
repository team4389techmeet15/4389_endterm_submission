package app

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"testing"

	"accesslayer/internal/chain/query"
	"accesslayer/internal/core"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/thread"
)

// Two equal chain amounts get two handles, so a hosted model cannot tell that they are equal.
func TestEqualChainAmountsGetDifferentHandles(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	coord, text, err := h.api.screenUserTurn(ctx, newConversation(t, h), 1, "Show my recent activity", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	scope := toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeHostedStrict, coord, 1), screened: text, seq: 1}
	one := core.UnitsFromUint64(1_000_000_000_000_000_000)
	result := query.Result{Transactions: []query.Transaction{
		{Hash: fmt.Sprintf("0x%x", sha256.Sum256([]byte("first"))), From: core.Address{0x32}, To: aliceAddr, Asset: "ETH", Units: one, Decimals: 18, Status: "confirmed"},
		{Hash: fmt.Sprintf("0x%x", sha256.Sum256([]byte("second"))), From: core.Address{0x32}, To: aliceAddr, Asset: "ETH", Units: one, Decimals: 18, Status: "confirmed"},
	}}
	got, err := scope.screenChainResult(ctx, query.Request{Kind: query.KindActivity}, result)
	if err != nil {
		t.Fatal(err)
	}
	var out struct{ Transactions []string }
	if err := json.Unmarshal(got, &out); err != nil || len(out.Transactions) != 2 {
		t.Fatalf("result = %s, %v", got, err)
	}
	amount := regexp.MustCompile(`\[AMT_[1-9][0-9]*\]`)
	first, second := amount.FindString(out.Transactions[0]), amount.FindString(out.Transactions[1])
	if first == "" || second == "" || first == second {
		t.Fatalf("equal amounts show %q and %q: %s", first, second, got)
	}
	for _, handle := range []string{first, second} {
		ref, ok := coord.LookupExternalHandle(handle)
		if !ok {
			t.Fatalf("%s is not an external handle", handle)
		}
		if entry, err := coord.ResolveExternal(ref); err != nil || entry.CanonicalValue != "1 ETH" {
			t.Fatalf("%s holds %+v, %v, want 1 ETH", handle, entry, err)
		}
	}
}

// Go compares a balance with a typed amount in base units, and reports nothing for digits
// that the intent analyzer reads in two ways.
func TestTypedAmountCoverageInBaseUnits(t *testing.T) {
	usdc := big.NewInt(250_120_000) // 250.12 USDC
	for _, tc := range []struct {
		digits     string
		enough, ok bool
	}{
		{"5", true, true},
		{"300", false, true},
		{"250.12", true, true},
		{"250.120001", false, true},
		{"250.1199999", true, true},
		{"0", true, true},
		{"1,000.50", false, true},
		{"1,000,000", false, true},
		{"1,000", false, false},
		{"1.250", false, false},
		{"", false, false},
		{"5e2", false, false},
	} {
		if enough, ok := coversTypedAmount(usdc, 6, tc.digits); enough != tc.enough || ok != tc.ok {
			t.Errorf("250.12 USDC covers %q = %t, %t; want %t, %t", tc.digits, enough, ok, tc.enough, tc.ok)
		}
	}
	if enough, ok := coversTypedAmount(big.NewInt(1_000_500_000), 6, "1,000.50"); !enough || !ok {
		t.Errorf("1000.5 USDC covers 1,000.50 = %t, %t", enough, ok)
	}
}

// A hosted model sees a typed amount as a reference and a balance rounded to one digit, so it
// cannot compare them. Go says whether the balance covers the amount.
func TestHostedBalanceSaysEnoughInGo(t *testing.T) {
	for _, tc := range []struct {
		hosted bool
		digits string
		enough string
	}{
		{true, "5", "true"},
		{true, "300", "false"},
		{false, "5", ""},
	} {
		ctx := t.Context()
		h := newTestHarness(t)
		assets, err := allowedAssets()
		if err != nil {
			t.Fatal(err)
		}
		find := func(s string) []screen.TypedAmount { return screen.TypedAmounts(s, assets) }
		coord, res, err := h.api.screenUserTurnWith(ctx, newConversation(t, h), 1, "Send "+tc.digits+" USDC to "+aliceAddr.Checksum()+" if my USDC balance covers it", nil, nil, false, userScreen{mode: thread.ModeHostedStrict, typedAmounts: find})
		if err != nil {
			t.Fatal(err)
		}
		exact := coord.ExactText(res.Text)
		scope := toolScope{api: h.api, privacy: coord, out: newResultBuilder(testMode(tc.hosted), coord, 1), screened: exact, seq: 1,
			typedAmounts: typedAmountsIn(coord, res.Text, exact, assets)}
		if len(scope.typedAmounts) != 1 || scope.typedAmounts[0].Asset != "USDC" || scope.typedAmounts[0].Digits != tc.digits {
			t.Fatalf("%q: typed amounts = %+v", res.Text, scope.typedAmounts)
		}
		result := query.Result{Balances: []query.Balance{
			{Asset: "ETH", Units: core.UnitsFromUint64(2_000_000_000_000_000_000), Decimals: 18},
			{Asset: "USDC", Units: core.UnitsFromUint64(250_120_000), Decimals: 6},
		}}
		got, err := scope.screenChainResult(ctx, query.Request{Kind: query.KindBalance}, result)
		if err != nil {
			t.Fatal(err)
		}
		want := `"enough":{"` + scope.typedAmounts[0].Handle + ` USDC":` + tc.enough + `}`
		if tc.enough == "" {
			if strings.Contains(string(got), "enough") {
				t.Errorf("local result says enough: %s", got)
			}
		} else if !strings.Contains(string(got), want) {
			t.Errorf("hosted %s USDC: %s, want %s", tc.digits, got, want)
		}
	}
}
