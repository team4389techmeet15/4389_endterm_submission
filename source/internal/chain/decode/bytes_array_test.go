package decode

import (
	"bytes"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
)

func packBytesArray(t *testing.T, items [][]byte) []byte {
	t.Helper()
	typ, err := abi.NewType("bytes[]", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	out, err := abi.Arguments{{Type: typ}}.Pack(items)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestBytesArrayReadsTheABIPackersEncoding(t *testing.T) {
	for _, items := range [][][]byte{
		{},
		{{}},
		{{1, 2, 3}, bytes.Repeat([]byte{7}, 32), bytes.Repeat([]byte{9}, 70)},
	} {
		got, err := BytesArray(packBytesArray(t, items))
		if err != nil || len(got) != len(items) {
			t.Fatalf("%d items: %v %v", len(items), got, err)
		}
		for i := range items {
			if !bytes.Equal(got[i], items[i]) {
				t.Fatalf("item %d: %x want %x", i, got[i], items[i])
			}
		}
	}
}

func TestBytesArrayRefusesNonCanonicalEncodings(t *testing.T) {
	good := packBytesArray(t, [][]byte{{1, 2, 3}, {4}})
	mutate := func(f func(b []byte) []byte) []byte { return f(append([]byte(nil), good...)) }
	cases := map[string][]byte{
		"offset":        mutate(func(b []byte) []byte { b[31] = 64; return b }),
		"item offset":   mutate(func(b []byte) []byte { b[64+31] += 32; return b }),
		"dirty padding": mutate(func(b []byte) []byte { b[64+64+32+3] = 1; return b }),
		"trailing":      mutate(func(b []byte) []byte { return append(b, make([]byte, 32)...) }),
		"truncated":     good[:len(good)-1],
	}
	for name, b := range cases {
		if _, err := BytesArray(b); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
