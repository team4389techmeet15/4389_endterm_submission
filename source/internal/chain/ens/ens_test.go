package ens

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestNormalizeENSIP15(t *testing.T) {
	for in, want := range map[string]string{
		"Alice.ETH":                      "alice.eth",
		"pay.alice.eth":                  "pay.alice.eth",
		"a-b.eth":                        "a-b.eth",
		"0x1.eth":                        "0x1.eth",
		"ab-c.eth":                       "ab-c.eth",
		"xn.eth":                         "xn.eth",
		"Älice.eth":                      "älice.eth",
		"💩.eth":                          "💩.eth",
		strings.Repeat("a", 63) + ".eth": strings.Repeat("a", 63) + ".eth",
	} {
		if got, err := Normalize(in); err != nil || got != want {
			t.Errorf("Normalize(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"al ice.eth", "xn--abc.eth", "ab--c.eth", "alice.com", "alice.eth.", ".eth", "eth",
		"alice..eth", "al_ice.eth", strings.Repeat("a", 64) + ".eth", "", "alice.ETH ", "аlice.eth",
	} {
		if got, err := Normalize(in); !errors.Is(err, ErrInvalidName) {
			t.Errorf("Normalize(%q) = %q, %v; want ErrInvalidName", in, got, err)
		}
	}
}

func TestNamehashKnownVector(t *testing.T) {
	label := crypto.Keccak256([]byte("eth"))
	want := crypto.Keccak256(append(make([]byte, 32), label...))
	if got := Namehash("eth"); !bytes.Equal(got[:], want) {
		t.Fatalf("namehash(eth) = %x, want %x", got, want)
	}
	// EIP-137 (https://eips.ethereum.org/EIPS/eip-137, checked 2026-11-27).
	for name, hexWant := range map[string]string{
		"":        "0000000000000000000000000000000000000000000000000000000000000000",
		"eth":     "93cdeb708b7545dc668eb9280176169d1c33cfd8ed6f04690a0bcc88a93fc4ae",
		"foo.eth": "de9b09fd7c5f901e23a3f19fecc54828e9c848539801e86591bd9801b019f84f",
	} {
		got := Namehash(name)
		if hex.EncodeToString(got[:]) != hexWant {
			t.Errorf("namehash(%q) = %x, want %s", name, got, hexWant)
		}
	}
}

func TestDNSEncode(t *testing.T) {
	got := DNSEncode("pay.alice.eth")
	want := append(append(append([]byte{3}, "pay"...), append([]byte{5}, "alice"...)...), append([]byte{3}, "eth"...)...)
	want = append(want, 0)
	if !bytes.Equal(got, want) {
		t.Fatalf("DNSEncode = %x, want %x", got, want)
	}
}

func TestSelectorsMatchSignatures(t *testing.T) {
	for sig, sel := range map[string][4]byte{
		"resolve(bytes,bytes)":   selectorResolve,
		"reverse(bytes,uint256)": selectorReverse,
		"addr(bytes32)":          selectorAddr,
		"OffchainLookup(address,string[],bytes,bytes4,bytes)": selectorOffchainLookup,
	} {
		if got := crypto.Keccak256([]byte(sig))[:4]; !bytes.Equal(got, sel[:]) {
			t.Errorf("%s = %x, want %x", sig, sel, got)
		}
	}
}

var resolverAddr = core.Address{0xee, 0xee, 19: 0xee}

// fakeResolver answers resolve and reverse calls with canned words, or a revert.
type fakeResolver struct {
	resolveOut, reverseOut []byte
	resolveErr, reverseErr error
	calls                  [][]byte
}

func (f *fakeResolver) CallContract(_ context.Context, to core.Address, data []byte) ([]byte, error) {
	f.calls = append(f.calls, data)
	if to != resolverAddr {
		return nil, fmt.Errorf("call to %s", to)
	}
	switch [4]byte(data[:4]) {
	case selectorResolve:
		return f.resolveOut, f.resolveErr
	case selectorReverse:
		return f.reverseOut, f.reverseErr
	}
	return nil, fmt.Errorf("unexpected selector %x", data[:4])
}

func word(b []byte) []byte { return append(make([]byte, 32-len(b)), b...) }

func intWord(n int) []byte { return word([]byte{byte(n >> 8), byte(n)}) }

// abiBytes is the tail of a dynamic bytes argument: its length and the bytes padded to a word.
func abiBytes(b []byte) []byte {
	padded := make([]byte, (len(b)+31)/32*32)
	copy(padded, b)
	return append(intWord(len(b)), padded...)
}

// resolveReply is the ABI encoding of (bytes result, address resolver) with result the
// 32-byte address word.
func resolveReply(a core.Address) []byte {
	out := append(intWord(0x40), word(resolverAddr[:])...)
	out = append(out, intWord(32)...)
	return append(out, word(a[:])...)
}

// reverseReply is the ABI encoding of (string primary, address resolver, address reverseResolver).
func reverseReply(primary string) []byte {
	out := append(intWord(0x60), word(resolverAddr[:])...)
	out = append(out, word(resolverAddr[:])...)
	out = append(out, intWord(len(primary))...)
	padded := make([]byte, (len(primary)+31)/32*32)
	copy(padded, primary)
	return append(out, padded...)
}

func revert(data []byte) error {
	return fmt.Errorf("%w: %w", read.ErrReverted, &rpc.RemoteError{Code: 3, Data: data})
}

func TestResolvePointsBack(t *testing.T) {
	alice := core.Address{0xa1, 0x1c, 19: 0x01}
	for name, tc := range map[string]struct {
		reverseOut []byte
		reverseErr error
		points     bool
	}{
		"points back":         {reverseOut: reverseReply("alice.eth"), points: true},
		"points back in caps": {reverseOut: reverseReply("Alice.eth"), points: true},
		"other primary name":  {reverseOut: reverseReply("bob.eth")},
		"no primary name":     {reverseOut: reverseReply("")},
		"reverse reverts":     {reverseErr: revert(nil)},
	} {
		f := &fakeResolver{resolveOut: resolveReply(alice), reverseOut: tc.reverseOut, reverseErr: tc.reverseErr}
		got, err := Resolve(t.Context(), f, resolverAddr, "alice.eth")
		if err != nil || got.Address != alice || got.PointsBack != tc.points {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
		if len(f.calls) != 2 {
			t.Fatalf("%s: %d calls", name, len(f.calls))
		}
		node := Namehash("alice.eth")
		inner := append([]byte{0x3b, 0x3b, 0x57, 0xde}, node[:]...)
		dns := DNSEncode("alice.eth")
		wantResolve := append([]byte{0x90, 0x61, 0xb9, 0x23}, intWord(0x40)...)
		wantResolve = append(wantResolve, intWord(0x40+len(abiBytes(dns)))...)
		wantResolve = append(append(wantResolve, abiBytes(dns)...), abiBytes(inner)...)
		if !bytes.Equal(f.calls[0], wantResolve) {
			t.Errorf("%s: resolve call = %x", name, f.calls[0])
		}
		if !bytes.HasPrefix(f.calls[1], selectorReverse[:]) || !bytes.Contains(f.calls[1], alice[:]) || !bytes.Contains(f.calls[1], intWord(60)) {
			t.Errorf("%s: reverse call = %x", name, f.calls[1])
		}
	}
}

func TestENSOffchainLookupRefused(t *testing.T) {
	lookup := append(selectorOffchainLookup[:0:0], selectorOffchainLookup[:]...)
	lookup = append(lookup, word(resolverAddr[:])...)
	f := &fakeResolver{resolveErr: revert(lookup)}
	if _, err := Resolve(t.Context(), f, resolverAddr, "alice.eth"); !errors.Is(err, ErrOffchainLookup) {
		t.Fatalf("err = %v, want ErrOffchainLookup", err)
	}
	if len(f.calls) != 1 {
		t.Fatalf("an outside lookup made %d calls, want 1", len(f.calls))
	}
}

func TestResolveRefusals(t *testing.T) {
	alice := core.Address{0xa1}
	short := resolveReply(alice)[:96]
	badOffset := resolveReply(alice)
	badOffset[31] = 0x60
	dirty := resolveReply(alice)
	dirty[96] = 1
	for name, tc := range map[string]struct {
		out  []byte
		err  error
		want error
	}{
		"other revert":    {err: revert([]byte{0x77, 0x00, 0x00, 0x01}), want: ErrNoAddress},
		"revert, no data": {err: revert(nil), want: ErrNoAddress},
		"zero address":    {out: resolveReply(core.Address{}), want: ErrNoAddress},
		"short answer":    {out: short, want: ErrBadResponse},
		"bad offset":      {out: badOffset, want: ErrBadResponse},
		"dirty word":      {out: dirty, want: ErrBadResponse},
		"transport":       {err: rpc.ErrEndpoint, want: rpc.ErrEndpoint},
		"empty answer":    {out: []byte{}, want: ErrNoENS},
	} {
		f := &fakeResolver{resolveOut: tc.out, resolveErr: tc.err}
		if _, err := Resolve(t.Context(), f, resolverAddr, "alice.eth"); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
		if len(f.calls) != 1 {
			t.Errorf("%s: %d calls", name, len(f.calls))
		}
	}
	if _, err := Resolve(t.Context(), &fakeResolver{}, resolverAddr, "Alice.eth"); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("a name that is not normalized: %v", err)
	}
	if _, err := Resolve(t.Context(), &fakeResolver{}, core.Address{}, "alice.eth"); !errors.Is(err, ErrNoResolver) {
		t.Fatalf("no resolver: %v", err)
	}
}

// A reverse answer that breaks the ABI layout fails the resolve: a bad string offset,
// dirty padding after the name, or a length that does not match the name.
func TestResolveRefusesABadReverseAnswer(t *testing.T) {
	alice := core.Address{0xa1}
	badOffset := reverseReply("alice.eth")
	badOffset[31] = 0x40
	dirty := reverseReply("alice.eth")
	dirty[4*32+len("alice.eth")] = 1
	long := reverseReply("alice.eth")
	long[4*32-1] = 40
	extra := append(reverseReply("alice.eth"), make([]byte, 32)...)
	for name, out := range map[string][]byte{"bad offset": badOffset, "dirty padding": dirty, "length past the end": long, "extra word": extra} {
		f := &fakeResolver{resolveOut: resolveReply(alice), reverseOut: out}
		if _, err := Resolve(t.Context(), f, resolverAddr, "alice.eth"); !errors.Is(err, ErrBadResponse) {
			t.Errorf("%s: err = %v, want ErrBadResponse", name, err)
		}
	}
}
