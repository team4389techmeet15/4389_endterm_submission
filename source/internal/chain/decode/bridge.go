package decode

import (
	"bytes"
	"fmt"
	"math/big"

	"accesslayer/internal/chain"
	"accesslayer/internal/core"
)

var selBridgeDeposit = []byte{0x9a, 0x2a, 0xc6, 0xd5}
var selUnsafeRetryable = []byte{0x6e, 0x6e, 0x8a, 0x6a}
var selDepositEth = []byte{0x43, 0x93, 0x70, 0xb1}
var selCreateRetryable = []byte{0x67, 0x9b, 0x6d, 0xed}

func BridgeDeposit(data []byte, signer core.Address) error {
	bad := func(s string) error { return fmt.Errorf("%w: bridge %s", ErrMalformed, s) }
	if len(data) != 4+4*wordSize || !bytes.Equal(data[:4], selBridgeDeposit) {
		return bad("call")
	}
	owner, ok := addr(data[4:36])
	if !ok || owner != signer {
		return bad("recipient")
	}
	if new(big.Int).SetBytes(data[36:68]).Cmp(big.NewInt(200000)) != 0 {
		return bad("gas")
	}
	if new(big.Int).SetBytes(data[68:100]).Cmp(big.NewInt(96)) != 0 || !zeroBytes(data[100:132]) {
		return bad("bytes")
	}
	return nil
}

type RetryableCall struct {
	Amount, MaxSubmissionCost, MaxFeePerGas *big.Int
	GasLimit                                uint64
}

// ArbitrumRetryable accepts only unsafeCreateRetryableTicket. The two aliasing
// entrypoints are rejected by selector before any field is read.
func ArbitrumRetryable(data []byte, signer core.Address, value *big.Int) (RetryableCall, error) {
	bad := func(s string) (RetryableCall, error) {
		return RetryableCall{}, fmt.Errorf("%w: retryable %s", ErrMalformed, s)
	}
	if len(data) >= 4 && (bytes.Equal(data[:4], selDepositEth) || bytes.Equal(data[:4], selCreateRetryable)) {
		return bad("unsafe selector")
	}
	if len(data) != 4+9*wordSize || !bytes.Equal(data[:4], selUnsafeRetryable) || value == nil {
		return bad("call")
	}
	w := func(i int) []byte { return data[4+i*32 : 4+(i+1)*32] }
	same := func(i int) bool { a, ok := addr(w(i)); return ok && a == signer }
	if !same(0) || !same(3) || !same(4) {
		return bad("beneficiary")
	}
	amount, submission, gasPrice := new(big.Int).SetBytes(w(1)), new(big.Int).SetBytes(w(2)), new(big.Int).SetBytes(w(6))
	gas := new(big.Int).SetBytes(w(5))
	if amount.Sign() <= 0 || submission.Sign() <= 0 || !gas.IsUint64() || gas.Uint64() != 100000 || gasPrice.Sign() <= 0 || gasPrice.Cmp(big.NewInt(1e9)) > 0 || new(big.Int).SetBytes(w(7)).Cmp(big.NewInt(256)) != 0 || new(big.Int).SetBytes(w(8)).Sign() != 0 {
		return bad("terms")
	}
	want := new(big.Int).Mul(gas, gasPrice)
	want.Add(want, submission)
	want.Add(want, amount)
	if want.Cmp(value) != 0 {
		return bad("value")
	}
	return RetryableCall{amount, submission, gasPrice, gas.Uint64()}, nil
}

// decodeOPDepositETH reads depositETHTo(to, 200000, "") with value: the ETH that the OP
// Stack bridge deposits for to on the destination, with the fixed L2 gas of
// xchain.DepositGas and no message.
func decodeOPDepositETH(p chain.Payload, _ Targets) (DefiCall, error) {
	if len(p.Data) != 4+4*wordSize {
		return DefiCall{}, malformed("depositETHTo expects 4 argument words")
	}
	c, err := payableCall(p, KindOPDepositETH)
	if err != nil {
		return DefiCall{}, err
	}
	args := defiArgs{b: p.Data[4:]}
	c.Recipient = args.address(0)
	if !args.holds(1, 200000) {
		args.fail("deposit gas must be 200000")
	}
	args.equals(2, 96, "bytes offset")
	args.equals(3, 0, "message length")
	return c, args.err
}

// decodeArbitrumRetryable reads unsafeCreateRetryableTicket with the terms that
// ArbitrumRetryable accepts. The destination address and both refund addresses are one
// address, the recipient, and the value is the amount plus the bounded fees.
func decodeArbitrumRetryable(p chain.Payload, _ Targets) (DefiCall, error) {
	if len(p.Data) < 4+wordSize {
		return DefiCall{}, malformed("retryable call too short")
	}
	to, ok := addr(p.Data[4 : 4+wordSize])
	if !ok || to.IsZero() {
		return DefiCall{}, malformed("retryable recipient")
	}
	r, err := ArbitrumRetryable(p.Data, to, p.Value.BigInt())
	if err != nil {
		return DefiCall{}, err
	}
	amount, err := core.UnitsFromBigInt(r.Amount)
	if err != nil {
		return DefiCall{}, malformed("retryable amount")
	}
	return DefiCall{Kind: KindArbitrumRetryable, Target: p.To, ValueWei: p.Value, Recipient: to, Amount: amount}, nil
}
