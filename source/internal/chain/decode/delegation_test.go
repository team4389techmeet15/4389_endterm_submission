package decode

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"golang.org/x/crypto/sha3"
)

func mustParseAddr(t *testing.T, s string) core.Address {
	t.Helper()
	a, err := core.ParseAddress(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestSelectorRedeemAndDisable(t *testing.T) {
	keccak4 := func(sig string) [4]byte {
		h := sha3.NewLegacyKeccak256()
		_, _ = h.Write([]byte(sig))
		return [4]byte(h.Sum(nil)[:4])
	}
	if keccak4("redeemDelegations(bytes[],bytes32[],bytes[])") != SelectorRedeem {
		t.Fatal("SelectorRedeem mismatch")
	}
	if keccak4("disableDelegation((address,address,bytes32,(address,bytes,bytes)[],uint256,bytes))") != SelectorDisable {
		t.Fatal("SelectorDisable mismatch")
	}
}

func storedTokenGrant(t *testing.T) (Delegation, core.Address, core.Address, core.Address) {
	t.Helper()
	owner := mustParseAddr(t, "0x9965507D1a55bcC2695C58ba16FB37d819B0A4dc")
	session := mustParseAddr(t, "0x14dC79964da2C08b23698B3D3cc7Ca32193d9955")
	alexK := mustParseAddr(t, "0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC")
	alexM := mustParseAddr(t, "0xa0Ee7A142d267C1f36714E4a8F75612F20a79720")
	usdc := mustParseAddr(t, "0x5F3771a46759Bb016b8Fb96103D9583f2646d996")

	var root [32]byte
	for i := range root {
		root[i] = 0xff
	}
	d := Delegation{
		Delegate:  session,
		Delegator: owner,
		Authority: root,
		Salt:      core.UnitsFromUint64(7),
		Signature: bytes.Repeat([]byte{1}, 65),
		Caveats: []Caveat{
			{Enforcer: registry.FrameworkAddress(registry.ERC20PeriodTransferEnforcer), Terms: append(usdc[:], encInt(30_000_000)...), Args: []byte{}},
			{Enforcer: registry.FrameworkAddress(registry.AllowedCalldataEnforcer), Terms: []byte{0xaa, 0xbb}, Args: []byte{}},
		},
	}
	return d, usdc, alexK, alexM
}

func makeTransferData(to core.Address, amt int) []byte {
	return slices.Concat(registry.SelectorTransfer[:], encAddress(to), encInt(amt))
}

func makeRedeemCall(d Delegation, usdc, to core.Address, amt int) []byte {
	exec := slices.Concat(usdc[:], encInt(0), makeTransferData(to, amt))
	return slices.Concat(
		SelectorRedeem[:],
		encTuple(
			[][]byte{nil, nil, nil},
			[][]byte{
				encArray([][]byte{encBytes(encContext([]Delegation{d}))}),
				append(encInt(1), make([]byte, 32)...),
				encArray([][]byte{encBytes(exec)}),
			},
		),
	)
}

func TestRedeemReadsAndCompareFindsEveryMutation(t *testing.T) {
	stored, usdc, alexK, alexM := storedTokenGrant(t)
	call := makeRedeemCall(stored, usdc, alexM, 10_000_000)

	red, err := Redeem(call)
	if err != nil {
		t.Fatal(err)
	}
	want := Expected{Token: usdc, Recipient: alexM, Amount: core.UnitsFromUint64(10_000_000)}
	if diff := CompareRedemption(red, stored, want); len(diff) != 0 {
		t.Fatalf("unexpected diff: %v", diff)
	}

	changed := func(f func(*Delegation)) Delegation {
		d := stored
		d.Caveats = slices.Clone(stored.Caveats)
		f(&d)
		return d
	}
	mutations := map[string][]byte{
		"another recipient": makeRedeemCall(stored, usdc, alexK, 10_000_000),
		"another amount":    makeRedeemCall(stored, usdc, alexM, 11_000_000),
		"another delegate":  makeRedeemCall(changed(func(d *Delegation) { d.Delegate = alexK }), usdc, alexM, 10_000_000),
		"another salt":      makeRedeemCall(changed(func(d *Delegation) { d.Salt = core.UnitsFromUint64(8) }), usdc, alexM, 10_000_000),
		"another signature": makeRedeemCall(changed(func(d *Delegation) { d.Signature = bytes.Repeat([]byte{2}, 65) }), usdc, alexM, 10_000_000),
		"another limit":     makeRedeemCall(changed(func(d *Delegation) { d.Caveats[0].Terms = append(usdc[:], encInt(1)...) }), usdc, alexM, 10_000_000),
		"args on limit":     makeRedeemCall(changed(func(d *Delegation) { d.Caveats[0].Args = []byte{1} }), usdc, alexM, 10_000_000),
		"missing limit":     makeRedeemCall(changed(func(d *Delegation) { d.Caveats = d.Caveats[1:2] }), usdc, alexM, 10_000_000),
	}
	for name, data := range mutations {
		r, err := Redeem(data)
		if err != nil {
			t.Fatalf("%s: decode failed: %v", name, err)
		}
		if diff := CompareRedemption(r, stored, want); len(diff) == 0 {
			t.Errorf("%s: CompareRedemption returned zero differences", name)
		}
	}
}

func TestRedeemStrictCanonicalEncodingAndMismatchedLengths(t *testing.T) {
	stored, usdc, _, alexM := storedTokenGrant(t)
	good := makeRedeemCall(stored, usdc, alexM, 10_000_000)

	nonzero := slices.Clone(good)
	modeAt := bytes.Index(nonzero[4:], append(encInt(1), make([]byte, 32)...)) + 4 + 32
	nonzero[modeAt+31] = 1

	moved := slices.Concat(good[:4], encInt(0x80), good[36:100], make([]byte, 32), good[100:])

	// Two contexts with only one mode must fail.
	ctx0 := encBytes(encContext([]Delegation{stored}))
	exec0 := encBytes(slices.Concat(usdc[:], encInt(0), makeTransferData(alexM, 10_000_000)))
	mismatch := slices.Concat(
		SelectorRedeem[:],
		encTuple(
			[][]byte{nil, nil, nil},
			[][]byte{
				encArray([][]byte{ctx0, ctx0}),
				append(encInt(1), make([]byte, 32)...),
				encArray([][]byte{exec0, exec0}),
			},
		),
	)

	bad := map[string][]byte{
		"empty":              nil,
		"wrong selector":     append([]byte{0, 0, 0, 0}, good[4:]...),
		"one byte short":     good[:len(good)-1],
		"one trailing byte":  append(slices.Clone(good), 0),
		"one trailing word":  append(slices.Clone(good), make([]byte, 32)...),
		"non-zero mode":      nonzero,
		"moved offset":       moved,
		"mismatched lengths": mismatch,
	}
	for name, data := range bad {
		if _, err := RedeemAll(data); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: err = %v, want ErrMalformed", name, err)
		}
	}
}

func FuzzRedeemAll(f *testing.F) {
	f.Add([]byte{0xce, 0xf6, 0xd2, 0x09})
	f.Fuzz(func(t *testing.T, data []byte) {
		reds, err := RedeemAll(data)
		if err != nil {
			return
		}
		if len(reds) < 1 || len(reds) > MaxBatch {
			t.Fatalf("out-of-range redemption count %d", len(reds))
		}
	})
}
