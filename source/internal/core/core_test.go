package core

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"slices"
	"strings"
	"testing"
)

func TestParseAddressEIP55Vectors(t *testing.T) {
	// Official EIP-55 test vectors plus zero and all-digits addresses.
	validChecksummed := []string{
		"0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed",
		"0xfB6916095ca1df60bB79Ce92cE3Ea74c37c5d359",
		"0xdbF03B407c01E7cD3CBea99509d93f8DDDC8C6FB",
		"0xD1220A0cf47c7B9Be7A2E6BA89F429762e7b9aDb",
		"0x0000000000000000000000000000000000000000",
		"0x1234567890123456789012345678901234567890",
	}

	for _, want := range validChecksummed {
		// Exact checksummed input.
		got, err := ParseAddress(want)
		if err != nil {
			t.Fatalf("ParseAddress(%q) error: %v", want, err)
		}
		if got.Checksum() != want || got.String() != want || got.Hex() != want {
			t.Fatalf("got %q, want %q", got.Checksum(), want)
		}

		// All lowercase input normalizes to EIP-55.
		lower := strings.ToLower(want)
		gotLower, err := ParseAddress(lower)
		if err != nil {
			t.Fatalf("ParseAddress(%q) error: %v", lower, err)
		}
		if gotLower != got || gotLower.Checksum() != want {
			t.Fatalf("lower mismatch: got %q, want %q", gotLower.Checksum(), want)
		}
		if gotLower.LowerHex() != lower {
			t.Fatalf("LowerHex = %q, want %q", gotLower.LowerHex(), lower)
		}

		// All uppercase hex body (with 0x prefix) normalizes to EIP-55.
		upper := "0x" + strings.ToUpper(want[2:])
		gotUpper, err := ParseAddress(upper)
		if err != nil {
			t.Fatalf("ParseAddress(%q) error: %v", upper, err)
		}
		if gotUpper != got || gotUpper.Checksum() != want {
			t.Fatalf("upper mismatch: got %q, want %q", gotUpper.Checksum(), want)
		}
	}

	zero, err := ParseAddress("0x0000000000000000000000000000000000000000")
	if err != nil || !zero.IsZero() {
		t.Fatalf("expected zero address, got %v err=%v", zero, err)
	}
}

func TestParseAddressRejectsInvalid(t *testing.T) {
	badChecksum := []string{
		"0x5aaeb6053F3E94C9b9A09f33669435E7Ef1BeAed", // 'A' flipped to 'a'
		"0xfB6916095ca1df60bB79Ce92cE3Ea74c37c5d35a", // wrong byte + mixed case
		"0xD1220A0cf47c7B9Be7A2E6BA89F429762e7b9adb", // last 'D' flipped to 'd'
	}
	for _, raw := range badChecksum {
		if _, err := ParseAddress(raw); !errors.Is(err, ErrInvalidChecksum) {
			t.Fatalf("ParseAddress(%q) err = %v, want ErrInvalidChecksum", raw, err)
		}
	}

	malformed := []string{
		"",
		"5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed",    // missing 0x
		"0X5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed",  // uppercase 0X
		"0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAe",   // too short
		"0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAedd", // too long
		" 0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed", // leading space
		"0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed ", // trailing space
		"0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAeG",  // non-hex char
		"0x\u200b5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed",
	}
	for _, raw := range malformed {
		if _, err := ParseAddress(raw); !errors.Is(err, ErrInvalidAddress) {
			t.Fatalf("ParseAddress(%q) err = %v, want ErrInvalidAddress", raw, err)
		}
	}
}

func TestAddressJSONAndTextRoundTrip(t *testing.T) {
	want := "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
	addr, err := ParseAddress(strings.ToLower(want))
	if err != nil {
		t.Fatal(err)
	}

	data, err := json.Marshal(addr)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `"`+want+`"` {
		t.Fatalf("json.Marshal = %s, want %q", data, want)
	}

	var decoded Address
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded != addr {
		t.Fatalf("decoded = %v, want %v", decoded, addr)
	}

	var bad Address
	if err := json.Unmarshal([]byte(`"0x5aaeb6053F3E94C9b9A09f33669435E7Ef1BeAed"`), &bad); !errors.Is(err, ErrInvalidChecksum) {
		t.Fatalf("expected ErrInvalidChecksum on bad JSON, got %v", err)
	}
	if err := json.Unmarshal([]byte(`null`), &bad); !errors.Is(err, ErrInvalidAddress) {
		t.Fatalf("expected ErrInvalidAddress on JSON null, got %v", err)
	}

	text, err := addr.MarshalText()
	if err != nil || string(text) != want {
		t.Fatalf("MarshalText = %q, err=%v", text, err)
	}
	var fromText Address
	if err := fromText.UnmarshalText(text); err != nil || fromText != addr {
		t.Fatalf("UnmarshalText = %v, err=%v", fromText, err)
	}
}

func TestUnitsAndWei(t *testing.T) {
	var zero Units
	if !zero.IsZero() || zero.String() != "0" || FormatETH(zero) != "0" {
		t.Fatalf("zero Units mismatch: %q %q", zero.String(), FormatETH(zero))
	}

	// Canonical zero equality across all constructors.
	if zero != ZeroUnits() {
		t.Fatalf("Units{} != ZeroUnits()")
	}
	if zero != UnitsFromUint64(0) || zero != WeiFromUint64(0) {
		t.Fatalf("Units{} != UnitsFromUint64(0)")
	}
	parsedZero, err := ParseUnits("0000")
	if err != nil || parsedZero != zero {
		t.Fatalf("ParseUnits(0000) = %#v, err=%v; want %#v", parsedZero, err, zero)
	}
	bigZero, err := UnitsFromBigInt(big.NewInt(0))
	if err != nil || bigZero != zero {
		t.Fatalf("UnitsFromBigInt(0) = %#v, err=%v; want %#v", bigZero, err, zero)
	}

	// Leading zeros normalize cleanly.
	u, err := ParseUnits("0000001000000000000000000")
	if err != nil {
		t.Fatal(err)
	}
	if u.String() != "1000000000000000000" {
		t.Fatalf("got %q", u.String())
	}
	if FormatETH(u) != "1" {
		t.Fatalf("FormatETH(1e18) = %q, want 1", FormatETH(u))
	}
	if got, err := FormatETHBigInt(u.BigInt()); err != nil || got != "1" {
		t.Fatalf("FormatETHBigInt(1e18) = %q, %v", got, err)
	}
	if _, err := FormatETHBigInt(big.NewInt(-1)); !errors.Is(err, ErrInvalidUnits) {
		t.Fatalf("FormatETHBigInt(-1) err = %v", err)
	}

	// Non-18 decimals and Cmp.
	usdc := UnitsFromUint64(1_500_000)
	if got := usdc.FormatDecimals(6); got != "1.5" {
		t.Fatalf("FormatDecimals(6) = %q, want 1.5", got)
	}
	if got := usdc.FormatDecimals(0); got != "1500000" {
		t.Fatalf("FormatDecimals(0) = %q, want 1500000", got)
	}
	if WeiFromUint64(10).Cmp(WeiFromUint64(20)) != -1 ||
		WeiFromUint64(20).Cmp(WeiFromUint64(20)) != 0 ||
		WeiFromUint64(30).Cmp(WeiFromUint64(20)) != 1 {
		t.Fatal("Cmp ordering failed")
	}

	// Malformed inputs rejected.
	for _, bad := range []string{"", "-1", "+1", "1.5", " 1", "1 ", "0x1", "abc"} {
		if _, err := ParseUnits(bad); !errors.Is(err, ErrInvalidUnits) {
			t.Fatalf("ParseUnits(%q) err = %v, want ErrInvalidUnits", bad, err)
		}
	}

	// Formatting edge cases with exact big.Int math.
	cases := []struct {
		wei  string
		want string
	}{
		{"0", "0"},
		{"1", "0.000000000000000001"},
		{"10", "0.00000000000000001"},
		{"100000000000000000", "0.1"},
		{"1500000000000000000", "1.5"},
		{"1000000000000000001", "1.000000000000000001"},
		{"123456789012345678900", "123.4567890123456789"},
	}
	for _, tc := range cases {
		w, err := ParseWei(tc.wei)
		if err != nil {
			t.Fatalf("ParseWei(%q): %v", tc.wei, err)
		}
		if got := FormatETH(w); got != tc.want {
			t.Fatalf("FormatETH(%q) = %q, want %q", tc.wei, got, tc.want)
		}
	}

	// Max uint256 = 2^256 - 1 succeeds; 2^256 overflows.
	maxUint256 := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	maxU, err := UnitsFromBigInt(maxUint256)
	if err != nil {
		t.Fatalf("maxUint256 failed: %v", err)
	}
	if maxU.BigInt().Cmp(maxUint256) != 0 {
		t.Fatalf("maxUint256 roundtrip mismatch")
	}

	overflow := new(big.Int).Lsh(big.NewInt(1), 256)
	if _, err := UnitsFromBigInt(overflow); !errors.Is(err, ErrUnitsOverflow) {
		t.Fatalf("2^256 err = %v, want ErrUnitsOverflow", err)
	}
	if _, err := ParseUnits(overflow.String()); !errors.Is(err, ErrUnitsOverflow) {
		t.Fatalf("ParseUnits(2^256) err = %v, want ErrUnitsOverflow", err)
	}
	if _, err := UnitsFromBigInt(big.NewInt(-1)); !errors.Is(err, ErrInvalidUnits) {
		t.Fatalf("negative err = %v, want ErrInvalidUnits", err)
	}
	if _, err := UnitsFromBigInt(nil); !errors.Is(err, ErrInvalidUnits) {
		t.Fatalf("nil err = %v, want ErrInvalidUnits", err)
	}

	// JSON rejects numbers and accepts decimal strings.
	var decoded Units
	if err := json.Unmarshal([]byte(`123`), &decoded); err == nil {
		t.Fatal("expected JSON number to be rejected")
	}
	if err := json.Unmarshal([]byte(`"12345"`), &decoded); err != nil || decoded.String() != "12345" {
		t.Fatalf("JSON string decode failed: %v, %v", decoded, err)
	}
	if encoded, err := json.Marshal(decoded); err != nil || string(encoded) != `"12345"` {
		t.Fatalf("JSON encode = %s, %v", encoded, err)
	}

	// Text roundtrip.
	txt, err := decoded.MarshalText()
	if err != nil || string(txt) != "12345" {
		t.Fatalf("MarshalText = %q, %v", txt, err)
	}
	var fromText Units
	if err := fromText.UnmarshalText(txt); err != nil || fromText != decoded {
		t.Fatalf("UnmarshalText = %v, %v", fromText, err)
	}

	// BigInt returns an independent copy.
	bi := decoded.BigInt()
	bi.SetInt64(999)
	if decoded.String() != "12345" {
		t.Fatal("mutating BigInt copy affected Units")
	}
}

func TestChainID(t *testing.T) {
	if err := Sepolia.Validate(); err != nil || !Sepolia.IsAllowed() {
		t.Fatalf("Sepolia should be allowed: %v", err)
	}
	if err := Anvil.Validate(); err != nil || !Anvil.IsAllowed() {
		t.Fatalf("Anvil should be allowed: %v", err)
	}
	if err := Mainnet.Validate(); !errors.Is(err, ErrMainnetRefused) || Mainnet.IsAllowed() {
		t.Fatalf("Mainnet must be hard-refused, got %v", err)
	}
	if err := ChainID(5).Validate(); !errors.Is(err, ErrUnsupportedChain) {
		t.Fatalf("unknown chain err = %v, want ErrUnsupportedChain", err)
	}
	if Sepolia.Hex() != "0xaa36a7" {
		t.Fatalf("Sepolia.Hex() = %q, want 0xaa36a7", Sepolia.Hex())
	}
	if Anvil.Hex() != "0x7a69" {
		t.Fatalf("Anvil.Hex() = %q, want 0x7a69", Anvil.Hex())
	}

	allowed := AllowedChains()
	if !slices.Equal(allowed, []ChainID{Sepolia, Anvil, BaseSepolia, OPSepolia, ArbitrumSepolia}) {
		t.Fatalf("AllowedChains = %v", allowed)
	}
	for _, c := range allowed {
		if err := c.Validate(); err != nil || c.IsL2() != (c != Sepolia && c != Anvil) {
			t.Fatalf("chain %d: Validate %v, IsL2 %v", c, err, c.IsL2())
		}
	}
	// Each mainnet of the refused list is refused by name.
	for id, name := range map[ChainID]string{1: "Ethereum Mainnet", 10: "OP Mainnet", 8453: "Base", 42161: "Arbitrum One", 42170: "Arbitrum Nova"} {
		err := id.Validate()
		if !errors.Is(err, ErrMainnetRefused) || id.IsAllowed() || !strings.Contains(err.Error(), name) || id.Name() != name {
			t.Fatalf("chain %d: %v, Name %q", id, err, id.Name())
		}
	}

	parsedSepolia, err := ParseChainIDHex("0xaa36a7")
	if err != nil || parsedSepolia != Sepolia {
		t.Fatalf("ParseChainIDHex Sepolia = %v, %v", parsedSepolia, err)
	}
	parsedAnvil, err := ParseChainIDHex("0x7A69")
	if err != nil || parsedAnvil != Anvil {
		t.Fatalf("ParseChainIDHex Anvil = %v, %v", parsedAnvil, err)
	}
	parsedZero, err := ParseChainIDHex("0x0")
	if err != nil || parsedZero != 0 {
		t.Fatalf("ParseChainIDHex 0x0 = %v, %v", parsedZero, err)
	}
	for _, bad := range []string{"", "0x", "1", "0x01", "0x00", "0x10000000000000000", "0xzz", "0X1"} {
		if _, err := ParseChainIDHex(bad); !errors.Is(err, ErrInvalidChainID) {
			t.Fatalf("ParseChainIDHex(%q) err = %v, want ErrInvalidChainID", bad, err)
		}
	}
}

func TestCorrelationID(t *testing.T) {
	id1, err := NewCorrelationID()
	if err != nil {
		t.Fatal(err)
	}
	id2, err := NewCorrelationID()
	if err != nil {
		t.Fatal(err)
	}
	if id1 == id2 {
		t.Fatal("expected distinct random correlation IDs")
	}
	if err := id1.Validate(); err != nil {
		t.Fatalf("generated id invalid: %v", err)
	}

	if got := RefOf(context.Background()); got != "" {
		t.Fatalf("expected empty RefOf, got %q", got)
	}
	if got := RefOf(nil); got != "" { //nolint:staticcheck // testing nil safety
		t.Fatalf("expected empty RefOf(nil), got %q", got)
	}
	ctx := WithRef(context.Background(), id1)
	if got := RefOf(ctx); got != id1 {
		t.Fatalf("RefOf = %q, want %q", got, id1)
	}
	if got := RefOf(WithRef(nil, id2)); got != id2 { //nolint:staticcheck // testing nil safety
		t.Fatalf("RefOf(WithRef(nil)) = %q, want %q", got, id2)
	}

	for _, bad := range []CorrelationID{"", "has space", "https://example.com", CorrelationID(strings.Repeat("a", 65))} {
		if err := bad.Validate(); !errors.Is(err, ErrInvalidCorrelationID) {
			t.Fatalf("Validate(%q) = %v, want ErrInvalidCorrelationID", bad, err)
		}
	}
}
