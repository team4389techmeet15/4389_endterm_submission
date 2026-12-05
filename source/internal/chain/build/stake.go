package build

import (
	"accesslayer/internal/chain"
	"accesslayer/internal/core"
)

// Staking calls on the mainnet copy. stake_test.go records each calldata with cast.
var (
	selectorLidoSubmit    = [4]byte{0xa1, 0x90, 0x3e, 0xab} // submit(address)
	selectorWstETHWrap    = [4]byte{0xea, 0x59, 0x8c, 0xb0} // wrap(uint256)
	selectorWstETHUnwrap  = [4]byte{0xde, 0x0e, 0x9a, 0x3e} // unwrap(uint256)
	selectorRocketDeposit = [4]byte{0xd0, 0xe3, 0x0d, 0xb0} // deposit()
)

// LidoSubmit builds stETH.submit(address(0)) with msg.value amountWei: stake ETH for stETH,
// credited to from, with no referral.
func LidoSubmit(chainID core.ChainID, from, stETH core.Address, amountWei core.Wei) (chain.Payload, error) {
	return payableCall(chainID, from, stETH, amountWei, selectorLidoSubmit[:], abiUint64Word(0))
}

// LidoStakeWrap builds a plain ETH transfer of amountWei to wstETH, which stakes the ETH
// and credits wstETH to from. The calldata is empty.
func LidoStakeWrap(chainID core.ChainID, from, wstETH core.Address, amountWei core.Wei) (chain.Payload, error) {
	return payableCall(chainID, from, wstETH, amountWei)
}

// WstETHWrap builds wstETH.wrap(amount) with no value: wrap amount of stETH that wstETH
// may spend into wstETH for from.
func WstETHWrap(chainID core.ChainID, from, wstETH core.Address, amount core.Units) (chain.Payload, error) {
	if !validAmount(amount) {
		return chain.Payload{}, ErrInvalidCall
	}
	return defiCall(chainID, from, wstETH, selectorWstETHWrap, abiUintWord(amount))
}

// WstETHUnwrap builds wstETH.unwrap(amount) with no value: burn amount of the sender's
// wstETH and credit the stETH it holds to from.
func WstETHUnwrap(chainID core.ChainID, from, wstETH core.Address, amount core.Units) (chain.Payload, error) {
	if !validAmount(amount) {
		return chain.Payload{}, ErrInvalidCall
	}
	return defiCall(chainID, from, wstETH, selectorWstETHUnwrap, abiUintWord(amount))
}

// RocketDeposit builds depositPool.deposit() with msg.value amountWei, which mints rETH to
// from.
func RocketDeposit(chainID core.ChainID, from, depositPool core.Address, amountWei core.Wei) (chain.Payload, error) {
	return payableCall(chainID, from, depositPool, amountWei, selectorRocketDeposit[:])
}

// payableCall assembles a call from the sender to one contract with value amountWei and the
// given calldata parts, which may be none.
func payableCall(chainID core.ChainID, from, target core.Address, amountWei core.Wei, parts ...[]byte) (chain.Payload, error) {
	if chainID.Validate() != nil || from.IsZero() || target.IsZero() || target == from || !validAmount(amountWei) {
		return chain.Payload{}, ErrInvalidCall
	}
	var data []byte
	if len(parts) > 0 {
		data = concatBytes(parts...)
	}
	return chain.Payload{ChainID: chainID, From: from, To: target, Value: amountWei, Data: data}, nil
}
