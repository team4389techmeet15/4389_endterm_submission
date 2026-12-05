package query

import (
	"bytes"
	"context"
	"slices"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/core"
)

// FlagZeroValue marks a token transfer of zero, the shape of an address-poisoning transfer
// that plants a lookalike address in the account's history.
const FlagZeroValue = "zero_value"

// delegationPrefix starts an EIP-7702 delegation designator: 0xef0100 || address
// (https://eips.ethereum.org/EIPS/eip-7702, checked 2026-11-27).
var delegationPrefix = []byte{0xef, 0x01, 0x00}

// Delegation reads the account's code at the pass head and returns the delegate of an
// EIP-7702 designator. Any other code, or none, returns ok false.
func Delegation(ctx context.Context, pass *read.ReadPass, account core.Address) (delegate core.Address, ok bool, err error) {
	if pass == nil || account.IsZero() {
		return core.Address{}, false, ErrRefused
	}
	code, err := pass.Code(ctx, account)
	if err != nil {
		return core.Address{}, false, err
	}
	if len(code) != len(delegationPrefix)+len(delegate) || !bytes.HasPrefix(code, delegationPrefix) {
		return core.Address{}, false, nil
	}
	copy(delegate[:], code[len(delegationPrefix):])
	if delegate.IsZero() {
		return core.Address{}, false, nil
	}
	return delegate, true, nil
}

// FlagActivity marks each zero-value token transfer of an activity result.
func FlagActivity(result *Result) {
	for i := range result.Transactions {
		tx := &result.Transactions[i]
		if tx.Asset != "" && tx.Asset != "ETH" && tx.Units.IsZero() && !slices.Contains(tx.Flags, FlagZeroValue) {
			tx.Flags = append(tx.Flags, FlagZeroValue)
		}
	}
}
