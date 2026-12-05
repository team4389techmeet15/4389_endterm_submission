package docfields

import (
	"strings"
	"testing"
)

var tokens = []string{"ETH", "WETH", "USDC", "USDT", "DAI", "WBTC"}

func one(text string) Line { return Line{Text: text, X: 60, Y: 100, Width: 400, Height: 12} }

func find(fs []Field, k Kind) []Field {
	var out []Field
	for _, f := range fs {
		if f.Kind == k {
			out = append(out, f)
		}
	}
	return out
}

func TestAddressesAndHashes(t *testing.T) {
	const lower = "0x5aaeb6053f3e94c9b9a09f33669435e7ef1beaed"
	cases := []struct {
		text, kind, value, problem string
	}{
		{"0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed", "address", lower, ""},
		{"5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed", "address", lower, ""},
		{"see 0x5aaeb6053f3e94c9b9a09f33669435e7ef1beaed.", "address", lower, ""},
		// Case is not checked: any mix of upper and lower hex digits is the same address.
		{"0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAEd", "address", lower, ""},
		{"Ox5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed", "address", "", "not hex digits"},
		{"0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAe", "address", "", "40 hex digits"},
		{"0x5aAeb6053F3E94C9b9A09\u00a333669435E7Ef1BeAed", "address", "", "not hex digits"},
		{"88df016429689c079f3b2f6ad39fa052532c56795b733da78a91ebe6a713944b", "tx_hash", "0x88df016429689c079f3b2f6ad39fa052532c56795b733da78a91ebe6a713944b", ""},
		{"0x88df016429689c079f3b2f6ad39fa052532c56795b733da78a9lebe6a713944b", "tx_hash", "", "not hex digits"},
	}
	for _, c := range cases {
		got := Extract([]Line{one(c.text)}, tokens)
		if len(got) != 1 || string(got[0].Kind) != c.kind || got[0].Value != c.value || (c.problem == "") != got[0].Valid() || !strings.Contains(got[0].Problem, c.problem) {
			t.Errorf("%q: %+v, want %s %q problem %q", c.text, got, c.kind, c.value, c.problem)
		}
	}
	// A long word without digits is prose, not an address.
	if got := Extract([]Line{one("Supercalifragilisticexpialidociousnessandmore")}, tokens); len(got) != 0 {
		t.Errorf("prose: %+v", got)
	}
}

// Values are found by shape wherever they stand, in any kind of document.
func TestAnyDocument(t *testing.T) {
	lines := []Line{
		one("Strategy: accumulate ETH below 3,150.00 USDC, add 0.5 ETH per dip, stop at $2,800"),
		one("Vault 0x88e6A0c2dDD26FEEb64F039a2c41296FcB3f5640 on chain id 8453 since 2026-11-02"),
		one("Funded in 0x88df016429689c079f3b2f6ad39fa052532c56795b733da78a91ebe6a713944b by northline.eth"),
		one("Revenue grew 12% to 4.2M; the team (Alice) said nothing about 2026-02-30."),
	}
	fs := Extract(lines, tokens)
	amounts := find(fs, KindAmount)
	wantAmounts := []string{"3150.00 USDC", "0.5 ETH", "2800 $"}
	if len(amounts) != len(wantAmounts) {
		t.Fatalf("amounts: %+v", amounts)
	}
	for i, a := range amounts {
		if a.Value+" "+a.Token != wantAmounts[i] {
			t.Errorf("amount %d = %s %s, want %s", i, a.Value, a.Token, wantAmounts[i])
		}
	}
	if a := find(fs, KindAddress); len(a) != 1 || !a[0].Valid() {
		t.Errorf("address: %+v", a)
	}
	if h := find(fs, KindTxHash); len(h) != 1 || !h[0].Valid() {
		t.Errorf("tx hash: %+v", h)
	}
	if c := find(fs, KindChainID); len(c) != 1 || c[0].Value != "8453" {
		t.Errorf("chain id: %+v", c)
	}
	if e := find(fs, KindENS); len(e) != 1 || e[0].Value != "northline.eth" {
		t.Errorf("ens: %+v", e)
	}
	d := find(fs, KindDate)
	if len(d) != 2 || !d[0].Valid() || d[1].Valid() {
		t.Errorf("dates: %+v", d)
	}
}
