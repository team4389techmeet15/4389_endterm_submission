package paylink

import (
	"errors"
	"math/big"
	"slices"
	"strings"
	"testing"

	"accesslayer/internal/core"
)

func mustAddress(t *testing.T, raw string) core.Address {
	t.Helper()
	a, err := core.ParseAddress(raw)
	if err != nil {
		t.Fatalf("address %s: %v", raw, err)
	}
	return a
}

func TestParseERC681Examples(t *testing.T) {
	// The two examples of https://eips.ethereum.org/EIPS/eip-681 (checked 2026-11-27).
	// The first prints its address in mixed case that fails the EIP-55 checksum, so the
	// parser refuses it as printed and reads the same link with the address in lower case.
	if _, err := Parse("ethereum:0xfb6916095ca1df60bb79Ce92ce3ea74c37c5d359?value=2.014e18"); !errors.Is(err, ErrBadAddress) {
		t.Fatalf("mixed-case address with a bad checksum: err = %v, want ErrBadAddress", err)
	}
	value, err := Parse("ethereum:0xfb6916095ca1df60bb79ce92ce3ea74c37c5d359?value=2.014e18")
	if err != nil {
		t.Fatal(err)
	}
	wantWei, _ := new(big.Int).SetString("2014000000000000000", 10)
	if value.Target != "0xfb6916095ca1df60bb79ce92ce3ea74c37c5d359" || value.Function != "" || value.HasChain ||
		value.To != mustAddress(t, "0xfb6916095ca1df60bb79ce92ce3ea74c37c5d359") || !value.Token.IsZero() ||
		value.Amount.Cmp(wantWei) != 0 || value.ENS != "" || len(value.IgnoredFields) != 0 {
		t.Fatalf("value transfer = %+v", value)
	}

	token, err := Parse("ethereum:0x89205a3a3b2a69de6dbf7f01ed13b2108b2c43e7/transfer?address=0x8e23ee67d1332ad560396262c48ffbb01f93d052&uint256=1")
	if err != nil {
		t.Fatal(err)
	}
	if token.Function != "transfer" || token.Token != mustAddress(t, "0x89205a3a3b2a69de6dbf7f01ed13b2108b2c43e7") ||
		token.To != mustAddress(t, "0x8e23ee67d1332ad560396262c48ffbb01f93d052") || token.Amount.Cmp(big.NewInt(1)) != 0 || token.HasChain {
		t.Fatalf("token transfer = %+v", token)
	}
}

func TestParsePayPrefixChainAndIgnoredFees(t *testing.T) {
	l, err := Parse("ethereum:pay-0x8e23ee67d1332ad560396262c48ffbb01f93d052@11155111?value=1e15&gasPrice=2e9&gas=21000")
	if err != nil {
		t.Fatal(err)
	}
	if !l.HasChain || l.ChainID != core.Sepolia || l.Amount.Cmp(big.NewInt(1e15)) != 0 ||
		!slices.Equal(l.IgnoredFields, []string{"gas", "gasPrice"}) {
		t.Fatalf("link = %+v", l)
	}
	l, err = Parse("ETHEREUM:0x8e23ee67d1332ad560396262c48ffbb01f93d052@31337?value=7&gasLimit=1")
	if err != nil || l.ChainID != core.Anvil || !slices.Equal(l.IgnoredFields, []string{"gasLimit"}) {
		t.Fatalf("link = %+v, %v", l, err)
	}
}

func TestParseENSTarget(t *testing.T) {
	l, err := Parse("ethereum:Alice.eth?value=1e18")
	if err != nil || l.ENS != "alice.eth" || !l.To.IsZero() {
		t.Fatalf("value link to a name = %+v, %v", l, err)
	}
	l, err = Parse("ethereum:0x89205a3a3b2a69de6dbf7f01ed13b2108b2c43e7/transfer?address=bob.eth&uint256=5")
	if err != nil || l.ENS != "bob.eth" || !l.To.IsZero() || l.Token.IsZero() {
		t.Fatalf("token link to a name = %+v, %v", l, err)
	}
	for _, raw := range []string{
		"ethereum:alice.eth/transfer?address=0x8e23ee67d1332ad560396262c48ffbb01f93d052&uint256=1",
		"ethereum:alice.com?value=1",
		"ethereum:al_ice.eth?value=1",
		"ethereum:.eth?value=1",
	} {
		if _, err := Parse(raw); !errors.Is(err, ErrBadTarget) {
			t.Errorf("%s: err = %v, want ErrBadTarget", raw, err)
		}
	}
}

func TestParseRefusesFraction(t *testing.T) {
	for _, raw := range []string{
		"ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052?value=1.5e0",
		"ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052?value=1.5",
		"ethereum:0x89205a3a3b2a69de6dbf7f01ed13b2108b2c43e7/transfer?address=0x8e23ee67d1332ad560396262c48ffbb01f93d052&uint256=2.0001e3",
	} {
		if _, err := Parse(raw); !errors.Is(err, ErrFraction) {
			t.Errorf("%s: err = %v, want ErrFraction", raw, err)
		}
	}
	l, err := Parse("ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052?value=1.50e1")
	if err != nil || l.Amount.Cmp(big.NewInt(15)) != 0 {
		t.Fatalf("1.50e1 = %+v, %v", l, err)
	}
}

func TestParseRefusesApprove(t *testing.T) {
	for _, fn := range []string{"approve", "transferFrom", "Transfer", ""} {
		raw := "ethereum:0x89205a3a3b2a69de6dbf7f01ed13b2108b2c43e7/" + fn + "?address=0x8e23ee67d1332ad560396262c48ffbb01f93d052&uint256=1"
		if _, err := Parse(raw); !errors.Is(err, ErrFunction) {
			t.Errorf("%s: err = %v, want ErrFunction", fn, err)
		}
	}
}

func TestParseRefusesMainnet(t *testing.T) {
	for _, raw := range []string{
		"ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052@1?value=1",
		"ethereum:pay-0x89205a3a3b2a69de6dbf7f01ed13b2108b2c43e7@1/transfer?address=0x8e23ee67d1332ad560396262c48ffbb01f93d052&uint256=1",
	} {
		if _, err := Parse(raw); !errors.Is(err, ErrMainnetLink) {
			t.Errorf("%s: err = %v, want ErrMainnetLink", raw, err)
		}
	}
}

func TestParseRefusesUnknownKey(t *testing.T) {
	for _, raw := range []string{
		"ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052?value=1&data=0x00",
		"ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052?value=1&address=0x8e23ee67d1332ad560396262c48ffbb01f93d052",
		"ethereum:0x89205a3a3b2a69de6dbf7f01ed13b2108b2c43e7/transfer?address=0x8e23ee67d1332ad560396262c48ffbb01f93d052&uint256=1&value=1",
		"ethereum:0x89205a3a3b2a69de6dbf7f01ed13b2108b2c43e7/transfer?address=0x8e23ee67d1332ad560396262c48ffbb01f93d052&uint256=1&bytes=0x",
	} {
		if _, err := Parse(raw); !errors.Is(err, ErrUnknownKey) {
			t.Errorf("%s: err = %v, want ErrUnknownKey", raw, err)
		}
	}
}

func TestParseRefusesMalformed(t *testing.T) {
	big256 := "1" + strings.Repeat("0", 78)
	for name, tc := range map[string]struct {
		raw  string
		want error
	}{
		"other scheme":        {"bitcoin:0x8e23ee67d1332ad560396262c48ffbb01f93d052?value=1", ErrSyntax},
		"no amount":           {"ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052", ErrNoAmount},
		"no transfer amount":  {"ethereum:0x89205a3a3b2a69de6dbf7f01ed13b2108b2c43e7/transfer?address=0x8e23ee67d1332ad560396262c48ffbb01f93d052", ErrNoAmount},
		"no transfer address": {"ethereum:0x89205a3a3b2a69de6dbf7f01ed13b2108b2c43e7/transfer?uint256=1", ErrBadTarget},
		"zero amount":         {"ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052?value=0", ErrZeroAmount},
		"zero after exponent": {"ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052?value=0.0e5", ErrZeroAmount},
		"negative amount":     {"ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052?value=-1", ErrNumber},
		"plus sign":           {"ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052?value=+1", ErrNumber},
		"empty exponent":      {"ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052?value=1e", ErrNumber},
		"hex amount":          {"ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052?value=0x10", ErrNumber},
		"above uint256":       {"ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052?value=" + big256, ErrAmountRange},
		"huge exponent":       {"ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052?value=1e100000", ErrAmountRange},
		"duplicate key":       {"ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052?value=1&value=2", ErrSyntax},
		"empty value":         {"ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052?value=", ErrSyntax},
		"percent encoding":    {"ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052?value=1%30", ErrSyntax},
		"fragment":            {"ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052?value=1#x", ErrSyntax},
		"short address":       {"ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d05?value=1", ErrBadAddress},
		"bad recipient":       {"ethereum:0x89205a3a3b2a69de6dbf7f01ed13b2108b2c43e7/transfer?address=0x8E23ee67d1332ad560396262c48ffbb01f93d052&uint256=1", ErrBadAddress},
		"zero recipient":      {"ethereum:0x0000000000000000000000000000000000000000?value=1", ErrBadAddress},
		"chain zero":          {"ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052@0?value=1", ErrChain},
		"chain leading zero":  {"ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052@031337?value=1", ErrChain},
		"chain overflow":      {"ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052@99999999999999999999?value=1", ErrChain},
		"empty chain":         {"ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052@?value=1", ErrChain},
		"malformed fee field": {"ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052?value=1&gas=lots", ErrNumber},
		"too long":            {"ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052?value=1&gas=" + strings.Repeat("1", MaxLength), ErrSyntax},
	} {
		if _, err := Parse(tc.raw); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
	}
}

func TestFind(t *testing.T) {
	text := "Please pay ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052?value=1e15. Thanks"
	spans := Find(text)
	if len(spans) != 1 || text[spans[0][0]:spans[0][1]] != "ethereum:0x8e23ee67d1332ad560396262c48ffbb01f93d052?value=1e15" {
		t.Fatalf("spans = %v", spans)
	}
	if spans := Find("two: ethereum:a.eth?value=1 and (ethereum:b.eth?value=2)"); len(spans) != 2 {
		t.Fatalf("two links: %v", spans)
	}
	if spans := Find("the ethereum network is busy, see ethereum.org"); len(spans) != 0 {
		t.Fatalf("plain words matched: %v", spans)
	}
	for _, prose := range []string{
		"What does ethereum:sepolia mean?",
		"Explain ethereum:1 vs ethereum:11155111 in CAIP-2.",
		"Question about ethereum:how does staking work?",
		"What about ethereum:?",
		"ethereum:.",
		"ethereum:!",
		"ethereum:,",
		"ethereum:;",
		"(ethereum:)",
	} {
		if spans := Find(prose); len(spans) != 0 {
			t.Errorf("non-ERC-681 prose %q matched: %v", prose, spans)
		}
	}
}
