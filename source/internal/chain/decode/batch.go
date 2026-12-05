package decode

import (
	"bytes"
	"fmt"
	"math/big"
	"slices"

	"accesslayer/internal/chain"
	"accesslayer/internal/core"
)

const (
	// MinBatch and MaxBatch bound the number of calls accepted by Batch.
	MinBatch = 2
	MaxBatch = 10
)

var (
	// SelectorExecute is execute(bytes32,bytes) (ERC-7821).
	SelectorExecute = [4]byte{0xe9, 0xae, 0x5c, 0x53}

	// BatchMode is ERC-7579 batch mode (0x01) with default exec type (0x00).
	BatchMode = [wordSize]byte{0x01}
)

// BatchCall is one decoded call tuple inside an ERC-7821 atomic batch.
type BatchCall struct {
	To    core.Address
	Value core.Units
	Data  []byte
}

func encBatch(calls []BatchCall) []byte {
	es := make([][]byte, len(calls))
	for i, c := range calls {
		es[i] = encTuple(
			[][]byte{encAddress(c.To), encUnits(c.Value), nil},
			[][]byte{nil, nil, encBytes(c.Data)},
		)
	}
	return encTuple([][]byte{nil}, [][]byte{encArray(es)})
}

// Batch decodes an ERC-7821 execute(bytes32,bytes) atomic batch containing 2 to 10
// calls and verifies exact byte-for-byte canonical ABI round-trip equality.
func Batch(data []byte) ([]BatchCall, error) {
	if len(data) < 4 || [4]byte(data[:4]) != SelectorExecute {
		return nil, malformed("not execute(bytes32,bytes)")
	}
	r := abiReader{data[4:]}
	mode, err := r.word(0)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(mode, BatchMode[:]) {
		return nil, malformed("mode is not batch default")
	}
	off, err := r.small(wordSize)
	if err != nil {
		return nil, err
	}
	exec, err := r.bytesAt(off)
	if err != nil {
		return nil, err
	}
	er := abiReader{exec}
	aoff, err := er.small(0)
	if err != nil {
		return nil, err
	}
	starts, err := er.array(aoff, MaxBatch)
	if err != nil {
		return nil, err
	}
	if len(starts) < MinBatch || len(starts) > MaxBatch {
		return nil, malformed("batch must hold 2 to 10 calls")
	}
	calls := make([]BatchCall, len(starts))
	for i, s := range starts {
		to, err := er.address(s)
		if err != nil {
			return nil, err
		}
		v, err := er.word(s + wordSize)
		if err != nil {
			return nil, err
		}
		val, err := core.UnitsFromBigInt(new(big.Int).SetBytes(v))
		if err != nil {
			return nil, malformed("value overflow")
		}
		boff, err := er.small(s + 2*wordSize)
		if err != nil {
			return nil, err
		}
		d, err := er.bytesAt(s + boff)
		if err != nil {
			return nil, err
		}
		calls[i] = BatchCall{To: to, Value: val, Data: d}
	}
	if !bytes.Equal(BatchData(calls), data) {
		return nil, malformed("batch is not in canonical ABI encoding")
	}
	return calls, nil
}

// BatchData is the canonical ERC-7821 execute(bytes32,bytes) calldata of calls in batch
// mode, the inverse of Batch. It takes any number of calls, so a caller can build a prefix
// of a batch.
func BatchData(calls []BatchCall) []byte {
	return slices.Concat(
		SelectorExecute[:],
		encTuple([][]byte{BatchMode[:], nil}, [][]byte{nil, encBytes(encBatch(calls))}),
	)
}

// CompareBatch verifies that a batch payload is a zero-value self-call whose
// decoded calls match calls in order, target, value, and calldata bytes.
func CompareBatch(payload chain.Payload, calls []chain.Payload) []string {
	var diffs []string
	if len(calls) < MinBatch || len(calls) > MaxBatch {
		return []string{"batch_size"}
	}
	if payload.ChainID != calls[0].ChainID {
		diffs = append(diffs, "chain")
	}
	if payload.From != calls[0].From {
		diffs = append(diffs, "sender")
	}
	if payload.To != payload.From {
		diffs = append(diffs, "target_not_self")
	}
	if !payload.Value.IsZero() {
		diffs = append(diffs, "value")
	}
	decoded, err := Batch(payload.Data)
	if err != nil {
		return append(diffs, "data")
	}
	if len(decoded) != len(calls) {
		return append(diffs, "call_count")
	}
	for i, want := range calls {
		got := decoded[i]
		if got.To != want.To {
			diffs = append(diffs, fmt.Sprintf("call[%d].to", i))
		}
		if got.Value != want.Value {
			diffs = append(diffs, fmt.Sprintf("call[%d].value", i))
		}
		if !bytes.Equal(got.Data, want.Data) {
			diffs = append(diffs, fmt.Sprintf("call[%d].data", i))
		}
	}
	return diffs
}
