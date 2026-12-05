package calc

import (
	"errors"
	"math/big"
	"strings"
	"testing"
	"unicode/utf8"
)

func testHooks(ops map[string]Operand, onCompare func(string, []string) error) Hooks {
	decs := map[string]uint8{"ETH": 18, "USDC": 6, "WBTC": 8}
	return Hooks{
		Resolve: func(raw string) (Operand, error) {
			if op, ok := ops[raw]; ok {
				return op, nil
			}
			if _, ok := ParseBaseUnits(raw, 18); ok {
				return Operand{Digits: raw}, nil
			}
			return Operand{}, fail("amount_unknown", "Unknown amount.")
		},
		Decimals: func(asset string) (uint8, bool) {
			d, ok := decs[asset]
			return d, ok
		},
		ChargeCompare: onCompare,
	}
}

func usdc(raw string, handle, label string, sensitive bool) Operand {
	b, _ := ParseBaseUnits(raw, 6)
	return Operand{Asset: "USDC", Decimals: 6, Base: b, Handle: handle, Label: label, Sensitive: sensitive}
}

func eth(raw string, handle, label string, sensitive bool) Operand {
	b, _ := ParseBaseUnits(raw, 18)
	return Operand{Asset: "ETH", Decimals: 18, Base: b, Handle: handle, Label: label, Sensitive: sensitive}
}

func TestEvaluateArithmeticAndRatio(t *testing.T) {
	ops := map[string]Operand{
		"[AMT_1]": usdc("81.5", "[AMT_1]", "81.5 USDC balance", true),
		"[AMT_2]": usdc("10", "[AMT_2]", "", false),
		"[AMT_3]": eth("2", "[AMT_3]", "2 ETH balance", true),
	}
	req := Request{Steps: []Step{
		{ID: "half", Scale: &ScaleStep{Of: "[AMT_1]", By: "0.5"}},
		{ID: "third", Divide: &DivideStep{Of: "[AMT_1]", By: "3"}},
		{ID: "r", Divide: &DivideStep{Of: "[AMT_2]", By: "[AMT_1]"}},
		{ID: "prop", Scale: &ScaleStep{Of: "[AMT_3]", By: "r"}},
		{ID: "total", Sum: &SumStep{Of: []string{"half", "[AMT_2]"}}},
	}}
	res, err := Evaluate(req, testHooks(ops, nil))
	if err != nil {
		t.Fatalf("Evaluate = %v", err)
	}
	if len(res) != 5 {
		t.Fatalf("len(res) = %d", len(res))
	}
	if got := FormatBase(res[0].Amount, 6); got != "40.75" {
		t.Fatalf("half = %s, want 40.75", got)
	}
	// 81.5 / 3 = 27.166666 (rounded down at 6 decimals)
	if got := FormatBase(res[1].Amount, 6); got != "27.166666" {
		t.Fatalf("third = %s, want 27.166666", got)
	}
	if res[2].Kind != KindRatio {
		t.Fatalf("r kind = %d, want KindRatio", res[2].Kind)
	}
	// 2 ETH * (10 / 81.5) = 0.245398773006134969 ETH
	if got := FormatBase(res[3].Amount, 18); got != "0.245398773006134969" {
		t.Fatalf("prop = %s", got)
	}
	if got := FormatBase(res[4].Amount, 6); got != "50.75" {
		t.Fatalf("total = %s, want 50.75", got)
	}
	if !strings.Contains(res[0].Expr, "0.5 × 81.5 USDC balance") {
		t.Fatalf("expr = %q", res[0].Expr)
	}
}

func TestEvaluateConstantShapeZeroPreventsErrorSideChannels(t *testing.T) {
	ops := map[string]Operand{
		"[AMT_1]": usdc("10", "[AMT_1]", "", true),
		"[AMT_2]": usdc("25", "[AMT_2]", "", false),
	}
	// 1) Subtract below zero -> hidden 0 (no error)
	// 2) Ratio over that 0 -> hidden 0/1 (no divide_by_zero error)
	// 3) Choose with no matching case -> KindNone; using it in sum -> hidden 0
	req := Request{Steps: []Step{
		{ID: "under", Subtract: &SubtractStep{From: "[AMT_1]", Minus: "[AMT_2]"}},
		{ID: "divz", Divide: &DivideStep{Of: "[AMT_2]", By: "under"}},
		{ID: "scaled", Scale: &ScaleStep{Of: "[AMT_2]", By: "divz"}},
		{ID: "cmp", Compare: &CompareStep{LHS: "[AMT_1]", Op: "gt", RHS: "[AMT_2]"}},
		{ID: "pick", Choose: &ChooseStep{Cases: []ChooseCase{{When: "cmp", Then: "[AMT_2]"}}, Else: "none"}},
		{ID: "after", Sum: &SumStep{Of: []string{"pick", "[AMT_2]"}}},
	}}
	compares := 0
	res, err := Evaluate(req, testHooks(ops, func(id string, inputs []string) error {
		compares++
		return nil
	}))
	if err != nil {
		t.Fatalf("Evaluate failed on constant-shape ops: %v", err)
	}
	if compares != 1 {
		t.Fatalf("compares = %d, want 1", compares)
	}
	if res[0].Amount.Sign() != 0 {
		t.Fatalf("underflow = %s, want 0", res[0].Amount)
	}
	if res[1].Kind != KindRatio || res[2].Amount.Sign() != 0 {
		t.Fatalf("zero ratio scaled = %+v / %+v", res[1], res[2])
	}
	if res[3].Kind != KindBool || res[3].Bool {
		t.Fatalf("cmp = %+v, want false", res[3])
	}
	if res[4].Kind != KindNone {
		t.Fatalf("pick = %+v, want KindNone", res[4])
	}
	if got := FormatBase(res[5].Amount, 6); got != "25" {
		t.Fatalf("sum with none = %s, want 25", got)
	}
}

func TestEvaluateBlocksExponentialDAGBlowup(t *testing.T) {
	ops := map[string]Operand{
		"[AMT_1]": usdc("1", "[AMT_1]", "", true),
	}
	steps := []Step{
		{ID: "s1", Sum: &SumStep{Of: []string{"[AMT_1]", "[AMT_1]", "[AMT_1]", "[AMT_1]", "[AMT_1]", "[AMT_1]", "[AMT_1]", "[AMT_1]"}}},
		{ID: "s2", Sum: &SumStep{Of: []string{"s1", "s1", "s1", "s1", "s1", "s1", "s1", "s1"}}},
		{ID: "s3", Sum: &SumStep{Of: []string{"s2", "s2", "s2", "s2", "s2", "s2", "s2", "s2"}}},
	}
	_, err := Evaluate(Request{Steps: steps}, testHooks(ops, nil))
	var ce *Error
	if !errors.As(err, &ce) || ce.Code != "plan_too_large" {
		t.Fatalf("err = %v, want plan_too_large", err)
	}
}

func TestEvaluateRejectsAssetMismatchAndEnforcesCompareHook(t *testing.T) {
	ops := map[string]Operand{
		"[AMT_1]": usdc("10", "[AMT_1]", "", true),
		"[AMT_2]": eth("1", "[AMT_2]", "", false),
	}
	_, err := Evaluate(Request{Steps: []Step{
		{ID: "bad", Sum: &SumStep{Of: []string{"[AMT_1]", "[AMT_2]"}}},
	}}, testHooks(ops, nil))
	var ce *Error
	if !errors.As(err, &ce) || ce.Code != "asset_mismatch" {
		t.Fatalf("err = %v, want asset_mismatch", err)
	}

	limitErr := fail("probe_limit", "limit")
	_, err = Evaluate(Request{Steps: []Step{
		{ID: "c1", Compare: &CompareStep{LHS: "[AMT_1]", Op: "gt", RHS: "5"}},
	}}, testHooks(ops, func(string, []string) error { return limitErr }))
	if !errors.As(err, &ce) || ce.Code != "probe_limit" {
		t.Fatalf("err = %v, want probe_limit", err)
	}
}

func TestParseAndFormatBase(t *testing.T) {
	b, ok := ParseBaseUnits("1,234.50", 6)
	if !ok || b.Cmp(big.NewInt(1_234_500_000)) != 0 {
		t.Fatalf("ParseBaseUnits = %v, %v", b, ok)
	}
	if got := FormatBase(b, 6); got != "1234.5" {
		t.Fatalf("FormatBase = %q", got)
	}
	if _, ok := ParseBaseUnits("1.0000001", 6); ok {
		t.Fatal("expected precision overflow to fail")
	}
}

// VHA-047: truncateDesc never splits multi-byte UTF-8 operators ('×', '÷') at the cut index.
func TestTruncateDescPreservesValidUTF8(t *testing.T) {
	// Place 2-byte UTF-8 '×' (0xc3 0x97) and '÷' (0xc3 0xb7) straddling max-3 = 197.
	for _, op := range []string{"×", "÷"} {
		s := strings.Repeat("a", 196) + op + " trailing expression text"
		got := truncateDesc(s, 200)
		if !utf8.ValidString(got) {
			t.Fatalf("truncateDesc(%q, 200) produced invalid UTF-8: %q", op, got)
		}
		if len(got) > 200 || !strings.HasSuffix(got, "...") {
			t.Fatalf("truncateDesc(%q, 200) = %q (len %d)", op, got, len(got))
		}
		if strings.Contains(got, op) {
			t.Fatalf("truncateDesc(%q, 200) should have backed up before %q: %q", op, op, got)
		}
	}
	// Also cover max <= 3 with a leading multi-byte rune.
	for _, m := range []int{1, 2, 3} {
		got := truncateDesc("×÷abc", m)
		if !utf8.ValidString(got) || len(got) > m {
			t.Fatalf("truncateDesc(max=%d) = %q (valid=%t, len=%d)", m, got, utf8.ValidString(got), len(got))
		}
	}
}
