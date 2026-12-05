// Package decode implements strict, hand-written, byte-exact calldata decoders
// for ERC-20 transfers, EIP-7702/ERC-7821 atomic batches, and MetaMask
// Delegation Framework v1.3.0 redemptions. It shares zero code with chain/build
// and does not use go-ethereum/accounts/abi.
package decode

import (
	"errors"
	"fmt"
	"math/big"
	"strings"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

var (
	// ErrMalformedTransfer indicates calldata is not a canonical 68-byte ERC-20 transfer.
	ErrMalformedTransfer = errors.New("decode: malformed ERC-20 transfer")
	// ErrMalformed indicates calldata is malformed or not in canonical ABI encoding.
	ErrMalformed = errors.New("decode: malformed calldata")
)

const wordSize = 32

// CallKind classifies decoded ERC-20 calldata.
type CallKind string

const (
	NoData           CallKind = "no_data"
	TransferCall     CallKind = "transfer"
	ApproveCall      CallKind = "approve"
	TransferFromCall CallKind = "transfer_from"
	UnknownCall      CallKind = "unknown"
)

// Call holds decoded ERC-20 calldata fields.
type Call struct {
	Kind     CallKind
	Selector [4]byte
	From     core.Address
	To       core.Address
	Amount   core.Units
}

// Transfer reads only the canonical 68-byte ERC-20 transfer(address,uint256) layout
// (selector 0xa9059cbb, 12 zero pad bytes, 20-byte recipient, 32-byte uint256 amount).
func Transfer(data []byte) (core.Address, core.Units, error) {
	if len(data) != 68 || [4]byte(data[:4]) != registry.SelectorTransfer {
		return core.Address{}, core.Units{}, ErrMalformedTransfer
	}
	recipient, err := addressWord(data[4:36])
	if err != nil {
		return core.Address{}, core.Units{}, ErrMalformedTransfer
	}
	amount, err := core.UnitsFromBigInt(new(big.Int).SetBytes(data[36:68]))
	if err != nil {
		return core.Address{}, core.Units{}, ErrMalformedTransfer
	}
	return recipient, amount, nil
}

// ERC20Call decodes empty calldata or known ERC-20 selectors (transfer, approve,
// transferFrom) with strict length and zero-padded address validation.
func ERC20Call(data []byte) (Call, error) {
	if len(data) == 0 {
		return Call{Kind: NoData}, nil
	}
	if len(data) < 4 {
		return Call{}, fmt.Errorf("%w: calldata shorter than 4-byte selector", ErrMalformed)
	}
	c := Call{Selector: [4]byte(data[:4])}
	args := data[4:]
	var words int
	switch c.Selector {
	case registry.SelectorTransfer:
		c.Kind, words = TransferCall, 2
	case registry.SelectorApprove:
		c.Kind, words = ApproveCall, 2
	case registry.SelectorTransferFrom:
		c.Kind, words = TransferFromCall, 3
	default:
		c.Kind = UnknownCall
		return c, nil
	}
	if len(args) != words*wordSize {
		return Call{}, fmt.Errorf("%w: %s expects %d argument bytes, got %d", ErrMalformed, c.Kind, words*wordSize, len(args))
	}
	addrs := make([]core.Address, words-1)
	for i := range addrs {
		a, err := addressWord(args[i*wordSize : (i+1)*wordSize])
		if err != nil {
			return Call{}, err
		}
		addrs[i] = a
	}
	amt, err := core.UnitsFromBigInt(new(big.Int).SetBytes(args[(words-1)*wordSize:]))
	if err != nil {
		return Call{}, ErrMalformed
	}
	c.Amount = amt
	if c.Kind == TransferFromCall {
		c.From, c.To = addrs[0], addrs[1]
	} else {
		c.To = addrs[0]
	}
	return c, nil
}

// Compare lists every field where payload differs from the intended payment.
func Compare(payload chain.Payload, payment chain.Payment) []string {
	var differences []string
	if payload.ChainID != payment.ChainID {
		differences = append(differences, "chain")
	}
	if payload.From != payment.From {
		differences = append(differences, "sender")
	}
	if strings.EqualFold(payment.Asset, "ETH") && payment.Token.IsZero() {
		if payload.To != payment.To {
			differences = append(differences, "recipient")
		}
		if payload.Value != payment.Amount {
			differences = append(differences, "amount")
		}
		if len(payload.Data) != 0 {
			differences = append(differences, "data")
		}
		return differences
	}
	if payload.To != payment.Token {
		differences = append(differences, "token")
	}
	if !payload.Value.IsZero() {
		differences = append(differences, "value")
	}
	recipient, amount, err := Transfer(payload.Data)
	if err != nil {
		return append(differences, "data")
	}
	if recipient != payment.To {
		differences = append(differences, "recipient")
	}
	if amount != payment.Amount {
		differences = append(differences, "amount")
	}
	return differences
}

func addressWord(w []byte) (core.Address, error) {
	if len(w) != wordSize {
		return core.Address{}, fmt.Errorf("%w: short address word", ErrMalformed)
	}
	for _, b := range w[:12] {
		if b != 0 {
			return core.Address{}, fmt.Errorf("%w: non-zero high bytes in address word", ErrMalformed)
		}
	}
	var addr core.Address
	copy(addr[:], w[12:32])
	return addr, nil
}
