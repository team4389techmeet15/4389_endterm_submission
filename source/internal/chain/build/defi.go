package build

import (
	"errors"
	"math/big"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

// ErrInvalidCall indicates a DeFi call request with a zero, oversized, or
// contradictory field.
var ErrInvalidCall = errors.New("build: invalid DeFi call")

// Every entry point below takes static ABI types only, so its calldata is the
// selector followed by fixed 32-byte words. defi_test.go recomputes each
// selector from the signature in its comment.
var (
	selectorWETHDeposit  = [4]byte{0xd0, 0xe3, 0x0d, 0xb0} // deposit()
	selectorWETHWithdraw = [4]byte{0x2e, 0x1a, 0x7d, 0x4d} // withdraw(uint256)
	selectorAaveSupply   = [4]byte{0x61, 0x7b, 0xa0, 0x37} // supply(address,uint256,address,uint16)
	selectorAaveWithdraw = [4]byte{0x69, 0x32, 0x8d, 0xec} // withdraw(address,uint256,address)
	selectorAaveBorrow   = [4]byte{0xa4, 0x15, 0xbc, 0xad} // borrow(address,uint256,uint256,uint16,address)
	selectorAaveRepay    = [4]byte{0x57, 0x3a, 0xde, 0x81} // repay(address,uint256,uint256,address)
)

// aaveVariableRate is the only interest rate mode Aave v3 still accepts.
const aaveVariableRate = 2

// maxUint256 is the Aave sentinel for "the whole balance" or "the whole debt".
// No builder accepts it as an explicit amount.
var maxUint256 = func() core.Units {
	u, err := core.UnitsFromBigInt(new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1)))
	if err != nil {
		panic("build: uint256 max: " + err.Error())
	}
	return u
}()

// maxApproval bounds an approve amount. A larger allowance, such as uint256 max
// or 2^256-2, is unlimited in practice, so no plan may create one.
var maxApproval = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1))

// Approve builds token.approve(spender, amount). A zero amount revokes the
// allowance. An amount above 2^128-1 is refused.
func Approve(chainID core.ChainID, from, token, spender core.Address, amount core.Units) (chain.Payload, error) {
	if spender.IsZero() || amount.BigInt().Cmp(maxApproval) > 0 {
		return chain.Payload{}, ErrInvalidCall
	}
	return defiCall(chainID, from, token, registry.SelectorApprove, abiAddressWord(spender), abiUintWord(amount))
}

// WETHDeposit builds weth.deposit() with msg.value amountWei. The calldata is
// exactly the 4-byte selector, and the wrapped ether is credited to from.
func WETHDeposit(chainID core.ChainID, from, weth core.Address, amountWei core.Wei) (chain.Payload, error) {
	if !validAmount(amountWei) {
		return chain.Payload{}, ErrInvalidCall
	}
	payload, err := defiCall(chainID, from, weth, selectorWETHDeposit)
	if err != nil {
		return chain.Payload{}, err
	}
	payload.Value = amountWei
	return payload, nil
}

// WETHWithdraw builds weth.withdraw(amountWei), which sends the ether to from.
func WETHWithdraw(chainID core.ChainID, from, weth core.Address, amountWei core.Wei) (chain.Payload, error) {
	if !validAmount(amountWei) {
		return chain.Payload{}, ErrInvalidCall
	}
	return defiCall(chainID, from, weth, selectorWETHWithdraw, abiUintWord(amountWei))
}

// AaveSupply builds pool.supply(asset, amount, onBehalfOf, referralCode) with
// onBehalfOf = from and referral code 0.
func AaveSupply(chainID core.ChainID, from, pool, asset core.Address, amount core.Units) (chain.Payload, error) {
	if asset.IsZero() || !validAmount(amount) {
		return chain.Payload{}, ErrInvalidCall
	}
	return defiCall(chainID, from, pool, selectorAaveSupply,
		abiAddressWord(asset), abiUintWord(amount), abiAddressWord(from), abiUint64Word(0))
}

// AaveWithdraw builds pool.withdraw(asset, amount, to) with to = from. With
// useMax set, amount must be zero and the call withdraws the whole supplied
// balance (the pool reads uint256 max as "everything").
func AaveWithdraw(chainID core.ChainID, from, pool, asset core.Address, amount core.Units, useMax bool) (chain.Payload, error) {
	word, ok := amountOrMaxWord(amount, useMax)
	if asset.IsZero() || !ok {
		return chain.Payload{}, ErrInvalidCall
	}
	return defiCall(chainID, from, pool, selectorAaveWithdraw,
		abiAddressWord(asset), word, abiAddressWord(from))
}

// AaveBorrow builds pool.borrow(asset, amount, interestRateMode, referralCode,
// onBehalfOf) at the variable rate, with referral code 0 and onBehalfOf = from.
func AaveBorrow(chainID core.ChainID, from, pool, asset core.Address, amount core.Units) (chain.Payload, error) {
	if asset.IsZero() || !validAmount(amount) {
		return chain.Payload{}, ErrInvalidCall
	}
	return defiCall(chainID, from, pool, selectorAaveBorrow,
		abiAddressWord(asset), abiUintWord(amount), abiUint64Word(aaveVariableRate), abiUint64Word(0), abiAddressWord(from))
}

// AaveRepay builds pool.repay(asset, amount, interestRateMode, onBehalfOf) at
// the variable rate with onBehalfOf = from. With useMax set, amount must be
// zero and the call repays the whole debt.
func AaveRepay(chainID core.ChainID, from, pool, asset core.Address, amount core.Units, useMax bool) (chain.Payload, error) {
	word, ok := amountOrMaxWord(amount, useMax)
	if asset.IsZero() || !ok {
		return chain.Payload{}, ErrInvalidCall
	}
	return defiCall(chainID, from, pool, selectorAaveRepay,
		abiAddressWord(asset), word, abiUint64Word(aaveVariableRate), abiAddressWord(from))
}

// defiCall assembles a zero-value call from the sender to one contract.
func defiCall(chainID core.ChainID, from, target core.Address, selector [4]byte, words ...[]byte) (chain.Payload, error) {
	if chainID.Validate() != nil || from.IsZero() || target.IsZero() || target == from {
		return chain.Payload{}, ErrInvalidCall
	}
	return chain.Payload{
		ChainID: chainID,
		From:    from,
		To:      target,
		Value:   core.ZeroUnits(),
		Data:    concatBytes(append([][]byte{selector[:]}, words...)...),
	}, nil
}

// validAmount accepts an explicit amount: above zero and below the uint256 max sentinel.
func validAmount(amount core.Units) bool {
	return !amount.IsZero() && amount != maxUint256
}

func amountOrMaxWord(amount core.Units, useMax bool) ([]byte, bool) {
	if useMax {
		return abiUintWord(maxUint256), amount.IsZero()
	}
	return abiUintWord(amount), validAmount(amount)
}
