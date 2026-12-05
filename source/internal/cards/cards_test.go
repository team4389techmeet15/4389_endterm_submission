package cards

import (
	"strings"
	"testing"
)

func TestSampleParsesAndTotals(t *testing.T) {
	st, err := Parse(Sample("2026-11-30"))
	if err != nil {
		t.Fatalf("Parse(Sample): %v", err)
	}
	if len(st.Rows) != 5 || st.From != "2026-11-30" || st.To != "2026-11-30" || len(st.Digest) != 64 {
		t.Fatalf("statement = %+v", st)
	}
	got := Totals(st.Rows)
	want := []Total{{Currency: "EUR", Purchases: 1230}, {Currency: "USD", Purchases: 2550, Refunds: 525, Holds: 800}}
	if len(got) != len(want) {
		t.Fatalf("totals = %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("total %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	// A byte-order mark is ignored; the digest is of the raw input.
	bom, err := Parse("\ufeff" + Sample("2026-11-30"))
	if err != nil || bom.Digest == st.Digest {
		t.Fatalf("BOM statement = %+v, %v", bom, err)
	}
}

func TestParseDateRange(t *testing.T) {
	raw := Header + "\nsample-1,2026-11-03,purchase,USD,1.00\nsample-2,2026-10-01,refund,GBP,2\nsample-3,2026-12-01,reversal,INR,0.5\n"
	st, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if st.From != "2026-10-01" || st.To != "2026-12-01" {
		t.Fatalf("range = %s..%s", st.From, st.To)
	}
	if st.Rows[2].Minor != 50 || st.Rows[1].Minor != 200 {
		t.Fatalf("minor units = %+v", st.Rows)
	}
}

func TestParseRefusesBadInput(t *testing.T) {
	row := func(r string) string { return Header + "\n" + r + "\n" }
	for name, raw := range map[string]string{
		"empty":             "",
		"wrong header":      "id,date,kind,currency,amount\nsample-1,2026-11-30,purchase,USD,1.00\n",
		"card number field": "card_number,date,kind,currency,amount\n4111111111111111,2026-11-30,purchase,USD,1.00\n",
		"no rows":           Header + "\n",
		"bad id":            row("sample-0,2026-11-30,purchase,USD,1.00"),
		"name as id":        row("alice,2026-11-30,purchase,USD,1.00"),
		"repeated id":       Header + "\nsample-1,2026-11-30,purchase,USD,1.00\nsample-1,2026-11-30,purchase,USD,2.00\n",
		"bad date":          row("sample-1,2026-13-01,purchase,USD,1.00"),
		"short date":        row("sample-1,2026-1-01,purchase,USD,1.00"),
		"unknown kind":      row("sample-1,2026-11-30,transfer,USD,1.00"),
		"unknown currency":  row("sample-1,2026-11-30,purchase,JPY,100"),
		"three decimals":    row("sample-1,2026-11-30,purchase,USD,1.005"),
		"negative":          row("sample-1,2026-11-30,purchase,USD,-1.00"),
		"leading zero":      row("sample-1,2026-11-30,purchase,USD,01.00"),
		"zero amount":       row("sample-1,2026-11-30,purchase,USD,0.00"),
		"too large amount":  row("sample-1,2026-11-30,purchase,USD,123456789.00"),
		"extra field":       row("sample-1,2026-11-30,purchase,USD,1.00,4111111111111111"),
		"too large file":    Header + "\n" + strings.Repeat("x", MaxCSVBytes),
	} {
		if st, err := Parse(raw); err == nil {
			t.Errorf("%s: parsed %+v", name, st)
		}
	}
}

func TestParseMinor(t *testing.T) {
	for in, want := range map[string]int64{"0": 0, "1": 100, "1.5": 150, "1.05": 105, "25.50": 2550, "99999999.99": 9999999999} {
		if got, ok := ParseMinor(in); !ok || got != want {
			t.Errorf("ParseMinor(%q) = %d, %v; want %d", in, got, ok, want)
		}
	}
	for _, in := range []string{"", ".5", "1.", "1.234", "-1", "+1", "1e3", "100000000", " 1", "1,00"} {
		if _, ok := ParseMinor(in); ok {
			t.Errorf("ParseMinor(%q) accepted", in)
		}
	}
}

func TestFormat(t *testing.T) {
	for in, want := range map[int64]string{0: "0.00", 5: "0.05", 150: "1.50", 2550: "25.50", -105: "-1.05"} {
		if got := Format(in); got != want {
			t.Errorf("Format(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestTotalsSkipDeclinesAndReversals(t *testing.T) {
	got := Totals([]Activity{{Kind: "decline", Currency: "USD", Minor: 100}, {Kind: "reversal", Currency: "EUR", Minor: 5}})
	if len(got) != 0 {
		t.Fatalf("totals = %+v, want none", got)
	}
	if got := Totals(nil); got == nil || len(got) != 0 {
		t.Fatalf("Totals(nil) = %#v, want an empty list", got)
	}
}

func TestNicknamesAndProviders(t *testing.T) {
	for name, want := range map[string]bool{
		"Travel card": true, "Groceries": true, "A": true,
		"": false, "1st card": false, "My password": false, "Secret stash": false, "seed phrase card": false,
		"card #2": false, strings.Repeat("a", 31): false,
	} {
		if got := ValidNickname(name); got != want {
			t.Errorf("ValidNickname(%q) = %v, want %v", name, got, want)
		}
	}
	ps := Providers()
	if len(ps) != 3 {
		t.Fatalf("providers = %+v", ps)
	}
	ps[0].Name = "changed"
	if p, ok := FindProvider("sample_a"); !ok || p.Name != "Sample Card A" {
		t.Fatalf("Providers returned the shared list: %+v", p)
	}
	if _, ok := FindProvider("visa"); ok {
		t.Fatal("found an unknown provider")
	}
}
