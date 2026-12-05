package build

import (
	"errors"

	"accesslayer/internal/chain"
	"accesslayer/internal/core"
)

// EIP-7702 / ERC-7821 atomic batch constants (DT-38).
const (
	MinBatch = 2
	MaxBatch = 10
)

var (
	// ErrInvalidBatch indicates invalid batch bounds or mismatched call chain/sender.
	ErrInvalidBatch = errors.New("build: invalid batch")

	// SelectorExecute is keccak256("execute(bytes32,bytes)")[:4].
	SelectorExecute = [4]byte{0xe9, 0xae, 0x5c, 0x53}

	// BatchMode is the ERC-7579 batch mode: call type batch (0x01), exec type default (0x00), rest zero.
	BatchMode = [32]byte{0x01}
)

// Batch packs 2 to 10 constituent call payloads into one ERC-7821
// execute(bytes32 mode, bytes executionData) self-call on the sender's
// EIP-7702 delegated account with zero msg.value.
func Batch(chainID core.ChainID, from core.Address, calls []chain.Payload) (chain.Payload, error) {
	if err := chainID.Validate(); err != nil {
		return chain.Payload{}, ErrInvalidBatch
	}
	if from.IsZero() {
		return chain.Payload{}, ErrInvalidBatch
	}
	if len(calls) < MinBatch || len(calls) > MaxBatch {
		return chain.Payload{}, ErrInvalidBatch
	}

	encodedCalls := make([][]byte, len(calls))
	for i, c := range calls {
		if c.ChainID != chainID || c.From != from || c.To.IsZero() {
			return chain.Payload{}, ErrInvalidBatch
		}
		encodedCalls[i] = abiEncodeTuple(
			[][]byte{abiAddressWord(c.To), abiUintWord(c.Value), nil},
			[][]byte{nil, nil, abiEncodeBytes(c.Data)},
		)
	}

	// executionData = abi.encode((address,uint256,bytes)[])
	executionData := abiEncodeTuple([][]byte{nil}, [][]byte{abiEncodeDynamicArray(encodedCalls)})

	// calldata = execute(BatchMode, executionData)
	args := abiEncodeTuple(
		[][]byte{BatchMode[:], nil},
		[][]byte{nil, abiEncodeBytes(executionData)},
	)
	data := concatBytes(SelectorExecute[:], args)

	return chain.Payload{
		ChainID: chainID,
		From:    from,
		To:      from,
		Value:   core.ZeroUnits(),
		Data:    data,
	}, nil
}
