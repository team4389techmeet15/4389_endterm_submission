package decode

import (
	"encoding/hex"
	"errors"
	"slices"
	"testing"

	"accesslayer/internal/core"
)

const batchGoldenHex = "e9ae5c530100000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000004000000000000000000000000000000000000000000000000000000000000001e000000000000000000000000000000000000000000000000000000000000000200000000000000000000000000000000000000000000000000000000000000002000000000000000000000000000000000000000000000000000000000000004000000000000000000000000000000000000000000000000000000000000000c0000000000000000000000000111111111111111111111111111111111111111100000000000000000000000000000000000000000000000000000000000003e8000000000000000000000000000000000000000000000000000000000000006000000000000000000000000000000000000000000000000000000000000000000000000000000000000000005f3771a46759bb016b8fb96103d9583f2646d996000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000600000000000000000000000000000000000000000000000000000000000000044a9059cbb000000000000000000000000222222222222222222222222222222222222222200000000000000000000000000000000000000000000000000000000000f424000000000000000000000000000000000000000000000000000000000"

func TestBatchReadsGoldenVector(t *testing.T) {
	raw, _ := hex.DecodeString(batchGoldenHex)
	calls, err := Batch(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 {
		t.Fatalf("len(calls) = %d, want 2", len(calls))
	}
	b1, _ := core.ParseAddress("0x1111111111111111111111111111111111111111")
	b2, _ := core.ParseAddress("0x2222222222222222222222222222222222222222")
	usdc, _ := core.ParseAddress("0x5F3771a46759Bb016b8Fb96103D9583f2646d996")

	if calls[0].To != b1 || calls[0].Value.String() != "1000" || len(calls[0].Data) != 0 {
		t.Fatalf("call 0 = %+v", calls[0])
	}
	c, err := ERC20Call(calls[1].Data)
	if err != nil || calls[1].To != usdc || !calls[1].Value.IsZero() ||
		c.Kind != TransferCall || c.To != b2 || c.Amount.String() != "1000000" {
		t.Fatalf("call 1 = %+v, erc20=%+v, err=%v", calls[1], c, err)
	}
}

func TestBatchRefusesNonCanonicalAndOutOfBounds(t *testing.T) {
	good, _ := hex.DecodeString(batchGoldenHex)
	change := func(at int, b byte) []byte {
		out := slices.Clone(good)
		out[at] = b
		return out
	}

	oneCall := slices.Concat(
		SelectorExecute[:],
		encTuple([][]byte{BatchMode[:], nil}, [][]byte{nil, encBytes(encBatch([]BatchCall{{To: testAddr(1), Value: core.UnitsFromUint64(1)}}))}),
	)
	elevenCalls := make([]BatchCall, 11)
	for i := range elevenCalls {
		elevenCalls[i] = BatchCall{To: testAddr(1), Value: core.UnitsFromUint64(1)}
	}
	tooMany := slices.Concat(
		SelectorExecute[:],
		encTuple([][]byte{BatchMode[:], nil}, [][]byte{nil, encBytes(encBatch(elevenCalls))}),
	)

	cases := map[string][]byte{
		"another selector":     change(0, 0xea),
		"try mode":             change(5, 0x01),
		"single mode":          change(4, 0x00),
		"a moved offset":       change(4+32+31, 0x60),
		"a dirty address word": change(4+32*7, 0x01),
		"a dirty pad":          change(len(good)-1, 0x01),
		"a trailing byte":      append(slices.Clone(good), 0),
		"short":                good[:100],
		"empty":                nil,
		"single call (<2)":     oneCall,
		"eleven calls (>10)":   tooMany,
	}
	for name, data := range cases {
		if _, err := Batch(data); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: err = %v, want ErrMalformed", name, err)
		}
	}
}

// BatchData gives back the golden calldata from its calls, and encodes a prefix of one call
// with the call count in the word after the array offset.
func TestBatchDataRebuildsTheBatchAndItsPrefix(t *testing.T) {
	raw, _ := hex.DecodeString(batchGoldenHex)
	calls, err := Batch(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(BatchData(calls), raw) {
		t.Fatal("BatchData does not rebuild the golden batch")
	}
	prefix := BatchData(calls[:1])
	if len(prefix) < 0xa4 || prefix[0xa3] != 1 || slices.ContainsFunc(prefix[0x84:0xa3], func(b byte) bool { return b != 0 }) {
		t.Fatalf("one-call prefix = %x", prefix)
	}
	if _, err := Batch(prefix); err == nil {
		t.Fatal("Batch accepted a one-call batch")
	}
}
